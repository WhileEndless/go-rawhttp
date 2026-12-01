package rawhttp_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	raw "github.com/WhileEndless/go-rawhttp"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTP1NegotiationAndHints(t *testing.T) {
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(103)
		fmt.Fprint(w, r.Proto)
	}))
	s.EnableHTTP2 = true
	s.TLS = &tls.Config{MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}}
	s.StartTLS()
	defer s.Close()
	addr := s.Listener.Addr().(*net.TCPAddr)
	for _, mode := range []string{"body", "min", "cipher"} {
		t.Run(mode, func(t *testing.T) {
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.InsecureTLS = true
			switch mode {
			case "min":
				opts.MinTLSVersion = tls.VersionTLS13
			case "cipher":
				opts.CipherSuites = []uint16{tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384}
			}
			sender := raw.NewSender()
			defer sender.Close()
			payload := "normal"
			if mode == "body" {
				payload = "HTTP/2"
			}
			resp, err := sender.Do(context.Background(), []byte(fmt.Sprintf("POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)), opts)
			if resp != nil {
				defer resp.Body.Close()
				defer resp.Raw.Close()
			}
			if mode != "body" {
				if err == nil {
					t.Fatal("TLS policy was ignored")
				}
				return
			}
			if err != nil || resp.StatusCode != 200 || string(resp.Body.Bytes()) != "HTTP/1.1" {
				t.Fatalf("response=%v err=%v", resp, err)
			}
		})
	}
}

func request(method, path string) []byte {
	return []byte(fmt.Sprintf("%s %s HTTP/1.1\r\nHost: localhost\r\n\r\n", method, path))
}

// A real TCP peer can withhold both responses until two requests have arrived.
// A sequential keep-alive implementation cannot pass this test.
func peer(t *testing.T, serve func(net.Conn) error) raw.Options {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(4 * time.Second))
			err = serve(conn)
		}
		done <- err
	}()
	t.Cleanup(func() {
		ln.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	addr := ln.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("http", addr.IP.String(), addr.Port)
	opts.ReadTimeout = 3 * time.Second
	return opts
}
func readMethod(r *bufio.Reader, method string) error {
	req, err := http.ReadRequest(r)
	if err != nil {
		return err
	}
	if req.Method != method {
		return fmt.Errorf("expected %s got %s", method, req.Method)
	}
	_, err = io.Copy(io.Discard, req.Body)
	return err
}

func TestPipelineMessageBoundaries(t *testing.T) {
	head := "HTTP/1.1 200 OK\r\nContent-Length: 70\r\n\r\n"
	get := "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 103 Early Hints\r\nLink: </style>\r\nlINK: </font>\r\n\r\nHTTP/1.1 200 OK\r\nSet-Cookie: a=1\r\nsEt-CoOkIe: b=2\r\nTransfer-Encoding: chunked\r\nTrailer: X-End\r\n\r\n4;ext=test\r\ndata\r\n0\r\nX-End: yes\r\nx-END: done\r\n\r\n"
	for _, size := range []int{1, 40, 4096} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			opts := peer(t, func(conn net.Conn) error {
				r := bufio.NewReader(conn)
				if err := readMethod(r, "HEAD"); err != nil {
					return err
				}
				if err := readMethod(r, "GET"); err != nil {
					return err
				}
				for data := head + get; len(data) > 0; {
					n := min(size, len(data))
					if _, err := io.WriteString(conn, data[:n]); err != nil {
						return err
					}
					data = data[n:]
				}
				return nil
			})
			pipe, err := raw.NewPipelineClient(opts, raw.PipelineConfig{})
			if err != nil {
				t.Fatal(err)
			}
			defer pipe.Close()
			results := pipe.DoBatch(context.Background(), [][]byte{request("HEAD", "/"), request("GET", "/")})
			for i, r := range results {
				if r.Err != nil {
					t.Fatal(r.Err)
				}
				defer r.Response.Close()
				if string(r.Response.Raw.Bytes()) != []string{head, get}[i] {
					t.Fatal("wire bytes changed")
				}
			}
			h, g := results[0].Response, results[1].Response
			if h.BodyBytes != 0 || string(g.Body.Bytes()) != "data" || len(g.Headers["Set-Cookie"]) != 2 || g.Trailers["X-End"][0] != "yes" || len(g.Informational) != 2 || g.Informational[1].StatusCode != 103 {
				t.Fatalf("unexpected responses %+v %+v", h, g)
			}
			if !slices.Equal(g.HeaderValues("SET-cookie"), []string{"a=1", "b=2"}) ||
				!slices.Equal(g.Informational[1].HeaderValues("link"), []string{"</style>", "</font>"}) ||
				!slices.Equal(g.TrailerValues("X-END"), []string{"yes", "done"}) {
				t.Fatal("mixed-case field values changed")
			}
		})
	}
}

func TestPipelinePartialAndUnknown(t *testing.T) {
	const first = "HTTP/1.1 200 OK\r\nContent-Length: 2, 02\r\n\r\nok"
	const second = "HTTP/1.1 200 OK\r\nContent-Length: 6\r\ncontent-length: 006\r\n\r\nabc"
	opts := peer(t, func(conn net.Conn) error {
		r := bufio.NewReader(conn)
		for range 3 {
			if err := readMethod(r, "GET"); err != nil {
				return err
			}
		}
		_, err := io.WriteString(conn, first+second)
		return err
	})
	p, err := raw.NewPipelineClient(opts, raw.PipelineConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	r := p.DoBatch(context.Background(), [][]byte{request("GET", "/1"), request("GET", "/2"), request("GET", "/3")})
	for _, v := range r {
		if v.Response != nil {
			defer v.Response.Close()
		}
	}
	if r[0].Err != nil || string(r[0].Response.Body.Bytes()) != "ok" || string(r[0].Response.Raw.Bytes()) != first ||
		!errors.Is(r[1].Err, raw.ErrIncomplete) || !errors.Is(r[1].Err, io.ErrUnexpectedEOF) ||
		r[1].Response == nil || string(r[1].Response.Body.Bytes()) != "abc" || string(r[1].Response.Raw.Bytes()) != second ||
		!errors.Is(r[2].Err, raw.ErrOutcomeUnknown) {
		t.Fatalf("results: %+v", r)
	}
}

func TestRawAndSpill(t *testing.T) {
	data := strings.Repeat("body\n", 1500)
	wire := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(data), data)
	for _, method := range []string{"GET", "HEAD"} {
		t.Run(method, func(t *testing.T) {
			opts := peer(t, func(conn net.Conn) error {
				if err := readMethod(bufio.NewReader(conn), method); err != nil {
					return err
				}
				_, err := io.WriteString(conn, wire)
				return err
			})
			opts.BodyMemLimit = 64
			s := raw.NewSender()
			defer s.Close()
			if method == "HEAD" {
				r, err := s.DoRaw(context.Background(), request(method, "/"), opts)
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				// Ownership of this reader passed to the caller at DoRaw return.
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(r)
				if err != nil || string(b) != wire {
					t.Fatalf("raw read: %v", err)
				}
				return
			}
			resp, err := s.Do(context.Background(), request(method, "/"), opts)
			if err != nil {
				t.Fatal(err)
			}
			path := resp.Body.Path()
			r, err := resp.Body.Reader()
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(r)
			r.Close()
			resp.Close()
			resp.Close()
			if string(b) != data || err != nil || path == "" {
				t.Fatal("spilled response mismatch")
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("spilled file survived Close")
			}
		})
	}
}

func TestPipelineQueueCancelAndClose(t *testing.T) {
	seen := make(chan struct{})
	opts := peer(t, func(conn net.Conn) error {
		r := bufio.NewReader(conn)
		if err := readMethod(r, "GET"); err != nil {
			return err
		}
		close(seen)
		_, err := r.ReadByte()
		if err == io.EOF {
			return nil
		}
		return fmt.Errorf("unexpected read %v", err)
	})
	p, err := raw.NewPipelineClient(opts, raw.PipelineConfig{MaxInFlight: 1, QueueSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		resp, err := p.Do(ctx, request("GET", "/wait"))
		if resp != nil {
			resp.Close()
		}
		first <- err
	}()
	<-seen
	queueCause := errors.New("queue budget exhausted")
	pendingCtx, stop := context.WithTimeoutCause(context.Background(), 20*time.Millisecond, queueCause)
	defer stop()
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := p.Do(pendingCtx, request("GET", "/queued"))
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, queueCause) || errors.Is(err, raw.ErrOutcomeUnknown) {
				t.Errorf("queued cancellation: %v", err)
			}
		}()
	}
	wg.Wait()
	cancel()
	if err := <-first; err == nil {
		t.Fatal("cancelled request succeeded")
	}
	p.Close()
	p.Close()
	if _, err := p.Do(context.Background(), request("GET", "/")); !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
}

func TestPipelinePostOnce(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			calls.Add(1)
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		w.WriteHeader(204)
	}))
	defer s.Close()
	addr := s.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("http", addr.IP.String(), addr.Port)
	p, err := raw.NewPipelineClient(opts, raw.PipelineConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	r := p.DoBatch(context.Background(), [][]byte{request("GET", "/"), request("POST", "/"), request("GET", "/")})
	for _, v := range r {
		if v.Response != nil {
			v.Response.Close()
		}
	}
	if calls.Load() != 1 || r[0].Err != nil || !errors.Is(r[1].Err, raw.ErrOutcomeUnknown) || r[2].Err != nil {
		t.Fatalf("POST calls=%d results=%v", calls.Load(), r)
	}
}

