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
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"github.com/gorilla/websocket"
)

const wsCookieRoot = "session=first; Expires=Wed, 09 Jun 2027 10:18:14 GMT; Path=/"
const wsCookieAccount = "session=second; Path=/account; HttpOnly"

func addHandshakeCookies(h http.Header) {
	h.Add("Set-Cookie", wsCookieRoot)
	h.Add("Set-Cookie", wsCookieAccount)
}

func checkHandshakeCookies(t *testing.T, resp *http.Response) {
	t.Helper()
	if got := resp.Header.Values("Set-Cookie"); !slices.Equal(got, []string{wsCookieRoot, wsCookieAccount}) {
		t.Fatalf("handshake cookie fields: %q", got)
	}
	c := resp.Cookies()
	if len(c) != 2 || c[0].Name != "session" || c[0].Value != "first" || c[0].Path != "/" || c[0].Expires.UTC().Format(time.RFC1123) != "Wed, 09 Jun 2027 10:18:14 UTC" || c[1].Name != "session" || c[1].Value != "second" || c[1].Path != "/account" || !c[1].HttpOnly {
		t.Fatalf("parsed handshake cookies: %v", c)
	}
}

func checkWebSocketResponseTLS(t *testing.T, resp *http.Response, server *httptest.Server, secure bool, alpn string) {
	t.Helper()
	if !secure {
		if resp.TLS != nil {
			t.Fatal("unexpected TLS state on cleartext handshake")
		}
		return
	}
	state := resp.TLS
	if state == nil || !state.HandshakeComplete || state.NegotiatedProtocol != alpn || len(state.VerifiedChains) == 0 ||
		len(state.PeerCertificates) == 0 || !state.PeerCertificates[0].Equal(server.Certificate()) {
		t.Fatalf("opening response missing verified TLS state for %q", alpn)
	}
}

func TestWebSocketSession(t *testing.T) {
	for _, secure := range []bool{false, true} {
		scheme := "ws"
		if secure {
			scheme = "wss"
		}
		t.Run(scheme, func(t *testing.T) {
			upgrader := websocket.Upgrader{Subprotocols: []string{"echo"}, WriteBufferSize: 256, EnableCompression: true}
			done := make(chan error, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Host != "messages.example:9443" || r.Header.Get("X-Session") != "fixture" || secure && (r.TLS == nil || r.TLS.ServerName != "example.com") {
					http.Error(w, "metadata mismatch", 400)
					return
				}
				if r.URL.Path == "/deny" {
					http.Error(w, "denied", http.StatusForbidden)
					return
				}
				headers := make(http.Header)
				addHandshakeCookies(headers)
				conn, err := upgrader.Upgrade(w, r, headers)
				if err != nil {
					done <- err
					return
				}
				defer conn.Close()
				conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				for {
					kind, src, err := conn.NextReader()
					if err != nil {
						if websocket.IsCloseError(err, websocket.CloseNormalClosure) {
							err = nil
						}
						done <- err
						return
					}
					dst, err := conn.NextWriter(kind)
					if err == nil {
						_, err = io.Copy(dst, src)
					}
					if err == nil {
						err = dst.Close()
					}
					if err != nil {
						done <- err
						return
					}
				}
			}))
			if secure {
				server.StartTLS()
			} else {
				server.Start()
			}
			defer server.Close()
			opts := raw.WebSocketOptions{StreamRefusalBody: true, EnableCompression: secure, Header: http.Header{"X-Session": {"fixture"}, "host": {"messages.example:9443"}}, Subprotocols: []string{"echo"}}
			if secure {
				opts.Transport.SNI = "example.com"
				opts.Transport.MinTLSVersion = tls.VersionTLS12
				opts.Transport.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
			}
			sender := raw.NewSender()
			defer sender.Close()
			target := "ws" + strings.TrimPrefix(server.URL, "http") + "/echo"
			if secure {
				wrongName := opts
				wrongName.Transport.SNI = "other.invalid"
				unexpected, _, err := sender.DialWebSocket(context.Background(), target, wrongName)
				if unexpected != nil {
					unexpected.Close()
					t.Fatal("accepted certificate for another name")
				}
				var mismatch x509.HostnameError
				if !errors.As(err, &mismatch) || mismatch.Host != wrongName.Transport.SNI {
					t.Fatalf("expected TLS name mismatch, got %v", err)
				}
			}
			denied, refusal, err := sender.DialWebSocket(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http")+"/deny", opts)
			if denied != nil || !errors.Is(err, websocket.ErrBadHandshake) || refusal == nil || refusal.StatusCode != 403 {
				t.Fatalf("unexpected refusal: %v", err)
			}
			refusal.Body.Close()
			checkWebSocketResponseTLS(t, refusal, server, secure, "http/1.1")
			conn, resp, err := sender.DialWebSocket(context.Background(), target, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			checkHandshakeCookies(t, resp)
			checkWebSocketResponseTLS(t, resp, server, secure, "http/1.1")
			if resp.StatusCode != 101 || conn.Subprotocol() != "echo" {
				t.Fatal("handshake mismatch")
			}
			if negotiated := strings.Contains(resp.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate"); negotiated != secure {
				t.Fatalf("compression negotiated %t, requested %t", negotiated, secure)
			}
			sender.Close() // session ownership passed to the caller
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			pong := false
			conn.SetPongHandler(func(s string) error { pong = s == "hello"; return nil })
			if err := conn.WriteControl(websocket.PingMessage, []byte("hello"), time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			for _, kind := range []int{websocket.TextMessage, websocket.BinaryMessage} {
				data := []byte("Türkçe")
				if kind == websocket.BinaryMessage {
					data = bytes.Repeat([]byte{0, 255, 10, 13}, 20000)
				}
				if err := conn.WriteMessage(kind, data); err != nil {
					t.Fatal(err)
				}
				k, b, err := conn.ReadMessage()
				if err != nil || k != kind || !bytes.Equal(data, b) {
					t.Fatalf("message type %d: %v", k, err)
				}
			}
			if !pong {
				t.Fatal("missing pong")
			}
			if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"), time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				t.Fatalf("close: %v", err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWebSocketReject(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addHandshakeCookies(w.Header())
		http.Error(w, "rejected", 403)
	}))
	defer server.Close()
	sender := raw.NewSender()
	defer sender.Close()
	conn, resp, err := sender.DialWebSocket(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), raw.WebSocketOptions{})
	if raw.GetErrorType(err) != "protocol" || !errors.Is(err, websocket.ErrBadHandshake) || conn != nil || resp == nil || resp.StatusCode != 403 {
		t.Fatalf("response %v error %v", resp, err)
	}
	checkHandshakeCookies(t, resp)
	resp.Body.Close()
}

