package rawhttp_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
	"weak"

	raw "github.com/WhileEndless/go-rawhttp"
	"github.com/WhileEndless/go-rawhttp/pkg/client"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsflate"
	"github.com/gobwas/ws/wsutil"
	"github.com/gorilla/websocket"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"golang.org/x/net/http2/hpack"
)

type uploadReaderFunc func([]byte) (int, error)

func (f uploadReaderFunc) Read(p []byte) (int, error) { return f(p) }

func TestHTTP2WebSocketSession(t *testing.T) {
	// x/net reads its server-side extended CONNECT switch at process startup.
	if os.Getenv("RAWHTTP_TEST_EXTENDED_CONNECT") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHTTP2WebSocketSession$", "-test.timeout=20s")
		cmd.Env = append(os.Environ(), "RAWHTTP_TEST_EXTENDED_CONNECT=1", "GODEBUG="+os.Getenv("GODEBUG")+",http2xconnect=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	t.Run("internationalized URL", testWebSocketInternationalizedURL)
	t.Run("text upload", testWebSocketTextUpload)
	t.Run("buffered response prefix", testWebSocketBufferedResponsePrefix)
	t.Run("invalid incoming text", testWebSocketInvalidIncomingText)
	t.Run("invalid frame", testWebSocketInvalidFrame)
	t.Run("informational limits", func(t *testing.T) {
		server := httptest.NewServer(h2c.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			count := 2
			if r.URL.Path == "/many" {
				count = 33
			}
			for range count {
				w.WriteHeader(103)
			}
			w.WriteHeader(403)
		}), new(http2.Server)))
		defer server.Close()
		sender := raw.NewSender()
		defer sender.Close()
		callbackErr := errors.New("caller stopped at hint")
		for _, tc := range []struct {
			name         string
			max          uint32
			trace, abort bool
		}{
			{"limit", 1, false, false}, {"traced limit", 1, true, false},
			{"exact", 2, true, false}, {"abort", 2, true, true},
			{"default traced", 0, true, false}, {"default untraced", 0, false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := context.Background()
				var seen atomic.Int32
				if tc.trace {
					ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
						seen.Add(1)
						if tc.abort {
							return callbackErr
						}
						return nil
					}})
				}
				opts := raw.WebSocketOptions{Transport: raw.Options{MaxInformationalResponses: tc.max}}
				target := "ws" + strings.TrimPrefix(server.URL, "http")
				if tc.max == 0 {
					target += "/many"
				}
				_, resp, err := sender.DialHTTP2WebSocket(ctx, target, opts)
				if resp != nil {
					defer resp.Body.Close()
				}
				switch {
				case tc.max == 0 && tc.trace:
					if resp != nil || raw.GetErrorType(err) != "protocol" || seen.Load() != 32 {
						t.Fatalf("response %v, error %v, callbacks %d", resp, err, seen.Load())
					}
				case tc.max == 0:
					if resp == nil || resp.StatusCode != 403 || !errors.Is(err, websocket.ErrBadHandshake) {
						t.Fatalf("response %v, error %v", resp, err)
					}
				case tc.abort:
					if resp != nil || !errors.Is(err, callbackErr) || seen.Load() != 1 {
						t.Fatalf("response %v, error %v, callbacks %d", resp, err, seen.Load())
					}
				case tc.max == 1:
					if resp != nil || raw.GetErrorType(err) != "protocol" || tc.trace && seen.Load() != 1 {
						t.Fatalf("response %v, error %v, callbacks %d", resp, err, seen.Load())
					}
				default:
					if resp == nil || resp.StatusCode != 403 || seen.Load() != 2 || !errors.Is(err, websocket.ErrBadHandshake) {
						t.Fatalf("response %v, error %v, callbacks %d", resp, err, seen.Load())
					}
				}
			})
		}
	})
	t.Run("opening context lifetime", func(t *testing.T) {
		server := httptest.NewServer(h2c.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}), new(http2.Server)))
		defer server.Close()
		sender := raw.NewSender()
		defer sender.Close()
		type key struct{}
		var openingValue weak.Pointer[[4096]byte]
		headersWritten := make(chan struct{})
		session := func() *raw.HTTP2WebSocket {
			value := new([4096]byte)
			openingValue = weak.Make(value)
			ctx := context.WithValue(context.Background(), key{}, value)
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { close(headersWritten) }})
			// Keep even the opening dial timer's lifetime inside the observation window.
			opts := raw.WebSocketOptions{Transport: raw.Options{ConnTimeout: time.Second}}
			s, resp, err := sender.DialHTTP2WebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), opts)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Request.Context().Value(key{}) != value {
				s.Close()
				t.Fatal("lost response request context")
			}
			return s
		}()
		defer session.Close()
		select {
		case <-headersWritten:
		case <-time.After(3 * time.Second):
			t.Fatal("missing WroteHeaders trace")
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			runtime.GC()
			if openingValue.Value() == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("open session retained discarded handshake context")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	for _, secure := range []bool{false, true} {
		t.Run(map[bool]string{false: "ws", true: "wss"}[secure], func(t *testing.T) {
			code, reason := websocket.CloseNormalClosure, "done"
			if secure {
				code, reason = 1014, "üst sunucu yanıtı"
			}
			payload := bytes.Repeat([]byte{0, 255, 13, 10}, 20000)
			refusalDone := make(chan struct{})
			resetRefusal := make(chan struct{})
			prefixReceived := make(chan struct{})
			trailingBytes := make(chan int64, 1)
			selectionDone := make(chan string, 2)
			limitClose := make(chan int, 2)
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				addHandshakeCookies(w.Header())
				if r.Host != "messages.example:9443" || r.Method != "CONNECT" || r.ProtoMajor != 2 || r.Header.Get(":protocol") != "websocket" || r.Header.Get("Sec-WebSocket-Version") != "13" || r.Header.Get("Sec-WebSocket-Key") != "" || r.Header.Get("Upgrade") != "" || r.Header.Get("Sec-WebSocket-Protocol") != "echo" {
					t.Error("unexpected handshake", r.Header)
					w.WriteHeader(400)
					return
				}
				if r.URL.Path == "/unoffered" || r.URL.Path == "/extension" {
					defer func() { selectionDone <- r.URL.Path }()
					if r.URL.Path == "/extension" {
						w.Header().Set("Sec-WebSocket-Extensions", "unsupported")
					} else {
						w.Header().Set("Sec-WebSocket-Protocol", "unoffered")
					}
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
					case <-time.After(2 * time.Second):
						t.Error("invalid selection kept the CONNECT open")
					}
					return
				}
				if r.URL.Path == "/wait-headers" {
					<-r.Context().Done()
					return
				}
				if r.URL.Path == "/deny-reset" {
					w.WriteHeader(http.StatusForbidden)
					w.Write([]byte{0, 255, 1})
					w.(http.Flusher).Flush()
					select {
					case <-resetRefusal:
						panic(http.ErrAbortHandler)
					case <-r.Context().Done():
						return
					}
				}
				if r.URL.Path == "/deny-stall" {
					w.WriteHeader(http.StatusForbidden)
					w.Write([]byte{0, 255, 1})
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				if r.URL.Path == "/deny-open" {
					defer close(refusalDone)
					w.WriteHeader(http.StatusForbidden)
					w.Write([]byte{0, 255, 1})
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				if r.URL.Path == "/deny" {
					http.Error(w, "denied", 403)
					w.Header().Set(http.TrailerPrefix+"X-End", "denied")
					return
				}
				if r.URL.Path == "/cancel-upload" {
					w.Header().Set("Sec-WebSocket-Protocol", "echo")
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					frame, err := ws.ReadFrame(r.Body)
					if err != nil {
						t.Error(err)
						close(prefixReceived)
						return
					}
					ws.Cipher(frame.Payload, frame.Header.Mask, 0)
					if frame.Header.OpCode != ws.OpBinary || frame.Header.Fin || !frame.Header.Masked || string(frame.Payload) != "accepted" {
						t.Errorf("first upload fragment %+v", frame)
					}
					close(prefixReceived)
					n, _ := io.Copy(io.Discard, r.Body)
					trailingBytes <- n
					return
				}
				if r.URL.Path == "/write-stalled" {
					w.Header().Set("Sec-WebSocket-Protocol", "echo")
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				if r.URL.Path == "/message-limit" {
					w.Header().Set("Sec-WebSocket-Protocol", "echo")
					w.WriteHeader(http.StatusOK)
					for _, frame := range []ws.Frame{
						ws.NewFrame(ws.OpBinary, false, []byte{0, 255}),
						ws.NewFrame(ws.OpContinuation, true, []byte{4, 8, 16}),
					} {
						if err := ws.WriteFrame(w, frame); err != nil {
							return
						}
					}
					w.(http.Flusher).Flush()
					frame, err := ws.ReadFrame(r.Body)
					code := 0
					if err == nil && frame.Header.Masked && frame.Header.OpCode == ws.OpClose {
						ws.Cipher(frame.Payload, frame.Header.Mask, 0)
						status, _ := ws.ParseCloseFrameData(frame.Payload)
						code = int(status)
					}
					limitClose <- code
					return
				}
				if r.URL.Path == "/deadline" {
					w.Header().Set("Sec-WebSocket-Protocol", "echo")
					w.WriteHeader(200)
					if err := ws.WriteFrame(w, ws.NewFrame(ws.OpBinary, false, []byte{0, 255})); err != nil {
						return
					}
					w.(http.Flusher).Flush()
					if _, err := ws.ReadFrame(r.Body); err != nil {
						return
					}
					ws.WriteFrame(w, ws.NewFrame(ws.OpContinuation, true, []byte("end")))
					return
				}
				if r.URL.RequestURI() != "/echo%2Fpath?x=%2B" {
					t.Errorf("request URI %s", r.URL.RequestURI())
				}
				if secure {
					if r.TLS == nil || r.TLS.NegotiatedProtocol != "h2" || r.Header.Get("Sec-WebSocket-Extensions") == "" {
						t.Error("missing TLS ALPN or extension offer")
						return
					}
					w.Header().Set("Sec-WebSocket-Extensions", "permessage-deflate; server_no_context_takeover; client_no_context_takeover")
				}
				w.Header().Set("Sec-WebSocket-Protocol", "echo")
				w.WriteHeader(200)
				w.(http.Flusher).Flush()
				frame, err := ws.ReadFrame(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				if !frame.Header.Masked || frame.Header.OpCode != ws.OpBinary {
					t.Errorf("frame header %v", frame.Header)
					return
				}
				ws.Cipher(frame.Payload, frame.Header.Mask, 0)
				if secure {
					if frame.Header.Rsv == 0 {
						t.Error("expected compressed frame")
						return
					}
					frame, err = wsflate.DecompressFrame(frame)
					if err != nil {
						t.Error(err)
						return
					}
				}
				if !bytes.Equal(frame.Payload, payload) {
					t.Error("request payload mismatch")
					return
				}
				reply := ws.NewBinaryFrame(payload)
				if secure {
					reply, err = wsflate.CompressFrame(reply)
					if err != nil {
						t.Error(err)
						return
					}
				}
				rest := reply.Payload[len(reply.Payload)/2:]
				reply.Payload = reply.Payload[:len(reply.Payload)/2]
				reply.Header.Length = int64(len(reply.Payload))
				reply.Header.Fin = false
				for _, f := range []ws.Frame{reply, ws.NewPingFrame([]byte("alive"))} {
					if err := ws.WriteFrame(w, f); err != nil {
						t.Error(err)
						return
					}
				}
				w.(http.Flusher).Flush()
				pong, err := ws.ReadFrame(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				if !pong.Header.Masked || pong.Header.OpCode != ws.OpPong {
					t.Error("missing masked pong")
					return
				}
				ws.Cipher(pong.Payload, pong.Header.Mask, 0)
				if string(pong.Payload) != "alive" {
					t.Errorf("pong %q", pong.Payload)
					return
				}
				if err := ws.WriteFrame(w, ws.NewFrame(ws.OpContinuation, true, rest)); err != nil {
					t.Error(err)
					return
				}
				if err := ws.WriteFrame(w, ws.NewCloseFrame(websocket.FormatCloseMessage(code, reason))); err != nil {
					t.Error(err)
					return
				}
				w.(http.Flusher).Flush()
				replyClose, err := ws.ReadFrame(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				ws.Cipher(replyClose.Payload, replyClose.Header.Mask, 0)
				if !replyClose.Header.Masked || replyClose.Header.OpCode != ws.OpClose || !bytes.Equal(replyClose.Payload, websocket.FormatCloseMessage(code, reason)) {
					t.Errorf("close reply %v", replyClose)
				}

			})
			h2 := new(http2.Server)
			server := httptest.NewUnstartedServer(h2c.NewHandler(h, h2))
			if secure {
				server.EnableHTTP2 = true
				if err := http2.ConfigureServer(server.Config, h2); err != nil {
					t.Fatal(err)
				}
				server.TLS = server.Config.TLSConfig
				server.StartTLS()
			} else {
				server.Start()
			}
			defer server.Close()
			opts := raw.WebSocketOptions{EnableCompression: secure, Subprotocols: []string{"echo"}, Header: http.Header{"hOsT": {"messages.example:9443"}}}
			if secure {
				opts.Transport.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
			}
			sender := raw.NewSender()
			defer sender.Close()
			base := "ws" + strings.TrimPrefix(server.URL, "http")
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			slow := opts
			slow.Transport.ReadTimeout = 75 * time.Millisecond
			if conn, _, err := sender.DialHTTP2WebSocket(ctx, base+"/wait-headers", slow); conn != nil || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				t.Fatalf("opening read timeout: conn=%v err=%v parent=%v", conn, err, ctx.Err())
			}
			conn, resp, err := sender.DialHTTP2WebSocket(ctx, base+"/deny", opts)
			if conn != nil || raw.GetErrorType(err) != "protocol" || !errors.Is(err, websocket.ErrBadHandshake) || resp == nil || resp.StatusCode != 403 {
				t.Fatalf("refusal %v %v", resp, err)
			}
			checkHandshakeCookies(t, resp)
			checkWebSocketResponseTLS(t, resp, server, secure, "h2")
			data, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || string(data) != "denied\n" || resp.Trailer.Get("X-End") != "denied" {
				t.Fatalf("refusal body %q, trailers %v, error %v", data, resp.Trailer, err)
			}
			for _, selection := range []struct{ path, header, value string }{
				{"unoffered", "Sec-WebSocket-Protocol", "unoffered"},
				{"extension", "Sec-WebSocket-Extensions", "unsupported"},
			} {
				t.Run(selection.path, func(t *testing.T) {
					conn, resp, err := sender.DialHTTP2WebSocket(ctx, base+"/"+selection.path, opts)
					if conn != nil || !errors.Is(err, websocket.ErrBadHandshake) || raw.GetErrorType(err) != "protocol" || resp == nil || resp.StatusCode != 200 || resp.Header.Get(selection.header) != selection.value {
						t.Fatalf("handshake returned session=%v response=%v error=%v", conn, resp, err)
					}
					data, bodyErr := io.ReadAll(resp.Body)
					if bodyErr != nil || len(data) != 0 {
						t.Errorf("released response body returned %x, %v", data, bodyErr)
					}
					if err := resp.Body.Close(); err != nil {
						t.Error(err)
					}
					select {
					case path := <-selectionDone:
						if path != "/"+selection.path {
							t.Fatalf("unexpected closed stream %s", path)
						}
					case <-ctx.Done():
						t.Fatal("server did not observe cancellation")
					}
				})
			}
			t.Run("refusal_read_timeout", func(t *testing.T) {
				opts := opts
				opts.Transport.ReadTimeout = 75 * time.Millisecond
				_, resp, err := sender.DialHTTP2WebSocket(ctx, base+"/deny-stall", opts)
				if !errors.Is(err, websocket.ErrBadHandshake) || resp == nil || resp.StatusCode != 403 {
					t.Fatalf("unexpected refusal: %v", err)
				}
				defer resp.Body.Close()
				// Bound a regression even if the response reader ignores its timeout.
				guard := time.AfterFunc(time.Second, func() { resp.Body.Close() })
				defer guard.Stop()
				got, readErr := io.ReadAll(resp.Body)
				var timeout net.Error
				if !bytes.Equal(got, []byte{0, 255, 1}) || !errors.As(readErr, &timeout) || !timeout.Timeout() ||
					!errors.Is(readErr, raw.ErrIncomplete) || raw.GetErrorType(readErr) != "timeout" {
					t.Fatalf("prefix %x, read error %v", got, readErr)
				}
			})
			t.Run("refusal_peer_reset", func(t *testing.T) {
				_, resp, err := sender.DialHTTP2WebSocket(ctx, base+"/deny-reset", opts)
				if !errors.Is(err, websocket.ErrBadHandshake) || resp == nil || resp.StatusCode != 403 {
					t.Fatalf("unexpected refusal: %v", err)
				}
				defer resp.Body.Close()
				close(resetRefusal)
				got, readErr := io.ReadAll(resp.Body)
				var reset http2.StreamError
				if !bytes.Equal(got, []byte{0, 255, 1}) || !errors.Is(readErr, raw.ErrIncomplete) || !errors.As(readErr, &reset) || reset.Code != http2.ErrCodeInternal {
					t.Fatalf("partial body %x, read error %v", got, readErr)
				}
			})
			t.Run("refusal_close", func(t *testing.T) {
				conn, resp, err := sender.DialHTTP2WebSocket(ctx, base+"/deny-open", opts)
				if conn != nil || !errors.Is(err, websocket.ErrBadHandshake) || resp == nil || resp.StatusCode != http.StatusForbidden {
					t.Fatalf("refusal %v %v", resp, err)
				}
				var prefix [2]byte
				if _, err := io.ReadFull(resp.Body, prefix[:]); err != nil || prefix != [2]byte{0, 255} {
					t.Fatalf("prefix %x error %v", prefix, err)
				}
				done := make(chan error, 2)
				for i := 0; i < cap(done); i++ {
					go func() { done <- resp.Body.Close() }()
				}
				for i := 0; i < cap(done); i++ {
					select {
					case err := <-done:
						if err != nil {
							t.Fatal(err)
						}
					case <-ctx.Done():
						t.Fatal("refusal close blocked")
					}
				}
				select {
				case <-refusalDone:
				case <-ctx.Done():
					t.Fatal("server did not observe cancellation")
				}
				if n, err := resp.Body.Read(make([]byte, 1)); n != 0 || !errors.Is(err, net.ErrClosed) ||
					errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "io" {
					t.Fatalf("read closed HTTP/2 refusal: bytes=%d error=%v", n, err)
				}
			})
			t.Run("cancel-in-upload-reader", func(t *testing.T) {
				conn, _, err := sender.DialHTTP2WebSocket(ctx, base+"/cancel-upload", opts)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				upload, stop := context.WithCancelCause(ctx)
				defer stop(nil)
				reason := errors.New("withdraw remaining upload")
				src := io.MultiReader(strings.NewReader("accepted"), uploadReaderFunc(func(p []byte) (int, error) {
					select {
					case <-prefixReceived:
						stop(reason)
						return copy(p, "withdrawn"), io.EOF
					case <-ctx.Done():
						return 0, ctx.Err()
					}
				}))
				n, err := conn.WriteBinaryFromContext(upload, src)
				if n != 8 || !errors.Is(err, reason) || !errors.Is(err, context.Canceled) {
					t.Fatalf("sent %d, error %v", n, err)
				}
				select {
				case extra := <-trailingBytes:
					if extra != 0 {
						t.Fatalf("origin received %d bytes after prefix", extra)
					}
				case <-ctx.Done():
					t.Fatal("origin did not observe end of upload")
				}
			})
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("write-deadline-stream-%t", stream), func(t *testing.T) {
					conn, _, err := sender.DialHTTP2WebSocket(ctx, base+"/write-stalled", opts)
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					pre, cancel := context.WithCancelCause(ctx)
					reason := errors.New("upload withdrawn")
					cancel(reason)
					if err := conn.WriteMessageContext(pre, websocket.BinaryMessage, nil); !errors.Is(err, reason) || !errors.Is(err, context.Canceled) {
						t.Fatalf("pre-cancel: %v", err)
					}
					data := make([]byte, 8<<20)
					limit, stop := context.WithTimeout(ctx, 150*time.Millisecond)
					defer stop()
					if stream {
						var n int64
						n, err = conn.WriteBinaryFromContext(limit, bytes.NewReader(data))
						if n <= 0 || n >= int64(len(data)) {
							t.Fatalf("stream count %d: %v", n, err)
						}
					} else {
						err = conn.WriteMessageContext(limit, websocket.BinaryMessage, data)
					}
					if !errors.Is(err, context.DeadlineExceeded) || !raw.IsTimeoutError(err) {
						t.Fatalf("write timeout: %v", err)
					}
					if err := conn.WriteMessage(websocket.BinaryMessage, nil); !errors.Is(err, net.ErrClosed) {
						t.Fatalf("session after timeout: %v", err)
					}
				})
			}
			for _, mode := range []string{"expire", "extend", "clear", "local_close", "context_cancel"} {
				t.Run(mode, func(t *testing.T) {
					conn, _, err := sender.DialHTTP2WebSocket(ctx, base+"/deadline", opts)
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					readCtx, cancelRead := context.WithCancelCause(ctx)
					defer cancelRead(nil)
					reason := errors.New("stop receiving message")
					if mode == "context_cancel" {
						pre, stop := context.WithCancelCause(ctx)
						stop(reason)
						if _, n, err := conn.ReadMessageToContext(pre, io.Discard); n != 0 || !errors.Is(err, reason) || !errors.Is(err, context.Canceled) {
							t.Fatalf("pre-canceled read: %d, %v", n, err)
						}
					}
					first := make(chan struct{})
					var received bytes.Buffer
					done := make(chan error, 1)
					var count int64
					go func() {
						dst := responseWriterFunc(func(p []byte) (int, error) {
							n, err := received.Write(p)
							if received.Len() == 2 {
								close(first)
							}
							return n, err
						})
						var err error
						if mode == "context_cancel" {
							_, count, err = conn.ReadMessageToContext(readCtx, dst)
						} else {
							_, count, err = conn.ReadMessageTo(dst)
						}
						done <- err
					}()
					select {
					case <-first:
					case <-time.After(time.Second):
						t.Fatal("missing prefix")
					}
					if mode == "context_cancel" {
						cancelRead(reason)
					} else if mode == "local_close" {
						if err := conn.Close(); err != nil {
							t.Fatal(err)
						}
					} else {
						deadline := time.Now().Add(100 * time.Millisecond)
						if err := conn.SetReadDeadline(deadline); err != nil {
							t.Fatal(err)
						}
						if mode != "expire" {
							var next time.Time
							if mode == "extend" {
								next = deadline.Add(time.Second)
							}
							if err := conn.SetReadDeadline(next); err != nil {
								t.Fatal(err)
							}
							<-time.After(time.Until(deadline) + 20*time.Millisecond)
							if err := conn.WriteMessage(websocket.BinaryMessage, []byte("continue")); err != nil {
								t.Fatal(err)
							}
						}
					}

					select {
					case err := <-done:
						if mode == "context_cancel" {
							if count != 2 || received.String() != "\x00\xff" || !errors.Is(err, reason) || !errors.Is(err, context.Canceled) {
								t.Fatalf("canceled read: prefix %x count %d error %v", received.Bytes(), count, err)
							}
							if _, _, next := conn.ReadMessage(); !errors.Is(next, reason) {
								t.Fatalf("next read: %v", next)
							}
						} else if mode == "local_close" {
							if !errors.Is(err, net.ErrClosed) || count != 2 || received.String() != "\x00\xff" {
								t.Fatalf("local close: prefix %x count %d error %v", received.Bytes(), count, err)
							}
						} else if mode == "expire" {
							if !raw.IsTimeoutError(err) || !errors.Is(err, os.ErrDeadlineExceeded) || count != 2 || received.String() != "\x00\xff" {
								t.Fatalf("prefix %x count %d timeout %v", received.Bytes(), count, err)
							}
						} else if err != nil || count != 5 || received.String() != "\x00\xffend" {
							t.Fatalf("message %x count %d error %v", received.Bytes(), count, err)
						}
					case <-time.After(2 * time.Second):
						t.Fatal("read did not finish")
					}
				})
			}
			t.Run("opening read limit", func(t *testing.T) {
				for _, limit := range []int64{5, 4} {
					limited := opts
					limited.ReadLimit = limit
					session, _, err := sender.DialHTTP2WebSocket(ctx, base+"/message-limit", limited)
					if err != nil {
						t.Fatal(err)
					}
					kind, data, err := session.ReadMessage()
					session.Close()
					checkOpeningWebSocketReadLimit(t, limit, kind, data, err, []byte{0, 255})
					wantClose := 0
					if limit == 4 {
						wantClose = websocket.CloseMessageTooBig
					}
					select {
					case code := <-limitClose:
						if code != wantClose {
							t.Fatalf("limit %d: server observed close code %d, want %d", limit, code, wantClose)
						}
					case <-ctx.Done():
						t.Fatal("server did not observe session closure")
					}
				}
			})
			opts.ReadLimit = int64(len(payload))
			conn, resp, err = sender.DialHTTP2WebSocket(ctx, base+"/echo%2Fpath?x=%2B", opts)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			cancel()
			sender.Close()
			checkHandshakeCookies(t, resp)
			checkWebSocketResponseTLS(t, resp, server, secure, "h2")
			if conn.Subprotocol() != "echo" || resp.StatusCode != 200 || resp.ProtoMajor != 2 {
				t.Fatal("response mismatch")
			}
			if err := conn.WriteMessage(websocket.BinaryMessage, payload); err != nil {
				t.Fatal(err)
			}
			kind, data, err := conn.ReadMessage()
			if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(data, payload) {
				t.Fatalf("reply type %d length %d error %v", kind, len(data), err)
			}
			var closeErr *websocket.CloseError
			if _, _, err := conn.ReadMessage(); !errors.As(err, &closeErr) || closeErr.Code != code || closeErr.Text != reason {
				t.Errorf("close error %v", err)
			}
			if err := conn.WriteMessage(websocket.TextMessage, []byte("late")); !errors.Is(err, websocket.ErrCloseSent) {
				t.Errorf("write after close %v", err)
			}

		})
	}
}

