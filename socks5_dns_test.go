package rawhttp_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"github.com/gobwas/ws"
	"github.com/gorilla/websocket"
	"golang.org/x/net/http2"
)

type socksTarget struct {
	name, ip, host, wireHost string
	remote                   bool
	username, password       string
}

var socksTargets = []socksTarget{
	{name: "proxy DNS", remote: true},
	{name: "local DNS"},
	{name: "IPv4 override", remote: true, ip: "127.0.0.42"},
	{name: "IPv6 override", remote: true, ip: "::1"},
}

func (tc socksTarget) accept(c net.Conn) error {
	wantGreeting := []byte{5, 1, 0}
	if tc.username != "" {
		wantGreeting = []byte{5, 2, 0, 2}
	}
	greeting := make([]byte, len(wantGreeting))
	if _, err := io.ReadFull(c, greeting); err != nil {
		return err
	}
	if !bytes.Equal(greeting, wantGreeting) {
		return fmt.Errorf("unexpected greeting %x", greeting)
	}
	method := wantGreeting[len(wantGreeting)-1]
	if _, err := c.Write([]byte{5, method}); err != nil {
		return err
	}
	if method == 2 {
		want := append([]byte{1, byte(len(tc.username))}, tc.username...)
		want = append(want, byte(len(tc.password)))
		want = append(want, tc.password...)
		got := make([]byte, len(want))
		if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, want) {
			return fmt.Errorf("wrong SOCKS5 credential bytes, error %v", err)
		}
		if _, err := c.Write([]byte{1, 0}); err != nil {
			return err
		}
	}
	var hdr [4]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return err
	}
	if !bytes.Equal(hdr[:3], []byte{5, 1, 0}) {
		return fmt.Errorf("unexpected CONNECT %x", hdr)
	}
	n := 0
	switch hdr[3] {
	case 1:
		n = 4
	case 4:
		n = 16
	case 3:
		var size [1]byte
		if _, err := io.ReadFull(c, size[:]); err != nil {
			return err
		}
		n = int(size[0])
	default:
		return fmt.Errorf("unexpected address type %d", hdr[3])
	}
	addr := make([]byte, n+2)
	if _, err := io.ReadFull(c, addr); err != nil {
		return err
	}
	if binary.BigEndian.Uint16(addr[n:]) != 8081 {
		return fmt.Errorf("unexpected destination port")
	}
	ip := net.IP(addr[:n])
	switch {
	case tc.ip != "":
		if !ip.Equal(net.ParseIP(tc.ip)) {
			return fmt.Errorf("wrong override %x", addr[:n])
		}
	case tc.remote:
		want := tc.wireHost
		if want == "" {
			want = "localhost"
		}
		if hdr[3] != 3 || string(addr[:n]) != want {
			return fmt.Errorf("expected domain %q, got type %d, bytes %x", want, hdr[3], addr[:n])
		}
	default:
		if hdr[3] == 3 || !ip.IsLoopback() {
			return fmt.Errorf("expected resolved loopback, got type %d", hdr[3])
		}
	}
	if _, err := c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 80}); err != nil {
		return err
	}
	return nil
}

func TestSOCKS5TargetAddress(t *testing.T) {
	cases := append(append([]socksTarget(nil), socksTargets...),
		socksTarget{name: "IDNA and credentials", remote: true, host: "bücher.example", wireHost: "xn--bcher-kva.example",
			username: strings.Repeat("u", 255), password: strings.Repeat("é", 127) + "p"})
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, tc := range cases {
			t.Run(proto+"/"+tc.name, func(t *testing.T) {
				opts := peer(t, func(c net.Conn) error {
					if err := tc.accept(c); err != nil {
						return err
					}
					if proto == "http/2" {
						new(http2.Server).ServeConn(c, &http2.ServeConnOpts{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })})
						return nil
					}
					if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
						return err
					}
					_, err := io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
					return err
				})
				opts.Proxy = &raw.ProxyConfig{Type: "socks5", Host: opts.Host, Port: opts.Port, ResolveDNSViaProxy: tc.remote,
					Username: tc.username, Password: tc.password}
				opts.Host, opts.Port, opts.ConnectIP = "localhost", 8081, tc.ip
				if tc.host != "" {
					opts.Host = tc.host
				}
				opts.Protocol = proto
				opts.HTTP2PriorKnowledge = proto == "http/2"
				s := raw.NewSender()
				defer s.Close()
				resp, err := s.Do(context.Background(), request("GET", "/"), opts)
				if resp != nil {
					defer resp.Close()
				}
				if err != nil || resp == nil || string(resp.Body.Bytes()) != "ok" {
					t.Fatalf("request error %v response %v", err, resp)
				}
			})
		}
	}
}

