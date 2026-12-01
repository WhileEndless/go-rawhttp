package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func TestFailureReport(t *testing.T) {
	cause := errors.Join(raw.ErrIncomplete, rawerrors.NewProxyError("https", "localhost:443", "connect", context.DeadlineExceeded), context.Canceled)
	report := buildReport(&Config{}, nil, cause)
	for _, format := range []string{"json", "xml"} {
		t.Run(format, func(t *testing.T) {
			marshal, unmarshal := json.Marshal, json.Unmarshal
			if format == "xml" {
				marshal, unmarshal = xml.Marshal, xml.Unmarshal
			}
			data, err := marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			var decoded txReport
			if err := unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			f := decoded.Failure
			if decoded.Success || f == nil || f.Category != "proxy" || f.ExitCode != 28 || !f.Timeout || !f.Incomplete || !f.Canceled || f.Detail != cause.Error() {
				t.Fatalf("unexpected report %s", data)
			}
		})
	}
}

func TestReportBinaryFailureDetail(t *testing.T) {
	for _, detail := range []string{"read failed", "disk: \xff\x00", "write: \uffff"} {
		rep := buildReport(&Config{}, nil, errors.New(detail))
		for _, format := range []string{"json", "xml"} {
			encode, decode := json.Marshal, json.Unmarshal
			if format == "xml" {
				encode, decode = xml.Marshal, xml.Unmarshal
			}
			data, err := encode(rep)
			if err != nil {
				t.Fatal(err)
			}
			var stored struct {
				Failure struct {
					Detail   string `json:"detail" xml:"detail"`
					Original string `json:"detailBase64" xml:"detailBase64"`
				} `json:"failure" xml:"failure"`
			}
			if err := decode(data, &stored); err != nil {
				t.Fatal(err)
			}
			if detail == "read failed" {
				if stored.Failure.Detail != detail || stored.Failure.Original != "" {
					t.Fatalf("%s ordinary detail changed: %s", format, data)
				}
				continue
			}
			got, err := base64.StdEncoding.DecodeString(stored.Failure.Original)
			if err != nil || string(got) != detail {
				t.Fatalf("%s recovered %x, expected %x, error %v", format, got, detail, err)
			}
		}
	}
}

func TestReportHTTPStatusWithFail(t *testing.T) {
	res := &result{resp: &raw.Response{StatusCode: 404}}
	for _, fail := range []bool{true, false} {
		rep := buildReport(&Config{Fail: fail}, res, nil)
		want := exitOK
		if fail {
			want = exitHTTPError
		}
		if rep.Success == fail || rep.ExitCode != want || rep.Failure != nil || rep.Response.StatusCode != 404 {
			t.Fatalf("fail=%t report=%+v", fail, rep)
		}
	}
}

func TestReportControlBytesRoundTrip(t *testing.T) {
	for _, payload := range []string{"a\x01b", "a\v\fb", "a\ufffeb", "a\uffffb", "a\r\n\tb"} {
		body := captureBody([]byte(payload), 100)
		wire, err := xml.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		var stored txBody
		if err := xml.Unmarshal(wire, &stored); err != nil {
			t.Fatal(err)
		}
		data := []byte(stored.Data)
		if stored.Encoding == "base64" {
			data, err = base64.StdEncoding.DecodeString(stored.Data)
			if err != nil {
				t.Fatal(err)
			}
		}
		if string(data) != payload {
			t.Errorf("input %x, recovered %x", payload, data)
		}
	}
}

func TestUntrustedTLSReport(t *testing.T) {
	srv := httptest.NewUnstartedServer(nil)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	for _, proto := range []string{"--http1.1", "--http2"} {
		for _, reason := range []string{"unknown_authority", "hostname_mismatch"} {
			for _, format := range []string{"json", "xml"} {
				t.Run(proto+"/"+reason+"/"+format, func(t *testing.T) {
					path := filepath.Join(t.TempDir(), "failure."+format)
					args := []string{"-s", proto, "--" + format, "-o", path}
					target := srv.URL
					if reason == "hostname_mismatch" {
						target = strings.Replace(srv.URL, "127.0.0.1", "mismatch.invalid", 1)
						args = append(args, "--cacert", ca, "--connect-ip", "127.0.0.1")
					}
					if code := run(append(args, target)); code != exitTLSError {
						t.Fatalf("exit %d", code)
					}
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					unmarshal := json.Unmarshal
					if format == "xml" {
						unmarshal = xml.Unmarshal
					}
					var report txReport
					if err := unmarshal(data, &report); err != nil {
						t.Fatal(err)
					}
					if report.Success || report.ExitCode != exitTLSError || report.Failure == nil || report.Failure.ExitCode != exitTLSError || report.Failure.Category != "tls" || report.Failure.TLSVerification != reason {
						t.Fatalf("report %s", data)
					}
				})
			}
		}
	}
}

