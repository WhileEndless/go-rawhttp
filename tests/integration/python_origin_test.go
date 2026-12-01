package integration

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
)

// Use the standard Python static file handler with its HTTP/1.0 default.
func TestPythonStaticOrigin(t *testing.T) {
	if os.Getenv("RAWHTTP_TEST_PYTHON") != "1" {
		t.Skip("set RAWHTTP_TEST_PYTHON=1 with Python 3 installed")
	}
	dir := t.TempDir()
	payload := bytes.Repeat([]byte{0xff, 0x00, 0x0a, 0x0d}, 32769)
	if err := os.WriteFile(filepath.Join(dir, "test file.bin"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const script = `from http.server import HTTPServer, SimpleHTTPRequestHandler
with HTTPServer(("127.0.0.1", 0), SimpleHTTPRequestHandler) as server:
    print(server.server_port, flush=True)
    server.serve_forever()
`
	cmd := exec.CommandContext(ctx, "python3", "-I", "-c", script)
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); cmd.Wait() }()
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		t.Fatalf("listener did not report port: %v", scanner.Err())
	}
	port, err := strconv.ParseUint(scanner.Text(), 10, 16)
	if err != nil || port == 0 {
		t.Fatalf("invalid listener port %q", scanner.Text())
	}
	sender := raw.NewSender()
	defer sender.Close()
	var modified string
	for _, tc := range []struct {
		method string
		status int
		body   []byte
	}{{"GET", 200, payload}, {"HEAD", 200, nil}, {"GET", 304, nil}, {"GET", 200, payload}} {
		req, err := http.NewRequestWithContext(ctx, tc.method, "http://127.0.0.1:"+scanner.Text()+"/test%20file.bin", nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.status == 304 {
			req.Header.Set("If-Modified-Since", modified)
		}
		resp, err := sender.DoStream(req, raw.Options{Protocol: "http/1.1"})
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		if err != nil || closeErr != nil || resp.StatusCode != tc.status || !bytes.Equal(body, tc.body) {
			t.Fatalf("%s: status=%d bytes=%d read=%v close=%v", tc.method, resp.StatusCode, len(body), err, closeErr)
		}
		if tc.status == 200 {
			modified = resp.Header.Get("Last-Modified")
			if modified == "" {
				t.Fatal("missing Last-Modified")
			}
		}
	}
}
