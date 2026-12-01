package proxytunnel

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
)

// DialHTTP opens the proxy connection and completes the CONNECT exchange
// under the same context. The resulting tunnel outlives this setup context.
func DialHTTP(ctx context.Context, address, request string, config *tls.Config) (net.Conn, error) {
	return dial(ctx, address, func(conn net.Conn) (net.Conn, error) {
		if config != nil {
			secure := tls.Client(conn, config)
			if err := secure.HandshakeContext(ctx); err != nil {
				return nil, fmt.Errorf("TLS handshake to proxy failed: %w", err)
			}
			conn = secure
		}
		if _, err := io.WriteString(conn, request); err != nil {
			return nil, fmt.Errorf("failed to send CONNECT request: %w", err)
		}
		return Open(conn)
	})
}

func dial(ctx context.Context, address string, establish func(net.Conn) (net.Conn, error)) (net.Conn, error) {
	var dialer net.Dialer
	plain, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to proxy: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { plain.Close() })
	defer stop()

	tunnel, err := establish(plain)
	if err != nil {
		plain.Close()
		return nil, err
	}
	stop()
	if err := ctx.Err(); err != nil {
		plain.Close()
		return nil, err
	}
	return tunnel, nil
}
