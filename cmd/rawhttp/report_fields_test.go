package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestReportInformationalAndTrailers(t *testing.T) {
	for _, protocol := range []string{"--http1.1", "--http2"} {
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if (protocol == "--http2") != (r.ProtoMajor == 2) {
				t.Errorf("unexpected protocol %s", r.Proto)
			}
			w.Header().Set("X-Stage", "one")
			w.WriteHeader(103)
			w.Header().Set("X-Stage", "two")
			w.WriteHeader(103)
			w.Header().Set("X-Stage", "final")
			w.Header().Set("Trailer", "X-End")
			w.WriteHeader(200)
			w.Write([]byte("done"))
			w.Header().Add("X-End", "first")
			w.Header().Add("X-End", "second")
		}))
		server.EnableHTTP2 = true
		server.StartTLS()
		t.Cleanup(server.Close)
		for _, format := range []string{"json", "xml"} {
			t.Run(protocol+"/"+format, func(t *testing.T) {
				out := filepath.Join(t.TempDir(), "report."+format)
				if code := run([]string{"-s", "-k", protocol, "--" + format, "-o", out, server.URL}); code != 0 {
					t.Fatalf("exit %d", code)
				}
				data, err := os.ReadFile(out)
				if err != nil {
					t.Fatal(err)
				}
				var record struct {
					Response struct {
						Status  int        `json:"statusCode" xml:"statusCode,attr"`
						Headers []txHeader `json:"headers" xml:"headers>header"`
						Interim []struct {
							Status  int        `json:"statusCode" xml:"statusCode,attr"`
							Headers []txHeader `json:"headers" xml:"headers>header"`
						} `json:"informational" xml:"informational>response"`
						Trailers []txHeader `json:"trailers" xml:"trailers>header"`
						Body     txBody     `json:"body" xml:"body"`
					} `json:"response" xml:"response"`
				}
				decode := json.Unmarshal
				if format == "xml" {
					decode = xml.Unmarshal
				}
				if err := decode(data, &record); err != nil {
					t.Fatal(err)
				}
				resp := record.Response
				values := func(fields []txHeader, key string) []string {
					var v []string
					for _, h := range fields {
						if strings.EqualFold(h.Name, key) {
							v = append(v, h.Value)
						}
					}
					return v
				}
				if resp.Status != 200 || resp.Body.Data != "done" || len(resp.Interim) != 2 || !reflect.DeepEqual(values(resp.Headers, "X-Stage"), []string{"final"}) || len(values(resp.Headers, "X-End")) != 0 || !reflect.DeepEqual(values(resp.Trailers, "X-End"), []string{"first", "second"}) {
					t.Fatalf("status %d interim %d trailers %v", resp.Status, len(resp.Interim), resp.Trailers)
				}
				for i, want := range []string{"one", "two"} {
					h := resp.Interim[i]
					if h.Status != 103 || !reflect.DeepEqual(values(h.Headers, "X-Stage"), []string{want}) {
						t.Errorf("interim %d: %+v", i, h)
					}
				}
			})
		}
	}
}