func TestHTTP1WebSocketStreamUpload(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprint(compressed), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				upgrader := websocket.Upgrader{EnableCompression: compressed}
				conn, err := upgrader.Upgrade(w, req, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				for range 2 {
					kind, payload, err := conn.ReadMessage()
					if err != nil {
						t.Error(err)
						return
					}
					if err := conn.WriteMessage(kind, payload); err != nil {
						t.Error(err)
						return
					}
				}
			}))
			defer server.Close()
			sender := raw.NewSender()
			defer sender.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			conn, _, err := sender.DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), raw.WebSocketOptions{EnableCompression: compressed})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			deadline, _ := ctx.Deadline()
			conn.SetReadDeadline(deadline)
			cause := errors.New("source failed")
			n, err := raw.WriteWebSocketBinaryFrom(conn, uploadReaderFunc(func(p []byte) (int, error) { return len(p) + 1, cause }))
			if n != 0 || !errors.Is(err, cause) || raw.GetErrorType(err) != "validation" {
				t.Fatalf("invalid upload count=%d, error=%v", n, err)
			}
			emptyReads := 0
			n, err = raw.WriteWebSocketBinaryFrom(conn, uploadReaderFunc(func([]byte) (int, error) {
				emptyReads++
				return 0, nil
			}))
			if n != 0 || emptyReads != 100 || !errors.Is(err, io.ErrNoProgress) {
				t.Fatalf("empty upload count=%d, reads=%d, error=%v", n, emptyReads, err)
			}
			canceled, stop := context.WithCancelCause(context.Background())
			stop(cause)
			n, err = raw.WriteWebSocketBinaryFromContext(canceled, conn, uploadReaderFunc(func([]byte) (int, error) {
				t.Fatal("pre-canceled upload read the source")
				return 0, io.EOF
			}))
			if n != 0 || !errors.Is(err, cause) || !errors.Is(err, context.Canceled) {
				t.Fatalf("pre-canceled count=%d, error=%v", n, err)
			}
			for _, want := range [][]byte{bytes.Repeat([]byte{0, 255, 10, 13}, 24576), nil} {
				n, err := raw.WriteWebSocketBinaryFromContext(ctx, conn, bytes.NewReader(want))
				if n != int64(len(want)) || err != nil {
					t.Fatalf("accepted=%d, error=%v", n, err)
				}
				kind, got, err := conn.ReadMessage()
				if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(want, got) {
					t.Fatalf("echo kind=%d bytes=%d, error=%v", kind, len(got), err)
				}
			}
		})
	}
}

