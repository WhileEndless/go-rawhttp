package rawhttp_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func TestHTTP2ConnectAuthorityForm(t *testing.T) {
	const authority = "[2001:db8::1]:443"
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.ProtoMajor != 2 || req.Method != http.MethodConnect || req.Host != authority || req.RequestURI != authority {
			t.Errorf("request=%s %s %s, host=%q", req.Method, req.RequestURI, req.Proto, req.Host)
		}
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "fixture refuses the tunnel")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	address := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", address.IP.String(), address.Port)
	opts.Protocol, opts.InsecureTLS = "http/2", true
	sender := raw.NewSender()
	defer sender.Close()
	input := []byte("CONNECT " + authority + " HTTP/1.1\r\n\r\n")
	resp, err := sender.Do(context.Background(), input, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Close()
	if resp.StatusCode != http.StatusForbidden || string(resp.Body.Bytes()) != "fixture refuses the tunnel" {
		t.Fatalf("status=%d, body=%q", resp.StatusCode, resp.Body.Bytes())
	}
}

func TestHTTP2OptionsTargets(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodOptions || req.ProtoMajor != 2 || req.Host != "api.example:8443" {
			t.Errorf("request=%s %s %s, host=%q", req.Method, req.RequestURI, req.Proto, req.Host)
		}
		io.WriteString(w, req.RequestURI)
	}))
	server.Config.DisableGeneralOptionsHandler = true
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol, opts.InsecureTLS = "http/2", true
	sender := raw.NewSender()
	defer sender.Close()
	for _, tc := range []struct{ target, want string }{
		{"*", "*"},
		{"https://api.example:8443", "*"},
		{"https://api.example:8443/", "/"},
		{"https://api.example:8443?", "/?"},
		{"https://api.example:8443?x=%2B", "/?x=%2B"},
		{"https://api.example:8443/item%2finfo", "/item%2finfo"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			host := "old.example"
			if tc.target == "*" {
				host = "api.example:8443"
			}
			req := []byte("OPTIONS " + tc.target + " HTTP/1.1\r\nHost: " + host + "\r\n\r\n")
			resp, err := sender.Do(context.Background(), req, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if resp.StatusCode != http.StatusOK || string(resp.Body.Bytes()) != tc.want {
				t.Fatalf("status=%d target=%q want=%q", resp.StatusCode, resp.Body.Bytes(), tc.want)
			}
		})
	}
}

func TestHTTP2CaptureMismatchedBodyOnWire(t *testing.T) {
	const first, last = "a\x00", "\xffb"
	firstRead := make(chan struct{})
	opts := peer(t, func(c net.Conn) error {
		if _, err := io.CopyN(io.Discard, c, int64(len(http2.ClientPreface))); err != nil {
			return err
		}
		fr := http2.NewFramer(c, c)
		if err := fr.WriteSettings(); err != nil {
			return err
		}
		var id uint32
		for id == 0 {
			f, err := fr.ReadFrame()
			if err != nil {
				return err
			}
			if h, ok := f.(*http2.HeadersFrame); ok {
				id = h.StreamID
			}
		}
		var block bytes.Buffer
		encoder := hpack.NewEncoder(&block)
		encoder.WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
		encoder.WriteField(hpack.HeaderField{Name: "content-length", Value: "1"})
		if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, EndHeaders: true, BlockFragment: block.Bytes()}); err != nil {
			return err
		}
		if err := fr.WriteData(id, false, []byte(first)); err != nil {
			return err
		}
		select {
		case <-firstRead:
		case <-time.After(2 * time.Second):
			return errors.New("client did not consume the first DATA frame")
		}
		if err := fr.WriteData(id, false, []byte(last)); err != nil {
			return err
		}
		block.Reset()
		encoder.WriteField(hpack.HeaderField{Name: "x-end", Value: "complete"})
		if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, EndHeaders: true, EndStream: true, BlockFragment: block.Bytes()}); err != nil {
			return err
		}
		_, err := io.Copy(io.Discard, c)
		return err
	})
	opts.Protocol, opts.HTTP2PriorKnowledge, opts.HTTP2CaptureMismatchedBody = "http/2", true, true
	opts.BodyMemLimit, opts.MaxResponseBodyBytes = 1, 4
	var sink bytes.Buffer
	opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
		if sink.Len() == 0 {
			close(firstRead)
		}
		return sink.Write(p)
	})
	sender := raw.NewSender()
	defer sender.Close()
	resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
	if resp == nil || !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, raw.ErrResponseContentLength) || raw.GetErrorType(err) != "protocol" {
		t.Fatalf("response=%v, error=%v", resp, err)
	}
	defer resp.Close()
	body, err := resp.Body.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil || string(got) != first+last || sink.String() != string(got) ||
		resp.BodyWriterBytes != 4 || !resp.Body.IsSpilled() ||
		!slices.Equal(resp.HeaderValues("Content-Length"), []string{"1"}) ||
		!slices.Equal(resp.TrailerValues("X-End"), []string{"complete"}) {
		t.Fatalf("body=%q, writer=%q, headers=%v, trailers=%v, error=%v", got, sink.String(), resp.Headers, resp.Trailers, err)
	}
}

