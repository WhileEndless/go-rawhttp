package client

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/WhileEndless/go-rawhttp/pkg/buffer"
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/timing"
	"golang.org/x/net/http/httpguts"
)

// ErrIncomplete indicates that a response started but its framing did not finish.
var ErrIncomplete = errors.New("incomplete HTTP response")

type InformationalResponse struct {
	// Incomplete marks an interim header block that ended before its terminator.
	Incomplete bool
	StatusLine string
	StatusCode int
	Headers    map[string][]string
}

// HeaderValues returns every final response value for name in received order.
// HTTP field names are case-insensitive. Returned values share response storage.
func (r *Response) HeaderValues(name string) []string {
	return headerValues(r.Headers, name)
}

// TrailerValues returns the received trailer values for name in order.
// Lookup is case-insensitive and the slice shares response storage.
func (r *Response) TrailerValues(name string) []string {
	return headerValues(r.Trailers, name)
}

// HeaderValues returns the values for name from this informational block.
// Lookup is case-insensitive and the slice shares response storage.
func (r *InformationalResponse) HeaderValues(name string) []string {
	return headerValues(r.Headers, name)
}

func headerValues(headers map[string][]string, name string) []string {
	if values, ok := headers[name]; ok {
		return values
	}
	for key, values := range headers {
		if strings.EqualFold(key, name) {
			return values
		}
	}
	return nil
}

// Cookies parses the final Set-Cookie fields using net/http's rules.
// HeaderValues("Set-Cookie") also includes lines that net/http cannot parse.
func (r *Response) Cookies() []*http.Cookie {
	response := http.Response{Header: http.Header{"Set-Cookie": r.HeaderValues("Set-Cookie")}}
	return response.Cookies()
}

func (r *Response) Close() error {
	var body, raw error
	if r.Body != nil {
		body = r.Body.Close()
	}
	if r.Raw != nil {
		raw = r.Raw.Close()
	}
	return errors.Join(body, raw)
}

// ReleasePayload closes and releases the body and raw message stores while
// retaining the response metadata, sizes, and headers for a transaction log.
func (r *Response) ReleasePayload() error {
	var body, raw error
	if r.Body != nil {
		body = r.Body.ReleasePayload()
	}
	if r.Raw != nil {
		raw = r.Raw.ReleasePayload()
	}
	return errors.Join(body, raw)
}

func (c *Client) Close() error { return c.transport.Close() }

// peekLinePart waits for one byte and returns the available prefix through
// the next newline or the caller's remaining budget. The caller discards it.
func peekLinePart(r *bufio.Reader, remaining int) ([]byte, error) {
	if _, err := r.Peek(1); err != nil {
		return nil, err
	}
	part, _ := r.Peek(min(r.Buffered(), remaining))
	if end := bytes.IndexByte(part, '\n'); end >= 0 {
		part = part[:end+1]
	}
	return part, nil
}

func readWireLine(r *bufio.Reader, raw *buffer.Buffer, limit int, requireCRLF bool) (string, error) {
	var line strings.Builder
	for line.Len() < limit {
		// Wait for one byte, then inspect only the bytes already available.
		// An unterminated line exhausts its budget even if the peer stays open.
		part, err := peekLinePart(r, limit-line.Len())
		if err != nil {
			if err == io.EOF && raw.Size() > 0 {
				err = io.ErrUnexpectedEOF
			}
			return line.String(), err
		}
		complete := part[len(part)-1] == '\n'
		n, err := raw.Write(part)
		line.Write(part[:n])
		r.Discard(len(part))
		if err != nil {
			return line.String(), err
		}
		if complete {
			value := line.String()
			if requireCRLF && !strings.HasSuffix(value, "\r\n") {
				return "", rawerrors.NewProtocolError("HTTP chunk framing requires CRLF", nil)
			}
			return strings.TrimSuffix(strings.TrimSuffix(value, "\n"), "\r"), nil
		}
	}
	return line.String(), rawerrors.NewProtocolError("HTTP line exceeds size limit", nil)
}

