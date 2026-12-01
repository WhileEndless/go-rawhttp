package proxytunnel

import (
	"crypto/tls"
	"net/netip"
)

// TLSConfig configures the outer TLS connection for the HTTP/1.1 CONNECT
// request. The application protocol inside the tunnel is negotiated separately.
func TLSConfig(base *tls.Config, host string, insecure bool) *tls.Config {
	cfg := &tls.Config{}
	if base != nil {
		cfg = base.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = host
		if ip, err := netip.ParseAddr(host); err == nil {
			cfg.ServerName = ip.WithZone("").String()
		}
	}
	if insecure {
		cfg.InsecureSkipVerify = true
	}
	cfg.NextProtos = []string{"http/1.1"}
	return cfg
}
