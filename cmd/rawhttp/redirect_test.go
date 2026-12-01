package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRedirectAtPeer(t *testing.T) {
	for _, code := range []int{303, 307} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				fmt.Fprintf(w, "%s|%s|%s|%s|%s|%x", r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("Cookie"), r.Header.Get("X-Test"), b)
			}))
			defer dest.Close()
			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "fixture" || r.Header.Get("Cookie") != "a=1" {
					t.Error("initial fields missing")
				}
				if r.URL.Path != "/start" {
					t.Error(r.URL)
				}
				w.Header().Set("Location", dest.URL+"/end%2Fpart?q=1,2")
				w.WriteHeader(code)
			}))
			defer source.Close()
			dir := t.TempDir()
			path := filepath.Join(dir, "request")
			if err := os.WriteFile(path, []byte("POST /start HTTP/1.1\r\nHost: local.test\r\nAuthorization: fixture\r\nCookie: a=1\r\nX-Test: keep\r\nContent-Length: 3\r\n\r\na\x00b"), 0600); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(dir, "out")
			if rc := run([]string{"--raw-request", path, "-L", "-o", out, source.URL}); rc != 0 {
				t.Fatal(rc)
			}
			got, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			want := "GET|/end%2Fpart?q=1,2|||keep|"
			if code == 307 {
				want = "POST|/end%2Fpart?q=1,2|||keep|610062"
			}
			if string(got) != want {
				t.Fatalf("received %q want %q", got, want)
			}
		})
	}
}

func TestDownloadRedirectAtPeer(t *testing.T) {
	const content = "downloaded"
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || len(b) != 0 || r.Method != "GET" || r.URL.Path != "/file" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Host == "local.test" {
			t.Errorf("unexpected redirected download request %s %s host=%q headers=%v body=%q", r.Method, r.URL, r.Host, r.Header, b)
		}
		io.WriteString(w, content)
	}))
	defer dest.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/start" || r.Header.Get("Authorization") != "fixture" || r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("unexpected probe %s %s %v", r.Method, r.URL, r.Header)
		}
		http.Redirect(w, r, dest.URL+"/file", 302)
	}))
	defer source.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "request")
	if err := os.WriteFile(path, []byte("GET /start HTTP/1.1\r\nHost: local.test\r\nAuthorization: fixture\r\nCookie: a=1\r\n\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	if rc := run([]string{"--download", "--raw-request", path, "-s", "-L", "-o", out, source.URL}); rc != 0 {
		t.Fatal(rc)
	}
	got, err := os.ReadFile(out)
	if err != nil || string(got) != content {
		t.Fatalf("body %q err %v", got, err)
	}
}

func TestRelativeRedirectFromRawTarget(t *testing.T) {
	const initial = "HEAD /dir/initial HTTP/1.1\r\nHost: vhost.example\r\nAuthorization: fixture\r\n\r\n"
	origin, err := url.Parse("https://example.com/unused")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ location, target string }{
		{"next%2Fpart?", "/dir/next%2Fpart?"},
		{"https://example.com:443/next", "/next"},
	} {
		wire, _, err := redirectRequest([]byte(initial), origin, tc.location, 303)
		if err != nil {
			t.Fatal(err)
		}
		r, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(wire)))
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.Method != "HEAD" || r.RequestURI != tc.target || r.Host != "vhost.example" || r.Header.Get("Authorization") != "fixture" {
			t.Errorf("redirect to %q: %s %s %s %v", tc.location, r.Method, r.RequestURI, r.Host, r.Header)
		}
	}
}

func TestRemoteNameUsesRequestedURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/requested.txt" {
			http.Redirect(w, r, "/other.txt", http.StatusFound)
			return
		}
		fmt.Fprint(w, "downloaded")
	}))
	defer server.Close()
	for _, format := range []string{"body", "--json", "--xml"} {
		t.Run(format, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := os.WriteFile("other.txt", []byte("existing"), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"-s", "-L", "-O"}
			if format != "body" {
				args = append(args, format)
			}
			if code := run(append(args, server.URL+"/requested.txt")); code != 0 {
				t.Fatal(code)
			}
			got, err := os.ReadFile("other.txt")
			if err != nil || string(got) != "existing" {
				t.Fatal("redirect selected the local output file", err)
			}
			out, err := os.ReadFile("requested.txt")
			if err != nil || !bytes.Contains(out, []byte("downloaded")) {
				t.Fatal("missing requested output", err)
			}
		})
	}
}