func TestSOCKS5RejectsInvalidOptions(t *testing.T) {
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
	sender := raw.NewSender()
	defer sender.Close()
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, tc := range []struct{ name, user, pass, ip string }{
			{"password only", "", "fixture", ""},
			{"oversized user", strings.Repeat("é", 128), "fixture", ""},
			{"oversized password", "fixture", strings.Repeat("é", 128), ""},
			{"scoped IPv6", "", "", "fe80::1%fixture"},
		} {
			t.Run(proto+"/"+tc.name, func(t *testing.T) {
				opts := raw.DefaultOptions("http", "localhost", 8081)
				opts.Protocol, opts.ConnectIP = proto, tc.ip
				opts.HTTP2PriorKnowledge = proto == "http/2"
				opts.Proxy = &raw.ProxyConfig{Type: "socks5", Host: addr.IP.String(), Port: addr.Port,
					ResolveDNSViaProxy: true, ConnTimeout: 200 * time.Millisecond, Username: tc.user, Password: tc.pass}
				resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
				if resp != nil {
					resp.Close()
				}
				if raw.GetErrorType(err) != string(raw.ErrorTypeValidation) {
					t.Fatalf("want pre-dial validation error, got %v", err)
				}
			})
		}
	}
	if count := connections.Load(); count != 0 {
		t.Fatalf("invalid options opened %d proxy connections", count)
	}
}

func TestSOCKS5WebSocketTarget(t *testing.T) {
	if os.Getenv("RAWHTTP_TEST_SOCKS_XCONNECT") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSOCKS5WebSocketTarget$", "-test.timeout=30s")
		cmd.Env = append(os.Environ(), "RAWHTTP_TEST_SOCKS_XCONNECT=1", "GODEBUG="+os.Getenv("GODEBUG")+",http2xconnect=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	const path = "/echo%2Fpath?x=%2B"
	payload := []byte{0, 255, 128, 13, 10}
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "localhost:8081" || r.URL.RequestURI() != path || r.TLS.ServerName != "example.com" {
			t.Errorf("origin observed host %q, path %q, SNI %q", r.Host, r.URL.RequestURI(), r.TLS.ServerName)
			w.WriteHeader(400)
			return
		}
		if r.ProtoMajor == 1 {
			var upgrader websocket.Upgrader
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			kind, data, err := conn.ReadMessage()
			if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(data, payload) {
				t.Errorf("unexpected Upgrade message %x, %v", data, err)
				return
			}
			if err := conn.WriteMessage(kind, data); err != nil {
				t.Error(err)
			}
			return
		}
		if r.Method != "CONNECT" || r.Header.Get(":protocol") != "websocket" {
			t.Error("expected extended CONNECT")
			w.WriteHeader(400)
			return
		}
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		f, err := ws.ReadFrame(r.Body)
		if err != nil || !f.Header.Masked || f.Header.OpCode != ws.OpBinary {
			t.Errorf("extended CONNECT frame %v, %v", f.Header, err)
			return
		}
		ws.Cipher(f.Payload, f.Header.Mask, 0)
		if !bytes.Equal(f.Payload, payload) {
			t.Errorf("unexpected message %x", f.Payload)
			return
		}
		if err := ws.WriteFrame(w, ws.NewBinaryFrame(f.Payload)); err != nil {
			t.Error(err)
		}
	}))
	origin.EnableHTTP2 = true
	origin.StartTLS()
	defer origin.Close()
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, tc := range socksTargets {
			t.Run(proto+"/"+tc.name, func(t *testing.T) {
				transport := peer(t, func(c net.Conn) error {
					if err := tc.accept(c); err != nil {
						return err
					}
					// Keep forwarding local regardless of the requested address.
					upstream, err := net.DialTimeout("tcp", origin.Listener.Addr().String(), time.Second)
					if err != nil {
						return err
					}
					defer upstream.Close()
					done := make(chan struct{})
					go func() { io.Copy(upstream, c); upstream.Close(); close(done) }()
					io.Copy(c, upstream)
					c.Close()
					<-done
					return nil
				})
				transport.Proxy = &raw.ProxyConfig{Type: "socks5", Host: transport.Host, Port: transport.Port, ResolveDNSViaProxy: tc.remote}
				transport.ConnectIP = tc.ip
				transport.SNI = "example.com"
				transport.Protocol = proto
				transport.TLSConfig = &tls.Config{RootCAs: roots}
				opts := raw.WebSocketOptions{Transport: transport}
				s := raw.NewSender()
				defer s.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				const target = "wss://localhost:8081" + path
				var conn interface {
					ReadMessage() (int, []byte, error)
					WriteMessage(int, []byte) error
					Close() error
				}
				var resp *http.Response
				var err error
				want := 101
				if proto == "http/2" {
					conn, resp, err = s.DialHTTP2WebSocket(ctx, target, opts)
					want = 200
				} else {
					conn, resp, err = s.DialWebSocket(ctx, target, opts)
				}
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if resp.StatusCode != want {
					t.Fatalf("handshake %s", resp.Status)
				}
				if err := conn.WriteMessage(websocket.BinaryMessage, payload); err != nil {
					t.Fatal(err)
				}
				kind, data, err := conn.ReadMessage()
				if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(data, payload) {
					t.Fatalf("echo %x, %v", data, err)
				}
			})
		}
	}
}