func TestHTTP2ContinuedFields(t *testing.T) {
	const first = "id=first; Expires=Wed, 09 Jun 2027 10:18:14 GMT; Path=/"
	const second = "id=second; Path=/account; HttpOnly"
	large := strings.Repeat("abcdefgh12345678", 3000)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Hint", "early")
		w.WriteHeader(103)
		w.Header().Del("X-Hint")
		w.Header().Add("Set-Cookie", first)
		w.Header().Add("Set-Cookie", second)
		w.Header().Set("X-Many", large)
		w.Header().Set("Trailer", "X-End")
		w.Write([]byte("done"))
		w.Header().Set("X-End", "yes")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.InsecureTLS = true
	opts.Protocol = "http/2"
	s := raw.NewSender()
	defer s.Close()
	resp, err := s.Do(context.Background(), request("GET", "/"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Close()
	cookies := resp.HeaderValues("Set-Cookie")
	values := resp.Headers["x-many"]
	trailers := resp.TrailerValues("X-End")
	if len(resp.Informational) != 1 || resp.Informational[0].StatusCode != 103 || resp.Headers["x-hint"] != nil || len(cookies) != 2 || cookies[0] != first || cookies[1] != second || len(values) != 1 || values[0] != large || len(trailers) != 1 || trailers[0] != "yes" || resp.Headers["x-end"] != nil || string(resp.Body.Bytes()) != "done" {
		t.Fatal("HTTP/2 fields or payload changed")
	}
	if !slices.Equal(resp.Informational[0].HeaderValues("X-HINT"), []string{"early"}) {
		t.Fatal("informational header lookup failed")
	}
	r := bufio.NewReader(bytes.NewReader(resp.Raw.Bytes()))
	hint, err := http.ReadResponse(r, nil)
	if err != nil || hint.StatusCode != 103 || hint.Header.Get("X-Hint") != "early" {
		t.Fatalf("raw informational response: %v, %v", hint, err)
	}
	hint.Body.Close()
	final, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer final.Body.Close()
	data, err := io.ReadAll(final.Body)
	if err != nil || final.StatusCode != 200 || string(data) != "done" || final.Trailer.Get("X-End") != "yes" || !slices.Equal(final.Header.Values("Set-Cookie"), []string{first, second}) || resp.RawBytes != resp.Raw.Size() {
		t.Fatalf("raw final response status %d, body %q, trailers %v, error %v", final.StatusCode, data, final.Trailer, err)
	}

}

func TestHTTP2PartialResponseAtSender(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("X-Peer", r.RemoteAddr)
		w.Header().Set("X-Method", r.Method)
		if r.URL.Path == "/healthy" {
			_, _ = w.Write([]byte("complete"))
			return
		}
		w.Header().Set("Content-Length", "5")
		w.Header().Set("X-Origin", "fixture")
		_, _ = w.Write([]byte{'a', 0, 'b'})
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.InsecureTLS = true
	opts.EnableProtocolFallback = true
	opts.ReuseConnection = true
	s := raw.NewSender()
	defer s.Close()
	resp, err := s.Do(context.Background(), request("GET", "/"), opts)
	if resp == nil {
		t.Fatalf("missing partial response: %v", err)
	}
	defer resp.Close()
	if resp.Method != "GET" || strings.Join(resp.Headers["x-method"], ",") != "GET" {
		t.Errorf("API method %q, peer method %v", resp.Method, resp.Headers["x-method"])
	}
	if !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, io.ErrUnexpectedEOF) || !resp.Incomplete || resp.StatusCode != 200 || string(resp.Body.Bytes()) != "a\x00b" || resp.BodyBytes != 3 || resp.Headers["x-origin"][0] != "fixture" || calls.Load() != 1 {
		t.Fatalf("status=%d incomplete=%t body=%x requests=%d error=%v", resp.StatusCode, resp.Incomplete, resp.Body.Bytes(), calls.Load(), err)
	}
	next, err := s.Do(context.Background(), request("HeAd", "/healthy"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if next.Method != "HeAd" || strings.Join(next.Headers["x-method"], ",") != "HeAd" {
		t.Errorf("API method %q, peer method %v", next.Method, next.Headers["x-method"])
	}
	if string(next.Body.Bytes()) != "complete" || next.Headers["x-peer"][0] != resp.Headers["x-peer"][0] || calls.Load() != 2 {
		t.Fatal("second stream did not complete on the original connection")
	}

}

func TestHTTP2StoredResponse(t *testing.T) {
	const data = "stored body"
	var requests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); io.WriteString(w, data) }))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.InsecureTLS = true
	opts.BodyMemLimit = 1
	s := raw.NewSender()
	defer s.Close()
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "spill", true: "spill failure"}[fail], func(t *testing.T) {
			if fail {
				setResponseTempDir(t, t.TempDir()+"/absent")
			}
			before := requests.Load()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatalf("missing response: %v", err)
			}
			defer resp.Close()
			if requests.Load() != before+1 || resp.Raw.Size() != resp.RawBytes || !strings.HasSuffix(string(resp.Raw.Bytes()), data) {
				t.Fatal("request count or raw response mismatch")
			}
			if fail {
				if !errors.Is(err, raw.ErrIncomplete) || !resp.Incomplete || resp.BodyBytes != 0 {
					t.Fatalf("size %d incomplete %t error %v", resp.BodyBytes, resp.Incomplete, err)
				}
				return
			}
			if err != nil || !resp.Body.IsSpilled() || resp.BodyBytes != int64(len(data)) {
				t.Fatalf("size %d error %v", resp.BodyBytes, err)
			}
			r, err := resp.Body.Reader()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			b, err := io.ReadAll(r)
			if err != nil || string(b) != data {
				t.Fatalf("body %q error %v", b, err)
			}
		})
	}
}

