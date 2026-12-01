//go:build ignore

// Run with go run examples/http1_pipeline.go. The example uses a local server.
package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"

	raw "github.com/WhileEndless/go-rawhttp"
)

func main() {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, r.URL.Path) }))
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	pipeline, err := raw.NewPipelineClient(raw.DefaultOptions("http", addr.IP.String(), addr.Port), raw.PipelineConfig{})
	if err != nil {
		panic(err)
	}
	defer pipeline.Close()
	requests := [][]byte{[]byte("GET /first HTTP/1.1\r\nHost: localhost\r\n\r\n"), []byte("GET /second HTTP/1.1\r\nHost: localhost\r\n\r\n")}
	for i, result := range pipeline.DoBatch(context.Background(), requests) {
		if result.Response != nil {
			fmt.Println(i, result.Response.StatusCode, string(result.Response.Body.Bytes()))
			result.Response.Close()
		}
		if result.Err != nil {
			panic(result.Err)
		}
	}
}
