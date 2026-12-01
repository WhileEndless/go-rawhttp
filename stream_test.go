package rawhttp_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"github.com/WhileEndless/go-rawhttp/pkg/client"
)

func TestStreamExchange(t *testing.T) {
	first := bytes.Repeat([]byte{0, 255, 13, 10}, 16384)
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, known := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/length=%t", proto, known), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				received := make(chan struct{})
				readReply := make(chan struct{})
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if (r.ProtoMajor == 2) != (proto == "http/2") {
						t.Error(r.Proto)
					}
					if (r.ContentLength >= 0) != known {
						t.Errorf("length %d", r.ContentLength)
					}
					head := make([]byte, len(first))
					if _, err := io.ReadFull(r.Body, head); err != nil || !bytes.Equal(head, first) {
						t.Errorf("upload prefix: %v", err)
						return
					}
					close(received)
					tail, err := io.ReadAll(r.Body)
					if err != nil || string(tail) != "tail" {
						t.Errorf("upload tail %q: %v", tail, err)
						return
					}
					io.WriteString(w, "ack")
					w.(http.Flusher).Flush()
					select {
					case <-readReply:
					case <-ctx.Done():
						return
					}
					io.WriteString(w, "done")
				}))
				server.EnableHTTP2 = true
				server.StartTLS()
				defer server.Close()
				roots := x509.NewCertPool()
				roots.AddCert(server.Certificate())
				r, w := io.Pipe()
				go func() {
					defer w.Close()
					if _, err := w.Write(first); err != nil {
						return
					}
					select {
					case <-received:
					case <-ctx.Done():
						return
					}
					io.WriteString(w, "tail")
				}()
				req, err := http.NewRequestWithContext(ctx, "POST", server.URL, r)
				if err != nil {
					t.Fatal(err)
				}
				if known {
					req.ContentLength = int64(len(first) + 4)
				}
				s := raw.NewSender()
				defer s.Close()
				resp, err := s.DoStream(req, raw.Options{Protocol: proto, TLSConfig: &tls.Config{RootCAs: roots}})
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				ack := make([]byte, 3)
				if _, err := io.ReadFull(resp.Body, ack); err != nil || string(ack) != "ack" {
					t.Fatalf("reply prefix %q: %v", ack, err)
				}
				close(readReply)
				tail, err := io.ReadAll(resp.Body)
				if err != nil || string(tail) != "done" {
					t.Fatalf("reply tail %q: %v", tail, err)
				}
			})
		}
	}
}

func TestStreamCleartextAndSenderClose(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			done := make(chan struct{})
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				if (r.ProtoMajor == 2) != (proto == "http/2") {
					t.Error(r.Proto)
				}
				io.WriteString(w, "a")
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
				case <-ctx.Done():
				}
			}))
			protocols := new(http.Protocols)
			protocols.SetHTTP1(true)
			protocols.SetUnencryptedHTTP2(true)
			srv.Config.Protocols = protocols
			srv.Start()
			defer srv.Close()
			req, err := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.DoStream(req, raw.Options{Protocol: proto})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b := make([]byte, 1)
			if _, err := io.ReadFull(resp.Body, b); err != nil || b[0] != 'a' {
				t.Fatalf("prefix %q: %v", b, err)
			}
			s.Close()
			if _, err := resp.Body.Read(b); !errors.Is(err, net.ErrClosed) || !errors.Is(err, context.Canceled) || !errors.Is(err, raw.ErrIncomplete) {
				t.Fatalf("missing sender closure, cancellation or incomplete response: %v", err)
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("peer did not observe cancellation")
			}
		})
	}
}

type countedUpload struct {
	data   *bytes.Reader
	reads  atomic.Int32
	closed chan struct{}
	once   sync.Once
}

func (u *countedUpload) Read(p []byte) (int, error) {
	u.reads.Add(1)
	return u.data.Read(p)
}
func (u *countedUpload) Close() error {
	u.once.Do(func() { close(u.closed) })
	return nil
}

func TestStreamExpectContinue(t *testing.T) {
	payload := bytes.Repeat([]byte{0, 13, 10, 255}, 65536)
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, accept := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/accept=%t", proto, accept), func(t *testing.T) {
				u := &countedUpload{data: bytes.NewReader(payload), closed: make(chan struct{})}
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusEarlyHints)
					if !accept {
						w.WriteHeader(http.StatusRequestEntityTooLarge)
						return
					}
					w.WriteHeader(http.StatusContinue)
					got, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Equal(got, payload) {
						t.Errorf("received %d bytes, error %v", len(got), err)
					}
					w.WriteHeader(http.StatusCreated)
				}))
				srv.EnableHTTP2 = true
				srv.StartTLS()
				defer srv.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, "POST", srv.URL, u)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Expect", "100-continue")
				req.ContentLength = int64(len(payload))
				s := raw.NewSender()
				defer s.Close()
				resp, err := s.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true})
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				select {
				case <-u.closed:
				case <-ctx.Done():
					t.Fatal("request body left open")
				}
				if accept && resp.StatusCode != 201 || !accept && (resp.StatusCode != 413 || u.reads.Load() != 0) {
					t.Fatalf("status %d, body reads %d", resp.StatusCode, u.reads.Load())
				}
			})
		}
	}
}

func TestStreamCancelDuringTLS(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, shutdown := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/close=%t", proto, shutdown), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				s := raw.NewSender()
				defer s.Close()
				hello := make(chan struct{})
				peerClosed := make(chan error, 1)
				opts := peer(t, func(conn net.Conn) error {
					var first [1]byte
					if _, err := io.ReadFull(conn, first[:]); err != nil {
						return err
					}
					close(hello)
					conn.SetReadDeadline(time.Now().Add(time.Second))
					_, err := io.Copy(io.Discard, conn)
					peerClosed <- err
					return nil
				})
				opts.Protocol = proto
				req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("https://127.0.0.1:%d/", opts.Port), nil)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { _, err := s.DoStream(req, opts); done <- err }()
				select {
				case <-hello:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if shutdown {
					s.Close()
				} else {
					cancel()
				}
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("request error: %v", err)
				}
				if err := <-peerClosed; err != nil {
					t.Fatalf("waiting for client to close socket: %v", err)
				}
			})
		}
	}
}

