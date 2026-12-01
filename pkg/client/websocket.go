package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/WhileEndless/go-rawhttp/internal/originname"
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/timing"
	"github.com/WhileEndless/go-rawhttp/pkg/transport"
	"github.com/gobwas/ws"
	"github.com/gorilla/websocket"
	"golang.org/x/net/http/httpguts"
)

// WebSocketOptions configures the opening handshake and the initial message limit.
// The URL determines the endpoint. ConnectIP may override its dial address.
type WebSocketOptions struct {
	Transport         Options
	Header            http.Header
	Subprotocols      []string
	EnableCompression bool
	// ReadLimit bounds incoming data bytes per message. On HTTP/2 it also
	// bounds the decoded payload. Nonpositive values disable the limit.
	ReadLimit int64
	// StreamRefusalBody returns a live HTTP/1 refusal body owned by the caller.
	StreamRefusalBody bool
}

// ReadWebSocketMessageTo streams one HTTP/1.1 WebSocket message and counts
// bytes accepted by dst. A positive limit bounds the decoded payload.
func ReadWebSocketMessageTo(conn *websocket.Conn, dst io.Writer, limit int64) (int, int64, error) {
	return ReadWebSocketMessageToContext(context.Background(), conn, dst, limit)
}

// ReadWebSocketMessageToContext closes the connection if ctx is canceled
// during the receive. A pre-canceled call leaves the session usable.
func ReadWebSocketMessageToContext(ctx context.Context, conn *websocket.Conn, dst io.Writer, limit int64) (int, int64, error) {
	if conn == nil || dst == nil || limit < 0 {
		return 0, 0, rawerrors.NewValidationError("expected WebSocket connection, destination writer and nonnegative message limit")
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, rawerrors.WithContextCause(ctx, err)
	}
	var kind int
	closeSession := conn.Close
	if ctx.Done() != nil {
		closeSession = sync.OnceValue(closeSession)
	}
	n, err := webSocketIOContext(ctx, closeSession, func() (int64, error) {
		var count int64
		var readErr error
		kind, count, readErr = readWebSocketMessageTo(ctx, conn, dst, limit)
		if errors.Is(readErr, errWebSocketInvalidText) && ctx.Err() == nil {
			deadline := time.Now().Add(time.Second)
			if stopAt, ok := ctx.Deadline(); ok && stopAt.Before(deadline) {
				deadline = stopAt
			}
			payload := websocket.FormatCloseMessage(websocket.CloseInvalidFramePayloadData, "")
			writeErr := conn.WriteControl(websocket.CloseMessage, payload, deadline)
			if errors.Is(writeErr, websocket.ErrCloseSent) {
				writeErr = nil
			}
			readErr = joinPayloadErrors(readErr, joinPayloadErrors(writeErr, closeSession()))
		}
		return count, readErr
	})
	return kind, n, err
}

func webSocketIOContext(ctx context.Context, closeSession func() error, operation func() (int64, error)) (int64, error) {
	if ctx.Done() == nil {
		return operation()
	}
	closed := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { closed <- closeSession() })
	n, err := operation()
	var closeErr error
	if stop() {
		if ctx.Err() == nil {
			return n, err
		}
		// The operation can finish after cancellation and before its
		// callback runs, including inside the final destination write.
		closeErr = closeSession()
	} else {
		closeErr = <-closed
	}
	return n, rawerrors.WithContextCause(ctx, errors.Join(ctx.Err(), err, closeErr))
}

func readWebSocketMessageTo(ctx context.Context, conn *websocket.Conn, dst io.Writer, limit int64) (int, int64, error) {
	kind, reader, err := conn.NextReader()
	if err != nil {
		return 0, 0, err
	}
	n, err := copyWebSocketPayload(ctx, dst, reader, ws.OpCode(kind), limit)
	if err == errWebSocketReceiveLimit {
		err = websocket.ErrReadLimit
	}
	return kind, n, err
}