func TestTLSVerificationReason(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&tls.CertificateVerificationError{Err: x509.CertificateInvalidError{Cert: &x509.Certificate{}, Reason: x509.Expired}}, "outside_validity_period"},
		{&tls.CertificateVerificationError{Err: errors.New("certificate policy failure")}, "verification_failed"},
		{errors.New("connection closed"), ""},
	} {
		if got := describeFailure(tc.err).TLSVerification; got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestHTTP2DialFailureReport(t *testing.T) {
	previous := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("fixture resolver unavailable")
	}}
	defer func() { net.DefaultResolver = previous }()
	srv := httptest.NewServer(nil)
	srv.Close()
	for _, tc := range []struct {
		category, target string
		code             int
	}{
		{"dns", "https://resolver-fixture.test./", exitCouldntResolve},
		{"connection", srv.URL, exitCouldntConnect},
	} {
		t.Run(tc.category, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "report.json")
			if code := run([]string{"-s", "--http2", "--json", "-o", path, tc.target}); code != tc.code {
				t.Fatalf("exit %d, want %d", code, tc.code)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var report txReport
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatal(err)
			}
			if report.Success || report.ExitCode != tc.code || report.Failure == nil || report.Failure.Category != tc.category || report.Failure.ExitCode != tc.code {
				t.Fatalf("unexpected report %s", data)
			}
		})
	}
}

func TestReportDestinationFailurePreservesTLSFailure(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	for _, format := range []string{"--json", "--xml", "--html"} {
		t.Run(format, func(t *testing.T) {
			dir := t.TempDir()
			logPath := filepath.Join(dir, "stderr")
			log, err := os.Create(logPath)
			if err != nil {
				t.Fatal(err)
			}
			previous := os.Stderr
			os.Stderr = log
			defer func() { os.Stderr = previous; log.Close() }()
			output := filepath.Join(dir, "absent", "report")
			args := []string{"-s", format}
			if format != "--html" {
				args = append(args, "-o")
			}
			code := run(append(args, output, server.URL))
			data, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if code != exitGenericError || !strings.Contains(string(data), output) || !strings.Contains(string(data), "[tls]") || !strings.Contains(string(data), "exit 60") {
				t.Fatalf("exit %d, stderr %q", code, data)
			}
		})
	}
}

func TestReportHTTP2ResetCode(t *testing.T) {
	for _, code := range []http2.ErrCode{http2.ErrCodeNo, http2.ErrCodeInternal, 0xffffffff} {
		err := rawerrors.NewProtocolError("stream reset", http2.StreamError{StreamID: 3, Code: code})
		report := buildReport(&Config{}, nil, err)
		for _, format := range []string{"json", "xml"} {
			marshal, unmarshal := json.Marshal, json.Unmarshal
			if format == "xml" {
				marshal, unmarshal = xml.Marshal, xml.Unmarshal
			}
			data, err := marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			var decoded txReport
			if err := unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			f := decoded.Failure
			if f == nil || f.HTTP2StreamID != 3 || f.HTTP2ErrorCode == nil || *f.HTTP2ErrorCode != uint32(code) {
				t.Fatalf("%s code %d: %s", format, code, data)
			}
		}
	}
}

func TestReportHTTP2GoAway(t *testing.T) {
	for _, format := range []string{"json", "xml"} {
		marshal, unmarshal := json.Marshal, json.Unmarshal
		if format == "xml" {
			marshal, unmarshal = xml.Marshal, xml.Unmarshal
		}
		report := buildReport(&Config{}, nil, http2.GoAwayError{LastStreamID: 0, ErrCode: http2.ErrCodeNo})
		data, err := marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		var decoded txReport
		if err := unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		f := decoded.Failure
		if f == nil || f.HTTP2LastStreamID == nil || *f.HTTP2LastStreamID != 0 || f.HTTP2ErrorCode == nil || *f.HTTP2ErrorCode != 0 {
			t.Fatalf("%s lost zero GOAWAY fields: %s", format, data)
		}
	}
}

func TestInvalidCAReport(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "invalid-ca.pem")
	if err := os.WriteFile(ca, []byte("invalid root"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--http1.1", "--http2"} {
		t.Run(flag, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "result.json")
			code := run([]string{"-s", flag, "--cacert", ca, "--json", "-o", file, server.URL})
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var rep txReport
			if err := json.Unmarshal(data, &rep); err != nil {
				t.Fatal(err)
			}
			if code != exitTLSError || rep.ExitCode != code || rep.Success || rep.Failure == nil || rep.Failure.Category != "tls" || !strings.Contains(rep.Failure.Detail, "index 0") {
				t.Fatalf("exit %d, report %s", code, data)
			}
		})
	}
}

