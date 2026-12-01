package rawhttp_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http2"
)

func TestHTTP2ConnectionTimeout(t *testing.T) {
	for _, stage := range []string{"tls", "upgrade", "settings", "http proxy", "https proxy", "socks4", "socks5"} {
		t.Run(stage, func(t *testing.T) {
			opts := peer(t, func(c net.Conn) error {
				_, err := io.Copy(io.Discard, c)
				return err
			})
			opts.Protocol = "http/2"
			opts.ConnTimeout = 80 * time.Millisecond
			switch stage {
			case "tls":
				opts.Scheme = "https"
			case "settings":
				opts.HTTP2PriorKnowledge = true
			case "http proxy", "https proxy", "socks4", "socks5":
				kind := stage
				if stage == "http proxy" {
					kind = "http"
				}
				if stage == "https proxy" {
					kind = "https"
				}
				opts.Proxy = &raw.ProxyConfig{Type: kind, Host: opts.Host, Port: opts.Port}
				opts.Port = 80
			}
			s := raw.NewSender()
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			start := time.Now()
			_, err := s.Do(ctx, request("GET", "/"), opts)
			var timeout net.Error
			if stage == "settings" && raw.GetErrorType(err) != "timeout" {
				t.Errorf("stalled settings category %q: %v", raw.GetErrorType(err), err)
			}
			if err == nil || ctx.Err() != nil || time.Since(start) > 700*time.Millisecond || !(errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout()) {
				t.Fatalf("elapsed %v parent=%v error=%v", time.Since(start), ctx.Err(), err)
			}
		})
	}
}

func TestHTTP2ConcurrentConnectionSetup(t *testing.T) {
	var conns atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, r.URL.Path) }))
	server.EnableHTTP2 = true
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.InsecureTLS = true
	opts.Protocol = "http/2"
	opts.ReuseConnection = true
	s := raw.NewSender()
	defer s.Close()
	start := make(chan struct{})
	var group sync.WaitGroup
	for i := 0; i < 16; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			path := fmt.Sprintf("/%d", i)
			resp, err := s.Do(context.Background(), request("GET", path), opts)
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Close()
			if string(resp.Body.Bytes()) != path {
				t.Errorf("response for %s: %q", path, resp.Body.Bytes())
			}
		}()
	}
	close(start)
	group.Wait()
	if n := conns.Load(); n != 1 {
		t.Errorf("accepted %d connections", n)
	}
}

func TestHTTP2SetupWaiterDeadline(t *testing.T) {
	started := make(chan struct{})
	opts := peer(t, func(c net.Conn) error {
		var first [1]byte
		if _, err := io.ReadFull(c, first[:]); err != nil {
			return err
		}
		close(started)
		_, err := io.Copy(io.Discard, c)
		return err
	})
	opts.Scheme = "https"
	opts.Protocol = "http/2"
	opts.ReuseConnection = true
	opts.ConnTimeout = 3 * time.Second
	s := raw.NewSender()
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.Do(ctx, request("GET", "/owner"), opts); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	waitOpts := opts
	waitOpts.ConnTimeout = 50 * time.Millisecond
	_, err := s.Do(ctx, request("GET", "/waiter"), waitOpts)
	if raw.GetErrorType(err) != "timeout" || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("waiter error %v owner context %v", err, ctx.Err())
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("TLS setup ignored cancellation")
	}
}