func TestHTTP2LargeStoredResponse(t *testing.T) {
	dir := t.TempDir()
	setResponseTempDir(t, dir)
	payload := bytes.Repeat([]byte{0, 255, 10, 13, 128, 7, 9, 4}, 1<<20)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "X-End")
		const prefix = 256 << 10
		if _, err := w.Write(payload[:prefix]); err != nil {
			t.Error(err)
			return
		}
		w.(http.Flusher).Flush()
		// Withhold the remainder until the client has stored the entire prefix.
		deadline := time.Now().Add(3 * time.Second)
		for {
			files, err := filepath.Glob(filepath.Join(dir, "rawhttp-buffer-*.tmp"))
			if err != nil {
				t.Error(err)
				return
			}
			if len(files) == 1 {
				stat, err := os.Stat(files[0])
				if err == nil && stat.Size() == prefix {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Error("body did not spill before END_STREAM")
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		if _, err := w.Write(payload[prefix:]); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("X-End", "ok")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.InsecureTLS = true
	opts.BodyMemLimit = 64 << 10
	s := raw.NewSender()
	defer s.Close()
	resp, err := s.Do(context.Background(), request("GET", "/"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Close()
	if !resp.Body.IsSpilled() || !resp.Raw.IsSpilled() {
		t.Fatal("expected both response buffers on disk")
	}
	check := func(src io.Reader) {
		t.Helper()
		sum := sha256.New()
		n, err := io.Copy(sum, src)
		want := sha256.Sum256(payload)
		if err != nil || n != int64(len(payload)) || !bytes.Equal(sum.Sum(nil), want[:]) {
			t.Fatalf("body length %d, digest %x, error %v", n, sum.Sum(nil), err)
		}
	}
	body, err := resp.Body.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	check(body)
	stored, err := resp.Raw.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer stored.Close()
	message, err := http.ReadResponse(bufio.NewReader(stored), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer message.Body.Close()
	check(message.Body)
	if message.Trailer.Get("X-End") != "ok" {
		t.Fatalf("trailers %v", message.Trailer)
	}
}

func TestHTTP2ClosedAfterEarlyHints(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewUnstartedServer(nil)
	server.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){
		"h2": func(_ *http.Server, conn *tls.Conn, _ http.Handler) {
			defer conn.Close()
			preface := make([]byte, len(http2.ClientPreface))
			if _, err := io.ReadFull(conn, preface); err != nil || string(preface) != http2.ClientPreface {
				t.Errorf("client preface %q: %v", preface, err)
				return
			}
			fr := http2.NewFramer(conn, conn)
			if err := fr.WriteSettings(); err != nil {
				t.Error(err)
				return
			}
			for {
				frame, err := fr.ReadFrame()
				if err != nil {
					t.Error(err)
					return
				}
				switch f := frame.(type) {
				case *http2.SettingsFrame:
					if !f.IsAck() {
						if err := fr.WriteSettingsAck(); err != nil {
							t.Error(err)
							return
						}
					}
				case *http2.HeadersFrame:
					calls.Add(1)
					var block bytes.Buffer
					enc := hpack.NewEncoder(&block)
					for _, field := range []hpack.HeaderField{{Name: ":status", Value: "103"}, {Name: "link", Value: "</style.css>"}} {
						if err := enc.WriteField(field); err != nil {
							t.Error(err)
							return
						}
					}
					if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: f.StreamID, EndHeaders: true, BlockFragment: block.Bytes()}); err != nil {
						t.Error(err)
					}
					return
				}
			}
		},
	}
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.InsecureTLS = true
	opts.ReuseConnection = true
	opts.EnableProtocolFallback = true
	s := raw.NewSender()
	defer s.Close()
	resp, err := s.Do(context.Background(), request("GET", "/"), opts)
	if resp == nil {
		t.Fatalf("missing early hints after %d requests: %v", calls.Load(), err)
	}
	defer resp.Close()
	if !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, io.ErrUnexpectedEOF) || !resp.Incomplete || calls.Load() != 1 {
		t.Fatalf("incomplete %t, requests %d, error %v", resp.Incomplete, calls.Load(), err)
	}
	if resp.StatusCode != 0 || resp.StatusLine != "" || resp.BodyBytes != 0 || len(resp.Informational) != 1 ||
		resp.Informational[0].StatusCode != 103 || strings.Join(resp.Informational[0].Headers["link"], ",") != "</style.css>" {
		t.Fatalf("final status %q, hints %+v", resp.StatusLine, resp.Informational)
	}
	r := bufio.NewReader(bytes.NewReader(resp.Raw.Bytes()))
	info, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer info.Body.Close()
	if info.StatusCode != 103 || info.Header.Get("Link") != "</style.css>" || r.Buffered() != 0 {
		t.Fatalf("raw response %q", resp.Raw.Bytes())
	}
}

func TestRequestPreservesXScheme(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.TLS == nil || (r.ProtoMajor == 2) != (proto == "http/2") {
					t.Errorf("unexpected transport %s, TLS %t", r.Proto, r.TLS != nil)
				}
				got := r.Header.Values("X-Scheme")
				if len(got) != 2 || got[0] != "http" || got[1] != "app-tag" {
					t.Errorf("peer received X-Scheme %q", got)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			addr := server.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol = proto
			opts.InsecureTLS = true
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), []byte("GET / HTTP/1.1\r\nHost: localhost\r\nX-Scheme: http\r\nx-scheme: app-tag\r\n\r\n"), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if resp.StatusCode != 204 {
				t.Fatalf("status %d", resp.StatusCode)
			}
		})
	}
}

