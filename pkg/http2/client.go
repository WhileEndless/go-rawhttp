package http2

import (
	"bytes"
	"context"
	"crypto/tls"
	stderrors "errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/WhileEndless/go-rawhttp/internal/responsebody"
	"github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/timing"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// ErrResponseBodyLimit indicates that an HTTP/2 response exceeded its body budget.
var ErrResponseBodyLimit = responsebody.ErrLimit

// Client is an HTTP/2 client implementation
type Client struct {
	transport       *Transport
	converter       *Converter
	streamManager   *StreamManager
	streamProcessor *StreamProcessor
	options         *Options
}

// NewClient creates a new HTTP/2 client
func NewClient(opts *Options) *Client {
	if opts == nil {
		opts = DefaultOptions()
	}

	streamManager := NewStreamManager(opts.MaxConcurrentStreams)

	return &Client{
		transport:       NewTransport(opts),
		converter:       NewConverter(),
		streamManager:   streamManager,
		streamProcessor: NewStreamProcessor(streamManager),
		options:         opts,
	}
}

// Do performs an HTTP/2 request using HTTP/1.1-style raw request format
// Deprecated: Use DoWithOptions instead to pass TLS configuration
func (c *Client) Do(ctx context.Context, rawRequest []byte, host string, port int, scheme string) (*Response, error) {
	return c.DoWithOptions(ctx, rawRequest, host, port, scheme, c.options)
}

// Preserve the failed transport stage when the dialer already identified it.
func connectionError(host string, port int, err error) error {
	if errors.GetErrorType(err) != "" {
		return err
	}
	var lookup *net.DNSError
	if stderrors.As(err, &lookup) {
		return errors.NewDNSError(lookup.Name, err)
	}
	if !stderrors.Is(err, context.Canceled) && errors.IsTimeoutError(err) {
		return &errors.Error{
			Type: errors.ErrorTypeTimeout, Op: "connect",
			Host: host, Port: port, Addr: net.JoinHostPort(host, strconv.Itoa(port)),
			Message: "HTTP/2 connection setup timed out", Cause: err, Timestamp: time.Now(),
		}
	}
	return errors.NewConnectionError(host, port, err)
}

// DoWithOptions performs an HTTP/2 request with custom options
func (c *Client) DoWithOptions(ctx context.Context, rawRequest []byte, host string, port int, scheme string, opts *Options) (*Response, error) {
	if err := contextFailure(ctx); err != nil {
		return nil, connectionError(host, port, err)
	}
	if opts == nil {
		opts = c.options
	}

	// Start timing
	timer := timing.NewTimer()

	// Parse the raw request
	request, err := c.converter.parseHTTP11Request(rawRequest, false)
	if err != nil {
		return nil, errors.NewProtocolError("parsing request", err)
	}

	// Override scheme and authority if provided
	if !request.explicitTarget && scheme != "" {
		request.Scheme = scheme
	}
	if !request.explicitTarget && request.Headers["Host"] == "" && host != "" {
		request.Authority = net.JoinHostPort(host, strconv.Itoa(port))
	}

	// Connect to server (connection will be reused if pooling enabled)
	timer.StartTCP()
	conn, reused, err := c.transport.connect(ctx, host, port, scheme, opts)
	if err != nil {
		return nil, connectionError(host, port, err)
	}
	timer.EndTCP()

	// Without pooling, the connection is single-use: close it (and its read loop)
	// when we're done.
	if !opts.canReuseConnection() {
		defer conn.Close()
	}

	// Atomically allocate the stream ID, register it, and write the request frames.
	// HTTP/2 requires new streams to be opened in strictly increasing stream-ID order,
	// so ID allocation and the HEADERS write must happen under the same writeMu
	// critical section; otherwise concurrent requests could interleave (lower ID after
	// higher), which the server rejects with PROTOCOL_ERROR.
	timer.StartTTFB()
	stream, err := c.openRequestStream(ctx, conn, request, nil, opts.WriteTimeout, opts.DiscardResponseFrames)
	if err != nil {
		return nil, err
	}
	defer c.unregisterStream(conn, stream)

	var upload func(context.Context) error
	if len(request.Body) > 0 || len(request.Trailers) > 0 {
		upload = func(uploadCtx context.Context) error {
			return c.sendBody(uploadCtx, conn, stream, request.Body, opts.WriteTimeout)
		}
	}
	stream.responseTimer = timer
	response, err := c.exchange(ctx, conn, stream, opts, upload)
	fillResponseMetadata(response, conn, scheme, reused, timer)
	return response, err
}

// DoFrames sends raw frames directly (advanced usage)
func (c *Client) DoFrames(ctx context.Context, frames []Frame, host string, port int, scheme string) (*Response, error) {
	timer := timing.NewTimer()
	// Get stream ID from first frame
	if len(frames) == 0 {
		return nil, errors.NewValidationError("no frames provided")
	}

	head, ok := frames[0].(*HeadersFrame)
	if !ok || head == nil || head.StreamId == 0 || head.StreamId > maxClientStreamID || head.StreamId%2 == 0 {
		return nil, errors.NewValidationError("DoFrames requires opening HEADERS with an odd 31-bit stream ID")
	}
	for _, frame := range frames[1:] {
		switch f := frame.(type) {
		case *HeadersFrame:
			if f != nil && f.StreamId == head.StreamId {
				continue
			}
		case *DataFrame:
			if f != nil && f.StreamId == head.StreamId {
				continue
			}
		}
		return nil, errors.NewValidationError("DoFrames requires HEADERS and DATA frames for one stream")
	}

	// Connect to server
	timer.StartTCP()
	conn, reused, err := c.transport.connect(ctx, host, port, scheme, c.options)
	if err != nil {
		return nil, connectionError(host, port, err)
	}
	timer.EndTCP()
	if !c.options.canReuseConnection() {
		defer conn.Close()
	}

	timer.StartTTFB()
	stream, err := c.openRequestStream(ctx, conn, &Request{Method: head.pseudoHeader(":method")}, head, c.options.WriteTimeout, c.options.DiscardResponseFrames)
	if err != nil {
		return nil, err
	}
	defer c.unregisterStream(conn, stream)
	stream.responseTimer = timer
	var upload func(context.Context) error
	if len(frames) > 1 {
		upload = func(ctx context.Context) error {
			for _, frame := range frames[1:] {
				if data, ok := frame.(*DataFrame); ok {
					if err := c.sendData(ctx, conn, stream, data, c.options.WriteTimeout); err != nil {
						return err
					}
					continue
				}
				if err := conn.writeMu.lockStream(ctx, stream); err != nil {
					return err
				}
				release := conn.writeDeadline(ctx, c.options.WriteTimeout)
				err := c.sendFrameLocked(conn, frame)
				release()
				conn.writeMu.Unlock()
				if err != nil {
					conn.fail(err)
					return err
				}
			}
			return nil
		}
	}
	response, err := c.exchange(ctx, conn, stream, c.options, upload)
	fillResponseMetadata(response, conn, scheme, reused, timer)
	return response, err
}

type responseComplete struct {
	request context.Context
}

func (*responseComplete) Error() string { return "HTTP/2 response complete" }

// exchange reads the response while the upload can still be waiting for send credit.
func (c *Client) exchange(ctx context.Context, conn *Connection, stream *Stream, opts *Options, upload func(context.Context) error) (*Response, error) {
	readCtx := ctx
	var uploadDone chan error
	var stopUpload context.CancelCauseFunc
	if upload != nil {
		var uploadCtx context.Context
		uploadCtx, stopUpload = context.WithCancelCause(ctx)
		uploadDone = make(chan error, 1)
		var failRead context.CancelCauseFunc
		readCtx, failRead = context.WithCancelCause(ctx)
		defer failRead(nil)
		go func() {
			err := upload(uploadCtx)
			if err != nil && uploadCtx.Err() == nil {
				// Socket failures already wake the reader, which drains queued
				// response frames before reporting the connection error.
				select {
				case <-conn.closedCh:
				case <-stream.rejected:
				default:
					failRead(err)
				}
			}
			uploadDone <- err
		}()
	}
	response, err := c.readResponse(readCtx, conn, stream, opts)
	if stopUpload != nil {
		if err == nil {
			stopUpload(&responseComplete{request: ctx})
		} else {
			stopUpload(nil)
		}
		uploadErr := <-uploadDone
		if uploadErr != nil {
			if err == nil {
				conn.resetStream(stream, http2.ErrCodeCancel, opts)
			} else if uploadErr != context.Canceled && !containsUploadError(err, uploadErr) {
				err = stderrors.Join(err, uploadErr)
			}
		}
	}
	// A completed END_STREAM and caller cancellation can both be observed,
	// including when the response writer cancels while accepting the last DATA.
	if err == nil {
		err = ctx.Err()
	}
	return response, errors.WithContextCause(ctx, err)
}

func containsUploadError(err, uploadErr error) bool {
	if failure, ok := uploadErr.(*errors.Error); ok {
		// Library errors match by category with errors.Is. The two
		// operations can fail with different errors in the same category.
		var reported *errors.Error
		return stderrors.As(err, &reported) && reported == failure
	}
	return stderrors.Is(err, uploadErr)
}

// maxClientStreamID is the largest valid client-initiated (odd) stream ID (2^31-1).
const maxClientStreamID = 1<<31 - 1

// openStream atomically allocates the next client stream ID, registers a stream
// with a frame inbox, and writes the request frames — all under conn.writeMu so the
// HEADERS that opens the stream is written in strictly increasing stream-ID order
// (an HTTP/2 requirement). It returns a stale-classified error if the connection is
// already dead, its stream IDs are exhausted, or a frame write fails (so the caller
// can retry on a fresh connection).
func (c *Client) openStream(ctx context.Context, conn *Connection, request *Request, timeout time.Duration) (*Stream, error) {
	return c.openRequestStream(ctx, conn, request, nil, timeout, false)
}

// first is the caller-provided opening HEADERS, or nil for automatic allocation.
func (c *Client) openRequestStream(ctx context.Context, conn *Connection, request *Request, first *HeadersFrame, timeout time.Duration, mergeData bool) (*Stream, error) {
	conn.mu.Lock()
	conn.LastActivity = time.Now()
	conn.openingStreams++
	conn.mu.Unlock()
	defer func() {
		conn.mu.Lock()
		conn.openingStreams--
		conn.lastPoolUse = time.Now()
		conn.mu.Unlock()
	}()

	for {
		if err := conn.writeMu.lockContext(ctx); err != nil {
			return nil, err
		}
		conn.mu.Lock()
		if err := conn.goAwayErr; err != nil {
			conn.mu.Unlock()
			conn.writeMu.Unlock()
			return nil, err
		}
		if conn.NextStreamID > maxClientStreamID {
			drained := len(conn.Streams) == 0
			conn.mu.Unlock()
			conn.writeMu.Unlock()
			c.transport.removeConnection(conn)
			err := wrapStaleHTTP2Error("stream alloc", errStreamIDExhausted)
			if drained {
				conn.fail(err)
			}
			return nil, err
		}
		if first != nil && first.StreamId < conn.NextStreamID {
			conn.mu.Unlock()
			conn.writeMu.Unlock()
			return nil, errors.NewValidationError(fmt.Sprintf("HTTP/2 stream ID %d is already used or skipped", first.StreamId))
		}
		limit, limited := conn.PeerSettings[http2.SettingMaxConcurrentStreams]
		active := len(conn.Streams)
		if conn.upgradeStreamOpen {
			active++
		}
		if conn.Closed || !limited || uint32(active) < limit {
			break
		}
		if conn.streamChanged == nil {
			conn.streamChanged = make(chan struct{})
		}
		changed := conn.streamChanged
		conn.mu.Unlock()
		conn.writeMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, contextFailure(ctx)
		case <-conn.closedCh:
		case <-changed:
		}
	}
	if conn.Closed {
		err := conn.connErr
		conn.mu.Unlock()
		conn.writeMu.Unlock()
		if err == nil {
			err = wrapStaleHTTP2Error("connect", errConnClosed)
		}
		return nil, err
	}
	streamID := conn.NextStreamID
	if first != nil {
		streamID = first.StreamId
	}
	conn.NextStreamID = streamID + 2
	if streamID == maxClientStreamID {
		conn.notifyStreamWaitersLocked()
	}
	stream := &Stream{
		ID:             streamID,
		State:          StateOpen,
		Request:        request,
		WindowSize:     65535,
		PeerWindowSize: int32(conn.PeerSettings[http2.SettingInitialWindowSize]),
		receiveWindow:  uint32(conn.WindowSize),
		inbox:          newFrameInbox(uint32(conn.WindowSize), conn.Settings[http2.SettingMaxHeaderListSize], mergeData),
		rejected:       make(chan struct{}),
		peerDone:       make(chan struct{}),
		receiveDone:    make(chan struct{}),
		done:           make(chan struct{}),
	}
	conn.Streams[streamID] = stream
	conn.streamsCreated++
	conn.mu.Unlock()

	if first == nil {
		first = c.converter.requestFrames(request, streamID)[0].(*HeadersFrame)
	}
	release := conn.writeDeadline(ctx, timeout)
	err := c.sendFrameLocked(conn, first)
	release()
	if err != nil {
		// A partial header block cannot be resumed safely on this connection.
		if ctx.Err() != nil {
			err = contextFailure(ctx)
		}
		// The read loop can close the socket after receiving GOAWAY while
		// this goroutine is writing HEADERS. Preserve the peer's decision
		// when it excluded this stream.
		conn.mu.RLock()
		goAwayErr := conn.goAwayErr
		conn.mu.RUnlock()
		var peer http2.GoAwayError
		if stderrors.As(goAwayErr, &peer) && streamID > peer.LastStreamID {
			err = stderrors.Join(goAwayErr, err)
		}
		conn.fail(err)
		conn.writeMu.Unlock()
		c.unregisterStream(conn, stream)
		c.transport.removeConnection(conn)
		return nil, err
	}
	conn.writeMu.Unlock()
	return stream, nil
}