func TestHTTP1WebSocketStreamUploadAbort(t *testing.T) {
	for _, cancelRead := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelRead), func(t *testing.T) {
			type result struct {
				payload []byte
				err     error
			}
			peer := make(chan result, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				upgrader := websocket.Upgrader{}
				conn, err := upgrader.Upgrade(w, req, nil)
				if err != nil {
					peer <- result{err: err}
					return
				}
				defer conn.Close()
				_, reader, err := conn.NextReader()
				if err != nil {
					peer <- result{err: err}
					return
				}
				payload, err := io.ReadAll(reader)
				peer <- result{payload, err}
			}))
			defer server.Close()
			sender := raw.NewSender()
			defer sender.Close()
			ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			conn, _, err := sender.DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), raw.WebSocketOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			prefix := bytes.Repeat([]byte{0, 255}, 16<<10)
			cause, sourceErr := errors.New("upload withdrawn"), errors.New("source failed")
			uploadCtx, cancel := context.WithCancelCause(ctx)
			defer cancel(nil)
			read := false
			n, err := raw.WriteWebSocketBinaryFromContext(uploadCtx, conn, uploadReaderFunc(func(p []byte) (int, error) {
				if !read {
					read = true
					return copy(p, prefix), nil
				}
				if cancelRead {
					cancel(cause)
					return copy(p, "withdrawn"), sourceErr
				}
				return 0, sourceErr
			}))
			if n != int64(len(prefix)) || !errors.Is(err, sourceErr) || errors.Is(err, cause) != cancelRead {
				t.Fatalf("accepted=%d, error=%v", n, err)
			}
			select {
			case got := <-peer:
				if got.err == nil || len(got.payload) == 0 || !bytes.HasPrefix(prefix, got.payload) {
					t.Fatalf("peer payload=%d bytes, error=%v", len(got.payload), got.err)
				}
			case <-ctx.Done():
				t.Fatal("peer kept waiting for the failed message's final frame")
			}
		})
	}
}

func TestHTTP1WebSocketStreamUploadBlockedPeer(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		<-release
	}))
	defer server.Close()
	defer close(release)
	sender := raw.NewSender()
	defer sender.Close()
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	conn, _, err := sender.DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), raw.WebSocketOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	writeCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	n, err := raw.WriteWebSocketBinaryFromContext(writeCtx, conn, uploadReaderFunc(func(p []byte) (int, error) {
		clear(p)
		return len(p), nil
	}))
	if n == 0 || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("accepted=%d, error=%v, opening context=%v", n, err, ctx.Err())
	}
}

func TestWebSocketUnofferedProtocol(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var upgrader websocket.Upgrader
		header := http.Header{}
		header.Set("Sec-WebSocket-Protocol", "Echo")
		conn, err := upgrader.Upgrade(w, r, header)
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	}))
	defer server.Close()
	s := raw.NewSender()
	defer s.Close()
	conn, resp, err := s.DialWebSocket(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), raw.WebSocketOptions{Subprotocols: []string{"echo"}})
	if conn != nil {
		defer conn.Close()
	}
	if resp == nil {
		t.Fatalf("missing handshake response: %v", err)
	}
	defer resp.Body.Close()
	if raw.GetErrorType(err) != "protocol" || !errors.Is(err, websocket.ErrBadHandshake) || conn != nil || resp.StatusCode != 101 {
		t.Fatalf("session returned %t, status %d, error %v", conn != nil, resp.StatusCode, err)
	}
}

func TestWebSocketServerCloseReason(t *testing.T) {
	for _, code := range []int{1012, 1013, 4001} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			const reason = "daha sonra bağlan"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var upgrader websocket.Upgrader
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second)); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			sender := raw.NewSender()
			defer sender.Close()
			conn, _, err := sender.DialWebSocket(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), raw.WebSocketOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetReadDeadline(time.Now().Add(time.Second))
			_, _, err = conn.ReadMessage()
			var closeErr *websocket.CloseError
			if !errors.As(err, &closeErr) || closeErr.Code != code || closeErr.Text != reason {
				t.Fatalf("peer close: %v", err)
			}
		})
	}
}

