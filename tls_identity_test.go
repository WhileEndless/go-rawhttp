package rawhttp_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
)

func newDNSIdentityCertificate(t *testing.T, name string) tls.Certificate {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{name},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestHTTPInternationalizedTLSIdentity(t *testing.T) {
	const host, asciiHost = "bücher.example", "xn--bcher-kva.example"
	const target = "/api%2fitem?x=%2B&x=one+two"
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintf(w, "%s %s %s %s %s", req.Proto, req.Host, req.TLS.ServerName, req.RequestURI, req.Header.Get("X-Wire"))
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{Certificates: []tls.Certificate{newDNSIdentityCertificate(t, asciiHost)}}
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	sender := raw.NewSender()
	defer sender.Close()
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			opts := raw.DefaultOptions("https", host, addr.Port)
			opts.Protocol, opts.ConnectIP = protocol, addr.IP.String()
			opts.TLSConfig = &tls.Config{RootCAs: roots}
			wireProtocol := "HTTP/1.1"
			if protocol == "http/2" {
				wireProtocol = "HTTP/2.0"
			}
			want := fmt.Sprintf("%s supplied.example %s %s observed", wireProtocol, asciiHost, target)
			const input = "GET " + target + " HTTP/1.1\r\nHost: supplied.example\r\nx-WiRe: observed\r\n\r\n"
			resp, err := sender.Do(context.Background(), []byte(input), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if got := string(resp.Body.Bytes()); got != want || !resp.TLSChainVerified || resp.TLSServerName != asciiHost {
				t.Fatalf("peer saw %q, want %q, verified=%t, SNI=%q", got, want, resp.TLSChainVerified, resp.TLSServerName)
			}

			url := "https://" + net.JoinHostPort(host, strconv.Itoa(addr.Port)) + target
			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "supplied.example"
			req.Header.Set("X-Wire", "observed")
			live, err := sender.DoStream(req, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer live.Body.Close()
			got, err := io.ReadAll(live.Body)
			if err != nil || string(got) != want || live.TLS == nil ||
				live.TLS.ServerName != asciiHost || len(live.TLS.VerifiedChains) == 0 {
				t.Fatalf("stream peer saw %q, want %q, error=%v", got, want, err)
			}
		})
	}
}

func TestTLSIdentityWithoutSNI(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s/%s", r.Proto, r.TLS.ServerName)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, tc := range []struct{ name, host string }{
			{"dns", "example.com"}, {"ip", addr.IP.String()}, {"wrong name", "wrong.invalid"}, {"untrusted", "example.com"}, {"expired", "example.com"}, {"callback rejection", "example.com"},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				host := tc.host
				opts := raw.DefaultOptions("https", host, addr.Port)
				opts.Protocol = protocol
				opts.ConnectIP = addr.IP.String()
				opts.DisableSNI = true
				var callbacks []string
				opts.TLSConfig = &tls.Config{RootCAs: roots, VerifyPeerCertificate: func(rawCerts [][]byte, chains [][]*x509.Certificate) error {
					if len(rawCerts) == 0 || len(chains) == 0 {
						return fmt.Errorf("missing verified peer certificates")
					}
					callbacks = append(callbacks, "peer")
					return nil
				}, VerifyConnection: func(cs tls.ConnectionState) error {
					if len(cs.VerifiedChains) == 0 {
						return fmt.Errorf("missing verified chains")
					}
					callbacks = append(callbacks, "connection")
					return nil
				}}
				reject := errors.New("application rejected peer")
				switch tc.name {
				case "untrusted":
					opts.TLSConfig.RootCAs = x509.NewCertPool()
				case "expired":
					opts.TLSConfig.Time = func() time.Time { return server.Certificate().NotAfter.Add(time.Hour) }
				case "callback rejection":
					opts.TLSConfig.VerifyConnection = func(tls.ConnectionState) error { return reject }
				}
				s := raw.NewSender()
				defer s.Close()
				resp, err := s.Do(context.Background(), request("GET", "/"), opts)
				if resp != nil {
					defer resp.Close()
				}
				if tc.name == "callback rejection" {
					if !errors.Is(err, reject) || fmt.Sprint(callbacks) != "[peer]" {
						t.Fatalf("error %v callbacks %v", err, callbacks)
					}
					return
				}
				if tc.name == "wrong name" || tc.name == "untrusted" || tc.name == "expired" {
					if err == nil || len(callbacks) != 0 {
						t.Fatalf("wrong name: err=%v, callbacks=%v", err, callbacks)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				proto := "HTTP/1.1"
				if protocol == "http/2" {
					proto = "HTTP/2.0"
				}
				if body := string(resp.Body.Bytes()); body != proto+"/" || resp.TLSServerName != "" || fmt.Sprint(callbacks) != "[peer connection]" {
					t.Fatalf("body=%q callbacks=%v", body, callbacks)
				}
			})
		}
	}
}