// Keep the original handshake cause accessible to errors.Is and errors.As.
func webSocketHandshakeError(cause error) *rawerrors.Error {
	err := rawerrors.NewProtocolError("WebSocket handshake failed", cause)
	err.Op = "handshake"
	return err
}

// DialWebSocket returns a caller-owned bidirectional RFC 6455 session.
func (c *Client) DialWebSocket(ctx context.Context, target string, opts WebSocketOptions) (*websocket.Conn, *http.Response, error) {
	if opts.Transport.Protocol != "" && opts.Transport.Protocol != "http/1.1" {
		return nil, nil, rawerrors.NewValidationError("WebSocket Upgrade requires HTTP/1.1")
	}
	u, cfg, err := webSocketTarget(target, opts)
	if err != nil {
		return nil, nil, err
	}
	opts, err = prepareWebSocketOffer(opts)
	if err != nil {
		return nil, nil, err
	}
	var refusal *webSocketOpeningConn
	var readCtx context.Context
	var cancelRead context.CancelFunc
	var originTLS *tls.Conn
	var stop func() bool
	var stopped chan struct{}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		sock, _, err := c.transport.Connect(ctx, cfg, timing.NewTimer())
		if err == nil {
			if cfg.Scheme == "https" {
				originTLS, _ = sock.(*tls.Conn)
			}
			stopped = make(chan struct{})
			readCtx = ctx
			if cfg.ReadTimeout > 0 {
				readCtx, cancelRead = context.WithTimeout(ctx, cfg.ReadTimeout)
			}
			stop = context.AfterFunc(readCtx, func() { sock.Close(); close(stopped) })
			limit := opts.Transport.HTTP1MaxResponseHeaderBytes
			if limit <= 0 {
				limit = maxHeaderBytes
			}
			maxHints := opts.Transport.MaxInformationalResponses
			if maxHints == 0 {
				maxHints = 32
			}
			refusal = &webSocketOpeningConn{
				Conn: sock, reader: bufio.NewReader(sock), limit: limit,
				url: u, hintsLeft: maxHints, trace: httptrace.ContextClientTrace(ctx), readContext: readCtx,
			}
			return refusal, nil
		}
		return sock, err
	}
	d := websocket.Dialer{NetDialContext: dial, NetDialTLSContext: dial, Subprotocols: opts.Subprotocols, EnableCompression: opts.EnableCompression}
	// Apply the timeout outside DialContext so its expiry and ownership
	// transfer are synchronized before the handshake context is released.
	if cfg.ConnTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.ConnTimeout)
		defer cancel()
	}
	conn, resp, err := d.DialContext(ctx, target, opts.Header)
	if refusal != nil {
		// The final header block was delivered intact to the dialer. An
		// unsuccessful parse produces no HTTP response.
		if err != nil && resp == nil && refusal.checked && refusal.readErr == nil {
			err = webSocketHandshakeError(err)
		}
		// An upgraded socket can outlive the opening context and its callbacks.
		refusal.readContext = nil
		refusal.trace = nil
		refusal.url = nil
	}
	if cancelRead != nil {
		defer cancelRead()
	}
	if refusal != nil && refusal.response != nil {
		// Keep the actual opening request built by Gorilla.
		if resp != nil {
			refusal.response.Request = resp.Request
		}
		resp = refusal.response
		if opts.StreamRefusalBody {
			resp.Body = &webSocketRefusalBody{ReadCloser: resp.Body, socket: refusal.Conn, readTimeout: cfg.ReadTimeout}
			if clearErr := refusal.Conn.SetDeadline(time.Time{}); clearErr != nil {
				err = errors.Join(err, clearErr)
			}
		} else {
			resp.Body = readWebSocketRefusalPreview(readCtx, resp)
			// Close the dedicated socket without draining the remainder.
			if closeErr := refusal.Conn.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
				err = errors.Join(err, rawerrors.NewIOError("closing WebSocket refusal socket", closeErr))
			}
		}
	}
	if resp != nil && originTLS != nil {
		state := originTLS.ConnectionState()
		resp.TLS = &state
	}
	if err != nil && resp != nil {
		err = webSocketHandshakeError(err)
	}
	if stop != nil && !stop() {
		<-stopped
		if err == nil {
			conn.Close()
			conn = nil
			err = readCtx.Err()
		}
	}
	if readCtx != nil {
		err = rawerrors.WithContextCause(readCtx, err)
	}
	if err == nil {
		if err = validateWebSocketHandshake(resp.Header, opts); err != nil {
			conn.Close()
			return nil, resp, webSocketHandshakeError(err)
		}
		conn.SetReadLimit(opts.ReadLimit)
	}
	return conn, resp, rawerrors.WithContextCause(ctx, err)
}

