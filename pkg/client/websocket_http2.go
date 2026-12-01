package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/timing"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsflate"
	"github.com/gobwas/ws/wsutil"
	"github.com/gorilla/websocket"
	"golang.org/x/net/http2"
)

// HTTP2WebSocket carries messages on a dedicated RFC 8441 stream.
// One reader can run concurrently with writes. Close interrupts pending I/O.
type HTTP2WebSocket struct {
	body           io.ReadCloser
	writer         *io.PipeWriter
	socket         net.Conn
	messageMu      sync.Mutex
	writingMessage bool
	messageWait    *sync.Cond // uses messageMu; allocated on contention
	writeMu        sync.Mutex // serializes individual data and control frames
	once           sync.Once
	closeErr       error // published by once
	closed         atomic.Bool
	protocol       string
	compressed     bool
	readLimit      int64
	readErr        error // terminal result, owned by the single reader
	closeSent      atomic.Bool
	pongTimeout    time.Duration
	uploadDone     <-chan error
	done           chan struct{}
}

func (s *HTTP2WebSocket) Subprotocol() string { return s.protocol }

// SetReadDeadline sets the absolute network read deadline on this session's
// dedicated HTTP/2 connection. A zero time clears it. Expiry ends the session.
func (s *HTTP2WebSocket) SetReadDeadline(t time.Time) error {
	return s.socket.SetReadDeadline(t)
}

// SetReadLimit bounds both the encoded data payload and the decoded message
// size in bytes. Nonpositive limits disable the bound. Call between reads.
func (s *HTTP2WebSocket) SetReadLimit(n int64) { s.readLimit = n }

// ReadMessage returns one decoded message. On failure it returns the message
// type when known and any payload captured before the error.
func (s *HTTP2WebSocket) ReadMessage() (int, []byte, error) {
	return s.ReadMessageContext(context.Background())
}

// ReadMessageContext buffers one decoded message. Cancellation during a
// read closes the session and returns the captured prefix and cause.
func (s *HTTP2WebSocket) ReadMessageContext(ctx context.Context) (int, []byte, error) {
	var data bytes.Buffer
	kind, _, err := s.ReadMessageToContext(ctx, &data)
	if err == nil && data.Len() == 0 {
		return kind, []byte{}, nil
	}
	return kind, data.Bytes(), err
}

// ReadMessageTo writes one decoded message to dst and counts accepted bytes.
// A read or destination failure is terminal for the read side.
func (s *HTTP2WebSocket) ReadMessageTo(dst io.Writer) (int, int64, error) {
	return s.ReadMessageToContext(context.Background(), dst)
}

// ReadMessageToContext streams one message to dst. Cancellation during the
// read closes the dedicated session and preserves the accepted byte count.
// The caller must arrange to unblock a destination stalled inside Write.
func (s *HTTP2WebSocket) ReadMessageToContext(ctx context.Context, dst io.Writer) (kind int, n int64, err error) {
	if s.readErr != nil {
		return 0, 0, s.readErr
	}
	if dst == nil {
		return 0, 0, rawerrors.NewValidationError("nil WebSocket message writer")
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, rawerrors.WithContextCause(ctx, err)
	}
	n, err = webSocketIOContext(ctx, s.Close, func() (int64, error) {
		var count int64
		var readErr error
		kind, count, readErr = s.readMessageTo(ctx, dst)
		return count, readErr
	})
	if errors.Is(err, errWebSocketInvalidText) {
		err = joinPayloadErrors(err, s.closeReadFailure(ctx, websocket.CloseInvalidFramePayloadData))
	} else if errors.Is(err, errWebSocketInvalidFrame) {
		err = joinPayloadErrors(err, s.closeReadFailure(ctx, websocket.CloseProtocolError))
	} else if errors.Is(err, errWebSocketReceiveLimit) {
		if err == errWebSocketReceiveLimit {
			err = websocket.ErrReadLimit
		}
		err = joinPayloadErrors(err, s.closeReadFailure(ctx, websocket.CloseMessageTooBig))
	}
	s.readErr = err
	return kind, n, err
}