func TestWebSocketHandshakeValidationCategory(t *testing.T) {
	s := raw.NewSender()
	defer s.Close()
	for _, target := range []string{"ws://127.0.0.1:65536", "https://localhost", "ws://localhost#fragment", "ws://local%zz", "ws://localhost"} {
		t.Run(target, func(t *testing.T) {
			var opts raw.WebSocketOptions
			if target == "ws://localhost" {
				opts.Subprotocols = []string{"a", "a"}
			}
			ctx := context.Background()
			_, _, first := s.DialWebSocket(ctx, target, opts)
			_, _, second := s.DialHTTP2WebSocket(ctx, target, opts)
			for _, err := range []error{first, second} {
				if raw.GetErrorType(err) != "validation" {
					t.Fatalf("handshake input error %v", err)
				}
				var urlErr *url.Error
				if target == "ws://local%zz" && !errors.As(err, &urlErr) {
					t.Fatalf("lost URL parser error: %v", err)
				}
			}
		})
	}
}

func TestWebSocketShutdownDuringTLSCallback(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("handshake request sent after shutdown") }))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			s := raw.NewSender()
			callbackDone := make(chan struct{})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			opts := raw.WebSocketOptions{}
			opts.Transport.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})}
			opts.Transport.TLSConfig = &tls.Config{VerifyConnection: func(state tls.ConnectionState) error {
				if len(state.VerifiedChains) == 0 {
					return errors.New("certificate verification missing")
				}
				err := s.Close()
				close(callbackDone)
				return err
			}}
			target := "wss" + strings.TrimPrefix(srv.URL, "https")
			done := make(chan error, 1)
			go func() {
				if protocol == "http/2" {
					conn, _, err := s.DialHTTP2WebSocket(ctx, target, opts)
					if conn != nil {
						conn.Close()
					}
					done <- err
				} else {
					conn, _, err := s.DialWebSocket(ctx, target, opts)
					if conn != nil {
						conn.Close()
					}
					done <- err
				}
			}()
			select {
			case <-callbackDone:
			case <-ctx.Done():
				t.Fatal("Sender.Close stalled inside TLS verification")
			}
			select {
			case err := <-done:
				if !errors.Is(err, net.ErrClosed) || !errors.Is(err, context.Canceled) {
					t.Fatalf("missing shutdown cause: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("dial did not finish")
			}
		})
	}
}

type wsTestSink func([]byte) (int, error)

func (s wsTestSink) Write(p []byte) (int, error) { return s(p) }

func TestWebSocketMessageDestination(t *testing.T) {
	data := bytes.Repeat([]byte{0, 255, 13, 10}, 64<<10)
	upgrader := websocket.Upgrader{EnableCompression: true}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if err := conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
			return
		}
		conn.WriteMessage(websocket.TextMessage, []byte("next"))
	}))
	defer server.Close()
	sender := raw.NewSender()
	defer sender.Close()
	for _, mode := range []string{"exact", "over", "one byte", "short", "disk error", "negative count"} {
		t.Run(mode, func(t *testing.T) {
			conn, _, err := sender.DialWebSocket(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), raw.WebSocketOptions{EnableCompression: true})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			var got bytes.Buffer
			var dst io.Writer = &got
			var wantErr error
			limit := int64(len(data))
			want := len(data)
			switch mode {
			case "over":
				limit--
				want--
				wantErr = websocket.ErrReadLimit
			case "one byte":
				limit = 1
				want = 1
				wantErr = websocket.ErrReadLimit
			case "negative count":
				want = 0
				wantErr = io.ErrShortWrite
				dst = wsTestSink(func([]byte) (int, error) { return -1, nil })
			case "short", "disk error":
				var cause error
				wantErr = io.ErrShortWrite
				if mode == "disk error" {
					cause = errors.New("destination full")
					wantErr = cause
				}
				want = 3
				dst = wsTestSink(func(p []byte) (int, error) { got.Write(p[:want]); return want, cause })
			}
			kind, n, err := raw.ReadWebSocketMessageTo(conn, dst, limit)
			if kind != websocket.BinaryMessage || n != int64(want) || !errors.Is(err, wantErr) || !bytes.Equal(got.Bytes(), data[:want]) {
				t.Fatalf("kind %d, accepted %d, error %v", kind, n, err)
			}
			if wantErr != nil && wantErr != websocket.ErrReadLimit && raw.GetErrorType(err) != "io" {
				t.Fatalf("unclassified destination failure: %v", err)
			}
			got.Reset()
			kind, n, err = raw.ReadWebSocketMessageTo(conn, &got, 0)
			if kind != websocket.TextMessage || n != 4 || err != nil || got.String() != "next" {
				t.Fatalf("next message kind %d, accepted %d, error %v", kind, n, err)
			}
		})
	}
}

