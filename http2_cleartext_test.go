package rawhttp_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"github.com/WhileEndless/go-rawhttp/pkg/client"
	h2client "github.com/WhileEndless/go-rawhttp/pkg/http2"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"golang.org/x/net/http2/hpack"
)

func TestHTTP2Cleartext(t *testing.T) {
	for _, prior := range []bool{true, false} {
		t.Run(fmt.Sprintf("prior=%v", prior), func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			probeSeen := make(chan struct{}, 1)
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests = append(requests, r.Method+" "+r.RequestURI)
				mu.Unlock()
				if r.Method == "OPTIONS" {
					select {
					case probeSeen <- struct{}{}:
					default:
					}
				}
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				fmt.Fprintf(w, "%s %s %x", r.Proto, r.Host, data)
			})
			server := httptest.NewServer(h2c.NewHandler(h, &http2.Server{}))
			defer server.Close()
			addr := server.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("http", addr.IP.String(), addr.Port)
			opts.Protocol = "http/2"
			opts.HTTP2PriorKnowledge = prior
			s := raw.NewSender()
			defer s.Close()
			req := []byte("POST /path?q=%2B HTTP/1.1\r\nHost: local.example\r\nContent-Length: 3\r\n\r\nA\x00B")
			resp, err := s.Do(context.Background(), req, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if string(resp.Body.Bytes()) != "HTTP/2.0 local.example 410042" {
				t.Fatalf("body: %q", resp.Body.Bytes())
			}
			if !prior {
				// The upgraded request on stream 1 and the POST on stream 3
				// have separate server handlers.
				select {
				case <-probeSeen:
				case <-time.After(time.Second):
					t.Fatal("upgrade probe did not reach the handler")
				}
			}
			mu.Lock()
			defer mu.Unlock()
			var posts, probes int
			for _, r := range requests {
				switch r {
				case "POST /path?q=%2B":
					posts++
				case "OPTIONS /":
					probes++
				default:
					t.Errorf("unexpected request %s", r)
				}
			}
			if posts != 1 || prior && probes != 0 || !prior && probes != 1 {
				t.Fatal(requests)
			}
		})
	}
}

func TestHTTP2PriorKnowledgePreface(t *testing.T) {
	opts := peer(t, func(c net.Conn) error {
		p := make([]byte, len(http2.ClientPreface))
		if _, err := io.ReadFull(c, p); err != nil {
			return err
		}
		if !bytes.Equal(p, []byte(http2.ClientPreface)) {
			return fmt.Errorf("unexpected cleartext preface %q", p)
		}
		return nil
	})
	opts.Protocol = "http/2"
	opts.HTTP2PriorKnowledge = true
	s := raw.NewSender()
	defer s.Close()
	if _, err := s.Do(context.Background(), request("GET", "/"), opts); err == nil {
		t.Fatal("expected EOF before settings")
	}
}

func TestHTTP2UpgradeDeclined(t *testing.T) {
	var requests []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method)
		mu.Unlock()
		fmt.Fprint(w, "h1")
	}))
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("http", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.EnableProtocolFallback = true
	s := raw.NewSender()
	defer s.Close()
	resp, err := s.Do(context.Background(), request("POST", "/create"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Close()
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(requests) != "[OPTIONS POST]" || string(resp.Body.Bytes()) != "h1" {
		t.Fatal(requests)
	}
}

func TestHTTP2UpgradeCancellation(t *testing.T) {
	started := make(chan struct{})
	opts := peer(t, func(c net.Conn) error {
		buf := make([]byte, 1024)
		if _, err := c.Read(buf); err != nil {
			return err
		}
		close(started)
		_, err := io.Copy(io.Discard, c)
		return err
	})
	opts.Protocol = "http/2"
	s := raw.NewSender()
	defer s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.Do(ctx, request("GET", "/"), opts); done <- err }()
	<-started
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancel returned success")
		}
	case <-time.After(time.Second):
		t.Fatal("upgrade read ignored cancellation")
	}
}

