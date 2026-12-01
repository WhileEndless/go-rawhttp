package integration

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"golang.org/x/net/http2"
)

func TestStaticOriginRanges(t *testing.T) {
	data, err := os.ReadFile("../origins/range.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"APACHE", "APACHE_TLS", "TOMCAT"} {
		t.Run(name, func(t *testing.T) {
			base := os.Getenv("RAWHTTP_TEST_" + name)
			if base == "" {
				t.Skip("run bash tests/origins/verify.sh")
			}
			target := base + "/range.txt"
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			// Wait for the static application to be deployed before testing ranges.
			probe := &http.Client{Timeout: time.Second}
			var bundles [][]byte
			if name == "APACHE_TLS" {
				cert, err := os.ReadFile(os.Getenv("RAWHTTP_TEST_APACHE_CA"))
				if err != nil {
					t.Fatal(err)
				}
				roots := x509.NewCertPool()
				if !roots.AppendCertsFromPEM(cert) {
					t.Fatal("invalid Apache fixture certificate")
				}
				probe.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
				bundles = [][]byte{cert}
			}
			defer probe.CloseIdleConnections()
			for {
				req, err := http.NewRequestWithContext(ctx, "HEAD", target, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := probe.Do(req)
				if err == nil {
					resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						break
					}
				}
				select {
				case <-ctx.Done():
					t.Fatalf("origin readiness: %v", ctx.Err())
				case <-time.After(100 * time.Millisecond):
				}
			}
			for _, tc := range []struct{ protocol, wantProto string }{{"http/1.1", "HTTP/1.1"}, {"http/2", "HTTP/2.0"}} {
				t.Run(tc.protocol, func(t *testing.T) {
					opts := staticOriginOptions(t, target, tc.protocol)
					opts.CustomCACerts = bundles
					checkStaticRanges(t, ctx, target, data, opts, tc.wantProto)
					if name == "APACHE" || name == "APACHE_TLS" {
						checkApacheCookies(t, ctx, data, opts)
					}
				})
			}
			if name == "APACHE_TLS" {
				return
			}
			t.Run("prior-knowledge-reuse", func(t *testing.T) {
				opts := staticOriginOptions(t, target, "http/2")
				opts.HTTP2PriorKnowledge = true
				opts.ReuseConnection = true
				opts.DisableStaleRetry = true
				sender := raw.NewSender()
				defer sender.Close()
				var id uint64
				for _, span := range [][2]int{{0, 3}, {4, 15}, {16, len(data) - 1}} {
					req := fmt.Sprintf("GET /range.txt HTTP/1.1\r\nHost: %s:%d\r\nRange: bytes=%d-%d\r\n\r\n", opts.Host, opts.Port, span[0], span[1])
					resp, err := sender.Do(ctx, []byte(req), opts)
					if resp != nil {
						defer resp.Close()
					}
					if err != nil {
						t.Fatal(err)
					}
					if resp.HTTPVersion != "HTTP/2" || resp.StatusCode != http.StatusPartialContent || !bytes.Equal(resp.Body.Bytes(), data[span[0]:span[1]+1]) {
						t.Fatalf("range %v: %s status=%d body=%q", span, resp.HTTPVersion, resp.StatusCode, resp.Body.Bytes())
					}
					if resp.ConnectionID == 0 || resp.ConnectionReused != (id != 0) || (id != 0 && resp.ConnectionID != id) {
						t.Fatalf("range %v: previous connection %d, current %d, reused=%t", span, id, resp.ConnectionID, resp.ConnectionReused)
					}
					id = resp.ConnectionID
				}
			})
			t.Run("legacy-upgrade-with-direct-retry", func(t *testing.T) {
				opts := staticOriginOptions(t, target, "http/2")
				opts.RetryH2CUpgradeWithPriorKnowledge = true
				opts.DisableStaleRetry = true
				sender := raw.NewSender()
				defer sender.Close()
				req := []byte(fmt.Sprintf("GET /range.txt HTTP/1.1\r\nHost: %s:%d\r\n\r\n", opts.Host, opts.Port))
				resp, err := sender.Do(ctx, req, opts)
				if resp != nil {
					defer resp.Close()
				}
				if err != nil || resp == nil || resp.HTTPVersion != "HTTP/2" ||
					resp.StatusCode != http.StatusOK || !bytes.Equal(resp.Body.Bytes(), data) {
					t.Fatalf("expected full HTTP/2 response: response=%v err=%v", resp, err)
				}
			})

			t.Run("legacy-upgrade", func(t *testing.T) {
				opts := staticOriginOptions(t, target, "http/2")
				opts.DisableStaleRetry = true
				sender := raw.NewSender()
				defer sender.Close()
				req := []byte(fmt.Sprintf("GET /range.txt HTTP/1.1\r\nHost: %s:%d\r\n\r\n", opts.Host, opts.Port))
				resp, err := sender.Do(ctx, req, opts)
				if err != nil {
					var goAway http2.GoAwayError
					if resp != nil {
						resp.Close()
						t.Fatalf("unexpected partial Upgrade response: %v", err)
					}
					if name != "APACHE" || raw.GetErrorType(err) != "protocol" || !errors.As(err, &goAway) || goAway.ErrCode != http2.ErrCodeNo || goAway.LastStreamID != 1 {
						t.Fatal(err)
					}
					t.Logf("Upgrade ended after stream 1: %v; requesting the resource via direct h2c", goAway)
					opts.HTTP2PriorKnowledge = true
					resp, err = sender.Do(ctx, req, opts)
					if err != nil {
						if resp != nil {
							resp.Close()
						}
						t.Fatalf("direct h2c after GOAWAY: %v", err)
					}
				}
				defer resp.Close()
				if resp.HTTPVersion != "HTTP/2" || resp.StatusCode != 200 || !bytes.Equal(resp.Body.Bytes(), data) {
					t.Fatalf("Upgrade response: %s status=%d bytes=%d", resp.HTTPVersion, resp.StatusCode, resp.BodyBytes)
				}
			})
		})
	}
}

