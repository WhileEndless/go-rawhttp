package rawhttp_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"github.com/WhileEndless/go-rawhttp/pkg/client"
	h2 "github.com/WhileEndless/go-rawhttp/pkg/http2"
)

type responseWriterFunc func([]byte) (int, error)

func (f responseWriterFunc) Write(p []byte) (int, error) { return f(p) }

func TestResponseBodyWriter(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		for _, mode := range []string{"stream", "failure", "short", "partial failure", "final write error", "negative count", "oversized count"} {
			t.Run(protocol+"/"+mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				first := []byte{'a', 0, 255}
				seen := make(chan struct{})
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if mode == "final write error" {
						w.Header().Set("Content-Length", "3")
					}
					w.Write(first)
					w.(http.Flusher).Flush()
					select {
					case <-seen:
					case <-r.Context().Done():
						return
					case <-ctx.Done():
						return
					}
					if mode == "stream" {
						io.WriteString(w, "end")
					}
				}))
				srv.EnableHTTP2 = true
				srv.StartTLS()
				defer srv.Close()
				addr := srv.Listener.Addr().(*net.TCPAddr)
				opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
				opts.InsecureTLS = true
				opts.Protocol = protocol
				var written bytes.Buffer
				var once sync.Once
				failure := errors.New("destination unavailable")
				opts.ResponseBodyWriter = responseWriterFunc(func(data []byte) (int, error) {
					once.Do(func() { close(seen) })
					if len(data) == 0 || len(data) != cap(data) {
						return 0, fmt.Errorf("unexpected writer slice len=%d cap=%d", len(data), cap(data))
					}
					switch mode {
					case "negative count":
						return -1, failure
					case "oversized count":
						return len(data) + 1, failure
					case "final write error":
						return len(data), failure
					case "partial failure":
						written.Write(data[:1])
						return 1, failure
					case "failure":
						return 0, failure
					case "short":
						return 0, nil
					}
					return written.Write(data)
				})
				s := raw.NewSender()
				defer s.Close()
				resp, err := s.Do(ctx, request("GET", "/"), opts)
				if resp == nil {
					t.Fatal(err)
				}
				defer resp.Close()
				wantAccepted := written.Len()
				if mode == "final write error" {
					wantAccepted = len(first)
				}
				if resp.BodyWriterBytes != int64(wantAccepted) {
					t.Fatalf("writer accepted %d bytes, want %d", resp.BodyWriterBytes, wantAccepted)
				}
				if mode == "stream" {
					want := append(bytes.Clone(first), "end"...)
					if err != nil || ctx.Err() != nil || !bytes.Equal(written.Bytes(), want) || !bytes.Equal(resp.Body.Bytes(), want) {
						t.Fatalf("streamed %x, stored %x, error %v", written.Bytes(), resp.Body.Bytes(), err)
					}
				} else {
					want := failure
					if mode == "short" {
						want = io.ErrShortWrite
					}
					if (mode == "negative count" || mode == "oversized count") && !errors.Is(err, io.ErrShortWrite) {
						t.Fatalf("invalid write count lost: %v", err)
					}
					if mode == "partial failure" && !bytes.Equal(written.Bytes(), first[:1]) {
						t.Fatalf("accepted prefix %x", written.Bytes())
					}
					if raw.GetErrorType(err) != "io" || !errors.Is(err, want) || !errors.Is(err, raw.ErrIncomplete) || !resp.Incomplete || resp.BodyBytes != int64(len(first)) || !bytes.Equal(resp.Body.Bytes(), first) {
						t.Fatalf("stored %x, incomplete %t, error %v", resp.Body.Bytes(), resp.Incomplete, err)
					}
				}
			})
		}
	}
}

func setResponseTempDir(t *testing.T, dir string) {
	t.Helper()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, dir)
	}
}