// notifyStreamWaitersLocked wakes requests waiting for peer capacity.
func (conn *Connection) notifyStreamWaitersLocked() {
	if conn.streamChanged != nil {
		close(conn.streamChanged)
		conn.streamChanged = nil
	}
}

// unregisterStream releases a stream: it closes done (so the read loop never blocks
// routing to a finished stream) and removes it from the connection's stream table
// (preventing unbounded growth on long-lived reused connections).
func (c *Client) unregisterStream(conn *Connection, stream *Stream) {
	close(stream.done)
	conn.mu.Lock()
	delete(conn.Streams, stream.ID)
	drained := len(conn.Streams) == 0
	if drained {
		conn.lastPoolUse = time.Now()
	}
	retirementErr := conn.goAwayErr
	if retirementErr == nil && conn.NextStreamID > maxClientStreamID {
		retirementErr = errStreamIDExhausted
	}
	conn.notifyStreamWaitersLocked()
	conn.mu.Unlock()
	if drained && retirementErr != nil {
		conn.fail(retirementErr)
	}
}

// Bound both the wait for a concurrent writer and the reset frame write.
func (conn *Connection) resetStream(stream *Stream, code http2.ErrCode, opts *Options) {
	if writeStopped(stream.peerDone) || !stream.resetHandled.CompareAndSwap(false, true) {
		return
	}
	stream.endReceive()
	var timeout time.Duration
	if opts != nil {
		timeout = opts.WriteTimeout
	}
	if err := conn.controlWrite("writing HTTP/2 stream reset", timeout, stream.peerDone, func() error {
		return conn.Framer.WriteRSTStream(stream.ID, code)
	}); err != nil {
		conn.fail(err)
	}
}

