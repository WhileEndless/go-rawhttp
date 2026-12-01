package http2

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/textproto"
	"strconv"
	"strings"

	"github.com/WhileEndless/go-rawhttp/internal/http2target"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/http2/hpack"
)

// Converter handles conversion between HTTP/1.1-style raw text and HTTP/2 frames
type Converter struct {
	encoder *hpack.Encoder
	decoder *hpack.Decoder
	encBuf  bytes.Buffer
	decBuf  bytes.Buffer
}

// NewConverter creates a new HTTP/1.1 to HTTP/2 converter
func NewConverter() *Converter {
	c := &Converter{}
	c.encoder = hpack.NewEncoder(&c.encBuf)
	c.encoder.SetMaxDynamicTableSize(4096)
	c.decoder = hpack.NewDecoder(4096, nil)
	return c
}

// TextToFrames converts HTTP/1.1-style raw request to HTTP/2 frames
func (c *Converter) TextToFrames(rawRequest []byte, streamID uint32) ([]Frame, error) {
	req, err := c.parseHTTP11Request(rawRequest, true)
	if err != nil {
		return nil, fmt.Errorf("failed to parse HTTP/1.1 request: %w", err)
	}

	return c.requestFrames(req, streamID), nil
}

// regularHeaderField receives a lowercase name and sets the HPACK
// never-indexed representation for credentials and cookies.
func regularHeaderField(name, value string) hpack.HeaderField {
	field := hpack.HeaderField{Name: name, Value: value}
	switch name {
	case "authorization", "proxy-authorization", "cookie", "set-cookie":
		field.Sensitive = true
	}
	return field
}

func (c *Converter) requestFrames(req *Request, streamID uint32) []Frame {
	fields := req.headerFields
	if fields == nil && len(req.Headers) > 0 {
		fields = make([]hpack.HeaderField, 0, len(req.Headers))
		for name, value := range req.Headers {
			if !strings.HasPrefix(name, ":") {
				fields = append(fields, regularHeaderField(strings.ToLower(name), value))
			}
		}
	}
	allHeaders := make([]hpack.HeaderField, 0, 4+len(fields))
	allHeaders = append(allHeaders, hpack.HeaderField{Name: ":method", Value: req.Method})
	if req.Method != http.MethodConnect {
		allHeaders = append(allHeaders,
			hpack.HeaderField{Name: ":path", Value: req.Path},
			hpack.HeaderField{Name: ":scheme", Value: req.Scheme},
		)
	}
	allHeaders = append(allHeaders, hpack.HeaderField{Name: ":authority", Value: req.Authority})

	hopFields := make(map[string]bool)
	for _, field := range fields {
		if field.Name == "connection" {
			for name := range strings.SplitSeq(field.Value, ",") {
				hopFields[strings.ToLower(strings.TrimSpace(name))] = true
			}
		}
	}
	for _, field := range fields {
		if field.Name == "host" || hopFields[field.Name] || c.isConnectionSpecificHeader(field.Name) {
			continue
		}
		if field.Name == "te" && !strings.EqualFold(field.Value, "trailers") {
			continue
		}
		allHeaders = append(allHeaders, field)
	}

	// Create HEADERS frame
	headerFrame := &HeadersFrame{
		StreamId: streamID,
		Headers:  headerFieldsToMap(allHeaders), Fields: allHeaders,
		EndHeaders: true,
		EndStream:  len(req.Body) == 0 && len(req.Trailers) == 0,
	}

	frames := []Frame{headerFrame}

	// Create DATA frame if body exists
	if len(req.Body) > 0 {
		dataFrame := &DataFrame{
			StreamId:  streamID,
			Data:      req.Body,
			EndStream: len(req.Trailers) == 0,
		}
		frames = append(frames, dataFrame)
	}

	if len(req.Trailers) > 0 {
		frames = append(frames, c.requestTrailerFrame(req, streamID))
	}
	return frames
}

func (c *Converter) requestTrailerFrame(req *Request, id uint32) *HeadersFrame {
	return &HeadersFrame{StreamId: id, Headers: headerFieldsToMap(req.Trailers), Fields: req.Trailers, EndHeaders: true, EndStream: true}
}