func TestResponseSpillFailureAfterPrefix(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "absent")
			setResponseTempDir(t, dir)
			const prefix = "a\x00b"
			const tail = "\xffend"
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			seen := make(chan struct{})
			var requests atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if (r.ProtoMajor == 2) != (protocol == "http/2") {
					t.Errorf("unexpected protocol %s", r.Proto)
				}
				w.Header().Set("X-Connection", r.RemoteAddr)
				w.Header().Set("Content-Length", "7")
				io.WriteString(w, prefix)
				w.(http.Flusher).Flush()
				select {
				case <-seen:
				case <-ctx.Done():
					return
				case <-r.Context().Done():
					return
				}
				io.WriteString(w, tail)
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			addr := srv.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol = protocol
			opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})}
			opts.ReuseConnection = true
			opts.DisableStaleRetry = true
			opts.BodyMemLimit = int64(len(prefix))
			var delivered bytes.Buffer
			opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
				n, err := delivered.Write(p)
				if delivered.Len() == len(prefix) {
					close(seen)
				}
				return n, err
			})
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(ctx, request("GET", "/"), opts)
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, os.ErrNotExist) || !resp.Incomplete || raw.GetErrorType(err) != "io" {
				t.Fatalf("incomplete=%t error=%v", resp.Incomplete, err)
			}
			if resp.BodyWriterBytes != int64(delivered.Len()) || resp.BodyBytes != int64(len(prefix)) || string(resp.Body.Bytes()) != prefix || delivered.String() != prefix {
				t.Fatalf("stored=%x delivered=%x count=%d", resp.Body.Bytes(), delivered.Bytes(), resp.BodyBytes)
			}
			if resp.RawBytes != resp.Raw.Size() || !bytes.HasSuffix(resp.Raw.Bytes(), []byte(prefix+tail)) {
				t.Fatalf("raw=%x count=%d", resp.Raw.Bytes(), resp.RawBytes)
			}
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			opts.ResponseBodyWriter = nil
			next, err := s.Do(ctx, request("GET", "/recover"), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			wantReuse := protocol == "http/2"
			before, after := resp.HeaderValues("X-Connection"), next.HeaderValues("X-Connection")
			if len(before) != 1 || len(after) != 1 {
				t.Fatalf("origin connection headers %q, %q", before, after)
			}
			if next.ConnectionReused != wantReuse || (next.ConnectionID == resp.ConnectionID) != wantReuse ||
				(before[0] == after[0]) != wantReuse || requests.Load() != 2 {
				t.Fatalf("after storage failure: reused %t, connection %d -> %d, origin requests %d", next.ConnectionReused, resp.ConnectionID, next.ConnectionID, requests.Load())
			}
			if !next.Body.IsSpilled() || next.BodyBytes != 7 {
				t.Fatalf("recovered size %d", next.BodyBytes)
			}
			reader, err := next.Body.Reader()
			if err != nil {
				t.Fatal(err)
			}
			got, readErr := io.ReadAll(reader)
			closeErr := reader.Close()
			if string(got) != prefix+tail || readErr != nil || closeErr != nil {
				t.Fatalf("recovered bytes %x, read %v, close %v", got, readErr, closeErr)
			}

		})
	}
}

func TestHTTP2FramesAfterWriterError(t *testing.T) {
	const payload = "a\x00\xff"
	var calls atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, payload)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	failure := errors.New("broken pipe in destination")
	for _, discard := range []bool{false, true} {
		t.Run(strconv.FormatBool(discard), func(t *testing.T) {
			opts := h2.DefaultOptions()
			opts.InsecureTLS = true
			opts.DiscardResponseFrames = discard
			opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
				if string(p) != payload {
					t.Fatalf("writer received %x", p)
				}
				return 1, failure
			})
			c := h2.NewClient(opts)
			defer c.Close()
			resp, err := c.DoWithOptions(context.Background(), request("GET", "/"), addr.IP.String(), addr.Port, "https", opts)
			if !errors.Is(err, failure) || raw.GetErrorType(err) != "io" || resp == nil || resp.Status != 200 || resp.BodyWriterBytes != 1 || resp.FrameStats.FramesReceived != 2 {
				t.Fatalf("response %+v, error %v", resp, err)
			}
			if discard {
				if len(resp.Frames) != 0 {
					t.Fatal("retained discarded frames")
				}
			} else {
				if len(resp.Frames) != 2 {
					t.Fatalf("retained %d frames", len(resp.Frames))
				}
				data, ok := resp.Frames[1].(*h2.DataFrame)
				if !ok || string(data.Data) != payload || !data.EndStream {
					t.Fatalf("last frame %+v", resp.Frames[1])
				}
			}
		})
	}
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.InsecureTLS, opts.ReuseConnection, opts.EnableProtocolFallback = true, true, true
	opts.Protocol = "http/2"
	opts.ResponseBodyWriter = responseWriterFunc(func([]byte) (int, error) { return 1, failure })
	sender := raw.NewSender()
	defer sender.Close()
	resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
	if resp != nil {
		defer resp.Close()
	}
	if resp == nil || string(resp.Body.Bytes()) != payload || !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, failure) || calls.Load() != 3 {
		t.Fatalf("partial response %t, error %v, requests %d", resp != nil, err, calls.Load())
	}
}

