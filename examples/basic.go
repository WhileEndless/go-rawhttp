//go:build ignore

// Run with go run examples/basic.go.
package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"

	raw "github.com/WhileEndless/go-rawhttp"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "hello")
	}))
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("http", addr.IP.String(), addr.Port)
	request := []byte("GET / HTTP/1.1\r\nHost: " + addr.String() + "\r\nConnection: close\r\n\r\n")

	sender := raw.NewSender()
	defer sender.Close()
	resp, err := sender.Do(context.Background(), request, opts)
	if resp != nil {
		defer resp.Close()
	}
	if err != nil {
		return err
	}
	fmt.Println(resp.StatusLine)
	fmt.Println("Content-Type:", resp.HeaderValues("Content-Type"))
	fmt.Println("Body size:", resp.BodyBytes)
	return nil
}