func TestStreamShortBody(t *testing.T) {
	const prefix = "a\x00\xff"
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "7")
				io.WriteString(w, prefix)
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.DoStream(req, raw.Options{Protocol: protocol, InsecureTLS: true})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			if string(data) != prefix || !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "io" {
				t.Fatalf("read %x, err=%v", data, err)
			}
		})
	}
}

func TestStreamResponseHeaderTimeout(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			handled := make(chan struct{})
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(handled)
				<-r.Context().Done()
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true, ReadTimeout: 100 * time.Millisecond})
			if resp != nil {
				defer resp.Body.Close()
			}
			var timeout net.Error
			if resp != nil || raw.GetErrorType(err) != "timeout" || !errors.As(err, &timeout) || !timeout.Timeout() || errors.Is(err, raw.ErrIncomplete) || ctx.Err() != nil {
				t.Fatalf("response %v, error %v, parent %v", resp, err, ctx.Err())
			}
			select {
			case <-handled:
			case <-ctx.Done():
				t.Fatal("server still waiting after header timeout")
			}
		})
	}
}

func TestStreamBodyDeadlineAfterPrefix(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "7")
				_, _ = io.WriteString(w, "abc")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			cause := errors.New("response budget expired")
			ctx, cancel := context.WithTimeoutCause(context.Background(), 500*time.Millisecond, cause)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			if string(got) != "abc" || raw.GetErrorType(err) != "timeout" || !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, cause) {
				t.Fatalf("received %q, read error %v", got, err)
			}
		})
	}
}

func TestStreamProtocolSwitch(t *testing.T) {
	const payload = "\x00\xff\r\n"
	for _, end := range []string{"close", "cancel", "sender close"} {
		t.Run(end, func(t *testing.T) {
			opts := peer(t, func(conn net.Conn) error {
				reader := bufio.NewReader(conn)
				req, err := http.ReadRequest(reader)
				if err != nil {
					return err
				}
				if req.Header.Get("Upgrade") != "echo" {
					return fmt.Errorf("upgrade %q", req.Header.Get("Upgrade"))
				}
				if _, err = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\nready"); err != nil {
					return err
				}
				buf := make([]byte, len(payload))
				if _, err = io.ReadFull(reader, buf); err != nil {
					return err
				}
				if string(buf) != payload {
					return fmt.Errorf("upload %x", buf)
				}
				if _, err = conn.Write(buf); err != nil {
					return err
				}
				_, err = reader.ReadByte()
				if !errors.Is(err, io.EOF) {
					return fmt.Errorf("expected peer close, got %v", err)
				}
				return nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://%s:%d/", opts.Host, opts.Port), nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "echo")
			if end == "cancel" {
				opts.StreamBodyReadTimeout = time.Nanosecond
			}
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.DoStream(req, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			socket, ok := resp.Body.(io.ReadWriteCloser)
			if !ok {
				t.Fatalf("status %d, body %T does not support writes", resp.StatusCode, resp.Body)
			}
			if _, err = io.WriteString(socket, payload); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, len("ready")+len(payload))
			if _, err = io.ReadFull(socket, buf); err != nil || string(buf) != "ready"+payload {
				t.Fatalf("read %x, error %v", buf, err)
			}
			done := make(chan error, 1)
			go func() { _, err := socket.Read(make([]byte, 1)); done <- err }()
			switch end {
			case "cancel":
				cancel()
			case "sender close":
				s.Close()
			default:
				socket.Close()
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("read succeeded after close")
				}
			case <-time.After(time.Second):
				t.Fatal("read remained blocked")
			}
		})
	}
}

func TestStreamCancelCause(t *testing.T) {
	const prefix = "a\x00\xff"
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, stage := range []string{"headers", "body", "complete"} {
			t.Run(proto+"/"+stage, func(t *testing.T) {
				started := make(chan struct{})
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if stage != "headers" {
						length := "9"
						if stage == "complete" {
							length = "3"
						}
						w.Header().Set("Content-Length", length)
						io.WriteString(w, prefix)
						w.(http.Flusher).Flush()
					}
					close(started)
					if stage != "complete" {
						<-r.Context().Done()
					}
				}))
				srv.EnableHTTP2 = true
				srv.StartTLS()
				defer srv.Close()
				parent, stop := context.WithTimeout(context.Background(), 3*time.Second)
				defer stop()
				ctx, cancel := context.WithCancelCause(parent)
				defer cancel(nil)
				cause := errors.New("application stopped transfer")
				req, err := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				sender := raw.NewSender()
				defer sender.Close()
				if stage == "headers" {
					go func() {
						select {
						case <-started:
							cancel(cause)
						case <-ctx.Done():
						}
					}()
				}
				resp, err := sender.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true})
				if stage != "headers" {
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					var got [len(prefix)]byte
					if _, err := io.ReadFull(resp.Body, got[:]); err != nil || string(got[:]) != prefix {
						t.Fatalf("prefix %x, error %v", got, err)
					}
					if stage == "complete" {
						if _, err := resp.Body.Read(got[:]); err != io.EOF {
							t.Fatalf("expected EOF, got %v", err)
						}
					}
					cancel(cause)
					_, err = resp.Body.Read(got[:])
					if stage == "complete" {
						if err != io.EOF {
							t.Fatalf("completed body: %v", err)
						}
						return
					}
				}
				if !errors.Is(err, cause) || !errors.Is(err, context.Canceled) || errors.Is(err, raw.ErrIncomplete) != (stage == "body") {
					t.Fatalf("incorrect transfer outcome: %v", err)
				}
			})
		}
	}
}

func TestStreamPeerAbortAndBodyClose(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, mode := range []string{"abort", "close"} {
			t.Run(proto+"/"+mode, func(t *testing.T) {
				release := make(chan struct{})
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Length", "8")
					_, _ = w.Write([]byte{0, 255})
					w.(http.Flusher).Flush()
					select {
					case <-release:
						panic(http.ErrAbortHandler)
					case <-r.Context().Done():
					}
				}))
				srv.EnableHTTP2 = true
				srv.StartTLS()
				defer srv.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				s := raw.NewSender()
				defer s.Close()
				req, err := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := s.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true})
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var prefix [2]byte
				if _, err := io.ReadFull(resp.Body, prefix[:]); err != nil || prefix != [2]byte{0, 255} {
					t.Fatalf("prefix %x error %v", prefix, err)
				}
				if mode == "close" {
					if err := resp.Body.Close(); err != nil {
						t.Fatal(err)
					}
				} else {
					close(release)
				}
				n, err := resp.Body.Read(prefix[:])
				if n != 0 || err == nil || errors.Is(err, raw.ErrIncomplete) != (mode == "abort") {
					t.Fatalf("next read returned %d, %v", n, err)
				}
			})
		}
	}
}