func TestHTTP2UpgradeBufferedSettings(t *testing.T) {
	opts := peer(t, func(c net.Conn) error {
		c.SetDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(c)
		req, err := http.ReadRequest(r)
		if err != nil {
			return err
		}
		defer req.Body.Close()
		if req.Method != http.MethodOptions {
			return fmt.Errorf("upgrade probe method %s", req.Method)
		}
		if _, err := io.WriteString(c, "HTTP/1.1 101 Switch"); err != nil {
			return err
		}
		var reply bytes.Buffer
		fmt.Fprintf(&reply, "ing Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\nX-Padding: %s\r\n\r\n", strings.Repeat("a", 1600))
		if err := http2.NewFramer(&reply, nil).WriteSettings(); err != nil {
			return err
		}
		if _, err := reply.WriteTo(c); err != nil {
			return err
		}
		preface := make([]byte, len(http2.ClientPreface))
		if _, err := io.ReadFull(r, preface); err != nil {
			return err
		}
		if string(preface) != http2.ClientPreface {
			return fmt.Errorf("incorrect client preface")
		}
		fr := http2.NewFramer(c, r)
		for {
			f, err := fr.ReadFrame()
			if err != nil {
				return err
			}
			switch f := f.(type) {
			case *http2.SettingsFrame:
				if !f.IsAck() {
					if err := fr.WriteSettingsAck(); err != nil {
						return err
					}
					if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, EndHeaders: true, EndStream: true, BlockFragment: []byte{0x88}}); err != nil {
						return err
					}
				}
			case *http2.HeadersFrame:
				if f.StreamID != 3 {
					return fmt.Errorf("first user stream %d", f.StreamID)
				}
				if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 3, EndHeaders: true, EndStream: true, BlockFragment: []byte{0x88}}); err != nil {
					return err
				}
				_, err := io.Copy(io.Discard, r)
				return err
			}
		}
	})
	opts.Protocol = "http/2"
	s := raw.NewSender()
	defer s.Close()
	resp, err := s.Do(context.Background(), request("GET", "/"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Close()
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
}

func TestHTTP2RequestTargetAtOrigin(t *testing.T) {
	server := httptest.NewServer(h2c.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s %s %s", r.Proto, r.Host, r.RequestURI)
	}), new(http2.Server)))
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("http", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.HTTP2PriorKnowledge = true
	s := raw.NewSender()
	defer s.Close()
	for _, tc := range []struct{ name, target, host, want string }{
		{"origin mixed-case host", "/x%2fy?q=%2B", "edge.test", "edge.test /x%2fy?q=%2B"},
		{"absolute", "http://edge.test:8080/x%2fy?q=%2B", "edge.test:8080", "edge.test:8080 /x%2fy?q=%2B"},
		{"empty path", "http://edge.test?", "", "edge.test /?"},
		{"IPv6", "http://[::1]:8080//echo?x=1&x=2", "[::1]:8080", "[::1]:8080 //echo?x=1&x=2"},
		{"origin fallback", "/", "", addr.String() + " /"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := "GET " + tc.target + " HTTP/1.1\r\n"
			if tc.host != "" {
				line += "hOsT: " + tc.host + "\r\n"
			}
			resp, err := s.Do(context.Background(), []byte(line+"\r\n"), opts)
			if resp != nil {
				defer resp.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := string(resp.Body.Bytes()); got != "HTTP/2.0 "+tc.want {
				t.Fatalf("server returned %d %q, want %q", resp.StatusCode, got, tc.want)
			}
		})
	}
}

func TestHTTP2GoAwayDrain(t *testing.T) {
	for _, mode := range []string{"rejected", "complete", "truncated", "reset"} {
		t.Run(mode, func(t *testing.T) {
			last := uint32(1)
			goAwayCode := http2.ErrCodeEnhanceYourCalm
			if mode == "reset" {
				goAwayCode = http2.ErrCodeNo
			}
			if mode == "rejected" {
				last = 0
			}
			opts := peer(t, func(c net.Conn) error {
				preface := make([]byte, len(http2.ClientPreface))
				if _, err := io.ReadFull(c, preface); err != nil {
					return err
				}
				fr := http2.NewFramer(c, c)
				if err := fr.WriteSettings(); err != nil {
					return err
				}
				for {
					f, err := fr.ReadFrame()
					if err != nil {
						return err
					}
					if _, ok := f.(*http2.HeadersFrame); ok {
						break
					}
				}
				if err := fr.WriteGoAway(last, goAwayCode, []byte("pause")); err != nil {
					return err
				}
				if mode == "reset" {
					return fr.WriteRSTStream(1, http2.ErrCodeCancel)
				}
				if last != 0 {
					if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, EndHeaders: true, BlockFragment: []byte{0x88}}); err != nil {
						return err
					}
					if err := fr.WriteData(1, mode == "complete", []byte("end")); err != nil {
						return err
					}
				}
				if mode == "truncated" {
					return nil
				}
				_, err := io.Copy(io.Discard, c)
				return err
			})
			opts.Protocol, opts.HTTP2PriorKnowledge, opts.ReuseConnection = "http/2", true, true
			s := raw.NewSender()
			defer s.Close()
			method := "POST"
			if mode == "reset" {
				method = "GET"
				opts.EnableProtocolFallback = true
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			resp, err := s.Do(ctx, request(method, "/"), opts)
			if resp != nil {
				defer resp.Close()
			}
			if mode == "complete" {
				if err != nil || resp == nil || string(resp.Body.Bytes()) != "end" {
					t.Fatalf("response %v, error %v", resp, err)
				}
			} else {
				var goAway http2.GoAwayError
				if !errors.As(err, &goAway) || goAway.ErrCode != goAwayCode || goAway.LastStreamID != last || goAway.DebugData != "pause" {
					t.Fatalf("GOAWAY: %v", err)
				}
				if mode == "reset" {
					var reset http2.StreamError
					if !errors.As(err, &reset) || reset.Code != http2.ErrCodeCancel || reset.StreamID != 1 {
						t.Fatalf("lost stream reset: %v", err)
					}
				}
				if mode == "truncated" && (resp == nil || string(resp.Body.Bytes()) != "end" || !errors.Is(err, raw.ErrIncomplete)) {
					t.Fatalf("partial response %v, error %v", resp, err)
				}
			}
			done := make(chan error, 1)
			go func() { done <- s.Close() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("Close waited for the draining peer")
			}
		})
	}
}