func readChunkDelimiter(r *bufio.Reader, raw *buffer.Buffer) error {
	const delimiter = "\r\n"
	var captured [len(delimiter)]byte
	var err error
	n := 0
	for n < len(delimiter) {
		var b byte
		b, err = r.ReadByte()
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			break
		}
		captured[n] = b
		n++
		if b != delimiter[n-1] {
			err = rawerrors.NewProtocolError("invalid HTTP chunk delimiter", nil)
			break
		}
	}
	if n == 0 {
		return err
	}
	_, captureErr := raw.Write(captured[:n])
	return errors.Join(err, captureErr)
}

func parseChunkSize(line string) (int64, error) {
	digits, extensions, hasExtensions := strings.Cut(line, ";")
	if hasExtensions {
		digits = strings.TrimRight(digits, " \t")
		if !validChunkExtensions(extensions) {
			return 0, rawerrors.NewProtocolError("invalid HTTP chunk extension", nil)
		}
	}
	size, err := strconv.ParseUint(digits, 16, 63)
	if err != nil {
		return 0, rawerrors.NewProtocolError("invalid HTTP chunk size", err)
	}
	return int64(size), nil
}

// Parse the token names and optional token or quoted-string values following
// the first semicolon. A quoted value may itself contain semicolons.
func validChunkExtensions(ext string) bool {
	for {
		ext = strings.TrimLeft(ext, " \t")
		end := strings.IndexAny(ext, "=; \t")
		if end < 0 {
			return httpguts.ValidHeaderFieldName(ext)
		}
		if !httpguts.ValidHeaderFieldName(ext[:end]) {
			return false
		}
		ext = strings.TrimLeft(ext[end:], " \t")
		if strings.HasPrefix(ext, "=") {
			ext = strings.TrimLeft(ext[1:], " \t")
			if strings.HasPrefix(ext, "\"") {
				end := 1
				for ; end < len(ext) && ext[end] != '"'; end++ {
					if ext[end] == '\\' {
						end++
					}
					if end >= len(ext) || ext[end] < 0x20 && ext[end] != '\t' || ext[end] == 0x7f {
						return false
					}
				}
				if end == len(ext) {
					return false
				}
				ext = ext[end+1:]
			} else {
				end := strings.IndexAny(ext, "; \t")
				if end < 0 {
					return httpguts.ValidHeaderFieldName(ext)
				}
				if !httpguts.ValidHeaderFieldName(ext[:end]) {
					return false
				}
				ext = ext[end:]
			}
		}
		if ext == "" {
			return true
		}
		var ok bool
		ext, ok = strings.CutPrefix(strings.TrimLeft(ext, " \t"), ";")
		if !ok {
			return false
		}
	}
}

