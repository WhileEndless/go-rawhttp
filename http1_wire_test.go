package rawhttp_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
)

// Read the fixture length directly from the application stream. An HTTP
// parser would discard the spelling, order and whitespace under test.
func TestHTTP1RequestAtPeer(t *testing.T) {
	certServer := httptest.NewTLSServer(nil)
	certificate := certServer.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(certServer.Certificate())
	certServer.Close()

	cases := []struct {
		name, target, headers string
		status                int
	}{
		{"unusual", "/a%2Fb//c?q=one+two&q=%2b&empty=", "x-MiXeD:\t first  \r\nX-Repeat: one\r\nx-repeat: two\r\nX-Empty:\r\n", 200},
		{"empty-query", "/resource?", "", 200},
		{"raw-stream", "/asset%2Fid?q=%2b&q=+&empty=", "x-Order: first\r\nX-Order:\tsecond  \r\nX-Empty:\r\n", 200},
		{"invalid-escape", "/sample%GG", "", 400},
		{"invalid-field", "/sample", "Unfinished-Field\r\n", 400},
	}
	for _, version := range []uint16{0, tls.VersionTLS12, tls.VersionTLS13} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%x/%s", version, tc.name), func(t *testing.T) {
				payload := []byte{0, 0xff, '\r', '\n', '+'}
				data := append([]byte(fmt.Sprintf("POST %s HTTP/1.1\r\nHost: virtual.example\r\n%sContent-Length: %d\r\n\r\n", tc.target, tc.headers, len(payload))), payload...)
				const cipher = tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
				opts := peer(t, func(conn net.Conn) error {
					var stream io.ReadWriter = conn
					if version != 0 {
						secure := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{certificate}, NextProtos: []string{"http/1.1"}, MinVersion: version, MaxVersion: version, CipherSuites: []uint16{cipher}})
						if err := secure.Handshake(); err != nil {
							return err
						}
						state := secure.ConnectionState()
						if state.Version != version || state.ServerName != "example.com" || state.NegotiatedProtocol != "http/1.1" || (version == tls.VersionTLS12 && state.CipherSuite != cipher) {
							return fmt.Errorf("unexpected TLS parameters: %x %q %q %x", state.Version, state.ServerName, state.NegotiatedProtocol, state.CipherSuite)
						}
						stream = secure
					}
					got := make([]byte, len(data))
					if _, err := io.ReadFull(stream, got); err != nil {
						return err
					}
					if !bytes.Equal(got, data) {
						return fmt.Errorf("request differs\ngot  %q\nwant %q", got, data)
					}
					if _, err := fmt.Fprintf(stream, "HTTP/1.1 %d Fixture\r\nContent-Length: 0\r\n\r\n", tc.status); err != nil {
						return err
					}
					// Sender has no reuse enabled. Verify that no extra request bytes follow.
					var extra [1]byte
					n, err := stream.Read(extra[:])
					if n != 0 || err != io.EOF {
						return fmt.Errorf("after request: %d bytes, %v", n, err)
					}
					return nil
				})
				if version != 0 {
					opts.Scheme = "https"
					opts.SNI = "example.com"
					opts.TLSConfig = &tls.Config{RootCAs: roots}
					opts.MinTLSVersion = version
					opts.MaxTLSVersion = version
					opts.CipherSuites = []uint16{cipher}
				}
				s := raw.NewSender()
				defer s.Close()
				if tc.name == "raw-stream" {
					body, err := s.DoRaw(context.Background(), data, opts)
					if err != nil {
						t.Fatal(err)
					}
					defer body.Close()
					want := "HTTP/1.1 200 Fixture\r\nContent-Length: 0\r\n\r\n"
					received := make([]byte, len(want))
					if _, err := io.ReadFull(body, received); err != nil || string(received) != want {
						t.Fatalf("raw response %q: %v", received, err)
					}
					return
				}
				res, err := s.Do(context.Background(), data, opts)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Close()
				if res.StatusCode != tc.status {
					t.Fatalf("status %d", res.StatusCode)
				}
			})
		}
	}
}