func TestHTTP2ReadTimeoutIsolation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var slowCalls, firstCalls atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/first":
			if firstCalls.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		case "/timeout":
			slowCalls.Add(1)
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, r.RemoteAddr)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.ReuseConnection = true
	opts.InsecureTLS = true
	s := raw.NewSender()
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type result struct {
		resp *raw.Response
		err  error
	}
	first := make(chan result, 1)
	go func() { r, e := s.Do(ctx, request("GET", "/first"), opts); first <- result{r, e} }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	short := opts
	short.ReadTimeout = 50 * time.Millisecond
	r, err := s.Do(ctx, request("GET", "/timeout"), short)
	if r != nil {
		r.Close()
	}
	close(release)
	got := <-first
	if got.resp != nil {
		defer got.resp.Close()
	}
	if err == nil || firstCalls.Load() != 1 || slowCalls.Load() != 1 || got.err != nil || got.resp == nil || got.resp.ConnectionReused {
		t.Fatalf("timeout %v, calls %d, first response %v error %v", err, slowCalls.Load(), got.resp, got.err)
	}
	next, err := s.Do(ctx, request("GET", "/healthy"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if !next.ConnectionReused || next.ConnectionID != got.resp.ConnectionID || string(next.Body.Bytes()) != string(got.resp.Body.Bytes()) {
		t.Fatal("lost original connection")
	}
}

func TestHTTP2PartialTimeoutCause(t *testing.T) {
	for _, source := range []string{"context", "read timeout"} {
		t.Run(source, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "first")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			addr := srv.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol = "http/2"
			opts.InsecureTLS = true
			opts.ReadTimeout = 50 * time.Millisecond
			delay := 2 * time.Second
			if source == "context" {
				delay = 150 * time.Millisecond
				opts.ReadTimeout = time.Second
			}
			why := errors.New("caller time budget exhausted")
			ctx, cancel := context.WithTimeoutCause(context.Background(), delay, why)
			defer cancel()
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(ctx, request("GET", "/"), opts)
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if !resp.Incomplete || string(resp.Body.Bytes()) != "first" || !errors.Is(err, raw.ErrIncomplete) || !rawerrors.IsTimeoutError(err) || rawerrors.GetErrorType(err) != raw.ErrorTypeTimeout {
				t.Fatalf("partial timeout: %v, body %q", err, resp.Body.Bytes())
			}
			if errors.Is(err, context.DeadlineExceeded) != (source == "context") || errors.Is(err, why) != (source == "context") {
				t.Fatalf("timeout source %s: %v", source, err)
			}
		})
	}
}

func TestHTTP2HandshakeCancelCause(t *testing.T) {
	for _, stage := range []string{"tls", "upgrade", "settings"} {
		t.Run(stage, func(t *testing.T) {
			started := make(chan struct{})
			opts := peer(t, func(c net.Conn) error {
				switch stage {
				case "settings":
					preface := make([]byte, len(http2.ClientPreface))
					if _, err := io.ReadFull(c, preface); err != nil {
						return err
					}
					if string(preface) != http2.ClientPreface {
						return fmt.Errorf("invalid preface")
					}
					frame, err := http2.NewFramer(c, c).ReadFrame()
					if err != nil {
						return err
					}
					if _, ok := frame.(*http2.SettingsFrame); !ok {
						return fmt.Errorf("expected settings, got %T", frame)
					}
				default:
					var first [1]byte
					if _, err := io.ReadFull(c, first[:]); err != nil {
						return err
					}
				}
				close(started)
				_, err := io.Copy(io.Discard, c)
				return err
			})
			opts.Protocol = "http/2"
			if stage == "tls" {
				opts.Scheme = "https"
			}
			opts.HTTP2PriorKnowledge = stage == "settings"
			s := raw.NewSender()
			defer s.Close()
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			done := make(chan error, 1)
			go func() {
				resp, err := s.Do(ctx, request("GET", "/"), opts)
				if resp != nil {
					resp.Close()
				}
				done <- err
			}()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("handshake did not start")
			}
			reason := errors.New("batch stopped")
			cancel(reason)
			select {
			case err := <-done:
				if !errors.Is(err, reason) || !errors.Is(err, context.Canceled) || raw.IsTimeoutError(err) {
					t.Fatalf("unexpected cancellation %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("handshake remained blocked")
			}
		})
	}
}

func TestSenderHTTP2PoolSeparatesHealthPingPolicy(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.RemoteAddr)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol, opts.InsecureTLS, opts.ReuseConnection = "http/2", true, true
	sender := raw.NewSender()
	defer sender.Close()
	var addresses []string
	for _, disabled := range []bool{false, true, false, true} {
		opts.DisableHTTP2HealthPing = disabled
		resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
		if err != nil {
			t.Fatal(err)
		}
		addresses = append(addresses, string(resp.Body.Bytes()))
		resp.Close()
	}
	if addresses[0] == addresses[1] || addresses[0] != addresses[2] || addresses[1] != addresses[3] {
		t.Fatalf("server saw connections %v", addresses)
	}
}