type rejectedUpload struct {
	reads, closes int
	closeErr      error
}

func (u *rejectedUpload) Read([]byte) (int, error) {
	u.reads++
	return 0, io.EOF
}
func (u *rejectedUpload) Close() error {
	u.closes++
	return u.closeErr
}

func TestStreamRejectedUploadCleanup(t *testing.T) {
	for _, stage := range []string{"url", "protocol", "closed"} {
		t.Run(stage, func(t *testing.T) {
			s := raw.NewSender()
			defer s.Close()
			u := &rejectedUpload{closeErr: errors.New("upload cleanup failed")}
			req, err := http.NewRequest("POST", "https://localhost/", u)
			if err != nil {
				t.Fatal(err)
			}
			var opts raw.Options
			switch stage {
			case "url":
				req.URL = nil
			case "protocol":
				opts.Protocol = "unsupported"
			case "closed":
				s.Close()
			}
			resp, err := s.DoStream(req, opts)
			if resp != nil || !errors.Is(err, u.closeErr) || !errors.Is(err, &raw.TransportError{Type: raw.ErrorTypeIO}) || u.reads != 0 || u.closes != 1 {
				t.Fatalf("response %v err %v reads %d closes %d", resp, err, u.reads, u.closes)
			}
			if stage == "closed" {
				if !errors.Is(err, net.ErrClosed) {
					t.Fatalf("lost sender closure: %v", err)
				}
			} else if raw.GetErrorType(err) != "validation" {
				t.Fatalf("lost primary validation error: %v", err)
			}
		})
	}
}

func TestClientRejectsInvalidStreamingRequest(t *testing.T) {
	c := client.New()
	defer c.Close()
	if resp, err := c.DoStream(nil, client.Options{}); resp != nil || raw.GetErrorType(err) != "validation" {
		t.Fatalf("nil request: resp=%v err=%v", resp, err)
	}
	for _, tc := range []struct{ name, target, protocol string }{
		{"missing URL", "", ""},
		{"relative URL", "/file", ""},
		{"missing host", "http:///file", ""},
		{"unsupported scheme", "file://localhost/file", ""},
		{"unsupported protocol", "http://127.0.0.1:1/", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &rejectedUpload{closeErr: errors.New("cleanup error")}
			req, err := http.NewRequest("POST", tc.target, source)
			if err != nil {
				t.Fatal(err)
			}
			if tc.target == "" {
				req.URL = nil
			}
			var lookups atomic.Int32
			trace := &httptrace.ClientTrace{GetConn: func(string) { lookups.Add(1) }}
			req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
			resp, err := c.DoStream(req, client.Options{Protocol: tc.protocol})
			if n := lookups.Load(); n != 0 {
				t.Fatalf("invalid request initiated %d connection lookups", n)
			}
			if resp != nil || raw.GetErrorType(err) != "validation" || !errors.Is(err, source.closeErr) || source.reads != 0 || source.closes != 1 {
				t.Fatalf("resp=%v err=%v reads=%d closes=%d", resp, err, source.reads, source.closes)
			}
		})
	}
}

type failingStreamUpload struct {
	io.Reader
	readErr, closeErr error
	closes            atomic.Int32
}

func (u *failingStreamUpload) Read(p []byte) (int, error) {
	if u.readErr != nil {
		return 0, u.readErr
	}
	return u.Reader.Read(p)
}

func (u *failingStreamUpload) Close() error {
	u.closes.Add(1)
	return u.closeErr
}

func TestStreamFailedUploadCleanup(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			sender := raw.NewSender()
			defer sender.Close()
			for _, stage := range []string{"source read", "connection setup"} {
				t.Run(stage, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					source := &failingStreamUpload{readErr: errors.New("upload source failed"), closeErr: errors.New("upload cleanup failed")}
					req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, source)
					if err != nil {
						t.Fatal(err)
					}
					opts := raw.Options{Protocol: protocol, InsecureTLS: true}
					category := "io"
					if stage == "connection setup" {
						opts.Proxy = &raw.ProxyConfig{Type: "http", Host: "127.0.0.1", Port: -1}
						category = "validation"
					}
					response, err := sender.DoStream(req, opts)
					if response != nil {
						response.Body.Close()
					}
					if response != nil || raw.GetErrorType(err) != category || !errors.Is(err, source.closeErr) ||
						errors.Is(err, source.readErr) != (stage == "source read") || source.closes.Load() != 1 {
						t.Fatalf("response=%v, close calls=%d, error=%v", response, source.closes.Load(), err)
					}
				})
			}
		})
	}
}

func TestStreamSuccessfulUploadCleanup(t *testing.T) {
	const payload = "source\x00data"
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		sent, err := io.ReadAll(req.Body)
		if err != nil || string(sent) != payload {
			t.Errorf("request payload=%q, error=%v", sent, err)
		}
		if req.URL.Path == "/empty" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		fmt.Fprint(w, "received")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, tc := range []struct {
			path, body string
			status     int
		}{{"/body", "received", 200}, {"/empty", "", 204}} {
			t.Run(protocol+tc.path, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				sender := raw.NewSender()
				defer sender.Close()
				source := &failingStreamUpload{Reader: strings.NewReader(payload), closeErr: errors.New("outbound source cleanup failed")}
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+tc.path, source)
				if err != nil {
					t.Fatal(err)
				}
				req.ContentLength = int64(len(payload))
				resp, err := sender.DoStream(req, raw.Options{Protocol: protocol, InsecureTLS: true})
				if err != nil || resp == nil {
					t.Fatalf("response=%v, error=%v", resp, err)
				}
				defer resp.Body.Close()
				got, readErr := io.ReadAll(resp.Body)
				if readErr != nil || string(got) != tc.body || resp.StatusCode != tc.status {
					t.Fatalf("status=%d, body=%q, error=%v", resp.StatusCode, got, readErr)
				}
				closeErr := resp.Body.Close()
				if !errors.Is(closeErr, source.closeErr) || raw.GetErrorType(closeErr) != "io" ||
					resp.Body.Close() != closeErr || source.closes.Load() != 1 {
					t.Fatalf("close calls=%d, error=%v", source.closes.Load(), closeErr)
				}
			})
		}
	}
}

