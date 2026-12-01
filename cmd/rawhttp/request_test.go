package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

func TestBuildBodyDataHex(t *testing.T) {
	// A body containing a NUL byte — the case that truncates on the shell.
	cfg := &Config{Data: []dataArgument{{"data-hex", "00 01 ff 0a"}}}
	body, _, err := buildBody(cfg)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	want := []byte{0x00, 0x01, 0xff, 0x0a}
	if string(body) != string(want) {
		t.Fatalf("got % x, want % x", body, want)
	}
}

func TestBuildBodyDataBase64(t *testing.T) {
	cfg := &Config{Data: []dataArgument{{"data-base64", "AAH/Cg=="}}} // same 00 01 ff 0a
	body, _, err := buildBody(cfg)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	want := []byte{0x00, 0x01, 0xff, 0x0a}
	if string(body) != string(want) {
		t.Fatalf("got % x, want % x", body, want)
	}
}

func TestDecodeHexTolerant(t *testing.T) {
	for _, in := range []string{"0xDEADBEEF", "DE AD BE EF", "deadbeef", "de\nad\nbe\nef"} {
		b, err := decodeHex(in)
		if err != nil {
			t.Fatalf("decodeHex(%q): %v", in, err)
		}
		if string(b) != string([]byte{0xde, 0xad, 0xbe, 0xef}) {
			t.Fatalf("decodeHex(%q) = % x", in, b)
		}
	}
	if _, err := decodeHex("zz"); err == nil {
		t.Fatal("expected error for invalid hex")
	}
}

func TestDecodeBase64Variants(t *testing.T) {
	// std padded, std unpadded, url alphabet — all decode to the same 3 bytes.
	for _, in := range []string{"+/8=", "+/8", "-_8=", "-_8"} {
		b, err := decodeBase64(in)
		if err != nil {
			t.Fatalf("decodeBase64(%q): %v", in, err)
		}
		if string(b) != string([]byte{0xfb, 0xff}) {
			t.Fatalf("decodeBase64(%q) = % x", in, b)
		}
	}
}

func TestRawRequestPreservesBinaryBody(t *testing.T) {
	path := filepath.Join(t.TempDir(), "post.http")
	body := []byte{0, 10, 13, 10, 255}
	if err := os.WriteFile(path, append([]byte("POST / HTTP/1.1\nHost: localhost\nContent-Length: 5\n\n"), body...), 0600); err != nil {
		t.Fatal(err)
	}
	data, _, err := buildRawRequest(path, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(requestBodyBytes(data), body) {
		t.Fatal("body changed during header normalization")
	}
	cfg, err := parseFlags([]string{"--pipeline", "--raw-request", path, "--raw-request", path, "http://localhost"})
	if err != nil || len(cfg.RawRequests) != 2 {
		t.Fatalf("pipeline args: %v", err)
	}
}

func TestBuildRequestPreservesEmptyQuery(t *testing.T) {
	target, u, err := parseTarget("https://example.com/path?")
	if err != nil {
		t.Fatal(err)
	}
	request, _, err := BuildRequest(&Config{}, target, u)
	if err != nil || !bytes.HasPrefix(request, []byte("GET /path? HTTP/1.1\r\n")) {
		t.Fatalf("request=%q err=%v", request, err)
	}
	request, _, err = BuildRequest(&Config{Get: true, Data: []dataArgument{{"data", "a=1"}}}, target, u)
	if err != nil || !bytes.HasPrefix(request, []byte("GET /path?a=1 HTTP/1.1\r\n")) {
		t.Fatalf("appended query=%q err=%v", request, err)
	}
}

func TestIPv6HostHeader(t *testing.T) {
	for url, want := range map[string]string{
		"http://[::1]/":               "[::1]",
		"https://[2001:db8::1]:8443/": "[2001:db8::1]:8443",
	} {
		target, _, err := parseTarget(url)
		if err != nil {
			t.Fatal(err)
		}
		if got := target.hostHeader(); got != want {
			t.Errorf("%s Host = %q, want %q", url, got, want)
		}
	}
}

func TestIPv6HTTP1AtPeer(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.Host)
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	defer server.Close()
	out := filepath.Join(t.TempDir(), "host")
	if code := run([]string{"--http1.1", "-m", "3", "-o", out, server.URL}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	host, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(host) != listener.Addr().String() {
		t.Fatalf("peer saw Host %q, want %q", host, listener.Addr())
	}
}

func TestRawFileAtPeer(t *testing.T) {
	input := []byte("POST /a%2Fb? HTTP/1.1\r\nx-Dup: first\r\nHost: example.test\r\nX-dup:\tsecond \r\nContent-Length: 5\r\n\r\n\x00A\n\rB")
	path := filepath.Join(t.TempDir(), "request.http")
	if err := os.WriteFile(path, input, 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(4 * time.Second))
		got := make([]byte, len(input))
		if _, err = io.ReadFull(conn, got); err == nil && !bytes.Equal(got, input) {
			err = fmt.Errorf("peer saw %q, want %q", got, input)
		}
		if err == nil {
			_, err = io.WriteString(conn, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
		}
		done <- err
	}()
	code := run([]string{"--http1.1", "--raw-request", path, "-m", "3", "http://" + listener.Addr().String()})
	listener.Close()
	if err := <-done; err != nil {
		t.Error(err)
	}
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
}

func BenchmarkMultipartFile8MiB(b *testing.B) {
	path := filepath.Join(b.TempDir(), "payload.bin")
	if err := os.WriteFile(path, make([]byte, 8<<20), 0600); err != nil {
		b.Fatal(err)
	}
	for _, kind := range []string{"@", "<"} {
		b.Run(kind, func(b *testing.B) {
			spec := []string{"payload=" + kind + path}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				body, _, err := buildMultipart(spec)
				if err != nil || len(body) < 8<<20 {
					b.Fatalf("length %d, error %v", len(body), err)
				}
			}
		})
	}
}

