package integration

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/WhileEndless/go-rawhttp"
)

func TestClientHTTPChunked(t *testing.T) {
	ln := listenTCP(t)
	defer ln.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		reader := bufio.NewReader(conn)
		line, _ := reader.ReadString('\n')
		if !strings.Contains(line, "/chunk") {
			t.Errorf("unexpected request line: %s", line)
		}

		// Read headers
		for {
			l, err := reader.ReadString('\n')
			if err != nil || l == "\r\n" {
				break
			}
		}

		response := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n4\r\nTest\r\n0\r\n\r\n"
		conn.Write([]byte(response))
	}()

	addr := ln.Addr().(*net.TCPAddr)
	req := []byte("GET /chunk HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")

	client := rawhttp.NewSender()
	resp, err := client.Do(context.Background(), req, rawhttp.Options{
		Scheme:       "http",
		Host:         "example.com",
		Port:         addr.Port,
		ConnectIP:    addr.IP.String(),
		ConnTimeout:  time.Second,
		ReadTimeout:  time.Second,
		WriteTimeout: time.Second,
	})

	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	defer resp.Body.Close()
	defer resp.Raw.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("unexpected status %d", resp.StatusCode)
	}

	if resp.BodyBytes != 4 {
		t.Fatalf("expected body size 4, got %d", resp.BodyBytes)
	}
}

func TestClientHTTPS(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "hello")
	})
	addr, shutdown := startTLSServer(t, handler)
	defer shutdown()

	host := "localhost"
	req := []byte(fmt.Sprintf("GET /hello HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", host))

	client := rawhttp.NewSender()
	resp, err := client.Do(context.Background(), req, rawhttp.Options{
		Scheme:       "https",
		Host:         host,
		Port:         addr.Port,
		ConnectIP:    addr.IP.String(),
		InsecureTLS:  true,
		ConnTimeout:  2 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})

	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	defer resp.Body.Close()
	defer resp.Raw.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("unexpected status %d", resp.StatusCode)
	}

	if resp.BodyBytes == 0 {
		t.Fatalf("expected non-empty body")
	}
}

func TestClientPartialBodyError(t *testing.T) {
	ln := listenTCP(t)
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		reader := bufio.NewReader(conn)
		for {
			l, err := reader.ReadString('\n')
			if err != nil || l == "\r\n" {
				break
			}
		}
		conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 10\r\nConnection: close\r\n\r\nshort"))
	}()

	addr := ln.Addr().(*net.TCPAddr)
	req := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")

	client := rawhttp.NewSender()
	resp, err := client.Do(context.Background(), req, rawhttp.Options{
		Scheme:       "http",
		Host:         "example.com",
		Port:         addr.Port,
		ConnectIP:    addr.IP.String(),
		ConnTimeout:  time.Second,
		ReadTimeout:  time.Second,
		WriteTimeout: time.Second,
	})

	if !errors.Is(err, rawhttp.ErrIncomplete) || resp == nil || !resp.Incomplete {
		t.Fatalf("expected partial response, got %v", err)
	}

	if resp == nil {
		t.Fatalf("expected response")
	}
	defer resp.Body.Close()
	defer resp.Raw.Close()

	// Verify we got the partial body data (5 bytes instead of 10)
	if resp.BodyBytes != int64(len("short")) {
		t.Fatalf("unexpected body size %d, expected %d", resp.BodyBytes, len("short"))
	}
}

func TestClientTimings(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "timing test")
	})
	addr, shutdown := startTLSServer(t, handler)
	defer shutdown()

	host := "localhost"
	req := []byte(fmt.Sprintf("GET /timing HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", host))

	client := rawhttp.NewSender()
	resp, err := client.Do(context.Background(), req, rawhttp.Options{
		Scheme:       "https",
		Host:         host,
		Port:         addr.Port,
		ConnectIP:    addr.IP.String(),
		InsecureTLS:  true,
		ConnTimeout:  2 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})

	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	defer resp.Body.Close()
	defer resp.Raw.Close()

	// Check that timings are recorded
	if resp.Timings.TCP <= 0 {
		t.Errorf("expected positive TCP timing, got %v", resp.Timings.TCP)
	}
	if resp.Timings.TLS <= 0 {
		t.Errorf("expected positive TLS timing, got %v", resp.Timings.TLS)
	}
	if resp.Timings.TTFB <= 0 {
		t.Errorf("expected positive TTFB timing, got %v", resp.Timings.TTFB)
	}
	// DNS should be ~0 since we're using ConnectIP
	if resp.Timings.DNS > time.Millisecond {
		t.Errorf("expected minimal DNS timing with ConnectIP, got %v", resp.Timings.DNS)
	}
}