func TestHTTP1VerifiedMTLSThroughProxy(t *testing.T) {
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.PeerCertificates) != 1 || r.TLS.ServerName != "example.com" {
			http.Error(w, "wrong TLS identity", 400)
			return
		}
		fmt.Fprint(w, "verified")
	}))
	origin.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	origin.StartTLS()
	defer origin.Close()
	addr := origin.Listener.Addr().(*net.TCPAddr)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.RequestURI != addr.String() {
			http.Error(w, "unexpected target", 400)
			return
		}
		upstream, err := net.Dial("tcp", addr.String())
		if err != nil {
			t.Error(err)
			return
		}
		defer upstream.Close()
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(rw, "HTTP/1.1 200 Connection established\r\n\r\n")
		rw.Flush()
		go func() { io.Copy(upstream, conn); upstream.Close() }()
		io.Copy(conn, upstream)
	}))
	defer proxy.Close()
	opts := raw.DefaultOptions("https", "example.com", addr.Port)
	opts.ConnectIP = addr.IP.String()
	opts.Proxy = raw.ParseProxyURL(proxy.URL)
	opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})}
	opts.TLSConfig = &tls.Config{Certificates: origin.TLS.Certificates}
	sender := raw.NewSender()
	defer sender.Close()
	resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Close()
	if resp.StatusCode != 200 || !resp.ProxyUsed || string(resp.Body.Bytes()) != "verified" {
		t.Fatalf("response: %+v", resp)
	}
}

func TestHTTP1ReuseRespectsTLSMinimum(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	server.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.InsecureTLS = true
	opts.ReuseConnection = true
	sender := raw.NewSender()
	defer sender.Close()
	resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
	if err != nil {
		t.Fatal(err)
	}
	resp.Close()
	opts.MinTLSVersion = tls.VersionTLS13
	for range 3 {
		resp, err = sender.Do(context.Background(), request("GET", "/"), opts)
		if resp != nil {
			resp.Close()
		}
		if err == nil || raw.GetErrorType(err) != string(raw.ErrorTypeTLS) {
			t.Fatalf("expected TLS error, got %v", err)
		}
	}
}

func TestHTTP1CloseAndCancel(t *testing.T) {
	seen := make(chan struct{})
	opts := peer(t, func(c net.Conn) error {
		r := bufio.NewReader(c)
		if err := readMethod(r, "GET"); err != nil {
			return err
		}
		close(seen)
		_, err := r.ReadByte()
		if err == io.EOF {
			return nil
		}
		return err
	})
	s := raw.NewSender()
	result := make(chan error, 1)
	go func() { _, err := s.Do(context.Background(), request("GET", "/"), opts); result <- err }()
	<-seen
	s.Close()
	s.Close()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel cause: %v", err)
	}
	if _, err := s.Do(context.Background(), request("GET", "/"), opts); !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
}

func TestPipelineValidatesBeforeDial(t *testing.T) {
	p, err := raw.NewPipelineClient(raw.DefaultOptions("http", "127.0.0.1", 1), raw.PipelineConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, data := range []string{
		"CONNECT localhost:80 HTTP/1.1\r\nHost: localhost\r\n\r\n",
		"GET / HTTP/1.0\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\n\r\n",
		"POST / HTTP/1.1\r\nHost: localhost\r\nExpect: 100-continue\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: localhost\r\n\r\nunexpected",
	} {
		resp, err := p.Do(context.Background(), []byte(data))
		var op *net.OpError
		if resp != nil || err == nil || errors.As(err, &op) {
			t.Fatalf("validation result %v %v", resp, err)
		}
	}
}

func TestHTTP1TransitionAndTruncatedChunk(t *testing.T) {
	for _, tc := range []struct {
		method, head, tail string
		status             int
		partial            bool
	}{
		{"GET", "101 Switching Protocols\r\nUpgrade: websocket", "extra", 101, false},
		{"CONNECT", "200 Connection Established", "extra", 200, false},
		{"GET", "304 Not Modified\r\nContent-Length: 30", "", 304, false},
		{"GET", "200 OK\r\nTransfer-Encoding: chunked", "4\r\nab", 200, true},
	} {
		t.Run(tc.head[:3]+tc.method, func(t *testing.T) {
			opts := peer(t, func(c net.Conn) error {
				if err := readMethod(bufio.NewReader(c), tc.method); err != nil {
					return err
				}
				_, err := io.WriteString(c, "HTTP/1.1 "+tc.head+"\r\n\r\n"+tc.tail)
				return err
			})
			sender := raw.NewSender()
			defer sender.Close()
			path := "/"
			if tc.method == "CONNECT" {
				path = "localhost:80"
			}
			resp, err := sender.Do(context.Background(), request(tc.method, path), opts)
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if errors.Is(err, raw.ErrIncomplete) != tc.partial || resp.Incomplete != tc.partial || resp.StatusCode != tc.status {
				t.Fatalf("unexpected response: %+v %v", resp, err)
			}
			if tc.partial && string(resp.Body.Bytes()) != "ab" || !tc.partial && resp.BodyBytes != 0 {
				t.Fatalf("wrong body: %q", resp.Body.Bytes())
			}
		})
	}
}

func TestPipelineRequestBytesAtPeer(t *testing.T) {
	requests := [][]byte{
		[]byte("GET /p%2Fq? HTTP/1.1\r\nx-Tag: first\r\nHost: localhost\r\nX-tag:\tsecond \r\n\r\n"),
		[]byte("POST /data HTTP/1.1\r\nContent-Length: 4\r\nHost: localhost\r\nx-empty:\r\n\r\nA\x00\nB"),
		[]byte("POST /chunks HTTP/1.1\r\nx-order: first\r\nHost: localhost\r\nTransfer-Encoding: chunked\r\nTrailer: X-Sum\r\n\r\n02;id=\"a;b\"\r\nA\x00\r\nA\r\n0123456789\r\n0\r\nx-Sum:\t12\r\n\r\n"),
		[]byte("GET /after HTTP/1.1\r\nHost: localhost\r\n\r\n"),
	}
	certs := httptest.NewTLSServer(nil)
	defer certs.Close()
	for _, version := range []uint16{0, tls.VersionTLS12, tls.VersionTLS13} {
		t.Run(fmt.Sprintf("tls-%x", version), func(t *testing.T) {
			opts := peer(t, func(c net.Conn) error {
				if version != 0 {
					c = tls.Server(c, &tls.Config{Certificates: certs.TLS.Certificates, MinVersion: version, MaxVersion: version, NextProtos: []string{"http/1.1"}})
				}
				for _, want := range requests {
					got := make([]byte, len(want))
					if _, err := io.ReadFull(c, got); err != nil {
						return err
					}
					if string(got) != string(want) {
						return fmt.Errorf("peer got %q, want %q", got, want)
					}
					if _, err := io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"); err != nil {
						return err
					}
				}
				return nil
			})
			if version != 0 {
				opts.Scheme = "https"
				opts.MinTLSVersion = version
				opts.MaxTLSVersion = version
				opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certs.Certificate().Raw})}
			}
			p, err := raw.NewPipelineClient(opts, raw.PipelineConfig{RequireExactRequest: true, MaxRequestBytes: int64(len(requests[2]))})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			for _, rejected := range [][]byte{
				[]byte("GET http://localhost/path HTTP/1.1\r\nHost: localhost\r\n\r\n"),
				[]byte("GET / HTTP/1.1\r\nHost: localhost\r\nX-Padding: " + strings.Repeat("a", len(requests[2])) + "\r\n\r\n"),
			} {
				resp, err := p.Do(context.Background(), rejected)
				if resp != nil || raw.GetErrorType(err) != "validation" || errors.Is(err, raw.ErrOutcomeUnknown) {
					t.Fatalf("expected local rejection: %v", err)
				}
			}
			for _, result := range p.DoBatch(context.Background(), requests) {
				if result.Err != nil {
					t.Fatal(result.Err)
				}
				result.Response.Close()
			}
		})
	}
}

func TestPipelinePreservesReceivedBodyOnCancel(t *testing.T) {
	for _, shut := range []bool{false, true} {
		t.Run(fmt.Sprintf("close=%t", shut), func(t *testing.T) {
			dir := t.TempDir()
			setResponseTempDir(t, dir)
			data := strings.Repeat("a\x00", 8192)
			opts := peer(t, func(c net.Conn) error {
				r := bufio.NewReader(c)
				if err := readMethod(r, "GET"); err != nil {
					return err
				}
				if _, err := fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(data)+1, data); err != nil {
					return err
				}
				_, err := r.ReadByte()
				if err != io.EOF {
					return fmt.Errorf("after cancellation: %v", err)
				}
				return nil
			})
			opts.BodyMemLimit = 32
			p, err := raw.NewPipelineClient(opts, raw.PipelineConfig{})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			done := make(chan raw.PipelineResult, 1)
			go func() {
				resp, err := p.Do(ctx, request("GET", "/"))
				done <- raw.PipelineResult{Response: resp, Err: err}
			}()
			deadline := time.Now().Add(2 * time.Second)
			for {
				files, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				if len(files) == 1 {
					info, err := files[0].Info()
					if err == nil && info.Size() == int64(len(data)) {
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("response body did not reach disk")
				}
				time.Sleep(time.Millisecond)
			}
			cause := error(context.Canceled)
			if shut {
				p.Close()
				cause = net.ErrClosed
			} else {
				cause = errors.New("pipeline batch canceled")
				cancel(cause)
			}
			got := <-done
			if got.Response != nil {
				defer got.Response.Close()
			}
			if got.Response == nil || !got.Response.Incomplete || !errors.Is(got.Err, raw.ErrIncomplete) || !errors.Is(got.Err, cause) || (!shut && (!errors.Is(got.Err, context.Canceled) || !errors.Is(got.Err, raw.ErrOutcomeUnknown))) {
				t.Fatalf("partial response=%t, error=%v", got.Response != nil, got.Err)
			}
			r, err := got.Response.Body.Reader()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			b, err := io.ReadAll(r)
			if err != nil || string(b) != data {
				t.Fatalf("body length %d, error %v", len(b), err)
			}
		})
	}
}