func testWebSocketInvalidIncomingText(t *testing.T) {
	for _, extended := range []bool{false, true} {
		t.Run(fmt.Sprintf("extended=%t", extended), func(t *testing.T) {
			closeCode := make(chan int, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				payload := []byte{'a', 0xff}
				if req.ProtoMajor == 2 {
					w.WriteHeader(http.StatusOK)
					if err := ws.WriteFrame(w, ws.NewTextFrame(payload)); err != nil {
						t.Error(err)
						return
					}
					w.(http.Flusher).Flush()
					frame, err := ws.ReadFrame(req.Body)
					if err != nil || !frame.Header.Masked || frame.Header.OpCode != ws.OpClose {
						closeCode <- 0
						return
					}
					ws.Cipher(frame.Payload, frame.Header.Mask, 0)
					code, _ := ws.ParseCloseFrameData(frame.Payload)
					closeCode <- int(code)
					return
				}
				upgrader := websocket.Upgrader{}
				conn, err := upgrader.Upgrade(w, req, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
					t.Error(err)
					return
				}
				_, _, err = conn.ReadMessage()
				var closing *websocket.CloseError
				if !errors.As(err, &closing) {
					closeCode <- 0
					return
				}
				closeCode <- closing.Code
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			sender := raw.NewSender()
			defer sender.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			opts := raw.WebSocketOptions{Transport: raw.Options{InsecureTLS: true}}
			target := "wss" + strings.TrimPrefix(server.URL, "https")
			var dst bytes.Buffer
			var kind int
			var n int64
			var err error
			if extended {
				conn, _, dialErr := sender.DialHTTP2WebSocket(ctx, target, opts)
				if dialErr != nil {
					t.Fatal(dialErr)
				}
				defer conn.Close()
				kind, n, err = conn.ReadMessageToContext(ctx, &dst)
			} else {
				conn, _, dialErr := sender.DialWebSocket(ctx, target, opts)
				if dialErr != nil {
					t.Fatal(dialErr)
				}
				defer conn.Close()
				kind, n, err = raw.ReadWebSocketMessageToContext(ctx, conn, &dst, 0)
			}
			if kind != websocket.TextMessage || n != 1 || dst.String() != "a" ||
				!errors.Is(err, wsutil.ErrInvalidUTF8) || raw.GetErrorType(err) != "protocol" {
				t.Fatalf("kind=%d count=%d payload=%q error=%v", kind, n, dst.String(), err)
			}
			select {
			case code := <-closeCode:
				if code != websocket.CloseInvalidFramePayloadData {
					t.Fatalf("peer close code=%d", code)
				}
			case <-ctx.Done():
				t.Fatal("peer did not receive the closing frame")
			}
		})
	}
}

func testWebSocketInvalidFrame(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		wire         []byte
		cause        error
		closeCode    int
	}{
		{"reserved opcode", "", []byte{0x83, 0}, ws.ErrProtocolOpCodeReserved, websocket.CloseProtocolError},
		{"masked continuation", "a", []byte{0x02, 1, 'a', 0x80, 0x80, 0, 0, 0, 0}, ws.ErrProtocolMaskUnexpected, websocket.CloseProtocolError},
		{"invalid length bits", "", []byte{0x82, 127, 0x80, 0, 0, 0, 0, 0, 0, 0}, ws.ErrHeaderLengthMSB, websocket.CloseProtocolError},
		{"invalid close reason", "", []byte{0x88, 3, 0x03, 0xe8, 0xff}, ws.ErrProtocolInvalidUTF8, websocket.CloseInvalidFramePayloadData},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replyCode := make(chan int, 1)
			handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.WriteHeader(http.StatusOK)
				if _, err := w.Write(tc.wire); err != nil {
					t.Error(err)
					return
				}
				w.(http.Flusher).Flush()
				reply, err := ws.ReadFrame(req.Body)
				if err != nil || !reply.Header.Masked || reply.Header.OpCode != ws.OpClose {
					replyCode <- 0
					return
				}
				ws.Cipher(reply.Payload, reply.Header.Mask, 0)
				code, _ := ws.ParseCloseFrameData(reply.Payload)
				replyCode <- int(code)
			})
			server := httptest.NewServer(h2c.NewHandler(handler, new(http2.Server)))
			defer server.Close()
			sender := raw.NewSender()
			defer sender.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			conn, _, err := sender.DialHTTP2WebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), raw.WebSocketOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			kind, payload, err := conn.ReadMessageContext(ctx)
			wantKind := 0
			if tc.prefix != "" {
				wantKind = websocket.BinaryMessage
			}
			if kind != wantKind || string(payload) != tc.prefix || raw.GetErrorType(err) != "protocol" || !errors.Is(err, tc.cause) {
				t.Fatalf("kind=%d, payload=%q, error=%v", kind, payload, err)
			}
			select {
			case code := <-replyCode:
				if code != tc.closeCode {
					t.Fatalf("peer close code=%d, want=%d", code, tc.closeCode)
				}
			case <-ctx.Done():
				t.Fatal("peer did not receive a closing frame")
			}
			if err := conn.WriteMessage(websocket.BinaryMessage, nil); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("session remained open after a protocol error: %v", err)
			}
		})
	}
}