// Acknowledge only bytes consumed by the response reader. Connection credit
// is independent, so peers can use it to serve other streams.
func (conn *Connection) acknowledgeStreamData(ctx context.Context, stream *Stream, size uint32, opts *Options) {
	stream.receiveCredit += size
	if stream.receiveCredit < conn.receiveCreditThreshold() || stream.receiveEnded.Load() {
		return
	}
	timeout := effectiveControlWriteTimeout(conn.controlWriteTimeout)
	if opts != nil && opts.WriteTimeout > 0 {
		timeout = opts.WriteTimeout
	}
	writeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := conn.writeMu.lockUntil(writeCtx, stream.receiveDone); err != nil {
		if stream.receiveEnded.Load() {
			stream.receiveCredit = 0
		} else if ctx.Err() == nil {
			conn.fail(wrapStaleHTTP2Error("window update", controlWriteFailure("writing HTTP/2 stream credit", timeout, err)))
		}
		return
	}
	if !stream.receiveEnded.Load() && !conn.isClosed() {
		release := conn.writeDeadline(writeCtx, timeout)
		// Publish the credit before sending. The peer may use it as soon as
		// the frame reaches the wire, while the read loop is already active.
		conn.mu.Lock()
		stream.receiveWindow += stream.receiveCredit
		conn.mu.Unlock()
		err := conn.Framer.WriteWindowUpdate(stream.ID, stream.receiveCredit)
		release()
		if err != nil {
			conn.fail(wrapStaleHTTP2Error("window update", controlWriteFailure("writing HTTP/2 stream credit", timeout, err)))
		}
	}
	conn.writeMu.Unlock()
	stream.receiveCredit = 0
}