var errWebSocketReceiveLimit = fmt.Errorf("WebSocket message size: %w", websocket.ErrReadLimit)
var errWebSocketInvalidText = fmt.Errorf("invalid WebSocket text: %w", wsutil.ErrInvalidUTF8)
var errWebSocketInvalidFrame = errors.New("WebSocket framing violation")

func (s *HTTP2WebSocket) closeReadFailure(ctx context.Context, code int) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var err error
	if !s.closed.Load() {
		err = s.WriteMessageContext(ctx, websocket.CloseMessage, websocket.FormatCloseMessage(code, ""))
		if errors.Is(err, websocket.ErrCloseSent) {
			err = nil
		}
	}
	return s.closeWithError(err)
}

func (s *HTTP2WebSocket) closeWithError(err error) error {
	closeErr := s.Close()
	if errors.Is(err, closeErr) {
		return err
	}
	return joinPayloadErrors(err, closeErr)
}

func webSocketReadError(err error) error {
	if err == nil {
		return nil
	}
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return &websocket.CloseError{Code: websocket.CloseAbnormalClosure, Text: "unexpected EOF"}
	}
	if errors.Is(err, ws.ErrProtocolInvalidUTF8) {
		return rawerrors.NewProtocolError("invalid WebSocket close reason", errors.Join(errWebSocketInvalidText, err))
	}
	var protocol ws.ProtocolError
	if errors.As(err, &protocol) || errors.Is(err, ws.ErrHeaderLengthMSB) || errors.Is(err, ws.ErrHeaderLengthUnexpected) {
		return rawerrors.NewProtocolError("invalid WebSocket frame", errors.Join(errWebSocketInvalidFrame, err))
	}
	return err
}

// Annotate only errors from the network body. An application writer can fail
// independently while another goroutine is closing the session.
type webSocketBodyReader struct{ session *HTTP2WebSocket }

func (r webSocketBodyReader) Read(p []byte) (int, error) {
	n, err := r.session.body.Read(p)
	if err != nil && r.session.closed.Load() && !errors.Is(err, net.ErrClosed) {
		err = errors.Join(net.ErrClosed, err)
	}
	return n, err
}

func (s *HTTP2WebSocket) readMessageTo(ctx context.Context, dst io.Writer) (int, int64, error) {
	handleControl := func(h ws.Header, r io.Reader) error { return s.handleControl(ctx, h, r) }
	reader := wsutil.Reader{Source: webSocketBodyReader{s}, State: ws.StateClientSide, OnIntermediate: handleControl}
	remaining := s.readLimit
	checkSize := func(h ws.Header, _ io.Reader) error {
		if h.Length > remaining {
			return errWebSocketReceiveLimit
		}
		remaining -= h.Length
		return nil
	}
	if s.readLimit > 0 {
		reader.OnContinuation = checkSize
	}
	var ext deflateState
	if s.compressed {
		reader.State |= ws.StateExtended
		reader.Extensions = []wsutil.RecvExtension{&ext}
	}
	for {
		if err := ctx.Err(); err != nil {
			return 0, 0, rawerrors.WithContextCause(ctx, err)
		}
		header, err := reader.NextFrame()
		if err != nil {
			return 0, 0, webSocketReadError(err)
		}
		if header.OpCode.IsControl() {
			if err := handleControl(header, &reader); err != nil {
				return 0, 0, webSocketReadError(err)
			}
			continue
		}
		if s.readLimit > 0 {
			if err := checkSize(header, nil); err != nil {
				return 0, 0, webSocketReadError(err)
			}
		}
		if ext.IsCompressed() {
			encoded := &messageBoundaryReader{source: &reader}
			inflater := wsflate.NewReader(encoded, wsflate.DefaultHelper.Decompressor)
			defer inflater.Close()
			n, err := copyWebSocketPayload(ctx, dst, inflater, header.OpCode, s.readLimit)
			if err == nil && !encoded.done && ctx.Err() == nil {
				_, err = io.Copy(io.Discard, encoded)
				err = webSocketReadError(err)
			}
			return int(header.OpCode), n, err
		}
		n, err := copyWebSocketPayload(ctx, dst, &reader, header.OpCode, s.readLimit)
		return int(header.OpCode), n, err
	}
}

