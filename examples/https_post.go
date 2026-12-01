//go:build ignore

// Run with go run examples/https_post.go.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"

	raw "github.com/WhileEndless/go-rawhttp"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.Copy(w, r.Body)
	}))
	defer server.Close()

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.TLSConfig = &tls.Config{RootCAs: roots}
	opts.BodyMemLimit = 16 // Spill the example response to disk.
	payload := `{"message":"Merhaba dünya"}`
	request := fmt.Sprintf("POST /echo HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", addr, len(payload), payload)

	sender := raw.NewSender()
	defer sender.Close()
	resp, err := sender.Do(context.Background(), []byte(request), opts)
	if resp != nil {
		defer resp.Close()
	}
	if err != nil {
		return err
	}
	fmt.Println(resp.StatusLine)
	fmt.Printf("Body: %d bytes, stored on disk: %t\n", resp.BodyBytes, resp.Body.IsSpilled())
	reader, err := resp.Body.Reader()
	if err != nil {
		return err
	}
	defer reader.Close()
	if _, err := io.Copy(os.Stdout, reader); err != nil {
		return err
	}
	fmt.Println()
	return nil
}
