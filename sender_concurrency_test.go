package rawhttp_test

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	"github.com/gorilla/websocket"
	"golang.org/x/net/http2"
)

func TestSharedSenderMixedProtocols(t *testing.T) {
	if os.Getenv("RAWHTTP_TEST_EXTENDED_CONNECT") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSharedSenderMixedProtocols$", "-test.timeout=25s")
		cmd.Env = append(os.Environ(), "RAWHTTP_TEST_EXTENDED_CONNECT=1", "GODEBUG="+os.Getenv("GODEBUG")+",http2xconnect=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	const perVersion = 12
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	arrived := make(chan string, perVersion*2)
	release := make(chan struct{})
	peerCanceled := make(chan string, perVersion*2)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/extended" {
			if r.ProtoMajor != 2 || r.Method != http.MethodConnect || r.Header.Get(":protocol") != "websocket" {
				http.Error(w, "expected WebSocket extended CONNECT", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			frame, err := ws.ReadFrame(r.Body)
			if err != nil || !frame.Header.Masked || frame.Header.OpCode != ws.OpBinary {
				t.Errorf("binary frame: %v, error %v", frame.Header, err)
				return
			}
			ws.Cipher(frame.Payload, frame.Header.Mask, 0)
			if err := wsutil.WriteServerBinary(w, frame.Payload); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Path == "/ws" {
			upgrader := websocket.Upgrader{}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			kind, data, err := conn.ReadMessage()
			if err == nil {
				conn.WriteMessage(kind, data)
			}
			return
		}
		arrived <- r.URL.Path
		select {
		case <-release:
			fmt.Fprintf(w, "%d %s", r.ProtoMajor, r.URL.Path)
		case <-r.Context().Done():
			peerCanceled <- r.URL.Path
		}
	}))
	server.EnableHTTP2 = true
	if err := http2.ConfigureServer(server.Config, new(http2.Server)); err != nil {
		t.Fatal(err)
	}
	server.TLS = server.Config.TLSConfig
	server.StartTLS()
	defer server.Close()
	sender := raw.NewSender()
	defer sender.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	base := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	base.InsecureTLS = true
	base.ReuseConnection = true
	origin := "wss" + strings.TrimPrefix(server.URL, "https")
	conn, _, err := sender.DialWebSocket(ctx, origin+"/ws", raw.WebSocketOptions{Transport: base})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	extended, _, err := sender.DialHTTP2WebSocket(ctx, origin+"/extended", raw.WebSocketOptions{Transport: base})
	if err != nil {
		t.Fatal(err)
	}
	defer extended.Close()
	stopClose := context.AfterFunc(ctx, func() { extended.Close() })
	defer stopClose()

	cancelCtx, cancelPair := context.WithCancelCause(ctx)
	defer cancelPair(nil)
	canceled := make(chan error, 2)
	results := make(chan error, perVersion*2)
	for version := 1; version <= 2; version++ {
		for i := 0; i < perVersion; i++ {
			go func() {
				opts := base
				opts.Protocol = "http/1.1"
				if version == 2 {
					opts.Protocol = "http/2"
				}
				path := fmt.Sprintf("/%d/%d", version, i)
				callCtx := ctx
				if i == 0 {
					callCtx = cancelCtx
				}
				resp, err := sender.Do(callCtx, request("GET", path), opts)
				if resp != nil {
					defer resp.Close()
				}
				if callCtx == cancelCtx {
					if err == nil {
						err = fmt.Errorf("%s returned status %d and body %q", path, resp.StatusCode, resp.Body.Bytes())
					}
					canceled <- err
					return
				}
				if err == nil && string(resp.Body.Bytes()) != fmt.Sprintf("%d %s", version, path) {
					err = fmt.Errorf("unexpected protocol or response for %s", path)
				}
				results <- err
			}()
		}
	}
	defer cancel() // Release outstanding requests before server shutdown on failure.
	seen := make(map[string]bool)
	for len(seen) < perVersion*2 {
		select {
		case path := <-arrived:
			seen[path] = true
		case <-ctx.Done():
			t.Fatalf("only %d handlers active: %v", len(seen), ctx.Err())
		}
	}
	cause := errors.New("cancel selected requests")
	cancelPair(cause)
	for range 2 {
		select {
		case err := <-canceled:
			if !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
				t.Fatalf("canceled request: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("canceled request remained blocked")
		}
	}
	pending := map[string]bool{"/1/0": true, "/2/0": true}
	for len(pending) > 0 {
		select {
		case path := <-peerCanceled:
			if !pending[path] {
				t.Fatalf("unexpected peer cancellation for %s", path)
			}
			delete(pending, path)
		case <-ctx.Done():
			t.Fatalf("peer still waiting on %v", pending)
		}
	}
	deadline, _ := ctx.Deadline()
	conn.SetReadDeadline(deadline)
	conn.SetWriteDeadline(deadline)
	binary := []byte{0, 13, 10, 255}
	if err := extended.WriteMessageContext(ctx, websocket.BinaryMessage, binary); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte("active")); err != nil {
		t.Fatal(err)
	}
	if kind, msg, err := conn.ReadMessage(); err != nil || kind != websocket.TextMessage || string(msg) != "active" {
		t.Fatalf("WebSocket echo %q, kind %d, error %v", msg, kind, err)
	}
	if kind, msg, err := extended.ReadMessage(); err != nil || kind != websocket.BinaryMessage || !bytes.Equal(msg, binary) {
		t.Fatalf("extended CONNECT echo %x, kind %d, error %v", msg, kind, err)
	}
	close(release)
	for i := 2; i < perVersion*2; i++ {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("pending request failed to finish after release")
		}
	}
}

