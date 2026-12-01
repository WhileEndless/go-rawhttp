package client

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsflate"
	"github.com/gobwas/ws/wsutil"
	"github.com/gorilla/websocket"
)

func TestWebSocketNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		protocol, extensions []string
		compression          bool
		ok                   bool
	}{
		{"no selection", nil, nil, false, true},
		{"offer from header", []string{"chat"}, nil, false, true},
		{"multiple selections", []string{"chat", "echo"}, nil, false, false},
		{"empty selection", []string{""}, nil, false, false},
		{"comma list", []string{"chat, echo"}, nil, false, false},
		{"unknown extension", nil, []string{"other"}, true, false},
		{"unsolicited compression", nil, []string{"permessage-deflate; client_no_context_takeover; server_no_context_takeover"}, false, false},
		{"compression", nil, []string{"permessage-deflate; client_no_context_takeover; server_no_context_takeover"}, true, true},
		{"multiple extensions", nil, []string{"permessage-deflate; client_no_context_takeover; server_no_context_takeover", "other"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := make(http.Header)
			header.Set("Sec-WebSocket-Accept", "checked by dialer")
			for _, p := range tc.protocol {
				header.Add("Sec-WebSocket-Protocol", p)
			}
			for _, e := range tc.extensions {
				header.Add("Sec-WebSocket-Extensions", e)
			}
			opts := WebSocketOptions{EnableCompression: tc.compression, Header: http.Header{"Sec-WebSocket-Protocol": {"echo, chat"}}}
			opts, err := prepareWebSocketOffer(opts)
			if err != nil {
				t.Fatal(err)
			}
			err = validateWebSocketHandshake(header, opts)
			if (err == nil) != tc.ok || err != nil && !errors.Is(err, websocket.ErrBadHandshake) {
				t.Fatalf("error %v", err)
			}
		})
	}
}

func TestWebSocketOffer(t *testing.T) {
	for _, protocols := range [][]string{{""}, {"echo", "echo"}, {"echo chat"}, {"echo,chat"}} {
		if _, err := prepareWebSocketOffer(WebSocketOptions{Subprotocols: protocols}); err == nil {
			t.Errorf("accepted %q", protocols)
		}
	}
	header := http.Header{"sec-websocket-protocol": {"echo, chat"}}
	opts, err := prepareWebSocketOffer(WebSocketOptions{Header: header})
	if err != nil || len(opts.Header) != 0 || len(header) != 1 || len(opts.Subprotocols) != 2 || opts.Subprotocols[1] != "chat" {
		t.Fatalf("options %+v, header %v, error %v", opts, header, err)
	}
}

func TestHTTP2WebSocketCompletedReadContext(t *testing.T) {
	frames := bytes.NewReader([]byte{0x82, 1, 7, 0x82, 1, 9})
	conn := &HTTP2WebSocket{body: io.NopCloser(frames)}
	for _, want := range []byte{7, 9} {
		ctx, cancel := context.WithCancel(context.Background())
		var dst bytes.Buffer
		kind, n, err := conn.ReadMessageToContext(ctx, &dst)
		cancel()
		if err != nil || kind != websocket.BinaryMessage || n != 1 || !bytes.Equal(dst.Bytes(), []byte{want}) {
			t.Fatalf("kind=%d n=%d data=%x err=%v", kind, n, dst.Bytes(), err)
		}
	}
}

func TestHTTP2WebSocketTruncatedMessage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input []byte
		want  string
	}{
		{"missing frame header", nil, ""},
		{"partial frame header", []byte{0x82}, ""},
		{"partial binary payload", []byte{0x82, 3, 'a'}, "a"},
		{"missing continuation", []byte{0x02, 1, 'a'}, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := HTTP2WebSocket{body: io.NopCloser(bytes.NewReader(tc.input))}
			kind, data, err := s.ReadMessage()
			wantKind := 0
			if tc.want != "" {
				wantKind = websocket.BinaryMessage
			}
			if kind != wantKind || string(data) != tc.want || !websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
				t.Fatalf("first read kind=%d, bytes=%q, error=%v", kind, data, err)
			}
			if kind, data, repeated := s.ReadMessage(); kind != 0 || data != nil || repeated != err {
				t.Fatalf("repeated read kind=%d, bytes=%q, error=%v", kind, data, repeated)
			}
		})
	}
}

// Provide a close-frame sink to sessions built with an in-memory response.
func attachWebSocketCloseSink(t *testing.T, session *HTTP2WebSocket) {
	t.Helper()
	socket, peer := net.Pipe()
	input, output := io.Pipe()
	done := make(chan error, 1)
	session.socket, session.writer, session.uploadDone = socket, output, done
	go func() {
		_, err := io.Copy(io.Discard, input)
		done <- err
	}()
	t.Cleanup(func() {
		session.Close()
		input.Close()
		peer.Close()
	})
}

func TestHTTP2WebSocketReadLimit(t *testing.T) {
	payload := bytes.Repeat([]byte("data"), 64)
	plain := ws.NewBinaryFrame(payload)
	compressed, err := wsflate.CompressFrame(plain)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		frame    ws.Frame
		limit    int64
		fragment bool
		tooLarge bool
		prefix   int
	}{
		{"exact", plain, 256, false, false, 0},
		{"over", plain, 255, false, true, 0},
		{"fragment exact", plain, 256, true, false, 0},
		{"fragment over", plain, 255, true, true, 128},
		{"inflated exact", compressed, 256, true, false, 0},
		{"inflated over", compressed, 255, true, true, 255},
		{"encoded over", compressed, 1, false, true, 0},
		{"unlimited", compressed, 0, false, false, 0},
		{"max int", compressed, math.MaxInt64, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire bytes.Buffer
			frames := []ws.Frame{tc.frame}
			if tc.fragment {
				first := tc.frame
				n := len(first.Payload) / 2
				first.Payload = first.Payload[:n]
				first.Header.Length = int64(n)
				first.Header.Fin = false
				frames = []ws.Frame{first, ws.NewPongFrame([]byte("ok")), ws.NewFrame(ws.OpContinuation, true, tc.frame.Payload[n:])}
			}
			for range 2 {
				for _, f := range frames {
					if err := ws.WriteFrame(&wire, f); err != nil {
						t.Fatal(err)
					}
				}
			}
			s := HTTP2WebSocket{body: io.NopCloser(&wire), compressed: true}
			attachWebSocketCloseSink(t, &s)
			s.SetReadLimit(tc.limit)
			for i := range 2 {
				kind, data, err := s.ReadMessage()
				if tc.tooLarge {
					var want []byte
					wantKind := 0
					if i == 0 && tc.prefix > 0 {
						want = payload[:tc.prefix]
						wantKind = websocket.BinaryMessage
					}
					if !errors.Is(err, websocket.ErrReadLimit) || kind != wantKind || !bytes.Equal(want, data) {
						t.Fatalf("kind %d, read %d bytes, expected %d, error %v", kind, len(data), len(want), err)
					}
				} else if err != nil || kind != int(ws.OpBinary) || !bytes.Equal(data, payload) {
					t.Fatalf("kind %d, read %d bytes, error %v", kind, len(data), err)
				}
			}
		})
	}
}

func TestHTTP2WebSocketPeerCloseDuringReply(t *testing.T) {
	for _, code := range []int{1001, 1012, 1013, 1014, 4001} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			var body bytes.Buffer
			if err := ws.WriteFrame(&body, ws.NewCloseFrame(websocket.FormatCloseMessage(code, "yeniden başlatılıyor"))); err != nil {
				t.Fatal(err)
			}
			sock, peer := net.Pipe()
			defer sock.Close()
			defer peer.Close()
			input, output := io.Pipe()
			input.Close()
			defer output.Close()
			s := HTTP2WebSocket{body: io.NopCloser(&body), writer: output, socket: sock}
			_, _, err := s.ReadMessage()
			var closeErr *websocket.CloseError
			if !errors.As(err, &closeErr) || closeErr.Code != code || closeErr.Text != "yeniden başlatılıyor" ||
				!errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("peer close: %v", err)
			}
		})
	}
}

