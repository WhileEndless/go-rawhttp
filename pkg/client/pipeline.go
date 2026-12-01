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

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/timing"
	"github.com/WhileEndless/go-rawhttp/pkg/transport"
	"golang.org/x/net/http/httpguts"
)

// PipelineConfig bounds one origin's persistent HTTP/1.1 connection.
type PipelineConfig struct {
	// RequireExactRequest rejects inputs that would require reserialization.
	RequireExactRequest bool
	// MaxRequestBytes bounds both the supplied and serialized request length. Zero disables it.
	MaxRequestBytes int64
	MaxInFlight     int
	QueueSize       int
}
type PipelineResult struct {
	Response *Response
	Err      error
}

// ErrOutcomeUnknown means the request may have reached the peer.
var ErrOutcomeUnknown = errors.New("request sent without a complete response")

const (
	pipelineQueued uint32 = iota
	pipelineWriting
	pipelineCanceled
)

type pipelineCall struct {
	ctx        context.Context
	data       []byte
	method     string
	exclusive  bool
	closeAfter bool
	result     chan PipelineResult
	once       sync.Once
	state      atomic.Uint32
	timer      *timing.Timer
}

func (c *pipelineCall) finish(resp *Response, err error) {
	delivered := false
	c.once.Do(func() {
		delivered = true
		state := c.state.Load()
		if state != pipelineWriting {
			// The FIFO entry can outlive its caller while an earlier response stalls.
			c.data = nil
		}
		if err == nil {
			// A complete response resolves the request outcome even if the
			// caller canceled while its writer accepted the final payload.
			err = c.ctx.Err()
		} else if state == pipelineWriting {
			err = errors.Join(ErrOutcomeUnknown, err)
		}
		c.result <- PipelineResult{resp, rawerrors.WithContextCause(c.ctx, err)}
	})
	if !delivered && resp != nil {
		resp.Close()
	}
}

type PipelineClient struct {
	admission       sync.RWMutex
	client          *Client
	opts            Options
	depth           int
	requireExact    bool
	maxRequestBytes int64
	queue           chan *pipelineCall
	queueSlots      chan struct{} // reserved before allocating request copies, released on dequeue
	ctx             context.Context
	cancel          context.CancelFunc
	done            chan struct{}
}

// NewPipelineClient starts a bounded queue for a fixed origin. Treat the TLS
// and proxy settings supplied at construction as immutable until Close.
func NewPipelineClient(opts Options, config PipelineConfig) (*PipelineClient, error) {
	if opts.Host == "" || opts.Port < 1 || opts.Port > 65535 || (opts.Scheme != "http" && opts.Scheme != "https") || (opts.Protocol != "" && opts.Protocol != "http/1.1") {
		return nil, rawerrors.NewValidationError("pipeline requires an HTTP/1.1 origin")
	}
	if config.MaxInFlight < 0 || config.QueueSize < 0 || config.MaxRequestBytes < 0 {
		return nil, rawerrors.NewValidationError("invalid pipeline capacity")
	}
	if config.MaxInFlight == 0 {
		config.MaxInFlight = 4
	}
	if config.QueueSize == 0 {
		config.QueueSize = 64
	}
	ctx, cancel := context.WithCancel(context.Background())
	opts.ReuseConnection = false
	opts.HTTP1CaptureMismatchedBody = false
	p := &PipelineClient{client: New(), opts: opts, depth: config.MaxInFlight, requireExact: config.RequireExactRequest, maxRequestBytes: config.MaxRequestBytes, queue: make(chan *pipelineCall, config.QueueSize), queueSlots: make(chan struct{}, config.QueueSize), ctx: ctx, cancel: cancel, done: make(chan struct{})}
	go p.run()
	return p, nil
}