// wsutil.Reader requires NextFrame after the first EOF. A decompressor
// may finish before consuming the final continuation of the message.
type messageBoundaryReader struct {
	source io.Reader
	done   bool
}

func (r *messageBoundaryReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	n, err := r.source.Read(p)
	r.done = err == io.EOF
	return n, err
}

// UTF8Reader may replace a concurrent source failure with ErrInvalidUTF8.
type webSocketTextSource struct {
	io.Reader
	err error
}

func (s *webSocketTextSource) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	s.err = err
	return n, err
}

// Each active message copy owns its scratch buffer until the destination returns.
var webSocketPayloadBuffers = sync.Pool{New: func() any { return new([32 << 10]byte) }}

func releaseWebSocketPayloadBuffer(buf *[32 << 10]byte) {
	clear(buf[:])
	webSocketPayloadBuffers.Put(buf)
}

func copyWebSocketPayload(ctx context.Context, dst io.Writer, src io.Reader, opcode ws.OpCode, limit int64) (int64, error) {
	var text *wsutil.UTF8Reader
	var textSource *webSocketTextSource
	if opcode == ws.OpText {
		textSource = &webSocketTextSource{Reader: src}
		text = wsutil.NewUTF8Reader(textSource)
		src = text
	}
	buf := webSocketPayloadBuffers.Get().(*[32 << 10]byte)
	defer releaseWebSocketPayloadBuffer(buf)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, rawerrors.WithContextCause(ctx, err)
		}
		chunk := buf[:]
		if remaining := limit - total; limit > 0 && remaining < int64(len(chunk)) {
			// One additional decoded byte distinguishes overflow from an exact fit.
			chunk = chunk[:remaining+1]
		}
		n, readErr := src.Read(chunk)
		finished := readErr == io.EOF
		if finished {
			readErr = nil
			if text != nil && !text.Valid() {
				readErr = rawerrors.NewProtocolError("invalid WebSocket text payload", errWebSocketInvalidText)
			}
		} else {
			readErr = webSocketReadError(readErr)
			if text != nil && readErr == wsutil.ErrInvalidUTF8 {
				cause := errWebSocketInvalidText
				if textSource.err != io.EOF && textSource.err != readErr {
					cause = joinPayloadErrors(cause, webSocketReadError(textSource.err))
				}
				readErr = rawerrors.NewProtocolError("invalid WebSocket text payload", cause)
			}
		}
		if limit > 0 && int64(n) > limit-total {
			n = int(limit - total)
			readErr = joinPayloadErrors(readErr, errWebSocketReceiveLimit)
		}
		if err := ctx.Err(); err != nil {
			return total, rawerrors.WithContextCause(ctx, joinPayloadErrors(err, readErr))
		}
		if n > 0 {
			wrote, writeErr := dst.Write(buf[:n:n])
			if wrote < 0 || wrote > n {
				wrote = 0
				writeErr = joinPayloadErrors(writeErr, io.ErrShortWrite)
			}
			total += int64(wrote)
			if wrote != n && writeErr == nil {
				writeErr = io.ErrShortWrite
			}
			if writeErr != nil {
				return total, joinPayloadErrors(readErr, rawerrors.NewIOError("writing WebSocket message payload", writeErr))
			}
		}
		if finished || readErr != nil {
			return total, readErr
		}
	}
}

// Keep a lone error intact for callers that inspect a WebSocket close code.
func joinPayloadErrors(first, second error) error {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return errors.Join(first, second)
}

type deflateState struct{ wsflate.MessageState }

func (d *deflateState) UnsetBits(h ws.Header) (ws.Header, error) {
	h, err := d.MessageState.UnsetBits(h)
	if err == nil && h.Rsv != 0 {
		err = ws.ProtocolError("unexpected WebSocket reserved bits")
	}
	return h, err
}