func TestWebSocketRefusalBodyLength(t *testing.T) {
	for _, size := range []int{100, 1024, 4096} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			data := bytes.Repeat([]byte{0, 255}, size/2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeWebSocketHints(w)
				w.Header().Set("Content-Length", fmt.Sprint(len(data)))
				w.WriteHeader(403)
				w.Write(data)
			}))
			defer server.Close()
			s := raw.NewSender()
			defer s.Close()
			_, resp, err := s.DialWebSocket(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), raw.WebSocketOptions{})
			if !errors.Is(err, websocket.ErrBadHandshake) || resp == nil || resp.StatusCode != 403 {
				t.Fatalf("refusal response %v, error %v", resp, err)
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			short := len(got) < size
			if !bytes.Equal(got, data[:min(size, 1024)]) || errors.Is(err, io.ErrUnexpectedEOF) != short || errors.Is(err, raw.ErrIncomplete) != short || !short && err != nil {
				t.Fatalf("received %d of %d bytes, read error %v", len(got), size, err)
			}
		})
	}
}

func TestWebSocketChunkedRefusalFraming(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, end string
			short     bool
		}{
			{"complete", "0\r\nX-Fixture: end\r\n\r\n", false},
			{"missing terminator", "", true},
			{"invalid chunk size", "invalid\r\n", false},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				opts := peer(t, func(c net.Conn) error {
					if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
						return err
					}
					_, err := fmt.Fprint(c, "HTTP/1.1 403 Forbidden\r\nTransfer-Encoding: chunked\r\nTrailer: X-Fixture\r\n\r\n7\r\npartial\r\n"+tc.end)
					return err
				})
				sender := raw.NewSender()
				defer sender.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				target := fmt.Sprintf("ws://%s:%d/", opts.Host, opts.Port)
				_, resp, err := sender.DialWebSocket(ctx, target, raw.WebSocketOptions{
					Transport: opts, StreamRefusalBody: stream,
					Header: http.Header{"X-Request-Fixture": {"sent"}},
				})
				if !errors.Is(err, websocket.ErrBadHandshake) || resp == nil || resp.StatusCode != 403 {
					t.Fatalf("response=%v, handshake error=%v", resp, err)
				}
				defer resp.Body.Close()
				if resp.Request == nil || resp.Request.Header.Get("X-Request-Fixture") != "sent" {
					t.Fatalf("opening request=%v", resp.Request)
				}
				got, err := io.ReadAll(resp.Body)
				if string(got) != "partial" {
					t.Fatalf("payload=%q, error=%v", got, err)
				}
				if tc.name == "complete" {
					if err != nil || resp.Trailer.Get("X-Fixture") != "end" {
						t.Fatalf("trailers=%v, error=%v", resp.Trailer, err)
					}
				} else if !errors.Is(err, raw.ErrIncomplete) || errors.Is(err, io.ErrUnexpectedEOF) != tc.short || raw.GetErrorType(err) != "io" {
					t.Fatalf("read error=%v", err)
				}
			})
		}
	}
}

func TestWebSocketOpeningReadTimeout(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprint(partial), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if partial {
					w.Header().Set("Content-Length", "4096")
					w.WriteHeader(403)
					w.Write([]byte("partial"))
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			s := raw.NewSender()
			defer s.Close()
			opts := raw.WebSocketOptions{Transport: raw.Options{ReadTimeout: 50 * time.Millisecond}}
			conn, resp, err := s.DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), opts)
			if conn != nil || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				t.Fatalf("connection %v, error %v, parent %v", conn, err, ctx.Err())
			}
			if partial {
				if resp == nil || resp.StatusCode != 403 {
					t.Fatal("lost partial refusal")
				}
				defer resp.Body.Close()
				got, err := io.ReadAll(resp.Body)
				if string(got) != "partial" || !errors.Is(err, raw.ErrIncomplete) {
					t.Fatalf("partial body %q, error %v", got, err)
				}
			}
		})
	}
}