func TestHTTP1NonstandardResponse(t *testing.T) {
	for _, tc := range []struct {
		name, wire string
		valid      bool
	}{
		{"bad-status", "HTTP/1.1 abc Bad\r\n", false},
		{"unfinished-header", "HTTP/1.1 200 OK\r\nX-Label: saved", false},
		{"orphan-continuation", "HTTP/1.1 200 OK\r\n\torphan\r\n", false},
		{"invalid-field-name", "HTTP/1.1 200 OK\r\nX Name: value\r\n", false},
		{"malformed-header", "HTTP/1.1 200 OK\r\nX-Received: yes\r\nMissing-Colon\r\n", false},
		{"unfinished-chunk", "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2\r\na", false},
		{"unusual-reason", "HTTP/1.1 299 Custom Status\r\nContent-Length: 3\r\n\r\na\x00b", true},
	} {
		for _, parsed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/parsed=%t", tc.name, parsed), func(t *testing.T) {
				opts := peer(t, func(c net.Conn) error {
					if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
						return err
					}
					_, err := io.WriteString(c, tc.wire)
					return err
				})
				s := raw.NewSender()
				defer s.Close()
				var reader io.ReadCloser
				var err error
				if parsed {
					resp, parseErr := s.Do(context.Background(), request("GET", "/"), opts)
					if resp == nil {
						t.Fatalf("missing captured data: %v", parseErr)
					}
					defer resp.Close()
					if tc.valid {
						if parseErr != nil || resp.StatusCode != 299 || string(resp.Body.Bytes()) != "a\x00b" {
							t.Fatalf("unexpected parsed response: %v", parseErr)
						}
					} else if !resp.Incomplete || !errors.Is(parseErr, raw.ErrIncomplete) {
						t.Fatalf("expected partial response, got %v", parseErr)
					}
					if tc.name == "malformed-header" && !slices.Equal(resp.Headers["X-Received"], []string{"yes"}) {
						t.Fatalf("lost complete field preceding malformed header: %v", resp.Headers)
					}
					reader, err = resp.Raw.Reader()
				} else {
					reader, err = s.DoRaw(context.Background(), request("GET", "/"), opts)
				}
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				b, err := io.ReadAll(reader)
				if err != nil || string(b) != tc.wire {
					t.Fatalf("capture %q, error %v", b, err)
				}
			})
		}
	}
}

func TestHTTP1ResponseFieldBytes(t *testing.T) {
	const status = "HTTP/1.1 200 OK\r\n"
	const fields = "X-Note: first\r\n\tsecond\r\nx-note:  \xc2\xa0word\xc2\xa0\t\r\n"
	const headerLimit = 64 << 10
	for _, tc := range []struct {
		name, wire, wantRaw string
		partial             bool
	}{
		{"complete", status + fields + "Content-Length: 0\r\n\r\n", status + fields + "Content-Length: 0\r\n\r\n", false},
		{"cut header", status + fields + "X-Next: unfin", status + fields + "X-Next: unfin", true},
		{"oversize", status + fields + "X-Big: " + strings.Repeat("x", headerLimit) + "\r\n", status + fields + "X-Big: " + strings.Repeat("x", headerLimit-len(fields)-len("X-Big: ")), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := peer(t, func(c net.Conn) error {
				if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
					return err
				}
				_, err := io.WriteString(c, tc.wire)
				return err
			})
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if resp == nil {
				t.Fatalf("no response: %v", err)
			}
			defer resp.Close()
			if (err != nil) != tc.partial || errors.Is(err, raw.ErrIncomplete) != tc.partial || resp.Incomplete != tc.partial {
				t.Fatalf("incomplete %t, error %v", resp.Incomplete, err)
			}
			if got := string(resp.Raw.Bytes()); got != tc.wantRaw {
				t.Errorf("raw prefix length %d, want %d", len(got), len(tc.wantRaw))
			}
			if got := resp.Headers["X-Note"]; !slices.Equal(got, []string{"first second", "\xc2\xa0word\xc2\xa0"}) {
				t.Errorf("field values %q", got)
			}
		})
	}
}