func (s *HTTP2WebSocket) handleControl(ctx context.Context, h ws.Header, r io.Reader) error {
	data := make([]byte, h.Length)
	if _, err := io.ReadFull(r, data); err != nil {
		// A control payload interrupted between fragments cannot end the message.
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	switch h.OpCode {
	case ws.OpPing:
		// A stalled request body can block even a small control frame.
		timeout := s.pongTimeout
		if timeout <= 0 {
			timeout = time.Second
		}
		pongCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		err := s.WriteMessageContext(pongCtx, websocket.PongMessage, data)
		if ctx.Err() == nil && pongCtx.Err() == context.DeadlineExceeded && errors.Is(err, context.DeadlineExceeded) {
			timeoutErr := rawerrors.NewTimeoutError("writing WebSocket pong", timeout)
			timeoutErr.Cause = err
			return timeoutErr
		}
		if err == websocket.ErrCloseSent {
			// Continue reading until the peer supplies its close code.
			return nil
		}
		if err != nil {
			return fmt.Errorf("writing WebSocket pong: %w", err)
		}
	case ws.OpClose:
		code, reason := ws.StatusNoStatusRcvd, ""
		if len(data) > 0 {
			code, reason = ws.ParseCloseFrameData(data)
			if err := checkWebSocketClose(code, reason); err != nil {
				return err
			}
		}
		peerClose := &websocket.CloseError{Code: int(code), Text: reason}
		return joinPayloadErrors(peerClose, s.finishPeerClose(ctx, data))
	}
	return nil
}

func (s *HTTP2WebSocket) finishPeerClose(ctx context.Context, data []byte) error {
	// Bound the close reply and the wait for the peer's HTTP/2 END_STREAM
	// together so a stalled reply cannot hide the peer's close code.
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err := webSocketIOContext(ctx, s.Close, func() (int64, error) {
		replyErr := s.writeMessage(ctx, websocket.CloseMessage, data)
		if errors.Is(replyErr, websocket.ErrCloseSent) {
			replyErr = nil
		}
		if ctx.Err() != nil {
			return 0, replyErr
		}
		var extra [1]byte
		n, streamErr := (webSocketBodyReader{s}).Read(extra[:])
		if streamErr == io.EOF {
			streamErr = nil
		}
		if n > 0 {
			streamErr = rawerrors.NewProtocolError("WebSocket data after close", streamErr)
		}
		return 0, joinPayloadErrors(replyErr, streamErr)
	})
	return s.closeWithError(err)
}

// gobwas/ws validates the original RFC 6455 codes. IANA later assigned
// 1012 (service restart), 1013 (try again later) and 1014 (bad gateway).
func checkWebSocketClose(code ws.StatusCode, reason string) error {
	switch {
	case code >= 1012 && code <= 1014:
		if !utf8.ValidString(reason) {
			return ws.ErrProtocolInvalidUTF8
		}
		return nil
	case code > 4999:
		return ws.ErrProtocolStatusCodeNotInUse
	default:
		return ws.CheckCloseFrameData(code, reason)
	}
}

// Reserve the data-message slot across fragments. Close wakes waiters even
// when the active writer is blocked reading its caller-owned source.
func (s *HTTP2WebSocket) beginMessage() error {
	s.messageMu.Lock()
	defer s.messageMu.Unlock()
	for s.writingMessage && !s.closed.Load() && !s.closeSent.Load() {
		if s.messageWait == nil {
			s.messageWait = sync.NewCond(&s.messageMu)
		}
		s.messageWait.Wait()
	}
	if err := s.writeStateError(); err != nil {
		return err
	}
	s.writingMessage = true
	return nil
}

var errWebSocketClosedAfterCloseFrame = errors.Join(net.ErrClosed, websocket.ErrCloseSent)

func (s *HTTP2WebSocket) writeStateError() error {
	if s.closed.Load() {
		if s.closeSent.Load() {
			return errWebSocketClosedAfterCloseFrame
		}
		return net.ErrClosed
	}
	if s.closeSent.Load() {
		return websocket.ErrCloseSent
	}
	return nil
}

func (s *HTTP2WebSocket) endMessage() {
	s.messageMu.Lock()
	s.writingMessage = false
	if s.messageWait != nil {
		s.messageWait.Signal()
	}
	s.messageMu.Unlock()
}

// WriteMessageContext bounds a message write, including queueing and HTTP/2
// flow control. Cancellation during the operation closes the session because
// the peer may have received part of a frame. A pre-canceled call sends nothing.
func (s *HTTP2WebSocket) WriteMessageContext(ctx context.Context, kind int, data []byte) error {
	if err := ctx.Err(); err != nil {
		return rawerrors.WithContextCause(ctx, err)
	}
	_, err := webSocketIOContext(ctx, s.Close, func() (int64, error) { return 0, s.writeMessage(ctx, kind, data) })
	return err
}

// WriteBinaryFromContext applies the same cancellation rules to a streamed
// upload. The caller remains responsible for interrupting a stalled src.Read.
func (s *HTTP2WebSocket) WriteBinaryFromContext(ctx context.Context, src io.Reader) (int64, error) {
	return s.WriteMessageFromContext(ctx, websocket.BinaryMessage, src)
}

// WriteMessageFromContext streams a text or binary message. Cancellation
// during the upload closes the session.
func (s *HTTP2WebSocket) WriteMessageFromContext(ctx context.Context, kind int, src io.Reader) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, rawerrors.WithContextCause(ctx, err)
	}
	if err := validateWebSocketUploadKind(kind); err != nil {
		return 0, err
	}
	return webSocketIOContext(ctx, s.Close, func() (int64, error) { return s.writeMessageFrom(ctx, kind, src) })
}