func TestPreCanceledRequestsLeavePoolEmpty(t *testing.T) {
	sender := raw.NewSender()
	defer sender.Close()
	ctx, cancel := context.WithCancelCause(context.Background())
	cause := errors.New("batch withdrawn")
	cancel(cause)
	for i := range 64 {
		opts := raw.DefaultOptions("https", fmt.Sprintf("unused-%d.invalid", i), 443)
		opts.ReuseConnection = true
		resp, err := sender.Do(ctx, request("GET", "/"), opts)
		if resp != nil || !errors.Is(err, cause) || !errors.Is(err, context.Canceled) {
			t.Fatal("incorrect pre-canceled result", err)
		}
	}
	if stats := sender.PoolStats(); len(stats.HostStats) != 0 || stats.TotalCreated != 0 {
		t.Fatalf("pre-canceled calls retained %d pool entries and created %d connections", len(stats.HostStats), stats.TotalCreated)
	}
}

func TestCanceledPoolWaitPreservesConnection(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hold":
			close(entered)
			<-release
		case "/after":
		default:
			t.Errorf("unexpected request %q", r.URL.Path)
		}
		fmt.Fprint(w, r.RemoteAddr)
	}))
	defer server.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	cfg := raw.DefaultPoolConfig()
	cfg.MaxConnsPerHost = 1
	cfg.WaitTimeout = 5 * time.Second
	sender := raw.NewSenderWithPoolConfig(cfg)
	defer sender.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("http", addr.IP.String(), addr.Port)
	opts.ReuseConnection, opts.DisableStaleRetry = true, true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type result struct {
		resp *raw.Response
		err  error
	}
	first := make(chan result, 1)
	go func() { resp, err := sender.Do(ctx, request("GET", "/hold"), opts); first <- result{resp, err} }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first request did not reach server")
	}
	cause := errors.New("queue deadline")
	wait, stop := context.WithTimeoutCause(ctx, 50*time.Millisecond, cause)
	defer stop()
	resp, err := sender.Do(wait, request("GET", "/queued"), opts)
	if resp != nil || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, cause) {
		t.Fatalf("queued result: %v", err)
	}
	stats := sender.PoolStats()
	if stats.ActiveConns != 1 || stats.TotalCreated != 1 || stats.WaitTimeouts != 0 {
		t.Fatalf("pool after cancellation: %+v", stats)
	}
	unblock()
	r := <-first
	if r.resp != nil {
		defer r.resp.Close()
	}
	if r.err != nil {
		t.Fatal(r.err)
	}
	after, err := sender.Do(ctx, request("GET", "/after"), opts)
	if after != nil {
		defer after.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	if !after.ConnectionReused || after.ConnectionID == 0 || after.ConnectionID != r.resp.ConnectionID || !bytes.Equal(after.Body.Bytes(), r.resp.Body.Bytes()) {
		t.Fatal("next request did not reuse the released connection")
	}
}

func TestPreCanceledHTTP2RequestsPreserveWarmConnection(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || (r.URL.Path != "/before" && r.URL.Path != "/after") {
			t.Errorf("unexpected origin request %s %s", r.Proto, r.URL.Path)
		}
		fmt.Fprint(w, r.RemoteAddr)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	opts.ReuseConnection, opts.DisableStaleRetry = true, true
	sender := raw.NewSender()
	defer sender.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	before, err := sender.Do(ctx, request("GET", "/before"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	stopped, stop := context.WithCancelCause(ctx)
	cause := errors.New("batch withdrawn")
	stop(cause)
	for _, input := range [][]byte{request("GET", "/withdrawn"), nil} {
		resp, err := sender.Do(stopped, input, opts)
		if resp != nil || !errors.Is(err, cause) || !errors.Is(err, context.Canceled) {
			t.Fatalf("withdrawn request of %d bytes: %v", len(input), err)
		}
	}
	if stats := sender.HTTP2PoolStats(); stats.ActiveConnections != 1 || stats.TotalStreams != 1 {
		t.Fatalf("unexpected pool after cancellation: %+v", stats)
	}
	after, err := sender.Do(ctx, request("GET", "/after"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	if !after.ConnectionReused || before.ConnectionID == 0 || after.ConnectionID != before.ConnectionID || !bytes.Equal(before.Body.Bytes(), after.Body.Bytes()) {
		t.Fatal("expected same TLS connection after cancellation")
	}
}
