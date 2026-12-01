package rawhttp_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
)

func TestProxyConnectRequestHeaders(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			const target = "127.0.0.1:443"
			var connections atomic.Int32
			proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodConnect || req.Proto != "HTTP/1.1" ||
					req.Host != target || req.RequestURI != target ||
					req.Header.Get("X-Trace") != "trace-value" ||
					req.Header.Get("Proxy-Authorization") != "Basic dXNlcjpwYXNz" ||
					req.Header.Get("Authorization") != "" {
					t.Errorf("unexpected CONNECT request: %s %s %s, host=%q, headers=%v",
						req.Method, req.RequestURI, req.Proto, req.Host, req.Header)
				}
				wantConnection := ""
				if protocol == "http/1.1" {
					wantConnection = "keep-alive"
				}
				if got := req.Header.Get("Connection"); got != wantConnection {
					t.Errorf("Connection = %q, want %q", got, wantConnection)
				}
				w.WriteHeader(http.StatusProxyAuthRequired)
			}))
			proxy.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					connections.Add(1)
				}
			}
			proxy.Start()
			defer proxy.Close()
			addr := proxy.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("https", "127.0.0.1", 443)
			opts.Protocol = protocol
			opts.Proxy = &raw.ProxyConfig{
				Type: "http", Host: addr.IP.String(), Port: addr.Port,
				Username: "user", Password: "pass",
				ProxyHeaders: map[string]string{"Proxy-Authorization": "Bearer token"},
			}
			sender := raw.NewSender()
			defer sender.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			resp, err := sender.Do(ctx, request("GET", "/"), opts)
			if resp != nil {
				resp.Close()
			}
			if raw.GetErrorType(err) != string(raw.ErrorTypeValidation) {
				t.Fatalf("invalid proxy configuration: %v", err)
			}

			opts.Proxy.ProxyHeaders = map[string]string{"X-Trace": "trace-value", "host": target}
			resp, err = sender.Do(ctx, request("GET", "/"), opts)
			if resp != nil {
				resp.Close()
			}
			var refused *raw.ProxyConnectStatusError
			if !errors.As(err, &refused) || refused.StatusCode != http.StatusProxyAuthRequired || connections.Load() != 1 {
				t.Fatalf("connections = %d, refusal = %v", connections.Load(), err)
			}
		})
	}
}

func TestProxyEndpointValidation(t *testing.T) {
	sender := raw.NewSender()
	defer sender.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	for _, proxy := range []raw.ProxyConfig{
		{Type: "http", Host: "127.0.0.1", Port: -1},
		{Type: "https", Host: "127.0.0.1", Port: 65536},
		{Type: "socks4", Host: "127.0.0.1:1080"},
		{Type: "socks5", Host: "127.0.0.1/path"},
	} {
		t.Run(proxy.Type, func(t *testing.T) {
			opts := raw.DefaultOptions("https", "127.0.0.1", 443)
			opts.Proxy = &proxy
			for _, protocol := range []string{"http/1.1", "http/2"} {
				opts.Protocol = protocol
				resp, err := sender.Do(ctx, request("GET", "/"), opts)
				if resp != nil {
					resp.Close()
				}
				if got := raw.GetErrorType(err); got != string(raw.ErrorTypeValidation) {
					t.Errorf("%s got %q, expected validation error: %v", protocol, got, err)
				}
			}
			wsOpts := raw.WebSocketOptions{Transport: opts}
			wsOpts.Transport.Protocol = "http/1.1"
			const target = "wss://127.0.0.1/"
			conn, response, err := sender.DialWebSocket(ctx, target, wsOpts)
			if conn != nil {
				conn.Close()
			}
			if response != nil {
				response.Body.Close()
			}
			if got := raw.GetErrorType(err); got != string(raw.ErrorTypeValidation) {
				t.Errorf("WebSocket over HTTP/1.1 got %q, expected validation error: %v", got, err)
			}
			wsOpts.Transport.Protocol = "http/2"
			h2Conn, response, err := sender.DialHTTP2WebSocket(ctx, target, wsOpts)
			if h2Conn != nil {
				h2Conn.Close()
			}
			if response != nil {
				response.Body.Close()
			}
			if got := raw.GetErrorType(err); got != string(raw.ErrorTypeValidation) {
				t.Errorf("WebSocket over HTTP/2 got %q, expected validation error: %v", got, err)
			}
		})
	}
}