func TestHTTP2CallerCancellationWhileReading(t *testing.T) {
	const prefix = "a\x00\xff"
	for _, stage := range []string{"headers", "body"} {
		t.Run(stage, func(t *testing.T) {
			deadline, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			ctx, cancel := context.WithCancelCause(deadline)
			defer cancel(nil)
			reason := errors.New("caller finished sampling")
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stage == "headers" {
					cancel(reason)
				} else {
					w.Header().Set("Content-Length", "8")
					io.WriteString(w, prefix)
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
				case <-deadline.Done():
				}
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			addr := server.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.InsecureTLS = true
			opts.Protocol = "http/2"
			var seen bytes.Buffer
			opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
				n, err := seen.Write(p)
				if seen.Len() == len(prefix) {
					cancel(reason)
				}
				return n, err
			})
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(ctx, request("GET", "/"), opts)
			if resp != nil {
				defer resp.Close()
			}
			if !errors.Is(err, context.Canceled) || !errors.Is(err, reason) {
				t.Fatalf("lost cancellation cause: %v", err)
			}
			if stage == "headers" {
				if resp != nil || errors.Is(err, raw.ErrIncomplete) {
					t.Fatalf("unexpected partial response: %v", err)
				}
			} else if resp == nil || !resp.Incomplete || !errors.Is(err, raw.ErrIncomplete) || resp.StatusCode != 200 || resp.BodyBytes != int64(len(prefix)) || string(resp.Body.Bytes()) != prefix || seen.String() != prefix {
				t.Fatalf("partial response %+v, streamed %x, error %v", resp, seen.Bytes(), err)
			}
		})
	}
}

func TestSenderShutdownFromResponseWriter(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			prefix := []byte{0, 255, 13}
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "8")
				w.Write(prefix)
				w.(http.Flusher).Flush()
				select {
				case <-ctx.Done():
				case <-r.Context().Done():
				}
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			addr := server.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.InsecureTLS = true
			opts.Protocol = proto
			opts.ReuseConnection = true
			s := raw.NewSender()
			var seen bytes.Buffer
			opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
				n, err := seen.Write(p)
				if err == nil && seen.Len() == len(prefix) {
					err = s.Close()
				}
				return n, err
			})
			done := make(chan struct{})
			var resp *raw.Response
			var err error
			go func() { resp, err = s.Do(ctx, request("GET", "/"), opts); close(done) }()
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("Do stalled when its response writer closed the sender")
			}
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, net.ErrClosed) || !resp.Incomplete || !bytes.Equal(resp.Body.Bytes(), prefix) || !bytes.Equal(seen.Bytes(), prefix) {
				t.Fatalf("stored %x written %x err %v", resp.Body.Bytes(), seen.Bytes(), err)
			}
		})
	}
}

func TestResponseReleasePayloadKeepsHistory(t *testing.T) {
	payload := bytes.Repeat([]byte{0, 0xff, 'x'}, 1<<16)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-History", r.Proto)
		w.Write(payload)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	s := raw.NewSender()
	defer s.Close()
	for _, proto := range []string{"http/1.1", "http/2"} {
		for _, limit := range []int64{1024, 1 << 20} {
			t.Run(proto+"/"+strconv.FormatInt(limit, 10), func(t *testing.T) {
				opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
				opts.Protocol, opts.InsecureTLS, opts.BodyMemLimit = proto, true, limit
				resp, err := s.Do(context.Background(), request("GET", "/"), opts)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Close()
				path := resp.Body.Path()
				if (path != "") != (limit < int64(len(payload))) {
					t.Fatalf("unexpected spill status for limit %d", limit)
				}
				reader, err := resp.Body.Reader()
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				for range 2 {
					if err := resp.ReleasePayload(); err != nil {
						t.Fatal(err)
					}
				}
				header, want := "X-History", "HTTP/1.1"
				if proto == "http/2" {
					header, want = "x-history", "HTTP/2.0"
				}
				if resp.Body.Bytes() != nil || resp.Raw.Bytes() != nil || resp.Body.Size() != int64(len(payload)) || resp.Raw.Size() != resp.RawBytes || resp.BodyBytes != int64(len(payload)) || resp.StatusCode != 200 || len(resp.Headers[header]) != 1 || resp.Headers[header][0] != want {
					t.Fatalf("history: status %d, body %d raw %d headers %v", resp.StatusCode, resp.BodyBytes, resp.RawBytes, resp.Headers)
				}
				if path != "" {
					if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("retained spill path: %v", err)
					}
				}
				got, err := io.ReadAll(reader)
				if err != nil || !bytes.Equal(got, payload) {
					t.Fatalf("reader retained %d bytes: %v", len(got), err)
				}
			})
		}
	}
}