func TestHTTP2TransportCloseDuringExchange(t *testing.T) {
	for _, stage := range []string{"waiting for settings", "dedicated response", "pooled response"} {
		t.Run(stage, func(t *testing.T) {
			waiting := make(chan struct{})
			opts := peer(t, func(c net.Conn) error {
				if _, err := io.CopyN(io.Discard, c, int64(len(http2.ClientPreface))); err != nil {
					return err
				}
				fr := http2.NewFramer(c, c)
				if stage != "waiting for settings" {
					if err := fr.WriteSettings(); err != nil {
						return err
					}
					for {
						f, err := fr.ReadFrame()
						if err != nil {
							return err
						}
						if _, ok := f.(*http2.HeadersFrame); ok {
							break
						}
					}
				}
				close(waiting)
				_, err := io.Copy(io.Discard, c)
				return err
			})
			conf := h2client.DefaultOptions()
			conf.HTTP2PriorKnowledge = true
			conf.ReuseConnection = stage == "pooled response"
			c := h2client.NewClient(conf)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := c.DoWithOptions(ctx, request("GET", "/"), opts.Host, opts.Port, "http", conf)
				result <- err
			}()
			select {
			case <-waiting:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			closed := make(chan error, 2)
			for range 2 {
				go func() { closed <- c.Close() }()
			}
			for _, event := range []struct {
				name string
				ch   <-chan error
			}{{"Close", closed}, {"Close", closed}, {"request", result}} {
				select {
				case err := <-event.ch:
					if event.name == "Close" && err != nil || event.name == "request" && !errors.Is(err, net.ErrClosed) {
						t.Fatalf("%s: %v", event.name, err)
					}
				case <-time.After(time.Second):
					t.Fatalf("%s blocked", event.name)
				}
			}
			_, err := c.DoWithOptions(ctx, request("GET", "/"), opts.Host, opts.Port, "http", conf)
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("request after Close: %v", err)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHTTP2PoolStreamCounts(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.ReuseConnection, opts.InsecureTLS = true, true
	c := raw.NewSender()
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 2)
	for range 2 {
		go func() {
			resp, err := c.Do(ctx, request("GET", "/"), opts)
			if resp != nil {
				resp.Close()
			}
			done <- err
		}()
	}
	for range 2 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	check := func(active int) {
		t.Helper()
		stats := c.HTTP2PoolStats()
		if stats.ActiveConnections != 1 || stats.TotalStreams != 2 {
			t.Fatalf("pool stats %+v, want one connection with two streams created", stats)
		}
		for _, conn := range stats.Connections {
			if conn.StreamsActive != active || conn.StreamsTotal != 2 || conn.Address != addr.String() {
				t.Fatalf("connection stats %+v, want %d active and two created", conn, active)
			}
		}
	}
	check(2)
	for i := 1; i >= 0; i-- {
		select {
		case release <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		check(i)
	}
}

func TestHTTP2PoolChecksClientIdentityFiles(t *testing.T) {
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := h2client.DefaultOptions()
	opts.InsecureTLS, opts.ReuseConnection = true, true
	tr := h2client.NewTransport(opts)
	defer tr.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := tr.Connect(ctx, addr.IP.String(), addr.Port, "https", opts); err != nil {
		t.Fatal(err)
	}
	changed := *opts
	changed.ClientCertFile = "certificate-without-key.pem"
	conn, err := tr.Connect(ctx, addr.IP.String(), addr.Port, "https", &changed)
	if conn != nil || raw.GetErrorType(err) != "tls" {
		t.Fatalf("reused connection despite incomplete identity: %t, %v", conn != nil, err)
	}
}

func TestHTTP2AdvertisedFrameSize(t *testing.T) {
	for _, size := range []uint32{0, 16384, 65536, 16777215} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			observed := make(chan uint32, 1)
			opts := peer(t, func(c net.Conn) error {
				if _, err := io.CopyN(io.Discard, c, int64(len(http2.ClientPreface))); err != nil {
					return err
				}
				fr := http2.NewFramer(c, c)
				frame, err := fr.ReadFrame()
				if err != nil {
					return err
				}
				settings, ok := frame.(*http2.SettingsFrame)
				if !ok {
					return fmt.Errorf("first frame %T", frame)
				}
				value, present := settings.Value(http2.SettingMaxFrameSize)
				if !present {
					value = 16384
				}
				observed <- value
				if err := fr.WriteSettings(); err != nil {
					return err
				}
				for {
					f, err := fr.ReadFrame()
					if err != nil {
						return err
					}
					if h, ok := f.(*http2.HeadersFrame); ok {
						return fr.WriteHeaders(http2.HeadersFrameParam{StreamID: h.StreamID, EndHeaders: true, EndStream: true, BlockFragment: []byte{0x88}})
					}
				}
			})
			conf := h2client.DefaultOptions()
			conf.MaxFrameSize, conf.HTTP2PriorKnowledge = size, true
			c := h2client.NewClient(conf)
			defer c.Close()
			_, err := c.DoWithOptions(context.Background(), request("GET", "/"), opts.Host, opts.Port, "http", conf)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := <-observed, max(size, 16384); got != want {
				t.Fatalf("peer observed %d, want %d", got, want)
			}
		})
	}
}

func TestHTTP2RejectsInvalidSettingsBeforeDial(t *testing.T) {
	var accepted atomic.Int32
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			accepted.Add(1)
		}
	}
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	for _, field := range []string{"small frame", "large frame", "window"} {
		t.Run(field, func(t *testing.T) {
			conf := h2client.DefaultOptions()
			switch field {
			case "small frame":
				conf.MaxFrameSize = 16383
			case "large frame":
				conf.MaxFrameSize = 1 << 24
			case "window":
				conf.InitialWindowSize = 1 << 31
			}
			tr := h2client.NewTransport(conf)
			defer tr.Close()
			for _, supplied := range []*h2client.Options{nil, conf} {
				_, err := tr.Connect(context.Background(), addr.IP.String(), addr.Port, "https", supplied)
				if raw.GetErrorType(err) != "validation" {
					t.Fatalf("invalid settings error: %v", err)
				}
			}
		})
	}
	if n := accepted.Load(); n != 0 {
		t.Fatalf("server accepted %d connections", n)
	}
}