func TestHTTP2PeerResetDetails(t *testing.T) {
	const prefix = "a\x00\xff"
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/partial" {
			io.WriteString(w, prefix)
			w.(http.Flusher).Flush()
		}
		panic(http.ErrAbortHandler)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol, opts.InsecureTLS, opts.ReuseConnection = "http/2", true, true
	s := raw.NewSender()
	defer s.Close()
	for i, path := range []string{"/early", "/partial"} {
		resp, err := s.Do(context.Background(), request("GET", path), opts)
		if resp != nil {
			defer resp.Close()
		}
		var reset http2.StreamError
		if !errors.As(err, &reset) || reset.StreamID != uint32(1+2*i) || reset.Code != http2.ErrCodeInternal || raw.GetErrorType(err) != "protocol" {
			t.Fatalf("%s: reset %+v, error %v", path, reset, err)
		}
		if path == "/early" {
			if resp != nil || errors.Is(err, raw.ErrIncomplete) {
				t.Fatalf("unexpected early response: %v", err)
			}
		} else if resp == nil || resp.StatusCode != 200 || !errors.Is(err, raw.ErrIncomplete) || string(resp.Body.Bytes()) != prefix {
			t.Fatalf("partial response %+v, error %v", resp, err)
		}
	}
}

func TestStoredResponseInformationalLimit(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, value := range []string{"first", "second", "third"} {
			w.Header().Set("Link", value)
			w.WriteHeader(http.StatusEarlyHints)
		}
		w.Header().Del("Link")
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	s := raw.NewSender()
	defer s.Close()
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, limit := range []uint32{2, 3, 0} {
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol = proto
			opts.InsecureTLS = true
			opts.MaxInformationalResponses = limit
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			resp, err := s.Do(ctx, request("GET", "/"), opts)
			cancel()
			if resp == nil {
				t.Fatalf("%s limit %d missing response: %v", proto, limit, err)
			}
			defer resp.Close()
			count := 3
			if limit == 2 {
				count = 2
				if !errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "protocol" || resp.StatusCode != 0 {
					t.Fatalf("%s limit %d: status %d, error %v", proto, limit, resp.StatusCode, err)
				}
			} else if err != nil || resp.StatusCode != 204 {
				t.Fatalf("%s limit %d: status %d, error %v", proto, limit, resp.StatusCode, err)
			}
			if len(resp.Informational) != count {
				t.Fatalf("%s limit %d: %d hints", proto, limit, len(resp.Informational))
			}
			for i, h := range resp.Informational {
				key := "Link"
				if proto == "http/2" {
					key = "link"
				}
				want := []string{"first", "second", "third"}[i]
				if h.StatusCode != 103 || strings.Join(h.Headers[key], ",") != want {
					t.Fatalf("%s hint %d: %+v", proto, i, h)
				}
			}
		}
	}
}

