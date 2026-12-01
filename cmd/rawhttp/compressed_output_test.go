package main

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	raw "github.com/WhileEndless/go-rawhttp"
)

func TestCompressedFileOutput(t *testing.T) {
	data := bytes.Repeat([]byte{0, 255, 'x', 13, 10}, 12000)
	var gz, stack, def bytes.Buffer
	g := gzip.NewWriter(&gz)
	g.Write(data)
	g.Close()
	z := zlib.NewWriter(&stack)
	z.Write(gz.Bytes())
	z.Close()
	f, _ := flate.NewWriter(&def, flate.DefaultCompression)
	f.Write(data)
	f.Close()
	var outer bytes.Buffer
	outerGzip := gzip.NewWriter(&outer)
	outerGzip.Write(stack.Bytes())
	outerGzip.Close()
	badChecksum := bytes.Clone(outer.Bytes())
	badChecksum[len(badChecksum)-8] ^= 1
	for _, tc := range []struct {
		name    string
		enc     []string
		wire    []byte
		ok, raw bool
	}{
		{"gzip", []string{"gzip"}, gz.Bytes(), true, false},
		{"stack", []string{"gzip, deflate"}, stack.Bytes(), true, false},
		{"repeated fields", []string{"gzip", "deflate"}, stack.Bytes(), true, false},
		{"outer checksum", []string{"gzip, deflate, gzip"}, badChecksum, false, false},

		{"raw deflate", []string{"deflate"}, def.Bytes(), true, false},
		{"bad gzip header", []string{"gzip"}, []byte("broken"), false, false},
		{"short gzip footer", []string{"gzip"}, gz.Bytes()[:gz.Len()-1], false, false},
		{"no compressed", []string{"gzip"}, []byte("broken"), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, enc := range tc.enc {
					w.Header().Add("Content-Encoding", enc)
				}
				w.Write(tc.wire)
			}))
			defer srv.Close()
			out := filepath.Join(t.TempDir(), "body")
			args := []string{"-s", "-o", out}
			if tc.raw {
				args = append(args, "--no-compressed")
			}
			code := run(append(args, srv.URL))
			if (code == 0) != tc.ok {
				t.Fatalf("exit %d", code)
			}
			if tc.ok {
				got, err := os.ReadFile(out)
				want := data
				if tc.raw {
					want = tc.wire
				}
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("got %d bytes, want %d, error %v", len(got), len(want), err)
				}
			}
		})
	}
}

func TestOutputFlushError(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("requires /dev/full")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("small")) }))
	defer server.Close()
	for _, args := range [][]string{{"-o", "/dev/full"}, {"--json", "-o", "/dev/full"}, {"--xml", "-o", "/dev/full"}, {"--html", "/dev/full"}} {
		if code := run(append(append([]string{"-s"}, args...), server.URL)); code != exitGenericError {
			t.Errorf("%v returned %d", args, code)
		}
	}
}

func TestExpandedRenderLimit(t *testing.T) {
	const limit = 1024
	for _, size := range []int{limit, limit + 1, 1 << 17} {
		data := bytes.Repeat([]byte("a"), size)
		var encoded bytes.Buffer
		gz := gzip.NewWriter(&encoded)
		gz.Write(data)
		gz.Close()
		buf := raw.NewBuffer(16)
		defer buf.Close()
		buf.Write(encoded.Bytes())
		resp := &raw.Response{Body: buf, BodyBytes: buf.Size(), Headers: map[string][]string{"Content-Encoding": {"gzip"}, "Content-Type": {"text/plain"}}}
		cfg := &Config{MaxRenderSize: limit, Compressed: true, Silent: true}
		var out bytes.Buffer
		if err := renderBody(cfg, resp, &out, false, false, true); err != nil {
			t.Fatal(err)
		}
		want := data
		if size == limit {
			want = append(bytes.Clone(data), '\n')
		}
		if !bytes.Equal(out.Bytes(), want) {
			t.Errorf("expanded %d: printed %d bytes", size, out.Len())
		}
		response := buildRespReport(resp, limit, true)
		if response.ReceivedBodyBytes != int64(encoded.Len()) {
			t.Fatalf("received %d, expected %d", response.ReceivedBodyBytes, encoded.Len())
		}
		report := response.Body
		if size == limit && report.Size != int64(size) {
			t.Fatalf("decoded size %d, expected %d", report.Size, size)
		}
		html := buildHTMLResponse(resp, limit, "", true)
		if size > limit && (report.Encoding != "omitted" || report.Data != "" || !html.HasBody || html.Raw != "" || !strings.Contains(string(html.Body), "max-render-size")) {
			t.Errorf("expanded %d: report encoding %s, HTML copy length %d", size, report.Encoding, len(html.Raw))
		}
	}
}

