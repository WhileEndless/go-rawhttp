package integration

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	h2 "github.com/WhileEndless/go-rawhttp/pkg/http2"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	"github.com/gorilla/websocket"
)

func TestDoFramesReportsProxyAndTLS(t *testing.T) {
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/upload" {
			_, _ = io.Copy(w, req.Body)
			return
		}
		fmt.Fprint(w, req.URL.Path)
	}))
	origin.EnableHTTP2 = true
	origin.StartTLS()
	defer origin.Close()
	target := origin.Listener.Addr().(*net.TCPAddr)
	var connects atomic.Int32
	proxy := httptest.NewServer(loopbackConnectHandler(t, target, target.String(), &connects, establishedConnectReply))
	defer proxy.Close()
	proxyAddr := proxy.Listener.Addr().(*net.TCPAddr)

	opts := h2.DefaultOptions()
	opts.ReuseConnection = true
	opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})}
	opts.Proxy = &h2.ProxyConfig{Type: "http", Host: proxyAddr.IP.String(), Port: proxyAddr.Port}
	client := h2.NewClient(opts)
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	var connectionID uint64
	for _, tc := range []struct {
		id         uint32
		path, body string
	}{
		{1, "/first", "/first"},
		{3, "/converted", "/converted"},
		{5, "/upload", "a\x00b"},
	} {
		var resp *h2.Response
		var err error
		switch tc.id {
		case 3:
			req := []byte("GET " + tc.path + " HTTP/1.1\r\nHost: " + target.String() + "\r\n\r\n")
			resp, err = client.Do(ctx, req, target.IP.String(), target.Port, "https")
		default:
			head := &h2.HeadersFrame{StreamId: tc.id, EndHeaders: true, EndStream: tc.id == 1,
				Headers: map[string]string{":method": "GET", ":scheme": "https", ":authority": target.String(), ":path": tc.path}}
			frames := []h2.Frame{head}
			if tc.id == 5 {
				head.Headers[":method"] = "POST"
				frames = append(frames, &h2.DataFrame{StreamId: tc.id, EndStream: true, Data: []byte(tc.body)})
			}
			resp, err = client.DoFrames(ctx, frames, target.IP.String(), target.Port, "https")
		}
		if err != nil || resp == nil || string(resp.Body) != tc.body {
			t.Fatalf("%s response=%+v, error=%v", tc.path, resp, err)
		}
		if tc.id == 1 {
			connectionID = resp.ConnectionID
		}
		if connectionID == 0 || resp.ConnectionID != connectionID || resp.ConnectionReused != (tc.id != 1) ||
			!resp.ProxyUsed || resp.ProxyType != "http" || resp.ProxyAddr != proxyAddr.String() || resp.RemoteAddr != proxyAddr.String() ||
			resp.LocalAddr == "" || resp.NegotiatedProtocol != "h2" || resp.TLSVersion == "" || !resp.TLSChainVerified ||
			resp.Metrics == nil || resp.Metrics.TTFB <= 0 || resp.TotalTime <= 0 {
			t.Fatalf("%s missing connection diagnostics: %+v", tc.path, resp)
		}
	}
	if got := connects.Load(); got != 1 {
		t.Fatalf("proxy received %d CONNECT requests, want one", got)
	}
}