func TestClientContext(t *testing.T) {
	ln := listenTCP(t)
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Never respond to simulate hanging connection
		time.Sleep(10 * time.Second)
	}()

	addr := ln.Addr().(*net.TCPAddr)
	req := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")

	// Create context with short timeout
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	client := rawhttp.NewSender()
	_, err := client.Do(ctx, req, rawhttp.Options{
		Scheme:    "http",
		Host:      "example.com",
		Port:      addr.Port,
		ConnectIP: addr.IP.String(),
	})

	if err == nil {
		t.Fatalf("expected context timeout error")
	}
}

// RFC 9110 Section 6.4.1 Compliance Tests

func TestRFC9110_HEADRequest_NoBody_NoTimeout(t *testing.T) {
	// Test the primary bug fix: HEAD request with Content-Length but no body
	// Should return immediately without timeout
	ln := listenTCP(t)
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		// Read and verify HEAD request
		reader := bufio.NewReader(conn)
		line, _ := reader.ReadString('\n')
		if !strings.Contains(line, "HEAD") {
			t.Errorf("expected HEAD request, got: %s", line)
		}

		// Consume headers
		for {
			l, err := reader.ReadString('\n')
			if err != nil || l == "\r\n" {
				break
			}
		}

		// RFC compliant response: Content-Length present but NO body
		conn.Write([]byte("HTTP/1.1 200 OK\r\n"))
		conn.Write([]byte("Content-Length: 12345\r\n"))
		conn.Write([]byte("Content-Type: text/html\r\n"))
		conn.Write([]byte("\r\n"))
		// NO BODY sent (RFC compliant behavior)
		// Connection stays open (keep-alive)
	}()

	addr := ln.Addr().(*net.TCPAddr)
	req := []byte("HEAD / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")

	client := rawhttp.NewSender()
	start := time.Now()
	resp, err := client.Do(context.Background(), req, rawhttp.Options{
		Scheme:       "http",
		Host:         "example.com",
		Port:         addr.Port,
		ConnectIP:    addr.IP.String(),
		ConnTimeout:  time.Second,
		ReadTimeout:  10 * time.Second, // Would timeout here if bug not fixed
		WriteTimeout: time.Second,
	})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("unexpected error: %v (elapsed: %v)", err, elapsed)
	}
	defer resp.Body.Close()
	defer resp.Raw.Close()

	// Verify response completed quickly (not after 10s timeout)
	if elapsed > time.Second {
		t.Errorf("HEAD request took %v, expected < 1s (possible timeout issue)", elapsed)
	}

	// Verify no body was read
	if resp.BodyBytes != 0 {
		t.Errorf("expected 0 body bytes for HEAD, got %d", resp.BodyBytes)
	}

	// Verify method was captured
	if resp.Method != "HEAD" {
		t.Errorf("expected Method=HEAD, got %s", resp.Method)
	}
}