func TestHTTP1LargeTruncatedBody(t *testing.T) {
	const prefix = "\x00abc\xff"
	for _, tc := range []struct{ name, framing, start string }{
		{"fixed", "Content-Length: 4294967297", ""},
		{"chunk", "Transfer-Encoding: chunked", "100000001\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := "HTTP/1.1 200 OK\r\n" + tc.framing + "\r\n\r\n" + tc.start + prefix
			opts := peer(t, func(conn net.Conn) error {
				if err := readMethod(bufio.NewReader(conn), "GET"); err != nil {
					return err
				}
				_, err := io.WriteString(conn, wire)
				return err
			})
			sender := raw.NewSender()
			defer sender.Close()
			resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("truncated body error: %v", err)
			}
			if !resp.Incomplete || resp.BodyBytes != int64(len(prefix)) || string(resp.Body.Bytes()) != prefix ||
				resp.RawBytes != int64(len(wire)) || string(resp.Raw.Bytes()) != wire {
				t.Fatal("partial body or wire bytes changed")
			}
		})
	}
}

func TestHTTP1ChunkedResponseEveryPrefix(t *testing.T) {
	const head = "HTTP/1.1 103 Early Hints\r\n\r\nHTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: X-End\r\n\r\n"
	const first = "2\r\n"
	const second = "\r\n1\r\n"
	const wire = head + first + "ab" + second + "\xff" + "\r\n0\r\nX-End: yes\r\n\r\n"
	for n := 1; n <= len(wire); n++ {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			opts := peer(t, func(conn net.Conn) error {
				if err := readMethod(bufio.NewReader(conn), "GET"); err != nil {
					return err
				}
				_, err := io.WriteString(conn, wire[:n])
				return err
			})
			sender := raw.NewSender()
			defer sender.Close()
			resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if n == len(wire) {
				if err != nil || resp.Incomplete || strings.Join(resp.Trailers["X-End"], ",") != "yes" {
					t.Fatalf("complete response: %v, trailers %v", err, resp.Trailers)
				}
			} else if !resp.Incomplete || !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("cut at byte %d: %v", n, err)
			}
			bodyLen := min(2, max(0, n-len(head+first))) + min(1, max(0, n-len(head+first+"ab"+second)))
			if string(resp.Raw.Bytes()) != wire[:n] || string(resp.Body.Bytes()) != "ab\xff"[:bodyLen] {
				t.Fatalf("cut at byte %d: raw %q, body %q", n, resp.Raw.Bytes(), resp.Body.Bytes())
			}
		})
	}
}

func TestHTTP1MethodCase(t *testing.T) {
	const payload = "a\x00b"
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "HeAd", "connect":
			io.WriteString(w, payload)
		case "HEAD":
			w.Header().Set("Content-Length", "3")
		case "gEt":
			attempts.Add(1)
			c, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			c.Close()
		default:
			t.Errorf("unexpected method %q", r.Method)
		}
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("http", addr.IP.String(), addr.Port)
	opts.ReuseConnection = true
	s := raw.NewSender()
	defer s.Close()
	for _, method := range []string{"HeAd", "connect", "HEAD", "gEt"} {
		t.Run(method, func(t *testing.T) {
			resp, err := s.Do(context.Background(), request(method, "/"), opts)
			if resp != nil {
				defer resp.Close()
			}
			if method == "gEt" {
				if err == nil || attempts.Load() != 1 {
					t.Fatalf("attempts %d, error %v", attempts.Load(), err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := payload
			if method == "HEAD" {
				want = ""
			}
			if resp.Method != method || string(resp.Body.Bytes()) != want {
				t.Fatalf("method %q body %q", resp.Method, resp.Body.Bytes())
			}
		})
	}
}

func TestEarlyResponsePreservesUploadAndWriterErrors(t *testing.T) {
	opts := peer(t, func(c net.Conn) error {
		if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
			return err
		}
		_, err := io.WriteString(c, "HTTP/1.1 413 Content Too Large\r\nContent-Length: 3\r\n\r\nend")
		return err
	})
	failure := errors.New("response destination unavailable")
	opts.ResponseBodyWriter = responseWriterFunc(func([]byte) (int, error) { return 0, failure })
	payload := make([]byte, 16<<20)
	head := fmt.Appendf(nil, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n", len(payload))
	s := raw.NewSender()
	defer s.Close()
	resp, err := s.Do(context.Background(), append(head, payload...), opts)
	if resp == nil {
		t.Fatal(err)
	}
	defer resp.Close()
	var upload *net.OpError
	if !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, failure) || !errors.As(err, &upload) || upload.Op != "write" || resp.StatusCode != 413 || string(resp.Body.Bytes()) != "end" {
		t.Fatalf("status=%d body=%q err=%v", resp.StatusCode, resp.Body.Bytes(), err)
	}
}

func TestHTTP1PartialBodyCancelCause(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	reason := errors.New("stop after prefix")
	const prefix = "a\x00\xff"
	opts := peer(t, func(conn net.Conn) error {
		if err := readMethod(bufio.NewReader(conn), "GET"); err != nil {
			return err
		}
		if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 8\r\n\r\n"+prefix); err != nil {
			return err
		}
		_, err := io.Copy(io.Discard, conn)
		return err
	})
	var received strings.Builder
	opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
		n, err := received.Write(p)
		if received.Len() == len(prefix) {
			cancel(reason)
		}
		return n, err
	})
	s := raw.NewSender()
	defer s.Close()
	resp, err := s.Do(ctx, request("GET", "/"), opts)
	if resp == nil {
		t.Fatal(err)
	}
	defer resp.Close()
	if !resp.Incomplete || resp.StatusCode != 200 || resp.BodyBytes != 3 || received.String() != prefix || string(resp.Body.Bytes()) != prefix || !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, context.Canceled) || !errors.Is(err, reason) {
		t.Fatalf("status %d, stored %x, streamed %x, error %v", resp.StatusCode, resp.Body.Bytes(), received.String(), err)
	}
}