// sendFrameLocked writes a single frame. The caller MUST already hold conn.writeMu.
func (c *Client) sendFrameLocked(conn *Connection, frame Frame) error {
	switch f := frame.(type) {
	case *HeadersFrame:
		if conn.Encoder == nil {
			return fmt.Errorf("connection encoder not initialized")
		}
		return writeHeaderBlock(conn.Framer, conn.Encoder, conn.EncoderBuf, f, conn.peerFrameSize())

	case *DataFrame:
		// Send DATA frame
		return f.writeTo(conn.Framer)

	default:
		return fmt.Errorf("unsupported frame type: %T", frame)
	}
}

// expectedBodyLength returns a decimal length or an empty string when
// unspecified. Keeping digits avoids integer overflow in HEAD metadata.
func expectedBodyLength(method string, status int, values []string) (string, error) {
	if method == http.MethodConnect && status/100 == 2 {
		return "", nil
	}
	length, err := responsebody.ContentLength(values)
	if err != nil {
		return "", err
	}
	if method == "HEAD" || status == 204 || status == 205 || status == 304 {
		return "0", nil
	}
	return length, nil
}

// applyHeaderBlock keeps field values scoped to their original response block.
func (r *Response) applyHeaderBlock(status string, fields map[string][]string, ordered []hpack.HeaderField, endStream bool, maxHints uint32) error {
	order := make([]string, 0, len(ordered))
	for _, field := range ordered {
		if _, present := fields[field.Name]; present {
			order = append(order, field.Name)
		}
	}
	if r.Status != 0 {
		if !endStream || status != "" || r.Trailers != nil {
			return errors.NewProtocolError("invalid HTTP/2 trailers", nil)
		}
		for name := range fields {
			if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidTrailerHeader(name) || isConnectionSpecificHeader(name) {
				return errors.NewProtocolError("invalid HTTP/2 trailer field", nil)
			}
		}
		r.Trailers, r.trailerOrder = fields, order
		return nil
	}
	code, err := strconv.Atoi(status)
	if err != nil || len(status) != 3 || code < 100 || code > 599 || code == 101 {
		return errors.NewProtocolError("invalid HTTP/2 status", err)
	}
	if code < 200 {
		if uint64(len(r.Informational)) >= uint64(maxHints) {
			return errors.NewProtocolError("too many informational responses", nil)
		}
		if endStream {
			return errors.NewProtocolError("invalid informational response", nil)
		}
		r.Informational = append(r.Informational, InformationalResponse{Status: code, Headers: fields, fieldOrder: order})
		return nil
	}
	r.Status = code
	r.StatusText = getStatusText(code)
	r.Headers, r.headerOrder = fields, order
	return nil
}