func TestHTTP2OptionalRawStorage(t *testing.T) {
	data := bytes.Repeat([]byte{0, 255, 'a', 'b'}, 512<<10)
	for _, partial := range []bool{false, true} {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Example", "observed")
			w.WriteHeader(200)
			if _, err := w.Write(data); err != nil {
				t.Error(err)
				return
			}
			w.(http.Flusher).Flush()
			if partial {
				panic(http.ErrAbortHandler)
			}
		}))
		srv.EnableHTTP2 = true
		srv.StartTLS()
		defer srv.Close()
		addr := srv.Listener.Addr().(*net.TCPAddr)
		for _, omit := range []bool{false, true} {
			t.Run("partial="+strconv.FormatBool(partial)+"/omit="+strconv.FormatBool(omit), func(t *testing.T) {
				dir := t.TempDir()
				setResponseTempDir(t, dir)
				opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
				opts.Protocol, opts.InsecureTLS, opts.BodyMemLimit, opts.OmitHTTP2Raw = "http/2", true, 1024, omit
				sender := raw.NewSender()
				defer sender.Close()
				resp, err := sender.Do(context.Background(), request("GET", "/"), opts)
				if resp == nil {
					t.Fatal(err)
				}
				defer resp.Close()
				if partial != errors.Is(err, raw.ErrIncomplete) || (!partial && err != nil) || resp.Incomplete != partial {
					t.Fatalf("partial=%v error=%v", resp.Incomplete, err)
				}
				r, err := resp.Body.Reader()
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				sum := sha256.New()
				if _, err := io.Copy(sum, r); err != nil {
					t.Fatal(err)
				}
				wantSum := sha256.Sum256(data)
				if !bytes.Equal(sum.Sum(nil), wantSum[:]) || resp.BodyBytes != int64(len(data)) || !resp.Body.IsSpilled() || resp.StatusCode != 200 || resp.Headers["x-example"][0] != "observed" {
					t.Fatal("incomplete stored payload or metadata")
				}
				files, err := filepath.Glob(filepath.Join(dir, "rawhttp-buffer-*.tmp"))
				if err != nil {
					t.Fatal(err)
				}
				wantFiles := 2
				if omit {
					wantFiles = 1
				}
				if len(files) != wantFiles || resp.Raw.IsSpilled() == omit || (resp.RawBytes == 0) != omit {
					t.Fatalf("%d files, raw bytes %d", len(files), resp.RawBytes)
				}
			})
		}
	}
}

