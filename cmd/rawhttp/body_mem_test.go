package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
)

func TestBodyMemLimitOutput(t *testing.T) {
	data := bytes.Repeat([]byte{0, 255, 13, 10}, 32768)
	for _, protocol := range []string{"--http1.1", "--http2"} {
		t.Run(protocol, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write(data)
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			out := filepath.Join(t.TempDir(), "body")
			cfg, err := parseFlags([]string{protocol, "-k", "--body-mem-limit", "32K", "-o", out, server.URL})
			if err != nil {
				t.Fatal(err)
			}
			target, _, err := parseTarget(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			opts, err := BuildOptions(cfg, target)
			if err != nil || opts.BodyMemLimit != 32<<10 {
				t.Fatalf("limit %d, error %v", opts.BodyMemLimit, err)
			}
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if !resp.Body.IsSpilled() || protocol == "--http2" && resp.HTTPVersion != "HTTP/2" {
				t.Fatalf("version %s, spill %t", resp.HTTPVersion, resp.Body.IsSpilled())
			}
			if err := writeOutput(cfg, resp); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(out)
			if err != nil || !bytes.Equal(data, got) {
				t.Fatalf("file size %d, error %v", len(got), err)
			}
		})
	}
}

func TestCLIHTTP1HeaderLimit(t *testing.T) {
	if _, err := parseFlags([]string{"--http1-max-response-header-bytes", "-1", "http://localhost"}); err == nil {
		t.Fatal("accepted negative header limit")
	}
	large := string(bytes.Repeat([]byte("z"), 70<<10))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Large", large)
		w.Write([]byte("complete"))
	}))
	defer server.Close()
	dir := t.TempDir()
	req := filepath.Join(dir, "request")
	if err := os.WriteFile(req, []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, pipeline := range []bool{false, true} {
		for _, limit := range []string{"0", "131072"} {
			outDir := t.TempDir()
			out := filepath.Join(outDir, "body")
			args := []string{"-s", "--http1-max-response-header-bytes", limit}
			if pipeline {
				args = append(args, "--pipeline", "--raw-request", req, "--output-dir", outDir)
				out = filepath.Join(outDir, "000000.http")
			} else {
				args = append(args, "-o", out)
			}
			code := run(append(args, server.URL))
			if limit == "0" {
				if code == 0 {
					t.Fatalf("pipeline %t accepted oversized response at default limit", pipeline)
				}
				continue
			}
			got, err := os.ReadFile(out)
			if err != nil || code != 0 || !bytes.HasSuffix(got, []byte("complete")) || pipeline && !bytes.Contains(got, []byte(large)) {
				t.Fatalf("pipeline %t limit %s exit %d output bytes %d error %v", pipeline, limit, code, len(got), err)
			}
		}
	}
}

func TestHTTP2ControlWriteTimeoutOption(t *testing.T) {
	cfg, err := parseFlags([]string{"--http2", "--http2-control-write-timeout", "75ms", "https://example.test"})
	if err != nil {
		t.Fatal(err)
	}
	opts, err := BuildOptions(cfg, &target{scheme: "https", host: "example.test", port: 443})
	if err != nil || opts.HTTP2ControlWriteTimeout != 75*time.Millisecond {
		t.Fatalf("control timeout=%v err=%v", opts.HTTP2ControlWriteTimeout, err)
	}
}

func TestStoredResponseBodyLimitFlag(t *testing.T) {
	for _, mode := range [][]string{{"--raw-response"}, {"--download"}, {"--parallel", "2"}} {
		args := append([]string{"--max-response-body-bytes", "1K"}, mode...)
		if _, err := parseFlags(args); err == nil {
			t.Fatalf("accepted incompatible flags %v", mode)
		}
	}
	cfg, err := parseFlags([]string{"--max-response-body-bytes", "1K", "https://example.test"})
	if err != nil {
		t.Fatal(err)
	}
	opts, err := BuildOptions(cfg, &target{scheme: "https", host: "example.test", port: 443})
	if err != nil || opts.MaxResponseBodyBytes != 1024 {
		t.Fatalf("body limit=%d err=%v", opts.MaxResponseBodyBytes, err)
	}
}

func TestProxyResolvesDNSFlag(t *testing.T) {
	cfg, err := parseFlags([]string{"--proxy-resolve-dns", "-x", "https://proxy.test:8443", "https://origin.test"})
	if err != nil {
		t.Fatal(err)
	}
	opts, err := BuildOptions(cfg, &target{scheme: "https", host: "origin.test", port: 443})
	if err != nil || opts.Proxy == nil || !opts.Proxy.ResolveDNSViaProxy {
		t.Fatalf("proxy DNS option not enabled: %v", err)
	}
}