func TestHTTP2WebSocketCloseReplyBlocked(t *testing.T) {
	var body bytes.Buffer
	payload := websocket.FormatCloseMessage(websocket.CloseGoingAway, "restart")
	if err := ws.WriteFrame(&body, ws.NewCloseFrame(payload)); err != nil {
		t.Fatal(err)
	}
	sock, peer := net.Pipe()
	defer peer.Close()
	input, output := io.Pipe()
	defer input.Close()
	s := HTTP2WebSocket{body: io.NopCloser(&body), writer: output, socket: sock}
	defer s.Close()
	done := make(chan error, 1)
	go func() {
		_, _, err := s.ReadMessage()
		done <- err
	}()
	select {
	case err := <-done:
		var closeErr *websocket.CloseError
		if !errors.As(err, &closeErr) || closeErr.Code != websocket.CloseGoingAway || closeErr.Text != "restart" ||
			!errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("peer close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peer close hidden by blocked reply")
	}
}

func TestHTTP2WebSocketCloseStreamResult(t *testing.T) {
	streamFailure := errors.New("HTTP/2 stream reset")
	closeFailure := errors.New("response cleanup failed")
	for _, tc := range []struct {
		name, suffix string
		failure      error
		protocolErr  bool
		cleanup      error
	}{
		{"normal end", "", io.EOF, false, nil},
		{"transport failure", "", streamFailure, false, nil},
		{"unexpected data", "x", io.EOF, true, nil},
		{"unexpected data with failure", "x", streamFailure, true, closeFailure},
		{"cleanup failure", "", io.EOF, false, closeFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body bytes.Buffer
			if err := ws.WriteFrame(&body, ws.NewCloseFrame(websocket.FormatCloseMessage(1000, "done"))); err != nil {
				t.Fatal(err)
			}
			tail := webSocketTestReader(func(p []byte) (int, error) { return copy(p, tc.suffix), tc.failure })
			socket, peer := net.Pipe()
			defer peer.Close()
			if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			input, output := io.Pipe()
			defer input.Close()
			s := HTTP2WebSocket{socket: socket, writer: output,
				body: failingWebSocketBody{io.NopCloser(io.MultiReader(&body, tail)), tc.cleanup}}
			defer s.Close()
			s.closeSent.Store(true)
			_, _, err := s.ReadMessage()
			var closeErr *websocket.CloseError
			if !errors.As(err, &closeErr) || closeErr.Code != 1000 || closeErr.Text != "done" {
				t.Fatalf("peer close not retained: %v", err)
			}
			if errors.Is(err, streamFailure) != (tc.failure == streamFailure) ||
				(rawerrors.GetErrorType(err) == rawerrors.ErrorTypeProtocol) != tc.protocolErr {
				t.Fatalf("closing stream diagnostics: %v", err)
			}
			if tc.name == "normal end" && !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				t.Fatalf("clean close: %v", err)
			}
			if !s.closed.Load() || tc.cleanup != nil && !errors.Is(err, tc.cleanup) {
				t.Fatalf("closed=%t, error=%v", s.closed.Load(), err)
			}
			var probe [1]byte
			if n, err := peer.Read(probe[:]); n != 0 || err != io.EOF {
				t.Fatalf("peer socket read=%d, error=%v", n, err)
			}
			for _, kind := range []int{websocket.BinaryMessage, websocket.PingMessage} {
				if err := s.WriteMessage(kind, nil); !errors.Is(err, net.ErrClosed) || !errors.Is(err, websocket.ErrCloseSent) {
					t.Fatalf("post-close write kind=%d, error=%v", kind, err)
				}
			}
		})
	}
}

func TestHTTP2WebSocketPeerCloseHonorsReceiveCancellation(t *testing.T) {
	var body bytes.Buffer
	if err := ws.WriteFrame(&body, ws.NewCloseFrame(websocket.FormatCloseMessage(1000, "done"))); err != nil {
		t.Fatal(err)
	}
	socket, peer := net.Pipe()
	defer peer.Close()
	input, output := io.Pipe()
	defer input.Close()
	s := HTTP2WebSocket{body: io.NopCloser(&body), writer: output, socket: socket, uploadDone: make(chan error)}
	defer s.Close()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	reply := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, input)
		reply <- err
	}()
	result := make(chan error, 1)
	go func() {
		_, _, err := s.ReadMessageContext(ctx)
		result <- err
	}()
	select {
	case err := <-reply:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("close frame did not reach the transport")
	}
	cause := errors.New("caller canceled close")
	cancel(cause)
	select {
	case err := <-result:
		var closeErr *websocket.CloseError
		if !errors.As(err, &closeErr) || closeErr.Code != 1000 || closeErr.Text != "done" ||
			!errors.Is(err, cause) || !errors.Is(err, context.Canceled) {
			t.Fatalf("close result: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("peer close kept waiting for the upload after receive cancellation")
	}
}

func TestHTTP2WebSocketCloseReleasesUploadCompletionWait(t *testing.T) {
	socket, peer := net.Pipe()
	defer peer.Close()
	input, output := io.Pipe()
	defer input.Close()
	uploadDone := make(chan error, 1)
	defer func() { uploadDone <- nil }()
	s := HTTP2WebSocket{body: http.NoBody, writer: output, socket: socket, uploadDone: uploadDone, done: make(chan struct{})}
	defer s.Close()
	consumed := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, input)
		consumed <- err
	}()
	result := make(chan error, 1)
	go func() { result <- s.WriteMessage(websocket.CloseMessage, nil) }()
	select {
	case err := <-consumed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("close frame did not reach the transport")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("close frame result: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("close frame remained blocked after the session closed")
	}
}

func TestHTTP2WebSocketPingDuringShutdown(t *testing.T) {
	for _, closing := range []bool{false, true} {
		name := "blocked pong"
		if closing {
			name = "ping after local close"
		}
		t.Run(name, func(t *testing.T) {
			var body bytes.Buffer
			for _, frame := range []ws.Frame{ws.NewPingFrame([]byte("alive")), ws.NewCloseFrame(websocket.FormatCloseMessage(1000, "done"))} {
				if err := ws.WriteFrame(&body, frame); err != nil {
					t.Fatal(err)
				}
			}
			sock, peer := net.Pipe()
			defer peer.Close()
			input, output := io.Pipe()
			defer input.Close()
			s := HTTP2WebSocket{body: io.NopCloser(&body), writer: output, socket: sock}
			s.closeSent.Store(closing)
			defer s.Close()
			done := make(chan error, 1)
			go func() {
				_, _, err := s.ReadMessage()
				done <- err
			}()
			select {
			case err := <-done:
				if closing {
					var e *websocket.CloseError
					if !errors.As(err, &e) || e.Code != 1000 || e.Text != "done" {
						t.Fatalf("peer close: %v", err)
					}
				} else if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("pong write: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("reader blocked writing pong")
			}
		})
	}
}

func TestHTTP2WebSocketPongTimeoutPreservesMessagePrefix(t *testing.T) {
	var wire bytes.Buffer
	prefix := []byte{0, 'a', 255}
	first := ws.NewBinaryFrame(prefix)
	first.Header.Fin = false
	for _, frame := range []ws.Frame{first, ws.NewPingFrame([]byte("alive"))} {
		if err := ws.WriteFrame(&wire, frame); err != nil {
			t.Fatal(err)
		}
	}
	socket, peer := net.Pipe()
	defer peer.Close()
	in, out := io.Pipe()
	defer in.Close()
	closeFailure := errors.New("response body close failed")
	s := HTTP2WebSocket{
		body:   failingWebSocketBody{io.NopCloser(&wire), closeFailure},
		writer: out, socket: socket, pongTimeout: 25 * time.Millisecond,
	}
	defer s.Close()
	var got bytes.Buffer
	kind, n, err := s.ReadMessageTo(&got)
	if kind != websocket.BinaryMessage || n != int64(len(prefix)) || !bytes.Equal(got.Bytes(), prefix) ||
		!errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, io.ErrClosedPipe) || !errors.Is(err, closeFailure) ||
		rawerrors.GetErrorType(err) != rawerrors.ErrorTypeTimeout || !s.closed.Load() {
		t.Fatalf("kind=%d, bytes=%d, payload=%x, closed=%t, error=%v", kind, n, got.Bytes(), s.closed.Load(), err)
	}
}