func TestHTTP2RawCaptureAfterSpillLoss(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing=%t", missing), func(t *testing.T) {
			if missing && runtime.GOOS == "windows" {
				t.Skip("requires unlinking an open spill file")
			}
			dir := t.TempDir()
			setResponseTempDir(t, dir)
			payload := bytes.Repeat([]byte{0, 255, 13, 10}, 16385)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if missing {
					w.WriteHeader(http.StatusEarlyHints)
					w.Header().Set("Trailer", "X-End")
				} else {
					w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				}
				w.Header().Add("Set-Cookie", "part=first")
				w.Header().Add("Set-Cookie", "part=second")
				w.Write(payload)
				if missing {
					w.Header().Set("X-End", "complete")
				}
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			addr := server.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol, opts.InsecureTLS, opts.BodyMemLimit = "http/2", true, 16
			var delivered bytes.Buffer
			const remaining = 17
			opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
				n, err := delivered.Write(p)
				if delivered.Len() == len(payload) {
					files, err := filepath.Glob(filepath.Join(dir, "rawhttp-buffer-*.tmp"))
					if err != nil || len(files) != 1 {
						return n, fmt.Errorf("expected one spilled response body: %v %v", files, err)
					}
					if missing {
						return n, os.Remove(files[0])
					}
					return n, os.Truncate(files[0], remaining)
				}
				return n, err
			})
			sender := raw.NewSender()
			defer sender.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			resp, err := sender.Do(ctx, request("GET", "/"), opts)
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			var wantErr error = io.ErrUnexpectedEOF
			wantBody := payload[:remaining]
			if missing {
				wantErr = os.ErrNotExist
				wantBody = nil
				if got := resp.TrailerValues("X-End"); len(got) != 1 || got[0] != "complete" {
					t.Fatalf("parsed trailers %q", got)
				}
			}
			if !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, wantErr) || !resp.Incomplete || resp.BodyWriterBytes != int64(len(payload)) || !bytes.Equal(delivered.Bytes(), payload) {
				t.Fatalf("incomplete=%t delivered=%d error=%v", resp.Incomplete, resp.BodyWriterBytes, err)
			}
			capture := resp.Raw.Bytes()
			if missing {
				var early []byte
				early, capture, _ = bytes.Cut(capture, []byte("\r\n\r\n"))
				if !bytes.HasPrefix(early, []byte("HTTP/1.1 103 ")) || len(resp.Informational) != 1 || resp.Informational[0].StatusCode != 103 {
					t.Fatalf("informational head %q", early)
				}
			}
			head, body, ok := bytes.Cut(capture, []byte("\r\n\r\n"))
			if !ok || resp.RawBytes != int64(len(resp.Raw.Bytes())) || bytes.Count(bytes.ToLower(head), []byte("set-cookie:")) != 2 || !bytes.Equal(body, wantBody) {
				t.Fatalf("raw headers=%q body length=%d raw count=%d", head, len(body), resp.RawBytes)
			}
		})
	}
}

func TestHTTP1WriterPayloadBoundaries(t *testing.T) {
	large := string(bytes.Repeat([]byte{0, 255, 13, 10}, 16385))
	for _, tc := range []struct{ name, fields, wire, want string }{
		{"closed empty", "", "", ""},
		{"closed body", "", "abc", "abc"},
		{"fixed", "Content-Length: 3\r\n", "abc", "abc"},
		{"large fixed", fmt.Sprintf("Content-Length: %d\r\n", len(large)), large, large},
		{"chunks", "Transfer-Encoding: chunked\r\n", "2\r\nab\r\n1\r\nc\r\n0\r\n\r\n", "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := peer(t, func(c net.Conn) error {
				if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
					return err
				}
				_, err := io.WriteString(c, "HTTP/1.1 200 OK\r\nConnection: close\r\n"+tc.fields+"\r\n"+tc.wire)
				return err
			})
			var dst bytes.Buffer
			opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
				if len(p) == 0 || len(p) != cap(p) {
					return 0, fmt.Errorf("unexpected writer slice len=%d cap=%d", len(p), cap(p))
				}
				return dst.Write(p)
			})
			s := raw.NewSender()
			defer s.Close()
			resp, err := s.Do(context.Background(), request("GET", "/"), opts)
			if resp != nil {
				defer resp.Close()
			}
			if err != nil || resp == nil || resp.BodyWriterBytes != int64(len(tc.want)) || dst.String() != tc.want {
				t.Fatalf("accepted %d of %d bytes, error=%v", dst.Len(), len(tc.want), err)
			}
		})
	}
}