func TestMissingCAFileReport(t *testing.T) {
	dir := t.TempDir()
	ca := filepath.Join(dir, "missing.pem")
	target, _, err := parseTarget("https://127.0.0.1:1/")
	if err != nil {
		t.Fatal(err)
	}
	_, err = BuildOptions(&Config{CACert: ca}, target)
	if !errors.Is(err, os.ErrNotExist) || raw.GetErrorType(err) != "io" {
		t.Fatalf("CA file error: %v", err)
	}
	path := filepath.Join(dir, "report.json")
	code := run([]string{"--json", "-s", "-o", path, "--cacert", ca, "https://127.0.0.1:1/"})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var report txReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if code != exitGenericError || report.Failure == nil || report.Failure.Category != "io" || report.Response != nil {
		t.Fatalf("exit %d, report %+v", code, report)
	}
}

func TestCLICaptureMismatchedBody(t *testing.T) {
	const payload = "a\x00\xffb"
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, err := buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 1\r\nContent-Encoding: gzip\r\nConnection: close\r\n\r\n" + payload); err != nil {
			t.Error(err)
			return
		}
		if err := buf.Flush(); err != nil {
			t.Error(err)
		}
	}))
	srv.EnableHTTP2 = true
	srv.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){
		"h2": func(_ *http.Server, conn *tls.Conn, _ http.Handler) {
			defer conn.Close()
			if err := serveMismatchedCLIHTTP2(conn, payload); err != nil {
				t.Error(err)
			}
		},
	}
	srv.StartTLS()
	defer srv.Close()
	for _, proto := range []string{"--http1.1", "--http2-prior-knowledge"} {
		for _, format := range []string{"body", "json", "xml"} {
			t.Run(proto+"/"+format, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "output")
				args := []string{"-s", "-k", "-m", "3", proto, "--capture-mismatched-body", "--compressed", "--body-mem-limit", "1", "-o", path}
				if format != "body" {
					args = append(args, "--"+format)
				}
				code := run(append(args, srv.URL))
				if code != exitGenericError {
					t.Fatalf("exit=%d", code)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if format == "body" {
					if string(data) != payload {
						t.Fatalf("saved body=%q", data)
					}
					return
				}
				var report txReport
				unmarshal := json.Unmarshal
				if format == "xml" {
					unmarshal = xml.Unmarshal
				}
				if err := unmarshal(data, &report); err != nil {
					t.Fatal(err)
				}
				if report.ExitCode != code || report.Success || report.Response == nil || report.Failure == nil ||
					!report.Failure.Incomplete || !report.Failure.ResponseContentLength || report.Failure.Category != "protocol" {
					t.Fatalf("report=%s", data)
				}
				body := report.Response.Body
				got, err := base64.StdEncoding.DecodeString(body.Data)
				if err != nil || string(got) != payload || body.Encoding != "base64" || body.Representation != "received" ||
					report.Response.ReceivedBodyBytes != int64(len(payload)) {
					t.Fatalf("body=%+v, bytes=%q, error=%v", body, got, err)
				}
			})
		}
	}
}

func serveMismatchedCLIHTTP2(conn net.Conn, payload string) error {
	if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		return err
	}
	if _, err := io.CopyN(io.Discard, conn, int64(len(http2.ClientPreface))); err != nil {
		return err
	}
	fr := http2.NewFramer(conn, conn)
	if err := fr.WriteSettings(); err != nil {
		return err
	}
	for {
		frame, err := fr.ReadFrame()
		if err != nil {
			return err
		}
		head, ok := frame.(*http2.HeadersFrame)
		if !ok {
			continue
		}
		var block bytes.Buffer
		encoder := hpack.NewEncoder(&block)
		encoder.WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
		encoder.WriteField(hpack.HeaderField{Name: "content-length", Value: "1"})
		encoder.WriteField(hpack.HeaderField{Name: "content-encoding", Value: "gzip"})
		if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: head.StreamID, EndHeaders: true, BlockFragment: block.Bytes()}); err != nil {
			return err
		}
		if err := fr.WriteData(head.StreamID, true, []byte(payload)); err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, conn)
		return err
	}
}

func TestReportInterruptedCompressedHTTP2(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write(bytes.Repeat([]byte("partial response"), 8192)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	prefix := compressed.Bytes()[:compressed.Len()-5]
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(compressed.Len()))
		w.Write(prefix)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	for _, format := range []string{"json", "xml"} {
		t.Run(format, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "report")
			code := run([]string{"-s", "-k", "--http2", "--" + format, "-o", path, srv.URL})
			if code == 0 {
				t.Fatal("interrupted transfer succeeded")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var rep txReport
			unmarshal := json.Unmarshal
			if format == "xml" {
				unmarshal = xml.Unmarshal
			}
			if err := unmarshal(data, &rep); err != nil {
				t.Fatal(err)
			}
			if rep.Failure == nil || !rep.Failure.Incomplete || rep.Failure.HTTP2ErrorCode == nil || *rep.Failure.HTTP2ErrorCode != uint32(http2.ErrCodeInternal) || rep.Response == nil {
				t.Fatalf("missing partial response or reset: %s", data)
			}
			b := rep.Response.Body
			got, err := base64.StdEncoding.DecodeString(b.Data)
			if err != nil || rep.Response.ReceivedBodyBytes != int64(len(prefix)) || b.Representation != "received" || b.Encoding != "base64" || b.Size != int64(len(prefix)) || !bytes.Equal(got, prefix) {
				t.Fatalf("saved %d bytes, encoding %q note %q", len(got), b.Encoding, b.Note)
			}
		})
	}
}