func BenchmarkBuildRequestMultipartFile(b *testing.B) {
	target, u, err := parseTarget("http://localhost/")
	if err != nil {
		b.Fatal(err)
	}
	path := filepath.Join(b.TempDir(), "upload")
	const size = 8 << 20
	if err := os.WriteFile(path, make([]byte, size), 0600); err != nil {
		b.Fatal(err)
	}
	cfg := &Config{Forms: []string{"file=@" + path}}
	b.ReportAllocs()
	b.SetBytes(size)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		request, _, err := BuildRequest(cfg, target, u)
		if err != nil || len(request) <= size {
			b.Fatal("multipart request assembly", err)
		}
	}
}

func TestMultipartFileAtServer(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample;v2.bin")
	data := bytes.Repeat([]byte{0, 255, 13, 10, 65}, 50000)
	if err := os.WriteFile(filepath.Join(dir, "sample"), []byte("different file"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, proto := range []string{"--http1.1", "--http2"} {
		t.Run(proto, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || (r.ProtoMajor == 2) != (proto == "--http2") {
					t.Error(r.Method, r.Proto)
				}
				reader, err := r.MultipartReader()
				if err != nil {
					t.Error(err)
					return
				}
				for _, want := range []struct {
					name, file, mime string
					data             []byte
				}{
					{"upload", "sample;v2.bin", "application/octet-stream; revision=2", data},
					{"value", "", "", data},
					{"etiket\"ç", "", "", []byte("birinci\r\nikinci")},
				} {
					part, err := reader.NextPart()
					if err != nil {
						t.Error(err)
						return
					}
					got, err := io.ReadAll(part)
					if err != nil || part.FormName() != want.name || part.FileName() != want.file || part.Header.Get("Content-Type") != want.mime || !bytes.Equal(got, want.data) {
						t.Errorf("unexpected part %q, %d bytes, error %v", part.FormName(), len(got), err)
						return
					}
				}
				if _, err := reader.NextPart(); err != io.EOF {
					t.Errorf("multipart end: %v", err)
				}
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			if code := run([]string{proto, "-k", "-s", "-o", filepath.Join(dir, "result"), "-F", "upload=@" + path + ";type=application/octet-stream; revision=2", "-F", "value=<" + path, "-F", "etiket\"ç=birinci\r\nikinci", srv.URL}); code != 0 {
				t.Fatalf("exit %d", code)
			}
		})
	}
}

func TestUserHeaderWhitespaceOnWire(t *testing.T) {
	const first = "\u00a0value\u2003"
	const second = "\u2002"
	for _, proto := range []string{"--http1.1", "--http2"} {
		t.Run(proto, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (r.ProtoMajor == 2) != (proto == "--http2") {
					t.Errorf("negotiated %s", r.Proto)
				}
				values := r.Header.Values("X-Label")
				if len(values) != 2 || values[0] != first || values[1] != second {
					t.Errorf("received %q, expected %q", values, []string{first, second})
				}
				if r.Header.Get("User-Agent") != "" {
					t.Errorf("unexpected user agent %q", r.Header.Get("User-Agent"))
				}
				w.WriteHeader(204)
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			if code := run([]string{"-s", "-k", proto, "-H", "X-Label: \t" + first + " \t", "-H", "X-Label:" + second, "-H", "User-Agent: \t", "-o", filepath.Join(t.TempDir(), "body"), srv.URL}); code != 0 {
				t.Fatalf("exit %d", code)
			}
		})
	}
}