func testWebSocketBufferedResponsePrefix(t *testing.T) {
	for _, mode := range []string{"short frame", "read limit"} {
		t.Run(mode, func(t *testing.T) {
			const prefix = "\x00a\xff"
			handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.WriteHeader(http.StatusOK)
				if err := ws.WriteFrame(w, ws.NewFrame(ws.OpBinary, false, []byte(prefix))); err != nil {
					t.Error(err)
					return
				}
				if mode == "read limit" {
					if err := ws.WriteFrame(w, ws.NewFrame(ws.OpContinuation, true, []byte("end"))); err != nil {
						t.Error(err)
						return
					}
					w.(http.Flusher).Flush()
					_, _ = ws.ReadFrame(req.Body)
					return
				}
				if err := ws.WriteHeader(w, ws.Header{Fin: true, OpCode: ws.OpContinuation, Length: 3}); err != nil {
					t.Error(err)
					return
				}
				io.WriteString(w, "b")
			})
			server := httptest.NewServer(h2c.NewHandler(handler, new(http2.Server)))
			defer server.Close()
			sender := raw.NewSender()
			defer sender.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			opts := raw.WebSocketOptions{}
			if mode == "read limit" {
				opts.ReadLimit = 4
			}
			conn, _, err := sender.DialHTTP2WebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			deadline, _ := ctx.Deadline()
			conn.SetReadDeadline(deadline)
			kind, payload, err := conn.ReadMessage()
			want := prefix + "b"
			correctError := websocket.IsCloseError(err, websocket.CloseAbnormalClosure)
			if mode == "read limit" {
				want = prefix
				correctError = errors.Is(err, websocket.ErrReadLimit)
			}
			if kind != websocket.BinaryMessage || string(payload) != want || !correctError {
				t.Fatalf("kind=%d payload=%q want=%q error=%v", kind, payload, want, err)
			}
			if kind, data, again := conn.ReadMessage(); kind != 0 || data != nil || again != err {
				t.Fatalf("repeated read returned kind=%d payload=%q error=%v", kind, data, again)
			}
		})
	}
}

