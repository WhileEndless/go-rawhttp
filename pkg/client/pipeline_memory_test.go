package client

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
	"time"
)

type pipelineWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *pipelineWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestFullPipelineBoundsRequestCopies(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/block" {
			close(started)
			<-release
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	p, err := NewPipelineClient(Options{Scheme: "http", Host: addr.IP.String(), Port: addr.Port}, PipelineConfig{MaxInFlight: 1, QueueSize: 1, RequireExactRequest: true, MaxRequestBytes: 2 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	block := p.submit(ctx, []byte("GET /block HTTP/1.1\r\nHost: test\r\n\r\n"))
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	queued := p.submit(ctx, []byte("GET /queued HTTP/1.1\r\nHost: test\r\n\r\n"))
	defer func() {
		cancel()
		for _, c := range []*pipelineCall{block, queued} {
			if resp := p.wait(c).Response; resp != nil {
				resp.Close()
			}
		}
	}()
	payload := append([]byte("POST /upload HTTP/1.1\r\nHost: test\r\nContent-Length: 1048576\r\n\r\n"), bytes.Repeat([]byte{'x'}, 1<<20)...)
	waitCtx, stop := context.WithCancel(ctx)
	defer stop()
	const count = 12
	done := make(chan error, count)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range count {
		c := &pipelineWaitContext{Context: waitCtx, waiting: make(chan struct{})}
		go func() { _, err := p.Do(c, payload); done <- err }()
		select {
		case <-c.waiting:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	runtime.ReadMemStats(&after)
	stop()
	for range count {
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrOutcomeUnknown) {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("allocated %d bytes while %d callers waited with the same 1 MiB request", allocated, count)
	if allocated > 4<<20 {
		t.Fatalf("blocked callers allocated %d bytes", allocated)
	}
}

func TestCanceledQueuedPipelineReleasesPayload(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/block":
			close(started)
			<-release
		case "/next":
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	p, err := NewPipelineClient(Options{Scheme: "http", Host: addr.IP.String(), Port: addr.Port}, PipelineConfig{MaxInFlight: 1, QueueSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	first := p.submit(ctx, []byte("GET /block HTTP/1.1\r\nHost: test\r\n\r\n"))
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	withdrawn, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	payload := append([]byte("POST /withdrawn HTTP/1.1\r\nHost: test\r\nContent-Length: 1048576\r\n\r\n"), bytes.Repeat([]byte{'x'}, 1<<20)...)
	queued := p.submit(withdrawn, payload)
	if len(queued.data) != len(payload) {
		t.Fatal("missing queued upload")
	}
	cause := errors.New("queued upload withdrawn")
	cancel(cause)
	result := p.wait(queued)
	if result.Response != nil || !errors.Is(result.Err, cause) || !errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, ErrOutcomeUnknown) {
		t.Fatalf("queued result %+v", result)
	}
	if queued.data != nil {
		t.Errorf("canceled call retained %d request bytes", cap(queued.data))
	}
	unblock()
	completed := p.wait(first)
	if completed.Err != nil {
		t.Fatal(completed.Err)
	}
	defer completed.Response.Close()
	next, err := p.Do(ctx, []byte("GET /next HTTP/1.1\r\nHost: test\r\n\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if !next.ConnectionReused || next.ConnectionID != completed.Response.ConnectionID {
		t.Fatal("queue cancellation lost the connection")
	}
}