// readResponse assembles the response for a stream by consuming frame events that
// the connection's read loop routes into the stream inbox. The per-request read
// timeout applies to each wait for another frame, so an idle
// pooled connection is never torn down for lack of a request.
func (c *Client) readResponse(ctx context.Context, conn *Connection, stream *Stream, opts *Options) (result *Response, readErr error) {
	response := &Response{
		StreamID:    stream.ID,
		Headers:     make(map[string][]string),
		FrameStats:  &FrameStats{},
		HTTPVersion: "HTTP/2",
	}

	maxHints := uint32(32)
	if opts != nil && opts.MaxInformationalResponses != 0 {
		maxHints = opts.MaxInformationalResponses
	}
	keepFrames := opts == nil || !opts.DiscardResponseFrames
	captureMismatch := opts != nil && opts.CaptureMismatchedBody
	var expected string
	var received int64
	var lengthHeaderErr error
	complete := false

	// Keep received header blocks even if the final response never arrives.
	defer func() {
		if captureMismatch {
			lengthErr := lengthHeaderErr
			if lengthErr == nil {
				lengthErr = responsebody.LengthMismatch("HTTP/2", expected, received, complete)
			}
			if lengthErr != nil {
				if readErr == nil {
					conn.resetStream(stream, http2.ErrCodeProtocol, opts)
					readErr = lengthErr
				} else {
					readErr = stderrors.Join(readErr, lengthErr)
				}
			}
		}
		if readErr != nil && (response.Status != 0 || len(response.Informational) > 0) {
			if stderrors.Is(readErr, io.EOF) {
				readErr = stderrors.Join(io.ErrUnexpectedEOF, readErr)
			}
			result = response
		}
		if result != nil && readErr != nil {
			result.Incomplete = true
		}
	}()
	if stream.Request != nil {
		response.Method = stream.Request.Method
	}
	invalidResponse := func(message string, cause error) error {
		conn.resetStream(stream, http2.ErrCodeProtocol, opts)
		return errors.NewProtocolError(message, cause)
	}
	remaining := int64(-1)
	if opts != nil && opts.MaxResponseBodyBytes > 0 {
		remaining = opts.MaxResponseBodyBytes
	}
	var timer *time.Timer
	var timeoutC <-chan time.Time
	if opts != nil && opts.ReadTimeout > 0 {
		timer = time.NewTimer(opts.ReadTimeout)
		defer timer.Stop()
		timeoutC = timer.C
	}
	resetTimer := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(opts.ReadTimeout)
	}

	// Observe cancellation from the previous frame's application writer
	// before choosing another already-buffered DATA event.
	for ctx.Err() == nil {
		var ev frameEvent
		select {
		case <-ctx.Done():
			continue

		case <-timeoutC:
			// A silent stream can share a healthy connection with active peers.
			conn.resetStream(stream, http2.ErrCodeCancel, opts)
			return nil, errors.NewTimeoutError("reading response", opts.ReadTimeout)

		case <-stream.rejected:
			if event, ok := stream.inbox.pop(); ok {
				ev = event
			} else {
				return nil, stream.rejectedErr
			}

		case <-conn.closedCh:
			// EOF can follow END_STREAM before this goroutine is scheduled.
			// Consume events already routed in wire order before reporting EOF.
			if event, ok := stream.inbox.pop(); ok {
				ev = event
			} else {
				select {
				case <-stream.rejected:
					return nil, stream.rejectedErr
				default:
				}
				conn.mu.RLock()
				err := conn.connErr
				conn.mu.RUnlock()
				if err == nil {
					err = wrapStaleHTTP2Error("connection closed", errConnClosed)
				}
				return nil, err
			}
		case <-stream.inbox.ready:
			var ok bool
			ev, ok = stream.inbox.pop()
			if !ok {
				continue
			}
		}

		switch ev.kind {
		case fkHeaders:
			if stream.responseTimer != nil && response.FrameStats.FramesReceived == 0 {
				stream.responseTimer.EndTTFB()
			}
			response.FrameStats.FramesReceived++
			if keepFrames {
				response.Frames = append(response.Frames, &HeadersFrame{
					StreamId: stream.ID,
					Headers:  headerFieldsToMap(ev.headers), Fields: ev.headers,
					Priority:   ev.priority,
					EndStream:  ev.endStream,
					EndHeaders: true,
				})
			}
			var status string
			fields := make(map[string][]string)
			for _, field := range ev.headers {
				if response.Status == 0 && field.Name == ":status" {
					status = field.Value
				} else if response.Status != 0 || !strings.HasPrefix(field.Name, ":") {
					fields[field.Name] = append(fields[field.Name], field.Value)
				}
			}
			awaitingFinal := response.Status == 0
			if err := response.applyHeaderBlock(status, fields, ev.headers, ev.endStream, maxHints); err != nil {
				conn.resetStream(stream, http2.ErrCodeProtocol, opts)
				return nil, err
			}
			if awaitingFinal && response.Status != 0 {
				var err error
				expected, err = expectedBodyLength(response.Method, response.Status, fields["content-length"])
				if err != nil {
					lengthHeaderErr = responsebody.LengthError("invalid HTTP/2 response length", err)
					if !captureMismatch {
						conn.resetStream(stream, http2.ErrCodeProtocol, opts)
						return response, lengthHeaderErr
					}
				}
			}

		case fkData:
			if response.Status == 0 {
				return nil, invalidResponse("HTTP/2 data before final headers", nil)
			}
			received += int64(len(ev.data))
			complete = ev.endStream
			data, bodyErr := responsebody.Prefix(ev.data, remaining)
			if remaining >= 0 {
				remaining -= int64(len(data))
			}
			response.FrameStats.FramesReceived += max(1, ev.frames)
			if keepFrames && bodyErr == nil {
				response.Frames = append(response.Frames, &DataFrame{
					StreamId:  stream.ID,
					Data:      ev.data,
					Padded:    ev.padded,
					PadLength: ev.padLength,
					EndStream: ev.endStream,
				})
			}
			// Padding and an empty END_STREAM have no body bytes to deliver.
			if len(data) > 0 && opts != nil && opts.ResponseBodyWriter != nil {
				n, err := opts.ResponseBodyWriter.Write(data[:len(data):len(data)])
				if n < 0 || n > len(data) {
					n = 0
					err = stderrors.Join(io.ErrShortWrite, err)
				} else if err == nil && n != len(data) {
					err = io.ErrShortWrite
				}
				response.BodyWriterBytes += int64(n)
				if err != nil {
					bodyErr = stderrors.Join(bodyErr, errors.NewIOError("writing HTTP/2 response body", err))
				}
			} else {
				response.Body = append(response.Body, data...)
			}
			if bodyErr != nil {
				conn.resetStream(stream, http2.ErrCodeCancel, opts)
				return response, bodyErr
			}
			if !ev.endStream && ev.flowBytes > 0 {
				conn.acknowledgeStreamData(ctx, stream, ev.flowBytes, opts)
			}

		case fkStreamErr:
			if !stderrors.Is(ev.err, ErrResponseQueueLimit) {
				response.FrameStats.FramesReceived++
				conn.resetStream(stream, ev.errCode, opts)
			}
			return nil, ev.err

		case fkRST:
			response.FrameStats.FramesReceived++
			if keepFrames {
				response.Frames = append(response.Frames, receivedResetFrame(stream.ID, ev.flags, ev.errCode))
			}
			if ev.err != nil {
				return nil, ev.err
			}
			return nil, peerResetError(stream.ID, ev.errCode, nil)

		}
		if !captureMismatch && (ev.kind == fkData || ev.endStream) {
			if err := responsebody.LengthMismatch("HTTP/2", expected, received, ev.endStream); err != nil {
				conn.resetStream(stream, http2.ErrCodeProtocol, opts)
				return response, err
			}
		}
		if ev.endStream {
			complete = true
			return response, nil
		}
		// The next frame wait starts after local storage and application writes.
		resetTimer()
	}
	conn.resetStream(stream, http2.ErrCodeCancel, opts)
	if ctx.Err() == context.DeadlineExceeded {
		return nil, &errors.Error{Type: errors.ErrorTypeTimeout, Op: "reading response", Cause: contextFailure(ctx), Timestamp: time.Now()}
	}
	if cause := context.Cause(ctx); cause != context.Canceled {
		return nil, cause
	}
	return nil, errors.NewProtocolError("context cancelled", ctx.Err())
}