func TestHTTP2ResponseFrameLimit(t *testing.T) {
	for _, tc := range []struct {
		limit  uint32
		size   int
		reject bool
	}{{0, 16384, false}, {0, 16385, true}, {32768, 32768, false}, {32768, 32769, true}} {
		t.Run(fmt.Sprintf("%d/%d", tc.limit, tc.size), func(t *testing.T) {
			payload := bytes.Repeat([]byte{0xa5}, tc.size)
			opts := peer(t, func(c net.Conn) error {
				if _, err := io.CopyN(io.Discard, c, int64(len(http2.ClientPreface))); err != nil {
					return err
				}
				fr := http2.NewFramer(c, c)
				if err := fr.WriteSettings(); err != nil {
					return err
				}
				for {
					f, err := fr.ReadFrame()
					if err != nil {
						return err
					}
					if h, ok := f.(*http2.HeadersFrame); ok {
						if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: h.StreamID, EndHeaders: true, BlockFragment: []byte{0x88}}); err != nil {
							return err
						}
						if err := fr.WriteData(h.StreamID, true, payload); err != nil {
							return err
						}
						_, err := io.Copy(io.Discard, c)
						// Closing a socket with unread frame payload may reset TCP.
						if tc.reject && errors.Is(err, syscall.ECONNRESET) {
							return nil
						}
						return err
					}
				}
			})
			opts.Protocol, opts.HTTP2PriorKnowledge = "http/2", true
			opts.HTTP2Settings = &client.HTTP2Settings{MaxFrameSize: tc.limit, InitialWindowSize: 65535, MaxHeaderListSize: 1 << 16}
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if tc.reject {
				if !errors.Is(err, http2.ErrFrameTooLarge) || !errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "protocol" || resp.StatusCode != 200 || resp.BodyBytes != 0 {
					t.Fatalf("status %d, stored %d, error %v", resp.StatusCode, resp.BodyBytes, err)
				}
			} else if err != nil || !bytes.Equal(resp.Body.Bytes(), payload) {
				t.Fatalf("stored %d, error %v", resp.BodyBytes, err)
			}
		})
	}
}