func TestHTTP2ConcurrentCookieIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	peers := make(chan string, 2)
	sendBody := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("protocol %s", r.Proto)
		}
		if r.URL.Path == "/warm" {
			w.WriteHeader(204)
			return
		}
		key := r.URL.Path[1:]
		w.Header().Add("Set-Cookie", "id="+key+"; Path=/")
		w.Header().Add("Set-Cookie", "id="+key+"; Path=/account; HttpOnly")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		select {
		case peers <- r.RemoteAddr:
		case <-r.Context().Done():
			return
		}
		select {
		case <-sendBody:
			io.WriteString(w, key)
		case <-r.Context().Done():
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.InsecureTLS = true
	opts.Protocol = "http/2"
	opts.ReuseConnection = true
	sender := raw.NewSender()
	defer sender.Close()
	warm, err := sender.Do(ctx, request("GET", "/warm"), opts)
	if err != nil {
		t.Fatal(err)
	}
	id := warm.ConnectionID
	warm.Close()
	type outcome struct {
		key      string
		response *raw.Response
		err      error
	}
	results := make(chan outcome, 2)
	for _, key := range []string{"alpha", "beta"} {
		go func() {
			resp, err := sender.Do(ctx, request("GET", "/"+key), opts)
			results <- outcome{key, resp, err}
		}()
	}
	var firstPeer string
	for range 2 {
		select {
		case remote := <-peers:
			if firstPeer != "" && remote != firstPeer {
				t.Errorf("distinct HTTP/2 connections %q and %q", firstPeer, remote)
			}
			firstPeer = remote
		case <-ctx.Done():
			t.Fatal("both streams did not reach response headers")
		}
	}
	close(sendBody)
	for range 2 {
		r := <-results
		if r.err != nil || r.response == nil {
			t.Fatalf("stream %s: %v", r.key, r.err)
		}
		defer r.response.Close()
		want := []string{"id=" + r.key + "; Path=/", "id=" + r.key + "; Path=/account; HttpOnly"}
		if r.response.ConnectionID != id || !slices.Equal(r.response.HeaderValues("Set-Cookie"), want) || string(r.response.Body.Bytes()) != r.key {
			t.Fatalf("%s: connection %d, headers %v, body %q", r.key, r.response.ConnectionID, r.response.Headers, r.response.Body.Bytes())
		}
		view := textproto.NewReader(bufio.NewReader(bytes.NewReader(r.response.Raw.Bytes())))
		line, err := view.ReadLine()
		if err != nil || line != "HTTP/2 200 OK" {
			t.Fatalf("status line %q, error %v", line, err)
		}
		fields, err := view.ReadMIMEHeader()
		if err != nil || !slices.Equal(fields.Values("Set-Cookie"), want) {
			t.Fatalf("%s raw cookies %q, error %v", r.key, fields.Values("Set-Cookie"), err)
		}
	}
}