func TestStreamWebSocketRefusal(t *testing.T) {
	payload := bytes.Repeat([]byte{0, 255, 1}, 32768)
	for _, chunked := range []bool{false, true} {
		t.Run(fmt.Sprint(chunked), func(t *testing.T) {
			release := make(chan struct{})
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeWebSocketHints(w)
				addHandshakeCookies(w.Header())
				if !chunked {
					w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				}
				w.WriteHeader(403)
				w.(http.Flusher).Flush()
				select {
				case <-release:
					w.Write(payload)
				case <-r.Context().Done():
				}
			}))
			defer server.Close()
			s := raw.NewSender()
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			opts := raw.WebSocketOptions{StreamRefusalBody: true, Transport: raw.Options{InsecureTLS: true}}
			ctx = traceWebSocketHints(t, ctx)
			_, resp, err := s.DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), opts)
			close(release)
			if !errors.Is(err, websocket.ErrBadHandshake) || resp == nil || resp.StatusCode != 403 || resp.TLS == nil || ctx.Err() != nil {
				t.Fatalf("opening response %v, error %v", resp, err)
			}
			defer resp.Body.Close()
			checkHandshakeCookies(t, resp)
			got, err := io.ReadAll(resp.Body)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("received %d bytes, error %v", len(got), err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if n, err := resp.Body.Read(make([]byte, 1)); n != 0 || !errors.Is(err, net.ErrClosed) ||
				errors.Is(err, raw.ErrIncomplete) || raw.GetErrorType(err) != "io" {
				t.Fatalf("read closed HTTP/1.1 refusal: bytes=%d error=%v", n, err)
			}
		})
	}
}

func writeWebSocketHints(w http.ResponseWriter) {
	w.Header().Add("Link", "</a>")
	w.Header().Add("Link", "</b>")
	w.WriteHeader(http.StatusEarlyHints)
	w.Header().Del("Link")
}

func traceWebSocketHints(t *testing.T, ctx context.Context) context.Context {
	t.Helper()
	count := 0
	t.Cleanup(func() {
		if count != 1 {
			t.Errorf("received %d informational blocks", count)
		}
	})
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
		count++
		if code != 103 || !slices.Equal(h.Values("Link"), []string{"</a>", "</b>"}) {
			t.Errorf("interim status %d, fields %v", code, h)
		}
		return nil
	}})
}

func TestWebSocketHintsBeforeUpgrade(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeWebSocketHints(w)
		up := websocket.Upgrader{}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.WriteMessage(websocket.TextMessage, []byte("ready"))
	}))
	defer server.Close()
	s := raw.NewSender()
	defer s.Close()
	for _, stream := range []bool{false, true} {
		ctx := traceWebSocketHints(t, context.Background())
		conn, resp, err := s.DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), raw.WebSocketOptions{StreamRefusalBody: stream})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, data, err := conn.ReadMessage()
		if err != nil || resp.StatusCode != 101 || resp.Header.Get("Link") != "" || string(data) != "ready" {
			t.Fatalf("status %d data %q error %v", resp.StatusCode, data, err)
		}
	}
}

func TestWebSocketInterimLimits(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeWebSocketHints(w)
		writeWebSocketHints(w)
		w.WriteHeader(403)
	}))
	defer server.Close()
	for _, opts := range []raw.Options{{MaxInformationalResponses: 1}, {HTTP1MaxResponseHeaderBytes: 24}} {
		s := raw.NewSender()
		_, resp, err := s.DialWebSocket(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), raw.WebSocketOptions{StreamRefusalBody: true, Transport: opts})
		s.Close()
		if resp != nil || raw.GetErrorType(err) != "protocol" {
			t.Fatalf("expected interim limit error, got response %v, error %v", resp, err)
		}
	}
}

func TestWebSocketOpeningBudgetWithSilentPeer(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, prefix := range []string{"HTTP/1.1 103 Early Hints\r\nLink: x", "HTTP/1.1 101 Switching Protocols\r\n", "HTTP/1.1 403 Forbidden\r\nX-Test: a\r\n"} {
			t.Run(fmt.Sprintf("%s/stream=%t", prefix[9:12], stream), func(t *testing.T) {
				done := make(chan struct{})
				transport := peer(t, func(c net.Conn) error {
					if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
						return err
					}
					if _, err := io.WriteString(c, prefix); err != nil {
						return err
					}
					<-done
					return nil
				})
				defer close(done)
				transport.HTTP1MaxResponseHeaderBytes = len(prefix)
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				s := raw.NewSender()
				defer s.Close()
				target := fmt.Sprintf("ws://%s:%d/", transport.Host, transport.Port)
				_, resp, err := s.DialWebSocket(ctx, target, raw.WebSocketOptions{StreamRefusalBody: stream, Transport: transport})
				if ctx.Err() != nil || resp != nil || raw.GetErrorType(err) != "protocol" {
					t.Fatalf("response %v, context %v, error %v", resp, ctx.Err(), err)
				}
			})
		}
	}
}