func TestHTTP1TruncatedBodyOnDisk(t *testing.T) {
	data := bytes.Repeat([]byte{255, 0, 13, 10}, 300000)
	head := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", len(data)+1)
	opts := peer(t, func(c net.Conn) error {
		if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
			return err
		}
		if _, err := io.WriteString(c, head); err != nil {
			return err
		}
		_, err := c.Write(data)
		return err
	})
	opts.BodyMemLimit = 1024
	s := raw.NewSender()
	defer s.Close()
	resp, err := s.Do(context.Background(), request("GET", "/"), opts)
	if resp == nil {
		t.Fatalf("no response: %v", err)
	}
	defer resp.Close()
	if !errors.Is(err, raw.ErrIncomplete) || !resp.Incomplete || !resp.Body.IsSpilled() || !resp.Raw.IsSpilled() {
		t.Fatalf("incomplete=%t, error %v", resp.Incomplete, err)
	}
	for _, tc := range []struct {
		buf  *raw.Buffer
		want []byte
	}{{resp.Body, data}, {resp.Raw, append([]byte(head), data...)}} {
		r, err := tc.buf.Reader()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Fatalf("stored %d bytes, want %d, error %v", len(got), len(tc.want), err)
		}
	}
}

func TestRawStreamCancelCause(t *testing.T) {
	const prefix = "HTTP/1.1 200 OK\r\nX-Test: exact\r\nContent-Length: 8\r\n\r\na\x00\xff"
	fixture := httptest.NewTLSServer(nil)
	tlsConfig := fixture.TLS.Clone()
	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())
	fixture.Close()
	for _, secure := range []bool{false, true} {
		for _, mode := range []string{"cancel", "deadline", "peer EOF", "reader close"} {
			t.Run(fmt.Sprintf("tls=%t/%s", secure, mode), func(t *testing.T) {
				opts := peer(t, func(c net.Conn) error {
					if secure {
						c = tls.Server(c, tlsConfig)
						defer c.Close()
					}
					if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
						return err
					}
					if _, err := io.WriteString(c, prefix); err != nil {
						return err
					}
					if mode == "peer EOF" {
						return nil
					}
					_, err := io.Copy(io.Discard, c)
					return err
				})
				if secure {
					opts.Scheme = "https"
					opts.TLSConfig = &tls.Config{RootCAs: roots}
				}
				reason := errors.New("stop recording")
				var ctx context.Context
				var cancel context.CancelFunc
				if mode == "deadline" {
					ctx, cancel = context.WithTimeoutCause(context.Background(), 150*time.Millisecond, reason)
				} else {
					var stop context.CancelCauseFunc
					ctx, stop = context.WithCancelCause(context.Background())
					cancel = func() { stop(reason) }
				}
				defer cancel()
				sender := raw.NewSender()
				defer sender.Close()
				body, err := sender.DoRaw(ctx, request("GET", "/"), opts)
				if err != nil {
					t.Fatal(err)
				}
				defer body.Close()
				got := make([]byte, len(prefix))
				if _, err := io.ReadFull(body, got); err != nil || string(got) != prefix {
					t.Fatalf("prefix %x, err %v", got, err)
				}
				if mode == "reader close" {
					for range 2 {
						if err := body.Close(); err != nil {
							t.Fatal(err)
						}
					}
					_, err := body.Read(got[:1])
					if !errors.Is(err, net.ErrClosed) || errors.Is(err, context.Canceled) {
						t.Fatalf("explicit close: %v", err)
					}
					return
				}
				if mode == "cancel" {
					cancel()
				}
				n, err := body.Read(got[:1])
				if mode == "peer EOF" {
					if n != 0 || err != io.EOF {
						t.Fatalf("peer EOF: %d %v", n, err)
					}
					return
				}
				if n != 0 || !errors.Is(err, reason) || !errors.Is(err, ctx.Err()) || !errors.Is(err, net.ErrClosed) {
					t.Fatalf("read returned %d, %v", n, err)
				}
			})
		}
	}
}