// Inspect status prefixes until the final response. Upgrades pass through to Gorilla,
// including bytes it needs for its own accept-key and extension checks.
type webSocketOpeningConn struct {
	net.Conn
	openingStarted bool
	readContext    context.Context
	reader         *bufio.Reader
	limit          int
	detached       atomic.Bool
	closed         atomic.Bool
	readErr        error
	url            *url.URL
	hintsLeft      uint32
	trace          *httptrace.ClientTrace
	pending        []byte
	checked        bool
	response       *http.Response
}

func (c *webSocketOpeningConn) Read(dst []byte) (int, error) {
	if c.readErr != nil {
		return 0, c.readErr
	}
	for !c.checked {
		block, err := c.readOpeningHeader()
		if err != nil {
			c.readErr = err
			return 0, err
		}
		http1 := len(block) >= 12 && (string(block[:9]) == "HTTP/1.1 " || string(block[:9]) == "HTTP/1.0 ")
		if http1 && block[9] == '1' && string(block[9:12]) != "101" {
			if c.readErr = c.readInformational(block); c.readErr != nil {
				return 0, c.readErr
			}
			continue
		}
		c.checked = true
		if http1 && block[9] >= '2' && block[9] <= '9' {
			wire := io.MultiReader(bytes.NewReader(block), c.reader)
			resp, err := http.ReadResponse(bufio.NewReader(wire), &http.Request{Method: http.MethodGet, URL: c.url})
			if err != nil {
				c.readErr = webSocketHandshakeError(err)
				return 0, c.readErr
			}
			c.response = resp
			c.detached.Store(true)
			// Let Gorilla report the refusal and attach its request. Keep the
			// actual body here so its framing errors remain visible to callers.
			c.pending = fmt.Appendf(c.pending[:0], "%s %s\r\nContent-Length: 0\r\n\r\n", resp.Proto, resp.Status)
			break
		}
		c.pending = block
	}
	if len(c.pending) > 0 {
		n := copy(dst, c.pending)
		c.pending = c.pending[n:]
		if len(c.pending) == 0 {
			c.pending = nil
		}
		return n, nil
	}
	if c.detached.Load() {
		return 0, io.EOF
	}
	n, err := c.reader.Read(dst)
	// TLS may report EOF while a local Close interrupts the session.
	if err != nil && c.closed.Load() && !errors.Is(err, net.ErrClosed) {
		err = errors.Join(net.ErrClosed, err)
	}
	if n > 0 && err != nil {
		// Let the frame reader consume the bytes and inspect FIN before it
		// sees the underlying read failure.
		c.readErr = err
		return n, nil
	}
	return n, err
}