func (s *HTTP2WebSocket) WriteMessage(kind int, data []byte) error {
	return s.writeMessage(context.Background(), kind, data)
}

func (s *HTTP2WebSocket) writeMessage(ctx context.Context, kind int, data []byte) error {
	switch kind {
	case websocket.BinaryMessage:
	case websocket.TextMessage:
		if !utf8.Valid(data) {
			return invalidWebSocketUploadText(nil)
		}
	case websocket.PingMessage, websocket.PongMessage, websocket.CloseMessage:
		if len(data) > 125 {
			return rawerrors.NewValidationError("WebSocket control payload exceeds 125 bytes")
		}
		if kind == websocket.CloseMessage && len(data) > 0 {
			code, reason := ws.ParseCloseFrameData(data)
			if err := checkWebSocketClose(code, reason); err != nil {
				invalid := rawerrors.NewValidationError("invalid WebSocket close payload")
				invalid.Cause = err
				return invalid
			}
		}
	default:
		return rawerrors.NewValidationError(fmt.Sprintf("unsupported WebSocket message type %d", kind))
	}
	f := ws.NewFrame(ws.OpCode(kind), true, data)
	if f.Header.OpCode.IsData() {
		if err := s.beginMessage(); err != nil {
			return err
		}
		defer s.endMessage()
		if s.compressed {
			var err error
			f, err = wsflate.CompressFrame(f)
			if err != nil {
				return err
			}
		}
	}
	return s.writeFrame(ctx, f, nil)
}

// WriteBinaryFrom sends one uncompressed binary message in bounded fragments.
// It returns the number of payload bytes in successfully written frames.
// The caller owns src and must arrange to unblock a stalled Read.
func (s *HTTP2WebSocket) WriteBinaryFrom(src io.Reader) (int64, error) {
	return s.WriteMessageFrom(websocket.BinaryMessage, src)
}

// WriteMessageFrom streams one uncompressed text or binary message.
func (s *HTTP2WebSocket) WriteMessageFrom(kind int, src io.Reader) (int64, error) {
	return s.WriteMessageFromContext(context.Background(), kind, src)
}