func TestHTTP1WriterCancelsBeforeBufferedChunk(t *testing.T) {
	for _, mode := range []string{"sender", "pipeline", "pipeline close"} {
		t.Run(mode, func(t *testing.T) {
			opts := peer(t, func(conn net.Conn) error {
				if err := readMethod(bufio.NewReader(conn), "GET"); err != nil {
					return err
				}
				_, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n3\r\none\r\n3\r\ntwo\r\n0\r\n\r\n")
				return err
			})
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			cause := errors.New("finished sampling")
			var pipe *raw.PipelineClient
			var accepted bytes.Buffer
			opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
				n, err := accepted.Write(p)
				if mode == "pipeline close" {
					return n, pipe.Close()
				}
				cancel(cause)
				return n, err
			})
			var resp *raw.Response
			var err error
			if mode != "sender" {
				var e error
				pipe, e = raw.NewPipelineClient(opts, raw.PipelineConfig{})
				if e != nil {
					t.Fatal(e)
				}
				defer pipe.Close()
				resp, err = pipe.Do(ctx, request("GET", "/"))
			} else {
				s := raw.NewSender()
				defer s.Close()
				resp, err = s.Do(ctx, request("GET", "/"), opts)
			}
			if resp != nil {
				defer resp.Close()
			}
			if mode == "pipeline close" {
				if !errors.Is(err, net.ErrClosed) {
					t.Fatalf("shutdown cause: %v", err)
				}
			} else if !errors.Is(err, cause) || !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel cause: %v", err)
			}
			if !errors.Is(err, raw.ErrIncomplete) || resp == nil || !resp.Incomplete || resp.BodyWriterBytes != 3 || accepted.String() != "one" || string(resp.Body.Bytes()) != "one" {
				t.Fatalf("accepted %q response=%t err=%v", accepted.String(), resp != nil, err)
			}
		})
	}
}

func TestPipelineSpillFailureWithPendingResponse(t *testing.T) {
	setResponseTempDir(t, filepath.Join(t.TempDir(), "absent"))
	const head = "HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\n"
	const prefix, tail = "a\x00b", "c\xffd"
	accepted := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	opts := peer(t, func(conn net.Conn) error {
		reader := bufio.NewReader(conn)
		for _, path := range []string{"/first", "/second"} {
			req, err := http.ReadRequest(reader)
			if err != nil {
				return err
			}
			req.Body.Close()
			if req.URL.Path != path {
				return fmt.Errorf("unexpected target %q", req.URL.Path)
			}
		}
		if _, err := io.WriteString(conn, head+prefix); err != nil {
			return err
		}
		select {
		case <-accepted:
		case <-ctx.Done():
			return ctx.Err()
		}
		_, err := io.WriteString(conn, tail+"HTTP/1.1 204 No Content\r\n\r\n")
		return err
	})
	opts.BodyMemLimit = int64(len(prefix))
	var delivered bytes.Buffer
	opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
		n, err := delivered.Write(p)
		if delivered.Len() == len(prefix) {
			close(accepted)
		}
		return n, err
	})
	pipeline, err := raw.NewPipelineClient(opts, raw.PipelineConfig{MaxInFlight: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer pipeline.Close()
	results := pipeline.DoBatch(ctx, [][]byte{request("GET", "/first"), request("GET", "/second")})
	for _, result := range results {
		if result.Response != nil {
			defer result.Response.Close()
		}
	}
	first, second := results[0], results[1]
	resp := first.Response
	if resp == nil || !resp.Incomplete || !errors.Is(first.Err, raw.ErrIncomplete) || !errors.Is(first.Err, os.ErrNotExist) || raw.GetErrorType(first.Err) != "io" {
		t.Fatalf("failed storage: response %v error %v", resp, first.Err)
	}
	if string(resp.Raw.Bytes()) != head+prefix+tail || string(resp.Body.Bytes()) != prefix || delivered.String() != prefix || resp.BodyBytes != 3 || resp.BodyWriterBytes != 3 {
		t.Fatalf("raw %q, stored %q, delivered %q", resp.Raw.Bytes(), resp.Body.Bytes(), delivered.Bytes())
	}
	if second.Response != nil || !errors.Is(second.Err, raw.ErrOutcomeUnknown) || errors.Is(second.Err, os.ErrNotExist) {
		t.Fatalf("pending response %v, error %v", second.Response, second.Err)
	}
}

func TestSpilledResponseWriterShortAfterPrefix(t *testing.T) {
	payload := bytes.Repeat([]byte{0, 255, 13, 10}, 64<<10)
	const budget = (70 << 10) + 1
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				w.Write(payload)
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			addr := server.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol = proto
			opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
			opts.BodyMemLimit = 1024
			var accepted bytes.Buffer
			var offered int
			opts.ResponseBodyWriter = responseWriterFunc(func(p []byte) (int, error) {
				offered += len(p)
				n := min(budget-accepted.Len(), len(p))
				return accepted.Write(p[:n])
			})
			s := raw.NewSender()
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resp, err := s.Do(ctx, request("GET", "/"), opts)
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Close()
			if !resp.Incomplete || !errors.Is(err, raw.ErrIncomplete) || !errors.Is(err, io.ErrShortWrite) || raw.GetErrorType(err) != "io" {
				t.Fatalf("incomplete=%t error=%v", resp.Incomplete, err)
			}
			if resp.BodyWriterBytes != budget || !bytes.Equal(accepted.Bytes(), payload[:budget]) {
				t.Fatalf("writer count %d, destination length %d", resp.BodyWriterBytes, accepted.Len())
			}
			if offered <= budget || offered > len(payload) || resp.BodyBytes != int64(offered) || !resp.Body.IsSpilled() {
				t.Fatalf("offered=%d stored=%d spilled=%t", offered, resp.BodyBytes, resp.Body.IsSpilled())
			}
			reader, err := resp.Body.Reader()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			got, err := io.ReadAll(reader)
			if err != nil || !bytes.Equal(got, payload[:offered]) {
				t.Fatalf("stored prefix length=%d error=%v", len(got), err)
			}
			_, captured, ok := bytes.Cut(resp.Raw.Bytes(), []byte("\r\n\r\n"))
			if !ok || !bytes.Equal(captured, payload[:offered]) {
				t.Fatalf("raw payload prefix length=%d, want %d", len(captured), offered)
			}
		})
	}
}