func TestWebSocketInvalidCloseStatus(t *testing.T) {
	for _, code := range []ws.StatusCode{1005, 1006, 1015, 5000, 65535} {
		if err := checkWebSocketClose(code, ""); err == nil {
			t.Errorf("accepted %d", code)
		}
	}
	for _, code := range []ws.StatusCode{1012, 1013, 1014} {
		if !errors.Is(checkWebSocketClose(code, "\xff"), ws.ErrProtocolInvalidUTF8) {
			t.Errorf("accepted invalid reason for %d", code)
		}
	}
}

func TestHTTP2WebSocketRejectsInvalidWritesBeforeSending(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	wire := make(chan []byte, 1)
	go func() { data, _ := io.ReadAll(reader); wire <- data }()
	uploaded := make(chan error, 1)
	uploaded <- nil
	conn := HTTP2WebSocket{writer: writer, uploadDone: uploaded}
	for _, invalid := range []struct {
		kind int
		data []byte
	}{
		{websocket.CloseMessage, []byte{3}},
		{websocket.CloseMessage, []byte{3, 237}},
		{websocket.CloseMessage, websocket.FormatCloseMessage(1012, "\xff")},
		{websocket.TextMessage, []byte{0xff}},
		{websocket.PingMessage, make([]byte, 126)},
		{42, nil},
	} {
		if err := conn.WriteMessage(invalid.kind, invalid.data); rawerrors.GetErrorType(err) != rawerrors.ErrorTypeValidation {
			t.Fatalf("kind %d payload %x: expected validation error, got %v", invalid.kind, invalid.data, err)
		}
	}
	for _, msg := range []struct {
		kind int
		data []byte
	}{
		{websocket.TextMessage, []byte("bağlı")},
		{websocket.BinaryMessage, []byte{0xff, 0}},
		{websocket.CloseMessage, nil},
	} {
		if err := conn.WriteMessage(msg.kind, msg.data); err != nil {
			t.Fatal(err)
		}
	}
	r := bytes.NewReader(<-wire)
	for _, expected := range []ws.Frame{ws.NewTextFrame([]byte("bağlı")), ws.NewBinaryFrame([]byte{0xff, 0}), ws.NewCloseFrame(nil)} {
		f, err := ws.ReadFrame(r)
		if err != nil {
			t.Fatal(err)
		}
		if !f.Header.Masked {
			t.Fatal("client sent an unmasked frame")
		}
		ws.Cipher(f.Payload, f.Header.Mask, 0)
		if f.Header.OpCode != expected.Header.OpCode || !bytes.Equal(f.Payload, expected.Payload) {
			t.Fatalf("opcode %v payload %x", f.Header.OpCode, f.Payload)
		}
	}
	if r.Len() != 0 {
		t.Fatalf("%d unexpected bytes", r.Len())
	}
}

func BenchmarkHTTP2WebSocketWrite8MiB(b *testing.B) {
	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		io.Copy(io.Discard, reader)
		close(done)
	}()
	defer func() { writer.Close(); <-done; reader.Close() }()
	conn := HTTP2WebSocket{writer: writer}
	data := make([]byte, 8<<20)
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
			b.Fatal(err)
		}
	}
}

func TestHTTP2WebSocketLargeWrite(t *testing.T) {
	payload := make([]byte, (2<<20)+3)
	for i := range payload {
		payload[i] = byte(i * 37)
	}
	original := bytes.Clone(payload)
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	conn := HTTP2WebSocket{writer: w}
	done := make(chan error, 1)
	go func() { done <- conn.WriteMessage(websocket.BinaryMessage, payload) }()
	frame, err := ws.ReadFrame(r)
	if err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if !frame.Header.Masked || !frame.Header.Fin || frame.Header.OpCode != ws.OpBinary || frame.Header.Length != int64(len(payload)) {
		t.Fatalf("header %+v", frame.Header)
	}
	ws.Cipher(frame.Payload, frame.Header.Mask, 0)
	if !bytes.Equal(payload, original) || !bytes.Equal(frame.Payload, original) {
		t.Fatal("payload changed")
	}
}

func TestWriteBinaryFromLiveSource(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(strconv.FormatBool(fail), func(t *testing.T) {
			src, feed := io.Pipe()
			defer feed.Close()
			defer src.Close()
			wire, out := io.Pipe()
			defer wire.Close()
			sock, peer := net.Pipe()
			defer peer.Close()
			closeErr := errors.New("upload socket cleanup failed")
			conn := HTTP2WebSocket{writer: out, body: io.NopCloser(bytes.NewReader(nil)), socket: sock, compressed: true}
			if fail {
				conn.socket = failingWebSocketConn{sock, closeErr}
			}
			defer conn.Close()
			emptyReads := 0
			empty := webSocketTestReader(func([]byte) (int, error) { emptyReads++; return 0, nil })
			if n, err := conn.WriteBinaryFrom(empty); n != 0 || emptyReads != 100 || !errors.Is(err, io.ErrNoProgress) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO {
				t.Errorf("empty source: sent %d after %d reads, error %v", n, emptyReads, err)
			}
			sourceErr := errors.New("source count unavailable")
			invalid := webSocketTestReader(func(p []byte) (int, error) { return len(p) + 1, sourceErr })
			n, err := conn.WriteBinaryFrom(invalid)
			if n != 0 || !errors.Is(err, sourceErr) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeValidation {
				t.Fatalf("invalid source result: sent %d, error %v", n, err)
			}
			type result struct {
				n   int64
				err error
			}
			done := make(chan result, 1)
			go func() { n, err := conn.WriteBinaryFrom(src); done <- result{n, err} }()
			readFrame := func(op ws.OpCode, fin bool, data string) {
				t.Helper()
				f, err := ws.ReadFrame(wire)
				if err != nil {
					t.Fatal(err)
				}
				if !f.Header.Masked || f.Header.OpCode != op || f.Header.Fin != fin || f.Header.Rsv != 0 {
					t.Fatalf("header %+v", f.Header)
				}
				ws.Cipher(f.Payload, f.Header.Mask, 0)
				if string(f.Payload) != data {
					t.Fatalf("payload %x", f.Payload)
				}
			}
			if _, err := feed.Write([]byte{0, 255}); err != nil {
				t.Fatal(err)
			}
			readFrame(ws.OpBinary, false, "\x00\xff")
			pong := make(chan error, 1)
			go func() { pong <- conn.WriteMessage(websocket.PongMessage, []byte("ok")) }()
			readFrame(ws.OpPong, true, "ok")
			if err := <-pong; err != nil {
				t.Fatal(err)
			}
			if fail {
				failure := errors.New("source offline")
				feed.CloseWithError(failure)
				if r := <-done; r.n != 2 || !errors.Is(r.err, failure) || !errors.Is(r.err, closeErr) || rawerrors.GetErrorType(r.err) != rawerrors.ErrorTypeIO {
					t.Fatalf("result %+v", r)
				}
				if _, err := ws.ReadFrame(wire); err != io.EOF {
					t.Fatalf("unexpected frame after failure: %v", err)
				}
			} else {
				if _, err := feed.Write([]byte("end")); err != nil {
					t.Fatal(err)
				}
				readFrame(ws.OpContinuation, false, "end")
				feed.Close()
				readFrame(ws.OpContinuation, true, "")
				if r := <-done; r.n != 5 || r.err != nil {
					t.Fatalf("result %+v", r)
				}
			}
		})
	}
}