func TestReportBinaryHeaderValue(t *testing.T) {
	const value = "a\x80\xff:b"
	for _, proto := range []string{"--http1.1", "--http2"} {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("X-Bytes"); got != value {
				t.Errorf("request value %x", got)
			}
			w.Header().Set("X-Bytes", r.Header.Get("X-Bytes"))
			w.WriteHeader(103)
			w.Header().Set("Trailer", "X-Tail")
			w.WriteHeader(200)
			w.Write([]byte("ok"))
			w.Header().Set("X-Tail", value)
		}))
		srv.EnableHTTP2 = true
		srv.StartTLS()
		t.Cleanup(srv.Close)
		for _, format := range []string{"json", "xml", "html"} {
			t.Run(proto+"/"+format, func(t *testing.T) {
				file := filepath.Join(t.TempDir(), "report."+format)
				args := []string{"-s", "-k", proto, "-H", "X-Bytes: " + value, "--" + format}
				if format != "html" {
					args = append(args, "-o")
				}
				if code := run(append(args, file, srv.URL)); code != 0 {
					t.Fatalf("exit %d", code)
				}
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if format == "html" {
					encoded := base64.StdEncoding.EncodeToString([]byte(value))
					if bytes.Count(data, []byte(encoded)) != 4 || bytes.Count(data, []byte("(base64)")) != 4 || bytes.Contains(data, []byte(value)) {
						t.Fatalf("encoded fields %d, encoding labels %d", bytes.Count(data, []byte(encoded)), bytes.Count(data, []byte("(base64)")))
					}
					return
				}
				type field struct {
					Name     string `json:"name" xml:"name,attr"`
					Value    string `json:"value" xml:",chardata"`
					Encoding string `json:"encoding" xml:"encoding,attr"`
				}
				type head struct {
					Headers []field `json:"headers" xml:"headers>header"`
				}
				var report struct {
					Request  head `json:"request" xml:"request"`
					Response struct {
						Headers  []field `json:"headers" xml:"headers>header"`
						Interim  []head  `json:"informational" xml:"informational>response"`
						Trailers []field `json:"trailers" xml:"trailers>header"`
					} `json:"response" xml:"response"`
				}
				decode := json.Unmarshal
				if format == "xml" {
					decode = xml.Unmarshal
				}
				if err := decode(data, &report); err != nil {
					t.Fatal(err)
				}
				if len(report.Response.Interim) != 1 {
					t.Fatal("missing 103")
				}
				for i, fields := range [][]field{report.Request.Headers, report.Response.Interim[0].Headers, report.Response.Headers, report.Response.Trailers} {
					found := false
					for _, h := range fields {
						if strings.EqualFold(h.Name, "X-Bytes") || strings.EqualFold(h.Name, "X-Tail") {
							found = true
							got, err := base64.StdEncoding.DecodeString(h.Value)
							if h.Encoding != "base64" || err != nil || string(got) != value {
								t.Errorf("section %d encoding %q value %x", i, h.Encoding, h.Value)
							}
						}
					}
					if !found {
						t.Errorf("missing field in section %d", i)
					}
				}
			})
		}
	}
}

func TestReportHeaderSeparator(t *testing.T) {
	fields := parseHeaderLines([]string{"X-Time:12: info", ":authority:example.test:8443", "X-Text: \u00a0value\u00a0"})
	want := []txHeader{{Name: "X-Time", Value: "12: info"}, {Name: ":authority", Value: "example.test:8443"}, {Name: "X-Text", Value: "\u00a0value\u00a0"}}
	if !reflect.DeepEqual(fields, want) {
		t.Fatalf("headers %+v", fields)
	}
}

func TestReportHTTP2ConnectionHeaders(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.Header.Get("Te") != "trailers" || r.Header.Get("X-Hop") != "" {
			t.Errorf("peer received %s %v", r.Proto, r.Header)
		}
		w.WriteHeader(204)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "report.json")
	if code := run([]string{"-s", "-k", "--http2", "-H", "Connection: keep-alive, X-Hop", "-H", "X-Hop: local", "-H", "TE: trailers", "--json", "-o", path, srv.URL}); code != 0 {
		t.Fatal(code)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var report txReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	var trailers bool
	for _, field := range report.Request.Headers {
		switch field.Name {
		case "connection", "x-hop":
			t.Errorf("reported filtered field %q", field.Name)
		case "te":
			trailers = field.Value == "trailers"
		}
	}
	if !trailers {
		t.Error("missing TE: trailers in request report")
	}
}

func TestReportAbsoluteRequestTarget(t *testing.T) {
	const authority = "example.test:8443"
	const path = "/assets%2Flogo?"
	const absolute = "https://" + authority + path
	for _, proto := range []string{"--http1.1", "--http2"} {
		t.Run(proto, func(t *testing.T) {
			want := absolute
			if proto == "--http2" {
				want = path
			}
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (r.ProtoMajor == 2) != (proto == "--http2") || r.RequestURI != want || r.Host != authority {
					t.Errorf("peer %s %q host %q", r.Proto, r.RequestURI, r.Host)
				}
				w.WriteHeader(204)
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			dir := t.TempDir()
			reqPath := filepath.Join(dir, "request.http")
			if err := os.WriteFile(reqPath, []byte("GET "+absolute+" HTTP/1.1\r\nHost: "+authority+"\r\n\r\n"), 0600); err != nil {
				t.Fatal(err)
			}
			reportPath := filepath.Join(dir, "report.json")
			if code := run([]string{"-s", "-k", proto, "--raw-request", reqPath, "--json", "-o", reportPath, srv.URL}); code != 0 {
				t.Fatal(code)
			}
			data, err := os.ReadFile(reportPath)
			if err != nil {
				t.Fatal(err)
			}
			var report txReport
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatal(err)
			}
			if report.Request.Target != want {
				t.Errorf("reported %q, peer expected %q", report.Request.Target, want)
			}
		})
	}
}