func fillResponseMetadata(response *Response, conn *Connection, scheme string, reused bool, timer *timing.Timer) {
	if response == nil {
		return
	}
	metrics := timer.GetMetrics()
	response.Metrics = &metrics
	response.TotalTime = metrics.TotalTime
	response.ConnectionReused = reused
	response.ConnectionID = conn.id
	if conn.Conn != nil {
		if local := conn.Conn.LocalAddr(); local != nil {
			response.LocalAddr = local.String()
		}
		if remoteAddr := conn.Conn.RemoteAddr(); remoteAddr != nil {
			response.RemoteAddr = remoteAddr.String()
			if tcpAddr, ok := remoteAddr.(*net.TCPAddr); ok {
				response.ConnectedIP = tcpAddr.IP.String()
				response.ConnectedPort = tcpAddr.Port
			}
		}
	}

	// Get TLS information if this is an HTTPS connection
	if scheme == "https" {
		if tlsConn, ok := conn.Conn.(*tls.Conn); ok {
			state := tlsConn.ConnectionState()

			// TLS Version
			response.TLSVersion = getTLSVersionString(state.Version)

			// Cipher Suite
			response.TLSCipherSuite = tls.CipherSuiteName(state.CipherSuite)

			// Negotiated Protocol (ALPN)
			response.NegotiatedProtocol = state.NegotiatedProtocol

			// Server Name (SNI)
			response.TLSServerName = state.ServerName
			response.TLSChainVerified = conn.chainVerified
			response.TLSResumed = state.DidResume
		}
	}

	response.ProxyUsed = conn.proxyAddress != ""
	response.ProxyType = conn.proxyType
	response.ProxyAddr = conn.proxyAddress
}