func testWebSocketTextUpload(t *testing.T) {
	for _, extended := range []bool{false, true} {
		t.Run(fmt.Sprintf("extended=%t", extended), func(t *testing.T) {
			type peerResult struct {
				kind    int
				payload []byte
				err     error
			}
			aborted := make(chan peerResult, 1)
			prefixSeen := make(chan struct{})
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var next func() (int, io.Reader, error)
				var echo func(int, []byte) error
				if req.ProtoMajor == 2 {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					reader := wsutil.NewReader(req.Body, ws.StateServerSide)
					next = func() (int, io.Reader, error) {
						head, err := reader.NextFrame()
						return int(head.OpCode), reader, err
					}
					echo = func(kind int, payload []byte) error {
						err := ws.WriteFrame(w, ws.NewFrame(ws.OpCode(kind), true, payload))
						w.(http.Flusher).Flush()
						return err
					}
				} else {
					upgrader := websocket.Upgrader{}
					conn, err := upgrader.Upgrade(w, req, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					next, echo = conn.NextReader, conn.WriteMessage
				}
				kind, body, err := next()
				if err != nil {
					t.Error(err)
					return
				}
				payload, err := io.ReadAll(body)
				if err != nil {
					t.Error(err)
					return
				}
				if err := echo(kind, payload); err != nil {
					t.Error(err)
					return
				}
				kind, body, err = next()
				payload = nil
				if err == nil {
					var first [1]byte
					n, readErr := io.ReadFull(body, first[:])
					payload = append(payload, first[:n]...)
					if readErr == nil {
						close(prefixSeen)
						var rest []byte
						rest, readErr = io.ReadAll(body)
						payload = append(payload, rest...)
					}
					err = readErr
				}
				aborted <- peerResult{kind, payload, err}
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			sender := raw.NewSender()
			defer sender.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()
			target := "wss" + strings.TrimPrefix(server.URL, "https")
			opts := raw.WebSocketOptions{Transport: raw.Options{InsecureTLS: true}}
			var send func(int, io.Reader) (int64, error)
			var receive func() (int, []byte, error)
			if extended {
				conn, _, err := sender.DialHTTP2WebSocket(ctx, target, opts)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				conn.SetReadDeadline(deadline)
				send = func(kind int, src io.Reader) (int64, error) { return conn.WriteMessageFromContext(ctx, kind, src) }
				receive = conn.ReadMessage
			} else {
				conn, _, err := sender.DialWebSocket(ctx, target, opts)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				conn.SetReadDeadline(deadline)
				send = func(kind int, src io.Reader) (int64, error) {
					return raw.WriteWebSocketMessageFromContext(ctx, conn, kind, src)
				}
				receive = conn.ReadMessage
			}
			n, err := send(websocket.TextMessage, bytes.NewReader([]byte{0xe2, 0x82}))
			if n != 0 || !errors.Is(err, wsutil.ErrInvalidUTF8) || raw.GetErrorType(err) != "validation" {
				t.Fatalf("truncated rune count=%d, error=%v", n, err)
			}
			prefix := strings.Repeat("x", (32<<10)-1)
			const suffix = "\uFFFD Türkçe € 🌍"
			src := io.MultiReader(strings.NewReader(prefix+"🌍"), iotest.OneByteReader(strings.NewReader(suffix)))
			want := prefix + "🌍" + suffix
			n, err = send(websocket.TextMessage, src)
			if n != int64(len(want)) || err != nil {
				t.Fatalf("text count=%d, error=%v", n, err)
			}
			kind, got, err := receive()
			if err != nil || kind != websocket.TextMessage || string(got) != want {
				t.Fatalf("echo kind=%d bytes=%d, error=%v", kind, len(got), err)
			}
			sourceErr := errors.New("source fails after prefix")
			src = io.MultiReader(strings.NewReader(prefix), uploadReaderFunc(func(p []byte) (int, error) {
				select {
				case <-prefixSeen:
					return copy(p, []byte{0xff, 'z'}), sourceErr
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			}))
			n, err = send(websocket.TextMessage, src)
			if n != int64(len(prefix)) || !errors.Is(err, wsutil.ErrInvalidUTF8) || !errors.Is(err, sourceErr) {
				t.Fatalf("aborted text count=%d, error=%v", n, err)
			}
			select {
			case peer := <-aborted:
				if peer.err == nil || peer.kind != websocket.TextMessage || len(peer.payload) == 0 ||
					!strings.HasPrefix(prefix, string(peer.payload)) {
					t.Fatalf("aborted peer kind=%d bytes=%d, error=%v", peer.kind, len(peer.payload), peer.err)
				}
			case <-ctx.Done():
				t.Fatal("peer did not observe upload termination")
			}
		})
	}
}

func testWebSocketInternationalizedURL(t *testing.T) {
	const host, asciiHost = "bücher.example", "xn--bcher-kva.example"
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "%s %s %s %s", req.Proto, req.Host, req.TLS.ServerName, req.RequestURI)
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{Certificates: []tls.Certificate{newDNSIdentityCertificate(t, asciiHost)}}
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	addr := server.Listener.Addr().(*net.TCPAddr)
	opts := raw.WebSocketOptions{Transport: raw.Options{
		ConnectIP: addr.IP.String(), TLSConfig: &tls.Config{RootCAs: roots},
	}}
	s := raw.NewSender()
	defer s.Close()
	for _, proto := range []string{"HTTP/1.1", "HTTP/2.0"} {
		for _, path := range []string{"/echo%2fpath?x=%2B&x=one+two", "/echo?"} {
			t.Run(proto+path, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				target := fmt.Sprintf("wss://%s:%d%s", host, addr.Port, path)
				var resp *http.Response
				var err error
				if proto == "HTTP/1.1" {
					var conn *websocket.Conn
					conn, resp, err = s.DialWebSocket(ctx, target, opts)
					if conn != nil {
						conn.Close()
					}
				} else {
					var conn *raw.HTTP2WebSocket
					conn, resp, err = s.DialHTTP2WebSocket(ctx, target, opts)
					if conn != nil {
						conn.Close()
					}
				}
				if !errors.Is(err, websocket.ErrBadHandshake) || resp == nil || resp.StatusCode != http.StatusForbidden {
					t.Fatalf("response=%v, error=%v", resp, err)
				}
				defer resp.Body.Close()
				got, err := io.ReadAll(resp.Body)
				want := fmt.Sprintf("%s %s:%d %s %s", proto, asciiHost, addr.Port, asciiHost, path)
				if err != nil || string(got) != want || resp.TLS == nil || len(resp.TLS.VerifiedChains) == 0 {
					t.Fatalf("peer saw %q, want %q, read error=%v", got, want, err)
				}
			})
		}
	}
}