func TestHTTP2RequestFrameSizeOnReuse(t *testing.T) {
	const large = 32768
	body := bytes.Repeat([]byte{0, 255, 2}, 8000)
	header := strings.Repeat("z", 50000)
	opts := peer(t, func(c net.Conn) error {
		if _, err := io.CopyN(io.Discard, c, int64(len(http2.ClientPreface))); err != nil {
			return err
		}
		fr := http2.NewFramer(c, c)
		dec := hpack.NewDecoder(4096, nil)
		if err := fr.WriteSettings(http2.Setting{ID: http2.SettingMaxFrameSize, Val: large}); err != nil {
			return err
		}
		for _, limit := range []int{large, 16384} {
			var block, payload bytes.Buffer
			var id uint32
			var headSize, dataSize int
			for {
				f, err := fr.ReadFrame()
				if err != nil {
					return err
				}
				switch f := f.(type) {
				case *http2.HeadersFrame:
					id = f.StreamID
					headSize = int(f.Length)
					block.Write(f.HeaderBlockFragment())
				case *http2.ContinuationFrame:
					if int(f.Length) > limit {
						return fmt.Errorf("continuation size %d exceeds %d", f.Length, limit)
					}
					block.Write(f.HeaderBlockFragment())
				case *http2.DataFrame:
					dataSize = max(dataSize, len(f.Data()))
					payload.Write(f.Data())
					if f.StreamEnded() {
						goto complete
					}
				}
			}
		complete:
			fields, err := dec.DecodeFull(block.Bytes())
			if err != nil {
				return err
			}
			var gotHeader string
			for _, field := range fields {
				if field.Name == "x-long" {
					gotHeader = field.Value
				}
			}
			if headSize != limit || dataSize != min(limit, len(body)) || !bytes.Equal(body, payload.Bytes()) || gotHeader != header {
				return fmt.Errorf("limit %d: first HEADERS %d, largest DATA %d, header bytes %d, body bytes %d", limit, headSize, dataSize, len(gotHeader), payload.Len())
			}
			if limit == large {
				if err := fr.WriteSettings(http2.Setting{ID: http2.SettingMaxFrameSize, Val: 16384}); err != nil {
					return err
				}
			}
			if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, EndHeaders: true, EndStream: true, BlockFragment: []byte{0x89}}); err != nil {
				return err
			}
		}
		_, err := io.Copy(io.Discard, c)
		return err
	})
	opts.Protocol, opts.HTTP2PriorKnowledge, opts.ReuseConnection = "http/2", true, true
	s := raw.NewSender()
	defer s.Close()
	req := append([]byte(fmt.Sprintf("POST / HTTP/1.1\r\nHost: localhost\r\nX-Long: %s\r\nContent-Length: %d\r\n\r\n", header, len(body))), body...)
	for range 2 {
		resp, err := s.Do(context.Background(), req, opts)
		if err != nil {
			t.Fatal(err)
		}
		resp.Close()
	}
}

func TestHTTP2IndependentHeaderTables(t *testing.T) {
	const fieldValue = "repeatable-request-header-value"
	for _, peerDisables := range []bool{false, true} {
		t.Run(fmt.Sprintf("peerDisables=%t", peerDisables), func(t *testing.T) {
			var sizes [2]int
			opts := peer(t, func(c net.Conn) error {
				if _, err := io.CopyN(io.Discard, c, int64(len(http2.ClientPreface))); err != nil {
					return err
				}
				fr := http2.NewFramer(c, c)
				f, err := fr.ReadFrame()
				if err != nil {
					return err
				}
				settings, ok := f.(*http2.SettingsFrame)
				if !ok {
					return fmt.Errorf("initial frame %T", f)
				}
				if size, present := settings.Value(http2.SettingHeaderTableSize); !present || size != 0 {
					return fmt.Errorf("client response table size %d, present %t", size, present)
				}
				var offered []http2.Setting
				if peerDisables {
					offered = append(offered, http2.Setting{ID: http2.SettingHeaderTableSize, Val: 0})
				}
				if err := fr.WriteSettings(offered...); err != nil {
					return err
				}
				decoder := hpack.NewDecoder(4096, nil)
				if peerDisables {
					decoder.SetAllowedMaxDynamicTableSize(0)
				}
				fieldCount := 0
				for i := range sizes {
					for {
						f, err := fr.ReadFrame()
						if err != nil {
							return err
						}
						h, ok := f.(*http2.HeadersFrame)
						if !ok {
							continue
						}
						fields, err := decoder.DecodeFull(h.HeaderBlockFragment())
						if err != nil {
							return err
						}
						found := false
						for _, field := range fields {
							if field.Name == "x-repeat" && field.Value == fieldValue {
								found = true
							}
						}
						if !found {
							return fmt.Errorf("request %d missing X-Repeat", i)
						}
						fieldCount = len(fields)
						sizes[i] = len(h.HeaderBlockFragment())
						if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: h.StreamID, EndHeaders: true, EndStream: true, BlockFragment: []byte{0x89}}); err != nil {
							return err
						}
						break
					}
				}
				// Each of these indexed fields fits in one byte on the second request.
				t.Logf("header block bytes %v, fields %d", sizes, fieldCount)
				if (sizes[1] == fieldCount) == peerDisables {
					return fmt.Errorf("request header block sizes %v, peer disabled table %t", sizes, peerDisables)
				}
				_, err = io.Copy(io.Discard, c)
				return err
			})
			opts.Protocol, opts.HTTP2PriorKnowledge, opts.ReuseConnection = "http/2", true, true
			opts.HTTP2Settings = &client.HTTP2Settings{HeaderTableSize: 0, MaxHeaderListSize: 65536}
			s := raw.NewSender()
			defer s.Close()
			req := []byte("GET / HTTP/1.1\r\nHost: localhost\r\nX-Repeat: " + fieldValue + "\r\n\r\n")
			for range 2 {
				resp, err := s.Do(context.Background(), req, opts)
				if err != nil {
					t.Fatal(err)
				}
				resp.Close()
			}
		})
	}
}