// getTLSVersionString converts TLS version constant to string
func getTLSVersionString(version uint16) string {
	switch version {
	case tls.VersionTLS10:
		return "TLS 1.0"
	case tls.VersionTLS11:
		return "TLS 1.1"
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS13:
		return "TLS 1.3"
	case tls.VersionSSL30:
		return "SSL 3.0"
	default:
		return fmt.Sprintf("Unknown (0x%04x)", version)
	}
}

// Close closes the HTTP/2 client
func (c *Client) Close() error {
	return c.transport.Close()
}

// GetPoolStats returns HTTP/2 connection pool statistics (DEF-5).
// This provides visibility into connection reuse, active streams, and pool health.
// Returns stats from pool regardless of client-level options, since per-request
// ReuseConnection may have been used.
func (c *Client) GetPoolStats() *ConnectionPoolStats {
	return c.transport.GetPoolStats()
}

// Helper functions

func convertPriority(p *PriorityParam) http2.PriorityParam {
	if p == nil {
		return http2.PriorityParam{}
	}
	return http2.PriorityParam{
		StreamDep: p.StreamDependency,
		Exclusive: p.Exclusive,
		Weight:    p.Weight,
	}
}

// FormatResponse formats an HTTP/2 response as HTTP/1.1-style text
func (c *Client) FormatResponse(resp *Response) []byte {
	var buf bytes.Buffer
	_ = c.WriteFormattedResponse(&buf, resp)
	return buf.Bytes()
}