func TestStreamUpgradeUploadCleanup(t *testing.T) {
	const upload = "source\x00data"
	const message = "echo"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		got, err := io.ReadAll(req.Body)
		if err != nil || string(got) != upload {
			t.Errorf("upload=%q, error=%v", got, err)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		_, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		if err != nil {
			t.Error(err)
			return
		}
		if err := rw.Flush(); err != nil {
			t.Error(err)
			return
		}
		if _, err := io.CopyN(conn, rw, int64(len(message))); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	sender := raw.NewSender()
	defer sender.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	source := &failingStreamUpload{Reader: strings.NewReader(upload), closeErr: errors.New("outbound source cleanup failed")}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, source)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "echo")
	req.ContentLength = int64(len(upload))
	resp, err := sender.DoStream(req, raw.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rw, ok := resp.Body.(io.ReadWriteCloser)
	if !ok || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status=%d, body=%T", resp.StatusCode, resp.Body)
	}
	if _, err := io.WriteString(rw, message); err != nil {
		t.Fatal(err)
	}
	p := make([]byte, len(message))
	if _, err := io.ReadFull(rw, p); err != nil || string(p) != message {
		t.Fatalf("read=%q, error=%v", p, err)
	}
	closeErr := resp.Body.Close()
	if !errors.Is(closeErr, source.closeErr) || raw.GetErrorType(closeErr) != "io" ||
		resp.Body.Close() != closeErr || source.closes.Load() != 1 {
		t.Fatalf("close calls=%d, error=%v", source.closes.Load(), closeErr)
	}
}

type shutdownUpload struct {
	sender *raw.Sender
	done   chan struct{}
	once   sync.Once
}

func (u *shutdownUpload) Read([]byte) (int, error) {
	u.once.Do(func() {
		u.sender.Close()
		close(u.done)
	})
	return 0, io.EOF
}

func TestStreamShutdownFromUpload(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			s := raw.NewSender()
			source := &shutdownUpload{sender: s, done: make(chan struct{})}
			req, err := http.NewRequestWithContext(ctx, "POST", server.URL, source)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				resp, err := s.DoStream(req, raw.Options{Protocol: protocol, InsecureTLS: true})
				if resp != nil {
					resp.Body.Close()
				}
				done <- err
			}()
			select {
			case <-source.done:
			case <-ctx.Done():
				t.Fatal("Sender.Close stalled inside upload reader")
			}
			select {
			case err := <-done:
				if !errors.Is(err, net.ErrClosed) {
					t.Fatalf("shutdown error: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("stream did not return after shutdown")
			}
		})
	}
}

type intermittentUpload struct {
	invalidCount bool
	emptyReads   int
	reads        int
	closed       chan struct{}
	once         sync.Once
	finalErr     error
}

func (u *intermittentUpload) Read(p []byte) (int, error) {
	u.reads++
	if u.reads <= u.emptyReads {
		return 0, nil
	}
	if u.invalidCount {
		return len(p) + 1, u.finalErr
	}
	if u.finalErr != nil {
		return 0, u.finalErr
	}
	if u.reads > u.emptyReads+1 {
		return 0, io.EOF
	}
	return copy(p, "tail"), io.EOF
}
func (u *intermittentUpload) Close() error { u.once.Do(func() { close(u.closed) }); return nil }

func TestStreamingUploadReadProgress(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, mode := range []string{"intermittent", "stalled", "source error", "invalid count", "early EOF"} {
			t.Run(proto+"/"+mode, func(t *testing.T) {
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					p, err := io.ReadAll(r.Body)
					if err != nil {
						<-r.Context().Done()
						return
					}
					w.Write(p)
				}))
				server.EnableHTTP2 = true
				server.StartTLS()
				defer server.Close()
				source := &intermittentUpload{emptyReads: 3, closed: make(chan struct{})}
				if mode == "stalled" {
					source.emptyReads = 200
					source.finalErr = errors.New("reader guard exceeded")
				}
				if mode == "source error" || mode == "invalid count" {
					source.invalidCount = mode == "invalid count"
					source.finalErr = errors.New("upload source failed")
				}
				sender := raw.NewSender()
				defer sender.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, "POST", server.URL, source)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "early EOF" {
					req.ContentLength = 5 // source delivers four bytes together with EOF
				}
				resp, err := sender.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true})
				if resp != nil {
					defer resp.Body.Close()
				}
				if mode == "intermittent" {
					if err != nil {
						t.Fatal(err)
					}
					got, err := io.ReadAll(resp.Body)
					if err != nil || string(got) != "tail" {
						t.Fatalf("echo %q: %v", got, err)
					}
				} else {
					want := source.finalErr
					if mode == "early EOF" {
						want = io.ErrUnexpectedEOF
					}
					if mode == "stalled" {
						want = io.ErrNoProgress
					}
					category := "io"
					if mode == "invalid count" {
						category = "validation"
					}
					if !errors.Is(err, want) || raw.GetErrorType(err) != category {
						t.Errorf("upload error %v, want %s with %v", err, category, want)
					}
				}
				select {
				case <-source.closed:
				case <-ctx.Done():
					t.Fatal("upload source not closed")
				}
			})
		}
	}
}

