package rawhttp_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
)

func TestIPv6TLSAtPeer(t *testing.T) {
	listen := func() net.Listener {
		ln, err := net.Listen("tcp6", "[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		return ln
	}
	originListener := listen()
	originAddr := originListener.Addr().(*net.TCPAddr)
	payload := []byte{0, 255, 13, 10, 128}
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != originAddr.String() || r.URL.RequestURI() != "/a%2Fb?q=%2B" || r.Context().Value(http.LocalAddrContextKey).(net.Addr).String() != originAddr.String() {
			t.Errorf("server saw host %q, URI %q, local %v", r.Host, r.URL.RequestURI(), r.Context().Value(http.LocalAddrContextKey))
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(body, payload) {
			t.Errorf("server body %x, error %v", body, err)
		}
		fmt.Fprint(w, r.Proto)
		w.Write(body)
	}))
	origin.Listener.Close()
	origin.Listener = originListener
	origin.EnableHTTP2 = true
	origin.StartTLS()
	defer origin.Close()
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())

	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, proxyHost := range []string{"", "::1", "[::1]"} {
			t.Run(fmt.Sprintf("%s/proxy=%s", proto, proxyHost), func(t *testing.T) {
				opts := raw.DefaultOptions("https", "::1", originAddr.Port)
				opts.Protocol = proto
				opts.TLSConfig = &tls.Config{RootCAs: roots}
				var proxyAddr string
				if proxyHost != "" {
					ln := listen()
					defer ln.Close()
					proxyAddr = ln.Addr().String()
					done := make(chan error, 1)
					go func() { done <- forwardIPv6Connect(ln, originAddr.String()) }()
					t.Cleanup(func() {
						if err := <-done; err != nil {
							t.Error(err)
						}
					})
					opts.Proxy = &raw.ProxyConfig{Type: "http", Host: proxyHost, Port: ln.Addr().(*net.TCPAddr).Port}
				}
				s := raw.NewSender()
				defer s.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				head := fmt.Sprintf("POST /a%%2Fb?q=%%2B HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\n", originAddr, len(payload))
				resp, err := s.Do(ctx, append([]byte(head), payload...), opts)
				if resp != nil {
					defer resp.Close()
				}
				if err != nil {
					t.Fatal(err)
				}
				wantProto := "HTTP/1.1"
				if proto == "http/2" {
					wantProto = "HTTP/2.0"
				}
				if !bytes.Equal(resp.Body.Bytes(), append([]byte(wantProto), payload...)) || resp.ProxyAddr != proxyAddr || resp.ConnectedIP != "::1" {
					t.Fatalf("body %x, proxy %q, peer %q", resp.Body.Bytes(), resp.ProxyAddr, resp.ConnectedIP)
				}
			})
		}
	}
}

func forwardIPv6Connect(ln net.Listener, target string) error {
	c, err := ln.Accept()
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(4 * time.Second))
	reader := bufio.NewReader(c)
	r := textproto.NewReader(reader)
	line, err := r.ReadLine()
	if err != nil {
		return err
	}
	headers, err := r.ReadMIMEHeader()
	if err != nil {
		return err
	}
	if line != "CONNECT "+target+" HTTP/1.1" || headers.Get("Host") != target {
		return fmt.Errorf("proxy observed %q, Host %q; want %q", line, headers.Get("Host"), target)
	}
	upstream, err := net.DialTimeout("tcp6", target, time.Second)
	if err != nil {
		return err
	}
	defer upstream.Close()
	if _, err = io.WriteString(c, "HTTP/1.1 200 Established\r\n\r\n"); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() { io.Copy(upstream, reader); upstream.Close(); close(done) }()
	io.Copy(c, upstream)
	c.Close()
	<-done
	return nil
}
