package http2_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	h2 "github.com/WhileEndless/go-rawhttp/pkg/http2"
	wire "golang.org/x/net/http2"
)

func startH2Server(handler http.HandlerFunc) *httptest.Server {
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	return srv
}

func h2TestOptions() *h2.Options {
	opts := h2.DefaultOptions()
	opts.InsecureTLS = true
	opts.ReuseConnection = true
	opts.ReadTimeout = 3 * time.Second
	return opts
}

// B1: a dead reused connection must surface a real, stale-classified error from
// DoWithOptions — never a phantom empty response (Status=0, err=nil). This exercises
// the http2 client directly (no rawhttp-level retry) to observe the raw error.
func TestH2_EOF_NoPhantom(t *testing.T) {
	srv := startH2Server(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})
	defer srv.Close()

	port := srv.Listener.Addr().(*net.TCPAddr).Port
	client := h2.NewClient(h2TestOptions())
	defer client.Close()

	req := []byte("GET / HTTP/2\r\nHost: localhost\r\n\r\n")

	resp, err := client.DoWithOptions(context.Background(), req, "localhost", port, "https", h2TestOptions())
	if err != nil {
		t.Fatalf("request 1 failed: %v", err)
	}
	if resp.Status != 200 {
		t.Fatalf("request 1: expected 200, got %d", resp.Status)
	}

	// Server closes the pooled connection.
	srv.CloseClientConnections()
	time.Sleep(100 * time.Millisecond)

	// The read loop may have proactively evicted the dead connection, in which case a
	// fresh connection is dialed and the request succeeds; otherwise the dead reuse
	// surfaces a stale-classified error. The one thing that must NEVER happen is a
	// phantom response (err == nil with Status == 0).
	resp2, err := client.DoWithOptions(context.Background(), req, "localhost", port, "https", h2TestOptions())
	if err != nil {
		if !h2.IsStaleConnError(err) {
			t.Fatalf("error must be stale-classified for retry, got: %v", err)
		}
		return
	}
	if resp2 == nil || resp2.Status == 0 {
		t.Fatalf("phantom response on dead reuse (no error, no status): %+v", resp2)
	}
	if resp2.Status != 200 {
		t.Fatalf("expected 200 on fresh-connection recovery, got %d", resp2.Status)
	}
}

func TestExplicitStreamReservation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := startH2Server(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/held" {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = w.Write([]byte(r.URL.Path))
	})
	defer srv.Close()
	client := h2.NewClient(h2TestOptions())
	defer client.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	request := func(path string) (*h2.Response, error) {
		return client.DoFrames(ctx, []h2.Frame{&h2.HeadersFrame{StreamId: 5, EndStream: true, EndHeaders: true,
			Headers: map[string]string{":method": "GET", ":scheme": "https", ":path": path, ":authority": "localhost"}}}, "localhost", port, "https")
	}
	result := make(chan error, 1)
	go func() {
		resp, err := request("/held")
		if err == nil && string(resp.Body) != "/held" {
			err = fmt.Errorf("first stream received %q", resp.Body)
		}
		result <- err
	}()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("first request ended early: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := request("/duplicate"); rawerrors.GetErrorType(err) != rawerrors.ErrorTypeValidation {
		t.Fatalf("duplicate stream error = %v", err)
	}
	resp, err := client.Do(ctx, []byte("GET /auto HTTP/1.1\r\nHost: localhost\r\n\r\n"), "localhost", port, "https")
	if err != nil || string(resp.Body) != "/auto" || !resp.ConnectionReused {
		t.Fatalf("automatic stream: %+v, %v", resp, err)
	}
	// Explicit release lets the handler finish while deferred close covers failure paths.
	select {
	case release <- struct{}{}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if _, err := request("/retired"); rawerrors.GetErrorType(err) != rawerrors.ErrorTypeValidation {
		t.Fatalf("retired stream error = %v", err)
	}
}