func TestHTTP2CredentialFieldsOnWire(t *testing.T) {
	opts := peer(t, func(c net.Conn) error {
		if _, err := io.CopyN(io.Discard, c, int64(len(http2.ClientPreface))); err != nil {
			return err
		}
		fr := http2.NewFramer(c, c)
		fr.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
		if err := fr.WriteSettings(); err != nil {
			return err
		}
		for completed := 0; completed < 2; {
			f, err := fr.ReadFrame()
			if err != nil {
				return err
			}
			h, ok := f.(*http2.MetaHeadersFrame)
			if !ok {
				continue
			}
			want := map[string]string{"authorization": "Bearer fixture", "cookie": "id=fixture", "proxy-authorization": "Basic fixture", "x-public": "ordinary"}
			for _, field := range h.Fields {
				value, ok := want[field.Name]
				if !ok {
					continue
				}
				if field.Value != value || field.Sensitive != (field.Name != "x-public") {
					return fmt.Errorf("request %d: incorrect value or indexing flag for %s (sensitive=%t)", completed, field.Name, field.Sensitive)
				}
				delete(want, field.Name)
			}
			if len(want) != 0 {
				return fmt.Errorf("request %d missing %d fields", completed, len(want))
			}
			if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: h.StreamID, EndHeaders: true, EndStream: true, BlockFragment: []byte{0x89}}); err != nil {
				return err
			}
			completed++
		}
		_, err := io.Copy(io.Discard, c)
		return err
	})
	opts.Protocol, opts.HTTP2PriorKnowledge, opts.ReuseConnection = "http/2", true, true
	opts.ConnTimeout = time.Second
	s := raw.NewSender()
	defer s.Close()
	req := []byte("GET / HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer fixture\r\nCOOKIE: id=fixture\r\nProxy-Authorization: Basic fixture\r\nX-Public: ordinary\r\n\r\n")
	for range 2 {
		resp, err := s.Do(context.Background(), req, opts)
		if err != nil {
			t.Fatal(err)
		}
		resp.Close()
	}
}

func TestHTTP2OrderedRequestFieldsOnWire(t *testing.T) {
	opts := peer(t, func(c net.Conn) error {
		if _, err := io.CopyN(io.Discard, c, int64(len(http2.ClientPreface))); err != nil {
			return err
		}
		fr := http2.NewFramer(c, c)
		fr.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
		if err := fr.WriteSettings(); err != nil {
			return err
		}
		wantHead := []hpack.HeaderField{
			{Name: "x-test", Value: "first"},
			{Name: "authorization", Value: "Bearer local-fixture", Sensitive: true},
			{Name: "x-test", Value: "second continued: value"},
			{Name: "te", Value: "trailers"},
		}
		wantTail := []hpack.HeaderField{
			{Name: "x-end", Value: "first"},
			{Name: "x-other", Value: "middle"},
			{Name: "x-end", Value: "second"},
		}
		var payload []byte
		opened := false
		for {
			frame, err := fr.ReadFrame()
			if err != nil {
				return err
			}
			switch f := frame.(type) {
			case *http2.MetaHeadersFrame:
				if !opened {
					if f.StreamEnded() || !slices.Equal(f.RegularFields(), wantHead) {
						return fmt.Errorf("opening fields: %v", f.Fields)
					}
					opened = true
					continue
				}
				if !f.StreamEnded() || !slices.Equal(f.Fields, wantTail) || string(payload) != "a\x00b" {
					return fmt.Errorf("trailers: %v, payload: %q", f.Fields, payload)
				}
				if err := fr.WriteHeaders(http2.HeadersFrameParam{
					StreamID: f.StreamID, EndHeaders: true, EndStream: true, BlockFragment: []byte{0x89},
				}); err != nil {
					return err
				}
				_, err = io.Copy(io.Discard, c)
				return err
			case *http2.DataFrame:
				payload = append(payload, f.Data()...)
			}
		}
	})
	opts.Protocol, opts.HTTP2PriorKnowledge = "http/2", true
	sender := raw.NewSender()
	defer sender.Close()
	req := []byte("POST / HTTP/1.1\r\nHost: localhost\r\nX-Test: first\r\nAuthorization: Bearer local-fixture\r\n" +
		"x-test: second\r\n continued: value\r\nX-Hop: ignored\r\nConnection: x-hop\r\n" +
		"TE: gzip\r\nTE: trailers\r\nTransfer-Encoding: chunked\r\n\r\n" +
		"3\r\na\x00b\r\n0\r\nX-End: first\r\nX-Other: middle\r\nx-end: second\r\n\r\n")
	resp, err := sender.Do(context.Background(), req, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status=%d", resp.StatusCode)
	}
}