func TestStoredResponseCookies(t *testing.T) {
	const first = "id=one; Expires=Wed, 09 Jun 2027 10:18:14 GMT; Path=/"
	const second = "id=two; Path=/account; Secure; HttpOnly"
	const invalid = "missing-equals"
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			t.Error("unexpected outbound Cookie")
		}
		if r.URL.Path == "/empty" {
			w.WriteHeader(204)
			return
		}
		w.Header().Set("Set-Cookie", "interim=only")
		w.WriteHeader(103)
		w.Header().Del("Set-Cookie")
		for _, v := range []string{first, invalid, second} {
			w.Header().Add("Set-Cookie", v)
		}
		w.WriteHeader(204)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol = proto
			opts.InsecureTLS = true
			opts.ReuseConnection = true
			s := raw.NewSender()
			defer s.Close()
			for _, path := range []string{"/cookies", "/empty"} {
				resp, err := s.Do(context.Background(), request("GET", path), opts)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Close()
				got := resp.Cookies()
				if path == "/empty" {
					if len(got) != 0 {
						t.Fatalf("unexpected cookies %v", got)
					}
					continue
				}
				if !slices.Equal(resp.HeaderValues("Set-Cookie"), []string{first, invalid, second}) {
					t.Fatalf("raw headers: %v", resp.Headers)
				}
				if len(got) != 2 || got[0].Name != "id" || got[0].Value != "one" || got[0].Path != "/" ||
					!got[0].Expires.Equal(time.Date(2027, 6, 9, 10, 18, 14, 0, time.UTC)) ||
					got[1].Name != "id" || got[1].Value != "two" || got[1].Path != "/account" || !got[1].Secure || !got[1].HttpOnly {
					t.Fatalf("parsed cookies %v", got)
				}
			}
		})
	}
}

func TestDefaultHTTP2TransportSettings(t *testing.T) {
	first := raw.DefaultHTTP2TransportSettings()
	second := raw.DefaultHTTP2TransportSettings()
	if first == second || *first != *second {
		t.Fatal("expected independent settings with identical defaults")
	}
	if first.InitialWindowSize == 0 || first.MaxHeaderListSize == 0 {
		t.Fatal("expected positive default receive budgets")
	}
}

func TestHTTP2HeaderBudgetAcrossReuse(t *testing.T) {
	padding := strings.Repeat("v", 4096)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/large" {
			w.Header().Set("X-Padding", padding)
		}
		w.Header().Set("X-Connection", r.RemoteAddr)
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol, opts.InsecureTLS, opts.ReuseConnection = "http/2", true, true
	s := raw.NewSender()
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connections := map[uint32]string{}
	for _, tc := range []struct {
		limit  uint32
		path   string
		reject bool
	}{
		{8192, "/large", false}, {512, "/", false}, {512, "/", false}, {512, "/large", true},
		{8192, "/large", false}, {512, "/", false},
	} {
		opts.HTTP2Settings = raw.DefaultHTTP2TransportSettings()
		opts.HTTP2Settings.MaxHeaderListSize = tc.limit
		resp, err := s.Do(ctx, request("GET", tc.path), opts)
		if resp != nil {
			defer resp.Close()
		}
		if tc.reject {
			var protocolError http2.ConnectionError
			if !errors.As(err, &protocolError) || raw.GetErrorType(err) != "protocol" || ctx.Err() != nil {
				t.Fatalf("limit %d should report the framing error: %v", tc.limit, err)
			}
			// The framer closed this connection. A later request must redial.
			delete(connections, tc.limit)
			continue
		}
		if err != nil || resp == nil || resp.StatusCode != 204 {
			t.Fatalf("limit %d path %s: %v", tc.limit, tc.path, err)
		}
		ids := resp.HeaderValues("X-Connection")
		if len(ids) != 1 || ids[0] == "" {
			t.Fatalf("missing peer connection: %v", ids)
		}
		if old := connections[tc.limit]; old != "" && old != ids[0] {
			t.Fatalf("limit %d changed connection from %s to %s", tc.limit, old, ids[0])
		}
		connections[tc.limit] = ids[0]
		if tc.path == "/large" && !slices.Equal(resp.HeaderValues("X-Padding"), []string{padding}) {
			t.Fatal("response header changed")
		}
	}
	if connections[512] == connections[8192] {
		t.Fatal("different HTTP/2 header budgets shared a connection")
	}
}