func BenchmarkPipelineCanceledBatch(b *testing.B) {
	p, err := raw.NewPipelineClient(raw.DefaultOptions("http", "127.0.0.1", 1), raw.PipelineConfig{})
	if err != nil {
		b.Fatal(err)
	}
	defer p.Close()
	payload := strings.Repeat("x", 1<<20)
	req := []byte(fmt.Sprintf("POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload))
	ctx, cancel := context.WithCancelCause(context.Background())
	reason := errors.New("batch stopped")
	cancel(reason)
	b.ReportAllocs()
	for b.Loop() {
		results := p.DoBatch(ctx, [][]byte{req, req, req, req})
		if len(results) != 4 {
			b.Fatal(len(results))
		}
		for _, result := range results {
			if result.Response != nil || !errors.Is(result.Err, reason) || !errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, raw.ErrOutcomeUnknown) {
				b.Fatalf("unexpected result: %+v", result)
			}
		}
	}
}

func TestIPv6TransportErrorAddress(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.Listener.Close()
	server.Listener = listener
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	s := raw.NewSender()
	defer s.Close()
	for _, category := range []string{"tls", "connection"} {
		if category == "connection" {
			server.Close()
		}
		for _, proto := range []string{"http/1.1", "http/2"} {
			t.Run(category+"/"+proto, func(t *testing.T) {
				opts := raw.DefaultOptions("https", "::1", port)
				opts.Protocol = proto
				opts.TLSConfig = &tls.Config{RootCAs: x509.NewCertPool()}
				resp, err := s.Do(context.Background(), request("GET", "/"), opts)
				if resp != nil {
					defer resp.Close()
				}
				var detail *raw.TransportError
				if !errors.As(err, &detail) || string(detail.Type) != category {
					t.Fatalf("transport error: %v", err)
				}
				host, portText, splitErr := net.SplitHostPort(detail.Addr)
				if splitErr != nil || host != "::1" || portText != strconv.Itoa(port) || detail.Host != host || detail.Port != port {
					t.Fatalf("host %q, port %d, addr %q, split error %v", detail.Host, detail.Port, detail.Addr, splitErr)
				}
			})
		}
	}
}

func TestHTTP2MissingALPN(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Proto != "HTTP/1.1" || r.Method != "POST" {
			t.Errorf("unexpected fallback: %s %s", r.Proto, r.Method)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	server.TLS = &tls.Config{NextProtos: []string{}}
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.InsecureTLS = true
	s := raw.NewSender()
	defer s.Close()
	for _, api := range []string{"Do", "DoStream", "DialHTTP2WebSocket"} {
		t.Run(api, func(t *testing.T) {
			var err error
			switch api {
			case "Do":
				_, err = s.Do(context.Background(), request("POST", "/"), opts)
			case "DoStream":
				req, reqErr := http.NewRequest("GET", server.URL, nil)
				if reqErr != nil {
					t.Fatal(reqErr)
				}
				_, err = s.DoStream(req, opts)
			case "DialHTTP2WebSocket":
				_, _, err = s.DialHTTP2WebSocket(context.Background(), "wss"+strings.TrimPrefix(server.URL, "https"), raw.WebSocketOptions{Transport: opts})
			}
			var detail *raw.TransportError
			if !errors.As(err, &detail) || string(detail.Type) != "protocol" || detail.Op != "alpn" || !errors.Is(err, raw.ErrHTTP2NotNegotiated) {
				t.Fatalf("ALPN failure: %v", err)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("unexpected requests before fallback: %d", calls.Load())
	}
	opts.EnableProtocolFallback = true
	resp, err := s.Do(context.Background(), request("POST", "/"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Close()
	if resp.StatusCode != 204 || calls.Load() != 1 {
		t.Fatalf("fallback: status %d, requests %d", resp.StatusCode, calls.Load())
	}
	// A caller's certificate policy can use the same words as an ALPN error.
	// It must not cause a second handshake or submit the POST.
	policyErr := errors.New("certificate policy: does not support HTTP/2")
	var handshakes atomic.Int32
	opts.TLSConfig = &tls.Config{VerifyConnection: func(tls.ConnectionState) error {
		handshakes.Add(1)
		return policyErr
	}}
	_, err = s.Do(context.Background(), request("POST", "/"), opts)
	if !errors.Is(err, policyErr) || errors.Is(err, raw.ErrHTTP2NotNegotiated) || handshakes.Load() != 1 || calls.Load() != 1 {
		t.Fatalf("TLS policy failure: err %v, handshakes %d, requests %d", err, handshakes.Load(), calls.Load())
	}
	for _, reason := range []string{"connection preface", "GOAWAY NO_ERROR", "protocol error in HTTP/2"} {
		t.Run(reason, func(t *testing.T) {
			policyErr := errors.New(reason)
			var checks atomic.Int32
			opts.TLSConfig = &tls.Config{VerifyConnection: func(tls.ConnectionState) error {
				checks.Add(1)
				return policyErr
			}}
			_, err := s.Do(context.Background(), request("GET", "/"), opts)
			if !errors.Is(err, policyErr) || raw.GetErrorType(err) != "tls" || checks.Load() != 1 || calls.Load() != 1 {
				t.Fatalf("GET certificate rejection: %v, handshakes %d, requests %d", err, checks.Load(), calls.Load())
			}
		})
	}
}

func TestHTTP2RequestLineFallback(t *testing.T) {
	const target = "/a%2Fb?q=HTTP/2"
	const payload = "body\x00HTTP/2.0\xff"
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		b, err := io.ReadAll(r.Body)
		if err != nil || string(b) != payload || r.Proto != "HTTP/1.1" || r.Method != "POST" || r.RequestURI != target || strings.Join(r.Header.Values("X-Version"), ",") != "HTTP/2,HTTP/2.0" {
			t.Errorf("received %s %s %s, headers %v, body %x, error %v", r.Method, r.RequestURI, r.Proto, r.Header, b, err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.InsecureTLS = true
	s := raw.NewSender()
	defer s.Close()
	for _, version := range []string{"HTTP/2", "HTTP/2.0"} {
		t.Run(version, func(t *testing.T) {
			input := fmt.Sprintf("POST %s %s\r\nHost: localhost\r\nX-Version: HTTP/2\r\nX-Version: HTTP/2.0\r\nContent-Length: %d\r\n\r\n%s", target, version, len(payload), payload)
			data := []byte(input)
			resp, err := s.Do(context.Background(), data, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if resp.StatusCode != 204 || string(data) != input {
				t.Fatalf("status %d, input changed %t", resp.StatusCode, string(data) != input)
			}
		})
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("received %d requests", n)
	}
}

func TestTLSClientCredentialsCannotSilentlyDisappear(t *testing.T) {
	var received atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		w.WriteHeader(204)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	s := raw.NewSender()
	defer s.Close()
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, mode := range []string{"cert PEM", "key PEM", "cert file", "key file", "missing files"} {
			t.Run(protocol+"/"+mode, func(t *testing.T) {
				opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
				opts.InsecureTLS, opts.Protocol = true, protocol
				switch mode {
				case "cert PEM":
					opts.ClientCertPEM = []byte("certificate")
				case "key PEM":
					opts.ClientKeyPEM = []byte("private key")
				case "cert file":
					opts.ClientCertFile = "cert.pem"
				case "key file":
					opts.ClientKeyFile = "key.pem"
				case "missing files":
					opts.ClientCertFile = filepath.Join(t.TempDir(), "absent.pem")
					opts.ClientKeyFile = "key.pem"
				}
				resp, err := s.Do(context.Background(), request("GET", "/"), opts)
				if resp != nil {
					defer resp.Close()
				}
				if resp != nil || raw.GetErrorType(err) != "tls" || (mode == "missing files" && !errors.Is(err, os.ErrNotExist)) {
					t.Fatalf("response %t, error %v", resp != nil, err)
				}
			})
		}
	}
	if received.Load() != 0 {
		t.Fatalf("server received %d requests without credentials", received.Load())
	}
}

func TestCustomCAFailureAfterPooledSuccess(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(204)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	trusted := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol, opts.ReuseConnection, opts.EnableProtocolFallback = proto, true, true
			opts.CustomCACerts = [][]byte{trusted}
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if err != nil {
				t.Fatal(err)
			}
			resp.Close()
			before := calls.Load()
			opts.CustomCACerts = append(opts.CustomCACerts, []byte("invalid second CA"))
			resp, err = s.Do(context.Background(), request("GET", "/"), opts)
			if resp != nil {
				defer resp.Close()
			}
			var detail *raw.TransportError
			if resp != nil || !errors.As(err, &detail) || string(detail.Type) != "tls" || !strings.Contains(err.Error(), "index 1") || calls.Load() != before {
				t.Fatalf("response %t, received %d additional requests, error %v", resp != nil, calls.Load()-before, err)
			}
		})
	}
}

func TestTransportRejectsInvalidTargetBeforeDial(t *testing.T) {
	var accepted atomic.Int32
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.EnableHTTP2 = true
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			accepted.Add(1)
		}
	}
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	s := raw.NewSender()
	defer s.Close()
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, invalid := range []string{"SNI", "scheme", "host", "port"} {
			t.Run(protocol+"/"+invalid, func(t *testing.T) {
				opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
				opts.Protocol, opts.InsecureTLS, opts.ConnectIP = protocol, true, addr.IP.String()
				opts.ReuseConnection, opts.EnableProtocolFallback = true, true
				switch invalid {
				case "SNI":
					opts.DisableSNI, opts.SNI = true, "example.test"
				case "scheme":
					opts.Scheme = "htps"
				case "host":
					opts.Host = ""
				case "port":
					opts.Port = 65536
				}
				resp, err := s.Do(context.Background(), request("GET", "/"), opts)
				if resp != nil {
					defer resp.Close()
				}
				if resp != nil || raw.GetErrorType(err) != "validation" {
					t.Fatalf("response %t, err %v", resp != nil, err)
				}
			})
		}
	}
	if accepted.Load() != 0 {
		t.Fatalf("server accepted %d TCP connections", accepted.Load())
	}
}

func TestUnsupportedProtocolBeforeDial(t *testing.T) {
	var accepted atomic.Int32
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			accepted.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("http", addr.IP.String(), addr.Port)
	opts.Protocol = "http/3"
	opts.EnableProtocolFallback = true
	s := raw.NewSender()
	defer s.Close()
	for _, method := range []string{"Do", "DoStream", "DoRaw"} {
		t.Run(method, func(t *testing.T) {
			var err error
			switch method {
			case "Do":
				var resp *raw.Response
				resp, err = s.Do(context.Background(), request("GET", "/"), opts)
				if resp != nil {
					defer resp.Close()
				}
			case "DoRaw":
				var body io.ReadCloser
				body, err = s.DoRaw(context.Background(), request("GET", "/"), opts)
				if body != nil {
					defer body.Close()
				}
			case "DoStream":
				r, w := io.Pipe()
				defer r.Close()
				defer w.Close()
				req, reqErr := http.NewRequest("POST", srv.URL, r)
				if reqErr != nil {
					t.Fatal(reqErr)
				}
				_, err = s.DoStream(req, opts)
				w.Close()
				if _, pipeErr := r.Read(make([]byte, 1)); !errors.Is(pipeErr, io.ErrClosedPipe) {
					t.Errorf("request body still open: %v", pipeErr)
				}
			}
			if raw.GetErrorType(err) != "validation" || !strings.Contains(err.Error(), opts.Protocol) {
				t.Fatalf("protocol selection error: %v", err)
			}
		})
	}
	if accepted.Load() != 0 {
		t.Fatalf("server accepted %d connections", accepted.Load())
	}
}

func TestHTTP1PoolWaitTimeoutAtSender(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			fmt.Fprint(w, "ok")
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tr := raw.NewSenderWithPoolConfig(raw.PoolConfig{MaxConnsPerHost: 1, WaitTimeout: 15 * time.Millisecond})
	defer tr.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("http", addr.IP.String(), addr.Port)
	opts.ReuseConnection = true
	first := make(chan error, 1)
	go func() {
		resp, err := tr.Do(ctx, request("GET", "/first"), opts)
		if resp != nil {
			if string(resp.Body.Bytes()) != "ok" && err == nil {
				err = fmt.Errorf("unexpected body %q", resp.Body.Bytes())
			}
			resp.Close()
		}
		first <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case err := <-first:
		t.Fatalf("unexpected first result %v", err)
	}
	resp, err := tr.Do(ctx, request("GET", "/queued"), opts)
	if resp != nil {
		resp.Close()
		t.Fatal("queued request returned response")
	}
	if raw.GetErrorType(err) != "timeout" || !raw.IsTimeoutError(err) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("unexpected capacity error %v", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if got := tr.PoolStats(); got.WaitTimeouts != 1 || got.TotalCreated != 1 || calls.Load() != 1 {
		t.Fatalf("calls %d stats %+v", calls.Load(), got)
	}
}

func TestHTTP1LocalValidationCategory(t *testing.T) {
	opts := raw.DefaultOptions("http", "127.0.0.1", 1)
	sender := raw.NewSender()
	defer sender.Close()
	pipe, err := raw.NewPipelineClient(opts, raw.PipelineConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	for _, input := range []struct {
		name  string
		data  []byte
		cause error
	}{
		{"empty", nil, io.EOF},
		{"extra_data", append(request("GET", "/"), 'x'), nil},
	} {
		t.Run(input.name, func(t *testing.T) {
			stream, rawErr := sender.DoRaw(context.Background(), input.data, opts)
			resp, pipeErr := pipe.Do(context.Background(), input.data)
			if stream != nil || resp != nil {
				t.Fatal("unexpected response for local input error")
			}
			for _, err := range []error{rawErr, pipeErr} {
				if raw.GetErrorType(err) != "validation" || errors.Is(err, raw.ErrOutcomeUnknown) || (input.cause != nil && !errors.Is(err, input.cause)) {
					t.Errorf("expected local validation with cause %v, got %v", input.cause, err)
				}
			}
		})
	}
	if _, err := pipe.Do(context.Background(), request("CONNECT", "origin:443")); raw.GetErrorType(err) != "validation" {
		t.Errorf("unsupported pipeline method: %v", err)
	}
	for _, tc := range []struct {
		opts raw.Options
		cfg  raw.PipelineConfig
	}{{raw.Options{}, raw.PipelineConfig{}}, {opts, raw.PipelineConfig{QueueSize: -1}}} {
		if _, err := raw.NewPipelineClient(tc.opts, tc.cfg); raw.GetErrorType(err) != "validation" {
			t.Errorf("invalid pipeline configuration: %v", err)
		}
	}
}

func TestHTTP1InformationalLimit(t *testing.T) {
	for _, overflow := range []bool{false, true} {
		t.Run(fmt.Sprintf("overflow=%t", overflow), func(t *testing.T) {
			const hints = 32
			opts := peer(t, func(c net.Conn) error {
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return err
				}
				req.Body.Close()
				var response strings.Builder
				for i := 0; i < hints; i++ {
					fmt.Fprintf(&response, "HTTP/1.1 103 Early Hints\r\nX-Index: %d\r\n\r\n", i)
				}
				if overflow {
					// Withhold the next header block. The status already exceeds the limit.
					response.WriteString("HTTP/1.1 103 Early Hints\r\n")
				} else {
					response.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
				}
				if _, err := io.WriteString(c, response.String()); err != nil {
					return err
				}
				if overflow {
					_, err := c.Read(make([]byte, 1))
					if err != io.EOF {
						return fmt.Errorf("expected client close: %v", err)
					}
				}
				return nil
			})
			opts.ReadTimeout = time.Second
			sender := raw.NewSender()
			defer sender.Close()
			resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatalf("missing response: %v", err)
			}
			defer resp.Close()
			if len(resp.Informational) != hints {
				t.Fatalf("retained %d hints", len(resp.Informational))
			}
			for i, h := range resp.Informational {
				if h.StatusCode != 103 || h.Headers["X-Index"][0] != strconv.Itoa(i) {
					t.Fatalf("hint %d: %+v", i, h)
				}
			}
			if overflow {
				if !errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "protocol" || resp.StatusCode != 0 {
					t.Fatalf("status %d, error %v", resp.StatusCode, err)
				}
			} else if err != nil || resp.StatusCode != 200 || string(resp.Body.Bytes()) != "ok" {
				t.Fatalf("status %d, body %q, error %v", resp.StatusCode, resp.Body.Bytes(), err)
			}
		})
	}
}

func TestHTTP1TruncatedInformationalHeaders(t *testing.T) {
	const wire = "HTTP/1.1 103 Early Hints\r\nLink: </first>\r\n\r\nHTTP/1.1 103 Early Hints\r\nLink: </second>\r\nX-Unfinished: par"
	opts := peer(t, func(c net.Conn) error {
		r, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil {
			return err
		}
		r.Body.Close()
		_, err = io.WriteString(c, wire)
		return err
	})
	sender := raw.NewSender()
	defer sender.Close()
	resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
	if resp == nil {
		t.Fatalf("missing partial response: %v", err)
	}
	defer resp.Close()
	if !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, io.ErrUnexpectedEOF) || !resp.Incomplete || string(resp.Raw.Bytes()) != wire {
		t.Fatalf("error %v, captured %q", err, resp.Raw.Bytes())
	}
	if resp.StatusCode != 0 || resp.StatusLine != "" || len(resp.Headers) != 0 || len(resp.Informational) != 2 {
		t.Fatalf("final status %q, headers %v, interim count %d", resp.StatusLine, resp.Headers, len(resp.Informational))
	}
	for i, h := range resp.Informational {
		if h.StatusCode != 103 || h.Incomplete != (i == 1) || len(h.Headers) != 1 || strings.Join(h.Headers["Link"], ",") != []string{"</first>", "</second>"}[i] {
			t.Fatalf("interim %d: %+v", i, h)
		}
	}
}

func TestHTTP1ResponseHeaderValueBytes(t *testing.T) {
	const previous = "X-Previous: a\tb\xff\r\n"
	for _, tc := range []struct{ name, field string }{
		{"null", "X-Bad: a\x00b\r\n"},
		{"embedded carriage return", "X-Bad: a\rb\r\n"},
		{"folded delete", "X-Bad: first\r\n second\x7f\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := "HTTP/1.1 200 OK\r\n" + previous + tc.field
			opts := peer(t, func(c net.Conn) error {
				r, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return err
				}
				r.Body.Close()
				_, err = io.WriteString(c, wire)
				return err
			})
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatalf("missing response: %v", err)
			}
			defer resp.Close()
			if !errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "protocol" || string(resp.Raw.Bytes()) != wire {
				t.Fatalf("error %v, wire %q", err, resp.Raw.Bytes())
			}
			if len(resp.Headers) != 1 || strings.Join(resp.Headers["X-Previous"], "") != "a\tb\xff" {
				t.Fatalf("parsed headers: %q", resp.Headers)
			}
		})
	}
}