func TestProxyConnectInterrupted(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, tc := range []struct {
			name, proxyType string
			want            error
		}{
			{"reply canceled", "http", context.Canceled},
			{"reply timeout", "http", context.DeadlineExceeded},
			{"TLS canceled", "https", context.Canceled},
			{"TLS timeout", "https", context.DeadlineExceeded},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				cause := errors.New("stop proxy setup")
				ctx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)
				opts := peer(t, func(conn net.Conn) error {
					reader := bufio.NewReader(conn)
					if tc.proxyType == "https" {
						byteType, err := reader.ReadByte()
						if err != nil || byteType != 22 {
							return fmt.Errorf("expected a TLS handshake record, got %d: %v", byteType, err)
						}
					} else {
						if err := readMethod(reader, http.MethodConnect); err != nil {
							return err
						}
					}
					if tc.want == context.Canceled {
						cancel(cause)
					}
					if tc.proxyType == "https" {
						_, err := io.Copy(io.Discard, reader)
						return err
					}
					if _, err := reader.ReadByte(); err != io.EOF {
						return fmt.Errorf("expected the interrupted connection to close: %v", err)
					}
					return nil
				})
				opts.Proxy = &raw.ProxyConfig{Type: tc.proxyType, Host: opts.Host, Port: opts.Port}
				opts.Host, opts.Port, opts.Scheme = "127.0.0.1", 443, "https"
				opts.Protocol = protocol
				// The fixture's socket deadline precedes the origin timeout so
				// only the proxy budget can produce a deadline error here.
				opts.ConnTimeout = 10 * time.Second
				if tc.want == context.DeadlineExceeded {
					opts.Proxy.ConnTimeout = 200 * time.Millisecond
				}
				sender := raw.NewSender()
				defer sender.Close()
				resp, err := sender.Do(ctx, request("GET", "/"), opts)
				if resp != nil {
					defer resp.Close()
				}
				var proxyErr *raw.ProxyError
				proxyAddr := fmt.Sprintf("%s:%d", opts.Proxy.Host, opts.Proxy.Port)
				if resp != nil || !errors.As(err, &proxyErr) || !errors.Is(proxyErr, tc.want) ||
					proxyErr.ProxyAddr != proxyAddr || proxyErr.Operation != "connect" {
					t.Fatalf("response=%v, want a proxy error wrapping %v, got %v", resp, tc.want, err)
				}
				if tc.want == context.Canceled && !errors.Is(proxyErr, cause) {
					t.Fatalf("proxy error lost the cancellation cause: %v", proxyErr)
				}
			})
		}
	}
}

func TestProxyConnectReply(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		ok          bool
	}{
		{"ordinary", "HTTP/1.1 200 Connection Established\r\n\r\n", true},
		{"other success", "HTTP/1.1 201 Established\r\n\r\n", true},
		{"informational", "HTTP/1.1 103 Early Hints\r\nLink: </resource>\r\n\r\nHTTP/1.1 200 Established\r\n\r\n", true},
		{"length ignored on success", "HTTP/1.1 200 Established\r\nContent-Length: unavailable\r\n\r\n", true},
		{"coding ignored on success", "HTTP/1.1 200 Established\r\nTransfer-Encoding: gzip\r\n\r\n", true},
		{"refused", "HTTP/1.1 407 Expected 200 from upstream\r\nContent-Length: 0\r\n\r\n", false},
		{"refused without a readable body", "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: unavailable\r\n\r\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := peer(t, func(conn net.Conn) error {
				r := bufio.NewReader(conn)
				req, err := http.ReadRequest(r)
				if err != nil {
					return err
				}
				if req.Method != "CONNECT" {
					return fmt.Errorf("unexpected method %s", req.Method)
				}
				reply := tc.reply
				if tc.ok {
					reply += "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\na\x00b"
				}
				if _, err := io.WriteString(conn, reply); err != nil {
					return err
				}
				if tc.ok {
					return readMethod(r, "GET")
				}
				b, err := r.ReadByte()
				if err != io.EOF {
					return fmt.Errorf("expected tunnel to close, got byte %x, error %v", b, err)
				}
				return nil
			})
			opts.Proxy = &raw.ProxyConfig{Type: "http", Host: opts.Host, Port: opts.Port}
			opts.Host = "127.0.0.1"
			opts.Port = 80
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if resp != nil {
				defer resp.Close()
			}
			if tc.ok {
				if err != nil || resp == nil || string(resp.Body.Bytes()) != "a\x00b" {
					t.Fatalf("tunnel response %v error %v", resp, err)
				}
			} else {
				var refusal *raw.ProxyConnectStatusError
				if !errors.As(err, &refusal) || refusal.StatusCode != http.StatusProxyAuthRequired {
					t.Fatalf("refusal: %v", err)
				}
			}
		})
	}
}