func TestDoFramesValidatesBeforeDial(t *testing.T) {
	client := h2.NewClient(nil)
	defer client.Close()
	for _, frames := range [][]h2.Frame{
		nil, {nil}, {(*h2.HeadersFrame)(nil)}, {&h2.DataFrame{StreamId: 1}},
		{&h2.HeadersFrame{StreamId: 0}}, {&h2.HeadersFrame{StreamId: 2}}, {&h2.HeadersFrame{StreamId: 1<<31 + 1}},
		{&h2.HeadersFrame{StreamId: 1}, (*h2.DataFrame)(nil)},
		{&h2.HeadersFrame{StreamId: 1}, &h2.DataFrame{StreamId: 3}},
	} {
		if _, err := client.DoFrames(context.Background(), frames, "", 0, "https"); rawerrors.GetErrorType(err) != rawerrors.ErrorTypeValidation {
			t.Fatalf("invalid frame batch %v returned %v", frames, err)
		}
	}
}

func TestLastStreamIDDrains(t *testing.T) {
	started := make(chan string, 1)
	release := make(chan struct{})
	closed := make(chan string, 2)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/last" {
			started <- r.RemoteAddr
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("X-Peer-Address", r.RemoteAddr)
		fmt.Fprint(w, r.URL.Path)
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- c.RemoteAddr().String()
		}
	}
	srv.StartTLS()
	defer srv.Close()
	client := h2.NewClient(h2TestOptions())
	defer client.Close()
	defer close(release)
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		first := &h2.HeadersFrame{StreamId: 1<<31 - 1, EndHeaders: true, EndStream: true,
			Headers: map[string]string{":method": "GET", ":scheme": "https", ":authority": "localhost", ":path": "/last"}}
		resp, err := client.DoFrames(ctx, []h2.Frame{first}, "localhost", port, "https")
		if err == nil && string(resp.Body) != "/last" {
			err = fmt.Errorf("last stream response %q", resp.Body)
		}
		done <- err
	}()
	var oldAddr string
	select {
	case oldAddr = <-started:
	case err := <-done:
		t.Fatalf("last stream ended early: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	resp, err := client.Do(ctx, []byte("GET /next HTTP/1.1\r\nHost: localhost\r\n\r\n"), "localhost", port, "https")
	if err != nil {
		t.Fatal(err)
	}
	addr := resp.Headers["x-peer-address"]
	if resp.ConnectionReused || string(resp.Body) != "/next" || len(addr) != 1 || addr[0] == oldAddr {
		t.Fatalf("new connection response %q reused=%v", resp.Body, resp.ConnectionReused)
	}
	select {
	case release <- struct{}{}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case addr := <-closed:
		if addr != oldAddr {
			t.Fatalf("unexpected closed connection %s", addr)
		}
	case <-ctx.Done():
		t.Fatal("exhausted connection remained open")
	}
}

func TestDoFramesUploadWindows(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hash := sha256.New()
		n, err := io.Copy(hash, r.Body)
		if err != nil {
			return
		}
		fmt.Fprintf(w, "%d %x %s", n, hash.Sum(nil), r.Trailer.Get("X-End"))
	}))
	srv.EnableHTTP2 = true
	if err := wire.ConfigureServer(srv.Config, &wire.Server{MaxReadFrameSize: 16384, MaxUploadBufferPerStream: 8192, MaxUploadBufferPerConnection: 65535}); err != nil {
		t.Fatal(err)
	}
	srv.StartTLS()
	defer srv.Close()
	client := h2.NewClient(h2TestOptions())
	defer client.Close()
	body := bytes.Repeat([]byte{0, 255, 13, 10}, 65537)
	frames := []h2.Frame{
		&h2.HeadersFrame{StreamId: 1, EndHeaders: true, Headers: map[string]string{":method": "POST", ":scheme": "https", ":authority": "localhost", ":path": "/", "trailer": "x-end"}},
		&h2.DataFrame{StreamId: 1, Data: body, PadLength: 17},
		&h2.DataFrame{StreamId: 1, Padded: true},
		&h2.HeadersFrame{StreamId: 1, EndHeaders: true, EndStream: true, Headers: map[string]string{"x-end": "done"}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := client.DoFrames(ctx, frames, "localhost", srv.Listener.Addr().(*net.TCPAddr).Port, "https")
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%d %x done", len(body), sha256.Sum256(body)); string(resp.Body) != want {
		t.Fatalf("server received %q, want %q", resp.Body, want)
	}
}