func TestHTTP1PartialTrailers(t *testing.T) {
	const prefix = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: X-First, X-Second\r\n\r\n4\r\ndata\r\n0\r\nX-First: saved\r\n"
	for _, tc := range []struct{ name, tail string }{
		{"complete", "X-Second: done\r\n\r\n"},
		{"truncated", "X-Second: par"},
		{"invalid", "missing-colon\r\n"},
		{"control byte", "X-Second: in\x01valid\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := peer(t, func(c net.Conn) error {
				r, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return err
				}
				r.Body.Close()
				_, err = io.WriteString(c, prefix+tc.tail)
				return err
			})
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatalf("missing response: %v", err)
			}
			defer resp.Close()
			if resp.StatusCode != 200 || string(resp.Raw.Bytes()) != prefix+tc.tail || string(resp.Body.Bytes()) != "data" || strings.Join(resp.Trailers["X-First"], ",") != "saved" {
				t.Fatalf("status %d, body %q, trailers %v, raw %q", resp.StatusCode, resp.Body.Bytes(), resp.Trailers, resp.Raw.Bytes())
			}
			if tc.name == "complete" {
				if err != nil || resp.Incomplete || strings.Join(resp.Trailers["X-Second"], ",") != "done" {
					t.Fatalf("trailers %v error %v", resp.Trailers, err)
				}
				return
			}
			if !resp.Incomplete || !errors.Is(err, raw.ErrIncomplete) || len(resp.Trailers) != 1 {
				t.Fatalf("trailers %v error %v", resp.Trailers, err)
			}
			if tc.name != "truncated" && raw.GetErrorType(err) != "protocol" || tc.name == "truncated" && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("wrong error classification: %v", err)
			}
		})
	}
}