func headerToken(h map[string][]string, name, token string) bool {
	for _, v := range h[name] {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func safeMethod(method string) bool {
	switch method {
	case "GET", "HEAD", "OPTIONS", "TRACE":
		return true
	}
	return false
}

func requestPersistent(data []byte) bool {
	line, rest, _ := bytes.Cut(data, []byte("\n"))
	v11 := bytes.HasSuffix(bytes.TrimSpace(line), []byte(" HTTP/1.1"))
	for len(rest) > 0 {
		line, rest, _ = bytes.Cut(rest, []byte("\n"))
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			break
		}
		name, value, _ := bytes.Cut(line, []byte(":"))
		if bytes.EqualFold(name, []byte("Connection")) {
			for _, v := range strings.Split(string(value), ",") {
				switch strings.ToLower(strings.TrimSpace(v)) {
				case "close":
					return false
				case "keep-alive":
					v11 = true
				}
			}
		}
	}
	return v11
}

type rawStream struct {
	net.Conn
	ctx       context.Context
	canceled  atomic.Bool
	closed    atomic.Bool
	stop      func() bool
	closeConn func() error
}

func (r *rawStream) Read(p []byte) (int, error) {
	if r.closed.Load() {
		return 0, net.ErrClosed
	}
	n, err := r.Conn.Read(p)
	if err == nil {
		return n, nil
	}
	// TLS can report EOF for a network read interrupted by local teardown.
	canceled := r.canceled.Load()
	if err == io.EOF && (canceled || r.closed.Load()) {
		err = net.ErrClosed
	}
	if canceled {
		err = rawerrors.WithContextCause(r.ctx, err)
	}
	return n, err
}

func (r *rawStream) Close() error {
	r.closed.Store(true)
	r.stop()
	return r.closeConn()
}

func invalidHTTP1Request(cause error) error {
	err := rawerrors.NewValidationError("invalid HTTP/1 request")
	err.Cause = cause
	return err
}

// parseOneRequest validates the boundary before using a dedicated or pipelined socket.
func parseOneRequest(data []byte) (*http.Request, error) {
	r := bufio.NewReader(bytes.NewReader(data))
	req, err := http.ReadRequest(r)
	if err != nil {
		return nil, err
	}
	if req.ProtoMajor != 1 {
		return nil, fmt.Errorf("HTTP/1 required")
	}
	if _, err = io.Copy(io.Discard, req.Body); err != nil {
		return nil, err
	}
	if _, err = r.ReadByte(); err != io.EOF {
		return nil, fmt.Errorf("expected one complete HTTP request")
	}
	return req, nil
}

func (c *Client) DoRaw(ctx context.Context, data []byte, opts Options) (io.ReadCloser, error) {
	if opts.Protocol != "" && opts.Protocol != "http/1.1" && opts.Protocol != "http/1.0" {
		return nil, rawerrors.NewValidationError(fmt.Sprintf("DoRaw requires HTTP/1, got %q", opts.Protocol))
	}
	if _, err := parseOneRequest(data); err != nil {
		return nil, invalidHTTP1Request(err)
	}
	cfg := opts.transportConfig()
	cfg.ReuseConnection = false
	conn, _, err := c.transport.Connect(ctx, cfg, timing.NewTimer())
	if err != nil {
		return nil, rawerrors.WithContextCause(ctx, err)
	}
	return c.startRawStream(ctx, conn, data, opts)
}

func (c *Client) startRawStream(ctx context.Context, conn net.Conn, data []byte, opts Options) (io.ReadCloser, error) {
	stream := &rawStream{Conn: conn, ctx: ctx, closeConn: sync.OnceValue(func() error {
		if err := conn.Close(); err != nil {
			return rawerrors.NewIOError("closing raw HTTP connection", err)
		}
		return nil
	})}
	stream.stop = context.AfterFunc(ctx, func() {
		stream.canceled.Store(true)
		stream.closeConn()
	})
	err := c.sendRequest(conn, data, opts.WriteTimeout)
	if err == nil && opts.ReadTimeout > 0 {
		if deadlineErr := conn.SetReadDeadline(time.Now().Add(opts.ReadTimeout)); deadlineErr != nil {
			err = rawerrors.NewIOError("setting raw HTTP read deadline", deadlineErr)
		}
	}
	if err != nil {
		return nil, rawerrors.WithContextCause(ctx, errors.Join(err, stream.Close()))
	}
	return stream, nil
}

// splitExpectRequest only inspects the HTTP/1.1 head; the wire bytes in both
// slices retain the caller's original formatting.
func splitExpectRequest(data []byte) ([]byte, []byte) {
	line, fields, ok := bytes.Cut(data, []byte("\r\n"))
	if !ok || !bytes.HasSuffix(line, []byte(" HTTP/1.1")) {
		return data, nil
	}
	end := bytes.Index(data, []byte("\r\n\r\n"))
	if end < 0 || end+4 == len(data) {
		return data, nil
	}
	fields = data[len(line)+2 : end+2]
	for len(fields) > 0 {
		line, fields, _ = bytes.Cut(fields, []byte("\r\n"))
		name, value, ok := bytes.Cut(line, []byte(":"))
		if ok && bytes.EqualFold(name, []byte("Expect")) && bytes.EqualFold(bytes.TrimSpace(value), []byte("100-continue")) {
			return data[:end+4], data[end+4:]
		}
	}
	return data, nil
}