func TestHTTP2AdvertisedConcurrency(t *testing.T) {
	for _, limit := range []uint32{0, 7, 100} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			opts := peer(t, func(c net.Conn) error {
				if _, err := io.CopyN(io.Discard, c, int64(len(http2.ClientPreface))); err != nil {
					return err
				}
				fr := http2.NewFramer(c, c)
				if err := fr.WriteSettings(); err != nil {
					return err
				}
				f, err := fr.ReadFrame()
				if err != nil {
					return err
				}
				settings, ok := f.(*http2.SettingsFrame)
				if !ok {
					return fmt.Errorf("first frame %T", f)
				}
				got, present := settings.Value(http2.SettingMaxConcurrentStreams)
				if got != limit || present != (limit != 0) {
					return fmt.Errorf("received limit %d, present %t, configured %d", got, present, limit)
				}
				for {
					f, err := fr.ReadFrame()
					if err != nil {
						return err
					}
					if h, ok := f.(*http2.HeadersFrame); ok {
						return fr.WriteHeaders(http2.HeadersFrameParam{StreamID: h.StreamID, EndHeaders: true, EndStream: true, BlockFragment: []byte{0x89}})
					}
				}
			})
			opts.Protocol, opts.HTTP2PriorKnowledge = "http/2", true
			opts.HTTP2Settings = &client.HTTP2Settings{MaxConcurrentStreams: limit, MaxHeaderListSize: 65536}
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if resp.StatusCode != 204 {
				t.Fatal(resp.StatusCode)
			}
		})
	}
}