func TestHTTP2StreamReceiveCreditFollowsWriter(t *testing.T) {
	slowPayload := bytes.Repeat([]byte{0, 255, 1, 2}, 64<<10)
	fastPayload := bytes.Repeat([]byte{3, 242, 4}, 32<<10)
	slowSent := make(chan struct{})
	burstSent := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			const tinyFrames = 512
			for i := range tinyFrames {
				if _, err := w.Write(slowPayload[i : i+1]); err != nil {
					close(burstSent)
					return
				}
				w.(http.Flusher).Flush()
			}
			close(burstSent)
			w.Write(slowPayload[tinyFrames:])
			close(slowSent)
			return
		}
		w.Write(fastPayload)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
	opts.Protocol, opts.ReuseConnection, opts.InsecureTLS = "http/2", true, true
	opts.HTTP2Settings = &client.HTTP2Settings{InitialWindowSize: 32 << 10, MaxHeaderListSize: 64 << 10, HeaderTableSize: 4096}
	s := raw.NewSender()
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	entered := make(chan struct{})
	gotSlow := make(chan struct {
		resp *raw.Response
		err  error
	}, 1)
	slow := opts
	slow.ResponseBodyWriter = responseWriterFunc(func(data []byte) (int, error) {
		select {
		case <-entered:
		default:
			close(entered)
		}
		select {
		case <-release:
			return len(data), nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	})
	go func() {
		resp, err := s.Do(ctx, request("GET", "/slow"), slow)
		gotSlow <- struct {
			resp *raw.Response
			err  error
		}{resp, err}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("slow response never reached the writer")
	}
	select {
	case <-burstSent:
	case <-ctx.Done():
		t.Fatal("origin could not send the small DATA burst")
	}
	fast, err := s.Do(ctx, request("GET", "/fast"), opts)
	if fast != nil {
		defer fast.Close()
	}
	if err != nil || fast == nil || !fast.ConnectionReused || !bytes.Equal(fast.Body.Bytes(), fastPayload) {
		t.Fatalf("concurrent response=%v err=%v", fast, err)
	}
	select {
	case <-slowSent:
		t.Fatal("server sent complete slow response before its stream credit was released")
	default:
	}
	unblock()
	result := <-gotSlow
	if result.resp != nil {
		defer result.resp.Close()
	}
	if result.err != nil || result.resp == nil || result.resp.ConnectionID != fast.ConnectionID ||
		result.resp.BodyWriterBytes != int64(len(slowPayload)) || !bytes.Equal(result.resp.Body.Bytes(), slowPayload) {
		t.Fatalf("slow response=%v err=%v", result.resp, result.err)
	}
}