// An origin-form request can keep its original representation
// when the header block and body agree on exactly one message boundary.
func preservePipelineRequest(req *http.Request, data []byte) bool {
	if !strings.HasPrefix(req.RequestURI, "/") {
		return false
	}
	head, body, ok := bytes.Cut(data, []byte("\r\n\r\n"))
	if !ok {
		return false
	}
	lines := strings.Split(string(head), "\r\n")
	if lines[0] != req.Method+" "+req.RequestURI+" HTTP/1.1" {
		return false
	}
	var host, length, chunked bool
	for _, line := range lines[1:] {
		name, value, ok := strings.Cut(line, ":")
		if !ok || !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
			return false
		}
		switch strings.ToLower(name) {
		case "host":
			if host || req.Host == "" {
				return false
			}
			host = true
		case "content-length":
			if length || strings.Trim(value, " \t") != strconv.FormatInt(req.ContentLength, 10) {
				return false
			}
			length = true
		case "transfer-encoding":
			if chunked || !strings.EqualFold(strings.Trim(value, " \t"), "chunked") {
				return false
			}
			chunked = true
		}
	}
	if !host {
		return false
	}
	if chunked {
		return !length && len(req.TransferEncoding) == 1 && req.TransferEncoding[0] == "chunked" && validPipelineChunks(body, req.Trailer)
	}
	return len(req.TransferEncoding) == 0 && int64(len(body)) == req.ContentLength && (length || len(body) == 0)
}

// Bound the encoded request while http.Request.Write is producing it.
type pipelineRequestBuffer struct {
	data  []byte
	limit int64
}