func TestHTTP1ResponseContentLength(t *testing.T) {
	for _, tc := range []struct {
		name, field, payload string
		invalid              bool
	}{
		{"absent", "", "abc", false},
		{"zero", "Content-Length: 0\r\n", "", false},
		{"leading zeros", "Content-Length: 003\r\n", "abc", false},
		{"combined lengths", "Content-Length: 3, 03\r\n", "abc", false},
		{"repeated lengths", "Content-Length: 003\r\ncontent-length: 3\r\n", "abc", false},
		{"conflicting list", "Content-Length: 2, 3\r\n", "", true},
		{"empty list member", "Content-Length: 3, \r\n", "", true},
		{"empty", "Content-Length: \r\n", "", true},
		{"empty transfer encoding", "Transfer-Encoding: \r\n", "", true},
		{"plus", "Content-Length: +3\r\n", "abc", true},
		{"minus zero", "Content-Length: -0\r\n", "", true},
		{"negative", "Content-Length: -1\r\n", "", true},
		{"over limit", "Content-Length: 1099511627777\r\n", "", true},
		{"overflow", "Content-Length: 999999999999999999999\r\n", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := "HTTP/1.1 200 OK\r\n" + tc.field + "\r\n"
			opts := peer(t, func(conn net.Conn) error {
				if err := readMethod(bufio.NewReader(conn), "GET"); err != nil {
					return err
				}
				_, err := io.WriteString(conn, head+tc.payload)
				return err
			})
			sender := raw.NewSender()
			defer sender.Close()
			resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatal("missing response", err)
			}
			defer resp.Close()
			if tc.invalid {
				if !errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "protocol" || !resp.Incomplete || resp.BodyBytes != 0 || string(resp.Raw.Bytes()) != head {
					t.Fatalf("invalid length returned incomplete=%v body=%d raw=%q error=%v", resp.Incomplete, resp.BodyBytes, resp.Raw.Bytes(), err)
				}
			} else if err != nil || resp.Incomplete || string(resp.Body.Bytes()) != tc.payload || string(resp.Raw.Bytes()) != head+tc.payload {
				t.Fatalf("body=%q raw=%q error=%v", resp.Body.Bytes(), resp.Raw.Bytes(), err)
			}
		})
	}
}

func TestHTTP1TruncatedStatusLine(t *testing.T) {
	const hint = "HTTP/1.1 103 Early Hints\r\nLink: </style>\r\n\r\n"
	for _, tc := range []struct{ name, prior, fragment string }{
		{"version", "", "HTTP/1."},
		{"reason", hint, "HTTP/1.1 200 Termin\xe9"},
		{"missing LF", "", "HTTP/1.1 204 OK\r"},
		{"no final bytes", hint, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := tc.prior + tc.fragment
			opts := peer(t, func(c net.Conn) error {
				if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
					return err
				}
				_, err := io.WriteString(c, wire)
				return err
			})
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, io.ErrUnexpectedEOF) || !resp.Incomplete ||
				resp.StatusCode != 0 || resp.StatusLine != tc.fragment || string(resp.Raw.Bytes()) != wire {
				t.Fatalf("status %d, line %q, raw %q, error %v", resp.StatusCode, resp.StatusLine, resp.Raw.Bytes(), err)
			}
			if tc.prior != "" && (len(resp.Informational) != 1 || resp.Informational[0].StatusCode != 103) {
				t.Fatalf("interim responses %+v", resp.Informational)
			}
		})
	}
}

func TestHTTP1StatusLineAtLimit(t *testing.T) {
	const limit = 64 << 10
	const start = "HTTP/1.1 200 "
	for _, size := range []int{limit - 1, limit, limit + 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			line := start + strings.Repeat("x", size-len(start)-2) + "\r\n"
			wire := line + "Content-Length: 0\r\n\r\n"
			opts := peer(t, func(c net.Conn) error {
				if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
					return err
				}
				_, err := io.WriteString(c, wire)
				return err
			})
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if size > limit {
				if !errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "protocol" || resp.StatusCode != 0 ||
					resp.StatusLine != line[:limit] || string(resp.Raw.Bytes()) != line[:limit] {
					t.Fatalf("code %d, line bytes %d, raw bytes %d, error %v", resp.StatusCode, len(resp.StatusLine), resp.RawBytes, err)
				}
			} else if err != nil || resp.StatusCode != 200 || resp.StatusLine != line[:size-2] || string(resp.Raw.Bytes()) != wire {
				t.Fatalf("code %d, line bytes %d, raw bytes %d, error %v", resp.StatusCode, len(resp.StatusLine), resp.RawBytes, err)
			}
		})
	}
}

func TestHTTP1ConfiguredHeaderBudget(t *testing.T) {
	const head = "HTTP/1.1 200 OK\r\n"
	const hint = "HTTP/1.1 103 Early Hints\r\n"
	const chunks = "Transfer-Encoding: chunked\r\n\r\n1\r\nx\r\n0\r\n"
	fields := "X-One: " + strings.Repeat("x", 22) + "\r\nX-Two: " + strings.Repeat("y", 23) + "\r\n\r\n"
	large := "X-Large: " + strings.Repeat("z", 70<<10) + "\r\n\r\n"
	for _, tc := range []struct {
		name, wire, prefix string
		limit              int
		partial            bool
	}{
		{"large accepted", head + large, head + large, len(large), false},
		{"exact block", head + fields, head + fields, len(fields), false},
		{"over final block", head + fields, head + fields[:len(fields)-1], len(fields) - 1, true},
		{"over interim block", hint + fields + head + "\r\n", hint + fields[:len(fields)-1], len(fields) - 1, true},
		{"over trailers", head + chunks + fields, head + chunks + fields[:len(fields)-1], len(fields) - 1, true},
		{"over status", head + "\r\n", head[:10], 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := peer(t, func(c net.Conn) error {
				if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
					return err
				}
				_, err := io.WriteString(c, tc.wire)
				return err
			})
			opts.HTTP1MaxResponseHeaderBytes = tc.limit
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if (err != nil) != tc.partial || errors.Is(err, raw.ErrIncomplete) != tc.partial || resp.Incomplete != tc.partial || string(resp.Raw.Bytes()) != tc.prefix {
				t.Fatalf("incomplete %t, raw bytes %d, expected %d, error %v", resp.Incomplete, resp.RawBytes, len(tc.prefix), err)
			}
		})
	}
}

func TestPipelineConfiguredHeaderBudget(t *testing.T) {
	const fields = "Content-Length: 0\r\nX-Info: first\r\n\r\n"
	const head = "HTTP/1.1 200 OK\r\n"
	const extra = "Content-Length: 0\r\nX-Info: second\r\n\r\n"
	opts := peer(t, func(c net.Conn) error {
		r := bufio.NewReader(c)
		for range 2 {
			if err := readMethod(r, "GET"); err != nil {
				return err
			}
		}
		_, err := io.WriteString(c, head+fields+head+extra)
		return err
	})
	opts.HTTP1MaxResponseHeaderBytes = len(fields)
	p, err := raw.NewPipelineClient(opts, raw.PipelineConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	results := p.DoBatch(context.Background(), [][]byte{request("GET", "/one"), request("GET", "/two")})
	for i, result := range results {
		if result.Response == nil {
			t.Fatalf("response %d missing: %v", i, result.Err)
		}
		defer result.Response.Close()
	}
	if results[0].Err != nil || string(results[0].Response.Raw.Bytes()) != head+fields ||
		!errors.Is(results[1].Err, raw.ErrIncomplete) || string(results[1].Response.Raw.Bytes()) != head+extra[:len(fields)] {
		t.Fatalf("pipeline errors %v, %v", results[0].Err, results[1].Err)
	}
}

func TestHTTP1ConfiguredContentLength(t *testing.T) {
	const large = 1<<40 + 1
	for _, tc := range []struct {
		name          string
		length, limit int64
		wantBody      string
		reject, short bool
	}{
		{"exact", 3, 3, "abc", false, false},
		{"one over", 3, 2, "", true, false},
		{"large with default", large, 0, "", true, false},
		{"large with override", large, large, "abc", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := peer(t, func(c net.Conn) error {
				if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
					return err
				}
				_, err := fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\nabc", tc.length)
				return err
			})
			opts.HTTP1MaxContentLength = tc.limit
			var delivered strings.Builder
			opts.ResponseBodyWriter = &delivered
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if resp.Incomplete != (tc.short || tc.reject) || (err != nil) != resp.Incomplete ||
				errors.Is(err, io.ErrUnexpectedEOF) != tc.short || (raw.GetErrorType(err) == "protocol") != tc.reject ||
				string(resp.Body.Bytes()) != tc.wantBody || delivered.String() != tc.wantBody {
				t.Fatalf("stored %q, delivered %q, error %v", resp.Body.Bytes(), delivered.String(), err)
			}
		})
	}
}

func TestPipelineConfiguredContentLength(t *testing.T) {
	opts := peer(t, func(c net.Conn) error {
		r := bufio.NewReader(c)
		for range 2 {
			if err := readMethod(r, "GET"); err != nil {
				return err
			}
		}
		_, err := io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nokHTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\nabc")
		return err
	})
	opts.HTTP1MaxContentLength = 2
	p, err := raw.NewPipelineClient(opts, raw.PipelineConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	results := p.DoBatch(context.Background(), [][]byte{request("GET", "/a"), request("GET", "/b")})
	for _, r := range results {
		if r.Response == nil {
			t.Fatal(r.Err)
		}
		defer r.Response.Close()
	}
	if results[0].Err != nil || string(results[0].Response.Body.Bytes()) != "ok" ||
		!errors.Is(results[1].Err, raw.ErrIncomplete) || raw.GetErrorType(results[1].Err) != "protocol" || results[1].Response.BodyBytes != 0 {
		t.Fatalf("pipeline results %+v", results)
	}
}

func TestChunkedPartialLargeChunk(t *testing.T) {
	const head = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"
	const chunks = "3\r\nabc\r\n10000000001\r\n\x00\xff"
	opts := peer(t, func(c net.Conn) error {
		if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
			return err
		}
		_, err := io.WriteString(c, head+chunks)
		return err
	})
	var delivered strings.Builder
	opts.ResponseBodyWriter = &delivered
	s := raw.NewSender()
	defer s.Close()
	resp, err := s.Do(context.Background(), request("GET", "/"), opts)
	if resp == nil {
		t.Fatal(err)
	}
	defer resp.Close()
	const want = "abc\x00\xff"
	if !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(err, raw.ErrIncomplete) || delivered.String() != want ||
		string(resp.Body.Bytes()) != want || string(resp.Raw.Bytes()) != head+chunks || resp.BodyWriterBytes != int64(len(want)) {
		t.Fatalf("body %x, delivered %x, raw %x, error %v", resp.Body.Bytes(), delivered.String(), resp.Raw.Bytes(), err)
	}
}