func TestIncludePreservesResponseHead(t *testing.T) {
	for _, ending := range []string{"\r\n", "\n"} {
		t.Run(map[string]string{"\r\n": "CRLF", "\n": "LF"}[ending], func(t *testing.T) {
			body := "x\x00\xff"
			head := strings.Join([]string{"HTTP/1.1 200 OK", "x-Long: " + strings.Repeat("z", 60<<10), "X-Mixed:\tfirst", "X-Mixed:  second", "Content-Length: 3", "", ""}, ending)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, buf, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				_, err = buf.WriteString("HTTP/1.1 103 Early Hints" + ending + "X-Hint: early" + ending + ending + head + body)
				if err == nil {
					err = buf.Flush()
				}
				if err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			path := filepath.Join(t.TempDir(), "result.http")
			if code := run([]string{"-s", "-i", "-o", path, server.URL}); code != 0 {
				t.Fatalf("exit code %d", code)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, []byte(head+body)) {
				t.Fatalf("got %d bytes, expected %d; prefix %q", len(got), len(head+body), got[:min(len(got), 24)])
			}
		})
	}
}

func TestReportStoredBodyLimit(t *testing.T) {
	data := bytes.Repeat([]byte("server data"), 4000)
	var encoded bytes.Buffer
	gz := gzip.NewWriter(&encoded)
	gz.Write(data)
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	store := raw.NewBuffer(8)
	defer store.Close()
	if _, err := store.Write(encoded.Bytes()); err != nil {
		t.Fatal(err)
	}
	resp := &raw.Response{Body: store, BodyBytes: store.Size(), Headers: map[string][]string{"Content-Encoding": {"gzip"}}}
	for _, partial := range []bool{false, true} {
		resp.Incomplete = partial
		cfg := &Config{Compressed: true, NoCompressed: !partial, MaxRenderSize: store.Size()}
		rep := buildReport(cfg, &result{resp: resp}, nil)
		body := rep.Response.Body
		got, err := base64.StdEncoding.DecodeString(body.Data)
		if err != nil || !bytes.Equal(got, encoded.Bytes()) || body.Representation != "received" {
			t.Fatalf("partial=%v: %+v", partial, body)
		}
		cfg.MaxRenderSize--
		body = buildReport(cfg, &result{resp: resp}, nil).Response.Body
		if body.Encoding != "omitted" || body.Data != "" || body.Size != store.Size() {
			t.Fatalf("over-limit body %+v", body)
		}
	}
}

func TestReportCorruptGzipFooter(t *testing.T) {
	var encoded bytes.Buffer
	gz := gzip.NewWriter(&encoded)
	if _, err := gz.Write([]byte("complete HTTP message")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	encoded.Bytes()[encoded.Len()-8] ^= 1
	store := raw.NewBuffer(8)
	defer store.Close()
	if _, err := store.Write(encoded.Bytes()); err != nil {
		t.Fatal(err)
	}
	resp := &raw.Response{Body: store, BodyBytes: store.Size(), Headers: map[string][]string{"Content-Encoding": {"gzip"}}}
	body := captureResponseBody(resp, 1024, true)
	got, err := base64.StdEncoding.DecodeString(body.Data)
	if err != nil || body.Note != "content decoding failed" || body.Representation != "received" || !bytes.Equal(got, encoded.Bytes()) {
		t.Fatalf("invalid fallback: %+v", body)
	}
}

func TestWriteOutFlushFailure(t *testing.T) {
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Skip("requires /dev/full")
	}
	defer full.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	previous := os.Stdout
	os.Stdout = full
	defer func() { os.Stdout = previous }()
	for _, format := range []string{"%{http_code}", strings.Repeat("x", 8192)} {
		if code := run([]string{"-s", "-o", os.DevNull, "-w", format, server.URL}); code != exitGenericError {
			t.Errorf("format length %d: exit %d", len(format), code)
		}
	}
}