func TestWebSocketOpeningEOF(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, wire := range []string{"", "HTTP/1.", "HTTP/1.1 101 Switching Protocols\r\nUpgrade: web", "HTTP/1.1 403 Forbidden\r\n\r", "HTTP/1.1 103 Early Hints\r\nLink: </a>\r\n\r\n"} {
			t.Run(fmt.Sprintf("stream=%t/bytes=%d", stream, len(wire)), func(t *testing.T) {
				opts := peer(t, func(c net.Conn) error {
					if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
						return err
					}
					_, err := io.WriteString(c, wire)
					return err
				})
				s := raw.NewSender()
				defer s.Close()
				target := fmt.Sprintf("ws://%s:%d/", opts.Host, opts.Port)
				_, resp, err := s.DialWebSocket(context.Background(), target, raw.WebSocketOptions{Transport: opts, StreamRefusalBody: stream})
				if err == nil || resp != nil || errors.Is(err, raw.ErrIncomplete) != (wire != "") ||
					wire != "" && (!errors.Is(err, io.ErrUnexpectedEOF) || raw.GetErrorType(err) != "io") {
					t.Fatalf("got response %v and error %v", resp, err)
				}
			})
		}
	}
}

func TestWebSocketOpeningInterruptedAfterHints(t *testing.T) {
	for _, mode := range []string{"cancel", "read timeout"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", mode, stream), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusEarlyHints)
					<-r.Context().Done()
				}))
				defer server.Close()
				ctx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)
				cause := errors.New("caller stopped opening")
				seen := false
				ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
					Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
						seen = code == http.StatusEarlyHints
						if mode == "cancel" {
							cancel(cause)
						}
						return nil
					},
				})
				s := raw.NewSender()
				defer s.Close()
				opts := raw.WebSocketOptions{StreamRefusalBody: stream, Transport: raw.Options{ReadTimeout: 150 * time.Millisecond}}
				_, resp, err := s.DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), opts)
				if !seen || resp != nil || !errors.Is(err, raw.ErrIncomplete) {
					t.Fatalf("seen %t, response %v, error %v", seen, resp, err)
				}
				if mode == "cancel" {
					if !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
						t.Fatalf("lost cancellation: %v", err)
					}
				} else if ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) || raw.GetErrorType(err) != "timeout" {
					t.Fatalf("parent %v, timeout %v", ctx.Err(), err)
				}
			})
		}
	}
}

func TestWebSocketMalformedOpeningHeaders(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, status := range []string{"103 Early Hints", "101 Switching Protocols", "403 Forbidden"} {
			t.Run(fmt.Sprintf("%s/stream=%t", status, stream), func(t *testing.T) {
				opts := peer(t, func(c net.Conn) error {
					if err := readMethod(bufio.NewReader(c), "GET"); err != nil {
						return err
					}
					_, err := fmt.Fprintf(c, "HTTP/1.1 %s\r\nMissing-Colon\r\n\r\n", status)
					return err
				})
				s := raw.NewSender()
				defer s.Close()
				target := fmt.Sprintf("ws://%s:%d/", opts.Host, opts.Port)
				conn, resp, err := s.DialWebSocket(context.Background(), target, raw.WebSocketOptions{Transport: opts, StreamRefusalBody: stream})
				var parseErr textproto.ProtocolError
				if conn != nil || resp != nil || raw.GetErrorType(err) != "protocol" || !errors.As(err, &parseErr) || errors.Is(err, raw.ErrIncomplete) {
					t.Fatalf("connection %v, response %v, error %v", conn, resp, err)
				}
			})
		}
	}
}