func TestHTTP1ChunkLineBudget(t *testing.T) {
	const head = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"
	for _, size := range []int{32, 70 << 10} {
		for _, complete := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d/complete=%t", size, complete), func(t *testing.T) {
				done := make(chan struct{})
				line := "1;x=" + strings.Repeat("a", size-6)
				tail := "\r\nx\r\n0\r\n\r\n"
				if !complete {
					tail = "aa"
				}
				wire := head + line + tail
				opts := peer(t, func(c net.Conn) error {
					if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
						return err
					}
					if _, err := io.WriteString(c, wire); err != nil {
						return err
					}
					<-done
					return nil
				})
				defer close(done)
				opts.HTTP1MaxChunkLineBytes = size
				s := raw.NewSender()
				defer s.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				resp, err := s.Do(ctx, request("GET", "/"), opts)
				if resp == nil {
					t.Fatal(err)
				}
				defer resp.Close()
				if ctx.Err() != nil || string(resp.Raw.Bytes()) != wire {
					t.Fatalf("raw size %d expected %d, error %v", resp.RawBytes, len(wire), err)
				}
				if complete {
					if err != nil || string(resp.Body.Bytes()) != "x" {
						t.Fatalf("body %q, error %v", resp.Body.Bytes(), err)
					}
				} else if raw.GetErrorType(err) != "protocol" || !errors.Is(err, raw.ErrIncomplete) || resp.BodyBytes != 0 {
					t.Fatalf("unterminated line body size %d, error %v", resp.BodyBytes, err)
				}
			})
		}
	}
}

func TestHTTP1ChunkFraming(t *testing.T) {
	const head = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: X-End\r\n\r\n"
	for _, tc := range []struct {
		name, tail, body string
		hold             bool
		want             error
	}{
		{"complete", "4 ; name = \"a;b\\\"c\"; flag\r\ndata\r\n0\r\nX-End: saved\r\n\r\n", "data", false, nil},
		{"bad delimiter", "4\r\ndataX", "data", true, raw.ErrIncomplete},
		{"bare LF delimiter", "4\r\ndata\n", "data", true, raw.ErrIncomplete},
		{"bare LF size", "4\n", "", true, raw.ErrIncomplete},
		{"bare LF trailer", "4\r\ndata\r\n0\r\nX-End: saved\r\n\n", "data", true, raw.ErrIncomplete},
		{"short delimiter", "4\r\ndata\r", "data", false, io.ErrUnexpectedEOF},
		{"open quoted extension", "4\r\ndata\r\n1;name=\"unfinished\r\n", "data", true, raw.ErrIncomplete},
		{"empty extension", "4\r\ndata\r\n0;\r\n", "data", true, raw.ErrIncomplete},
		{"leading space in size", "4\r\ndata\r\n 1\r\n", "data", true, raw.ErrIncomplete},
	} {
		for _, pipelined := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pipelined=%t", tc.name, pipelined), func(t *testing.T) {
				release := make(chan struct{})
				opts := peer(t, func(conn net.Conn) error {
					if err := readMethod(bufio.NewReader(conn), "GET"); err != nil {
						return err
					}
					_, err := io.WriteString(conn, head+tc.tail)
					if tc.hold && err == nil {
						<-release
					}
					return err
				})
				defer close(release)
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				var resp *raw.Response
				var err error
				if pipelined {
					pipeline, openErr := raw.NewPipelineClient(opts, raw.PipelineConfig{})
					if openErr != nil {
						t.Fatal(openErr)
					}
					defer pipeline.Close()
					resp, err = pipeline.Do(ctx, request("GET", "/"))
				} else {
					sender := raw.NewSender()
					defer sender.Close()
					resp, err = sender.Do(ctx, request("GET", "/"), opts)
				}
				if resp == nil {
					t.Fatal(err)
				}
				defer resp.Close()
				if string(resp.Raw.Bytes()) != head+tc.tail || string(resp.Body.Bytes()) != tc.body {
					t.Fatalf("body=%q, raw=%q, error=%v", resp.Body.Bytes(), resp.Raw.Bytes(), err)
				}
				if strings.Contains(tc.tail, "X-End: saved") && !slices.Equal(resp.TrailerValues("X-End"), []string{"saved"}) {
					t.Fatalf("lost complete trailer before the final boundary: %v", resp.Trailers)
				}
				if tc.want == nil {
					if err != nil || resp.Incomplete {
						t.Fatalf("complete response: trailers=%v, error=%v", resp.Trailers, err)
					}
				} else if !errors.Is(err, tc.want) || !resp.Incomplete || ctx.Err() != nil ||
					(tc.hold && raw.GetErrorType(err) != string(raw.ErrorTypeProtocol)) {
					t.Fatalf("incomplete response: error=%v, context=%v", err, ctx.Err())
				}
			})
		}
	}
}

func TestPipelineCloseInsideResponseWriter(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("writerError=%t", fail), func(t *testing.T) {
			opts := peer(t, func(c net.Conn) error {
				r := bufio.NewReader(c)
				for range 2 {
					if err := readMethod(r, "GET"); err != nil {
						return err
					}
				}
				_, err := io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nfirstHTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\nsecond")
				return err
			})
			var p *raw.PipelineClient
			writeErr := errors.New("destination full")
			writerTimedOut := errors.New("Close waited for response writer")
			opts.ResponseBodyWriter = responseWriterFunc(func(data []byte) (int, error) {
				if string(data) != "first" {
					return 0, fmt.Errorf("unexpected payload %q", data)
				}
				done := make(chan error, 1)
				go func() { done <- p.Close() }()
				select {
				case err := <-done:
					if fail {
						return 2, errors.Join(writeErr, err)
					}
					return len(data), err
				case <-time.After(2 * time.Second):
					return 0, writerTimedOut
				}
			})
			var err error
			p, err = raw.NewPipelineClient(opts, raw.PipelineConfig{MaxInFlight: 2})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			results := p.DoBatch(ctx, [][]byte{request("GET", "/one"), request("GET", "/two"), request("GET", "/three")})
			for _, r := range results {
				if r.Response != nil {
					defer r.Response.Close()
				}
			}
			first := results[0]
			wantAccepted := int64(5)
			if fail {
				wantAccepted = 2
			}
			if first.Response == nil || first.Response.Incomplete != fail || first.Response.BodyWriterBytes != wantAccepted || string(first.Response.Body.Bytes()) != "first" {
				t.Fatalf("first response=%v error=%v", first.Response != nil, first.Err)
			}
			if fail && (!errors.Is(first.Err, writeErr) || !errors.Is(first.Err, raw.ErrIncomplete) || !errors.Is(first.Err, net.ErrClosed)) || !fail && first.Err != nil {
				t.Fatalf("first response=%v error=%v", first.Response != nil, first.Err)
			}
			if results[1].Response != nil || !errors.Is(results[1].Err, raw.ErrOutcomeUnknown) || !errors.Is(results[1].Err, net.ErrClosed) {
				t.Fatalf("in-flight sibling %+v", results[1])
			}
			if results[2].Response != nil || errors.Is(results[2].Err, raw.ErrOutcomeUnknown) || !errors.Is(results[2].Err, net.ErrClosed) {
				t.Fatalf("queued sibling %+v", results[2])
			}
		})
	}
}

func TestPipelineCloseDuringTLSVerification(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.InsecureTLS = true
	var p *raw.PipelineClient
	verified := make(chan error, 1)
	stalled := errors.New("pipeline closure waited on TLS verifier")
	opts.TLSConfig = &tls.Config{VerifyConnection: func(tls.ConnectionState) (err error) {
		defer func() { verified <- err }()
		done := make(chan error, 1)
		go func() { done <- p.Close() }()
		select {
		case err := <-done:
			return err
		case <-time.After(2 * time.Second):
			return stalled
		}
	}}
	var err error
	p, err = raw.NewPipelineClient(opts, raw.PipelineConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	resp, err := p.Do(ctx, request("GET", "/"))
	if resp != nil {
		defer resp.Close()
	}
	select {
	case verifyErr := <-verified:
		if verifyErr != nil {
			t.Fatal(verifyErr)
		}
	case <-ctx.Done():
		t.Fatal("verifier did not finish")
	}
	if !errors.Is(err, net.ErrClosed) || errors.Is(err, stalled) || errors.Is(err, raw.ErrOutcomeUnknown) || resp != nil || calls.Load() != 0 {
		t.Fatalf("response=%t error=%v application requests=%d", resp != nil, err, calls.Load())
	}
}

func TestHTTP1CancelOnFinalPayload(t *testing.T) {
	const wire = "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\nx"
	opts := peer(t, func(c net.Conn) error {
		if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
			return err
		}
		_, err := io.WriteString(c, wire)
		return err
	})
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cause := errors.New("stop on final payload")
	opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
		cancel(cause)
		return len(p), nil
	})
	s := raw.NewSender()
	defer s.Close()
	resp, err := s.Do(ctx, request("GET", "/"), opts)
	if resp == nil {
		t.Fatalf("missing complete response: %v", err)
	}
	defer resp.Close()
	if !errors.Is(err, cause) || !errors.Is(err, context.Canceled) || resp.Incomplete || string(resp.Raw.Bytes()) != wire || resp.BodyWriterBytes != 1 {
		t.Fatalf("error %v, incomplete %t, wire %q, writer bytes %d", err, resp.Incomplete, resp.Raw.Bytes(), resp.BodyWriterBytes)
	}
}