func (b *pipelineRequestBuffer) Write(p []byte) (int, error) {
	if b.limit > 0 && int64(len(p)) > b.limit-int64(len(b.data)) {
		return 0, errors.New("serialized pipeline request exceeds MaxRequestBytes")
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

func (p *PipelineClient) submit(ctx context.Context, data []byte) *pipelineCall {
	call := &pipelineCall{ctx: ctx, timer: timing.NewTimer(), result: make(chan PipelineResult, 1)}
	if p.ctx.Err() != nil {
		call.finish(nil, net.ErrClosed)
		return call
	}
	if err := ctx.Err(); err != nil {
		call.finish(nil, err)
		return call
	}
	if p.maxRequestBytes > 0 && int64(len(data)) > p.maxRequestBytes {
		call.finish(nil, rawerrors.NewValidationError("pipeline request exceeds MaxRequestBytes"))
		return call
	}
	// Reserve space before parsing or cloning. A blocked producer then holds
	// only its caller-owned input even when many goroutines submit at once.
	select {
	case p.queueSlots <- struct{}{}:
	case <-ctx.Done():
		call.finish(nil, ctx.Err())
		return call
	case <-p.ctx.Done():
		call.finish(nil, net.ErrClosed)
		return call
	}
	queued := false
	defer func() {
		if !queued {
			call.data = nil
			<-p.queueSlots
		}
	}()
	reader := bufio.NewReader(bytes.NewReader(data))
	req, err := http.ReadRequest(reader)
	if err != nil {
		call.finish(nil, invalidHTTP1Request(err))
		return call
	}
	defer req.Body.Close()
	if req.Proto != "HTTP/1.1" || req.Method == "CONNECT" || req.Header.Get("Expect") != "" || req.Header.Get("Upgrade") != "" || headerToken(req.Header, "Connection", "upgrade") {
		call.finish(nil, rawerrors.NewValidationError("unsupported pipeline request"))
		return call
	}
	if preservePipelineRequest(req, data) {
		call.data = bytes.Clone(data)
		_, err = io.Copy(io.Discard, req.Body)
	} else {
		if p.requireExact {
			call.finish(nil, rawerrors.NewValidationError("pipeline request requires reserialization"))
			return call
		}
		wire := pipelineRequestBuffer{limit: p.maxRequestBytes}
		err = req.Write(&wire)
		call.data = wire.data
	}
	if err == nil {
		if _, errPeek := reader.ReadByte(); errPeek != io.EOF {
			err = fmt.Errorf("expected one request")
		}
	}
	if err != nil {
		call.finish(nil, invalidHTTP1Request(err))
		return call
	}
	call.method = req.Method
	call.closeAfter = req.Close
	call.exclusive = !safeMethod(req.Method) || req.Close
	p.admission.RLock()
	defer p.admission.RUnlock()
	if p.ctx.Err() != nil {
		call.finish(nil, net.ErrClosed)
		return call
	}
	select {
	case <-ctx.Done():
		call.finish(nil, ctx.Err())
	case <-p.ctx.Done():
		call.finish(nil, net.ErrClosed)
	case p.queue <- call:
		queued = true
	}
	return call
}

func (p *PipelineClient) wait(call *pipelineCall) PipelineResult {
	var err error
	select {
	case r := <-call.result:
		return r
	case <-call.ctx.Done():
		err = call.ctx.Err()
	case <-p.ctx.Done():
		err = net.ErrClosed
	}
	// Once writing starts, the socket cancellation interrupts I/O and the
	// worker returns any response bytes it has already received.
	if call.state.CompareAndSwap(pipelineQueued, pipelineCanceled) {
		call.finish(nil, err)
	}
	return <-call.result
}

// Do enqueues one complete request. Concurrent callers share the connection.
func (p *PipelineClient) Do(ctx context.Context, data []byte) (*Response, error) {
	result := p.wait(p.submit(ctx, data))
	return result.Response, result.Err
}

// DoBatch submits requests in input order and returns one result per index.
func (p *PipelineClient) DoBatch(ctx context.Context, requests [][]byte) []PipelineResult {
	calls := make([]*pipelineCall, len(requests))
	for i, data := range requests {
		calls[i] = p.submit(ctx, data)
	}
	results := make([]PipelineResult, len(calls))
	for i, call := range calls {
		results[i] = p.wait(call)
	}
	return results
}
func (p *PipelineClient) Close() error { p.cancel(); <-p.done; return nil }

type flight struct {
	call *pipelineCall
	stop func() bool
}
type pipelineRead struct {
	resp *Response
	err  error
	keep bool
}

// A TLS callback can initiate shutdown. Let the queue worker stop while the
// connect goroutine retains ownership of any socket it has not handed over.
func (p *PipelineClient) connect(call *pipelineCall) (net.Conn, *transport.ConnectionMetadata, error) {
	type dialResult struct {
		conn net.Conn
		meta *transport.ConnectionMetadata
		err  error
	}
	ctx, cancel := context.WithCancel(call.ctx)
	defer cancel()
	ready := make(chan dialResult)
	go func() {
		conn, meta, err := p.client.transport.Connect(ctx, p.opts.transportConfig(), call.timer)
		select {
		case ready <- dialResult{conn, meta, err}:
		case <-p.ctx.Done():
			if conn != nil {
				conn.Close()
			}
		}
	}()
	select {
	case r := <-ready:
		return r.conn, r.meta, r.err
	case <-p.ctx.Done():
		return nil, nil, net.ErrClosed
	}
}

// run owns writes and the FIFO. Only the head of the FIFO may read a response.
func (p *PipelineClient) run() {
	defer close(p.done)
	defer func() {
		p.admission.Lock()
		defer p.admission.Unlock()
		for len(p.queue) > 0 {
			call := <-p.queue
			<-p.queueSlots
			call.finish(nil, net.ErrClosed)
		}
	}()
	defer p.client.Close()
	var conn net.Conn
	var reader *bufio.Reader
	var meta *transport.ConnectionMetadata
	var flights []flight
	var held *pipelineCall
	var reading chan pipelineRead
	var stopRead context.CancelCauseFunc
	var stopSocket func() bool
	reused := false
	closeSocket := func() {
		if conn != nil {
			stopSocket()
			conn.Close()
			conn = nil
		}
		reused = false
	}
	defer closeSocket()
	failFlights := func(err error) {
		for _, f := range flights {
			f.stop()
			f.call.finish(nil, err)
		}
		flights = nil
	}
	for {
		if len(flights) > 0 && reading == nil && p.ctx.Err() == nil {
			call := flights[0].call
			timer := call.timer
			resp := newResponse(p.opts, call.method, meta)
			resp.ConnectionReused = reused
			reused = true
			ch := make(chan pipelineRead)
			reading = ch
			readCtx := call.ctx
			if p.opts.ResponseBodyWriter != nil {
				readCtx, stopRead = context.WithCancelCause(call.ctx)
			}
			go func(sock net.Conn, r *bufio.Reader) {
				keep := true
				err := p.client.readResponse(readCtx, r, sock, resp, p.opts, timer, &keep, nil)
				resp.BodyBytes = resp.Body.Size()
				resp.RawBytes = resp.Raw.Size()
				resp.Timings = timer.GetMetrics()
				if err != nil && resp.RawBytes != 0 {
					resp.Incomplete = true
					err = errors.Join(ErrIncomplete, err)
				}
				// On shutdown the worker closes the socket and releases the
				// remaining flights. Publish this response once user I/O returns.
				select {
				case ch <- pipelineRead{resp, err, keep}:
				case <-p.ctx.Done():
					if err != nil {
						err = errors.Join(net.ErrClosed, err)
					}
					call.finish(resp, err)
				}
			}(conn, reader)
		}
		if held != nil && p.ctx.Err() == nil && (len(flights) == 0 || !held.exclusive) {
			call := held
			held = nil
			if err := call.ctx.Err(); err != nil {
				call.finish(nil, err)
				continue
			}
			if conn == nil {
				var err error
				conn, meta, err = p.connect(call)
				if err != nil {
					call.finish(nil, err)
					continue
				}
				sock := conn
				stopSocket = context.AfterFunc(p.ctx, func() { sock.Close() })
				reader = bufio.NewReader(sock)
			}
			sock := conn

			if p.ctx.Err() != nil {
				call.finish(nil, net.ErrClosed)
				continue
			}
			if err := call.ctx.Err(); err != nil {
				call.finish(nil, err)
				continue
			}
			if !call.state.CompareAndSwap(pipelineQueued, pipelineWriting) {
				continue
			}
			stop := context.AfterFunc(call.ctx, func() { sock.Close() })
			err := p.client.sendRequest(sock, call.data, p.opts.WriteTimeout)
			call.data = nil
			if err != nil {
				stop()
				call.finish(nil, err)
				sock.Close()
				if len(flights) == 0 {
					closeSocket()
				}
				continue
			}
			flights = append(flights, flight{call, stop})
			continue
		}
		var input <-chan *pipelineCall
		if held == nil && len(flights) < p.depth && (len(flights) == 0 || !flights[len(flights)-1].call.exclusive) {
			input = p.queue
		}
		select {
		case <-p.ctx.Done():
			if stopRead != nil {
				stopRead(net.ErrClosed)
			}
			closeSocket()
			if reading != nil {
				flights[0].stop()
				flights = flights[1:]
			}
			failFlights(net.ErrClosed)
			if held != nil {
				held.finish(nil, net.ErrClosed)
			}
			return
		case held = <-input:
			<-p.queueSlots
		case r := <-reading:
			if stopRead != nil {
				stopRead(nil)
				stopRead = nil
			}
			reading = nil
			f := flights[0]
			flights[0] = flight{} // Release the completed context while the pipeline is idle.
			flights = flights[1:]
			stopped := f.stop()
			if r.err != nil && p.ctx.Err() != nil {
				r.err = errors.Join(net.ErrClosed, r.err)
			}
			f.call.finish(r.resp, r.err)
			if r.err != nil || !r.keep || !stopped || f.call.closeAfter || (len(flights) == 0 && reader.Buffered() > 0) {
				closeSocket()
				failFlights(net.ErrClosed)
			}
		}
	}
}
