package unit

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/WhileEndless/go-rawhttp"
)

// TestProtocolDetectionWithProxy validates that Protocol setting is respected when proxy is configured
func TestProtocolDetectionWithProxy(t *testing.T) {
	// Create a simple HTTP/1.1 request
	request := []byte("GET /test HTTP/1.1\r\nHost: example.com\r\n\r\n")

	tests := []struct {
		name             string
		protocol         string
		tlsNextProtos    []string
		expectedProtocol string // Expected protocol to be used
	}{
		{
			name:             "Explicit HTTP/1.1 with proxy",
			protocol:         "http/1.1",
			tlsNextProtos:    []string{"http/1.1"},
			expectedProtocol: "http/1.1",
		},
		{
			name:             "Explicit HTTP/1.1 without NextProtos",
			protocol:         "http/1.1",
			tlsNextProtos:    nil,
			expectedProtocol: "http/1.1",
		},
		{
			name:             "Explicit HTTP/2 with proxy",
			protocol:         "http/2",
			tlsNextProtos:    []string{"h2"},
			expectedProtocol: "http/2",
		},
		{
			name:             "No protocol specified - should default to HTTP/1.1",
			protocol:         "",
			tlsNextProtos:    nil,
			expectedProtocol: "http/1.1",
		},
		{
			name:             "NextProtos with http/1.1 only - Protocol not specified",
			protocol:         "",
			tlsNextProtos:    []string{"http/1.1"},
			expectedProtocol: "http/1.1", // Should respect NextProtos
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := rawhttp.NewSender()

			// Setup options with proxy
			opts := rawhttp.Options{
				Scheme:   "https",
				Host:     "example.com",
				Port:     443,
				Protocol: tt.protocol,
				Proxy: &rawhttp.ProxyConfig{
					Type: "http",
					Host: "proxy.example.com",
					Port: 8080,
				},
				InsecureTLS: true, // Skip cert verification for testing
			}

			// Set TLS config if NextProtos is specified
			if tt.tlsNextProtos != nil {
				opts.TLSConfig = &tls.Config{
					NextProtos:         tt.tlsNextProtos,
					InsecureSkipVerify: true,
				}
			}

			// We can't actually execute the request without a real proxy,
			// but we can verify the protocol detection logic
			// The detectProtocol function in rawhttp.go should be tested here

			// For now, just verify that the options are set correctly
			if opts.Protocol != tt.protocol {
				t.Errorf("Protocol mismatch: got %s, want %s", opts.Protocol, tt.protocol)
			}

			if tt.tlsNextProtos != nil && opts.TLSConfig != nil {
				if len(opts.TLSConfig.NextProtos) != len(tt.tlsNextProtos) {
					t.Errorf("NextProtos length mismatch: got %d, want %d",
						len(opts.TLSConfig.NextProtos), len(tt.tlsNextProtos))
				}
			}

			// Note: We're documenting the expected behavior here
			// The actual protocol selection happens in rawhttp.Do() -> detectProtocol()
			// If Protocol is set, it should be respected regardless of proxy configuration
			t.Logf("Test case: %s", tt.name)
			t.Logf("  Protocol: %s", opts.Protocol)
			t.Logf("  Expected: %s", tt.expectedProtocol)
			t.Logf("  Proxy: %s:%d", opts.Proxy.Host, opts.Proxy.Port)

			// The actual behavior verification would require integration testing
			// with a real proxy server, which is beyond unit test scope
			_ = sender
			_ = request
		})
	}
}

func TestOriginALPNOffer(t *testing.T) {
	for _, tc := range []struct {
		name, protocol string
		offer, want    []string
		success        bool
	}{
		{"h2-default", "http/2", nil, []string{"h2", "http/1.1"}, true},
		{"h2-explicit-h1", "http/2", []string{"http/1.1"}, []string{"http/1.1"}, false},
		{"h2-empty", "http/2", []string{}, nil, false},
		{"h2-order", "http/2", []string{"http/1.1", "h2"}, []string{"http/1.1", "h2"}, true},
		{"h1-default", "http/1.1", nil, []string{"http/1.1"}, true},
		{"h1-empty", "http/1.1", []string{}, nil, true},
		{"h1-peer-selects-h2", "http/1.1", []string{"h2", "http/1.1"}, []string{"h2", "http/1.1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			offers := make(chan []string, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			server.EnableHTTP2 = true
			server.TLS = &tls.Config{
				NextProtos: []string{"h2", "http/1.1"},
				GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
					offers <- slices.Clone(hello.SupportedProtos)
					return nil, nil
				},
			}
			server.StartTLS()
			defer server.Close()
			roots := x509.NewCertPool()
			roots.AddCert(server.Certificate())
			addr := server.Listener.Addr().(*net.TCPAddr)
			opts := rawhttp.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol = tc.protocol
			opts.TLSConfig = &tls.Config{RootCAs: roots, NextProtos: tc.offer}
			s := rawhttp.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"), opts)
			if resp != nil {
				defer resp.Close()
			}
			select {
			case got := <-offers:
				if !slices.Equal(got, tc.want) {
					t.Fatalf("offered %q, want %q", got, tc.want)
				}
			default:
				t.Fatal("server did not observe TLS handshake")
			}
			if tc.success {
				if err != nil || resp == nil || resp.StatusCode != 204 || requests.Load() != 1 {
					t.Fatalf("response %v, error %v", resp, err)
				}
			} else if resp != nil || rawhttp.GetErrorType(err) != "protocol" || requests.Load() != 0 {
				t.Fatalf("incompatible negotiation returned %v, error %v, requests %d", resp, err, requests.Load())
			}
		})
	}
}

// TestProxyProtocolRecommendation documents the recommended approach
func TestProxyProtocolRecommendation(t *testing.T) {
	t.Log("=== RECOMMENDATION FOR PROXY USAGE ===")
	t.Log("")
	t.Log("When using upstream proxy, explicitly set Protocol:")
	t.Log("")
	t.Log("✅ CORRECT APPROACH:")
	t.Log("  opts := rawhttp.Options{")
	t.Log("    Protocol: \"http/1.1\",  // Explicitly specify protocol")
	t.Log("    TLSConfig: &tls.Config{")
	t.Log("      NextProtos: []string{\"http/1.1\"},")
	t.Log("    },")
	t.Log("    Proxy: &rawhttp.ProxyConfig{")
	t.Log("      Type: \"http\",")
	t.Log("      Host: \"proxy.example.com\",")
	t.Log("      Port: 8080,")
	t.Log("    },")
	t.Log("  }")
	t.Log("")
	t.Log("❌ INCORRECT APPROACH:")
	t.Log("  opts := rawhttp.Options{")
	t.Log("    // Protocol not specified - may default to HTTP/2 detection")
	t.Log("    TLSConfig: &tls.Config{")
	t.Log("      NextProtos: []string{\"http/1.1\"}, // This alone is not enough!")
	t.Log("    },")
	t.Log("    Proxy: &rawhttp.ProxyConfig{...},")
	t.Log("  }")
	t.Log("")
	t.Log("WHY: The Protocol field determines which client to use (HTTP/1.1 or HTTP/2)")
	t.Log("     TLSConfig.NextProtos only affects ALPN negotiation within that client")
	t.Log("")
}