func TestWriteBinaryFromAfterClose(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	sock, peer := net.Pipe()
	defer peer.Close()
	conn := HTTP2WebSocket{writer: w, body: io.NopCloser(bytes.NewReader(nil)), socket: sock}
	conn.Close()
	if n, err := conn.WriteBinaryFrom(iotest.ErrReader(errors.New("source accessed"))); n != 0 || !errors.Is(err, net.ErrClosed) {
		t.Fatalf("sent %d, error %v", n, err)
	}
}

func TestReadMessageToLiveDestination(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	dst, output := io.Pipe()
	defer dst.Close()
	defer output.Close()
	conn := HTTP2WebSocket{body: r}
	done := make(chan error, 1)
	go func() {
		kind, n, err := conn.ReadMessageTo(output)
		if err == nil && (kind != websocket.TextMessage || n != 5) {
			err = fmt.Errorf("kind %d count %d", kind, n)
		}
		done <- err
	}()
	if err := ws.WriteFrame(w, ws.NewFrame(ws.OpText, false, []byte("a\xc4"))); err != nil {
		t.Fatal(err)
	}
	var prefix [2]byte
	if _, err := io.ReadFull(dst, prefix[:]); err != nil || string(prefix[:]) != "a\xc4" {
		t.Fatalf("prefix %x, %v", prefix, err)
	}
	if err := ws.WriteFrame(w, ws.NewFrame(ws.OpContinuation, true, []byte("\x9fb!"))); err != nil {
		t.Fatal(err)
	}
	var tail [3]byte
	if _, err := io.ReadFull(dst, tail[:]); err != nil || string(tail[:]) != "\x9fb!" {
		t.Fatalf("tail %x, %v", tail, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type webSocketTestWriter func([]byte) (int, error)

func (f webSocketTestWriter) Write(p []byte) (int, error) { return f(p) }

func TestReadMessageToErrors(t *testing.T) {
	data := bytes.Repeat([]byte("abcdef"), 1<<15)
	frame, err := wsflate.CompressFrame(ws.NewBinaryFrame(data))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"limit", "writer", "short", "complete"} {
		t.Run(mode, func(t *testing.T) {
			var wire, dest bytes.Buffer
			if err := ws.WriteFrame(&wire, frame); err != nil {
				t.Fatal(err)
			}
			if err := ws.WriteFrame(&wire, ws.NewTextFrame([]byte("next"))); err != nil {
				t.Fatal(err)
			}
			conn := HTTP2WebSocket{body: io.NopCloser(&wire), compressed: true}
			attachWebSocketCloseSink(t, &conn)
			var dst io.Writer = &dest
			want := len(data)
			var wantErr error
			switch mode {
			case "limit":
				want = 32771
				conn.SetReadLimit(int64(want))
				wantErr = websocket.ErrReadLimit
			case "writer", "short":
				want = 3
				if mode == "writer" {
					wantErr = io.ErrUnexpectedEOF
				} else {
					wantErr = io.ErrShortWrite
				}
				dst = webSocketTestWriter(func(p []byte) (int, error) {
					dest.Write(p[:3])
					if mode == "writer" {
						return 3, wantErr
					}
					return 3, nil
				})
			}
			kind, n, err := conn.ReadMessageTo(dst)
			if kind != websocket.BinaryMessage || !errors.Is(err, wantErr) || n != int64(want) || !bytes.Equal(dest.Bytes(), data[:want]) {
				t.Fatalf("kind=%d wrote=%d err=%v", kind, n, err)
			}
			if err != nil {
				remaining := wire.Len()
				if _, _, again := conn.ReadMessage(); again != err || wire.Len() != remaining {
					t.Fatalf("terminal read: error=%v remaining=%d want=%d", again, wire.Len(), remaining)
				}
			} else if kind, next, err := conn.ReadMessage(); err != nil || kind != websocket.TextMessage || string(next) != "next" {
				t.Fatalf("next message kind=%d bytes=%q error=%v", kind, next, err)
			}
		})
	}
}

type webSocketTestReader func([]byte) (int, error)

func (f webSocketTestReader) Read(p []byte) (int, error) { return f(p) }

func TestReadMessageToConcurrentFailures(t *testing.T) {
	readFailure := errors.New("peer stream reset")
	writeFailure := errors.New("destination full")
	for _, tc := range []struct {
		name                 string
		sourceErr, writerErr error
		written              int
		want                 error
	}{
		{"read and write", readFailure, writeFailure, 2, writeFailure},
		{"accepted with failure", readFailure, writeFailure, 4, writeFailure},
		{"read and short write", readFailure, nil, 2, io.ErrShortWrite},
		{"invalid count and write", readFailure, writeFailure, 5, io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire bytes.Buffer
			if err := ws.WriteHeader(&wire, ws.Header{Fin: true, OpCode: ws.OpBinary, Length: 8}); err != nil {
				t.Fatal(err)
			}
			body := webSocketTestReader(func(p []byte) (int, error) { return copy(p, []byte("abcd")), tc.sourceErr })
			conn := HTTP2WebSocket{body: io.NopCloser(io.MultiReader(&wire, body))}
			dst := webSocketTestWriter(func(p []byte) (int, error) {
				if string(p) != "abcd" {
					t.Fatalf("payload %q", p)
				}
				return tc.written, tc.writerErr
			})
			kind, n, err := conn.ReadMessageTo(dst)
			wantN := tc.written
			if wantN > 4 {
				wantN = 0
			}
			if kind != websocket.BinaryMessage || n != int64(wantN) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO || !errors.Is(err, tc.sourceErr) || !errors.Is(err, tc.want) || (tc.writerErr != nil && !errors.Is(err, tc.writerErr)) {
				t.Fatalf("kind=%d n=%d err=%v", kind, n, err)
			}
		})
	}
}

func TestReadMessageToFinalTextAndWriterFailure(t *testing.T) {
	var wire bytes.Buffer
	if err := ws.WriteFrame(&wire, ws.NewTextFrame([]byte{'a', 0xc4})); err != nil {
		t.Fatal(err)
	}
	conn := HTTP2WebSocket{body: io.NopCloser(&wire)}
	attachWebSocketCloseSink(t, &conn)
	failure := errors.New("destination unavailable")
	dst := webSocketTestWriter(func([]byte) (int, error) { return 1, failure })
	kind, n, err := conn.ReadMessageTo(dst)
	if kind != websocket.TextMessage || n != 1 || !errors.Is(err, wsutil.ErrInvalidUTF8) || !errors.Is(err, failure) || errors.Is(err, io.EOF) {
		t.Fatalf("kind=%d n=%d err=%v", kind, n, err)
	}
}

func BenchmarkWriteBinaryFrom(b *testing.B) {
	payload := bytes.Repeat([]byte("stream"), 1<<20)
	wire, out := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, wire)
		done <- err
	}()
	defer func() {
		out.Close()
		if err := <-done; err != nil {
			b.Error(err)
		}
		wire.Close()
	}()
	conn := HTTP2WebSocket{writer: out}
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		n, err := conn.WriteBinaryFrom(bytes.NewReader(payload))
		if n != int64(len(payload)) || err != nil {
			b.Fatalf("sent %d, error %v", n, err)
		}
	}
}

type failingWebSocketConn struct {
	net.Conn
	err error
}

func (c failingWebSocketConn) Close() error {
	return errors.Join(c.Conn.Close(), c.err)
}

type failingWebSocketBody struct {
	io.ReadCloser
	err error
}

func (b failingWebSocketBody) Close() error {
	return errors.Join(b.ReadCloser.Close(), b.err)
}