// WriteFormattedResponse writes the text representation directly to dst.
func (c *Client) WriteFormattedResponse(dst io.Writer, resp *Response) error {
	return c.WriteResponseFrom(dst, resp, bytes.NewReader(resp.Body))
}

// WriteResponseFrom formats response headers and trailers around a separately stored body.
func (c *Client) WriteResponseFrom(dst io.Writer, resp *Response, body io.Reader) error {
	// Response fields are authoritative even for a partial response, where
	// validation may have stopped before recording the corresponding frame.
	var frames []Frame
	appendHeaders := func(status int, fields map[string][]string, order []string) {
		h := &HeadersFrame{}
		if status != 0 {
			h.Fields = append(h.Fields, hpack.HeaderField{Name: ":status", Value: strconv.Itoa(status)})
		}
		seen := make(map[string]int, len(fields))
		for _, name := range order {
			index := seen[name]
			if values := fields[name]; index < len(values) {
				h.Fields = append(h.Fields, hpack.HeaderField{Name: name, Value: values[index]})
				seen[name]++
			}
		}
		// New values or manually constructed maps have no recorded position.
		for _, name := range slices.Sorted(maps.Keys(fields)) {
			for _, value := range fields[name][seen[name]:] {
				h.Fields = append(h.Fields, hpack.HeaderField{Name: name, Value: value})
			}
		}
		frames = append(frames, h)
	}
	for _, info := range resp.Informational {
		appendHeaders(info.Status, info.Headers, info.fieldOrder)
	}
	if resp.Status != 0 {
		appendHeaders(resp.Status, resp.Headers, resp.headerOrder)
	}

	if resp.Trailers != nil {
		appendHeaders(0, resp.Trailers, resp.trailerOrder)
	}
	return c.converter.writeFramesText(dst, frames, false, body)
}

func getStatusText(code int) string {
	if text := http.StatusText(code); text != "" {
		return text
	}
	return "Unknown"
}
