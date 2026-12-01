// Package client provides the main HTTP client API.
package client

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/WhileEndless/go-rawhttp/internal/proxytunnel"
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

// ParseProxyURL parses a proxy URL string into a ProxyConfig.
// This is a convenience function for simple proxy configuration.
//
// Supported URL formats:
//   - http://proxy:8080                    - HTTP proxy without auth
//   - http://user:pass@proxy:8080          - HTTP proxy with Basic auth
//   - https://proxy:443                    - HTTPS proxy (TLS to proxy)
//   - https://user:pass@proxy:443          - HTTPS proxy with auth
//   - socks4://proxy:1080                  - SOCKS4 proxy
//   - socks4://user@proxy:1080             - SOCKS4 with user ID
//   - socks5://proxy:1080                  - SOCKS5 proxy
//   - socks5://user:pass@proxy:1080        - SOCKS5 with auth
//
// Default ports (when not specified in URL):
//   - http: 8080
//   - https: 443
//   - socks4: 1080
//   - socks5: 1080
//
// Example usage:
//
//	// Simple SOCKS5 proxy with authentication
//	proxy, err := ParseProxyURL("socks5://user:secret@proxy.example.com:1080")
//	if err != nil {
//	    log.Fatal(err)
//	}
//
//	opts := rawhttp.Options{
//	    Scheme: "https",
//	    Host:   "api.example.com",
//	    Port:   443,
//	    Proxy:  proxy,
//	}
//
// Returns error if:
//   - URL format is invalid
//   - Scheme is not supported (must be http, https, socks4, or socks5)
//   - Host is empty
//   - Port is invalid (must be 1-65535)
func ParseProxyURL(proxyURL string) (*ProxyConfig, error) {
	if proxyURL == "" {
		return nil, rawerrors.NewValidationError("proxy URL cannot be empty")
	}

	// Parse the URL
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, rawerrors.NewValidationError("invalid proxy URL")
	}

	// Validate scheme
	scheme := u.Scheme
	switch scheme {
	case "http", "https", "socks4", "socks5":
		// Valid schemes
	case "":
		return nil, rawerrors.NewValidationError("proxy URL must include scheme (http://, https://, socks4://, or socks5://)")
	default:
		return nil, rawerrors.NewValidationError("unsupported proxy scheme (must be http, https, socks4, or socks5)")
	}

	// Extract host
	host := u.Hostname()
	if host == "" {
		return nil, rawerrors.NewValidationError("proxy URL must include host")
	}
	if strings.HasPrefix(u.Host, "[") {
		host = "[" + host + "]"
	}

	// Extract port with defaults
	var port int
	portStr := u.Port()
	if portStr != "" {
		parsed, err := strconv.ParseUint(portStr, 10, 16)
		if err != nil || parsed == 0 {
			return nil, rawerrors.NewValidationError("proxy port must be between 1 and 65535")
		}
		port = int(parsed)
	}
	endpoint, err := proxytunnel.NormalizeEndpoint(scheme, host, port)
	if err != nil {
		return nil, err
	}

	// Extract authentication credentials
	var username, password string
	if u.User != nil {
		username = u.User.Username()
		password, _ = u.User.Password() // Password is optional
	}

	// Create ProxyConfig
	config := &ProxyConfig{
		Type:     scheme,
		Host:     endpoint.Host,
		Port:     endpoint.Port,
		Username: username,
		Password: password,

		// SOCKS5 defaults to DNS via proxy
		ResolveDNSViaProxy: (scheme == "socks5"),
	}

	return config, nil
}