func TestPipelineReportOutputFailure(t *testing.T) {
	dir := t.TempDir()
	valid, invalid := filepath.Join(dir, "valid"), filepath.Join(dir, "invalid")
	for path, data := range map[string]string{valid: "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n", invalid: "invalid\r\n\r\n"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	readOnly, err := os.Open(valid)
	if err != nil {
		t.Fatal(err)
	}
	defer readOnly.Close()
	logPath := filepath.Join(dir, "stderr")
	log, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	stdout, stderr := os.Stdout, os.Stderr
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	os.Stdout, os.Stderr = readOnly, log
	code := run([]string{"-s", "--pipeline", "--raw-request", invalid, "--raw-request", valid, srv.URL})
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if code != exitGenericError || len(lines) != 3 || !strings.Contains(lines[0], "pipeline report output") {
		t.Fatalf("exit %d stderr %q", code, data)
	}
	for i, line := range lines[1:] {
		var row struct {
			Index, Status int
			Failure       *txFailure
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil || row.Index != i {
			t.Fatalf("row %d: %s (%v)", i, line, err)
		}
		if i == 0 && (row.Failure == nil || row.Failure.Category != "validation" || row.Failure.OutcomeUnknown) || i == 1 && (row.Failure != nil || row.Status != 204) {
			t.Fatalf("row %d: %s", i, line)
		}
	}
}

func TestPipelineReportUncertainDelivery(t *testing.T) {
	const prefix = "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nxy"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if r.URL.Path == "/partial" {
			if _, err := buf.WriteString(prefix); err != nil {
				t.Error(err)
				return
			}
			if err := buf.Flush(); err != nil {
				t.Error(err)
			}
		}
	}))
	defer srv.Close()
	for _, path := range []string{"/no-reply", "/partial"} {
		t.Run(path[1:], func(t *testing.T) {
			dir := t.TempDir()
			reqPath := filepath.Join(dir, "req")
			if err := os.WriteFile(reqPath, []byte("POST "+path+" HTTP/1.1\r\nHost: localhost\r\nContent-Length: 0\r\n\r\n"), 0600); err != nil {
				t.Fatal(err)
			}
			f, err := os.Create(filepath.Join(dir, "report"))
			if err != nil {
				t.Fatal(err)
			}
			prev := os.Stdout
			os.Stdout = f
			defer func() { os.Stdout = prev; f.Close() }()
			code := run([]string{"-s", "--pipeline", "--raw-request", reqPath, "--output-dir", dir, srv.URL})
			data, err := os.ReadFile(f.Name())
			if err != nil {
				t.Fatal(err)
			}
			var row struct {
				Bytes   int64
				Failure struct{ OutcomeUnknown, Incomplete bool }
			}
			if err := json.Unmarshal(data, &row); err != nil {
				t.Fatal(err)
			}
			partial := path == "/partial"
			if code == 0 || !row.Failure.OutcomeUnknown || row.Failure.Incomplete != partial {
				t.Fatalf("exit %d report %s", code, data)
			}
			if partial {
				got, err := os.ReadFile(filepath.Join(dir, "000000.http"))
				if err != nil || string(got) != prefix || row.Bytes != int64(len(prefix)) {
					t.Fatalf("saved %q count %d err %v", got, row.Bytes, err)
				}
			}
		})
	}
}