func TestHTTP1LengthMismatchOnClosedConnection(t *testing.T) {
	const body = "a\x00b\xffc"
	for _, length := range []int{2, 8} {
		for _, mode := range []string{"parsed", "raw", "capture"} {
			t.Run(fmt.Sprintf("%s/%d", mode, length), func(t *testing.T) {
				head := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", length)
				opts := peer(t, func(c net.Conn) error {
					if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
						return err
					}
					_, err := io.WriteString(c, head+body)
					return err
				})
				s := raw.NewSender()
				defer s.Close()
				if mode == "raw" {
					reader, err := s.DoRaw(context.Background(), request("GET", "/"), opts)
					if err != nil {
						t.Fatal(err)
					}
					defer reader.Close()
					got, err := io.ReadAll(io.LimitReader(reader, 1024))
					if err != nil || string(got) != head+body {
						t.Fatalf("wire %q, error %v", got, err)
					}
					return
				}
				opts.HTTP1CaptureMismatchedBody = mode == "capture"
				resp, err := s.Do(context.Background(), request("GET", "/"), opts)
				if resp == nil {
					t.Fatal(err)
				}
				defer resp.Close()
				if mode == "capture" {
					if string(resp.Body.Bytes()) != body || string(resp.Raw.Bytes()) != head+body ||
						!errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, raw.ErrResponseContentLength) || raw.GetErrorType(err) != "protocol" ||
						errors.Is(err, io.ErrUnexpectedEOF) != (length > len(body)) {
						t.Fatalf("body %x, raw %q, error %v", resp.Body.Bytes(), resp.Raw.Bytes(), err)
					}
					return
				}
				if string(resp.Body.Bytes()) != body[:min(length, len(body))] || errors.Is(err, raw.ErrIncomplete) != (length > len(body)) || (length <= len(body) && err != nil) {
					t.Fatalf("body %x, error %v", resp.Body.Bytes(), err)
				}
			})
		}
	}
}

func TestHTTP1MismatchedBodyCaptureBoundaries(t *testing.T) {
	const body = "a\x00b\xffc"
	for _, tc := range []struct {
		name, fields, want, category string
		limit                        int64
		pipeline                     bool
	}{
		{"conflicting length", "Content-Length: 2\r\nContent-Length: 9\r\nConnection: close\r\n", body, "protocol", 0, false},
		{"capture limit", "Content-Length: 1\r\nConnection: close\r\n", body[:3], "io", 3, false},
		{"persistent", "Content-Length: 2\r\n", body[:2], "", 0, false},
		{"pipeline", "Content-Length: 2\r\nConnection: close\r\n", body[:2], "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := "HTTP/1.1 200 OK\r\n" + tc.fields + "\r\n"
			opts := peer(t, func(c net.Conn) error {
				if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
					return err
				}
				_, err := io.WriteString(c, head+body)
				return err
			})
			opts.HTTP1CaptureMismatchedBody = true
			opts.MaxResponseBodyBytes = tc.limit
			var send func(context.Context, []byte) (*raw.Response, error)
			if tc.pipeline {
				pipeline, err := raw.NewPipelineClient(opts, raw.PipelineConfig{})
				if err != nil {
					t.Fatal(err)
				}
				defer pipeline.Close()
				send = pipeline.Do
			} else {
				sender := raw.NewSender()
				defer sender.Close()
				send = func(ctx context.Context, req []byte) (*raw.Response, error) { return sender.Do(ctx, req, opts) }
			}
			resp, err := send(context.Background(), request("GET", "/"))
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if string(resp.Body.Bytes()) != tc.want || string(resp.Raw.Bytes()) != head+tc.want ||
				raw.GetErrorType(err) != tc.category || errors.Is(err, raw.ErrIncomplete) != (tc.category != "") ||
				errors.Is(err, raw.ErrResponseBodyLimit) != (tc.limit > 0) {
				t.Fatalf("body=%q, wire=%q, error=%v", resp.Body.Bytes(), resp.Raw.Bytes(), err)
			}
			if tc.limit > 0 && !strings.Contains(err.Error(), "expected 1") {
				t.Fatalf("lost observed length mismatch: %v", err)
			}
		})
	}
}

func TestHTTP1MismatchedBodyCaptureTimeout(t *testing.T) {
	const body = "a\x00"
	opts := peer(t, func(c net.Conn) error {
		if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
			return err
		}
		if _, err := io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\nConnection: close\r\n\r\n"+body); err != nil {
			return err
		}
		_, err := io.Copy(io.Discard, c)
		return err
	})
	opts.HTTP1CaptureMismatchedBody = true
	opts.ReadTimeout = 150 * time.Millisecond
	sender := raw.NewSender()
	defer sender.Close()
	resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
	if resp == nil {
		t.Fatal(err)
	}
	defer resp.Close()
	var timeout net.Error
	if string(resp.Body.Bytes()) != body || raw.GetErrorType(err) != "timeout" ||
		!errors.As(err, &timeout) || !timeout.Timeout() ||
		!errors.Is(err, raw.ErrIncomplete) || !strings.Contains(err.Error(), "expected 1") {
		t.Fatalf("body=%q, error=%v", resp.Body.Bytes(), err)
	}
}