func (s *HTTP2WebSocket) writeMessageFrom(ctx context.Context, kind int, src io.Reader) (int64, error) {
	if src == nil {
		return 0, rawerrors.NewValidationError("nil WebSocket message reader")
	}
	if err := s.beginMessage(); err != nil {
		return 0, err
	}
	defer s.endMessage()
	scratch := webSocketPayloadBuffers.Get().(*[32 << 10]byte)
	defer releaseWebSocketPayloadBuffer(scratch)
	buf := scratch[:]
	source := webSocketUploadReader{source: src, text: kind == websocket.TextMessage}
	opcode := ws.OpCode(kind)
	var sent int64
	for {
		if err := ctx.Err(); err != nil {
			return sent, rawerrors.WithContextCause(ctx, err)
		}
		if err := s.writeStateError(); err != nil {
			return sent, err
		}
		n, readErr := source.read(buf)
		if n == 0 && readErr == nil {
			continue
		}
		final := readErr == io.EOF
		if n > 0 || final {
			if err := s.writeFrame(ctx, ws.NewFrame(opcode, final, buf[:n]), buf); err != nil {
				if err != websocket.ErrCloseSent {
					err = joinPayloadErrors(err, s.Close())
				}
				if readErr != nil && !final {
					return sent, errors.Join(err, readErr)
				}
				return sent, err
			}
			sent += int64(n)
			opcode = ws.OpContinuation
		}
		if final {
			return sent, nil
		}
		if readErr != nil {
			if sent > 0 {
				readErr = joinPayloadErrors(readErr, s.Close())
			}
			return sent, readErr
		}
	}
}

func (s *HTTP2WebSocket) writeFrame(ctx context.Context, f ws.Frame, scratch []byte) error {
	s.writeMu.Lock()
	err := s.writeFrameLocked(ctx, f, scratch)
	s.writeMu.Unlock()
	if err == nil && f.Header.OpCode == ws.OpClose {
		// Only the accepted close frame waits for transport completion.
		// Other writers can already observe closeSent.
		select {
		case err := <-s.uploadDone:
			return err
		case <-s.done:
			select {
			case err := <-s.uploadDone:
				return err
			default:
				return net.ErrClosed
			}
		case <-ctx.Done():
			return rawerrors.WithContextCause(ctx, ctx.Err())
		}
	}
	return err
}