func TestHTTPSProxyTLSLayers(t *testing.T) {
	var connects, requests atomic.Int32
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, r.Proto+"\x00ok")
	}))
	origin.EnableHTTP2 = true
	origin.StartTLS()
	defer origin.Close()
	target := origin.Listener.Addr().(*net.TCPAddr)

	// CONNECT framing fields are ignored before the inner TLS handshake.
	const reply = "HTTP/1.1 200 Established\r\nTransfer-Encoding: gzip\r\nContent-Length: unavailable\r\n\r\n"
	proxy := startHTTPSConnectProxyWithReply(t, target, &connects, reply)
	proxyAddr := proxy.Listener.Addr().(*net.TCPAddr)
	originRoots, proxyRoots := x509.NewCertPool(), x509.NewCertPool()
	originRoots.AddCert(origin.Certificate())
	proxyRoots.AddCert(proxy.Certificate())

	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, tc := range []struct {
			name               string
			outer, inner       *x509.CertPool
			connects, requests int32
		}{
			{"trusted", proxyRoots, originRoots, 1, 1},
			{"untrusted proxy", originRoots, originRoots, 0, 0},
			{"untrusted origin", proxyRoots, proxyRoots, 1, 0},
		} {
			t.Run(proto+"/"+tc.name, func(t *testing.T) {
				beforeConnect, beforeRequest := connects.Load(), requests.Load()
				opts := raw.DefaultOptions("https", target.IP.String(), target.Port)
				opts.Protocol = proto
				opts.TLSConfig = &tls.Config{RootCAs: tc.inner}
				opts.Proxy = &raw.ProxyConfig{Type: "https", Host: proxyAddr.IP.String(), Port: proxyAddr.Port,
					TLSConfig: &tls.Config{RootCAs: tc.outer, NextProtos: []string{"h2", "http/1.1"}}}
				s := raw.NewSender()
				defer s.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				resp, err := s.Do(ctx, []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"), opts)
				if resp != nil {
					defer resp.Close()
				}
				if tc.requests == 1 {
					want := "HTTP/1.1\x00ok"
					if proto == "http/2" {
						want = "HTTP/2.0\x00ok"
					}
					if err != nil || resp == nil || string(resp.Body.Bytes()) != want {
						t.Fatalf("expected %q: response %v, error %v", want, resp, err)
					}
				} else if err == nil {
					t.Fatal("expected TLS rejection")
				}
				if c, r := connects.Load()-beforeConnect, requests.Load()-beforeRequest; c != tc.connects || r != tc.requests {
					t.Fatalf("observed CONNECT=%d GET=%d, want %d/%d", c, r, tc.connects, tc.requests)
				}
			})
		}
	}
}

func TestHTTPSProxyTrustPolicyOnPooledPlainHTTP(t *testing.T) {
	var connects, requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		io.WriteString(w, "ok")
	}))
	defer origin.Close()
	target := origin.Listener.Addr().(*net.TCPAddr)
	proxy := startHTTPSConnectProxy(t, target, &connects)
	addr := proxy.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("http", target.IP.String(), target.Port)
	opts.Protocol = "http/1.1"
	opts.Proxy = &raw.ProxyConfig{Type: "https", Host: addr.IP.String(), Port: addr.Port}
	opts.ReuseConnection = true
	sender := raw.NewSender()
	defer sender.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var id uint64
	for _, insecure := range []bool{true, false, true} {
		opts.InsecureTLS = insecure
		resp, err := sender.Do(ctx, []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"), opts)
		if resp != nil {
			defer resp.Close()
		}
		if !insecure {
			var verifyErr *tls.CertificateVerificationError
			if resp != nil || !errors.As(err, &verifyErr) {
				t.Fatalf("expected proxy certificate verification error, got response=%v err=%v", resp, err)
			}
			continue
		}
		if err != nil || resp == nil || string(resp.Body.Bytes()) != "ok" || resp.ConnectionID == 0 || (id != 0 && (id != resp.ConnectionID || !resp.ConnectionReused)) {
			t.Fatalf("expected a usable pooled tunnel: response=%v err=%v", resp, err)
		}
		id = resp.ConnectionID
	}
	if connects.Load() != 1 || requests.Load() != 2 {
		t.Fatalf("observed CONNECT=%d GET=%d", connects.Load(), requests.Load())
	}
}

// Forward exclusively to the loopback server supplied by the test.
func startHTTPSConnectProxy(t *testing.T, target *net.TCPAddr, connects *atomic.Int32) *httptest.Server {
	t.Helper()
	return startHTTPSConnectProxyWithReply(t, target, connects, establishedConnectReply)
}

func startHTTPSConnectProxyWithReply(t *testing.T, target *net.TCPAddr, connects *atomic.Int32, reply string) *httptest.Server {
	t.Helper()
	proxy := httptest.NewUnstartedServer(loopbackConnectHandler(t, target, target.String(), connects, reply))
	cert, err := generateSelfSigned()
	if err != nil {
		t.Fatal(err)
	}
	proxy.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	proxy.EnableHTTP2 = true
	proxy.StartTLS()
	t.Cleanup(proxy.Close)
	return proxy
}