func TestReportPeerGoAwayDiagnostic(t *testing.T) {
	debug := []byte{0, 0xff, '<', '&', '\r', '\n', 0x80}
	for _, format := range []string{"json", "xml"} {
		for _, reset := range []bool{false, true} {
			t.Run(format+"/reset="+strconv.FormatBool(reset), func(t *testing.T) {
				last := uint32(0)
				if reset {
					last = 1
				}
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				done := make(chan error, 1)
				go func() {
					serve := func() error {
						conn, err := listener.Accept()
						if err != nil {
							return err
						}
						defer conn.Close()
						conn.SetDeadline(time.Now().Add(5 * time.Second))
						preface := make([]byte, len(http2.ClientPreface))
						if _, err := io.ReadFull(conn, preface); err != nil {
							return err
						}
						if string(preface) != http2.ClientPreface {
							return errors.New("missing h2 preface")
						}
						fr := http2.NewFramer(conn, conn)
						if err := fr.WriteSettings(); err != nil {
							return err
						}
						for {
							f, err := fr.ReadFrame()
							if err != nil {
								return err
							}
							if _, ok := f.(*http2.HeadersFrame); ok {
								break
							}
						}
						if err := fr.WriteGoAway(last, http2.ErrCodeEnhanceYourCalm, debug); err != nil {
							return err
						}
						if reset {
							return fr.WriteRSTStream(1, http2.ErrCodeCancel)
						}
						return nil
					}
					done <- serve()
				}()
				path := filepath.Join(t.TempDir(), "report")
				code := run([]string{"-s", "-m", "3", "--http2-prior-knowledge", "-X", "POST", "--" + format, "-o", path, "http://" + listener.Addr().String()})
				listener.Close()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var rep struct {
					Request txRequest `json:"request" xml:"request"`
					Failure struct {
						GoAwayCode *uint32 `json:"http2GoAwayErrorCode" xml:"http2GoAwayErrorCode,attr"`
						Stream     uint32  `json:"http2StreamId" xml:"http2StreamId,attr"`
						Last       *uint32 `json:"http2LastStreamId" xml:"http2LastStreamId,attr"`
						Code       *uint32 `json:"http2ErrorCode" xml:"http2ErrorCode,attr"`
						Debug      string  `json:"http2DebugDataBase64" xml:"http2DebugDataBase64,attr"`
					} `json:"failure" xml:"failure"`
				}
				decode := json.Unmarshal
				if format == "xml" {
					decode = xml.Unmarshal
				}
				if err := decode(data, &rep); err != nil {
					t.Fatal(err)
				}
				f := rep.Failure
				got, err := base64.StdEncoding.DecodeString(f.Debug)
				wantCode := uint32(http2.ErrCodeEnhanceYourCalm)
				if reset {
					wantCode = uint32(http2.ErrCodeCancel)
					if f.Stream != 1 || f.GoAwayCode == nil || *f.GoAwayCode != uint32(http2.ErrCodeEnhanceYourCalm) {
						t.Fatalf("lost reset or GOAWAY: %s", data)
					}
				}
				if code == 0 || rep.Request.HTTPVersion != "HTTP/2" || f.Last == nil || *f.Last != last || f.Code == nil || *f.Code != wantCode || err != nil || !bytes.Equal(got, debug) {
					t.Fatalf("exit %d diagnostic %x report %s", code, got, data)
				}
			})
		}
	}
}

func TestTLS12CipherSelection(t *testing.T) {
	const allowed = tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
	const other = tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(tls.CipherSuiteName(r.TLS.CipherSuite)))
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{allowed}}
	server.StartTLS()
	defer server.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	for _, proto := range []string{"--http1.1", "--http2"} {
		for _, suite := range []uint16{allowed, other} {
			path := filepath.Join(t.TempDir(), "report.json")
			code := run([]string{"-s", "--json", "-o", path, proto, "--cacert", ca, "--tls-max", "1.2",
				"--tls12-ciphers", tls.CipherSuiteName(suite), server.URL})
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var report txReport
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatal(err)
			}
			if suite == other {
				if code != exitTLSError || report.Response != nil || report.Failure == nil || report.Failure.Category != "tls" {
					t.Errorf("%s incompatible suite: %s", proto, data)
				}
				continue
			}
			version := "HTTP/1.1"
			if proto == "--http2" {
				version = "HTTP/2"
			}
			if code != exitOK || report.TLS == nil || report.TLS.Cipher != tls.CipherSuiteName(suite) || report.Response == nil || report.Response.HTTPVersion != version || report.Response.Body.Data != tls.CipherSuiteName(suite) {
				t.Errorf("%s negotiated suite: %s", proto, data)
			}
		}
	}
}