func (s *HTTP2WebSocket) writeFrameLocked(ctx context.Context, f ws.Frame, scratch []byte) error {
	// The source or a concurrent writer may have held up this frame.
	if err := ctx.Err(); err != nil {
		return rawerrors.WithContextCause(ctx, err)
	}
	if err := s.writeStateError(); err != nil {
		return err
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	if err := writeMaskedWebSocketFrame(s.writer, f, mask, scratch); err != nil {
		if s.closed.Load() {
			return errors.Join(net.ErrClosed, err)
		}
		return err
	}
	if f.Header.OpCode == ws.OpClose {
		s.messageMu.Lock()
		s.closeSent.Store(true)
		if s.messageWait != nil {
			s.messageWait.Broadcast()
		}
		s.messageMu.Unlock()
		// END_STREAM follows the close frame. Pipe.Write alone only proves
		// that the transport consumed the bytes, not that it flushed them.
		s.writer.Close()
	}
	return nil
}

// Streamed fragments reuse their private read buffer as masking scratch.
// For caller-owned payloads, allocate bounded scratch to preserve the input.
func writeMaskedWebSocketFrame(w *io.PipeWriter, frame ws.Frame, mask [4]byte, scratch []byte) error {
	frame.Header.Masked = true
	frame.Header.Mask = mask
	if err := ws.WriteHeader(w, frame.Header); err != nil {
		return err
	}
	if scratch == nil {
		scratch = make([]byte, min(len(frame.Payload), 32<<10))
	}
	for offset := 0; offset < len(frame.Payload); {
		n := copy(scratch, frame.Payload[offset:])
		ws.Cipher(scratch[:n], mask, offset)
		if _, err := w.Write(scratch[:n]); err != nil {
			return err
		}
		offset += n
	}
	return nil
}

func (s *HTTP2WebSocket) Close() error {
	s.once.Do(func() {
		s.messageMu.Lock()
		s.closed.Store(true)
		if s.done != nil {
			close(s.done)
		}
		if s.messageWait != nil {
			s.messageWait.Broadcast()
		}
		s.messageMu.Unlock()
		if err := errors.Join(s.writer.Close(), s.socket.Close(), s.body.Close()); err != nil {
			s.closeErr = rawerrors.NewIOError("closing HTTP/2 WebSocket", err)
		}
	})
	return s.closeErr
}

// DialHTTP2WebSocket opens an extended CONNECT session.
func (c *Client) DialHTTP2WebSocket(ctx context.Context, target string, opts WebSocketOptions) (*HTTP2WebSocket, *http.Response, error) {
	u, cfg, err := webSocketTarget(target, opts)
	if err != nil {
		return nil, nil, err
	}
	if opts.Transport.Protocol != "" && opts.Transport.Protocol != "http/2" {
		return nil, nil, rawerrors.NewValidationError("extended CONNECT requires HTTP/2")
	}
	opts, err = prepareWebSocketOffer(opts)
	if err != nil {
		return nil, nil, err
	}

	input, output := io.Pipe()
	uploadDone := make(chan error, 1)
	openingCtx := context.WithoutCancel(ctx)
	// The transport holds this request for the whole CONNECT stream. Keep
	// the tracing hooks it uses without retaining unrelated caller values.
	var sessionTrace httptrace.ClientTrace
	if trace := httptrace.ContextClientTrace(ctx); trace != nil {
		sessionTrace = *trace
	}
	wrote := sessionTrace.WroteRequest
	sessionTrace.WroteRequest = func(info httptrace.WroteRequestInfo) {
		uploadDone <- info.Err
		if wrote != nil {
			wrote(info)
		}
	}
	hintFailure := limitInformationalTrace(&sessionTrace, opts.Transport.MaxInformationalResponses, "too many WebSocket informational responses")
	sessionCtx := httptrace.WithClientTrace(context.Background(), &sessionTrace)
	req, err := http.NewRequestWithContext(sessionCtx, http.MethodConnect, u.String(), input)
	if err != nil {
		return nil, nil, err
	}
	for name, values := range opts.Header {
		if name == "Host" {
			req.Host = values[0]
			continue
		}
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	if opts.EnableCompression {
		req.Header.Set("Sec-WebSocket-Extensions", "permessage-deflate; client_no_context_takeover; server_no_context_takeover")
	}
	req.Header.Set(":protocol", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	if len(opts.Subprotocols) > 0 {
		req.Header.Set("Sec-WebSocket-Protocol", strings.Join(opts.Subprotocols, ", "))
	}
	if cfg.ConnTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.ConnTimeout)
		defer cancel()
	}
	cfg.HTTP2 = true
	socket, _, err := c.transport.Connect(ctx, cfg, timing.NewTimer())
	if err != nil {
		return nil, nil, rawerrors.WithContextCause(ctx, err)
	}
	owned := true
	defer func() {
		if owned {
			socket.Close()
			output.Close()
			input.Close()
		}
	}()
	if cfg.ReadTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.ReadTimeout)
		defer cancel()
	}
	stop := context.AfterFunc(ctx, func() { socket.Close() })
	defer stop()
	tr := &http2.Transport{AllowHTTP: cfg.Scheme == "http", DisableCompression: true}
	if settings := opts.Transport.HTTP2Settings; settings != nil {
		tr.MaxHeaderListSize = settings.MaxHeaderListSize
	}
	cc, err := tr.NewClientConn(socket)
	if err != nil {
		return nil, nil, rawerrors.WithContextCause(ctx, err)
	}
	resp, err := cc.RoundTrip(req)
	err = hintFailure.withCause(err)
	var streamErr http2.StreamError
	if errors.As(err, &streamErr) {
		if streamErr.Cause != nil && !errors.Is(err, streamErr.Cause) {
			err = errors.Join(err, streamErr.Cause)
		}
		if streamErr.Code == http2.ErrCodeProtocol && rawerrors.GetErrorType(err) == "" {
			err = webSocketHandshakeError(err)
		}
	}
	if resp != nil {
		// Only the caller-owned response retains opening values. The HTTP/2
		// stream fills the original trailer map when its body reaches EOF.
		if resp.Trailer == nil {
			resp.Trailer = make(http.Header)
		}
		callerResponse := *resp
		callerResponse.Request = req.WithContext(openingCtx)
		resp = &callerResponse
	}
	if !stop() || ctx.Err() != nil {
		if err == nil {
			err = ctx.Err()
		}
		return nil, resp, rawerrors.WithContextCause(ctx, err)
	}
	if err != nil {
		return nil, resp, err
	}
	if resp.StatusCode/100 != 2 {
		output.Close()
		// The caller may inspect the refusal body. Closing it releases the socket.
		resp.Body = &webSocketRefusalBody{ReadCloser: resp.Body, socket: socket, readTimeout: cfg.ReadTimeout}
		owned = false
		return nil, resp, webSocketHandshakeError(fmt.Errorf("%w: extended CONNECT returned %s", websocket.ErrBadHandshake, resp.Status))
	}
	if err = validateWebSocketSelection(resp.Header, opts); err != nil {
		rejected := &webSocketRefusalBody{ReadCloser: resp.Body, socket: socket}
		owned = false
		closeErr := errors.Join(output.Close(), input.Close(), rejected.Close())
		resp.Body = http.NoBody
		return nil, resp, webSocketHandshakeError(errors.Join(err, closeErr))
	}
	s := &HTTP2WebSocket{readLimit: opts.ReadLimit, pongTimeout: cfg.WriteTimeout, body: resp.Body,
		uploadDone: uploadDone, done: make(chan struct{}), compressed: resp.Header.Get("Sec-WebSocket-Extensions") != "",
		writer: output, socket: socket, protocol: resp.Header.Get("Sec-WebSocket-Protocol")}
	resp.Body = http.NoBody
	owned = false
	return s, resp, nil
}