func TestWebSocketReceiveContext(t *testing.T) {
	for _, secure := range []bool{false, true} {
		for _, mode := range []string{"cancel", "cancel_buffered", "local_close"} {
			buffered := mode == "cancel_buffered"
			t.Run(fmt.Sprintf("tls=%t/%s", secure, mode), func(t *testing.T) {
				peerDone := make(chan error, 1)
				upgrader := websocket.Upgrader{}
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						peerDone <- err
						return
					}
					defer conn.Close()
					err = conn.WriteMessage(websocket.BinaryMessage, []byte("first"))
					if err == nil {
						// An optional final fragment can already be in the client read buffer.
						frames := []byte{0x02, 2, 0, 255}
						if buffered {
							frames = append(frames, 0x80, 2, 7, 9)
						}
						_, err = conn.UnderlyingConn().Write(frames)
					}
					if err == nil {
						conn.SetReadDeadline(time.Now().Add(5 * time.Second))
						_, _, err = conn.ReadMessage()
						if websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
							err = nil
						} else if err == nil {
							err = errors.New("unexpected client message")
						}
					}
					peerDone <- err
				}))
				if secure {
					server.StartTLS()
				} else {
					server.Start()
				}
				defer server.Close()
				var opts raw.WebSocketOptions
				if secure {
					opts.Transport.CustomCACerts = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
				}
				s := raw.NewSender()
				defer s.Close()
				ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
				defer stop()
				conn, _, err := s.DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), opts)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				reason := errors.New("stop receiving")
				pre, cancelPre := context.WithCancelCause(ctx)
				cancelPre(reason)
				var got bytes.Buffer
				if _, n, err := raw.ReadWebSocketMessageToContext(pre, conn, &got, 8); n != 0 || !errors.Is(err, reason) || !errors.Is(err, context.Canceled) {
					t.Fatalf("pre-canceled: %d %v", n, err)
				}
				first, cancelFirst := context.WithCancel(ctx)
				kind, n, err := raw.ReadWebSocketMessageToContext(first, conn, &got, 8)
				cancelFirst()
				if kind != websocket.BinaryMessage || n != 5 || got.String() != "first" || err != nil {
					t.Fatalf("first message: %d %d %x %v", kind, n, got.Bytes(), err)
				}
				got.Reset()
				readCtx, cancelRead := context.WithCancelCause(ctx)
				defer cancelRead(nil)
				prefix := make(chan struct{})
				if mode == "local_close" {
					go func() {
						select {
						case <-prefix:
							conn.Close()
						case <-ctx.Done():
						}
					}()
				}
				dst := responseWriterFunc(func(p []byte) (int, error) {
					n, err := got.Write(p)
					if n > 0 && got.Len() == 2 {
						if mode == "local_close" {
							close(prefix)
						} else {
							cancelRead(reason)
						}
					}
					return n, err
				})
				kind, n, err = raw.ReadWebSocketMessageToContext(readCtx, conn, dst, 8)
				expectedError := errors.Is(err, reason) && errors.Is(err, context.Canceled)
				if mode == "local_close" {
					expectedError = errors.Is(err, net.ErrClosed) && readCtx.Err() == nil
				}
				if kind != websocket.BinaryMessage || n != 2 || got.String() != "\x00\xff" || !expectedError {
					t.Fatalf("interrupted message: %d %d %x %v", kind, n, got.Bytes(), err)
				}
				select {
				case err := <-peerDone:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal("peer did not observe close")
				}
			})
		}
	}
}

func checkOpeningWebSocketReadLimit(t *testing.T, limit int64, kind int, data []byte, err error, overflowPrefix []byte) {
	t.Helper()
	want := []byte{0, 255, 4, 8, 16}
	if limit < int64(len(want)) {
		if !bytes.Equal(data, overflowPrefix) || !errors.Is(err, websocket.ErrReadLimit) {
			t.Fatalf("limit=%d body=%x err=%v", limit, data, err)
		}
	} else if kind != websocket.BinaryMessage || err != nil || !bytes.Equal(data, want) {
		t.Fatalf("limit=%d kind=%d body=%x err=%v", limit, kind, data, err)
	}
}

func TestWebSocketOpeningReadLimit(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		_, err = c.UnderlyingConn().Write([]byte{0x02, 2, 0, 255, 0x80, 3, 4, 8, 16})
		if err != nil {
			t.Error(err)
			return
		}
		c.SetReadDeadline(time.Now().Add(time.Second))
		_, _, _ = c.ReadMessage()
	}))
	defer server.Close()
	s := raw.NewSender()
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	for _, limit := range []int64{5, 4} {
		c, _, err := s.DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), raw.WebSocketOptions{ReadLimit: limit})
		if err != nil {
			t.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(time.Second))
		kind, data, err := c.ReadMessage()
		c.Close()
		checkOpeningWebSocketReadLimit(t, limit, kind, data, err, []byte{0, 255})
	}
}