func TestTLS12CipherArguments(t *testing.T) {
	endpoint, _, err := parseTarget("https://localhost")
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--tls12-ciphers="},
		{"--tls12-ciphers", "unknown"},
		{"--tls12-ciphers", "TLS_AES_128_GCM_SHA256"},
		{"--tls-min", "1.3", "--tls12-ciphers", "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"},
	} {
		cfg, err := parseFlags(args)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := BuildOptions(cfg, endpoint); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestIncompleteInterimReport(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, err = io.WriteString(conn, "HTTP/1.1 103 Early Hints\r\nLink: </asset>\r\n")
		if err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	for _, format := range []string{"json", "xml"} {
		path := filepath.Join(t.TempDir(), format)
		if code := run([]string{"-s", "--http1.1", "--" + format, "-o", path, server.URL}); code == exitOK {
			t.Fatal("incomplete response reported success")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		decode := json.Unmarshal
		if format == "xml" {
			decode = xml.Unmarshal
		}
		var report txReport
		if err := decode(data, &report); err != nil {
			t.Fatal(err)
		}
		r := report.Response
		if report.Failure == nil || !report.Failure.Incomplete || r == nil || r.StatusCode != 0 || len(r.Informational) != 1 || !r.Informational[0].Incomplete || r.Informational[0].StatusCode != 103 {
			t.Fatalf("%s", data)
		}
	}
}

func TestReportHTTP2ConnectionError(t *testing.T) {
	for _, format := range []string{"json", "xml"} {
		t.Run(format, func(t *testing.T) {
			cause := rawerrors.NewProtocolError("reading frame", http2.ConnectionError(http2.ErrCodeProtocol))
			res := &result{reqHead: []string{"GET / HTTP/1.1", "Host: localhost"}}
			report := buildReport(&Config{}, res, cause)
			encode, decode := json.Marshal, json.Unmarshal
			if format == "xml" {
				encode, decode = xml.Marshal, xml.Unmarshal
			}
			data, err := encode(report)
			if err != nil {
				t.Fatal(err)
			}
			var stored struct {
				Request txRequest `json:"request" xml:"request"`
				Failure struct {
					Category       string  `json:"category" xml:"category,attr"`
					ConnectionCode *uint32 `json:"http2ConnectionErrorCode" xml:"http2ConnectionErrorCode,attr"`
					StreamID       *uint32 `json:"http2StreamId" xml:"http2StreamId,attr"`
					GoAwayCode     *uint32 `json:"http2GoAwayErrorCode" xml:"http2GoAwayErrorCode,attr"`
				} `json:"failure" xml:"failure"`
			}
			if err := decode(data, &stored); err != nil {
				t.Fatal(err)
			}
			f := stored.Failure
			if stored.Request.HTTPVersion != "HTTP/2" || f.Category != "protocol" || f.ConnectionCode == nil ||
				*f.ConnectionCode != uint32(http2.ErrCodeProtocol) || f.GoAwayCode != nil || f.StreamID != nil {
				t.Fatalf("lost connection diagnostic: %s", data)
			}
		})
	}
}

func TestReportOriginChainVerification(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(204)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	for _, proto := range []string{"--http1.1", "--http2"} {
		for _, verified := range []bool{false, true} {
			for _, format := range []string{"json", "xml"} {
				path := filepath.Join(dir, "report."+format)
				args := []string{"-s", proto, "--" + format, "-o", path}
				if verified {
					args = append(args, "--cacert", ca)
				} else {
					args = append(args, "-k")
				}
				if code := run(append(args, srv.URL)); code != exitOK {
					t.Fatalf("%s verified=%t exit %d", proto, verified, code)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var report struct {
					TLS struct {
						Verified *bool `json:"chainVerified" xml:"chainVerified,attr"`
					} `json:"tls" xml:"tls"`
				}
				decode := json.Unmarshal
				if format == "xml" {
					decode = xml.Unmarshal
				}
				if err := decode(data, &report); err != nil || report.TLS.Verified == nil || *report.TLS.Verified != verified {
					t.Fatalf("%s %s expected verified=%t report=%s error=%v", proto, format, verified, data, err)
				}
			}
		}
	}
}

func TestReportOriginALPN(t *testing.T) {
	for _, alpn := range []string{"", "http/1.1", "h2"} {
		t.Run("selected="+alpn, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.TLS.NegotiatedProtocol != alpn {
					t.Errorf("peer observed ALPN %q", r.TLS.NegotiatedProtocol)
				}
				w.WriteHeader(204)
			}))
			srv.EnableHTTP2 = alpn == "h2"
			srv.TLS = &tls.Config{NextProtos: []string{}}
			if alpn != "" {
				srv.TLS.NextProtos = []string{alpn}
			}
			srv.StartTLS()
			defer srv.Close()
			proto := "--http1.1"
			if alpn == "h2" {
				proto = "--http2"
			}
			for _, format := range []string{"json", "xml"} {
				path := filepath.Join(t.TempDir(), "report")
				if code := run([]string{"-s", "-k", proto, "--" + format, "-o", path, srv.URL}); code != 0 {
					t.Fatalf("exit %d", code)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var report struct {
					TLS struct {
						ALPN *string `json:"alpn" xml:"alpn,attr"`
					} `json:"tls" xml:"tls"`
				}
				decode := json.Unmarshal
				if format == "xml" {
					decode = xml.Unmarshal
				}
				if err := decode(data, &report); err != nil || report.TLS.ALPN == nil || *report.TLS.ALPN != alpn {
					t.Fatalf("expected ALPN %q, %s report %s, error %v", alpn, format, data, err)
				}
			}
		})
	}
}