func TestRedirectTrailerPrivacy(t *testing.T) {
	from, err := url.Parse("https://example.test/start")
	if err != nil {
		t.Fatal(err)
	}
	for _, hop := range []struct {
		name, location string
		keep           bool
	}{
		{"relative", "/next", true},
		{"downgrade", "http://example.test/next", false},
		{"other port", "https://example.test:444/next", false},
	} {
		t.Run(hop.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, from.String(), io.NopCloser(bytes.NewReader([]byte("form data"))))
			if err != nil {
				t.Fatal(err)
			}
			req.Trailer = http.Header{"Authorization": {"placeholder"}, "Proxy-Authorization": {"placeholder"}, "Cookie": {"test=1"}, "X-End": {"one", "two"}}
			req.TransferEncoding = []string{"chunked"}
			var original bytes.Buffer
			if err := req.Write(&original); err != nil {
				t.Fatal(err)
			}
			wire, _, err := redirectRequest(original.Bytes(), from, hop.location, 307)
			if err != nil {
				t.Fatal(err)
			}
			got, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(wire)))
			if err != nil {
				t.Fatal(err)
			}
			defer got.Body.Close()
			keys := []string{"Authorization", "Proxy-Authorization", "Cookie"}
			for _, key := range keys {
				if _, declared := got.Trailer[key]; declared != hop.keep {
					t.Errorf("%s declared=%t", key, declared)
				}
			}
			body, err := io.ReadAll(got.Body)
			if err != nil || string(body) != "form data" || !slices.Equal(got.Trailer.Values("X-End"), []string{"one", "two"}) {
				t.Fatalf("body or trailers changed: %v", err)
			}
			for _, key := range keys {
				if hop.keep && got.Trailer.Get(key) != req.Trailer.Get(key) || !hop.keep && len(got.Trailer.Values(key)) > 0 {
					t.Errorf("unexpected trailer %s", key)
				}
			}
		})
	}
}

func TestTLSRedirectTrailerAtPeer(t *testing.T) {
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "value" || r.Trailer.Get("X-End") != "ok" || r.Trailer.Get("Cookie") != "" {
			t.Errorf("unexpected redirected body or trailer fields: %v", err)
		}
		fmt.Fprint(w, "received")
	}))
	defer dest.Close()
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil || r.Trailer.Get("Cookie") != "test=1" {
			t.Errorf("initial trailer missing: %v", err)
		}
		http.Redirect(w, r, dest.URL, http.StatusPermanentRedirect)
	}))
	defer source.Close()
	req, err := http.NewRequest(http.MethodPost, source.URL, io.NopCloser(bytes.NewReader([]byte("value"))))
	if err != nil {
		t.Fatal(err)
	}
	req.TransferEncoding = []string{"chunked"}
	req.Trailer = http.Header{"Cookie": {"test=1"}, "X-End": {"ok"}}
	var wire bytes.Buffer
	if err := req.Write(&wire); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	input, output := filepath.Join(dir, "request"), filepath.Join(dir, "response")
	if err := os.WriteFile(input, wire.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"-k", "-L", "-s", "--raw-request", input, "-o", output, source.URL}); code != 0 {
		t.Fatal(code)
	}
	data, err := os.ReadFile(output)
	if err != nil || string(data) != "received" {
		t.Fatalf("output %q, error %v", data, err)
	}
}