func TestRFC9110_HEADRequest_WithBody_RFCViolation(t *testing.T) {
	// Test RFC violation detection: HEAD request with body actually sent
	ln := listenTCP(t)
	defer ln.Close()

	bodyContent := "This should not be here per RFC 9110"

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		reader := bufio.NewReader(conn)
		for {
			l, err := reader.ReadString('\n')
			if err != nil || l == "\r\n" {
				break
			}
		}

		// RFC violation: Server sends body for HEAD request
		// Send response as a single write to ensure body is in buffer when headers are read
		response := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\nContent-Type: text/plain\r\n\r\n%s",
			len(bodyContent), bodyContent)
		conn.Write([]byte(response)) // RFC violation!
	}()

	addr := ln.Addr().(*net.TCPAddr)
	req := []byte("HEAD / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")

	client := rawhttp.NewSender()
	resp, err := client.Do(context.Background(), req, rawhttp.Options{
		Scheme:       "http",
		Host:         "example.com",
		Port:         addr.Port,
		ConnectIP:    addr.IP.String(),
		ConnTimeout:  time.Second,
		ReadTimeout:  time.Second,
		WriteTimeout: time.Second,
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()
	defer resp.Raw.Close()

	if resp.BodyBytes != 0 {
		t.Fatalf("HEAD had a parsed body: %d", resp.BodyBytes)
	}
}

func TestRFC9110_204NoContent_NoBody_NoTimeout(t *testing.T) {
	// Test 204 No Content response (common in REST APIs)
	ln := listenTCP(t)
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		reader := bufio.NewReader(conn)
		for {
			l, err := reader.ReadString('\n')
			if err != nil || l == "\r\n" {
				break
			}
		}

		// RFC compliant 204 response: no Content-Length, no body
		conn.Write([]byte("HTTP/1.1 204 No Content\r\n"))
		conn.Write([]byte("Server: test\r\n"))
		conn.Write([]byte("\r\n"))
		// NO BODY
	}()

	addr := ln.Addr().(*net.TCPAddr)
	req := []byte("DELETE /resource HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")

	client := rawhttp.NewSender()
	start := time.Now()
	resp, err := client.Do(context.Background(), req, rawhttp.Options{
		Scheme:       "http",
		Host:         "example.com",
		Port:         addr.Port,
		ConnectIP:    addr.IP.String(),
		ReadTimeout:  10 * time.Second,
		ConnTimeout:  time.Second,
		WriteTimeout: time.Second,
	})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()
	defer resp.Raw.Close()

	if elapsed > time.Second {
		t.Errorf("204 response took %v, expected < 1s", elapsed)
	}

	if resp.StatusCode != 204 {
		t.Errorf("expected status 204, got %d", resp.StatusCode)
	}

	if resp.BodyBytes != 0 {
		t.Errorf("expected 0 body bytes for 204, got %d", resp.BodyBytes)
	}
}

func TestRFC9110_304NotModified_NoBody_NoTimeout(t *testing.T) {
	// Test 304 Not Modified response (common in caching scenarios)
	ln := listenTCP(t)
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		reader := bufio.NewReader(conn)
		for {
			l, err := reader.ReadString('\n')
			if err != nil || l == "\r\n" {
				break
			}
		}

		// RFC compliant 304 response
		conn.Write([]byte("HTTP/1.1 304 Not Modified\r\n"))
		conn.Write([]byte("Content-Length: 5000\r\n")) // Informational only
		conn.Write([]byte("ETag: \"abc123\"\r\n"))
		conn.Write([]byte("\r\n"))
		// NO BODY
	}()

	addr := ln.Addr().(*net.TCPAddr)
	req := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nIf-None-Match: \"abc123\"\r\nConnection: close\r\n\r\n")

	client := rawhttp.NewSender()
	start := time.Now()
	resp, err := client.Do(context.Background(), req, rawhttp.Options{
		Scheme:       "http",
		Host:         "example.com",
		Port:         addr.Port,
		ConnectIP:    addr.IP.String(),
		ReadTimeout:  10 * time.Second,
		ConnTimeout:  time.Second,
		WriteTimeout: time.Second,
	})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()
	defer resp.Raw.Close()

	if elapsed > time.Second {
		t.Errorf("304 response took %v, expected < 1s", elapsed)
	}

	if resp.StatusCode != 304 {
		t.Errorf("expected status 304, got %d", resp.StatusCode)
	}

	if resp.BodyBytes != 0 {
		t.Errorf("expected 0 body bytes for 304, got %d", resp.BodyBytes)
	}
}