func TestInvalidProxyReportOmitsCredentials(t *testing.T) {
	var received atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { received.Add(1) }))
	defer origin.Close()
	const username, password = "fixture-user", "fixture-secret"
	for _, endpoint := range []string{
		"https://" + username + ":" + password + "@localhost:bad",
		"socks5://" + username + ":" + password + "@localhost:99999",
		username + ":" + password + "@localhost",
	} {
		cfg, err := raw.ParseProxyURLChecked(endpoint)
		if cfg != nil || raw.GetErrorType(err) != "validation" || raw.ParseProxyURL(endpoint) != nil {
			t.Fatal("expected rejected proxy configuration")
		}
		for _, format := range []string{"json", "xml"} {
			path := filepath.Join(t.TempDir(), "report")
			code := run([]string{"--" + format, "-o", path, "-x", endpoint, origin.URL})
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(body), username) || strings.Contains(string(body), password) {
				t.Fatal("report contains proxy credentials")
			}
			var report txReport
			if format == "json" {
				err = json.Unmarshal(body, &report)
			} else {
				err = xml.Unmarshal(body, &report)
			}
			if err != nil || code != exitGenericError || report.Failure == nil || report.Failure.Category != "validation" || report.Response != nil {
				t.Fatalf("unexpected failure report for %s", format)
			}
		}
	}
	if n := received.Load(); n != 0 {
		t.Fatalf("origin received %d requests", n)
	}
}

func TestCLIRetryH2CUpgrade(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(strconv.FormatBool(retry), func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			done := make(chan error, 1)
			go func() { done <- serveCLIUpgradeRetry(ln, retry) }()

			output := filepath.Join(t.TempDir(), "result")
			args := []string{"-s", "-m", "3", "--http2", "-o", output}
			if retry {
				args = append(args, "--retry-h2c-upgrade")
			}
			code := run(append(args, "http://"+ln.Addr().String()+"/data"))
			ln.Close()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(output)
			want := "http1"
			if retry {
				want = "h2"
			}
			if code != exitOK || err != nil || string(got) != want {
				t.Fatalf("exit=%d body=%q error=%v", code, got, err)
			}
		})
	}
	for _, version := range [][]string{nil, {"--http1.1"}, {"--http2", "--http2-prior-knowledge"}} {
		if _, err := parseFlags(append([]string{"--retry-h2c-upgrade"}, version...)); err == nil {
			t.Fatalf("accepted unsupported version flags %v", version)
		}
	}
}

func serveCLIUpgradeRetry(ln net.Listener, retry bool) error {
	for attempt := range 2 {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		err = func() error {
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			reader := bufio.NewReader(conn)
			if attempt == 0 || !retry {
				req, err := http.ReadRequest(reader)
				if err != nil {
					return err
				}
				if attempt == 1 {
					if req.Method != "GET" || req.RequestURI != "/data" {
						return fmt.Errorf("unexpected HTTP/1.1 request %s %s", req.Method, req.RequestURI)
					}
					_, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\nConnection: close\r\n\r\nhttp1")
					return err
				}
				if req.Method != "OPTIONS" || req.Header.Get("Upgrade") != "h2c" {
					return fmt.Errorf("unexpected legacy upgrade request")
				}
				if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"); err != nil {
					return err
				}
			}
			preface := make([]byte, len(http2.ClientPreface))
			if _, err := io.ReadFull(reader, preface); err != nil {
				return err
			}
			if string(preface) != http2.ClientPreface {
				return fmt.Errorf("unexpected HTTP/2 preface %q", preface)
			}
			fr := http2.NewFramer(conn, reader)
			if err := fr.WriteSettings(); err != nil {
				return err
			}
			for {
				frame, err := fr.ReadFrame()
				if err != nil {
					return err
				}
				head, ok := frame.(*http2.HeadersFrame)
				if !ok {
					continue
				}
				if attempt == 0 && head.StreamID == 3 {
					return fr.WriteGoAway(1, http2.ErrCodeNo, nil)
				}
				if attempt != 1 || head.StreamID != 1 {
					return fmt.Errorf("unexpected stream ID %d on attempt %d", head.StreamID, attempt)
				}
				if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: head.StreamID, EndHeaders: true, BlockFragment: []byte{0x88}}); err != nil {
					return err
				}
				return fr.WriteData(head.StreamID, true, []byte("h2"))
			}
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