func TestWebSocketConcurrentCloseResults(t *testing.T) {
	wire, writer := io.Pipe()
	defer wire.Close()
	body, feed := io.Pipe()
	defer feed.Close()
	socket, peer := net.Pipe()
	defer peer.Close()
	socketErr, bodyErr := errors.New("socket cleanup failed"), errors.New("response cleanup failed")
	s := &HTTP2WebSocket{writer: writer, socket: failingWebSocketConn{socket, socketErr}, body: failingWebSocketBody{body, bodyErr}}
	readDone := make(chan error, 1)
	go func() {
		_, n, err := s.ReadMessageTo(io.Discard)
		if n != 0 {
			err = fmt.Errorf("unexpected count %d: %w", n, err)
		}
		readDone <- err
	}()
	// Deliver just the first header byte so the reader waits for the length.
	if _, err := feed.Write([]byte{0x82}); err != nil {
		t.Fatal(err)
	}
	writeDone := make(chan error, 1)
	go func() { writeDone <- s.WriteMessage(websocket.BinaryMessage, []byte("pending")) }()
	if _, err := ws.ReadHeader(wire); err != nil {
		t.Fatal(err)
	}
	closeDone := make(chan error, 4)
	for i := 0; i < cap(closeDone); i++ {
		go func() { closeDone <- s.Close() }()
	}
	for i := 0; i < cap(closeDone); i++ {
		select {
		case err := <-closeDone:
			if !errors.Is(err, socketErr) || !errors.Is(err, bodyErr) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO {
				t.Errorf("close returned %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Close blocked")
		}
	}
	select {
	case err := <-readDone:
		if !errors.Is(err, net.ErrClosed) || !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("blocked reader returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("reader remained blocked after Close")
	}
	select {
	case err := <-writeDone:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("blocked writer returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("writer remained blocked after Close")
	}
}

// HTTP/2 response cleanup may await transport I/O on the dedicated socket.
type waitingRefusalBody struct {
	io.Reader
	socket net.Conn
	err    error
}

func (b waitingRefusalBody) Close() error {
	var buf [1]byte
	_, _ = b.socket.Read(buf[:])
	return b.err
}

func TestWebSocketRefusalClose(t *testing.T) {
	socket, peer := net.Pipe()
	defer peer.Close()
	socketErr, bodyErr := errors.New("close socket"), errors.New("close refusal body")
	body := &webSocketRefusalBody{ReadCloser: waitingRefusalBody{strings.NewReader("denied"), socket, bodyErr}, socket: failingWebSocketConn{socket, socketErr}}
	done := make(chan error, 4)
	for i := 0; i < cap(done); i++ {
		go func() { done <- body.Close() }()
	}
	var first error
	for i := 0; i < cap(done); i++ {
		select {
		case err := <-done:
			if !errors.Is(err, socketErr) || !errors.Is(err, bodyErr) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO {
				t.Fatalf("lost cleanup causes: %v", err)
			}
			if i == 0 {
				first = err
			} else if err != first {
				t.Fatal("concurrent closes returned different results")
			}
		case <-time.After(time.Second):
			t.Fatal("response cleanup waiting on open socket")
		}
	}
}

func TestWebSocketRefusalReadWhileClosing(t *testing.T) {
	for _, terminal := range []error{io.EOF, io.ErrClosedPipe} {
		t.Run(terminal.Error(), func(t *testing.T) {
			socket, peer := net.Pipe()
			defer peer.Close()
			started := make(chan struct{})
			body := &webSocketRefusalBody{
				socket: socket,
				ReadCloser: io.NopCloser(webSocketTestReader(func(p []byte) (int, error) {
					close(started)
					var b [1]byte
					_, _ = socket.Read(b[:])
					return copy(p, "prefix"), terminal
				})),
			}
			defer body.Close()
			done := make(chan error, 1)
			var accepted []byte
			go func() {
				p := make([]byte, 16)
				n, err := body.Read(p)
				accepted = p[:n]
				done <- err
			}()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("refusal read did not start")
			}
			if err := body.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if string(accepted) != "prefix" || !errors.Is(err, net.ErrClosed) || errors.Is(err, ErrIncomplete) ||
					rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO ||
					(terminal != io.EOF && !errors.Is(err, terminal)) {
					t.Fatalf("read prefix=%q, error=%v", accepted, err)
				}
			case <-time.After(time.Second):
				t.Fatal("refusal read did not finish after Close")
			}
			if n, err := body.Read(make([]byte, 1)); n != 0 || !errors.Is(err, net.ErrClosed) {
				t.Fatalf("read after close: n=%d error=%v", n, err)
			}
		})
	}
}

func TestWebSocketRefusalReadTimeoutCategory(t *testing.T) {
	socket, peer := net.Pipe()
	defer peer.Close()
	body := &webSocketRefusalBody{socket: socket, ReadCloser: io.NopCloser(socket), readTimeout: 25 * time.Millisecond}
	defer body.Close()
	n, err := body.Read(make([]byte, 1))
	var timeout net.Error
	if n != 0 || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeTimeout || !errors.Is(err, ErrIncomplete) ||
		!errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("refusal timeout: n=%d error=%v", n, err)
	}
}

func TestWebSocketHostOffer(t *testing.T) {
	for _, header := range []http.Header{
		{"Host": nil}, {"host": {""}}, {"HOST": {"one", "two"}}, {"Host": {"one"}, "hOSt": {"two"}},
	} {
		if _, err := prepareWebSocketOffer(WebSocketOptions{Header: header}); rawerrors.GetErrorType(err) != rawerrors.ErrorTypeValidation {
			t.Fatalf("header %v returned %v", header, err)
		}
	}
	input := http.Header{"hOsT": {"virtual.example"}, "sec-websocket-protocol": {"chat"}}
	opts, err := prepareWebSocketOffer(WebSocketOptions{Header: input})
	if err != nil || len(opts.Header) != 1 || opts.Header.Get("Host") != "virtual.example" || len(opts.Subprotocols) != 1 || opts.Subprotocols[0] != "chat" {
		t.Fatalf("offer %+v, %v", opts, err)
	}
	if len(input) != 2 || input["hOsT"][0] != "virtual.example" || input["sec-websocket-protocol"][0] != "chat" {
		t.Fatalf("caller header modified: %v", input)
	}
}

func TestWebSocketHandshakeFieldValidation(t *testing.T) {
	for _, name := range []string{"Connection", "uPgRaDe", "Sec-WebSocket-Key", "sec-websocket-ACCEPT", "SEC-WEBSOCKET-VERSION", "Sec-WebSocket-Extensions", ":protocol", ":authority", "invalid name"} {
		t.Run(name, func(t *testing.T) {
			_, err := prepareWebSocketOffer(WebSocketOptions{Header: http.Header{name: {"test"}}})
			if rawerrors.GetErrorType(err) != rawerrors.ErrorTypeValidation {
				t.Fatalf("expected validation error, got %v", err)
			}
		})
	}
	_, err := prepareWebSocketOffer(WebSocketOptions{Header: http.Header{"X-Note": {"valid", "bad\x00value"}}})
	if rawerrors.GetErrorType(err) != rawerrors.ErrorTypeValidation {
		t.Fatalf("invalid value returned %v", err)
	}
}

func TestWebSocketInvalidOfferBeforeDial(t *testing.T) {
	// Validation must finish before either dial path needs the transport.
	client := new(Client)
	opts := WebSocketOptions{Header: http.Header{"uPgRaDe": {"websocket"}}}
	_, resp, err := client.DialWebSocket(context.Background(), "ws://localhost/", opts)
	if resp != nil || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeValidation {
		t.Fatalf("Upgrade: response %v error %v", resp, err)
	}
	_, resp, err = client.DialHTTP2WebSocket(context.Background(), "wss://localhost/", opts)
	if resp != nil || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeValidation {
		t.Fatalf("extended CONNECT: response %v error %v", resp, err)
	}
}

