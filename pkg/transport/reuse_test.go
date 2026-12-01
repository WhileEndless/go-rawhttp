package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"testing"
	"time"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/timing"
)

func TestWaitingCheckoutValidatesSocket(t *testing.T) {
	for _, state := range []string{"healthy", "peer_closed", "idle_expired"} {
		t.Run(state, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			config := DefaultPoolConfig()
			config.MaxConnsPerHost = 1
			config.WaitTimeout = 2 * time.Second
			config.StaleCheckThreshold = time.Nanosecond
			if state == "idle_expired" {
				config.MaxIdleTime = time.Nanosecond
			}
			tr := NewWithConfig(config)
			defer tr.Close()
			cfg := Config{Scheme: "http", Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, ReuseConnection: true}
			conn, meta, err := tr.Connect(context.Background(), cfg, timing.NewTimer())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			peer, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			ctx := waitRegistration{context.Background(), make(chan struct{}), make(chan struct{}, 1)}
			type result struct {
				conn net.Conn
				meta *ConnectionMetadata
				err  error
			}
			done := make(chan result, 1)
			go func() { c, m, e := tr.Connect(ctx, cfg, timing.NewTimer()); done <- result{c, m, e} }()
			select {
			case <-ctx.registered:
			case <-time.After(time.Second):
				t.Fatal("checkout did not wait")
			}
			if state == "peer_closed" {
				peer.Close()
				conn.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
					t.Fatal(err)
				}
				conn.SetReadDeadline(time.Time{})
			}
			tr.ReleaseConnectionWithMetadata(cfg.Host, cfg.Port, conn, meta)
			var r result
			select {
			case r = <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("checkout stalled")
			}
			if r.err != nil {
				t.Fatal(r.err)
			}
			defer tr.CloseConnectionWithMetadata(cfg.Host, cfg.Port, r.conn, r.meta)
			wantReuse := state == "healthy"
			if r.meta.ConnectionReused != wantReuse {
				t.Fatalf("reused=%t, want %t", r.meta.ConnectionReused, wantReuse)
			}
			receiver := peer
			if !wantReuse {
				listener.(*net.TCPListener).SetDeadline(time.Now().Add(time.Second))
				receiver, err = listener.Accept()
				if err != nil {
					t.Fatal(err)
				}
				defer receiver.Close()
			}
			if _, err := r.conn.Write([]byte("ok")); err != nil {
				t.Fatal(err)
			}
			receiver.SetReadDeadline(time.Now().Add(time.Second))
			var got [2]byte
			if _, err := io.ReadFull(receiver, got[:]); err != nil || string(got[:]) != "ok" {
				t.Fatalf("received %q, %v", got, err)
			}
		})
	}
}

func TestForceNewRetiresIdleAtCapacity(t *testing.T) {
	config := DefaultPoolConfig()
	config.MaxConnsPerHost = 2
	tr := NewWithConfig(config)
	defer tr.Close()
	const key = "localhost:80"
	hp := tr.getOrCreateHostPool(key)
	oldest, peer := net.Pipe()
	defer peer.Close()
	newest, other := net.Pipe()
	defer other.Close()
	hp.idle = []*pooledConnection{{conn: oldest}, {conn: newest}}
	if conn, _, err := tr.checkout(context.Background(), key, &Config{ForceNewConn: true}); err != nil || conn != nil {
		t.Fatalf("fresh dial reservation: conn=%v err=%v", conn, err)
	}
	stats := tr.PoolStats()
	if stats.ActiveConns != 1 || stats.IdleConns != 1 || hp.idle[0].conn != newest {
		t.Fatalf("fresh dial did not retire the oldest idle connection: %+v", stats)
	}
	peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("retired socket: %v", err)
	}
}

func TestPoolCapacityErrorAccounting(t *testing.T) {
	for _, force := range []bool{false, true} {
		for _, mode := range []string{"pool_timeout", "context_timeout", "no_wait"} {
			t.Run(fmt.Sprintf("fresh=%t/%s", force, mode), func(t *testing.T) {
				cfg := DefaultPoolConfig()
				cfg.MaxConnsPerHost = 1
				cfg.WaitTimeout = 5 * time.Millisecond
				ctx := context.Background()
				cause := errors.New("application capacity deadline")
				if mode == "no_wait" {
					cfg.WaitTimeout = 0
				}
				if mode == "context_timeout" {
					cfg.WaitTimeout = time.Minute
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeoutCause(ctx, 5*time.Millisecond, cause)
					defer cancel()
				}
				tr := NewWithConfig(cfg)
				defer tr.Close()
				tr.getOrCreateHostPool("localhost:80").numActive = 1
				_, _, err := tr.Connect(ctx, Config{Host: "localhost", Port: 80, Scheme: "http", ReuseConnection: true, ForceNewConn: force}, timing.NewTimer())
				stats := tr.PoolStats()
				if rawerrors.IsTimeoutError(err) != (mode != "no_wait") || errors.Is(err, context.DeadlineExceeded) != (mode == "context_timeout") || errors.Is(err, cause) != (mode == "context_timeout") {
					t.Fatalf("incorrect wait error %v", err)
				}
				switch mode {
				case "pool_timeout", "no_wait":
					var detail *rawerrors.Error
					if !errors.As(err, &detail) || detail.Op != "pool_wait" || detail.Host != "localhost" || detail.Port != 80 {
						t.Fatalf("missing pool details: %+v", err)
					}
				}
				want := 0
				if mode == "pool_timeout" {
					want = 1
				}
				if stats.WaitTimeouts != want || stats.ActiveConns != 1 || stats.TotalCreated != 0 {
					t.Fatalf("unexpected accounting %+v", stats)
				}
			})
		}
	}
}

