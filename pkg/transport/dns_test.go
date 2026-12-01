package transport

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WhileEndless/go-rawhttp/pkg/timing"
	"golang.org/x/net/dns/dnsmessage"
)

// The first loopback address has no listener. The second serves the request.
func TestConnectTriesSecondAddress(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var ipv6Lookups atomic.Int32
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var n uint16
			if err := binary.Read(server, binary.BigEndian, &n); err != nil {
				return
			}
			packet := make([]byte, n)
			if _, err := io.ReadFull(server, packet); err != nil {
				return
			}
			var msg dnsmessage.Message
			if err := msg.Unpack(packet); err != nil {
				return
			}
			msg.Response = true
			msg.RecursionAvailable = true
			q := msg.Questions[0]
			switch q.Name.String() {
			case "fixture.test.", "xn--bcher-kva.example.":
			default:
				return
			}
			if q.Type == dnsmessage.TypeAAAA {
				ipv6Lookups.Add(1)
			}
			if q.Type == dnsmessage.TypeA {
				for _, ip := range [][4]byte{{127, 0, 0, 2}, {127, 0, 0, 1}} {
					msg.Answers = append(msg.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, Type: q.Type}, Body: &dnsmessage.AResource{A: ip}})
				}
			}
			answer, err := msg.Pack()
			if err != nil {
				return
			}
			binary.Write(server, binary.BigEndian, uint16(len(answer)))
			server.Write(answer)
		}()
		return client, nil
	}}
	tr := NewWithResolver(resolver)
	defer tr.Close()
	cfg := Config{Host: "fixture.test.", Port: ln.Addr().(*net.TCPAddr).Port, Scheme: "http", ConnTimeout: time.Second}
	ips, err := tr.resolveAddresses(context.Background(), cfg, timing.NewTimer())
	if err != nil || len(ips) != 2 {
		t.Fatalf("DNS: %v %v", ips, err)
	}
	host, _, _ := net.SplitHostPort(ips[0])
	if host != "127.0.0.2" {
		t.Fatalf("fixture order: %v", ips)
	}
	conn, meta, err := tr.Connect(context.Background(), cfg, timing.NewTimer())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if meta.ConnectedIP != "127.0.0.1" {
		t.Fatal(meta.ConnectedIP)
	}

	t.Run("SOCKS4 queries only IPv4", func(t *testing.T) {
		cfg := cfg
		before := ipv6Lookups.Load()
		cfg.Proxy = &ProxyConfig{Type: "socks4"}
		addrs, err := tr.resolveAddresses(context.Background(), cfg, timing.NewTimer())
		want := net.JoinHostPort("127.0.0.2", strconv.Itoa(cfg.Port))
		if err != nil || len(addrs) != 1 || addrs[0] != want || ipv6Lookups.Load() != before {
			t.Fatalf("SOCKS4 addresses = %v, AAAA queries = %d, error = %v", addrs, ipv6Lookups.Load()-before, err)
		}
	})
	t.Run("SOCKS5 resolves IDNA locally", func(t *testing.T) {
		cfg := cfg
		cfg.Proxy = &ProxyConfig{Type: "socks5"}
		cfg.Host = "bücher.example."
		addrs, err := tr.resolveAddresses(context.Background(), cfg, timing.NewTimer())
		want := net.JoinHostPort("127.0.0.2", strconv.Itoa(cfg.Port))
		if err != nil || len(addrs) != 2 || addrs[0] != want {
			t.Fatalf("SOCKS5 addresses = %v, error = %v", addrs, err)
		}
	})
	t.Run("direct origin resolves IDNA", func(t *testing.T) {
		cfg := cfg
		cfg.Host = "bücher.example."
		conn, meta, err := tr.Connect(context.Background(), cfg, timing.NewTimer())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if meta.ConnectedIP != "127.0.0.1" {
			t.Fatalf("connected IP=%q", meta.ConnectedIP)
		}
	})
}