func TestHTTP2WebSocketWithoutSetting(t *testing.T) {
	opts := peer(t, func(sock net.Conn) error {
		preface := make([]byte, len(http2.ClientPreface))
		if _, err := io.ReadFull(sock, preface); err != nil {
			return err
		}
		if string(preface) != http2.ClientPreface {
			return errors.New("missing HTTP/2 preface")
		}
		fr := http2.NewFramer(sock, sock)
		if err := fr.WriteSettings(); err != nil {
			return err
		}
		for {
			f, err := fr.ReadFrame()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			if _, ok := f.(*http2.HeadersFrame); ok {
				return errors.New("received HEADERS without extended CONNECT support")
			}
		}
	})
	s := raw.NewSender()
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, resp, err := s.DialHTTP2WebSocket(ctx, fmt.Sprintf("ws://%s:%d/echo", opts.Host, opts.Port), raw.WebSocketOptions{})
	if conn != nil || resp != nil || err == nil || ctx.Err() != nil {
		t.Fatalf("session %v response %v error %v", conn, resp, err)
	}
}

func TestWebSocketHandshakeCancelCause(t *testing.T) {
	for _, proto := range []string{"http1", "http2"} {
		t.Run(proto, func(t *testing.T) {
			started := make(chan struct{})
			opts := peer(t, func(socket net.Conn) error {
				if proto == "http2" {
					preface := make([]byte, len(http2.ClientPreface))
					if _, err := io.ReadFull(socket, preface); err != nil {
						return err
					}
				} else if err := readMethod(bufio.NewReader(socket), "GET"); err != nil {
					return err
				}
				close(started)
				_, err := io.Copy(io.Discard, socket)
				return err
			})
			s := raw.NewSender()
			defer s.Close()
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			done := make(chan error, 1)
			go func() {
				target := fmt.Sprintf("ws://%s:%d/", opts.Host, opts.Port)
				var err error
				if proto == "http1" {
					_, _, err = s.DialWebSocket(ctx, target, raw.WebSocketOptions{})
				} else {
					_, _, err = s.DialHTTP2WebSocket(ctx, target, raw.WebSocketOptions{})
				}
				done <- err
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("handshake did not start")
			}
			reason := errors.New("caller stopped handshake")
			cancel(reason)
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) || !errors.Is(err, reason) {
					t.Errorf("cancellation: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("handshake did not stop after cancellation")
			}
		})
	}
}