func TestStreamingUploadExcessLength(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			const size = 128 << 10
			data := bytes.Repeat([]byte("ab"), size/2)
			started := make(chan struct{})
			received := make(chan []byte, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				first := make([]byte, 1)
				n, _ := io.ReadFull(r.Body, first)
				close(started)
				tail, _ := io.ReadAll(r.Body)
				received <- append(first[:n], tail...)
				select {
				case <-r.Context().Done():
				case <-ctx.Done():
				}
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			reader, writer := io.Pipe()
			defer writer.Close()
			go func() {
				defer writer.Close()
				if _, err := writer.Write(data[:size/2]); err != nil {
					return
				}
				select {
				case <-started:
					writer.Write(append(bytes.Clone(data[size/2:]), '!'))
				case <-ctx.Done():
				}
			}()
			req, err := http.NewRequestWithContext(ctx, "POST", server.URL, reader)
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = size
			sender := raw.NewSender()
			defer sender.Close()
			resp, err := sender.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true})
			if resp != nil {
				resp.Body.Close()
			}
			if raw.GetErrorType(err) != "validation" {
				t.Errorf("expected upload length validation error, got %v", err)
			}
			select {
			case got := <-received:
				if len(got) == 0 || !bytes.HasPrefix(data, got) {
					t.Fatalf("server received invalid prefix (%d bytes)", len(got))
				}
			case <-ctx.Done():
				t.Fatal("server did not finish reading")
			}
		})
	}
}

func TestStreamRepeatedResponseFields(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			interim := make(chan []string, 1)
			finishBody := make(chan struct{})
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (r.ProtoMajor == 2) != (proto == "http/2") {
					t.Errorf("negotiated %s", r.Proto)
				}
				h := w.Header()
				h.Add("Link", "</a>; rel=preload")
				h.Add("Link", "</b>; rel=preload")
				w.WriteHeader(http.StatusEarlyHints)
				h.Del("Link")
				h.Add("Set-Cookie", wsCookieRoot)
				h.Add("Set-Cookie", wsCookieAccount)
				h.Set("Trailer", "X-Result")
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				select {
				case <-finishBody:
				case <-r.Context().Done():
					return
				}
				io.WriteString(w, "done")
				h.Add("X-Result", "one,two")
				h.Add("X-Result", "three")
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			releaseBody := sync.OnceFunc(func() { close(finishBody) })
			defer releaseBody()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
				Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
					if code != http.StatusEarlyHints {
						return fmt.Errorf("unexpected interim status %d", code)
					}
					interim <- slices.Clone(h.Values("Link"))
					return nil
				},
			})
			req, err := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			sender := raw.NewSender()
			defer sender.Close()
			resp, err := sender.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			select {
			case values := <-interim:
				if !slices.Equal(values, []string{"</a>; rel=preload", "</b>; rel=preload"}) {
					t.Fatalf("early links %q", values)
				}
			default:
				t.Fatal("missing early hints")
			}
			if resp.StatusCode != http.StatusOK || len(resp.Header.Values("Link")) != 0 {
				t.Fatalf("unexpected final response %d %v", resp.StatusCode, resp.Header)
			}
			checkHandshakeCookies(t, resp)
			releaseBody()
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != "done" || !slices.Equal(resp.Trailer.Values("X-Result"), []string{"one,two", "three"}) {
				t.Fatalf("body %q trailers %v error %v", body, resp.Trailer, err)
			}
		})
	}
}

func TestStreamResponseHeaderLimit(t *testing.T) {
	const headerSize = 8192
	padding := string(bytes.Repeat([]byte("x"), headerSize))
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Padding", padding)
				w.Write([]byte("ok"))
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			sender := raw.NewSender()
			defer sender.Close()
			for _, limit := range []uint32{1024, 16384, 0} {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				req, err := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
				if err != nil {
					cancel()
					t.Fatal(err)
				}
				resp, err := sender.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true, StreamMaxResponseHeaderBytes: limit})
				if resp != nil {
					got, readErr := io.ReadAll(resp.Body)
					resp.Body.Close()
					if readErr != nil || string(got) != "ok" || resp.Header.Get("X-Padding") != padding {
						t.Errorf("limit %d: invalid response: %v", limit, readErr)
					}
				}
				cancel()
				if limit == 1024 {
					if err == nil || resp != nil || errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("limit %d: expected header rejection, got %v", limit, err)
					}
				} else if err != nil || resp == nil {
					t.Errorf("limit %d: expected full response, got %v", limit, err)
				}
			}
		})
	}
}

func BenchmarkStreamFileUpload(b *testing.B) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hash := sha256.New()
		n, err := io.Copy(hash, r.Body)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		fmt.Fprintf(w, "%d %d %x", r.ProtoMajor, n, hash.Sum(nil))
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, size := range []int{1 << 20, 16 << 20} {
			b.Run(fmt.Sprintf("%s/%dMiB", proto, size>>20), func(b *testing.B) {
				f, err := os.CreateTemp(b.TempDir(), "upload")
				if err != nil {
					b.Fatal(err)
				}
				hash := sha256.New()
				out := io.MultiWriter(f, hash)
				block := make([]byte, 32<<10)
				for i := 0; i < size/len(block); i++ {
					binary.BigEndian.PutUint32(block, uint32(i))
					if _, err := out.Write(block); err != nil {
						f.Close()
						b.Fatal(err)
					}
				}
				if err := f.Close(); err != nil {
					b.Fatal(err)
				}
				major := 1
				if proto == "http/2" {
					major = 2
				}
				want := fmt.Sprintf("%d %d %x", major, size, hash.Sum(nil))
				sender := raw.NewSender()
				defer sender.Close()
				b.SetBytes(int64(size))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					source, err := os.Open(f.Name())
					if err != nil {
						b.Fatal(err)
					}
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					req, err := http.NewRequestWithContext(ctx, "POST", server.URL, source)
					if err != nil {
						source.Close()
						cancel()
						b.Fatal(err)
					}
					req.ContentLength = int64(size)
					resp, err := sender.DoStream(req, raw.Options{Protocol: proto, TLSConfig: &tls.Config{RootCAs: roots}})
					if err != nil {
						cancel()
						b.Fatal(err)
					}
					got, err := io.ReadAll(resp.Body)
					resp.Body.Close()
					cancel()
					if err != nil || string(got) != want {
						b.Fatalf("server reported %q, error %v", got, err)
					}
				}
			})
		}
	}
}