func TestWebSocketCloseReleasesQueuedWriters(t *testing.T) {
	for _, graceful := range []bool{false, true} {
		t.Run(fmt.Sprintf("closeFrame=%v", graceful), func(t *testing.T) {
			wire, out := io.Pipe()
			defer wire.Close()
			sock, peer := net.Pipe()
			defer peer.Close()
			uploaded := make(chan error, 1)
			conn := HTTP2WebSocket{writer: out, socket: sock, body: http.NoBody, uploadDone: uploaded}
			defer conn.Close()
			want := net.ErrClosed
			if graceful {
				want = websocket.ErrCloseSent
			}
			started, release := make(chan struct{}), make(chan struct{})
			active := make(chan error, 1)
			go func() {
				_, err := conn.WriteBinaryFrom(webSocketTestReader(func([]byte) (int, error) {
					close(started)
					<-release
					return 0, io.EOF
				}))
				active <- err
			}()
			<-started
			defer func() {
				close(release)
				if err := <-active; !errors.Is(err, want) {
					t.Errorf("active upload: %v", err)
				}
			}()
			queued := make(chan error, 2)
			go func() { queued <- conn.WriteMessage(websocket.TextMessage, []byte("queued")) }()
			go func() {
				_, err := conn.WriteBinaryFrom(iotest.ErrReader(errors.New("queued source accessed")))
				queued <- err
			}()
			if graceful {
				go func() {
					f, err := ws.ReadFrame(wire)
					if err == nil && (f.Header.OpCode != ws.OpClose || !f.Header.Masked) {
						err = fmt.Errorf("unexpected frame: %+v", f.Header)
					}
					uploaded <- err
				}()
				if err := conn.WriteMessage(websocket.CloseMessage, nil); err != nil {
					t.Fatal(err)
				}
			} else if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				select {
				case err := <-queued:
					if !errors.Is(err, want) {
						t.Fatalf("queued writer: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("queued writer still waiting on unrelated application reader after shutdown")
				}
			}
		})
	}
}

func TestWebSocketControlDuringCloseFlush(t *testing.T) {
	wire, out := io.Pipe()
	defer wire.Close()
	uploaded := make(chan error, 1)
	conn := HTTP2WebSocket{writer: out, uploadDone: uploaded}
	closeResult := make(chan error, 1)
	go func() { closeResult <- conn.WriteMessage(websocket.CloseMessage, nil) }()
	flushErr := errors.New("transport flush failed")
	defer func() {
		uploaded <- flushErr
		if err := <-closeResult; !errors.Is(err, flushErr) {
			t.Errorf("close write returned %v", err)
		}
	}()
	frame, err := ws.ReadFrame(wire)
	if err != nil || frame.Header.OpCode != ws.OpClose {
		t.Fatalf("close frame: %v %v", frame.Header, err)
	}
	var b [1]byte
	if n, err := wire.Read(b[:]); n != 0 || err != io.EOF {
		t.Fatalf("request pipe: %d %v", n, err)
	}
	done := make(chan error, 1)
	go func() { done <- conn.WriteMessage(websocket.PongMessage, nil) }()
	select {
	case err := <-done:
		if !errors.Is(err, websocket.ErrCloseSent) {
			t.Errorf("pong: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("pong blocked on transport completion after close frame")
	}
}

func BenchmarkWebSocketExtensionRejection(b *testing.B) {
	header := make(http.Header)
	header.Set("Sec-WebSocket-Extensions", "permessage-deflate"+strings.Repeat(";x", 8192))
	opts := WebSocketOptions{EnableCompression: true}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := validateWebSocketSelection(header, opts); !errors.Is(err, websocket.ErrBadHandshake) {
			b.Fatal(err)
		}
	}
}

func TestWebSocketOpeningHeaderLimit(t *testing.T) {
	for _, line := range []string{"HTTP/1.1 101 Switching Protocols", "HTTP/1.1 403 Forbidden"} {
		head := line + "\r\nContent-Length: 3\r\nX-Test: abc\r\n\r\n"
		body := "a\x00b"
		for _, limit := range []int{len(head) - 1, len(head)} {
			c := &webSocketOpeningConn{reader: bufio.NewReader(strings.NewReader(head + body)), limit: limit}
			got, err := io.ReadAll(c)
			if limit < len(head) {
				if rawerrors.GetErrorType(err) != "protocol" {
					t.Errorf("%s accepted or misclassified oversized head: %v", line, err)
				}
			} else if strings.Contains(line, "403") {
				if err != nil || c.response == nil || string(got) != line+"\r\nContent-Length: 0\r\n\r\n" {
					t.Fatalf("detached refusal header %q, error %v", got, err)
				}
				got, err := io.ReadAll(c.response.Body)
				c.response.Body.Close()
				if err != nil || string(got) != body {
					t.Errorf("refusal body %q, error %v", got, err)
				}
			} else if err != nil || string(got) != head+body {
				t.Errorf("opening bytes %q, error %v", got, err)
			}
		}
	}
}

func TestFragmentedMessageWithTruncatedControl(t *testing.T) {
	for _, opcode := range []ws.OpCode{ws.OpPing, ws.OpPong, ws.OpClose} {
		t.Run(fmt.Sprint(opcode), func(t *testing.T) {
			// A non-final binary frame followed by a control header with no payload.
			wire := []byte{0x02, 1, 'a', 0x80 | byte(opcode), 2}
			session := HTTP2WebSocket{body: io.NopCloser(bytes.NewReader(wire))}
			var dst bytes.Buffer
			kind, n, err := session.ReadMessageTo(&dst)
			if kind != websocket.BinaryMessage || n != 1 || dst.String() != "a" ||
				!websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
				t.Fatalf("kind %d, wrote %d (%q), error %v", kind, n, dst.Bytes(), err)
			}
			if _, _, again := session.ReadMessage(); again != err {
				t.Fatalf("terminal error changed to %v", again)
			}
		})
	}
}

func TestBufferedWebSocketReceiveCancellation(t *testing.T) {
	socket, peer := net.Pipe()
	defer peer.Close()
	input, output := io.Pipe()
	defer input.Close()
	defer output.Close()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cause := errors.New("receive withdrawn")
	data := []byte{0, 255, 10}
	var frame bytes.Buffer
	if err := ws.WriteFrame(&frame, ws.NewFrame(ws.OpBinary, false, data)); err != nil {
		t.Fatal(err)
	}
	session := &HTTP2WebSocket{writer: output, socket: socket, body: io.NopCloser(io.MultiReader(
		&frame, webSocketTestReader(func([]byte) (int, error) {
			cancel(cause)
			return 0, io.ErrClosedPipe
		}),
	))}
	defer session.Close()
	stopped, stop := context.WithCancel(context.Background())
	stop()
	if kind, payload, err := session.ReadMessageContext(stopped); kind != 0 || payload != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled read kind=%d, payload=%q, error=%v", kind, payload, err)
	}
	kind, payload, err := session.ReadMessageContext(ctx)
	if kind != websocket.BinaryMessage || !bytes.Equal(data, payload) || !errors.Is(err, context.Canceled) ||
		!errors.Is(err, cause) || !errors.Is(err, io.ErrClosedPipe) || !session.closed.Load() {
		t.Fatalf("kind=%d, payload=%q, closed=%t, error=%v", kind, payload, session.closed.Load(), err)
	}
	if kind, payload, again := session.ReadMessage(); kind != 0 || payload != nil || again != err {
		t.Fatalf("repeated read kind=%d, payload=%q, error=%v", kind, payload, again)
	}
}

func TestReadMessageToInvalidTextWithStreamFailure(t *testing.T) {
	var wire bytes.Buffer
	if err := ws.WriteHeader(&wire, ws.Header{Fin: true, OpCode: ws.OpText, Length: 6}); err != nil {
		t.Fatal(err)
	}
	reset := errors.New("stream reset")
	body := webSocketTestReader(func(p []byte) (int, error) {
		return copy(p, []byte{'a', 'b', 0xff}), reset
	})
	conn := HTTP2WebSocket{body: io.NopCloser(io.MultiReader(&wire, body))}
	attachWebSocketCloseSink(t, &conn)
	var dst bytes.Buffer
	kind, n, err := conn.ReadMessageTo(&dst)
	if kind != websocket.TextMessage || n != 2 || dst.String() != "ab" ||
		!errors.Is(err, wsutil.ErrInvalidUTF8) || !errors.Is(err, reset) {
		t.Fatalf("kind %d, wrote %d (%q), error %v", kind, n, dst.Bytes(), err)
	}
}