func TestHTTP2CancelOnFinalPayload(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/trailers" {
			w.Header().Set("Trailer", "X-End")
		}
		_, _ = io.WriteString(w, "x")
		if r.URL.Path == "/trailers" {
			w.Header().Set("X-End", "done")
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	s := raw.NewSender()
	defer s.Close()
	for _, path := range []string{"/complete", "/trailers"} {
		t.Run(path[1:], func(t *testing.T) {
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol = "http/2"
			opts.InsecureTLS = true
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			cause := errors.New("stop on final HTTP/2 payload")
			opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
				cancel(cause)
				return len(p), nil
			})
			resp, err := s.Do(ctx, request("GET", path), opts)
			if resp == nil {
				t.Fatalf("missing response: %v", err)
			}
			defer resp.Close()
			wantPartial := path == "/trailers"
			if !errors.Is(err, context.Canceled) || !errors.Is(err, cause) || errors.Is(err, raw.ErrIncomplete) != wantPartial ||
				resp.Incomplete != wantPartial || resp.StatusCode != 200 || string(resp.Body.Bytes()) != "x" || resp.BodyWriterBytes != 1 || len(resp.Trailers) != 0 {
				t.Fatalf("error %v, incomplete %t, status %d, body %q, writer bytes %d, trailers %v", err, resp.Incomplete, resp.StatusCode, resp.Body.Bytes(), resp.BodyWriterBytes, resp.Trailers)
			}
		})
	}
}