func TestHTTP2ViewAbsoluteAuthority(t *testing.T) {
	got := toHTTP2View([]string{"GET https://example.test:8443? HTTP/1.1"})
	if len(got) != 2 || got[0] != "GET /? HTTP/2" || got[1] != ":authority: example.test:8443" {
		t.Fatalf("view %q", got)
	}
}

func TestHTTP2ViewConnectAuthority(t *testing.T) {
	got := toHTTP2View([]string{"CONNECT [2001:db8::1]:443 HTTP/1.1", "Host: old.example"})
	if len(got) != 2 || got[0] != "CONNECT [2001:db8::1]:443 HTTP/2" || got[1] != ":authority: [2001:db8::1]:443" {
		t.Fatalf("view %q", got)
	}
}

func TestHTTP2ViewOptionsTargets(t *testing.T) {
	for _, tc := range []struct{ target, path string }{
		{"https://api.example:8443", "*"},
		{"https://api.example:8443/", "/"},
		{"https://api.example:8443?", "/?"},
	} {
		got := toHTTP2View([]string{"OPTIONS " + tc.target + " HTTP/1.1", "Host: old.example"})
		if len(got) != 2 || got[0] != "OPTIONS "+tc.path+" HTTP/2" || got[1] != ":authority: api.example:8443" {
			t.Errorf("target=%s view=%q", tc.target, got)
		}
	}
}

func TestBuildRequestMixedBodyFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "body")
	file := []byte{'A', 13, 10, 0, 255}
	if err := os.WriteFile(path, file, 0600); err != nil {
		t.Fatal(err)
	}
	target, u, err := parseTarget("http://localhost/")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Data: []dataArgument{{"data", "@" + path}, {"data-binary", "@" + path}, {"data-raw", ""}, {"data-hex", "ff"}, {"data-base64", "AA=="}, {"data-urlencode", "x=a b"}},
	}
	request, _, err := BuildRequest(cfg, target, u)
	want := []byte("A\x00\xff&A\r\n\x00\xff&&\xff&\x00&x=a+b")
	if err != nil || !bytes.Equal(requestBodyBytes(request), want) {
		t.Fatalf("body %x, want %x, error %v", requestBodyBytes(request), want, err)
	}
}

func BenchmarkBuildRequestBinaryFile(b *testing.B) {
	target, u, err := parseTarget("http://localhost/")
	if err != nil {
		b.Fatal(err)
	}
	path := filepath.Join(b.TempDir(), "upload")
	const size = 4 << 20
	data := bytes.Repeat([]byte{0, 13, 10, 255}, size/4)
	if err := os.WriteFile(path, data, 0600); err != nil {
		b.Fatal(err)
	}
	cfg := &Config{Data: []dataArgument{{"data-binary", "@" + path}}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		request, _, err := BuildRequest(cfg, target, u)
		if err != nil || !bytes.Equal(requestBodyBytes(request), data) {
			b.Fatal("request body mismatch", err)
		}
	}
}