// Set RAWHTTP_TEST_IIS_URL to the HTTPS URL serving ../origins/range.txt on IIS.
func TestIISStaticOriginRanges(t *testing.T) {
	target := os.Getenv("RAWHTTP_TEST_IIS_URL")
	if target == "" {
		t.Skip("set RAWHTTP_TEST_IIS_URL to an HTTPS IIS fixture")
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		t.Fatal("RAWHTTP_TEST_IIS_URL must be an HTTPS URL without credentials")
	}
	data, err := os.ReadFile("../origins/range.txt")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, tc := range []struct{ option, negotiated string }{{"http/1.1", "HTTP/1.1"}, {"http/2", "HTTP/2.0"}} {
		t.Run(tc.option, func(t *testing.T) {
			checkStaticRanges(t, ctx, target, data, raw.Options{Protocol: tc.option}, tc.negotiated)
		})
	}
}

func checkStaticRanges(t *testing.T, ctx context.Context, target string, data []byte, opts raw.Options, wantProto string) {
	t.Helper()
	sender := raw.NewSender()
	defer sender.Close()
	for _, tc := range []struct {
		method, header string
		start, end     int
	}{
		{"GET", "bytes=0-0", 0, 1},
		{"GET", "bytes=8-14", 8, 15},
		{"GET", "bytes=-7", len(data) - 7, len(data)},
		{"HEAD", "", 0, 0},
		{"GET", "", 0, len(data)},
	} {
		req, err := http.NewRequestWithContext(ctx, tc.method, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		status, contentRange := http.StatusOK, ""
		if tc.header != "" {
			req.Header.Set("Range", tc.header)
			status = http.StatusPartialContent
			contentRange = fmt.Sprintf("bytes %d-%d/%d", tc.start, tc.end-1, len(data))
		}
		resp, err := sender.DoStream(req, opts)
		if err != nil {
			t.Fatal(err)
		}
		checkStaticTLS(t, req, resp, opts.Protocol)
		got, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(data)+1)))
		closeErr := resp.Body.Close()
		want := data[tc.start:tc.end]
		wantLength := len(want)
		if tc.method == "HEAD" {
			wantLength = len(data)
		}
		if err != nil || closeErr != nil || resp.Proto != wantProto || resp.StatusCode != status || resp.Header.Get("Content-Range") != contentRange || resp.ContentLength != int64(wantLength) || !bytes.Equal(got, want) {
			t.Fatalf("%s range %q: %s %s content-range=%q content-length=%d bytes=%q read=%v close=%v", tc.method, tc.header, resp.Proto, resp.Status, resp.Header.Get("Content-Range"), resp.ContentLength, got, err, closeErr)
		}
	}

	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-2,52-57")
	resp, err := sender.DoStream(req, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	checkStaticTLS(t, req, resp, opts.Protocol)
	mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || resp.Proto != wantProto || resp.StatusCode != 206 || mediaType != "multipart/byteranges" || params["boundary"] == "" {
		t.Fatalf("multi-range response: status=%d content-type=%q err=%v", resp.StatusCode, resp.Header.Get("Content-Type"), err)
	}
	parts := multipart.NewReader(resp.Body, params["boundary"])
	for _, span := range [][2]int{{0, 3}, {52, 58}} {
		part, err := parts.NextPart()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(io.LimitReader(part, int64(len(data)+1)))
		wantRange := fmt.Sprintf("bytes %d-%d/%d", span[0], span[1]-1, len(data))
		if err != nil || part.Header.Get("Content-Range") != wantRange || !bytes.Equal(got, data[span[0]:span[1]]) {
			t.Fatalf("multi-range part: range=%q bytes=%q err=%v", part.Header.Get("Content-Range"), got, err)
		}
	}
	if _, err := parts.NextPart(); err != io.EOF {
		t.Fatalf("multipart end: %v", err)
	}
}

