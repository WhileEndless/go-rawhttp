package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/WhileEndless/go-rawhttp/internal/streamrequest"
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/timing"
)

// ErrStreamBodyLimit indicates that a live response exceeded the caller's byte budget.
var ErrStreamBodyLimit = errors.New("stream response body exceeds configured limit")

// DoStream performs one structured request. The HTTP transport owns req.Body.
func (c *Client) DoStream(req *http.Request, opts Options) (*http.Response, error) {
	if err := streamrequest.Validate(req, opts.Protocol); err != nil {
		return nil, streamrequest.Reject(req, err)
	}
	req, hintFailure := limitStreamInformationalResponses(req, opts.MaxInformationalResponses)
	hasUpload := req.Body != nil && req.Body != http.NoBody
	var cancelRead context.CancelCauseFunc
	if hasUpload || opts.StreamBodyReadTimeout > 0 || opts.StreamMaxResponseBodyBytes > 0 {
		var ctx context.Context
		ctx, cancelRead = context.WithCancelCause(req.Context())
		req = req.WithContext(ctx)
	}
	cfg := opts.transportConfig()
	cfg.Scheme = req.URL.Scheme
	cfg.HTTP2 = opts.Protocol == "http/2"
	cfg.AllowHTTP1ALPN = cfg.HTTP2 && cfg.Scheme == "https" && opts.EnableProtocolFallback
	cfg.ReuseConnection = false
	dial := func(ctx context.Context, _, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		target := cfg
		target.Host = host
		target.Port, err = strconv.Atoi(port)
		if err != nil {
			return nil, err
		}
		// net/http detaches its dial context so a reusable connection can
		// outlive one request. This transport belongs to a single exchange.
		dialCtx, cancel := context.WithCancel(req.Context())
		stop := context.AfterFunc(ctx, cancel)
		defer func() { stop(); cancel() }()
		conn, _, err := c.transport.Connect(dialCtx, target, timing.NewTimer())
		return conn, err
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(!cfg.HTTP2 || cfg.AllowHTTP1ALPN)
	protocols.SetHTTP2(cfg.HTTP2 && cfg.Scheme == "https")
	protocols.SetUnencryptedHTTP2(cfg.HTTP2 && cfg.Scheme == "http")
	tr := &http.Transport{
		Protocols:              protocols,
		DialContext:            dial,
		DialTLSContext:         dial,
		DisableCompression:     true,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: int64(opts.StreamMaxResponseHeaderBytes),
		ResponseHeaderTimeout:  opts.ReadTimeout,
		ExpectContinueTimeout:  opts.expectContinueWait(),
	}
	var upload *streamingUploadBody
	if hasUpload {
		// HTTP/1 can wait for its upload goroutine before closing the body.
		// A source blocked in Read needs Close to release that goroutine.
		closeSource := sync.OnceValue(req.Body.Close)
		stop := context.AfterFunc(req.Context(), func() { closeSource() })
		upload = &streamingUploadBody{
			Reader:      req.Body,
			ctx:         req.Context(),
			closeSource: closeSource,
			stopCancel:  stop,
			remaining:   req.ContentLength,
			knownLength: req.ContentLength > 0,
		}
		req.Body = upload
	}
	resp, err := tr.RoundTrip(req)
	// An origin can return headers while the canceled upload is unwinding.
	if err == nil && req.Context().Err() != nil {
		err = errors.Join(req.Context().Err(), resp.Body.Close())
	}
	if err != nil {
		err = rawerrors.WithContextCause(req.Context(), hintFailure.withCause(err))
		if cancelRead != nil {
			cancelRead(nil)
		}
		if rawerrors.GetErrorType(err) == "" && rawerrors.IsTimeoutError(err) {
			err = &rawerrors.Error{
				Type: rawerrors.ErrorTypeTimeout, Op: "roundtrip", Message: "streaming request timed out before response headers",
				Cause: err, Timestamp: time.Now(),
			}
		}
		if closeErr := upload.cleanupError(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return nil, err
	}
	if resp.Body == http.NoBody && upload == nil {
		if cancelRead != nil {
			cancelRead(nil)
		}
	} else if upgraded, ok := resp.Body.(io.ReadWriteCloser); ok && resp.StatusCode == http.StatusSwitchingProtocols {
		if cancelRead != nil {
			resp.Body = &streamUpgradeBody{ReadWriteCloser: upgraded, close: sync.OnceValue(func() error {
				defer cancelRead(nil)
				err := upgraded.Close()
				if closeErr := upload.cleanupError(); closeErr != nil {
					return errors.Join(err, closeErr)
				}
				return err
			})}
		}
	} else {
		body := &streamingResponseBody{
			ReadCloser: resp.Body, ctx: req.Context(), cancelRead: cancelRead,
			timeout: opts.StreamBodyReadTimeout, upload: upload,
		}
		resp.Body = body
		if opts.StreamMaxResponseBodyBytes > 0 {
			resp.Body = &limitedStreamBody{streamingResponseBody: body, remaining: opts.StreamMaxResponseBodyBytes}
		}
	}
	return resp, nil
}

// httptrace normally composes hooks and keeps only the old hook's return
// value. Install a copy with one wrapper so a limit failure takes precedence.
func limitStreamInformationalResponses(req *http.Request, remaining uint32) (*http.Request, *informationalTraceFailure) {
	var trace httptrace.ClientTrace
	if original := httptrace.ContextClientTrace(req.Context()); original != nil {
		trace = *original
	}
	failure := limitInformationalTrace(&trace, remaining, "too many streaming informational responses")
	if failure == nil {
		return req, nil
	}
	return req.WithContext(streamTraceContext{
		Context: req.Context(),
		trace:   httptrace.WithClientTrace(context.Background(), &trace),
	}), failure
}

// Preserve the caller's cancellation, deadline and request values.
type streamTraceContext struct {
	context.Context
	trace context.Context
}

func (ctx streamTraceContext) Value(key any) any {
	if value := ctx.trace.Value(key); value != nil {
		return value
	}
	return ctx.Context.Value(key)
}

// Stop defective sources before they can spin a transport goroutine or pass
// an impossible slice bound to the HTTP writer.
type streamingUploadBody struct {
	io.Reader
	ctx         context.Context
	closeSource func() error
	stopCancel  func() bool
	remaining   int64
	knownLength bool // a non-nil body with ContentLength zero has unknown length
}

func (body *streamingUploadBody) Close() error {
	body.stopCancel()
	body.closeSource()
	// The HTTP transport treats the upload's Close result as a write error.
	// Keep source cleanup errors available independently of request completion.
	return nil
}

func (body *streamingUploadBody) cleanupError() error {
	if body == nil {
		return nil
	}
	body.stopCancel()
	if err := body.closeSource(); err != nil {
		return rawerrors.NewIOError("closing streaming upload body", err)
	}
	return nil
}

func (body *streamingUploadBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// One extra byte suffices to diagnose an oversized source.
	if body.knownLength && body.remaining < int64(len(p)) {
		p = p[:body.remaining+1]
	}
	for range 100 {
		if err := body.ctx.Err(); err != nil {
			return 0, rawerrors.WithContextCause(body.ctx, err)
		}
		n, err := body.Reader.Read(p)
		if n < 0 || n > len(p) {
			invalid := rawerrors.NewValidationError(fmt.Sprintf("invalid upload reader count %d for buffer length %d", n, len(p)))
			invalid.Cause = err
			return 0, rawerrors.WithContextCause(body.ctx, invalid)
		}
		if body.knownLength && int64(n) > body.remaining {
			invalid := rawerrors.NewValidationError("upload body exceeds declared ContentLength")
			if err != io.EOF {
				invalid.Cause = err
			}
			return 0, rawerrors.WithContextCause(body.ctx, invalid)
		}
		// Close interrupts a blocked source. Its final Read may still return data.
		if stopped := body.ctx.Err(); stopped != nil {
			if err != nil && err != io.EOF {
				return 0, rawerrors.WithContextCause(body.ctx, rawerrors.NewIOError("reading upload body", err))
			}
			return 0, rawerrors.WithContextCause(body.ctx, stopped)
		}
		if body.knownLength {
			body.remaining -= int64(n)
			if err == io.EOF && body.remaining > 0 {
				err = io.ErrUnexpectedEOF
			}
		}
		if err != nil && err != io.EOF {
			return n, rawerrors.NewIOError("reading upload body", err)
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
	return 0, rawerrors.NewIOError("reading upload body", io.ErrNoProgress)
}

type streamUpgradeBody struct {
	io.ReadWriteCloser
	close func() error
}

func (b *streamUpgradeBody) Close() error {
	return b.close()
}

type streamingResponseBody struct {
	io.ReadCloser
	ctx        context.Context
	closed     atomic.Bool
	closeOnce  sync.Once
	closeErr   error
	cancelRead context.CancelCauseFunc
	timeout    time.Duration
	upload     *streamingUploadBody
}

func (body *streamingResponseBody) Close() error {
	body.closeOnce.Do(func() {
		body.closed.Store(true)
		if body.cancelRead != nil {
			body.cancelRead(nil)
		}
		if err := body.ReadCloser.Close(); err != nil {
			body.closeErr = rawerrors.NewIOError("closing streaming response body", err)
		}
		if closeErr := body.upload.cleanupError(); closeErr != nil {
			body.closeErr = errors.Join(body.closeErr, closeErr)
		}
	})
	return body.closeErr
}

const closedStreamingRead = "reading closed streaming response body"

func (body *streamingResponseBody) Read(p []byte) (int, error) {
	if body.closed.Load() {
		return 0, closedResponseReadError(closedStreamingRead, nil)
	}
	var timer *time.Timer
	var expired chan struct{}
	if body.timeout > 0 && len(p) > 0 {
		expired = make(chan struct{})
		timer = time.AfterFunc(body.timeout, func() {
			failure := rawerrors.NewTimeoutError("reading streaming response body", body.timeout)
			failure.Cause = context.DeadlineExceeded
			body.cancelRead(failure)
			close(expired)
		})
	}
	n, err := body.ReadCloser.Read(p)
	if timer != nil && !timer.Stop() {
		<-expired
		// Cancellation of a blocked transport read can surface as EOF.
		// Preserve the timer outcome and any bytes returned by that read.
		if err == nil || err == io.EOF {
			err = context.Cause(body.ctx)
		}
	}
	if err != nil && body.closed.Load() {
		return n, closedResponseReadError(closedStreamingRead, err)
	}
	if err == nil || err == io.EOF {
		return n, err
	}
	return n, responseReadError("reading streaming response body", rawerrors.WithContextCause(body.ctx, errors.Join(ErrIncomplete, err)))
}

func closedResponseReadError(operation string, err error) error {
	if err == io.EOF {
		err = nil
	}
	return rawerrors.NewIOError(operation, errors.Join(net.ErrClosed, err))
}

func responseReadError(operation string, err error) error {
	if rawerrors.GetErrorType(err) != "" {
		return err
	}
	failure := rawerrors.NewIOError(operation, err)
	if rawerrors.IsTimeoutError(err) {
		failure.Type = rawerrors.ErrorTypeTimeout
	}
	return failure
}

// At the boundary one more read distinguishes a complete message, including
// its trailers, from an oversized message or a transport error.
type limitedStreamBody struct {
	*streamingResponseBody
	mu        sync.Mutex
	remaining int64
	limitErr  error
}

func (b *limitedStreamBody) Read(p []byte) (int, error) {
	if b.closed.Load() {
		return 0, closedResponseReadError(closedStreamingRead, nil)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed.Load() {
		return 0, closedResponseReadError(closedStreamingRead, nil)
	}
	if b.limitErr != nil {
		return 0, b.limitErr
	}
	if len(p) == 0 {
		return 0, nil
	}
	if b.remaining > 0 {
		n, err := b.streamingResponseBody.Read(p[:min(int64(len(p)), b.remaining)])
		b.remaining -= int64(n)
		return n, err
	}
	var probe [1]byte
	n, err := b.streamingResponseBody.Read(probe[:])
	if n == 0 {
		return 0, err
	}
	if b.closed.Load() {
		if errors.Is(err, net.ErrClosed) {
			return 0, err
		}
		return 0, closedResponseReadError(closedStreamingRead, err)
	}
	if err == io.EOF {
		err = nil
	}
	b.limitErr = rawerrors.NewIOError("reading streaming response body", errors.Join(ErrStreamBodyLimit, ErrIncomplete, err))
	b.cancelRead(b.limitErr)
	return 0, b.limitErr
}