func TestTLSResumedIdentityWithoutSNI(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%t/%s", r.TLS.DidResume, r.TLS.ServerName)
	}))
	server.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	opts := raw.DefaultOptions("https", "example.com", addr.Port)
	opts.ConnectIP = addr.IP.String()
	opts.DisableSNI = true
	opts.TLSConfig = &tls.Config{RootCAs: roots, ClientSessionCache: tls.NewLRUClientSessionCache(4)}
	s := raw.NewSender()
	defer s.Close()
	for _, want := range []string{"false/", "true/"} {
		resp, err := s.Do(context.Background(), request("GET", "/"), opts)
		if err != nil {
			t.Fatal(err)
		}
		got := string(resp.Body.Bytes())
		resp.Close()
		if got != want {
			t.Fatalf("server observed %q; want %q", got, want)
		}
	}
	opts.TLSConfig = opts.TLSConfig.Clone()
	opts.TLSConfig.RootCAs = x509.NewCertPool()
	resp, err := s.Do(context.Background(), request("GET", "/"), opts)
	if resp != nil {
		resp.Close()
	}
	if err == nil {
		t.Fatal("ticket accepted after root CA removal")
	}
}

func TestCipherSuitePolicyAtPeer(t *testing.T) {
	const allowed = tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
	const other = tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384
	var hits atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("X-Peer-Address", r.RemoteAddr)
		fmt.Fprintf(w, "%s/%s", r.TLS.NegotiatedProtocol, tls.CipherSuiteName(r.TLS.CipherSuite))
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}, MinVersion: tls.VersionTLS12, CipherSuites: []uint16{allowed}}
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	for _, proto := range []string{"http/1.1", "http/2"} {
		s := raw.NewSender()
		type connection struct {
			id   uint64
			peer string
		}
		seen := make(map[string]connection)
		for _, tc := range []struct {
			name    string
			suites  []uint16
			custom  *tls.Config
			version uint16
			ok      bool
		}{
			{"defaults", nil, nil, tls.VersionTLS12, true},
			{"empty after defaults", []uint16{}, nil, tls.VersionTLS12, false},
			{"matching", []uint16{allowed}, nil, tls.VersionTLS12, true},
			{"disjoint", []uint16{other}, nil, tls.VersionTLS12, false},
			{"defaults again", nil, nil, tls.VersionTLS12, true},
			{"matching again", []uint16{allowed}, nil, tls.VersionTLS12, true},
			{"custom empty", []uint16{allowed}, &tls.Config{CipherSuites: []uint16{}}, tls.VersionTLS12, false},
			{"custom matching", []uint16{other}, &tls.Config{CipherSuites: []uint16{allowed}}, tls.VersionTLS12, true},
			{"TLS13 independent", []uint16{}, nil, tls.VersionTLS13, true},
		} {
			t.Run(proto+"/"+tc.name, func(t *testing.T) {
				opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
				opts.Protocol = proto
				opts.CustomCACerts = [][]byte{ca}
				opts.MinTLSVersion, opts.MaxTLSVersion = tc.version, tc.version
				opts.ReuseConnection = true
				opts.CipherSuites, opts.TLSConfig = tc.suites, tc.custom
				opts.DisableStaleRetry = true
				before := hits.Load()
				resp, err := s.Do(context.Background(), request("GET", "/"), opts)
				if resp != nil {
					defer resp.Close()
				}
				if !tc.ok {
					if err == nil || resp != nil || hits.Load() != before {
						t.Fatalf("cipher policy permitted request: response=%t error=%v", resp != nil, err)
					}
					return
				}
				if err != nil || resp == nil {
					t.Fatalf("handshake: %v", err)
				}
				peer := resp.HeaderValues("X-Peer-Address")
				if len(peer) != 1 || resp.ConnectionID == 0 {
					t.Fatal("missing connection identity")
				}
				current := connection{resp.ConnectionID, peer[0]}
				if tc.custom == nil {
					policy := fmt.Sprintf("%#v/%d", tc.suites, tc.version)
					prior, reused := seen[policy]
					if resp.ConnectionReused != reused || (reused && current != prior) {
						t.Fatalf("policy %s: reused %t, current %+v, prior %+v", policy, resp.ConnectionReused, current, prior)
					}
					for other, conn := range seen {
						if other != policy && (conn.id == current.id || conn.peer == current.peer) {
							t.Fatalf("policies %s and %s shared a connection", policy, other)
						}
					}
					seen[policy] = current
				} else if resp.ConnectionReused {
					t.Fatal("mutable TLS config used a pooled connection")
				}
				alpn := "http/1.1"
				if proto == "http/2" {
					alpn = "h2"
				}
				wantVersion := "TLS 1.2"
				if tc.version == tls.VersionTLS13 {
					wantVersion = "TLS 1.3"
				}
				if resp.TLSVersion != wantVersion || tc.version == tls.VersionTLS12 && resp.TLSCipherSuite != tls.CipherSuiteName(allowed) || resp.NegotiatedProtocol != alpn || string(resp.Body.Bytes()) != alpn+"/"+resp.TLSCipherSuite || hits.Load() != before+1 {
					t.Fatalf("version=%q cipher=%q ALPN=%q peer=%q", resp.TLSVersion, resp.TLSCipherSuite, resp.NegotiatedProtocol, resp.Body.Bytes())
				}
			})
		}
		s.Close()
	}
}