func checkStaticTLS(t *testing.T, req *http.Request, resp *http.Response, protocol string) {
	t.Helper()
	if req.URL.Scheme != "https" {
		return
	}
	alpn := "http/1.1"
	if protocol == "http/2" {
		alpn = "h2"
	}
	if resp.TLS == nil || len(resp.TLS.VerifiedChains) == 0 {
		t.Fatal("expected a verified TLS connection")
	}
	selected := resp.TLS.NegotiatedProtocol
	if selected != alpn && (protocol != "http/1.1" || selected != "") {
		t.Fatalf("expected %s ALPN, got %q", alpn, selected)
	}
}

func staticOriginOptions(t *testing.T, target, protocol string) raw.Options {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	opts := raw.DefaultOptions(u.Scheme, u.Hostname(), port)
	opts.Protocol = protocol
	return opts
}

func checkApacheCookies(t *testing.T, ctx context.Context, data []byte, opts raw.Options) {
	t.Helper()
	opts.HTTP2PriorKnowledge = opts.Protocol == "http/2" && opts.Scheme == "http"
	opts.ReuseConnection = true
	sender := raw.NewSender()
	defer sender.Close()
	want := []string{"id=first; Expires=Wed, 09 Jun 2027 10:18:14 GMT; Path=/", "id=second; Path=/account; HttpOnly"}
	var etag string
	var connectionID uint64
	for _, status := range []int{200, 304} {
		headers := fmt.Sprintf("Host: %s:%d\r\n", opts.Host, opts.Port)
		if status == 304 {
			headers += "If-None-Match: " + etag + "\r\n"
		}
		resp, err := sender.Do(ctx, []byte("GET /range.txt HTTP/1.1\r\n"+headers+"\r\n"), opts)
		if resp != nil {
			defer resp.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		if opts.Scheme == "https" {
			alpn := "http/1.1"
			if opts.Protocol == "http/2" {
				alpn = "h2"
			}
			if !resp.TLSChainVerified || resp.TLSALPN != alpn || resp.ConnectionID == 0 ||
				(connectionID != 0 && (!resp.ConnectionReused || resp.ConnectionID != connectionID)) {
				t.Fatalf("TLS ALPN=%q verified=%t reused=%t connection=%d previous=%d", resp.TLSALPN, resp.TLSChainVerified, resp.ConnectionReused, resp.ConnectionID, connectionID)
			}
			connectionID = resp.ConnectionID
		}
		if resp.StatusCode != status || !slices.Equal(resp.HeaderValues("Set-Cookie"), want) {
			t.Fatalf("expected %d and both cookies, got %d %q", status, resp.StatusCode, resp.HeaderValues("Set-Cookie"))
		}
		cookies := resp.Cookies()
		if len(cookies) != 2 || cookies[0].Value != "first" || cookies[0].Path != "/" || cookies[0].Expires.IsZero() || cookies[1].Value != "second" || cookies[1].Path != "/account" || !cookies[1].HttpOnly {
			t.Fatalf("parsed cookies: %v", cookies)
		}
		if status == 200 {
			tags := resp.HeaderValues("ETag")
			if len(tags) != 1 || tags[0] == "" || !bytes.Equal(resp.Body.Bytes(), data) {
				t.Fatal("missing validator or incomplete representation")
			}
			etag = tags[0]
		} else if resp.BodyBytes != 0 {
			t.Fatalf("conditional response body: %d bytes", resp.BodyBytes)
		}
	}
}
