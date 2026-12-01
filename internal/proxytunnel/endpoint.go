package proxytunnel

import (
	"net"
	"net/netip"
	"strconv"
	"strings"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http/httpguts"
)

// Endpoint contains the normalized proxy host and the address used for dialing.
type Endpoint struct {
	Host    string
	Port    int
	Address string
}

// NormalizeEndpoint validates a proxy endpoint and selects its default port.
func NormalizeEndpoint(proxyType, host string, port int) (Endpoint, error) {
	var defaultPort int
	switch proxyType {
	case "http":
		defaultPort = 8080
	case "https":
		defaultPort = 443
	case "socks4", "socks5":
		defaultPort = 1080
	case "":
		return Endpoint{}, rawerrors.NewValidationError("proxy type cannot be empty")
	default:
		return Endpoint{}, rawerrors.NewValidationError("unsupported proxy type")
	}
	if port < 0 || port > 65535 {
		return Endpoint{}, rawerrors.NewValidationError("proxy port must be between 1 and 65535")
	}
	if port == 0 {
		port = defaultPort
	}
	if host == "" {
		return Endpoint{}, rawerrors.NewValidationError("proxy host cannot be empty")
	}

	bracketed := strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]")
	if bracketed {
		host = host[1 : len(host)-1]
	}
	if ip, err := netip.ParseAddr(host); err == nil && (!bracketed || ip.Is6()) {
		host = ip.String()
	} else {
		name, err := httpguts.PunycodeHostPort(host)
		if bracketed || err != nil || name == "" || strings.ContainsAny(name, "[]:%") || !httpguts.ValidHostHeader(name) {
			return Endpoint{}, rawerrors.NewValidationError("invalid proxy host")
		}
		host = name
	}
	return Endpoint{Host: host, Port: port, Address: net.JoinHostPort(host, strconv.Itoa(port))}, nil
}