func TestRawRequestInputLimit(t *testing.T) {
	const wire = "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"
	path := filepath.Join(t.TempDir(), "request")
	if err := os.WriteFile(path, []byte(wire), 0600); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{path, "-"} {
		for _, limit := range []int64{int64(len(wire) - 1), int64(len(wire)), 0} {
			if source == "-" {
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				prev := os.Stdin
				os.Stdin = f
				defer func() { os.Stdin = prev; f.Close() }()
			}
			got, _, err := buildRawRequest(source, limit, false)
			if limit == int64(len(wire)-1) {
				if err == nil || got != nil {
					t.Fatalf("source %s accepted oversized input", source)
				}
			} else if err != nil || string(got) != wire {
				t.Fatalf("source %s limit %d: got %q, error %v", source, limit, got, err)
			}
		}
	}
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer server.Close()
	for _, mode := range [][]string{nil, {"--raw-response"}, {"--pipeline"}, {"--download"}} {
		args := append([]string{"-s", "--raw-request", path, "--max-raw-request-bytes", "1"}, mode...)
		if code := run(append(args, server.URL)); code != exitGenericError {
			t.Errorf("mode %v: exit %d", mode, code)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("server received %d requests", hits.Load())
	}
}

func TestRawRequestStdinStopsAtLimit(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	prev := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = prev }()
	input := bytes.Repeat([]byte("z"), 128)
	if _, err := w.Write(input); err != nil {
		w.Close()
		t.Fatal(err)
	}
	// Keep the writer open: the reader must reject before EOF.
	const limit = 16
	_, _, err = buildRawRequest("-", limit, false)
	w.Close()
	unread, readErr := io.ReadAll(r)
	if err == nil || readErr != nil || !bytes.Equal(unread, input[limit+1:]) {
		t.Fatalf("rejection %v, unread %d, read error %v", err, len(unread), readErr)
	}
}