func TestTLSResumptionMetadata(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%t/%s/%s", r.TLS.DidResume, r.RemoteAddr, r.Context().Value(http.LocalAddrContextKey))
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	s := raw.NewSender()
	defer s.Close()
	ids := make(map[uint64]bool)
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
			t.Run(fmt.Sprintf("%s/%x", protocol, version), func(t *testing.T) {
				opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
				opts.Protocol = protocol
				opts.TLSConfig = &tls.Config{MinVersion: version, MaxVersion: version, RootCAs: roots, ClientSessionCache: tls.NewLRUClientSessionCache(2)}
				for _, resumed := range []bool{false, true} {
					resp, err := s.Do(context.Background(), request("GET", "/"), opts)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Close()
					want := fmt.Sprintf("%t/%s/%s", resumed, resp.LocalAddr, resp.RemoteAddr)
					if !resp.TLSChainVerified || resp.ConnectionReused || resp.TLSResumed != resumed || string(resp.Body.Bytes()) != want || resp.ConnectionID == 0 || ids[resp.ConnectionID] {
						t.Fatalf("resumed=%t reused=%t ID=%d local=%q remote=%q, peer saw %q", resp.TLSResumed, resp.ConnectionReused, resp.ConnectionID, resp.LocalAddr, resp.RemoteAddr, resp.Body.Bytes())
					}
					ids[resp.ConnectionID] = true
				}
			})
		}
	}
}