func TestHTTP2RepeatedResponseReport(t *testing.T) {
	const first = "id=one; Expires=Wed, 09 Jun 2027 10:18:14 GMT; Path=/"
	const second = "id=two; Path=/account; HttpOnly"
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("negotiated %s", r.Proto)
		}
		for _, v := range []string{first, second} {
			w.Header().Add("Set-Cookie", v)
		}
		w.Header().Add("X-Tag", "a,b")
		w.Header().Add("X-Tag", "c")
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	for _, format := range []string{"json", "xml", "html"} {
		path := filepath.Join(t.TempDir(), "report."+format)
		args := []string{"-s", "-k", "--http2"}
		if format == "html" {
			args = append(args, "--html", path)
		} else {
			args = append(args, "--"+format, "-o", path)
		}
		if code := run(append(args, server.URL)); code != exitOK {
			t.Fatalf("%s exit %d", format, code)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if format == "html" {
			a, b := bytes.Index(data, []byte(first)), bytes.Index(data, []byte(second))
			if a < 0 || b <= a {
				t.Fatal("HTML missing ordered cookie values")
			}
			continue
		}
		var report txReport
		decode := json.Unmarshal
		if format == "xml" {
			decode = xml.Unmarshal
		}
		if err := decode(data, &report); err != nil {
			t.Fatal(err)
		}
		if report.Response == nil {
			t.Fatal("missing response")
		}
		values := map[string][]string{}
		for _, h := range report.Response.Headers {
			values[h.Name] = append(values[h.Name], h.Value)
		}
		if !slices.Equal(values["set-cookie"], []string{first, second}) || !slices.Equal(values["x-tag"], []string{"a,b", "c"}) {
			t.Fatalf("%s headers %v", format, values)
		}
	}
}

func BenchmarkReportHeaderFields(b *testing.B) {
	for _, count := range []int{128, 2048} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			headers := map[string][]string{"Set-Cookie": {"id=1; Expires=Wed, 09 Jun 2027 10:18:14 GMT", "id=2; Path=/api"}}
			for i := range count {
				headers[fmt.Sprintf("X-%04d", i)] = []string{"first", "second"}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				fields := flattenHeaders(headers)
				if len(fields) != 2*count+2 || fields[0].Name != "Set-Cookie" || fields[1].Name != "Set-Cookie" || fields[0].Value != headers["Set-Cookie"][0] || fields[1].Value != headers["Set-Cookie"][1] {
					b.Fatal("unexpected report header fields")
				}
			}
		})
	}
}

func TestReportStatusLineBytes(t *testing.T) {
	const hint = "HTTP/1.1 103 Pr\xe9chargement"
	const final = "HTTP/1.1 200 Termin\xe9"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, err := buf.WriteString(hint + "\r\n\r\n" + final + "\r\nContent-Length: 2\r\n\r\nok"); err != nil {
			t.Error(err)
			return
		}
		if err := buf.Flush(); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	for _, format := range []string{"json", "xml"} {
		t.Run(format, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "response."+format)
			if code := run([]string{"-s", "--http1.1", "--" + format, "-o", path, server.URL}); code != 0 {
				t.Fatalf("exit %d", code)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			type status struct {
				Code     int    `json:"statusCode" xml:"statusCode,attr"`
				Original string `json:"statusLineBase64" xml:"statusLineBase64,attr"`
			}
			var report struct {
				Response struct {
					status
					Hints []status `json:"informational" xml:"informational>response"`
				} `json:"response" xml:"response"`
			}
			decode := json.Unmarshal
			if format == "xml" {
				decode = xml.Unmarshal
			}
			if err := decode(data, &report); err != nil {
				t.Fatal(err)
			}
			resp := report.Response
			if resp.Code != 200 || len(resp.Hints) != 1 || resp.Hints[0].Code != 103 ||
				resp.Original != base64.StdEncoding.EncodeToString([]byte(final)) ||
				resp.Hints[0].Original != base64.StdEncoding.EncodeToString([]byte(hint)) {
				t.Fatalf("lost status bytes: %s", data)
			}
		})
	}
}
