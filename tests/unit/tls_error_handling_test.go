package unit

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/WhileEndless/go-rawhttp"
)

// TestHTTPSToPlainHTTPServer tests the scenario from the bug report:
// Attempting HTTPS connection to a plain HTTP server should not panic
func TestHTTPSToPlainHTTPServer(t *testing.T) {
	// Start plain HTTP server (no TLS)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to create listener: %v", err)
	}
	defer ln.Close()

	// Get the actual port
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port := 0
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
		t.Fatalf("Failed to parse port: %v", err)
	}

	// Handle incoming connections (plain HTTP)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// Just close the connection immediately
			// This simulates a plain HTTP server that can't handle TLS
			conn.Close()
		}
	}()

	// Try to connect with HTTPS to plain HTTP server
	opts := rawhttp.Options{
		Scheme:      "https",
		Host:        "127.0.0.1",
		Port:        port,
		InsecureTLS: true,
		ConnTimeout: 2 * time.Second,
		ReadTimeout: 2 * time.Second,
	}

	sender := rawhttp.NewSender()
	rawRequest := []byte("GET / HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")

	// This should NOT panic, should return error instead
	resp, err := sender.Do(context.Background(), rawRequest, opts)

	// We expect an error (TLS handshake failure)
	if err == nil {
		t.Error("Expected error when connecting HTTPS to plain HTTP server, got nil")
		if resp != nil {
			resp.Body.Close()
			resp.Raw.Close()
		}
	}

	// Verify we got a TLS error
	if err != nil {
		t.Logf("Correctly received error: %v", err)
		// Error should mention TLS
		errMsg := err.Error()
		if !containsSubstr(errMsg, "TLS") && !containsSubstr(errMsg, "tls") && !containsSubstr(errMsg, "handshake") {
			t.Logf("Warning: Error message doesn't clearly indicate TLS issue: %s", errMsg)
		}
	}

	// Most importantly: no panic should occur
	t.Log("Test completed without panic - bug is fixed!")
}

// TestTLSHandshakeTimeout tests TLS handshake timeout scenario
func TestTLSHandshakeTimeout(t *testing.T) {
	// Start a server that accepts connections but never completes TLS handshake
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to create listener: %v", err)
	}
	defer ln.Close()

	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port := 0
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
		t.Fatalf("Failed to parse port: %v", err)
	}

	// Handle incoming connections (accept but don't respond)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// Keep connection open but don't send anything
			// This will cause TLS handshake timeout
			defer conn.Close()
			time.Sleep(10 * time.Second)
		}
	}()

	opts := rawhttp.Options{
		Scheme:      "https",
		Host:        "127.0.0.1",
		Port:        port,
		InsecureTLS: true,
		ConnTimeout: 1 * time.Second, // Short timeout
		ReadTimeout: 1 * time.Second,
	}

	sender := rawhttp.NewSender()
	rawRequest := []byte("GET / HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")

	// Should timeout, not panic
	resp, err := sender.Do(context.Background(), rawRequest, opts)

	if err == nil {
		t.Error("Expected timeout error, got nil")
		if resp != nil {
			resp.Body.Close()
			resp.Raw.Close()
		}
	}

	if err != nil {
		t.Logf("Correctly received error: %v", err)
	}

	t.Log("TLS timeout test completed without panic")
}

// TestContextCancellationDuringTLS tests context cancellation during TLS handshake
func TestContextCancellationDuringTLS(t *testing.T) {
	// Start a server that delays TLS handshake
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to create listener: %v", err)
	}
	defer ln.Close()

	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port := 0
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
		t.Fatalf("Failed to parse port: %v", err)
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			time.Sleep(5 * time.Second)
		}
	}()

	opts := rawhttp.Options{
		Scheme:      "https",
		Host:        "127.0.0.1",
		Port:        port,
		InsecureTLS: true,
		ConnTimeout: 10 * time.Second,
		ReadTimeout: 10 * time.Second,
	}

	// Create cancellable context
	ctx, cancel := context.WithCancel(context.Background())

	// Cancel after 100ms
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	sender := rawhttp.NewSender()
	rawRequest := []byte("GET / HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")

	// Should be cancelled, not panic
	resp, err := sender.Do(ctx, rawRequest, opts)

	if err == nil {
		t.Error("Expected context cancelled error, got nil")
		if resp != nil {
			resp.Body.Close()
			resp.Raw.Close()
		}
	}

	if err != nil {
		t.Logf("Correctly received error: %v", err)
	}

	t.Log("Context cancellation test completed without panic")
}

func TestInvalidTLSCertificate(t *testing.T) {
	srv := httptest.NewUnstartedServer(nil)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", proto, stream), func(t *testing.T) {
				opts := rawhttp.DefaultOptions("https", addr.IP.String(), addr.Port)
				opts.Protocol = proto
				opts.TLSConfig = &tls.Config{RootCAs: x509.NewCertPool()}
				sender := rawhttp.NewSender()
				defer sender.Close()
				var err error
				if stream {
					req, e := http.NewRequest("GET", srv.URL, nil)
					if e != nil {
						t.Fatal(e)
					}
					resp, e := sender.DoStream(req, opts)
					if resp != nil {
						defer resp.Body.Close()
					}
					err = e
				} else {
					resp, e := sender.Do(context.Background(), []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"), opts)
					if resp != nil {
						defer resp.Close()
					}
					err = e
				}
				var unknown x509.UnknownAuthorityError
				var detail *rawhttp.Error
				if !errors.As(err, &unknown) || rawhttp.GetErrorType(err) != "tls" || !errors.As(err, &detail) || detail.Op != "handshake" || detail.Host != addr.IP.String() || detail.Port != addr.Port {
					t.Fatalf("expected TLS handshake and certificate cause for %v, got %v", addr, err)
				}
			})
		}
	}
}

func TestPlainHTTPToHTTPSListener(t *testing.T) {
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	opts := rawhttp.DefaultOptions("http", addr.IP.String(), addr.Port)
	sender := rawhttp.NewSender()
	defer sender.Close()
	resp, err := sender.Do(context.Background(), []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("expected Go HTTPS listener to reject plaintext with 400, got %d", resp.StatusCode)
	}
}

// Helper function
func containsSubstr(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > len(substr) &&
		(s[:len(substr)] == substr || s[len(s)-len(substr):] == substr ||
			findSubstringHelper(s, substr)))
}

func findSubstringHelper(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