// FramesToText converts HTTP/2 frames to HTTP/1.1-style representation
func (c *Converter) FramesToText(frames []Frame, isRequest bool) ([]byte, error) {
	var buf bytes.Buffer
	if err := c.writeFramesText(&buf, frames, isRequest, nil); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (c *Converter) writeFramesText(dst io.Writer, frames []Frame, isRequest bool, body io.Reader) (err error) {
	buf := bufio.NewWriter(dst)
	informational := false
	var head, trailers *HeadersFrame
	var bodies []io.Reader
	for _, frame := range frames {
		switch f := frame.(type) {
		case *HeadersFrame:
			if head == nil {
				head = f
				continue
			}
			if !isRequest && f.pseudoHeader(":status") != "" {
				informational = true
				// Emit an informational block before the final status line.
				writeFrameHead(buf, head, false, "HTTP/1.1")
				c.writeTextFields(buf, head, false)
				buf.WriteString("\r\n")
				head = f
			} else {
				trailers = f
			}
		case *DataFrame:
			bodies = append(bodies, bytes.NewReader(f.Data))
		}
	}
	if head == nil {
		return fmt.Errorf("missing initial HEADERS")
	}
	// A source can return valid bytes followed by an error while the head
	// and payload are still buffered. Deliver that prefix on every exit.
	defer func() {
		flushErr := buf.Flush()
		if err == nil {
			err = flushErr
		} else if flushErr != nil && !errors.Is(err, flushErr) {
			err = errors.Join(err, flushErr)
		}
	}()
	version := "HTTP/2"
	if trailers != nil || informational || (!isRequest && strings.HasPrefix(head.pseudoHeader(":status"), "1")) {
		version = "HTTP/1.1"
	}
	writeFrameHead(buf, head, isRequest, version)
	c.writeTextFields(buf, head, trailers != nil)
	if body == nil {
		body = io.MultiReader(bodies...)
	}
	if trailers == nil {
		buf.WriteString("\r\n")
		if _, err := io.Copy(buf, body); err != nil {
			return err
		}
	} else {
		// HTTP/1.1 chunked coding gives the trailing fields a distinct,
		// parseable location in the text representation.
		buf.WriteString("Transfer-Encoding: chunked\r\n\r\n")
		w := httputil.NewChunkedWriter(buf)
		if _, err := io.Copy(w, body); err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
		c.writeTextFields(buf, trailers, false)
		buf.WriteString("\r\n")
	}
	return nil
}

func writeFrameHead(buf io.Writer, h *HeadersFrame, request bool, version string) {
	if request {
		method := h.pseudoHeader(":method")
		target, authority := h.pseudoHeader(":path"), h.pseudoHeader(":authority")
		if method == http.MethodConnect && target == "" {
			target = authority
		}
		fmt.Fprintf(buf, "%s %s %s\r\nHost: %s\r\n", method, target, version, authority)
	} else {
		code, _ := strconv.Atoi(h.pseudoHeader(":status"))
		fmt.Fprintf(buf, "%s %d %s\r\n", version, code, getStatusText(code))
	}
}

func (c *Converter) writeTextFields(buf io.Writer, h *HeadersFrame, omitLength bool) {
	write := func(name, value string) {
		if !strings.HasPrefix(name, ":") && !c.isConnectionSpecificHeader(name) && !(omitLength && strings.EqualFold(name, "content-length")) {
			fmt.Fprintf(buf, "%s: %s\r\n", c.normalizeHeaderName(name), value)
		}
	}
	if len(h.Fields) > 0 {
		for _, f := range h.Fields {
			write(f.Name, f.Value)
		}
	} else {
		for name, value := range h.Headers {
			write(name, value)
		}
	}
}

// EncodeHeaders returns a caller-owned HPACK block. Serialize calls and send
// blocks in encoding order when using a converter created by NewConverter.
func (c *Converter) EncodeHeaders(headers map[string]string) ([]byte, error) {
	buf := &c.encBuf
	encoder := c.encoder
	if encoder == nil {
		buf = new(bytes.Buffer)
		encoder = hpack.NewEncoder(buf)
	} else {
		// The encoder retains the buffer pointer. Detach its previous backing
		// array so encoding this block cannot overwrite a returned block.
		c.encBuf = bytes.Buffer{}
	}

	if err := encodeHeaderFields(encoder, nil, headers); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func encodeHeaderFields(encoder *hpack.Encoder, fields []hpack.HeaderField, headers map[string]string) error {
	if len(fields) > 0 {
		for _, field := range fields {
			if err := encoder.WriteField(field); err != nil {
				return err
			}
		}
		return nil
	}
	// Encode pseudo-headers first (in order)
	pseudoOrder := []string{":method", ":path", ":scheme", ":authority", ":protocol", ":status"}
	for _, name := range pseudoOrder {
		if value, ok := headers[name]; ok {
			err := encoder.WriteField(hpack.HeaderField{Name: name, Value: value})
			if err != nil {
				return err
			}
		}
	}

	// Encode regular headers
	for name, value := range headers {
		if !strings.HasPrefix(name, ":") {
			err := encoder.WriteField(regularHeaderField(strings.ToLower(name), value))
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// DecodeHeaderFields decodes one complete HPACK block in wire order. Use the
// same converter for successive blocks on the same compression context.
func (c *Converter) DecodeHeaderFields(data []byte) ([]hpack.HeaderField, error) {
	return c.decoder.DecodeFull(data)
}

// DecodeHeaders exposes the last value per name for compatibility.
// Use DecodeHeaderFields when a name can occur more than once.
func (c *Converter) DecodeHeaders(data []byte) (map[string]string, error) {
	fields, err := c.DecodeHeaderFields(data)
	if err != nil {
		return nil, err
	}
	return headerFieldsToMap(fields), nil
}

// ParseHTTP11Request parses a raw HTTP/1.1 request (public for debugging)
func (c *Converter) ParseHTTP11Request(rawRequest []byte) (*Request, error) {
	return c.parseHTTP11Request(rawRequest, true)
}

// parseHTTP11Request parses an HTTP/1.1-style raw request
func (c *Converter) parseHTTP11Request(raw []byte, copyBody bool) (*Request, error) {
	source := bytes.NewReader(raw)
	reader := bufio.NewReader(source)
	offset := func() int { return len(raw) - source.Len() - reader.Buffered() }

	// Parse request line
	requestLine, err := reader.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("failed to read request line: %w", err)
	}

	requestLine = strings.TrimSpace(requestLine)
	parts := strings.Fields(requestLine)
	if len(parts) < 2 {
		return nil, fmt.Errorf("invalid request line: %s", requestLine)
	}

	method := parts[0]
	target, err := http2target.Parse(method, parts[1])
	if err != nil {
		return nil, err
	}

	// Parse headers
	tp := textproto.NewReader(reader)
	headStart := offset()
	mimeHeaders, err := tp.ReadMIMEHeader()
	if err != nil && err != io.EOF {
		return nil, fmt.Errorf("failed to read headers: %w", err)
	}
	headEnd := offset()

	headers := make(map[string]string)
	for name, values := range mimeHeaders {
		headers[name] = values[0] // Compatibility lookup uses the first value.
	}

	explicitTarget := target.Authority != ""
	if !explicitTarget {
		target.Authority = headers["Host"]
		if target.Authority == "" {
			target.Authority = "localhost"
		}
		// Standalone conversion defaults to HTTPS. The network client can
		// supply the scheme from its transport options.
		target.Scheme = "https"
	}

	// Read body
	var body []byte
	var trailers []hpack.HeaderField
	if encodings := mimeHeaders.Values("Transfer-Encoding"); len(encodings) > 0 && len(parts) >= 3 && strings.HasPrefix(parts[2], "HTTP/1.") {
		if len(encodings) != 1 || !strings.EqualFold(encodings[0], "chunked") || len(mimeHeaders.Values("Content-Length")) != 0 {
			return nil, fmt.Errorf("unsupported HTTP transfer framing")
		}
		body, err = io.ReadAll(httputil.NewChunkedReader(reader))
		if err != nil {
			return nil, fmt.Errorf("reading chunked body: %w", err)
		}
		tailStart := offset()
		tail, err := tp.ReadMIMEHeader()
		if err != nil {
			return nil, fmt.Errorf("reading request trailers: %w", err)
		}
		tailEnd := offset()
		if _, err = reader.Peek(1); err != io.EOF {
			return nil, fmt.Errorf("unexpected data after request trailers")
		}
		trailers = orderedRequestFields(raw[tailStart:tailEnd], tail)
		for _, field := range trailers {
			if !httpguts.ValidTrailerHeader(field.Name) || !httpguts.ValidHeaderFieldName(field.Name) {
				return nil, fmt.Errorf("invalid trailer field %q", field.Name)
			}
			if !httpguts.ValidHeaderFieldValue(field.Value) {
				return nil, fmt.Errorf("invalid trailer value for %q", field.Name)
			}
		}
	} else {
		// Bytes prefetched while parsing headers still belong to the body.
		body = raw[headEnd:len(raw):len(raw)]
		if copyBody {
			body = bytes.Clone(body)
		}
	}

	return &Request{
		explicitTarget: explicitTarget,
		Method:         method,
		Path:           target.Path,
		Authority:      target.Authority,
		Scheme:         target.Scheme,
		Headers:        headers,
		Body:           body, Trailers: trailers,
		RawText: raw, headerFields: orderedRequestFields(raw[headStart:headEnd], mimeHeaders),
	}, nil
}

// Keep textproto's validation and folding while restoring the order between
// different names. Each physical field start consumes the next parsed value.
func orderedRequestFields(block []byte, parsed textproto.MIMEHeader) []hpack.HeaderField {
	fields := make([]hpack.HeaderField, 0, len(parsed))
	for len(block) > 0 {
		line, rest, _ := bytes.Cut(block, []byte{'\n'})
		block = rest
		if len(line) == 0 || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		name, _, ok := bytes.Cut(line, []byte{':'})
		if !ok {
			continue
		}
		key := textproto.CanonicalMIMEHeaderKey(string(name))
		if values := parsed[key]; len(values) > 0 {
			fields = append(fields, regularHeaderField(strings.ToLower(key), values[0]))
			parsed[key] = values[1:]
		}
	}
	return fields
}

// isConnectionSpecificHeader checks if a header is connection-specific
func (c *Converter) isConnectionSpecificHeader(name string) bool {
	connectionHeaders := []string{
		"connection",
		"keep-alive",
		"proxy-connection",
		"transfer-encoding",
		"upgrade",
	}

	for _, h := range connectionHeaders {
		if name == h {
			return true
		}
	}

	return false
}

// headerFieldsToMap converts HPACK header fields to a map
func headerFieldsToMap(fields []hpack.HeaderField) map[string]string {
	headers := make(map[string]string, len(fields))
	for _, field := range fields {
		headers[field.Name] = field.Value
	}
	return headers
}

// normalizeHeaderName capitalizes header names for display
func (c *Converter) normalizeHeaderName(name string) string {
	return textproto.CanonicalMIMEHeaderKey(name)
}