func TestHTTP2ConcurrencySettingPoolIsolation(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Peer", r.RemoteAddr)
		w.WriteHeader(204)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol, opts.ReuseConnection, opts.InsecureTLS = "http/2", true, true
	s := raw.NewSender()
	defer s.Close()
	peers := make(map[uint32]string)
	for _, n := range []uint32{7, 11, 7, 11} {
		opts.HTTP2Settings = &client.HTTP2Settings{MaxConcurrentStreams: n, MaxHeaderListSize: 65536}
		resp, err := s.Do(context.Background(), request("GET", "/"), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Close()
		values := resp.HeaderValues("X-Peer")
		if len(values) != 1 || values[0] == "" {
			t.Fatal("missing peer address")
		}
		if previous := peers[n]; previous != "" && previous != values[0] {
			t.Fatalf("limit %d used %s then %s", n, previous, values[0])
		}
		peers[n] = values[0]
	}
	if peers[7] == peers[11] {
		t.Fatal("distinct settings used the same connection")
	}
}

func TestHTTP2GoAwayReplay(t *testing.T) {
	for _, tc := range []struct {
		code         http2.ErrCode
		disableRetry bool
	}{
		{http2.ErrCodeNo, false}, {http2.ErrCodeNo, true}, {http2.ErrCodeProtocol, false}, {http2.ErrCodeEnhanceYourCalm, false},
	} {
		code := tc.code
		t.Run(fmt.Sprintf("%s/disableRetry=%t", code, tc.disableRetry), func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			done := make(chan error, 1)
			go func() {
				for {
					conn, err := ln.Accept()
					if errors.Is(err, net.ErrClosed) {
						done <- nil
						return
					}
					if err != nil {
						done <- err
						return
					}
					err = serveGoAwayAttempt(conn, code, &requests)
					if err != nil {
						done <- err
						return
					}
				}
			}()
			defer func() {
				ln.Close()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			addr := ln.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("http", addr.IP.String(), addr.Port)
			opts.Protocol, opts.HTTP2PriorKnowledge, opts.ReuseConnection = "http/2", true, true
			opts.EnableProtocolFallback = code != http2.ErrCodeNo
			opts.DisableStaleRetry = tc.disableRetry
			sender := raw.NewSender()
			defer sender.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			resp, err := sender.Do(ctx, request("GET", "/"), opts)
			if resp != nil {
				defer resp.Close()
			}
			if code == http2.ErrCodeNo && !tc.disableRetry {
				if err != nil || resp == nil || resp.StatusCode != 200 || requests.Load() != 2 {
					t.Fatalf("clean shutdown: response %v err %v requests %d", resp, err, requests.Load())
				}
				return
			}
			var peerErr http2.GoAwayError
			if resp != nil || !errors.As(err, &peerErr) || peerErr.ErrCode != code || requests.Load() != 1 {
				t.Fatalf("peer rejection: received response=%t error=%v requests=%d", resp != nil, err, requests.Load())
			}
		})
	}
}

func serveGoAwayAttempt(conn net.Conn, code http2.ErrCode, requests *atomic.Int32) error {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	preface := make([]byte, len(http2.ClientPreface))
	if _, err := io.ReadFull(conn, preface); err != nil {
		return err
	}
	if string(preface) != http2.ClientPreface {
		return fmt.Errorf("unexpected protocol on new connection")
	}
	fr := http2.NewFramer(conn, conn)
	if err := fr.WriteSettings(); err != nil {
		return err
	}
	for {
		frame, err := fr.ReadFrame()
		if err != nil {
			return err
		}
		if head, ok := frame.(*http2.HeadersFrame); ok {
			if requests.Add(1) == 1 {
				return fr.WriteGoAway(0, code, []byte("connection closed before response complete"))
			}
			return fr.WriteHeaders(http2.HeadersFrameParam{StreamID: head.StreamID, EndHeaders: true, EndStream: true, BlockFragment: []byte{0x88}})
		}
	}
}

func TestHTTP2CompatibilityRetry(t *testing.T) {
	for _, tc := range []struct {
		name             string
		upgrade, enabled bool
	}{
		{"upgrade strict", true, false},
		{"upgrade retry direct", true, true},
		{"http11 required strict", false, false},
		{"http11 required fallback", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var serverTLS *tls.Config
			var roots *x509.CertPool
			if !tc.upgrade {
				fixture := httptest.NewTLSServer(http.NotFoundHandler())
				serverTLS = fixture.TLS.Clone()
				roots = x509.NewCertPool()
				roots.AddCert(fixture.Certificate())
				fixture.Close()
			}
			done := make(chan error, 1)
			go func() { done <- serveCompatibilityRetry(ln, serverTLS, tc.enabled) }()
			defer func() {
				ln.Close()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			addr := ln.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("http", addr.IP.String(), addr.Port)
			if serverTLS != nil {
				opts.Scheme = "https"
				opts.TLSConfig = &tls.Config{RootCAs: roots}
			}
			opts.Protocol = "http/2"
			opts.HTTP2PriorKnowledge = !tc.upgrade
			opts.DisableStaleRetry = true
			opts.RetryH2CUpgradeWithPriorKnowledge = tc.upgrade && tc.enabled
			opts.EnableProtocolFallback = !tc.upgrade && tc.enabled
			sender := raw.NewSender()
			defer sender.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			resp, err := sender.Do(ctx, request("GET", "/"), opts)
			if resp != nil {
				defer resp.Close()
			}
			if tc.enabled {
				proto := "HTTP/1.1"
				if tc.upgrade {
					proto = "HTTP/2"
				}
				if err != nil || resp == nil || resp.StatusCode != 200 || resp.HTTPVersion != proto {
					t.Fatalf("expected %s 200: response=%v error=%v", proto, resp, err)
				}
			} else {
				var goAway http2.GoAwayError
				var reset http2.StreamError
				if resp != nil || (tc.upgrade && (!errors.As(err, &goAway) || goAway.LastStreamID != 1)) ||
					(!tc.upgrade && (!errors.As(err, &reset) || reset.Code != http2.ErrCodeHTTP11Required)) {
					t.Fatalf("strict protocol: response=%v error=%v", resp, err)
				}
			}
		})
	}
}

func serveCompatibilityRetry(ln net.Listener, serverTLS *tls.Config, retry bool) error {
	upgrade := serverTLS == nil
	first, err := ln.Accept()
	if err != nil {
		return err
	}
	defer first.Close()
	first.SetDeadline(time.Now().Add(3 * time.Second))
	if !upgrade {
		cfg := serverTLS.Clone()
		cfg.NextProtos = []string{"h2"}
		conn := tls.Server(first, cfg)
		if err := conn.Handshake(); err != nil {
			return err
		}
		if conn.ConnectionState().NegotiatedProtocol != "h2" {
			return fmt.Errorf("expected h2 ALPN on first connection")
		}
		first = conn
	}
	reader := bufio.NewReader(first)
	if upgrade {
		if err := readMethod(reader, "OPTIONS"); err != nil {
			return err
		}
		if _, err := io.WriteString(first, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"); err != nil {
			return err
		}
	}
	preface := make([]byte, len(http2.ClientPreface))
	if _, err := io.ReadFull(reader, preface); err != nil {
		return err
	}
	if string(preface) != http2.ClientPreface {
		return fmt.Errorf("unexpected HTTP/2 preface %q", preface)
	}
	fr := http2.NewFramer(first, reader)
	if err := fr.WriteSettings(); err != nil {
		return err
	}
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			return err
		}
		head, ok := f.(*http2.HeadersFrame)
		if !ok {
			continue
		}
		if upgrade {
			err = fr.WriteGoAway(1, http2.ErrCodeNo, nil)
		} else {
			err = fr.WriteRSTStream(head.StreamID, http2.ErrCodeHTTP11Required)
		}
		if err != nil {
			return err
		}
		break
	}
	if !retry {
		return nil
	}
	second, err := ln.Accept()
	if err != nil {
		return err
	}
	defer second.Close()
	if upgrade {
		var requests atomic.Int32
		requests.Store(1)
		return serveGoAwayAttempt(second, http2.ErrCodeNo, &requests)
	}
	second.SetDeadline(time.Now().Add(3 * time.Second))
	cfg := serverTLS.Clone()
	cfg.NextProtos = []string{"http/1.1"}
	conn := tls.Server(second, cfg)
	if err := conn.Handshake(); err != nil {
		return err
	}
	if err := readMethod(bufio.NewReader(conn), "GET"); err != nil {
		return err
	}
	_, err = io.WriteString(conn, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
	return err
}
