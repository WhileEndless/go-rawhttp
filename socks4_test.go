package rawhttp_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"golang.org/x/net/http2"
)

func TestSOCKS4TargetAddress(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, tc := range []struct {
			name, override string
			lastOctet      byte
		}{
			{"local DNS", "", 1},
			{"IPv4 override", "127.0.0.42", 42},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				opts := peer(t, func(conn net.Conn) error {
					want := append([]byte{4, 1, 0x1F, 0x91, 127, 0, 0, tc.lastOctet}, "fixture\x00"...)
					got := make([]byte, len(want))
					if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, want) {
						return fmt.Errorf("SOCKS4 request = %x, want %x, error %v", got, want, err)
					}
					if _, err := conn.Write([]byte{0, 90, 0, 0, 0, 0, 0, 0}); err != nil {
						return err
					}
					if protocol == "http/2" {
						new(http2.Server).ServeConn(conn, &http2.ServeConnOpts{
							Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
								fmt.Fprint(w, "ok")
							}),
						})
						return nil
					}
					if err := readMethod(bufio.NewReader(conn), http.MethodGet); err != nil {
						return err
					}
					_, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
					return err
				})
				opts.Proxy = &raw.ProxyConfig{Type: "socks4", Host: opts.Host, Port: opts.Port, Username: "fixture"}
				opts.Host, opts.Port, opts.ConnectIP = "localhost", 8081, tc.override
				opts.Protocol = protocol
				opts.HTTP2PriorKnowledge = protocol == "http/2"
				sender := raw.NewSender()
				defer sender.Close()
				resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
				if resp != nil {
					defer resp.Close()
				}
				if err != nil || resp == nil || string(resp.Body.Bytes()) != "ok" {
					t.Fatalf("response=%v, error=%v", resp, err)
				}
			})
		}
	}
}

func TestSOCKS4RejectsInvalidOptions(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			var connections atomic.Int32
			proxy.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					connections.Add(1)
				}
			}
			proxy.Start()
			defer proxy.Close()
			addr := proxy.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("http", "localhost", 8081)
			opts.Protocol = protocol
			opts.HTTP2PriorKnowledge = protocol == "http/2"
			opts.Proxy = &raw.ProxyConfig{Type: "socks4", Host: addr.IP.String(), Port: addr.Port, ConnTimeout: time.Second}
			sender := raw.NewSender()
			defer sender.Close()
			for _, tc := range []struct{ user, target string }{
				{"fixture\x00extra", "127.0.0.1"},
				{"fixture", "::1"},
			} {
				opts.Proxy.Username, opts.ConnectIP = tc.user, tc.target
				resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
				if resp != nil {
					resp.Close()
				}
				if raw.GetErrorType(err) != string(raw.ErrorTypeValidation) || connections.Load() != 0 {
					t.Fatalf("connections=%d, want a pre-dial validation error, got %v", connections.Load(), err)
				}
			}
		})
	}
}