func TestDoFramesEarlyResponse(t *testing.T) {
	srv := startH2Server(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		fmt.Fprint(w, "limit")
	})
	defer srv.Close()
	client := h2.NewClient(h2TestOptions())
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	frames := []h2.Frame{
		&h2.HeadersFrame{StreamId: 1, EndHeaders: true, Headers: map[string]string{":method": "POST", ":scheme": "https", ":authority": "localhost", ":path": "/"}},
		&h2.DataFrame{StreamId: 1, Data: make([]byte, 8<<20), EndStream: true},
	}
	resp, err := client.DoFrames(ctx, frames, "localhost", srv.Listener.Addr().(*net.TCPAddr).Port, "https")
	if err != nil || resp.Status != 413 || string(resp.Body) != "limit" {
		t.Fatalf("early response %+v, %v", resp, err)
	}
}

func TestDoFramesResponseLimit(t *testing.T) {
	payload := []byte{0, 255, 1, 2, 3, 4, 5}
	srv := startH2Server(func(w http.ResponseWriter, r *http.Request) {
		end := len(payload)
		if r.URL.Path == "/exact" {
			end = 5
		}
		w.Header().Set("X-Peer", r.RemoteAddr)
		w.Write(payload[:3])
		w.(http.Flusher).Flush()
		w.Write(payload[3:end])
	})
	defer srv.Close()
	for _, useWriter := range []bool{false, true} {
		t.Run(fmt.Sprint(useWriter), func(t *testing.T) {
			opts := h2TestOptions()
			opts.MaxResponseBodyBytes = 5
			var dst bytes.Buffer
			if useWriter {
				opts.ResponseBodyWriter = &dst
			}
			c := h2.NewClient(opts)
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			port := srv.Listener.Addr().(*net.TCPAddr).Port
			var peer string
			var connectionID uint64
			for i, path := range []string{"/over", "/exact"} {
				dst.Reset()
				resp, err := c.DoFrames(ctx, []h2.Frame{&h2.HeadersFrame{
					StreamId: uint32(2*i + 1), EndHeaders: true, EndStream: true,
					Headers: map[string]string{":method": "GET", ":scheme": "https", ":authority": "localhost", ":path": path},
				}}, "localhost", port, "https")
				if resp == nil {
					t.Fatal(err)
				}
				over := path == "/over"
				if resp.Incomplete != over || errors.Is(err, h2.ErrResponseBodyLimit) != over || !over && err != nil {
					t.Fatalf("path=%s incomplete=%t err=%v", path, resp.Incomplete, err)
				}
				if i == 0 {
					connectionID = resp.ConnectionID
				}
				if connectionID == 0 || resp.ConnectionID != connectionID || resp.ConnectionReused != (i > 0) ||
					resp.Metrics == nil || resp.Metrics.TTFB <= 0 || resp.Metrics.TotalTime != resp.TotalTime {
					t.Fatalf("path=%s missing connection diagnostics", path)
				}
				got := resp.Body
				if useWriter {
					if len(got) != 0 || resp.BodyWriterBytes != 5 {
						t.Fatalf("unexpected body length=%d writer count=%d", len(got), resp.BodyWriterBytes)
					}
					got = dst.Bytes()
				}
				if !bytes.Equal(got, payload[:5]) {
					t.Fatalf("path=%s payload=%x", path, got)
				}
				var retained []byte
				for _, frame := range resp.Frames {
					if data, ok := frame.(*h2.DataFrame); ok {
						retained = append(retained, data.Data...)
					}
				}
				want := payload[:5]
				if over {
					want = payload[:3]
				}
				if !bytes.Equal(retained, want) {
					t.Fatalf("path=%s retained frames=%x want=%x", path, retained, want)
				}
				wantCount := len(resp.Frames)
				if over {
					wantCount++
				}
				if resp.FrameStats.FramesReceived != wantCount {
					t.Fatalf("path=%s received frames=%d, want %d", path, resp.FrameStats.FramesReceived, wantCount)
				}
				gotPeer := resp.Headers["x-peer"]
				if len(gotPeer) != 1 || peer != "" && peer != gotPeer[0] {
					t.Fatalf("response peer=%v previous=%q", gotPeer, peer)
				}
				peer = gotPeer[0]
			}
		})
	}
}