func TestPipelineCancelOnFinalPayload(t *testing.T) {
	const wire = "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\nx"
	opts := peer(t, func(c net.Conn) error {
		r := bufio.NewReader(c)
		for range 2 {
			if err := readMethod(r, "GET"); err != nil {
				return err
			}
		}
		_, err := io.WriteString(c, wire)
		return err
	})
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cause := errors.New("stop pipeline on final byte")
	opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
		cancel(cause)
		return len(p), nil
	})
	p, err := raw.NewPipelineClient(opts, raw.PipelineConfig{MaxInFlight: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	result := p.DoBatch(ctx, [][]byte{request("GET", "/first"), request("GET", "/second"), request("GET", "/third")})
	for _, r := range result {
		if r.Response != nil {
			defer r.Response.Close()
		}
		if !errors.Is(r.Err, context.Canceled) || !errors.Is(r.Err, cause) {
			t.Fatalf("missing caller cancellation: %v", r.Err)
		}
	}
	first := result[0]
	if first.Response == nil || first.Response.Incomplete || first.Response.BodyWriterBytes != 1 || string(first.Response.Raw.Bytes()) != wire ||
		errors.Is(first.Err, raw.ErrIncomplete) || errors.Is(first.Err, raw.ErrOutcomeUnknown) {
		t.Fatalf("complete first response: %+v", first)
	}
	if result[1].Response != nil || !errors.Is(result[1].Err, raw.ErrOutcomeUnknown) ||
		result[2].Response != nil || errors.Is(result[2].Err, raw.ErrOutcomeUnknown) {
		t.Fatalf("in-flight and queued siblings: %+v", result[1:])
	}
}

func TestIdlePipelineReleasesRequestContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	p, err := raw.NewPipelineClient(raw.DefaultOptions("http", addr.IP.String(), addr.Port), raw.PipelineConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	type contextKey struct{}
	collected := make(chan struct{})
	func() {
		value := new([4096]byte)
		runtime.AddCleanup(value, func(done chan struct{}) { close(done) }, collected)
		ctx := context.WithValue(context.Background(), contextKey{}, value)
		resp, err := p.Do(ctx, request("GET", "/"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Close()
	}()
	deadline := time.After(3 * time.Second)
	for {
		runtime.GC()
		select {
		case <-collected:
			return
		case <-deadline:
			t.Fatal("idle pipeline retained the completed request context")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestHTTP1ForbiddenTrailerClosesConnection(t *testing.T) {
	const prefix = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n1\r\nx\r\n0\r\nX-End: saved\r\n"
	for _, pipeline := range []bool{false, true} {
		for _, field := range []string{"cOnTeNt-LeNgTh: 1", "Connection: keep-alive", "Upgrade: example"} {
			t.Run(fmt.Sprintf("pipeline=%t/%s", pipeline, field), func(t *testing.T) {
				wire := prefix + field + "\r\n"
				closed := make(chan struct{})
				opts := peer(t, func(c net.Conn) error {
					if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
						return err
					}
					if _, err := io.WriteString(c, wire); err != nil {
						return err
					}
					_, err := c.Read(make([]byte, 1))
					if err != io.EOF {
						return fmt.Errorf("waiting for client close: %v", err)
					}
					close(closed)
					return nil
				})
				opts.ReadTimeout = 300 * time.Millisecond
				opts.ReuseConnection = true
				var resp *raw.Response
				var err error
				if pipeline {
					p, e := raw.NewPipelineClient(opts, raw.PipelineConfig{})
					if e != nil {
						t.Fatal(e)
					}
					defer p.Close()
					resp, err = p.Do(context.Background(), request("GET", "/"))
				} else {
					s := raw.NewSender()
					defer s.Close()
					resp, err = s.Do(context.Background(), request("GET", "/"), opts)
				}
				if resp == nil {
					t.Fatalf("missing response: %v", err)
				}
				defer resp.Close()
				if !resp.Incomplete || !errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "protocol" || len(resp.Trailers) != 1 || strings.Join(resp.TrailerValues("X-End"), ",") != "saved" || string(resp.Body.Bytes()) != "x" || string(resp.Raw.Bytes()) != wire {
					t.Fatalf("trailers %v, body %q, raw %q, error %v", resp.Trailers, resp.Body.Bytes(), resp.Raw.Bytes(), err)
				}
				select {
				case <-closed:
				case <-time.After(time.Second):
					t.Fatal("invalid response kept the connection open")
				}
			})
		}
	}
}

func TestPipelinePreparedRequestBudget(t *testing.T) {
	for _, size := range []int{0, 64 << 10} {
		t.Run(fmt.Sprintf("body-%d", size), func(t *testing.T) {
			input := []byte("GET http://test/budget HTTP/1.1\r\nHost: test\r\n\r\n")
			if size != 0 {
				input = append([]byte(fmt.Sprintf("POST http://test/budget HTTP/1.1\r\nHost: test\r\nContent-Length: %d\r\n\r\n", size)), bytes.Repeat([]byte{0xff}, size)...)
			}
			req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(input)))
			if err != nil {
				t.Fatal(err)
			}
			var prepared bytes.Buffer
			if err := req.Write(&prepared); err != nil {
				t.Fatal(err)
			}
			req.Body.Close()
			if prepared.Len() <= len(input) {
				t.Fatal("fixture requires a larger serialized request")
			}
			sibling := []byte("GET /next HTTP/1.1\r\nHost: test\r\n\r\n")
			for _, limit := range []int{0, prepared.Len(), prepared.Len() - 1} {
				t.Run(fmt.Sprint(limit), func(t *testing.T) {
					reject := limit > 0 && prepared.Len() > limit
					opts := peer(t, func(c net.Conn) error {
						r := bufio.NewReader(c)
						expected := [][]byte{prepared.Bytes(), sibling}
						if reject {
							expected = expected[1:]
						}
						for _, want := range expected {
							got := make([]byte, len(want))
							if _, err := io.ReadFull(r, got); err != nil {
								return err
							}
							if !bytes.Equal(got, want) {
								return fmt.Errorf("unexpected wire bytes %q", got)
							}
							if _, err := io.WriteString(c, "HTTP/1.1 204 No Content\r\n\r\n"); err != nil {
								return err
							}
						}
						return nil
					})
					p, err := raw.NewPipelineClient(opts, raw.PipelineConfig{MaxRequestBytes: int64(limit)})
					if err != nil {
						t.Fatal(err)
					}
					defer p.Close()
					result := p.DoBatch(context.Background(), [][]byte{input, sibling})
					for _, res := range result {
						if res.Response != nil {
							defer res.Response.Close()
						}
					}
					if reject {
						if result[0].Response != nil || raw.GetErrorType(result[0].Err) != "validation" || errors.Is(result[0].Err, raw.ErrOutcomeUnknown) {
							t.Errorf("expected local size rejection: %+v", result[0])
						}
					} else if result[0].Err != nil || result[0].Response.StatusCode != 204 {
						t.Errorf("first request: %+v", result[0])
					}
					if result[1].Err != nil || result[1].Response.StatusCode != 204 {
						t.Errorf("next request: %+v", result[1])
					}
				})
			}
		})
	}
}

func TestProxyConnectFailureKeepsProtocolDiagnostics(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, reason := range []string{"connection preface unavailable", "HTTP/2 protocol error reported by upstream",
			"connection reset by peer", "server sent GOAWAY", ""} {
			t.Run(protocol+"/"+reason, func(t *testing.T) {
				var calls atomic.Int32
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					calls.Add(1)
					if req.Method != http.MethodConnect {
						t.Errorf("proxy received %s, want CONNECT", req.Method)
					}
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					if reason == "" {
						return
					}
					conn.SetWriteDeadline(time.Now().Add(time.Second))
					if _, err := fmt.Fprintf(conn, "HTTP/1.1 502 %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", reason); err != nil {
						t.Error(err)
					}
				}))
				defer proxy.Close()
				addr := proxy.Listener.Addr().(*net.TCPAddr)
				opts := raw.DefaultOptions("https", "127.0.0.1", 443)
				opts.Protocol = protocol
				opts.EnableProtocolFallback = true
				opts.ReuseConnection = true
				opts.Proxy = &raw.ProxyConfig{Type: "http", Host: addr.IP.String(), Port: addr.Port}
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				sender := raw.NewSender()
				defer sender.Close()
				resp, err := sender.Do(ctx, request("GET", "/"), opts)
				if resp != nil {
					defer resp.Close()
				}
				var proxyErr *raw.ProxyError
				if resp != nil || !errors.As(err, &proxyErr) || raw.GetErrorType(err) != "proxy" ||
					proxyErr.Operation != "connect" || proxyErr.ProxyAddr != addr.String() || calls.Load() != 1 {
					t.Fatalf("response=%v proxy calls=%d error=%v", resp, calls.Load(), err)
				}
				var refusal *raw.ProxyConnectStatusError
				if reason == "" {
					if errors.As(err, &refusal) || !(errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
						t.Fatalf("expected proxy EOF cause: %v", err)
					}
				} else if !errors.As(err, &refusal) || refusal.StatusCode != 502 || refusal.Status != "502 "+reason {
					t.Fatalf("expected status and reason: %v", err)
				}
			})
		}
	}
}