func TestIdlePoolReleasesRemovedEntries(t *testing.T) {
	for _, operation := range []string{"checkout", "close"} {
		t.Run(operation, func(t *testing.T) {
			tr := NewWithConfig(DefaultPoolConfig())
			defer tr.Close()
			hp := tr.getOrCreateHostPool("example.test:80")
			var sockets []net.Conn
			hp.mu.Lock()
			for i := 0; i < 2; i++ {
				conn, peer := net.Pipe()
				defer conn.Close()
				defer peer.Close()
				sockets = append(sockets, conn)
				hp.idle = append(hp.idle, &pooledConnection{conn: conn, lastUsed: time.Now()})
			}
			hp.mu.Unlock()
			if operation == "checkout" {
				conn, _, err := tr.checkout(context.Background(), "example.test:80", &Config{})
				if err != nil || conn != sockets[1] {
					t.Fatalf("checkout returned %v, %v", conn, err)
				}
			} else {
				tr.CloseConnection("example.test", 80, sockets[0])
			}
			hp.mu.Lock()
			defer hp.mu.Unlock()
			if len(hp.idle) != 1 || (cap(hp.idle) > 1 && hp.idle[:2][1] != nil) {
				t.Fatal("idle pool retains a reference outside its live range")
			}
		})
	}
}

func TestIdlePoolSweep(t *testing.T) {
	tr := NewWithConfig(DefaultPoolConfig())
	defer tr.Close()
	now := time.Now()
	const key = "pool.test:80"
	hp := tr.getOrCreateHostPool(key)
	stale, stalePeer := net.Pipe()
	defer stalePeer.Close()
	fresh, freshPeer := net.Pipe()
	defer freshPeer.Close()
	hp.mu.Lock()
	hp.idle = []*pooledConnection{
		{conn: stale, lastUsed: now.Add(-2 * tr.poolConfig.MaxIdleTime)},
		{conn: fresh, lastUsed: now},
	}
	hp.mu.Unlock()
	tr.expireIdlePools(now)
	if got := tr.PoolStats().HostStats[key]; got.IdleConns != 1 {
		t.Fatalf("after sweep: %+v", got)
	}
	stalePeer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := stalePeer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("expired socket still open: %v", err)
	}
	conn, meta, err := tr.checkout(context.Background(), key, &Config{})
	if err != nil || conn != fresh {
		t.Fatalf("surviving socket: %v, %v", conn, err)
	}
	tr.expireIdlePools(now)
	if got := tr.PoolStats().HostStats[key]; got.ActiveConns != 1 {
		t.Fatalf("active reservation lost: %+v", got)
	}
	tr.CloseConnectionWithMetadata("pool.test", 80, conn, meta)
	tr.expireIdlePools(now)
	if _, ok := tr.PoolStats().HostStats[key]; ok {
		t.Fatal("empty key retained after sweep")
	}
}

func TestPoolSweepConcurrentCheckout(t *testing.T) {
	cfg := DefaultPoolConfig()
	cfg.MaxConnsPerHost = 2
	cfg.WaitTimeout = time.Second
	tr := NewWithConfig(cfg)
	defer tr.Close()
	const key = "pool.test:80"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	sweepDone := make(chan struct{})
	defer func() { close(done); <-sweepDone }()
	go func() {
		defer close(sweepDone)
		for {
			select {
			case <-done:
				return
			default:
				tr.expireIdlePools(time.Now())
				runtime.Gosched()
			}
		}
	}()
	const workers = 8
	results := make(chan error, workers)
	for range workers {
		go func() {
			for range 100 {
				_, _, err := tr.checkout(ctx, key, &Config{})
				if err != nil {
					results <- err
					return
				}
				active := tr.PoolStats().HostStats[key].ActiveConns
				conn, peer := net.Pipe()
				tr.CloseConnection("pool.test", 80, conn)
				peer.Close()
				if active < 1 || active > cfg.MaxConnsPerHost {
					results <- fmt.Errorf("invalid active count %d during checkout", active)
					return
				}
			}
			results <- nil
		}()
	}
	for range workers {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}