// Read exactly one header block. Bytes already buffered for the next
// response (or WebSocket message) stay in the same reader.
func (c *webSocketOpeningConn) readOpeningHeader() ([]byte, error) {
	var block bytes.Buffer
	lineStart := 0
	for block.Len() < c.limit {
		part, err := peekLinePart(c.reader, c.limit-block.Len())
		if err != nil {
			if !c.openingStarted {
				return nil, err
			}
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			if c.readContext != nil {
				err = rawerrors.WithContextCause(c.readContext, err)
			}
			failure := rawerrors.NewIOError("reading WebSocket opening response", errors.Join(ErrIncomplete, err))
			if rawerrors.IsTimeoutError(err) {
				failure.Type = rawerrors.ErrorTypeTimeout
			}
			return nil, failure
		}
		c.openingStarted = true
		block.Write(part)
		c.reader.Discard(len(part))
		line := block.Bytes()[lineStart:]
		if line[len(line)-1] == '\n' {
			if bytes.Equal(line, []byte("\r\n")) || len(line) == 1 {
				return block.Bytes(), nil
			}
			lineStart = block.Len()
		}
	}
	return nil, rawerrors.NewProtocolError("WebSocket opening headers exceed size limit", nil)
}

func (c *webSocketOpeningConn) readInformational(block []byte) error {
	if c.hintsLeft == 0 {
		return rawerrors.NewProtocolError("too many WebSocket informational responses", nil)
	}
	c.hintsLeft--
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(block)), nil)
	if err != nil {
		return webSocketHandshakeError(err)
	}
	defer resp.Body.Close()
	if c.trace != nil && c.trace.Got1xxResponse != nil {
		return c.trace.Got1xxResponse(resp.StatusCode, textproto.MIMEHeader(resp.Header))
	}
	return nil
}

func (c *webSocketOpeningConn) Close() error {
	// A parsed refusal transfers the physical socket to resp.Body.Close.
	if c.detached.Load() {
		return nil
	}
	c.closed.Store(true)
	return c.Conn.Close()
}

// Read at most the preview limit and retain the framing result with the data.
func readWebSocketRefusalPreview(ctx context.Context, resp *http.Response) io.ReadCloser {
	const previewLimit = 1024
	payload, err := io.ReadAll(io.LimitReader(resp.Body, previewLimit))
	if err == nil && int64(len(payload)) < resp.ContentLength {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		err = responseReadError("reading WebSocket refusal preview", rawerrors.WithContextCause(ctx, errors.Join(ErrIncomplete, err)))
	}
	return &webSocketRefusalPreview{reader: bytes.NewReader(payload), readErr: err}
}

type webSocketRefusalPreview struct {
	reader  *bytes.Reader
	readErr error
}

func (p *webSocketRefusalPreview) Read(dst []byte) (int, error) {
	n, err := p.reader.Read(dst)
	if err == io.EOF && p.readErr != nil {
		err = p.readErr
	}
	return n, err
}

func (p *webSocketRefusalPreview) Close() error { return nil }

func webSocketTarget(target string, opts WebSocketOptions) (*url.URL, transport.Config, error) {
	cfg := opts.Transport.transportConfig()
	u, err := url.Parse(target)
	if err != nil {
		invalid := rawerrors.NewValidationError("invalid WebSocket URL")
		invalid.Cause = err
		return nil, cfg, invalid
	}
	if u.User != nil || u.Hostname() == "" || (u.Scheme != "ws" && u.Scheme != "wss") {
		return nil, cfg, rawerrors.NewValidationError("expected a ws or wss URL")
	}
	if strings.Contains(target, "#") {
		return nil, cfg, rawerrors.NewValidationError("fragment in WebSocket URL")
	}
	wireHost, err := originname.ASCII(u.Host)
	if err != nil {
		return nil, cfg, err
	}
	// The dialer and the opening request must use the same DNS identity.
	u.Host = wireHost
	cfg.Host = u.Hostname()
	cfg.Scheme = "http"
	cfg.Port = 80
	if u.Scheme == "wss" {
		cfg.Scheme = "https"
		cfg.Port = 443
	}
	if p := u.Port(); p != "" {
		cfg.Port, err = strconv.Atoi(p)
		if err != nil || cfg.Port < 1 || cfg.Port > 65535 {
			return nil, cfg, rawerrors.NewValidationError("invalid WebSocket port")
		}
	}
	cfg.ReuseConnection = false
	u.Scheme = cfg.Scheme
	return u, cfg, nil
}