func TestHTTP2SmallReceiveWindowAcrossStreams(t *testing.T) {
	payloads := map[string][]byte{
		"/first":  bytes.Repeat([]byte{0, 1, 255, 7, 0}, 31007),
		"/second": bytes.Repeat([]byte{255, 0, 254}, 46001),
	}
	var started atomic.Int32
	release := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Peer", r.RemoteAddr)
		data, ok := payloads[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if started.Add(1) == int32(len(payloads)) {
			close(release)
		}
		select {
		case <-release:
			_, _ = w.Write(data)
		case <-r.Context().Done():
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	sender := raw.NewSender()
	defer sender.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.InsecureTLS = true
	opts.ReuseConnection = true
	opts.DisableStaleRetry = true
	opts.HTTP2Settings = raw.DefaultHTTP2TransportSettings()
	opts.HTTP2Settings.InitialWindowSize = 1021
	opts.BodyMemLimit = 4096
	opts.OmitHTTP2Raw = true
	warm, err := sender.Do(ctx, request("GET", "/"), opts)
	if warm != nil {
		defer warm.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	peer := warm.HeaderValues("X-Peer")
	if warm.StatusCode != 204 || len(peer) != 1 || warm.ConnectionID == 0 {
		t.Fatal("missing initial connection metadata")
	}
	type result struct {
		path string
		resp *raw.Response
		sum  []byte
		err  error
	}
	results := make(chan result, len(payloads))
	for path := range payloads {
		go func() {
			digest := sha256.New()
			streamOpts := opts
			streamOpts.ResponseBodyWriter = digest
			resp, err := sender.Do(ctx, request("GET", path), streamOpts)
			results <- result{path, resp, digest.Sum(nil), err}
		}()
	}
	for range payloads {
		r := <-results
		if r.resp != nil {
			defer r.resp.Close()
		}
		if r.err != nil {
			t.Errorf("%s: %v", r.path, r.err)
			continue
		}
		resp, data := r.resp, payloads[r.path]
		want := sha256.Sum256(data)
		if resp.StatusCode != 200 || resp.BodyBytes != int64(len(data)) || !resp.Body.IsSpilled() || !bytes.Equal(r.sum, want[:]) {
			t.Errorf("%s: status=%d bytes=%d spilled=%t digest=%x", r.path, resp.StatusCode, resp.BodyBytes, resp.Body.IsSpilled(), r.sum)
		}
		stored, err := resp.Body.Reader()
		if err != nil {
			t.Error(err)
			continue
		}
		got, err := io.ReadAll(io.LimitReader(stored, int64(len(data))+1))
		stored.Close()
		if err != nil || !bytes.Equal(got, data) {
			t.Errorf("%s: stored %d bytes: %v", r.path, len(got), err)
		}
		if !resp.ConnectionReused || resp.ConnectionID != warm.ConnectionID || !slices.Equal(peer, resp.HeaderValues("X-Peer")) {
			t.Errorf("%s did not use the warmed connection", r.path)
		}
	}
}

func TestHTTP2WriterFailureIsolatedFromConcurrentResponse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	healthyReady := make(chan struct{})
	failedReset := make(chan struct{})
	payload := bytes.Repeat([]byte{0xff, 0, 'a', '\n'}, 128<<10)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("negotiated %s", r.Proto)
		}
		key := strings.TrimPrefix(r.URL.Path, "/")
		w.Header().Set("X-Peer", r.RemoteAddr)
		w.Header().Add("Set-Cookie", "id="+key+"; Path=/")
		w.Header().Add("Set-Cookie", "id="+key+"; Path=/account; HttpOnly")
		switch key {
		case "warm":
			w.WriteHeader(http.StatusNoContent)
		case "healthy":
			w.Header().Set("Trailer", "X-End")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			close(healthyReady)
			select {
			case <-failedReset:
				w.Write(payload)
				w.Header().Add("X-End", "one")
				w.Header().Add("X-End", "two")
			case <-r.Context().Done():
			case <-ctx.Done():
			}
		case "failing":
			io.WriteString(w, "abcd")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				close(failedReset)
			case <-ctx.Done():
			}
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	sender := raw.NewSender()
	defer sender.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol, opts.ReuseConnection, opts.DisableStaleRetry = "http/2", true, true
	opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})}
	warm, err := sender.Do(ctx, request("GET", "/warm"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer warm.Close()
	type result struct {
		resp *raw.Response
		err  error
	}
	done := make(chan result, 1)
	go func() {
		r, err := sender.Do(ctx, request("GET", "/healthy"), opts)
		done <- result{r, err}
	}()
	select {
	case <-healthyReady:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cause := errors.New("destination full")
	failing := opts
	var prefix bytes.Buffer
	failing.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
		n, _ := prefix.Write(p[:min(len(p), 2)])
		return n, cause
	})
	partial, err := sender.Do(ctx, request("GET", "/failing"), failing)
	if partial == nil {
		t.Fatal(err)
	}
	defer partial.Close()
	if !errors.Is(err, cause) || !errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "io" || !partial.Incomplete || partial.BodyWriterBytes != 2 || prefix.String() != "ab" {
		t.Fatalf("failed stream: accepted %q, count %d, error %v", prefix.Bytes(), partial.BodyWriterBytes, err)
	}
	var complete result
	select {
	case complete = <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if complete.err != nil || complete.resp == nil {
		t.Fatal(complete.err)
	}
	defer complete.resp.Close()
	if complete.resp.Incomplete || !bytes.Equal(complete.resp.Body.Bytes(), payload) || !slices.Equal(complete.resp.TrailerValues("X-End"), []string{"one", "two"}) {
		t.Fatalf("healthy stream: bytes %d, trailers %v", complete.resp.BodyBytes, complete.resp.Trailers)
	}
	for key, r := range map[string]*raw.Response{"healthy": complete.resp, "failing": partial} {
		want := []string{"id=" + key + "; Path=/", "id=" + key + "; Path=/account; HttpOnly"}
		if !slices.Equal(r.HeaderValues("Set-Cookie"), want) || !r.ConnectionReused || r.ConnectionID != warm.ConnectionID || !slices.Equal(r.HeaderValues("X-Peer"), warm.HeaderValues("X-Peer")) {
			t.Fatalf("%s stream: connection %d, headers %v", key, r.ConnectionID, r.Headers)
		}
	}
}