func TestReportALPNFailure(t *testing.T) {
	for _, alpn := range []string{"", "http/1.1"} {
		t.Run("selected="+alpn, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			srv.TLS = &tls.Config{NextProtos: []string{}}
			if alpn != "" {
				srv.TLS.NextProtos = []string{alpn}
			}
			srv.StartTLS()
			defer srv.Close()
			cert := filepath.Join(t.TempDir(), "server.pem")
			if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
				t.Fatal(err)
			}
			for _, format := range []string{"json", "xml"} {
				path := filepath.Join(t.TempDir(), "report")
				code := run([]string{"-s", "-m", "3", "--cacert", cert, "--http2-prior-knowledge", "--" + format, "-o", path, srv.URL})
				if code != exitGenericError {
					t.Fatalf("%s: exit=%d", format, code)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var report txReport
				decode := json.Unmarshal
				if format == "xml" {
					decode = xml.Unmarshal
				}
				err = decode(data, &report)
				failure := report.Failure
				if err != nil || failure == nil || failure.Category != "protocol" || failure.Operation != "alpn" ||
					failure.TLSSelectedALPN == nil || *failure.TLSSelectedALPN != alpn ||
					failure.TLSSelectedALPNBase64 != "" || report.Response != nil {
					t.Fatalf("expected ALPN failure for %q, report=%s error=%v", alpn, data, err)
				}
			}
			if requests.Load() != 0 {
				t.Fatalf("application requests=%d", requests.Load())
			}
		})
	}
}

func TestReportOpaqueALPNFailure(t *testing.T) {
	selected := string([]byte{'a', 0, 255})
	report := txReport{Failure: describeFailure(rawerrors.NewHTTP2NegotiationError(selected))}
	for _, format := range []struct {
		encode func(any) ([]byte, error)
		decode func([]byte, any) error
	}{{json.Marshal, json.Unmarshal}, {xml.Marshal, xml.Unmarshal}} {
		encoded, err := format.encode(report)
		if err != nil {
			t.Fatal(err)
		}
		var decoded txReport
		if err := format.decode(encoded, &decoded); err != nil {
			t.Fatal(err)
		}
		failure := decoded.Failure
		if failure == nil || failure.TLSSelectedALPN != nil {
			t.Fatalf("unexpected text field in report %s", encoded)
		}
		data, err := base64.StdEncoding.DecodeString(failure.TLSSelectedALPNBase64)
		if err != nil || string(data) != selected {
			t.Fatalf("expected original ALPN bytes: %x, %v", data, err)
		}
	}
}

func TestStoredResponseBodyLimitReport(t *testing.T) {
	payload := bytes.Repeat([]byte{0, 255, 1, 2}, 512)
	const limit = 1025
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Write(payload)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	cert := filepath.Join(t.TempDir(), "server.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ flag, protocol string }{{"--http1.1", "HTTP/1.1"}, {"--http2", "HTTP/2"}} {
		for _, format := range []string{"json", "xml"} {
			t.Run(tc.protocol+"/"+format, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "report")
				code := run([]string{"-s", "-m", "3", "--cacert", cert, tc.flag, "--" + format,
					"--max-response-body-bytes", strconv.Itoa(limit), "--body-mem-limit", "512", "-o", path, server.URL})
				if code != exitGenericError {
					t.Fatalf("exit=%d", code)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var report txReport
				decode := json.Unmarshal
				if format == "xml" {
					decode = xml.Unmarshal
				}
				if err := decode(data, &report); err != nil {
					t.Fatal(err)
				}
				if report.Failure == nil || !report.Failure.ResponseBodyLimit || !report.Failure.Incomplete ||
					report.Failure.Category != "io" || report.Response == nil || report.Response.HTTPVersion != tc.protocol ||
					report.Response.ReceivedBodyBytes != limit || report.Response.Body.Encoding != "base64" {
					t.Fatalf("unexpected report for %s", tc.protocol)
				}
				body, err := base64.StdEncoding.DecodeString(report.Response.Body.Data)
				if err != nil || !bytes.Equal(body, payload[:limit]) {
					t.Fatalf("received %d bytes, error %v", len(body), err)
				}
			})
		}
	}
}

func TestProxyConnectStatusReport(t *testing.T) {
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("expected CONNECT, got %s", r.Method)
		}
		calls.Add(1)
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	for _, proto := range []string{"--http1.1", "--http2"} {
		for _, format := range []string{"json", "xml"} {
			t.Run(proto+"/"+format, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "report")
				before := calls.Load()
				code := run([]string{"-s", "-m", "3", proto, "-x", proxy.URL, "--" + format, "-o", path, "https://127.0.0.1/"})
				data, err := os.ReadFile(path)
				if err != nil || code != exitCouldntConnect || calls.Load()-before != 1 {
					t.Fatalf("exit=%d CONNECT requests=%d read error=%v", code, calls.Load()-before, err)
				}
				var report txReport
				decode := json.Unmarshal
				if format == "xml" {
					decode = xml.Unmarshal
				}
				err = decode(data, &report)
				failure := report.Failure
				if err != nil || failure == nil || failure.Category != "proxy" || failure.Operation != "connect" ||
					failure.ProxyConnectStatus != http.StatusProxyAuthRequired || report.Response != nil {
					t.Fatalf("unexpected proxy report %s: %v", data, err)
				}
			})
		}
	}
}