func TestHTTP2WebSocketHeaderListLimit(t *testing.T) {
	status := hpack.HeaderField{Name: ":status", Value: "403"}
	tag := hpack.HeaderField{Name: "x-tag", Value: strings.Repeat("a", 256)}
	size := status.Size() + tag.Size()
	for _, limit := range []uint32{size, size - 1, 0, ^uint32(0)} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			var advertised atomic.Uint32
			var hasSetting atomic.Bool
			opts := peer(t, func(socket net.Conn) error {
				if _, err := io.CopyN(io.Discard, socket, int64(len(http2.ClientPreface))); err != nil {
					return err
				}
				fr := http2.NewFramer(socket, socket)
				if err := fr.WriteSettings(http2.Setting{ID: http2.SettingEnableConnectProtocol, Val: 1}); err != nil {
					return err
				}
				for {
					frame, err := fr.ReadFrame()
					if err != nil {
						return err
					}
					switch f := frame.(type) {
					case *http2.SettingsFrame:
						if v, ok := f.Value(http2.SettingMaxHeaderListSize); ok {
							advertised.Store(v)
							hasSetting.Store(true)
						}
					case *http2.HeadersFrame:
						var block bytes.Buffer
						encoder := hpack.NewEncoder(&block)
						for _, field := range []hpack.HeaderField{status, tag} {
							if err := encoder.WriteField(field); err != nil {
								return err
							}
						}
						if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: f.StreamID, BlockFragment: block.Bytes(), EndHeaders: true, EndStream: true}); err != nil {
							return err
						}
						_, err := io.Copy(io.Discard, socket)
						return err
					}
				}
			})
			opts.HTTP2Settings = &client.HTTP2Settings{MaxHeaderListSize: limit}
			s := raw.NewSender()
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			target := fmt.Sprintf("ws://%s:%d/", opts.Host, opts.Port)
			_, resp, err := s.DialHTTP2WebSocket(ctx, target, raw.WebSocketOptions{Transport: opts})
			if resp != nil {
				defer resp.Body.Close()
			}
			wantSetting := limit != ^uint32(0)
			wantLimit := limit
			if limit == 0 {
				wantLimit = 10 << 20
			}
			if hasSetting.Load() != wantSetting || wantSetting && advertised.Load() != wantLimit {
				t.Errorf("peer saw limit %d, present %t, configured %d", advertised.Load(), hasSetting.Load(), limit)
			}
			if limit != size-1 {
				if resp == nil || resp.StatusCode != 403 || resp.Header.Get("X-Tag") != tag.Value || !errors.Is(err, websocket.ErrBadHandshake) {
					t.Fatalf("permitted header list: response %v, error %v", resp, err)
				}
			} else {
				var streamErr http2.StreamError
				if resp != nil || raw.GetErrorType(err) != "protocol" || !errors.As(err, &streamErr) || streamErr.Code != http2.ErrCodeProtocol || ctx.Err() != nil {
					t.Fatalf("excess field size: response %v, error %v", resp, err)
				}
			}
		})
	}
}