func TestPipelineByteBudget(t *testing.T) {
	const input = "GET / HTTP/1.1\nHost: localhost\n\n"
	const prepared = "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"
	path := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(path, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	for _, tc := range []struct{ limit, perFile, code, hits int }{
		{len(prepared), len(input), exitGenericError, 0},
		{len(prepared)*2 - 1, len(input), exitGenericError, 0},
		{len(prepared) * 2, len(input) - 1, exitGenericError, 0},
		{len(prepared) * 2, len(input), exitOK, 2},
		{0, 0, exitOK, 2},
	} {
		hits.Store(0)
		code := run([]string{"-s", "--pipeline", "--raw-request", path, "--raw-request", path,
			"--max-pipeline-bytes", fmt.Sprint(tc.limit), "--max-raw-request-bytes", fmt.Sprint(tc.perFile), server.URL})
		if code != tc.code || int(hits.Load()) != tc.hits {
			t.Fatalf("limit %d perFile %d: code %d hits %d", tc.limit, tc.perFile, code, hits.Load())
		}
	}
}

func BenchmarkBuildRawRequestFile(b *testing.B) {
	payload := bytes.Repeat([]byte{0, '\n', '\n', 255}, 1<<20)
	head := fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n", len(payload))
	input := append([]byte(head), payload...)
	path := filepath.Join(b.TempDir(), "upload.http")
	if err := os.WriteFile(path, input, 0600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		request, _, err := buildRawRequest(path, 0, false)
		if err != nil || !bytes.Equal(request, input) {
			b.Fatal("request file mismatch", err)
		}
	}
}

func TestRawRequestFileWireBytes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	payload := bytes.Repeat([]byte{0, '\n', '\n', 255}, 1<<20)
	head := fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\n", ln.Addr(), len(payload))
	want := append([]byte(head), payload...)
	path := filepath.Join(t.TempDir(), "upload.http")
	if err := os.WriteFile(path, want, 0600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			result <- err
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		got := make([]byte, len(want))
		if _, err = io.ReadFull(conn, got); err == nil && !bytes.Equal(got, want) {
			err = fmt.Errorf("server bytes differ from file")
		}
		if err == nil {
			_, err = io.WriteString(conn, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
		}
		result <- err
	}()
	code := run([]string{"-s", "--max-time", "5", "--http1.1", "--raw-request", path, "http://" + ln.Addr().String()})
	ln.Close()
	if err := <-result; err != nil || code != exitOK {
		t.Fatalf("CLI exit %d, listener error %v", code, err)
	}
}

func TestRejectRawNormalization(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	dir := t.TempDir()
	first := filepath.Join(dir, "first")
	if err := os.WriteFile(first, []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, wire := range []string{"GET / HTTP/1.1\nHost: localhost\n\n", "GET / HTTP/1.1\r\nHost: localhost\r\n"} {
		path := filepath.Join(dir, "request")
		if err := os.WriteFile(path, []byte(wire), 0600); err != nil {
			t.Fatal(err)
		}
		for _, mode := range [][]string{nil, {"--pipeline", "--raw-request", first}, {"--raw-response"}, {"--download"}} {
			args := append([]string{"-s", "--reject-raw-normalization"}, mode...)
			code := run(append(args, "--raw-request", path, srv.URL))
			if code != exitGenericError || hits.Load() != 0 {
				t.Fatalf("mode %v exit %d, server received %d requests", mode, code, hits.Load())
			}
		}
	}
}

func TestPipelineRejectRawReserialization(t *testing.T) {
	var rewritten, exact atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/absolute":
			rewritten.Add(1)
		case "/exact":
			exact.Add(1)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	dir := t.TempDir()
	absolutePath, exactPath := filepath.Join(dir, "absolute.http"), filepath.Join(dir, "exact.http")
	if err := os.WriteFile(absolutePath, []byte("GET "+server.URL+"/absolute HTTP/1.1\r\nHost: localhost\r\n\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exactPath, []byte("GET /exact HTTP/1.1\r\nHost: localhost\r\n\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-s", "--pipeline", "--raw-request", absolutePath, "--raw-request", exactPath, server.URL}
	if code := run(append([]string{"--reject-raw-normalization"}, args...)); code != exitGenericError || rewritten.Load() != 0 || exact.Load() != 1 {
		t.Fatalf("strict exit %d, absolute requests %d, exact requests %d", code, rewritten.Load(), exact.Load())
	}
	if code := run(args); code != exitOK || rewritten.Load() != 1 || exact.Load() != 2 {
		t.Fatalf("default exit %d, absolute requests %d, exact requests %d", code, rewritten.Load(), exact.Load())
	}
}

func TestMultipartRejectsInvalidMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("value"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []string{
		"bad\nname=value",
		"bad\rname=<" + path,
		"bad\x00name=@" + path,
		"file=@" + path + "\ninvalid",
		"file=@" + path + ";type=text/plain\ninvalid",
		"file=@" + path + ";type=",
		"file=@" + path + ";type=bad type",
	} {
		body, _, err := buildMultipart([]string{spec})
		if rawerrors.GetErrorType(err) != rawerrors.ErrorTypeValidation || body != nil {
			t.Errorf("invalid form metadata %q returned %v", spec, err)
		}
	}
}

func TestMultipartLocalFailureReport(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer server.Close()
	dir := t.TempDir()
	for _, tc := range []struct{ spec, category string }{
		{"invalid", "validation"},
		{"file=@" + filepath.Join(dir, "missing"), "io"},
		{"text=<" + filepath.Join(dir, "missing"), "io"},
	} {
		body, _, err := buildMultipart([]string{"first=value", tc.spec})
		if err == nil || body != nil || (tc.category == "io" && !errors.Is(err, os.ErrNotExist)) {
			t.Fatalf("body length %d, error %v", len(body), err)
		}
		for _, format := range []string{"json", "xml"} {
			path := filepath.Join(dir, "report."+format)
			code := run([]string{"-s", "--" + format, "-o", path, "-F", "first=value", "-F", tc.spec, server.URL})
			if code != exitGenericError {
				t.Fatalf("exit code %d", code)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var report txReport
			if format == "json" {
				err = json.Unmarshal(data, &report)
			} else {
				err = xml.Unmarshal(data, &report)
			}
			if err != nil || report.Failure == nil || report.Failure.Category != tc.category || report.Failure.ExitCode != code || report.Success || report.Response != nil {
				t.Fatalf("%s report: %+v, %v", format, report, err)
			}
		}
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("received %d requests", n)
	}
}

func TestTargetPortBounds(t *testing.T) {
	for _, target := range []string{
		"http://:443/", "http://localhost:0/", "https://localhost:65536/",
		"http://localhost:4294967296/", "https://[::1]:18446744073709551616/",
	} {
		if parsed, _, err := parseTarget(target); err == nil {
			t.Errorf("accepted %q with host %q and port %d", target, parsed.host, parsed.port)
		}
	}
	if code := run([]string{"-s", "https://[::1]:18446744073709551616/"}); code != exitURLError {
		t.Fatalf("invalid target exit code %d", code)
	}
	for target, port := range map[string]int{
		"http://localhost:1/": 1, "https://[::1]:65535/": 65535,
		"http://localhost/": 80, "https://[::1]/": 443,
	} {
		parsed, _, err := parseTarget(target)
		if err != nil || parsed.port != port {
			t.Errorf("parse %q: %+v, %v", target, parsed, err)
		}
	}
}

func TestExplicitEmptyBodyAtOrigin(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	const form = "application/x-www-form-urlencoded"
	for _, proto := range []string{"--http1.1", "--http2"} {
		t.Run(proto, func(t *testing.T) {
			type observation struct{ method, path, contentType, length, body string }
			observed := make(chan observation, 1)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (r.ProtoMajor == 2) != (proto == "--http2") {
					t.Errorf("negotiated %s", r.Proto)
				}
				b, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				observed <- observation{r.Method, r.URL.RequestURI(), r.Header.Get("Content-Type"), r.Header.Get("Content-Length"), string(b)}
				w.WriteHeader(http.StatusNoContent)
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			for _, tc := range []struct {
				name string
				args []string
				want observation
			}{
				{"absent", nil, observation{"GET", "/?q=1", "", "", ""}},
				{"literal", []string{"-d", ""}, observation{"POST", "/?q=1", form, "0", ""}},
				{"file", []string{"--data-binary", "@" + empty}, observation{"POST", "/?q=1", form, "0", ""}},
				{"explicit-method", []string{"-X", "PUT", "--data-raw", "", "-H", "Content-Type: application/octet-stream"}, observation{"PUT", "/?q=1", "application/octet-stream", "0", ""}},
				{"suppressed", []string{"--data-base64", "", "--no-content-length", "-H", "Content-Type:"}, observation{"POST", "/?q=1", "", "", ""}},
				{"query", []string{"-G", "-d", ""}, observation{"GET", "/?q=1", "", "", ""}},
				{"field", []string{"-d", "field="}, observation{"POST", "/?q=1", form, "6", "field="}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					args := []string{"-s", "-k", proto, "-o", filepath.Join(dir, "output")}
					args = append(args, tc.args...)
					if code := run(append(args, srv.URL+"/?q=1")); code != 0 {
						t.Fatalf("exit %d", code)
					}
					if got := <-observed; got != tc.want {
						t.Fatalf("origin received %+v, want %+v", got, tc.want)
					}
				})
			}
		})
	}
}

func TestMixedDataOrderAtOrigin(t *testing.T) {
	const want = "key=raw&key=a+b&key=hex&&key=bin&key=b64&key=last"
	for _, protocol := range []string{"--http1.1", "--http2"} {
		t.Run(protocol, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (r.ProtoMajor == 2) != (protocol == "--http2") {
					t.Errorf("unexpected protocol %s", r.Proto)
				}
				payload, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if r.URL.Path == "/query" {
					if r.Method != "GET" || r.URL.RawQuery != "first=1&"+want || len(payload) != 0 {
						t.Errorf("GET query %q body %q", r.URL.RawQuery, payload)
					}
				} else if r.Method != "POST" || string(payload) != want || r.URL.RawQuery != "first=1" {
					t.Errorf("%s query %q body %q", r.Method, r.URL.RawQuery, payload)
				}
				w.WriteHeader(204)
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			for _, get := range []bool{false, true} {
				args := []string{"-s", "-k", protocol, "--data-raw=key=raw", "--data-urlencode", "key=a b", "--data-hex", "6b65793d686578", "-d", "", "--data-binary", "key=bin", "--data-base64", "a2V5PWI2NA==", "-dkey=last"}
				path := "/post"
				if get {
					path = "/query"
					args = append(args, "-G")
				}
				if code := run(append(args, server.URL+path+"?first=1")); code != 0 {
					t.Fatal(code)
				}
			}
		})
	}
}