func TestInvalidWebSocketTextBlockedCloseReply(t *testing.T) {
	var wire bytes.Buffer
	if err := ws.WriteFrame(&wire, ws.NewTextFrame([]byte{'a', 0xff})); err != nil {
		t.Fatal(err)
	}
	socket, peer := net.Pipe()
	defer peer.Close()
	input, output := io.Pipe()
	defer input.Close()
	session := &HTTP2WebSocket{body: io.NopCloser(&wire), socket: socket, writer: output}
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	kind, data, err := session.ReadMessageContext(ctx)
	if kind != websocket.TextMessage || string(data) != "a" || !session.closed.Load() ||
		!errors.Is(err, wsutil.ErrInvalidUTF8) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("kind=%d, data=%q, closed=%t, error=%v", kind, data, session.closed.Load(), err)
	}
}

func TestWebSocketPayloadWithTransportError(t *testing.T) {
	payload := bytes.Repeat([]byte("abcd"), 16<<10)
	reset := errors.New("connection reset")
	for _, tc := range []struct {
		name    string
		final   bool
		missing int
		failure error
	}{
		{"complete then EOF", true, 0, io.EOF},
		{"complete then reset", true, 0, reset},
		{"missing continuation EOF", false, 0, io.EOF},
		{"missing continuation reset", false, 0, reset},
		{"short final EOF", true, 1, io.EOF},
		{"short final reset", true, 1, reset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock, peer := net.Pipe()
			defer sock.Close()
			defer peer.Close()
			peer.SetDeadline(time.Now().Add(3 * time.Second))
			done := make(chan error, 1)
			go func() {
				_, err := ws.Upgrade(peer)
				if err == nil {
					err = ws.WriteHeader(peer, ws.Header{Fin: tc.final, OpCode: ws.OpBinary, Length: int64(len(payload) + tc.missing)})
				}
				if err == nil {
					_, err = peer.Write(payload)
				}
				peer.Close()
				done <- err
			}()
			reader := webSocketTestReader(func(p []byte) (int, error) {
				n, err := sock.Read(p)
				if n == len(payload) {
					return n, tc.failure
				}
				return n, err
			})
			dialer := websocket.Dialer{NetDialContext: func(context.Context, string, string) (net.Conn, error) {
				return &webSocketOpeningConn{Conn: sock, reader: bufio.NewReader(reader), limit: 4096}, nil
			}}
			conn, _, err := dialer.Dial("ws://example.test/", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			kind, r, err := conn.NextReader()
			if err != nil || kind != websocket.BinaryMessage {
				t.Fatalf("message %d: %v", kind, err)
			}
			got := make([]byte, len(payload))
			n, err := r.Read(got)
			if n != len(payload) || !bytes.Equal(got, payload) {
				t.Fatalf("payload length %d, error %v", n, err)
			}
			if err == nil {
				_, err = r.Read(got)
			}
			if tc.final && tc.missing == 0 {
				if err != io.EOF {
					t.Fatalf("complete message: %v", err)
				}
				_, _, err = conn.NextReader()
			}
			if tc.failure != io.EOF {
				if !errors.Is(err, tc.failure) {
					t.Fatalf("lost transport error: %v", err)
				}
			} else if !websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
				t.Fatalf("interrupted message: %v", err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWebSocketWriterSliceBoundary(t *testing.T) {
	const payload = "0123456789"
	for _, limit := range []int64{0, 3} {
		want := payload
		if limit > 0 {
			want = payload[:limit]
		}
		dst := webSocketTestWriter(func(p []byte) (int, error) {
			if cap(p) != len(p) || string(p) != want {
				t.Errorf("writer received len=%d cap=%d bytes=%q", len(p), cap(p), p)
			}
			return len(p), nil
		})
		n, err := copyWebSocketPayload(context.Background(), dst, strings.NewReader(payload), ws.OpText, limit)
		if n != int64(len(want)) || (limit == 0 && err != nil) || (limit > 0 && !errors.Is(err, websocket.ErrReadLimit)) {
			t.Fatalf("count=%d err=%v", n, err)
		}
	}
}

func TestWebSocketDecodedReadBudget(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), 96<<10)
	for _, opcode := range []ws.OpCode{ws.OpText, ws.OpBinary} {
		for _, limit := range []int64{1, 32767, 32768, 32769, int64(len(payload)), 1<<63 - 1} {
			t.Run(fmt.Sprintf("%v/%d", opcode, limit), func(t *testing.T) {
				src := bytes.NewReader(payload)
				var dst bytes.Buffer
				n, err := copyWebSocketPayload(context.Background(), &dst, src, opcode, limit)
				want := min(limit, int64(len(payload)))
				consumed := int64(len(payload) - src.Len())
				var wantErr error
				wantConsumed := want
				if want < int64(len(payload)) {
					wantErr = websocket.ErrReadLimit
					wantConsumed++
				}
				if n != want || !bytes.Equal(dst.Bytes(), payload[:want]) || !errors.Is(err, wantErr) || consumed != wantConsumed {
					t.Fatalf("written=%d consumed=%d err=%v", n, consumed, err)
				}
			})
		}
	}
}

func BenchmarkWebSocketMessageCopy(b *testing.B) {
	for _, size := range []int{16, 32769, 1 << 20} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			data := make([]byte, size)
			reader := new(bytes.Reader)
			b.ReportAllocs()
			b.SetBytes(int64(size))
			for b.Loop() {
				reader.Reset(data)
				if n, err := copyWebSocketPayload(context.Background(), io.Discard, reader, ws.OpBinary, 0); err != nil || n != int64(size) {
					b.Fatalf("n=%d err=%v", n, err)
				}
			}
		})
	}
}

func TestWebSocketCopyDuringDestinationWrite(t *testing.T) {
	outer := bytes.Repeat([]byte{0x61}, 32<<10)
	inner := bytes.Repeat([]byte{0xe1}, len(outer))
	writer := webSocketTestWriter(func(p []byte) (int, error) {
		var next bytes.Buffer
		if _, err := copyWebSocketPayload(context.Background(), &next, bytes.NewReader(inner), ws.OpBinary, 0); err != nil {
			return 0, err
		}
		if !bytes.Equal(p, outer) || !bytes.Equal(next.Bytes(), inner) {
			return 0, errors.New("message bytes changed during write")
		}
		return len(p), nil
	})
	if n, err := copyWebSocketPayload(context.Background(), writer, bytes.NewReader(outer), ws.OpBinary, 0); err != nil || n != int64(len(outer)) {
		t.Fatalf("accepted=%d err=%v", n, err)
	}
}

func TestWriteBinaryFromSimultaneousFailures(t *testing.T) {
	wire, output := io.Pipe()
	socket, peer := net.Pipe()
	defer peer.Close()
	sourceErr := errors.New("source failed with final bytes")
	writeErr := errors.New("peer stopped reading")
	closeErr := errors.New("socket cleanup failed")
	wire.CloseWithError(writeErr)
	conn := HTTP2WebSocket{writer: output, socket: failingWebSocketConn{socket, closeErr}, body: http.NoBody}
	defer conn.Close()
	src := webSocketTestReader(func(p []byte) (int, error) {
		return copy(p, "partial"), sourceErr
	})
	n, err := conn.WriteBinaryFrom(src)
	if n != 0 || !errors.Is(err, sourceErr) || !errors.Is(err, writeErr) || !errors.Is(err, closeErr) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO {
		t.Fatalf("sent %d, error %v", n, err)
	}
}

// Keep the parent cancellation notification separate from the callback so
// the test can observe cancellation before its asynchronous work runs.
type delayedWebSocketCancel struct {
	context.Context
	canceled <-chan struct{}
	release  <-chan struct{}
}

func (c delayedWebSocketCancel) Done() <-chan struct{} { return c.canceled }

func (c delayedWebSocketCancel) AfterFunc(run func()) func() bool {
	return context.AfterFunc(c.Context, func() {
		<-c.release
		run()
	})
}