func TestStreamTLSHandshakeState(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			peerStates := make(chan tls.ConnectionState, 2)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				peerStates <- *r.TLS
				io.WriteString(w, "done")
			}))
			server.EnableHTTP2 = proto == "http/2"
			server.StartTLS()
			defer server.Close()
			roots := x509.NewCertPool()
			roots.AddCert(server.Certificate())
			opts := raw.Options{Protocol: proto, TLSConfig: &tls.Config{
				ServerName: "example.com", RootCAs: roots, ClientSessionCache: tls.NewLRUClientSessionCache(2),
			}}
			s := raw.NewSender()
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, resumed := range []bool{false, true} {
				req, err := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := s.DoStream(req, opts)
				if err != nil {
					t.Fatal(err)
				}
				body, readErr := io.ReadAll(resp.Body)
				closeErr := resp.Body.Close()
				if readErr != nil || closeErr != nil || string(body) != "done" {
					t.Fatalf("body %q, read %v, close %v", body, readErr, closeErr)
				}
				peer := <-peerStates
				state := resp.TLS
				if state == nil || !state.HandshakeComplete || state.DidResume != resumed || state.DidResume != peer.DidResume ||
					state.ServerName != peer.ServerName || state.NegotiatedProtocol != peer.NegotiatedProtocol ||
					state.Version != peer.Version || state.CipherSuite != peer.CipherSuite || len(state.VerifiedChains) == 0 ||
					len(state.PeerCertificates) == 0 || !state.PeerCertificates[0].Equal(server.Certificate()) {
					t.Fatalf("resumed=%t, client state %+v, peer SNI %q and ALPN %q", resumed, state, peer.ServerName, peer.NegotiatedProtocol)
				}
			}
		})
	}
}

type stalledUpload struct {
	*io.PipeReader
	entered chan struct{}
	closed  chan struct{}
	start   sync.Once
	closes  atomic.Int32
}

func (u *stalledUpload) Read(p []byte) (int, error) {
	u.start.Do(func() { close(u.entered) })
	return u.PipeReader.Read(p)
}

func (u *stalledUpload) Close() error {
	err := u.PipeReader.Close()
	if u.closes.Add(1) == 1 {
		close(u.closed)
	}
	return err
}

func TestCancelStalledUpload(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, shutdown := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/senderClose=%t", protocol, shutdown), func(t *testing.T) {
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					io.Copy(io.Discard, r.Body)
				}))
				server.EnableHTTP2 = true
				server.StartTLS()
				defer server.Close()
				sender := raw.NewSender()
				defer sender.Close()
				reader, writer := io.Pipe()
				defer writer.Close()
				source := &stalledUpload{PipeReader: reader, entered: make(chan struct{}), closed: make(chan struct{})}
				ctx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)
				req, err := http.NewRequestWithContext(ctx, "POST", server.URL, source)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() {
					resp, err := sender.DoStream(req, raw.Options{Protocol: protocol, InsecureTLS: true})
					if resp != nil {
						resp.Body.Close()
					}
					done <- err
				}()
				select {
				case <-source.entered:
				case <-time.After(3 * time.Second):
					t.Fatal("upload reader never started")
				}
				cause := errors.New("upload canceled")
				if shutdown {
					cause = net.ErrClosed
					sender.Close()
				} else {
					cancel(cause)
				}
				select {
				case err := <-done:
					if !errors.Is(err, cause) || !errors.Is(err, context.Canceled) {
						t.Fatalf("lost upload cancellation: %v", err)
					}
					select {
					case <-source.closed:
					case <-time.After(3 * time.Second):
						t.Fatal("upload source still open")
					}
					if n := source.closes.Load(); n != 1 {
						t.Fatalf("upload closed %d times", n)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("upload remained blocked after cancellation")
				}
			})
		}
	}
}

func TestCloseEarlyMultipartResponse(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			release := make(chan struct{})
			prefix := []byte{0, 255, 7, 23}
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor == 1 {
					if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
						t.Error(err)
						return
					}
				}
				form, err := r.MultipartReader()
				if err != nil {
					t.Error(err)
					return
				}
				part, err := form.NextPart()
				if err != nil {
					t.Error(err)
					return
				}
				p := make([]byte, len(prefix))
				if _, err := io.ReadFull(part, p); err != nil || !bytes.Equal(p, prefix) || part.FileName() != "file.bin" {
					t.Errorf("part prefix %x: %v", p, err)
					return
				}
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				io.WriteString(w, "limit")
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-ctx.Done():
				}
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			defer close(release)
			pr, pw := io.Pipe()
			defer pw.Close()
			source := &stalledUpload{PipeReader: pr, entered: make(chan struct{}), closed: make(chan struct{})}
			form := multipart.NewWriter(pw)
			req, err := http.NewRequestWithContext(ctx, "POST", server.URL, source)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", form.FormDataContentType())
			produced := make(chan error, 1)
			go func() {
				part, err := form.CreateFormFile("file", "file.bin")
				if err == nil {
					_, err = part.Write(prefix)
				}
				produced <- err
			}()
			sender := raw.NewSender()
			defer sender.Close()
			resp, err := sender.DoStream(req, raw.Options{Protocol: protocol, InsecureTLS: true})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			p := make([]byte, 5)
			if _, err := io.ReadFull(resp.Body, p); err != nil || string(p) != "limit" || resp.StatusCode != 413 {
				t.Fatalf("response status %d prefix %q: %v", resp.StatusCode, p, err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-source.closed:
			case <-ctx.Done():
				t.Fatal("closing early response left upload open")
			}
			if err := <-produced; err != nil {
				t.Fatal(err)
			}
			if _, err := pw.Write(prefix); !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("producer after close: %v", err)
			}
			if ctx.Err() != nil || source.closes.Load() != 1 {
				t.Fatalf("parent %v, source closed %d times", ctx.Err(), source.closes.Load())
			}
		})
	}
}