func TestHTTP2InitialPeerSettingsError(t *testing.T) {
	for _, tc := range []struct {
		name string
		send func(*http2.Framer) error
		code http2.ErrCode
	}{
		{"ack before settings", (*http2.Framer).WriteSettingsAck, http2.ErrCodeProtocol},
		{"invalid initial window", func(fr *http2.Framer) error {
			return fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: 1 << 31})
		}, http2.ErrCodeFlowControl},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := peer(t, func(c net.Conn) error {
				if _, err := io.CopyN(io.Discard, c, int64(len(http2.ClientPreface))); err != nil {
					return err
				}
				fr := http2.NewFramer(c, c)
				if _, err := fr.ReadFrame(); err != nil {
					return err
				}
				if err := tc.send(fr); err != nil {
					return err
				}
				frame, err := fr.ReadFrame()
				if err != nil {
					return err
				}
				shutdown, ok := frame.(*http2.GoAwayFrame)
				if !ok || shutdown.ErrCode != tc.code {
					return fmt.Errorf("unexpected shutdown frame %v", frame)
				}
				return nil
			})
			opts.Protocol, opts.HTTP2PriorKnowledge = "http/2", true
			sender := raw.NewSender()
			defer sender.Close()
			resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
			var code http2.ConnectionError
			if resp != nil || raw.GetErrorType(err) != "protocol" || !errors.As(err, &code) || http2.ErrCode(code) != tc.code {
				t.Fatalf("response %v, type %q, cause %v", resp, raw.GetErrorType(err), err)
			}
		})
	}
}

func TestHTTP2ReadTimeoutAfterSlowWriter(t *testing.T) {
	const budget = 80 * time.Millisecond
	tail := bytes.Repeat([]byte{0, 255, 13, 10}, 32769)
	want := append([]byte("abc"), tail...)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	proceed := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(want)))
		io.WriteString(w, "abc")
		w.(http.Flusher).Flush()
		select {
		case <-proceed:
		case <-r.Context().Done():
			return
		}
		select {
		case <-time.After(budget / 4):
			w.Write(tail)
		case <-r.Context().Done():
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol, opts.InsecureTLS, opts.ReadTimeout = "http/2", true, budget
	opts.BodyMemLimit = 1024
	var dst bytes.Buffer
	opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
		n, err := dst.Write(p)
		if dst.Len() == 3 {
			time.Sleep(2 * budget)
			close(proceed)
		}
		return n, err
	})
	sender := raw.NewSender()
	defer sender.Close()
	resp, err := sender.Do(ctx, request("GET", "/"), opts)
	if resp != nil {
		defer resp.Close()
	}
	if err != nil || resp == nil || resp.Incomplete || resp.BodyWriterBytes != int64(len(want)) || !bytes.Equal(dst.Bytes(), want) || !resp.Body.IsSpilled() {
		t.Fatalf("delivered=%d error=%v", dst.Len(), err)
	}
	reader, err := resp.Body.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	got, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("stored bytes=%d err=%v", len(got), err)
	}
}

func TestHTTP2PoolSeparatesControlWriteBudgets(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.RemoteAddr)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol, opts.InsecureTLS, opts.ReuseConnection = "http/2", true, true
	sender := raw.NewSender()
	defer sender.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	var ids []uint64
	var addresses []string
	for _, timeout := range []time.Duration{0, 75 * time.Millisecond, time.Second, 75 * time.Millisecond} {
		opts.HTTP2ControlWriteTimeout = timeout
		resp, err := sender.Do(ctx, request(http.MethodGet, "/"), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Close()
		ids = append(ids, resp.ConnectionID)
		addresses = append(addresses, string(resp.Body.Bytes()))
	}
	if ids[0] == 0 || ids[1] == 0 || ids[0] == ids[1] || ids[0] != ids[2] || ids[1] != ids[3] ||
		addresses[0] == addresses[1] || addresses[0] != addresses[2] || addresses[1] != addresses[3] {
		t.Fatalf("connections %v, server peers %v", ids, addresses)
	}
}