func TestWebSocketCancelAfterFinalPayload(t *testing.T) {
	for _, protocol := range []string{"http/1.1", "http/2"} {
		t.Run(protocol, func(t *testing.T) {
			data := []byte{'a', 0, 'b'}
			socket, peer := net.Pipe()
			defer socket.Close()
			defer peer.Close()
			closeFailure := errors.New("WebSocket cleanup failed")
			var read func(context.Context, io.Writer) (int, int64, error)
			if protocol == "http/1.1" {
				done := make(chan error, 1)
				go func() {
					_, err := ws.Upgrade(peer)
					if err == nil {
						err = ws.WriteFrame(peer, ws.NewBinaryFrame(data))
					}
					done <- err
				}()
				dialer := websocket.Dialer{NetDialContext: func(context.Context, string, string) (net.Conn, error) {
					return failingWebSocketConn{socket, closeFailure}, nil
				}}
				conn, _, err := dialer.Dial("ws://example.test/", nil)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				read = func(ctx context.Context, dst io.Writer) (int, int64, error) {
					kind, n, err := ReadWebSocketMessageToContext(ctx, conn, dst, 0)
					if peerErr := <-done; peerErr != nil {
						t.Errorf("peer could not send the message: %v", peerErr)
					}
					return kind, n, err
				}
			} else {
				var wire bytes.Buffer
				if err := ws.WriteFrame(&wire, ws.NewBinaryFrame(data)); err != nil {
					t.Fatal(err)
				}
				input, output := io.Pipe()
				defer input.Close()
				conn := HTTP2WebSocket{body: failingWebSocketBody{io.NopCloser(&wire), closeFailure}, writer: output, socket: socket}
				defer conn.Close()
				read = conn.ReadMessageToContext
			}

			parent, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			canceled, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			ctx := delayedWebSocketCancel{Context: parent, canceled: canceled, release: release}
			cause := errors.New("receiver stopped after the last byte")
			var received bytes.Buffer
			dst := webSocketTestWriter(func(p []byte) (int, error) {
				n, err := received.Write(p)
				if received.Len() == len(data) {
					cancel(cause)
					close(canceled)
				}
				return n, err
			})
			kind, n, err := read(ctx, dst)
			if kind != websocket.BinaryMessage || n != int64(len(data)) || !bytes.Equal(received.Bytes(), data) ||
				!errors.Is(err, cause) || !errors.Is(err, context.Canceled) || !errors.Is(err, closeFailure) {
				t.Fatalf("kind=%d, bytes=%d, payload=%q, error=%v", kind, n, received.Bytes(), err)
			}
		})
	}
}

func TestHTTP2WebSocketCancelInDestination(t *testing.T) {
	var wire bytes.Buffer
	data := bytes.Repeat([]byte{0, 255}, 64<<10)
	if err := ws.WriteFrame(&wire, ws.NewBinaryFrame(data)); err != nil {
		t.Fatal(err)
	}
	socket, peer := net.Pipe()
	defer peer.Close()
	input, output := io.Pipe()
	defer input.Close()
	conn := HTTP2WebSocket{body: io.NopCloser(&wire), writer: output, socket: socket}
	defer conn.Close()
	ctx, cancel := context.WithCancelCause(context.Background())
	cause := errors.New("consumer received sufficient data")
	defer cancel(nil)
	var accepted bytes.Buffer
	calls := 0
	dst := webSocketTestWriter(func(p []byte) (int, error) {
		calls++
		cancel(cause)
		return accepted.Write(p)
	})
	kind, n, err := conn.ReadMessageToContext(ctx, dst)
	if calls != 1 || n != int64(accepted.Len()) || n <= 0 || n >= int64(len(data)) || !bytes.Equal(accepted.Bytes(), data[:n]) ||
		kind != websocket.BinaryMessage || !errors.Is(err, cause) || !errors.Is(err, context.Canceled) {
		t.Fatalf("writer calls %d, count %d, kind %d, error %v", calls, n, kind, err)
	}
}

func TestWebSocketCanceledSourceReturnsBufferedBytes(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	sourceErr := errors.New("source interrupted")
	reason := errors.New("consumer stopped")
	src := webSocketTestReader(func(p []byte) (int, error) {
		cancel(reason)
		return copy(p, "final"), sourceErr
	})
	var dst bytes.Buffer
	n, err := copyWebSocketPayload(ctx, &dst, src, ws.OpBinary, 0)
	if n != 0 || dst.Len() != 0 || !errors.Is(err, reason) || !errors.Is(err, sourceErr) || !errors.Is(err, context.Canceled) {
		t.Fatalf("accepted %d bytes (%q), error %v", n, dst.Bytes(), err)
	}
}

func TestWriteBinaryFromCanceledSource(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sourceErr error
	}{
		{"final", io.EOF}, {"more", nil}, {"failed", errors.New("source failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket, peer := net.Pipe()
			defer peer.Close()
			input, output := io.Pipe()
			defer input.Close()
			s := &HTTP2WebSocket{socket: socket, writer: output, body: http.NoBody}
			defer s.Close()
			wire := make(chan []byte, 1)
			go func() {
				b, _ := io.ReadAll(input)
				wire <- b
			}()
			reason := errors.New("upload withdrawn")
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			reads := 0
			src := webSocketTestReader(func(p []byte) (int, error) {
				reads++
				if reads == 1 {
					return copy(p, "accepted"), nil
				}
				cancel(reason)
				return copy(p, "withdrawn"), tc.sourceErr
			})
			n, err := s.WriteBinaryFromContext(ctx, src)
			if reads != 2 || n != 8 || !errors.Is(err, context.Canceled) || !errors.Is(err, reason) ||
				(tc.sourceErr != nil && tc.sourceErr != io.EOF && !errors.Is(err, tc.sourceErr)) {
				t.Errorf("reads %d, sent %d, error %v", reads, n, err)
			}
			var received []byte
			select {
			case received = <-wire:
			case <-time.After(2 * time.Second):
				t.Fatal("canceled upload kept the frame writer open")
			}
			reader := bytes.NewReader(received)
			frame, err := ws.ReadFrame(reader)
			if err != nil {
				t.Fatal(err)
			}
			ws.Cipher(frame.Payload, frame.Header.Mask, 0)
			if frame.Header.OpCode != ws.OpBinary || frame.Header.Fin || !frame.Header.Masked || string(frame.Payload) != "accepted" || reader.Len() != 0 {
				t.Fatalf("unexpected wire: header %+v payload %q additional bytes %d", frame.Header, frame.Payload, reader.Len())
			}
		})
	}
}

func TestHTTP2WebSocketReadLimitWithBlockedClose(t *testing.T) {
	for _, drain := range []bool{false, true} {
		t.Run(fmt.Sprintf("read close frame=%t", drain), func(t *testing.T) {
			var wire bytes.Buffer
			for _, frame := range []ws.Frame{
				ws.NewFrame(ws.OpBinary, false, []byte{0, 255}),
				ws.NewFrame(ws.OpContinuation, true, []byte{1, 2, 3}),
			} {
				if err := ws.WriteFrame(&wire, frame); err != nil {
					t.Fatal(err)
				}
			}
			socket, peer := net.Pipe()
			defer peer.Close()
			input, output := io.Pipe()
			defer input.Close()
			s := &HTTP2WebSocket{socket: socket, writer: output, body: io.NopCloser(&wire), readLimit: 4}
			defer s.Close()
			if drain {
				go io.Copy(io.Discard, input)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
			defer cancel()
			var dest bytes.Buffer
			kind, n, err := s.ReadMessageToContext(ctx, &dest)
			if kind != websocket.BinaryMessage || n != 2 || dest.String() != "\x00\xff" ||
				!errors.Is(err, websocket.ErrReadLimit) || !errors.Is(err, context.DeadlineExceeded) || !s.closed.Load() {
				t.Fatalf("kind=%d bytes=%x count=%d closed=%t error=%v", kind, dest.Bytes(), n, s.closed.Load(), err)
			}
			if _, _, again := s.ReadMessage(); again != err {
				t.Fatalf("terminal error changed: %v", again)
			}
		})
	}
}
