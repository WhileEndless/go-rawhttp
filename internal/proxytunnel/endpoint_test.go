package proxytunnel

import (
	"crypto/tls"
	"testing"
)

func TestNormalizeEndpoint(t *testing.T) {
	for _, tc := range []struct {
		proxyType, host, address string
		port                     int
	}{
		{"http", "proxy.example", "proxy.example:8080", 0},
		{"https", "bücher.example", "xn--bcher-kva.example:443", 0},
		{"socks4", "127.0.0.1", "127.0.0.1:1080", 0},
		{"socks5", "[::1]", "[::1]:1080", 0},
		{"https", "[fe80::1%fixture]", "[fe80::1%fixture]:65535", 65535},
		{"http", "proxy.example:8080", "", 0},
		{"http", "[proxy.example]", "", 0},
		{"http", "", "", 0},
		{"http", "proxy.example", "", -1},
		{"http", "proxy.example", "", 65536},
		{"invalid", "proxy.example", "", 8080},
	} {
		endpoint, err := NormalizeEndpoint(tc.proxyType, tc.host, tc.port)
		if endpoint.Address != tc.address || (err == nil) != (tc.address != "") {
			t.Errorf("%s proxy %q port %d = %q, error %v", tc.proxyType, tc.host, tc.port, endpoint.Address, err)
		}
	}
}

func TestProxyTLSIdentity(t *testing.T) {
	endpoint, err := NormalizeEndpoint("https", "[fe80::1%fixture]", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := TLSConfig(nil, endpoint.Host, false).ServerName; got != "fe80::1" {
		t.Fatalf("proxy TLS identity = %q", got)
	}
	explicit := &tls.Config{ServerName: "proxy.example"}
	if got := TLSConfig(explicit, endpoint.Host, false).ServerName; got != explicit.ServerName {
		t.Fatalf("explicit proxy TLS identity = %q", got)
	}
}
