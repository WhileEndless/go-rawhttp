package rawhttp_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"golang.org/x/net/http2"
)

func TestHTTP2UploadWindows(t *testing.T) {
	header := strings.Repeat("0123456789abcdef", 3000)
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "virtual.example" || r.Header.Get("X-Large") != header || strings.Join(r.Header.Values("X-Repeat"), ",") != "one,two" {
			http.Error(w, "headers changed", 400)
			return
		}
		hash := sha256.New()
		n, err := io.Copy(hash, r.Body)
		if err != nil {
			return
		}
		fmt.Fprintf(w, "%d %x", n, hash.Sum(nil))
	}))
	s.EnableHTTP2 = true
	if err := http2.ConfigureServer(s.Config, &http2.Server{MaxReadFrameSize: 16384, MaxUploadBufferPerStream: 8192, MaxUploadBufferPerConnection: 65535}); err != nil {
		t.Fatal(err)
	}
	s.StartTLS()
	t.Cleanup(s.Close)
	addr := s.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.InsecureTLS = true
	opts.ReuseConnection = true
	sender := raw.NewSender()
	t.Cleanup(func() { sender.Close() })
	for _, n := range []int{16384, 16385, 262147} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			data := bytes.Repeat([]byte{0, 255, 10, 13}, (n+3)/4)[:n]
			head := fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: virtual.example\r\nX-Repeat: one\r\nX-Repeat: two\r\nX-Large: %s\r\nContent-Length: %d\r\n\r\n", header, n)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			resp, err := sender.Do(ctx, append([]byte(head), data...), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Close()
			want := fmt.Sprintf("%d %x", n, sha256.Sum256(data))
			if got := string(resp.Body.Bytes()); got != want {
				t.Fatalf("received %q, want %q", got, want)
			}
		})
	}
}

func TestHTTP2UploadTLSPolicy(t *testing.T) {
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, r.TLS.ServerName) }))
	s.EnableHTTP2 = true
	s.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
	s.StartTLS()
	defer s.Close()
	addr := s.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", "virtual.invalid", addr.Port)
	opts.ConnectIP = addr.IP.String()
	opts.Protocol = "http/2"
	opts.SNI = "example.com"
	opts.ReuseConnection = true
	opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})}
	sender := raw.NewSender()
	defer sender.Close()
	resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Close()
	if string(resp.Body.Bytes()) != "example.com" {
		t.Fatal("wrong SNI")
	}
	opts.MinTLSVersion = tls.VersionTLS13
	if r, err := sender.Do(context.Background(), request("GET", "/"), opts); err == nil {
		r.Close()
		t.Fatal("TLS 1.2 connection reused despite TLS 1.3 minimum")
	}
}

func TestHTTP2ChunkedUpload(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Error(r.Proto)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		fmt.Fprintf(w, "%x/%s", data, strings.Join(r.Trailer.Values("X-End"), ","))
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.InsecureTLS = true
	s := raw.NewSender()
	defer s.Close()
	for _, tc := range []struct{ chunks, want string }{
		{"2;id=first\r\na\x00\r\n1\r\nb\r\n0\r\nX-End: one\r\nX-End: two\r\n\r\n", "610062/one,two"},
		{"0\r\nX-End: empty\r\n\r\n", "/empty"},
		{"3\r\nabc\r\n0\r\n\r\n", "616263/"},
	} {
		req := []byte("POST / HTTP/1.1\r\nHost: localhost\r\nTransfer-Encoding: chunked\r\nTrailer: X-End\r\n\r\n" + tc.chunks)
		resp, err := s.Do(context.Background(), req, opts)
		if err != nil {
			t.Fatal(err)
		}
		got := string(resp.Body.Bytes())
		resp.Close()
		if got != tc.want {
			t.Fatalf("peer returned %q, want %q", got, tc.want)
		}
	}
}

func TestHTTP2UploadStallAndEarlyReply(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reject" {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		if r.URL.Path == "/ok" {
			fmt.Fprint(w, "ready")
			return
		}
		if r.URL.Path == "/partial" {
			w.WriteHeader(http.StatusAccepted)
			io.WriteString(w, "ack")
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	}))
	server.EnableHTTP2 = true
	if err := http2.ConfigureServer(server.Config, &http2.Server{MaxUploadBufferPerStream: 8192}); err != nil {
		t.Fatal(err)
	}
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol = "http/2"
	opts.InsecureTLS = true
	opts.ReuseConnection = true
	opts.ReadTimeout = 2 * time.Second
	opts.WriteTimeout = 100 * time.Millisecond
	s := raw.NewSender()
	defer s.Close()
	data := bytes.Repeat([]byte{1}, 256<<10)
	for _, path := range []string{"/stall", "/partial", "/reject"} {
		t.Run(path[1:], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			req := append([]byte(fmt.Sprintf("POST %s HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n", path, len(data))), data...)
			resp, err := s.Do(ctx, req, opts)
			if resp != nil {
				defer resp.Close()
			}
			if path == "/reject" {
				if err != nil || resp == nil || resp.StatusCode != 413 || string(resp.Body.Bytes()) != "too large\n" {
					t.Fatalf("early reply %v, error %v", resp, err)
				}
			} else {
				if err == nil || ctx.Err() != nil || !strings.Contains(err.Error(), "upload window") {
					t.Fatalf("expected upload timeout, got %v (context %v)", err, ctx.Err())
				}
				if path == "/partial" && (resp == nil || !resp.Incomplete || resp.StatusCode != 202 || string(resp.Body.Bytes()) != "ack") {
					t.Fatalf("missing partial response: %+v", resp)
				}
				if path == "/stall" && resp != nil {
					t.Fatal("unexpected response")
				}
			}
			next, err := s.Do(context.Background(), request("GET", "/ok"), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			if !next.ConnectionReused || string(next.Body.Bytes()) != "ready" {
				t.Fatal("expected healthy pooled connection")
			}
		})
	}
}
