package transport

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/timing"
)

func TestPoolShutdownRejectsConnect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	tr := New()
	cfg := Config{Scheme: "http", Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, ReuseConnection: true}
	conn, meta, err := tr.Connect(context.Background(), cfg, timing.NewTimer())
	if err != nil {
		t.Fatal(err)
	}
	peer, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	tr.ReleaseConnectionWithMetadata(cfg.Host, cfg.Port, conn, meta)
	peer.SetReadDeadline(time.Now().Add(time.Second))
	if n, err := peer.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("released socket: %d %v", n, err)
	}
	for _, reuse := range []bool{true, false} {
		cfg.ReuseConnection = reuse
		next, _, err := tr.Connect(context.Background(), cfg, timing.NewTimer())
		if next != nil {
			next.Close()
		}
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("reuse=%t: connect returned %v", reuse, err)
		}
	}
	if stats := tr.PoolStats(); len(stats.HostStats) != 0 {
		t.Fatalf("pool recreated: %+v", stats)
	}
}

// Signals when the capacity waiter has registered its wakeup under hp.mu.
type waitRegistration struct {
	context.Context
	done       chan struct{}
	registered chan struct{}
}

func (w waitRegistration) Done() <-chan struct{} { return w.done }
func (w waitRegistration) AfterFunc(func()) func() bool {
	select {
	case w.registered <- struct{}{}:
	default:
	}
	return func() bool { return true }
}

func TestPoolShutdownWakesCapacityWait(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(strconv.FormatBool(force), func(t *testing.T) {
			config := DefaultPoolConfig()
			config.MaxConnsPerHost = 1
			config.WaitTimeout = time.Minute
			tr := NewWithConfig(config)
			defer tr.Close()
			tr.getOrCreateHostPool("local.test:80").numActive = 1
			ctx := waitRegistration{context.Background(), make(chan struct{}), make(chan struct{}, 1)}
			result := make(chan error, 1)
			go func() {
				_, _, err := tr.Connect(ctx, Config{Host: "local.test", Port: 80, Scheme: "http", ReuseConnection: true, ForceNewConn: force}, timing.NewTimer())
				result <- err
			}()
			select {
			case <-ctx.registered:
			case <-time.After(time.Second):
				t.Fatal("waiter did not register")
			}
			if err := tr.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				if !errors.Is(err, net.ErrClosed) {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("waiter blocked after shutdown")
			}
		})
	}
}

type closeFailure struct {
	net.Conn
	cause error
}

func (c closeFailure) Close() error { return errors.Join(c.Conn.Close(), c.cause) }

func TestPoolConcurrentCloseResult(t *testing.T) {
	tr := New()
	hp := tr.getOrCreateHostPool("local.test:80")
	causes := []error{errors.New("first close failure"), errors.New("second close failure")}
	for _, cause := range causes {
		socket, peer := net.Pipe()
		defer peer.Close()
		hp.idle = append(hp.idle, &pooledConnection{conn: closeFailure{socket, cause}})
	}
	results := make(chan error, 8)
	for i := 0; i < cap(results); i++ {
		go func() { results <- tr.Close() }()
	}
	var first error
	for i := 0; i < cap(results); i++ {
		err := <-results
		if rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO || !errors.Is(err, causes[0]) || !errors.Is(err, causes[1]) {
			t.Fatalf("lost close causes: %v", err)
		}
		if i == 0 {
			first = err
		} else if first != err {
			t.Fatal("close result changed")
		}
	}
}