func TestMTLSKeepsCallerCertificateStorage(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.PeerCertificates) != 1 || !r.TLS.PeerCertificates[0].Equal(server.Certificate()) {
			http.Error(w, "unexpected client certificate", http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, r.Proto)
	})
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	keyDER, err := x509.MarshalPKCS8PrivateKey(server.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	addr := server.Listener.Addr().(*net.TCPAddr)
	for _, tc := range []struct{ protocol, want string }{{"http/1.1", "HTTP/1.1"}, {"http/2", "HTTP/2.0"}} {
		t.Run(tc.protocol, func(t *testing.T) {
			callerStorage := make([]tls.Certificate, 1)
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol = tc.protocol
			opts.TLSConfig = &tls.Config{RootCAs: roots, Certificates: callerStorage[:0]}
			opts.ClientCertPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
			opts.ClientKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
			sender := raw.NewSender()
			defer sender.Close()
			resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if resp.StatusCode != http.StatusOK || string(resp.Body.Bytes()) != tc.want {
				t.Fatalf("status %d body %q", resp.StatusCode, resp.Body.Bytes())
			}
			if callerStorage[0].PrivateKey != nil {
				t.Fatal("client key written into caller-owned certificate storage")
			}
		})
	}
}

func TestPooledTLSChainMetadata(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.TLS.ServerName)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, disableSNI := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/disableSNI=%t", protocol, disableSNI), func(t *testing.T) {
				opts := raw.DefaultOptions("https", "example.com", addr.Port)
				opts.Protocol, opts.ConnectIP, opts.ReuseConnection = protocol, addr.IP.String(), true
				opts.DisableSNI = disableSNI
				opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
				s := raw.NewSender()
				defer s.Close()
				wantName := "example.com"
				if disableSNI {
					wantName = ""
				}
				var id uint64
				for i := range 2 {
					resp, err := s.Do(context.Background(), request("GET", "/"), opts)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Close()
					if !resp.TLSChainVerified || resp.ConnectionReused != (i == 1) || resp.TLSResumed ||
						resp.TLSServerName != wantName || string(resp.Body.Bytes()) != wantName || i == 1 && resp.ConnectionID != id {
						t.Fatalf("request %d chain verified %t, reused %t, resumed %t, SNI %q, ID %d", i, resp.TLSChainVerified, resp.ConnectionReused, resp.TLSResumed, resp.TLSServerName, resp.ConnectionID)
					}
					id = resp.ConnectionID
				}
			})
		}
	}
}

func TestTLSNegotiationStopsBeforeApplicationBytes(t *testing.T) {
	certs := httptest.NewTLSServer(http.NotFoundHandler())
	defer certs.Close()
	roots := x509.NewCertPool()
	roots.AddCert(certs.Certificate())
	for _, api := range []string{"http1 stream", "http2 stream", "upgrade", "extended CONNECT"} {
		t.Run(api, func(t *testing.T) {
			protocol, selected := "http/1.1", "h2"
			if api == "http2 stream" || api == "extended CONNECT" {
				protocol, selected = "http/2", "http/1.1"
			}
			opts := peer(t, func(c net.Conn) error {
				socket := tls.Server(c, &tls.Config{Certificates: certs.TLS.Certificates, NextProtos: []string{selected}})
				if err := socket.Handshake(); err != nil {
					return err
				}
				if got := socket.ConnectionState().NegotiatedProtocol; got != selected {
					return fmt.Errorf("selected %q, want %q", got, selected)
				}
				var first [1]byte
				n, err := socket.Read(first[:])
				if n != 0 || err != io.EOF {
					return fmt.Errorf("after negotiation read %d bytes, error %v", n, err)
				}
				return nil
			})
			opts.Scheme, opts.Protocol = "https", protocol
			opts.TLSConfig = &tls.Config{RootCAs: roots, NextProtos: []string{selected}}
			addr := net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port))
			s := raw.NewSender()
			defer s.Close()
			var err error
			switch api {
			case "upgrade":
				_, _, err = s.DialWebSocket(context.Background(), "wss://"+addr, raw.WebSocketOptions{Transport: opts})
			case "extended CONNECT":
				_, _, err = s.DialHTTP2WebSocket(context.Background(), "wss://"+addr, raw.WebSocketOptions{Transport: opts})
			default:
				req, reqErr := http.NewRequest(http.MethodGet, "https://"+addr, nil)
				if reqErr != nil {
					t.Fatal(reqErr)
				}
				_, err = s.DoStream(req, opts)
			}
			var detail *raw.TransportError
			if !errors.As(err, &detail) || detail.Op != "alpn" || detail.Type != raw.ErrorTypeProtocol || detail.Addr != addr ||
				errors.Is(err, raw.ErrHTTP2NotNegotiated) != (protocol == "http/2") {
				t.Fatalf("unexpected negotiation failure: %v", err)
			}
		})
	}
}