const establishedConnectReply = "HTTP/1.1 200 Established\r\n\r\n"

func loopbackConnectHandler(t *testing.T, target *net.TCPAddr, authority string, connects *atomic.Int32, reply string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.RequestURI != authority || r.Proto != "HTTP/1.1" {
			http.Error(w, "unexpected CONNECT", http.StatusBadRequest)
			return
		}
		connects.Add(1)
		upstream, err := net.DialTimeout("tcp", target.String(), time.Second)
		if err != nil {
			t.Error(err)
			return
		}
		defer upstream.Close()
		downstream, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer downstream.Close()
		if _, err := io.WriteString(downstream, reply); err != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			io.Copy(upstream, rw.Reader)
			upstream.Close()
			close(done)
		}()
		io.Copy(downstream, upstream)
		downstream.Close()
		<-done
	})
}

func TestWebSocketHTTPSProxy(t *testing.T) {
	// Extended CONNECT support in the Go HTTP/2 server is set at startup.
	if os.Getenv("RAWHTTP_TEST_PROXY_XCONNECT") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWebSocketHTTPSProxy$", "-test.timeout=30s")
		cmd.Env = append(os.Environ(), "RAWHTTP_TEST_PROXY_XCONNECT=1", "GODEBUG="+os.Getenv("GODEBUG")+",http2xconnect=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	payload := bytes.Repeat([]byte{0, 255, 13, 10, 128}, 18000)
	var connects, requests atomic.Int32
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.RequestURI() != "/ws%2Fecho?q=%2B" {
			t.Errorf("request URI %q", r.URL.RequestURI())
			return
		}
		if r.ProtoMajor == 2 {
			if r.Method != "CONNECT" || r.Header.Get(":protocol") != "websocket" {
				t.Error("expected extended CONNECT")
				return
			}
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			data, op, err := wsutil.ReadClientData(struct {
				io.Reader
				io.Writer
			}{r.Body, w})
			if err != nil || op != ws.OpBinary || !bytes.Equal(data, payload) {
				t.Errorf("extended CONNECT binary message: %v", err)
				return
			}
			if err := wsutil.WriteServerBinary(w, data); err != nil {
				t.Error(err)
			}
			return
		}
		var upgrader websocket.Upgrader
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		kind, data, err := c.ReadMessage()
		if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(data, payload) {
			t.Errorf("Upgrade binary message: %v", err)
			return
		}
		if err := c.WriteMessage(kind, data); err != nil {
			t.Error(err)
		}
	}))
	origin.EnableHTTP2 = true
	origin.StartTLS()
	defer origin.Close()
	target := origin.Listener.Addr().(*net.TCPAddr)
	proxy := startHTTPSConnectProxy(t, target, &connects)
	proxyAddr := proxy.Listener.Addr().(*net.TCPAddr)
	originRoots, proxyRoots := x509.NewCertPool(), x509.NewCertPool()
	originRoots.AddCert(origin.Certificate())
	proxyRoots.AddCert(proxy.Certificate())
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, trust := range []string{"both", "proxy only", "origin only"} {
			t.Run(proto+"/"+trust, func(t *testing.T) {
				beforeConnect, beforeRequest := connects.Load(), requests.Load()
				opts := raw.WebSocketOptions{}
				opts.Transport.Protocol = proto
				opts.Transport.TLSConfig = &tls.Config{RootCAs: originRoots}
				opts.Transport.Proxy = &raw.ProxyConfig{Type: "https", Host: proxyAddr.IP.String(), Port: proxyAddr.Port, TLSConfig: &tls.Config{RootCAs: proxyRoots, NextProtos: []string{"h2", "http/1.1"}}}
				if trust == "proxy only" {
					opts.Transport.TLSConfig.RootCAs = proxyRoots
				}
				if trust == "origin only" {
					opts.Transport.Proxy.TLSConfig.RootCAs = originRoots
				}
				s := raw.NewSender()
				defer s.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				type session interface {
					ReadMessage() (int, []byte, error)
					WriteMessage(int, []byte) error
					Close() error
				}
				var conn session
				var err error
				var resp *http.Response
				url := "wss://" + target.String() + "/ws%2Fecho?q=%2B"
				wantStatus := 101
				if proto == "http/2" {
					conn, resp, err = s.DialHTTP2WebSocket(ctx, url, opts)
					wantStatus = 200
				} else {
					conn, resp, err = s.DialWebSocket(ctx, url, opts)
				}
				if err == nil {
					defer conn.Close()
				}
				wantConnect, wantRequest := int32(1), int32(1)
				if trust == "both" {
					if err != nil || resp.StatusCode != wantStatus {
						t.Fatalf("handshake response %v, error %v", resp, err)
					}
					if err := conn.WriteMessage(websocket.BinaryMessage, payload); err != nil {
						t.Fatal(err)
					}
					kind, echo, err := conn.ReadMessage()
					if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(payload, echo) {
						t.Fatalf("echo type %d bytes %d error %v", kind, len(echo), err)
					}
					// The origin deliberately ends the session without a WebSocket Close frame.
					if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
						t.Fatalf("missing abnormal closure indication: %v", err)
					}
				} else {
					wantRequest = 0
					if trust == "origin only" {
						wantConnect = 0
					}
					if err == nil {
						t.Fatal("expected certificate rejection")
					}
				}
				if c, r := connects.Load()-beforeConnect, requests.Load()-beforeRequest; c != wantConnect || r != wantRequest {
					t.Fatalf("proxy CONNECT %d origin requests %d, want %d/%d", c, r, wantConnect, wantRequest)
				}
			})
		}
	}
}

