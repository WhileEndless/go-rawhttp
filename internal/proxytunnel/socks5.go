package proxytunnel

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http/httpguts"
	netproxy "golang.org/x/net/proxy"
)

// SOCKS5Host validates the destination and converts internationalized names
// to their ASCII DNS form before either local or proxy resolution.
func SOCKS5Host(host string) (string, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" {
			return "", rawerrors.NewValidationError("SOCKS5 cannot represent an IPv6 zone")
		}
		return host, nil
	}
	host, err := httpguts.PunycodeHostPort(host)
	if err != nil || host == "" || len(host) > 255 || strings.ContainsAny(host, "[]:%") || !httpguts.ValidHostHeader(host) {
		return "", rawerrors.NewValidationError("invalid SOCKS5 destination name")
	}
	return host, nil
}

// DialSOCKS5 opens a tunnel, resolving hostnames locally when a resolver is provided.
func DialSOCKS5(ctx context.Context, proxy, target, username, password string, resolver *net.Resolver) (net.Conn, error) {
	if len(username) > 255 || len(password) > 255 || (username == "" && password != "") {
		return nil, rawerrors.NewValidationError("SOCKS5 credentials require a username and allow up to 255 bytes per field")
	}
	host, port, err := net.SplitHostPort(target)
	portNumber, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || portNumber == 0 {
		return nil, rawerrors.NewValidationError("invalid SOCKS5 target address")
	}
	host, err = SOCKS5Host(host)
	if err != nil {
		return nil, err
	}
	if resolver != nil && net.ParseIP(host) == nil {
		ips, err := resolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, rawerrors.NewDNSError(host, err)
		}
		if len(ips) == 0 {
			return nil, rawerrors.NewDNSError(host, fmt.Errorf("no IP addresses for SOCKS5"))
		}
		host = ips[0].String()
	}

	var auth *netproxy.Auth
	if username != "" {
		auth = &netproxy.Auth{User: username, Password: password}
	}
	dialer, err := netproxy.SOCKS5("tcp", proxy, auth, &net.Dialer{})
	if err != nil {
		return nil, fmt.Errorf("failed to create SOCKS5 dialer: %w", err)
	}
	ctxDialer, ok := dialer.(netproxy.ContextDialer)
	if !ok {
		return nil, fmt.Errorf("SOCKS5 dialer does not support cancellation")
	}
	conn, err := ctxDialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, fmt.Errorf("SOCKS5 connection failed: %w", err)
	}
	return conn, nil
}