func TestStoredResponseBodyLimit(t *testing.T) {
	payload := bytes.Repeat([]byte{0, 255, 13, 10}, 640)
	const limit = 2049
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				size := len(payload)
				if r.URL.Path == "/exact" {
					size = limit
				}
				if r.URL.Path == "/trailer" {
					w.Header().Set("Trailer", "X-End")
					w.(http.Flusher).Flush()
				} else {
					w.Header().Set("Content-Length", strconv.Itoa(size))
				}
				w.Write(payload[:size])
				if r.URL.Path == "/trailer" {
					w.Header().Set("X-End", "sent")
				}
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			addr := server.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol = protocol
			opts.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
			opts.BodyMemLimit = 64
			opts.MaxResponseBodyBytes = limit
			var streamed bytes.Buffer
			opts.ResponseBodyWriter = &streamed
			sender := raw.NewSender()
			defer sender.Close()
			for _, path := range []string{"/exact", "/over", "/trailer"} {
				t.Run(path[1:], func(t *testing.T) {
					streamed.Reset()
					ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
					defer cancel()
					resp, err := sender.Do(ctx, request("GET", path), opts)
					if resp == nil {
						t.Fatal(err)
					}
					defer resp.Close()
					if path == "/exact" {
						if err != nil || resp.Incomplete {
							t.Fatalf("exact limit: incomplete=%t err=%v", resp.Incomplete, err)
						}
					} else if !errors.Is(err, raw.ErrResponseBodyLimit) || !errors.Is(err, raw.ErrIncomplete) ||
						raw.GetErrorType(err) != "io" || !resp.Incomplete {
						t.Fatalf("overflow: incomplete=%t err=%v", resp.Incomplete, err)
					}
					if !resp.Body.IsSpilled() || resp.BodyBytes != limit || resp.BodyWriterBytes != limit ||
						!bytes.Equal(streamed.Bytes(), payload[:limit]) {
						t.Fatalf("spilled=%t stored=%d writer=%d", resp.Body.IsSpilled(), resp.BodyBytes, resp.BodyWriterBytes)
					}
					r, err := resp.Body.Reader()
					if err != nil {
						t.Fatal(err)
					}
					defer r.Close()
					got, err := io.ReadAll(r)
					if err != nil || !bytes.Equal(got, payload[:limit]) {
						t.Fatalf("stored length=%d err=%v", len(got), err)
					}
					if path != "/trailer" {
						_, captured, ok := bytes.Cut(resp.Raw.Bytes(), []byte("\r\n\r\n"))
						if !ok || !bytes.Equal(captured, payload[:limit]) {
							t.Fatalf("raw length=%d", len(captured))
						}
					}
				})
			}
		})
	}
}

func TestPipelineStoredResponseBodyLimit(t *testing.T) {
	const head = "HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\n"
	const body = "a\x00bc\xffd"
	opts := peer(t, func(conn net.Conn) error {
		reader := bufio.NewReader(conn)
		for _, path := range []string{"/first", "/second"} {
			req, err := http.ReadRequest(reader)
			if err != nil {
				return err
			}
			req.Body.Close()
			if req.URL.Path != path {
				return fmt.Errorf("unexpected target %q", req.URL.Path)
			}
		}
		_, err := io.WriteString(conn, head+body+"HTTP/1.1 204 No Content\r\n\r\n")
		return err
	})
	opts.MaxResponseBodyBytes = 4
	pipeline, err := raw.NewPipelineClient(opts, raw.PipelineConfig{MaxInFlight: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer pipeline.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	results := pipeline.DoBatch(ctx, [][]byte{request("GET", "/first"), request("GET", "/second")})
	for _, result := range results {
		if result.Response != nil {
			defer result.Response.Close()
		}
	}
	first, second := results[0], results[1]
	resp := first.Response
	if resp == nil || !resp.Incomplete || !errors.Is(first.Err, raw.ErrIncomplete) || !errors.Is(first.Err, raw.ErrResponseBodyLimit) ||
		string(resp.Body.Bytes()) != body[:4] || string(resp.Raw.Bytes()) != head+body[:4] {
		t.Fatalf("first response=%v error=%v", resp, first.Err)
	}
	if second.Response != nil || !errors.Is(second.Err, raw.ErrOutcomeUnknown) {
		t.Fatalf("pending response=%v error=%v", second.Response, second.Err)
	}
}