func TestHTTPSProxyVerifierAcrossRequests(t *testing.T) {
	var connects, requests atomic.Int32
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, r.Proto)
	}))
	origin.EnableHTTP2 = true
	origin.StartTLS()
	defer origin.Close()
	target := origin.Listener.Addr().(*net.TCPAddr)
	proxy := startHTTPSConnectProxy(t, target, &connects)
	proxyAddr := proxy.Listener.Addr().(*net.TCPAddr)
	roots := x509.NewCertPool()
	roots.AddCert(proxy.Certificate())
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			startConnects, startRequests := connects.Load(), requests.Load()
			opts := raw.DefaultOptions("https", target.IP.String(), target.Port)
			opts.Protocol, opts.ReuseConnection = proto, true
			opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})}
			opts.Proxy = &raw.ProxyConfig{Type: "https", Host: proxyAddr.IP.String(), Port: proxyAddr.Port}
			s := raw.NewSender()
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			rejected := errors.New("proxy certificate rejected by caller")
			var checks atomic.Int32
			for i := range 3 {
				opts.Proxy.TLSConfig = &tls.Config{RootCAs: roots, VerifyConnection: func(state tls.ConnectionState) error {
					checks.Add(1)
					if !state.PeerCertificates[0].Equal(proxy.Certificate()) {
						return errors.New("unexpected proxy certificate")
					}
					if i == 1 {
						return rejected
					}
					return nil
				}}
				resp, err := s.Do(ctx, []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"), opts)
				if resp != nil {
					defer resp.Close()
				}
				if i == 1 {
					if !errors.Is(err, rejected) || resp != nil {
						t.Fatalf("proxy rejection response %v error %v", resp, err)
					}
				} else if err != nil || resp == nil || resp.StatusCode != 200 {
					t.Fatalf("exchange %d failed: %v", i, err)
				}
			}
			if checks.Load() != 3 || connects.Load()-startConnects != 2 || requests.Load()-startRequests != 2 {
				t.Fatalf("checks %d, CONNECTs %d, requests %d", checks.Load(), connects.Load()-startConnects, requests.Load()-startRequests)
			}
		})
	}
}