func TestInvalidOriginTLSBeforeDial(t *testing.T) {
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: fixture.Certificate().Raw})
	fixture.Close()
	_, otherKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(otherKey)
	if err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	for _, tc := range []struct {
		name      string
		configure func(*raw.Options)
	}{
		{"inverted versions", func(o *raw.Options) { o.MinTLSVersion = tls.VersionTLS13; o.MaxTLSVersion = tls.VersionTLS12 }},
		{"conflicting config minimum", func(o *raw.Options) {
			o.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS13}
			o.MaxTLSVersion = tls.VersionTLS12
		}},
		{"conflicting config maximum", func(o *raw.Options) {
			o.TLSConfig = &tls.Config{MaxVersion: tls.VersionTLS12}
			o.MinTLSVersion = tls.VersionTLS13
		}},
		{"invalid CA", func(o *raw.Options) { o.CustomCACerts = [][]byte{[]byte("invalid certificate")} }},
		{"missing key", func(o *raw.Options) { o.ClientCertPEM = cert }},
		{"key mismatch", func(o *raw.Options) {
			o.ClientCertPEM = cert
			o.ClientKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		}},
		{"missing file", func(o *raw.Options) { o.ClientCertFile = missing; o.ClientKeyFile = missing }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			addr := listener.Addr().(*net.TCPAddr)
			sender := raw.NewSender()
			defer sender.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			for _, protocol := range []string{"http/1.1", "http/2"} {
				opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
				opts.Protocol = protocol
				tc.configure(&opts)
				for _, proxy := range []*raw.ProxyConfig{nil, {Type: "http", Host: addr.IP.String(), Port: addr.Port}} {
					opts.Proxy = proxy
					for _, mode := range []string{"stored", "stream", "websocket"} {
						var err error
						switch mode {
						case "stored":
							_, err = sender.Do(ctx, request("GET", "/"), opts)
						case "stream":
							req, e := http.NewRequestWithContext(ctx, "GET", "https://"+addr.String(), nil)
							if e != nil {
								t.Fatal(e)
							}
							_, err = sender.DoStream(req, opts)
						case "websocket":
							if protocol == "http/2" {
								_, _, err = sender.DialHTTP2WebSocket(ctx, "wss://"+addr.String(), raw.WebSocketOptions{Transport: opts})
							} else {
								_, _, err = sender.DialWebSocket(ctx, "wss://"+addr.String(), raw.WebSocketOptions{Transport: opts})
							}
						}
						if raw.GetErrorType(err) != "tls" || (tc.name == "missing file" && !errors.Is(err, os.ErrNotExist)) {
							t.Errorf("%s %s proxy=%t: %v", protocol, mode, proxy != nil, err)
						}
					}
				}
			}
			listener.SetDeadline(time.Now().Add(50 * time.Millisecond))
			conn, err := listener.Accept()
			if conn != nil {
				conn.Close()
				t.Fatal("invalid TLS configuration opened a TCP connection")
			}
			var timeout net.Error
			if !errors.As(err, &timeout) || !timeout.Timeout() {
				t.Fatal(err)
			}
		})
	}
}

