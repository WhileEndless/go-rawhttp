package unit

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
)

func TestDNSFailureClassification(t *testing.T) {
	// Refuse every resolver dial locally. A trailing dot avoids search suffixes.
	previous := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("fixture resolver unavailable")
	}}
	defer func() { net.DefaultResolver = previous }()
	const host = "resolver-fixture.test."
	for _, scheme := range []string{"http", "https"} {
		for _, proto := range []string{"http/1.1", "http/2"} {
			t.Run(scheme+"/"+proto, func(t *testing.T) {
				opts := raw.DefaultOptions(scheme, host, 443)
				opts.Protocol = proto
				s := raw.NewSender()
				defer s.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, err := s.Do(ctx, []byte("GET / HTTP/1.1\r\nHost: resolver-fixture.test.\r\n\r\n"), opts)
				var detail *raw.Error
				var dnsErr *net.DNSError
				if raw.GetErrorType(err) != "dns" || !errors.As(err, &detail) || detail.Op != "lookup" || detail.Host != host || !errors.As(err, &dnsErr) || dnsErr.Name != host {
					t.Fatalf("unexpected DNS failure: %v", err)
				}
			})
		}
	}
}