// Resolve special handshake fields before passing ordinary headers to the dialer.
func prepareWebSocketOffer(opts WebSocketOptions) (WebSocketOptions, error) {
	hostSeen := false
	for name, lines := range opts.Header {
		if !httpguts.ValidHeaderFieldName(name) {
			return opts, rawerrors.NewValidationError(fmt.Sprintf("invalid WebSocket header name %q", name))
		}
		switch strings.ToLower(name) {
		case "connection", "upgrade", "sec-websocket-key", "sec-websocket-accept", "sec-websocket-version", "sec-websocket-extensions":
			return opts, rawerrors.NewValidationError(fmt.Sprintf("WebSocket handshake manages field %q", name))
		}
		for _, value := range lines {
			if !httpguts.ValidHeaderFieldValue(value) {
				return opts, rawerrors.NewValidationError(fmt.Sprintf("invalid value for WebSocket header %q", name))
			}
		}
		if strings.EqualFold(name, "Host") {
			if hostSeen || len(lines) != 1 || lines[0] == "" {
				return opts, rawerrors.NewValidationError("expected one nonempty WebSocket Host field")
			}
			hostSeen = true
			if name != "Host" {
				opts.Header = opts.Header.Clone()
				delete(opts.Header, name)
				opts.Header["Host"] = lines
			}
			continue
		}
		if !strings.EqualFold(name, "Sec-WebSocket-Protocol") {
			continue
		}
		if len(opts.Subprotocols) != 0 {
			return opts, rawerrors.NewValidationError("multiple WebSocket subprotocol offers")
		}
		opts.Header = opts.Header.Clone()
		delete(opts.Header, name)
		for _, line := range lines {
			for _, token := range strings.Split(line, ",") {
				opts.Subprotocols = append(opts.Subprotocols, strings.Trim(token, " \t"))
			}
		}
	}
	seen := make(map[string]bool, len(opts.Subprotocols))
	for _, token := range opts.Subprotocols {
		if !httpguts.ValidHeaderFieldName(token) || seen[token] {
			return opts, rawerrors.NewValidationError(fmt.Sprintf("invalid or repeated WebSocket subprotocol %q", token))
		}
		seen[token] = true
	}
	return opts, nil
}

func validateWebSocketHandshake(header http.Header, opts WebSocketOptions) error {
	if len(header.Values("Sec-WebSocket-Accept")) != 1 {
		return fmt.Errorf("%w: expected one Sec-WebSocket-Accept", websocket.ErrBadHandshake)
	}
	return validateWebSocketSelection(header, opts)
}

func validateWebSocketSelection(header http.Header, opts WebSocketOptions) error {
	if values := header.Values("Sec-WebSocket-Protocol"); len(values) > 0 {
		if len(values) != 1 || !httpguts.ValidHeaderFieldName(values[0]) {
			return fmt.Errorf("%w: invalid subprotocol selection", websocket.ErrBadHandshake)
		}
		selected := values[0]
		if !slices.Contains(opts.Subprotocols, selected) {
			return fmt.Errorf("%w: server selected unoffered subprotocol %q", websocket.ErrBadHandshake, selected)
		}
	}
	if values := header.Values("Sec-WebSocket-Extensions"); len(values) > 0 {
		// The dialer implements permessage-deflate with no context takeover
		// in either direction. Verify the complete selection before use.
		// A fourth part already rules out this selection.
		parts := strings.SplitN(values[0], ";", 4)
		if !opts.EnableCompression || len(values) != 1 || len(parts) != 3 {
			return fmt.Errorf("%w: unsupported WebSocket extension selection", websocket.ErrBadHandshake)
		}
		for i := range parts {
			parts[i] = strings.Trim(parts[i], " \t")
		}
		if parts[0] != "permessage-deflate" ||
			!slices.Contains(parts[1:], "client_no_context_takeover") || !slices.Contains(parts[1:], "server_no_context_takeover") {
			return fmt.Errorf("%w: unsupported WebSocket extension selection", websocket.ErrBadHandshake)
		}
	}
	return nil
}