func TestOriginTLSVersionPrecedence(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s/%d", r.Proto, r.TLS.Version)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	sender := raw.NewSender()
	defer sender.Close()
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol = protocol
			opts.TLSConfig = &tls.Config{RootCAs: roots, MinVersion: version, MaxVersion: version}
			opts.MinTLSVersion, opts.MaxTLSVersion = tls.VersionTLS13, tls.VersionTLS12
			resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
			if resp != nil {
				defer resp.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			wantProto := "HTTP/1.1"
			if protocol == "http/2" {
				wantProto = "HTTP/2.0"
			}
			if got, want := string(resp.Body.Bytes()), fmt.Sprintf("%s/%d", wantProto, version); got != want {
				t.Fatalf("peer observed %q, expected %q", got, want)
			}
		}
	}
}

func TestPooledTLSRootReplacement(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, r.RemoteAddr)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	unrelated := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			sender := raw.NewSender()
			defer sender.Close()
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol, opts.ReuseConnection, opts.DisableStaleRetry = protocol, true, true
			opts.CustomCACerts = [][]byte{cert}
			var firstID uint64
			var firstPeer string
			for i, bundle := range [][]byte{cert, unrelated, cert} {
				opts.CustomCACerts[0] = bundle
				before := requests.Load()
				resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
				if resp != nil {
					defer resp.Close()
				}
				if i == 1 {
					var untrusted x509.UnknownAuthorityError
					if resp != nil || !errors.As(err, &untrusted) || requests.Load() != before {
						t.Fatalf("removed trust root: response=%t requests=%d err=%v", resp != nil, requests.Load()-before, err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				peer := string(resp.Body.Bytes())
				if i == 0 {
					firstPeer, firstID = peer, resp.ConnectionID
				}
				if firstID == 0 || firstPeer == "" || peer != firstPeer || resp.ConnectionID != firstID || resp.ConnectionReused != (i == 2) || !resp.TLSChainVerified {
					t.Fatalf("request %d: connection=%d peer=%q reused=%t verified=%t", i, resp.ConnectionID, peer, resp.ConnectionReused, resp.TLSChainVerified)
				}
			}
		})
	}
}

func TestHTTP2FallbackRequiresHTTP1ALPN(t *testing.T) {
	const selected = "application-test"
	for _, api := range []string{"Do", "DoStream"} {
		t.Run(api, func(t *testing.T) {
			var handshakes, requests atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			server.TLS = &tls.Config{
				NextProtos: []string{selected},
				GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
					handshakes.Add(1)
					return nil, nil
				},
			}
			server.StartTLS()
			defer server.Close()
			roots := x509.NewCertPool()
			roots.AddCert(server.Certificate())
			addr := server.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol = "http/2"
			opts.EnableProtocolFallback = true
			opts.TLSConfig = &tls.Config{RootCAs: roots, NextProtos: []string{selected, "h2", "http/1.1"}}
			sender := raw.NewSender()
			defer sender.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			var err error
			if api == "Do" {
				var resp *raw.Response
				resp, err = sender.Do(ctx, request("GET", "/"), opts)
				if resp != nil {
					resp.Close()
					t.Fatal("unexpected application response")
				}
			} else {
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
				if reqErr != nil {
					t.Fatal(reqErr)
				}
				var resp *http.Response
				resp, err = sender.DoStream(req, opts)
				if resp != nil {
					resp.Body.Close()
					t.Fatal("unexpected application response")
				}
			}
			var selection *raw.HTTP2NegotiationError
			var detail *raw.TransportError
			if !errors.Is(err, raw.ErrHTTP2NotNegotiated) || !errors.As(err, &selection) || selection.Selected != selected ||
				!errors.As(err, &detail) || detail.Type != raw.ErrorTypeProtocol || detail.Op != "alpn" {
				t.Fatalf("unexpected negotiation failure: %v", err)
			}
			if handshakes.Load() != 1 || requests.Load() != 0 {
				t.Fatalf("handshakes=%d requests=%d", handshakes.Load(), requests.Load())
			}
		})
	}
}