func TestPrintBinaryTerminalBytes(t *testing.T) {
	data := []byte{0, 255, 13}
	buf := raw.NewBuffer(1)
	defer buf.Close()
	if _, err := buf.Write(data); err != nil {
		t.Fatal(err)
	}
	resp := &raw.Response{Body: buf, BodyBytes: buf.Size(), Headers: map[string][]string{"Content-Type": {"application/octet-stream; charset=windows-1252"}}}
	var out bytes.Buffer
	if err := renderBody(&Config{PrintBinary: true}, resp, &out, false, true, true); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), data) {
		t.Fatalf("got %x, want %x", out.Bytes(), data)
	}
}

func TestHTMLNoCompressed(t *testing.T) {
	const original = "decoded-marker-571"
	var wire bytes.Buffer
	gz := gzip.NewWriter(&wire)
	io.WriteString(gz, original)
	gz.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "text/plain")
		w.Write(wire.Bytes())
	}))
	defer server.Close()
	for _, decode := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "report.html")
		args := []string{"-s", "--html", path}
		if !decode {
			args = append(args, "--no-compressed")
		}
		if code := run(append(args, server.URL)); code != exitOK {
			t.Fatalf("exit %d", code)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte(original)) != decode || (!decode && !bytes.Contains(data, []byte(fmt.Sprintf("%d encoded bytes", wire.Len())))) {
			t.Fatalf("decode=%t marker=%t", decode, bytes.Contains(data, []byte(original)))
		}
	}
}

func TestHTMLEncodedSummaryWithoutBodyRead(t *testing.T) {
	buf := raw.NewBuffer(1)
	if _, err := buf.Write([]byte("example")); err != nil {
		t.Fatal(err)
	}
	resp := &raw.Response{Body: buf, BodyBytes: buf.Size(), Headers: map[string][]string{"Content-Encoding": {"gzip"}}}
	if err := buf.Close(); err != nil {
		t.Fatal(err)
	}
	for _, incomplete := range []bool{false, true} {
		resp.Incomplete = incomplete
		msg := buildHTMLResponse(resp, 1024, "", incomplete)
		if !msg.HasBody || string(msg.Body) != "[7 encoded bytes]" || msg.Raw != "" {
			t.Fatalf("incomplete %t: %+v", incomplete, msg)
		}
	}
}

func TestOutputAndReportAfterShortSpill(t *testing.T) {
	for _, encoding := range []string{"", "gzip"} {
		t.Run("encoding="+encoding, func(t *testing.T) {
			buf := raw.NewBuffer(1)
			defer buf.Close()
			wire := []byte{0x1f, 0x8b, 8, 0, 0, 0}
			if _, err := buf.Write(wire); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(buf.Path(), 3); err != nil {
				t.Fatal(err)
			}
			resp := &raw.Response{Body: buf, BodyBytes: buf.Size(), Headers: map[string][]string{"Content-Encoding": {encoding}}}
			cfg := &Config{OutputFile: filepath.Join(t.TempDir(), "body")}
			err := writeOutput(cfg, resp)
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("output error: %v", err)
			}
			got, err := os.ReadFile(cfg.OutputFile)
			if err != nil || !bytes.Equal(got, wire[:3]) {
				t.Fatalf("file %x, error %v", got, err)
			}
			report := captureResponseBody(resp, 16, true)
			data, err := base64.StdEncoding.DecodeString(report.Data)
			if err != nil || !bytes.Equal(data, wire[:3]) || report.Size != 3 || report.Note == "" || report.Representation != "received" {
				t.Fatalf("report body %+v, error %v", report, err)
			}
		})
	}
}

func TestHeadOutputPreservesCaptureBytes(t *testing.T) {
	const head = "HTTP/1.1 200 OK\r\nX-Note: a\x1b\x9b\u009bb\r\n\r\n"
	store := raw.NewBuffer(1)
	defer store.Close()
	if _, err := store.Write([]byte(head)); err != nil {
		t.Fatal(err)
	}
	for _, terminal := range []bool{false, true} {
		var out bytes.Buffer
		if err := writeHeadBlock(&out, &raw.Response{Raw: store}, false, terminal); err != nil {
			t.Fatal(err)
		}
		want := head
		if terminal {
			want = "HTTP/1.1 200 OK\r\nX-Note: a�b\r\n\r\n"
		}
		if out.String() != want {
			t.Errorf("terminal=%v: got %q, want %q", terminal, out.String(), want)
		}
	}
}