type webSocketRefusalBody struct {
	io.ReadCloser
	readTimeout time.Duration
	socket      net.Conn
	closed      atomic.Bool
	once        sync.Once
	closeErr    error
}

func (b *webSocketRefusalBody) Read(dst []byte) (int, error) {
	const closedOperation = "reading closed WebSocket refusal body"
	if b.closed.Load() {
		return 0, closedResponseReadError(closedOperation, nil)
	}
	if b.readTimeout > 0 && len(dst) > 0 {
		// A closed socket can still have received bytes buffered by the
		// transport. Deliver those bytes and the body's terminal error.
		err := b.socket.SetReadDeadline(time.Now().Add(b.readTimeout))
		if err != nil && !errors.Is(err, net.ErrClosed) {
			if b.closed.Load() {
				return 0, closedResponseReadError(closedOperation, err)
			}
			return 0, rawerrors.NewIOError("setting WebSocket refusal read deadline", err)
		}
		defer b.socket.SetReadDeadline(time.Time{})
	}
	n, err := b.ReadCloser.Read(dst)
	if err != nil {
		if b.closed.Load() {
			return n, closedResponseReadError(closedOperation, err)
		}
		if err != io.EOF {
			return n, responseReadError("reading WebSocket refusal body", errors.Join(ErrIncomplete, err))
		}
	}
	return n, err
}

func (b *webSocketRefusalBody) Close() error {
	b.once.Do(func() {
		b.closed.Store(true)
		// This connection is dedicated to the refused handshake. Interrupt its
		// I/O before waiting for the HTTP/2 response body to release its stream.
		if err := errors.Join(b.socket.Close(), b.ReadCloser.Close()); err != nil {
			b.closeErr = rawerrors.NewIOError("closing refused WebSocket response", err)
		}
	})
	return b.closeErr
}