func TestRFC9110_1xxInformational_NoBody_NoTimeout(t *testing.T) {
	// Test 1xx informational response (rare but valid)
	ln := listenTCP(t)
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		reader := bufio.NewReader(conn)
		for {
			l, err := reader.ReadString('\n')
			if err != nil || l == "\r\n" {
				break
			}
		}

		// 100 Continue response
		conn.Write([]byte("HTTP/1.1 100 Continue\r\n"))
		conn.Write([]byte("\r\n"))
		// NO BODY for 1xx
	}()

	addr := ln.Addr().(*net.TCPAddr)
	req := []byte("POST / HTTP/1.1\r\nHost: example.com\r\nExpect: 100-continue\r\nConnection: close\r\n\r\n")

	client := rawhttp.NewSender()
	start := time.Now()
	resp, err := client.Do(context.Background(), req, rawhttp.Options{
		Scheme:       "http",
		Host:         "example.com",
		Port:         addr.Port,
		ConnectIP:    addr.IP.String(),
		ReadTimeout:  10 * time.Second,
		ConnTimeout:  time.Second,
		WriteTimeout: time.Second,
	})
	elapsed := time.Since(start)

	if !errors.Is(err, rawhttp.ErrIncomplete) || resp == nil {
		t.Fatalf("expected incomplete exchange: %v", err)
	}
	defer resp.Body.Close()
	defer resp.Raw.Close()

	if elapsed > time.Second {
		t.Errorf("1xx response took %v, expected < 1s", elapsed)
	}

	if resp.StatusCode != 0 || len(resp.Informational) != 1 || resp.Informational[0].StatusCode != 100 {
		t.Errorf("expected status 100, got %d", resp.StatusCode)
	}

	if resp.BodyBytes != 0 {
		t.Errorf("expected 0 body bytes for 1xx, got %d", resp.BodyBytes)
	}
}

// Helper functions

func listenTCP(t *testing.T) net.Listener {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		if isPerm(err) {
			t.Skip("network sockets not permitted in sandbox")
		}
		t.Fatalf("listen: %v", err)
	}
	return ln
}

func isPerm(err error) bool {
	if err == nil {
		return false
	}
	if op, ok := err.(*net.OpError); ok {
		if se, ok := op.Err.(*os.SyscallError); ok {
			if se.Err == syscall.EPERM {
				return true
			}
		}
		if strings.Contains(op.Err.Error(), "operation not permitted") {
			return true
		}
	}
	return strings.Contains(err.Error(), "operation not permitted")
}

func startTLSServer(t *testing.T, handler http.Handler) (*net.TCPAddr, func()) {
	ln := listenTCP(t)
	cert, err := generateSelfSigned()
	if err != nil {
		t.Fatalf("generate cert: %v", err)
	}
	tlsListener := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}})
	srv := &http.Server{Handler: handler}
	go srv.Serve(tlsListener)

	addr := ln.Addr().(*net.TCPAddr)
	shutdown := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}
	return addr, shutdown
}

func generateSelfSigned(names ...string) (tls.Certificate, error) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		DNSNames:              append([]string{"localhost"}, names...),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)})
	return tls.X509KeyPair(certPEM, keyPEM)
}

func TestTTFBExcludesDelayedResponseCompletion(t *testing.T) {
	const delay = 150 * time.Millisecond
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor == 1 {
					conn, rw, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					rw.WriteString("H")
					rw.Flush()
					time.Sleep(delay)
					rw.WriteString("TTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
					rw.Flush()
					return
				}
				w.WriteHeader(http.StatusEarlyHints)
				time.Sleep(delay)
				fmt.Fprint(w, "ok")
			}))
			origin.EnableHTTP2 = true
			origin.StartTLS()
			defer origin.Close()
			addr := origin.Listener.Addr().(*net.TCPAddr)
			opts := rawhttp.DefaultOptions("https", addr.IP.String(), addr.Port)
			roots := x509.NewCertPool()
			roots.AddCert(origin.Certificate())
			opts.TLSConfig = &tls.Config{RootCAs: roots}
			opts.Protocol = proto
			s := rawhttp.NewSender()
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resp, err := s.Do(ctx, []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if string(resp.Body.Bytes()) != "ok" || resp.Timings.TTFB <= 0 || resp.Timings.TotalTime-resp.Timings.TTFB < delay/2 {
				t.Fatalf("body %q, timings %+v", resp.Body.Bytes(), resp.Timings)
			}
		})
	}
}