func TestProxyPoolPreservesOptionBytes(t *testing.T) {
	var connects atomic.Int32
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(204)
	}))
	origin.EnableHTTP2 = true
	origin.StartTLS()
	defer origin.Close()
	target := origin.Listener.Addr().(*net.TCPAddr)
	// Use the loopback CONNECT handler over plain HTTP so only the origin
	// needs a trust root and connections are eligible for pooling.
	proxy := httptest.NewServer(loopbackConnectHandler(t, target, target.String(), &connects, establishedConnectReply))
	defer proxy.Close()
	addr := proxy.Listener.Addr().(*net.TCPAddr)
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			start := connects.Load()
			opts := raw.DefaultOptions("https", target.IP.String(), target.Port)
			opts.Protocol, opts.ReuseConnection = proto, true
			opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})}
			s := raw.NewSender()
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, value := range []string{"one\xff", "one\xfe", "one\xff"} {
				opts.Proxy = &raw.ProxyConfig{Type: "http", Host: addr.IP.String(), Port: addr.Port, ProxyHeaders: map[string]string{"X-Route": value}}
				resp, err := s.Do(ctx, []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"), opts)
				if err != nil {
					t.Fatal(err)
				}
				resp.Close()
			}
			if n := connects.Load() - start; n != 2 {
				t.Fatalf("expected two distinct tunnels, got %d", n)
			}
		})
	}
}

func TestConnectProxyResolvesOriginName(t *testing.T) {
	const host = "proxy-origin.invalid"
	cert, err := generateSelfSigned(host)
	if err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.ServerName != host || r.URL.RequestURI() != "/check?q=%2B" {
			t.Errorf("unexpected origin request %s", r.URL.RequestURI())
		}
		io.WriteString(w, r.Proto)
	}))
	origin.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	origin.EnableHTTP2 = true
	origin.StartTLS()
	defer origin.Close()
	target := origin.Listener.Addr().(*net.TCPAddr)
	nameAuthority := net.JoinHostPort(host, strconv.Itoa(target.Port))
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, mode := range []string{"stored", "live", "connect IP"} {
			t.Run(protocol+"/"+mode, func(t *testing.T) {
				authority := nameAuthority
				if mode == "connect IP" {
					authority = target.String()
				}
				var connects atomic.Int32
				proxy := httptest.NewTLSServer(loopbackConnectHandler(t, target, authority, &connects, establishedConnectReply))
				defer proxy.Close()
				proxyAddr := proxy.Listener.Addr().(*net.TCPAddr)
				proxyRoots := x509.NewCertPool()
				proxyRoots.AddCert(proxy.Certificate())
				opts := raw.DefaultOptions("https", host, target.Port)
				opts.Protocol = protocol
				opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})}
				opts.Proxy = &raw.ProxyConfig{Type: "https", Host: proxyAddr.IP.String(), Port: proxyAddr.Port,
					ResolveDNSViaProxy: true, TLSConfig: &tls.Config{RootCAs: proxyRoots}}
				if mode == "connect IP" {
					opts.ConnectIP = target.IP.String()
				}
				sender := raw.NewSender()
				defer sender.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				wantProto := "HTTP/1.1"
				if protocol == "http/2" {
					wantProto = "HTTP/2.0"
				}
				if mode == "live" {
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+nameAuthority+"/check?q=%2B", nil)
					if err != nil {
						t.Fatal(err)
					}
					resp, err := sender.DoStream(req, opts)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					body, err := io.ReadAll(resp.Body)
					if err != nil || string(body) != wantProto || resp.TLS == nil || resp.TLS.ServerName != host ||
						len(resp.TLS.VerifiedChains) == 0 || connects.Load() != 1 {
						t.Fatalf("live body=%q CONNECT=%d err=%v", body, connects.Load(), err)
					}
					return
				}
				req := []byte("GET /check?q=%2B HTTP/1.1\r\nHost: " + nameAuthority + "\r\n\r\n")
				resp, err := sender.Do(ctx, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Close()
				if string(resp.Body.Bytes()) != wantProto || !resp.TLSChainVerified || resp.TLSServerName != host || connects.Load() != 1 {
					t.Fatalf("stored body=%q CONNECT=%d TLS verified=%t SNI=%q", resp.Body.Bytes(), connects.Load(), resp.TLSChainVerified, resp.TLSServerName)
				}
			})
		}
	}
}