func TestStreamBodyReadTimeout(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			const timeout = 80 * time.Millisecond
			ended := make(chan struct{})
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(ended)
				if (r.ProtoMajor == 2) != (proto == "http/2") {
					t.Errorf("unexpected protocol %s", r.Proto)
				}
				w.Header().Add("Set-Cookie", wsCookieRoot)
				w.Header().Add("Set-Cookie", wsCookieAccount)
				w.Header().Set("Content-Length", "8")
				io.WriteString(w, "part")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true, StreamBodyReadTimeout: timeout})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			checkHandshakeCookies(t, resp)
			time.Sleep(2 * timeout)
			var prefix [4]byte
			if _, err := io.ReadFull(resp.Body, prefix[:]); err != nil || string(prefix[:]) != "part" {
				t.Fatalf("delayed first read %q: %v", prefix, err)
			}
			_, err = resp.Body.Read(prefix[:])
			if raw.GetErrorType(err) != "timeout" || !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				t.Fatalf("stalled read: %v, caller context: %v", err, ctx.Err())
			}
			select {
			case <-ended:
			case <-ctx.Done():
				t.Fatal("origin did not observe cancellation")
			}
		})
	}
}

func TestStreamResponseBodyLimit(t *testing.T) {
	const limit = 128 << 10
	source := bytes.Repeat([]byte{0, 255, 'x'}, limit/3+8)
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			overflowCanceled := make(chan struct{})
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (r.ProtoMajor == 2) != (protocol == "http/2") {
					t.Errorf("unexpected protocol %s", r.Proto)
				}
				size := limit
				switch r.URL.Path {
				case "/short":
					w.Header().Set("Content-Length", fmt.Sprint(limit+1))
				case "/over", "/pending":
					size++
				case "/more":
					size++
					w.Header().Set("Content-Length", fmt.Sprint(size))
				default:
					w.Header().Set("Trailer", "X-End")
				}
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				w.Write(source[:size])
				if r.URL.Path == "/pending" || r.URL.Path == "/stall" || r.URL.Path == "/close" {
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					if r.URL.Path == "/pending" {
						close(overflowCanceled)
					}
				}
				if r.URL.Path == "/exact" {
					w.Header().Set("X-End", "complete")
				}
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			sender := raw.NewSender()
			defer sender.Close()
			for _, path := range []string{"/exact", "/short", "/over", "/more", "/pending", "/stall", "/close"} {
				t.Run(path[1:], func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					req, err := http.NewRequestWithContext(ctx, "GET", server.URL+path, nil)
					if err != nil {
						t.Fatal(err)
					}
					opts := raw.Options{Protocol: protocol, InsecureTLS: true, StreamMaxResponseBodyBytes: limit}
					if path == "/stall" {
						opts.StreamBodyReadTimeout = 100 * time.Millisecond
					}
					resp, err := sender.DoStream(req, opts)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					if path == "/close" {
						got := make([]byte, limit)
						if _, err := io.ReadFull(resp.Body, got); err != nil || !bytes.Equal(got, source[:limit]) {
							t.Fatalf("read up to limit: %v", err)
						}
						done := make(chan error, 1)
						go func() {
							var p [1]byte
							n, err := resp.Body.Read(p[:])
							if n != 0 {
								err = fmt.Errorf("unexpected data after limit: %d", n)
							}
							done <- err
						}()
						select {
						case err := <-done:
							t.Fatalf("read ended before close: %v", err)
						case <-time.After(20 * time.Millisecond):
						}
						if err := resp.Body.Close(); err != nil {
							t.Fatal(err)
						}
						select {
						case err := <-done:
							if !errors.Is(err, net.ErrClosed) || errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "io" {
								t.Fatalf("local close: %v", err)
							}
						case <-ctx.Done():
							t.Fatal("limit probe stayed blocked after Close")
						}
						var p [1]byte
						if n, err := resp.Body.Read(p[:]); n != 0 || !errors.Is(err, net.ErrClosed) {
							t.Fatalf("after close: n=%d err=%v", n, err)
						}
						return
					}
					got, err := io.ReadAll(resp.Body)
					if !bytes.Equal(got, source[:limit]) {
						t.Fatalf("received %d bytes", len(got))
					}
					switch path {
					case "/exact":
						if err != nil || resp.Trailer.Get("X-End") != "complete" {
							t.Fatalf("err %v, trailers %v", err, resp.Trailer)
						}
					case "/stall":
						if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, raw.ErrIncomplete) || errors.Is(err, raw.ErrStreamBodyLimit) || ctx.Err() != nil {
							t.Fatalf("stalled at byte limit: %v", err)
						}
					case "/short":
						if !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(err, raw.ErrIncomplete) || errors.Is(err, raw.ErrStreamBodyLimit) {
							t.Fatal(err)
						}
					default:
						if !errors.Is(err, raw.ErrStreamBodyLimit) || !errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "io" || ctx.Err() != nil {
							t.Fatal(err)
						}
						if path == "/pending" {
							select {
							case <-overflowCanceled:
							case <-ctx.Done():
								t.Fatal("origin remained active after overflow")
							}
						}
						n, again := resp.Body.Read(make([]byte, 1))
						if n != 0 || !errors.Is(again, raw.ErrStreamBodyLimit) {
							t.Fatalf("next read %d %v", n, again)
						}
						if err := resp.Body.Close(); err != nil {
							t.Fatal(err)
						}
						for _, p := range [][]byte{nil, make([]byte, 1)} {
							if n, err := resp.Body.Read(p); n != 0 || !errors.Is(err, net.ErrClosed) {
								t.Fatalf("after closing oversized response: bytes=%d error=%v", n, err)
							}
						}
					}
				})
			}
		})
	}
}

func TestStreamUploadCancelInsideRead(t *testing.T) {
	prefix := bytes.Repeat([]byte{0, 255, 1, 2}, 32<<10)
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, known := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/known=%t", proto, known), func(t *testing.T) {
				entered := make(chan struct{})
				received := make(chan []byte, 1)
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if (r.ProtoMajor == 2) != (proto == "http/2") || (r.ContentLength >= 0) != known {
						t.Errorf("protocol %s, length %d", r.Proto, r.ContentLength)
					}
					var first [1]byte
					n, _ := io.ReadFull(r.Body, first[:])
					close(entered)
					rest, _ := io.ReadAll(r.Body)
					received <- append(first[:n], rest...)
				}))
				server.EnableHTTP2 = true
				server.StartTLS()
				defer server.Close()
				sender := raw.NewSender()
				defer sender.Close()
				guard, stop := context.WithTimeout(context.Background(), 5*time.Second)
				defer stop()
				ctx, cancel := context.WithCancelCause(guard)
				defer cancel(nil)
				cause := errors.New("source withdrew final chunk")
				const tail = "withdrawn"
				source := io.MultiReader(bytes.NewReader(prefix), uploadReaderFunc(func(p []byte) (int, error) {
					select {
					case <-entered:
						cancel(cause)
						return copy(p, tail), io.EOF
					case <-guard.Done():
						return 0, guard.Err()
					}
				}))
				req, err := http.NewRequestWithContext(ctx, "POST", server.URL, source)
				if err != nil {
					t.Fatal(err)
				}
				if known {
					req.ContentLength = int64(len(prefix) + len(tail))
				}
				resp, err := sender.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true})
				if resp != nil {
					resp.Body.Close()
				}
				if !errors.Is(err, cause) || !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				select {
				case got := <-received:
					if len(got) == 0 || !bytes.HasPrefix(prefix, got) {
						t.Fatalf("origin received %d bytes, expected a prefix of %d", len(got), len(prefix))
					}
				case <-guard.Done():
					t.Fatal("origin did not finish reading upload")
				}
			})
		}
	}
}

