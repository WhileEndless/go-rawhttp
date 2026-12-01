package proxytunnel

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

// SOCKS4IPv4 returns the first IPv4 address usable in a SOCKS4 request.
func SOCKS4IPv4(ctx context.Context, resolver *net.Resolver, host string) (net.IP, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		if !addr.Is4() {
			return nil, rawerrors.NewValidationError("SOCKS4 requires an IPv4 target")
		}
		return net.IP(addr.AsSlice()), nil
	}
	ips, err := resolver.LookupIP(ctx, "ip4", host)
	if err != nil {
		return nil, rawerrors.NewDNSError(host, err)
	}
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil {
			return v4, nil
		}
	}
	return nil, rawerrors.NewDNSError(host, fmt.Errorf("no IPv4 address for SOCKS4"))
}

// DialSOCKS4 sends one IPv4 CONNECT request before returning the open tunnel.
func DialSOCKS4(ctx context.Context, resolver *net.Resolver, proxy, target, userID string) (net.Conn, error) {
	host, portText, err := net.SplitHostPort(target)
	port, portErr := strconv.ParseUint(portText, 10, 16)
	if err != nil || portErr != nil || host == "" || port == 0 {
		return nil, rawerrors.NewValidationError("invalid SOCKS4 target address")
	}
	if strings.IndexByte(userID, 0) != -1 {
		return nil, rawerrors.NewValidationError("SOCKS4 user ID cannot contain NUL")
	}
	ip, err := SOCKS4IPv4(ctx, resolver, host)
	if err != nil {
		return nil, err
	}

	request := make([]byte, 8, 9+len(userID))
	request[0], request[1] = 4, 1
	binary.BigEndian.PutUint16(request[2:4], uint16(port))
	copy(request[4:8], ip)
	request = append(request, userID...)
	request = append(request, 0)
	return dial(ctx, proxy, func(conn net.Conn) (net.Conn, error) {
		if _, err := conn.Write(request); err != nil {
			return nil, fmt.Errorf("failed to send SOCKS4 request: %w", err)
		}
		if err := ReadSOCKS4Reply(conn); err != nil {
			return nil, err
		}
		return conn, nil
	})
}

// ReadSOCKS4Reply consumes exactly the eight bytes preceding the tunnel.
func ReadSOCKS4Reply(r io.Reader) error {
	var reply [8]byte
	if _, err := io.ReadFull(r, reply[:]); err != nil {
		return fmt.Errorf("failed to read SOCKS4 response: %w", err)
	}
	if reply[0] != 0 {
		return fmt.Errorf("unexpected SOCKS4 reply version: 0x%02X", reply[0])
	}
	switch reply[1] {
	case 0x5A:
		return nil
	case 0x5B:
		return fmt.Errorf("SOCKS4 request rejected or failed")
	case 0x5C:
		return fmt.Errorf("SOCKS4 request failed: identd not running on client")
	case 0x5D:
		return fmt.Errorf("SOCKS4 request failed: identd could not confirm user ID")
	default:
		return fmt.Errorf("SOCKS4 unknown status code: 0x%02X", reply[1])
	}
}