func TestAmbiguousRedirectAtPeer(t *testing.T) {
	var forwarded atomic.Int32
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		fmt.Fprint(w, "destination")
	}))
	defer dest.Close()
	source := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "fixture" || r.Header.Get("Cookie") != "a=1" {
			t.Error("original request missing credentials")
		}
		w.Header().Add("Location", dest.URL+"/a")
		w.Header()["location"] = []string{dest.URL + "/b"}
		w.WriteHeader(http.StatusFound)
		fmt.Fprint(w, "ambiguous")
	}))
	source.EnableHTTP2 = true
	source.StartTLS()
	defer source.Close()
	for _, protocol := range []string{"--http1.1", "--http2"} {
		for _, download := range []bool{false, true} {
			path := filepath.Join(t.TempDir(), "out")
			args := []string{"-k", protocol, "-s", "-L", "-H", "Authorization: fixture", "-H", "Cookie: a=1", "-o", path}
			if download {
				args = append(args, "--download")
			} else {
				args = append(args, "--json")
			}
			if code := run(append(args, source.URL)); code != exitGenericError {
				t.Fatalf("download=%t exit %d", download, code)
			}
			if !download {
				body, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var report txReport
				if err := json.Unmarshal(body, &report); err != nil {
					t.Fatal(err)
				}
				if report.Failure == nil || report.Failure.Category != "protocol" || report.Response == nil || report.Response.StatusCode != 302 || (report.Response.HTTPVersion == "HTTP/2") != (protocol == "--http2") {
					t.Fatal("expected a protocol failure and the original redirect response")
				}
				var locations []string
				for _, h := range report.Response.Headers {
					if strings.EqualFold(h.Name, "Location") {
						locations = append(locations, h.Value)
					}
				}
				slices.Sort(locations)
				if !slices.Equal(locations, []string{dest.URL + "/a", dest.URL + "/b"}) || report.Response.Body.Data != "ambiguous" {
					t.Fatalf("recorded locations %v, body %q", locations, report.Response.Body.Data)
				}

			}
		}
	}
	if got := forwarded.Load(); got != 0 {
		t.Fatalf("ambiguous destinations received %d requests", got)
	}
}

func TestInterruptedRedirectReport(t *testing.T) {
	for _, tc := range []struct {
		name, location string
		limit          string
		code           int
	}{
		{"hop limit", "/unvisited", "1", exitTooManyRedirects},
		{"invalid escape", "/bad%zz", "4", exitGenericError},
		{"invalid port", "http://localhost:65536/", "4", exitGenericError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spillDir := t.TempDir()
			for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
				t.Setenv(name, spillDir)
			}
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch r.URL.Path {
				case "/start":
					http.Redirect(w, r, "/last", 302)
				case "/last":
					w.Header().Set("Location", tc.location)
					w.WriteHeader(307)
					io.WriteString(w, "last received body")
				default:
					t.Errorf("unexpected request to %q", r.URL.Path)
				}
			}))
			defer s.Close()
			for _, format := range []string{"json", "xml"} {
				path := filepath.Join(t.TempDir(), "report")
				code := run([]string{"--" + format, "-s", "-o", path, "-L", "--body-mem-limit", "1", "--max-redirs", tc.limit, s.URL + "/start"})
				body, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var report txReport
				if format == "json" {
					err = json.Unmarshal(body, &report)
				} else {
					err = xml.Unmarshal(body, &report)
				}
				if err != nil || code != tc.code || report.ExitCode != code || report.Success || report.Failure == nil || report.Failure.ExitCode != code {
					t.Fatalf("%s exit %d, failure %+v, decode %v", format, code, report.Failure, err)
				}
				if report.URL != s.URL+"/last" || report.Redirects != 1 || report.Request == nil || report.Request.Target != "/last" || report.Response == nil || report.Response.StatusCode != 307 || report.Response.Body.Data != "last received body" {
					t.Fatalf("%s missing last exchange: URL=%q hops=%d", format, report.URL, report.Redirects)
				}
			}
			files, err := filepath.Glob(filepath.Join(spillDir, "rawhttp-buffer-*.tmp"))
			if err != nil || len(files) != 0 {
				t.Fatalf("remaining response stores %v: %v", files, err)
			}
			if got := calls.Load(); got != 4 {
				t.Fatalf("origin received %d requests", got)
			}
		})
	}
}