func TestStreamHTTP2ALPNFallback(t *testing.T) {
	payload := bytes.Repeat([]byte{0, 255, 13, 10}, 32<<10)
	for _, tc := range []struct {
		name, alpn, proto string
		fallback          bool
	}{
		{"h2 selected", "h2", "HTTP/2.0", true},
		{"http1 selected", "http/1.1", "HTTP/1.1", true},
		{"legacy no alpn", "", "HTTP/1.1", true},
		{"strict no alpn", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var handshakes, requests atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Proto != tc.proto || r.Method != http.MethodPost || r.URL.RequestURI() != "/upload?x=%2B" || r.TLS.NegotiatedProtocol != tc.alpn {
					t.Errorf("unexpected request %s %s %s ALPN=%q", r.Proto, r.Method, r.RequestURI, r.TLS.NegotiatedProtocol)
				}
				got, err := io.ReadAll(io.LimitReader(r.Body, int64(len(payload)+1)))
				if err != nil || !bytes.Equal(got, payload) {
					t.Errorf("upload length %d, error %v", len(got), err)
				}
				w.Write([]byte{0, 'o', 'k', 255})
			}))
			server.EnableHTTP2 = tc.alpn == "h2"
			next := []string{}
			if tc.alpn != "" {
				next = append(next, tc.alpn)
			}
			server.TLS = &tls.Config{
				NextProtos: next,
				GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
					handshakes.Add(1)
					return nil, nil
				},
			}
			server.StartTLS()
			defer server.Close()
			roots := x509.NewCertPool()
			roots.AddCert(server.Certificate())
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/upload?x=%2B", bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			req.GetBody = nil
			sender := raw.NewSender()
			defer sender.Close()
			resp, err := sender.DoStream(req, raw.Options{
				Protocol: "http/2", EnableProtocolFallback: tc.fallback,
				TLSConfig: &tls.Config{RootCAs: roots},
			})
			if handshakes.Load() != 1 {
				t.Fatalf("handshakes=%d", handshakes.Load())
			}
			if !tc.fallback {
				if resp != nil || !errors.Is(err, raw.ErrHTTP2NotNegotiated) || requests.Load() != 0 {
					t.Fatalf("strict request: response=%v err=%v requests=%d", resp, err, requests.Load())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.Proto != tc.proto || resp.TLS.NegotiatedProtocol != tc.alpn ||
				!bytes.Equal(body, []byte{0, 'o', 'k', 255}) || requests.Load() != 1 {
				t.Fatalf("protocol=%s ALPN=%q payload=%x requests=%d error=%v", resp.Proto, resp.TLS.NegotiatedProtocol, body, requests.Load(), err)
			}
		})
	}
}

func TestStreamInformationalResponseLimit(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, tc := range []struct {
			name                 string
			limit                uint32
			sent, callbacks      int
			hook, abort, exceeds bool
		}{
			{name: "exact", limit: 2, sent: 2, hook: true, callbacks: 2},
			{name: "over", limit: 2, sent: 3, hook: true, callbacks: 2, exceeds: true},
			{name: "over without hook", limit: 1, sent: 2, exceeds: true},
			{name: "default with hook", sent: 33, hook: true, callbacks: 32, exceeds: true},
			{name: "callback abort", limit: 2, sent: 2, hook: true, callbacks: 1, abort: true},
		} {
			t.Run(proto+"/"+tc.name, func(t *testing.T) {
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("X-Hint", "fixture")
					for range tc.sent {
						w.WriteHeader(http.StatusEarlyHints)
					}
					io.WriteString(w, "done")
				}))
				server.EnableHTTP2 = true
				server.StartTLS()
				defer server.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				abort := errors.New("application rejected early hint")
				var seen atomic.Int32
				var gotConn atomic.Bool
				if tc.hook {
					ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
						GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) },
						Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
							index := seen.Add(1) - 1
							if code != http.StatusEarlyHints || h.Get("X-Hint") != "fixture" {
								return fmt.Errorf("unexpected interim response %d %v at %d", code, h, index)
							}
							if tc.abort {
								return abort
							}
							return nil
						},
					})
				}
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				s := raw.NewSender()
				defer s.Close()
				resp, err := s.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true, MaxInformationalResponses: tc.limit})
				if resp != nil {
					defer resp.Body.Close()
				}
				if int(seen.Load()) != tc.callbacks {
					t.Fatalf("delivered %d callbacks, want %d", seen.Load(), tc.callbacks)
				}
				switch {
				case tc.exceeds:
					if resp != nil || raw.GetErrorType(err) != "protocol" {
						t.Fatalf("expected protocol failure: resp=%v, err=%v", resp, err)
					}
				case tc.abort:
					if resp != nil || !errors.Is(err, abort) {
						t.Fatalf("expected caller error: resp=%v, err=%v", resp, err)
					}
				default:
					if err != nil || resp == nil || !gotConn.Load() {
						t.Fatalf("resp=%v err=%v gotConn=%t", resp, err, gotConn.Load())
					}
					body, err := io.ReadAll(resp.Body)
					if err != nil || string(body) != "done" || resp.StatusCode != http.StatusOK {
						t.Fatalf("final response: body=%q headers=%v err=%v", body, resp.Header, err)
					}
				}
			})
		}
	}
}
