// Package rawhttp provides a high-performance, low-level HTTP client library
// for Go that supports both HTTP/1.1 and HTTP/2 protocols with raw socket-based
// communication and comprehensive features for fine-grained control.
package rawhttp

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/WhileEndless/go-rawhttp/pkg/buffer"
	"github.com/WhileEndless/go-rawhttp/pkg/client"
	"github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/http2"
	"github.com/WhileEndless/go-rawhttp/pkg/timing"
	"github.com/WhileEndless/go-rawhttp/pkg/transport"
	xhttp2 "golang.org/x/net/http2"
)

// Version is the current version of the rawhttp library
const Version = "1.1.0"

// GetVersion returns the current version of the library
func GetVersion() string {
	return Version
}

// Re-export key types for easier usage
type (
	// Options controls how the Sender establishes connections and reads responses.
	Options = client.Options

	// Response represents a parsed HTTP response.
	Response = client.Response

	// Buffer provides memory-efficient storage with disk spilling.
	Buffer = buffer.Buffer

	// Metrics captures detailed timing information for a request.
	Metrics = timing.Metrics

	// Error represents a structured error with context information.
	Error = errors.Error

	// TransportError is an alias for Error (transport error naming convention).
	TransportError = errors.TransportError

	// HTTP2Settings aliases the low-level HTTP/2 client options.
	HTTP2Settings = http2.Options

	// HTTP2TransportSettings configures Options.HTTP2Settings on a Sender.
	HTTP2TransportSettings = client.HTTP2Settings

	// PoolStats provides connection pool statistics
	PoolStats = transport.PoolStats

	// PoolConfig controls connection pool behavior (v2.1.0+)
	PoolConfig = transport.PoolConfig

	// HostPoolStats provides per-host pool statistics (v2.1.0+)
	HostPoolStats = transport.HostPoolStats

	// ProxyConfig contains upstream proxy configuration (v2.0.0+)
	ProxyConfig = client.ProxyConfig

	// ProxyError represents a proxy-specific error (v2.0.0+)
	ProxyError = errors.ProxyError
	// ProxyConnectStatusError contains the status from a rejected HTTP CONNECT.
	ProxyConnectStatusError = errors.ProxyConnectStatusError
)

// Re-export error types for convenience
const (
	ErrorTypeDNS        = errors.ErrorTypeDNS
	ErrorTypeConnection = errors.ErrorTypeConnection
	ErrorTypeTLS        = errors.ErrorTypeTLS
	ErrorTypeTimeout    = errors.ErrorTypeTimeout
	ErrorTypeProtocol   = errors.ErrorTypeProtocol
	ErrorTypeIO         = errors.ErrorTypeIO
	ErrorTypeValidation = errors.ErrorTypeValidation
	ErrorTypeProxy      = errors.ErrorTypeProxy // v2.0.0+
)

// Sender implements raw HTTP transport for both HTTP/1.1 and HTTP/2.
type Sender struct {
	lifetime    context.Context
	shutdown    context.CancelFunc
	closeOnce   sync.Once
	closeErr    error
	client      *client.Client
	http2Client *http2.Client
}

// DefaultHTTP2TransportSettings returns fresh Sender settings with the same
// advertised limits as a nil Options.HTTP2Settings.
func DefaultHTTP2TransportSettings() *HTTP2TransportSettings {
	opts := http2.DefaultOptions()
	return &HTTP2TransportSettings{
		MaxConcurrentStreams: opts.MaxConcurrentStreams,
		InitialWindowSize:    opts.InitialWindowSize,
		MaxFrameSize:         opts.MaxFrameSize,
		MaxHeaderListSize:    opts.MaxHeaderListSize,
		HeaderTableSize:      opts.HeaderTableSize,
		DisableServerPush:    opts.DisableServerPush,
		EnableCompression:    opts.EnableCompression,
	}
}

// NewSender returns a new Sender instance with HTTP/1.1 and HTTP/2 support.
func NewSender() *Sender {
	ctx, cancel := context.WithCancel(context.Background())
	return &Sender{lifetime: ctx, shutdown: cancel,
		client:      client.New(),
		http2Client: http2.NewClient(nil),
	}
}

// NewSenderWithPoolConfig returns a new Sender with custom pool configuration.
// Use this to control connection pooling behavior for HTTP/1.1 connections.
//
// Example:
//
//	sender := rawhttp.NewSenderWithPoolConfig(rawhttp.PoolConfig{
//	    MaxIdleConnsPerHost: 5,   // Keep up to 5 idle connections per host
//	    MaxConnsPerHost:     10,  // Limit to 10 total connections per host
//	    MaxIdleTime:         90 * time.Second,
//	})
func NewSenderWithPoolConfig(config PoolConfig) *Sender {
	ctx, cancel := context.WithCancel(context.Background())
	return &Sender{lifetime: ctx, shutdown: cancel,
		client:      client.NewWithPoolConfig(config),
		http2Client: http2.NewClient(nil),
	}
}

// DefaultPoolConfig returns the default pool configuration.
// Useful as a base for customization.
func DefaultPoolConfig() PoolConfig {
	return transport.DefaultPoolConfig()
}

// PoolStats returns HTTP/1.1 connection pool statistics.
// Note: HTTP/2 connection pooling uses separate mechanisms.
func (s *Sender) PoolStats() PoolStats {
	return s.client.PoolStats()
}

// HTTP2PoolStats returns a snapshot of the HTTP/2 connections pooled by Do.
func (s *Sender) HTTP2PoolStats() *http2.ConnectionPoolStats {
	return s.http2Client.GetPoolStats()
}

// ParseProxyURL is a convenience function that parses a proxy URL string
// into a ProxyConfig struct. This helper simplifies proxy configuration
// while still allowing access to advanced ProxyConfig features. Invalid input
// returns nil. Use ParseProxyURLChecked when the proxy is required.
//
// Supported formats:
//   - http://host:port
//   - https://host:port
//   - socks4://host:port
//   - socks5://host:port
//   - With authentication: scheme://user:pass@host:port
//
// Default ports: http=8080, https=443, socks4/socks5=1080
//
// Example:
//
//	opts := rawhttp.Options{
//	    Scheme: "https",
//	    Host:   "example.com",
//	    Port:   443,
//	    Proxy:  rawhttp.ParseProxyURL("socks5://user:pass@proxy.com:1080"),
//	}
//
// For advanced configuration, use ProxyConfig directly:
//
//	opts.Proxy = &rawhttp.ProxyConfig{
//	    Type:         "http",
//	    Host:         "proxy.com",
//	    Port:         8080,
//	    ConnTimeout:  5 * time.Second,
//	    ProxyHeaders: map[string]string{"X-Custom": "value"},
//	}
func ParseProxyURL(proxyURL string) *ProxyConfig {
	cfg, _ := ParseProxyURLChecked(proxyURL)
	return cfg
}

// ParseProxyURLChecked returns a validation error when proxyURL cannot be
// used. Error messages omit the input, which can contain credentials.
func ParseProxyURLChecked(proxyURL string) (*ProxyConfig, error) {
	return client.ParseProxyURL(proxyURL)
}

// Do executes the HTTP request using raw sockets.
// Automatically detects protocol from request or options.
func (s *Sender) Do(ctx context.Context, req []byte, opts Options) (*Response, error) {
	if s.lifetime.Err() != nil {
		return nil, net.ErrClosed
	}
	ctx, release := s.requestContext(ctx)
	defer release()
	// Detect protocol from request line or options
	protocol := s.detectProtocol(req, opts)
	switch protocol {
	case "http/1.0", "http/1.1", "http/2":
	default:
		return nil, errors.NewValidationError(fmt.Sprintf("unsupported HTTP protocol %q", opts.Protocol))
	}
	protocolExplicit := opts.Protocol != ""

	if protocol == "http/2" {
		// Convert client.Options to http2.Options
		http2Opts := s.convertToHTTP2Options(opts)
		http2Opts.ProtocolExplicit = protocolExplicit
		body, rawBuf := buffer.NewResponseBuffers(opts.BodyMemLimit)
		store := http2BodyStore{Buffer: body, omitRaw: opts.OmitHTTP2Raw, writer: opts.ResponseBodyWriter}
		http2Opts.ResponseBodyWriter = &store

		// Stale-connection retry loop (v2.2.0+), mirroring the HTTP/1.1 client.
		// When a reused HTTP/2 connection fails with a stale/closed error (server
		// closed it, sent GOAWAY, or stream IDs exhausted), the failing connection
		// has already been evicted from the pool, so retrying once transparently
		// opens a fresh connection.
		const maxH2Retries = 1
		var resp *http2.Response
		var err error
		for attempt := 0; attempt <= maxH2Retries; attempt++ {
			resp, err = s.http2Client.DoWithOptions(ctx, req, opts.Host, opts.Port, opts.Scheme, http2Opts)
			if err == nil {
				break
			}
			if resp != nil {
				response, storeErr := s.convertHTTP2Response(resp, &store, rawBuf)
				if resp.Incomplete {
					response.Incomplete = true
					err = stderrors.Join(ErrIncomplete, err)
				}
				return response, stderrors.Join(err, storeErr)
			}
			// A TLS handshake failure precedes HTTP/2 framing. Its cause may
			// contain arbitrary text from the caller's certificate verifier.
			if errors.GetErrorType(err) == errors.ErrorTypeTLS {
				return nil, err
			}
			method, _, _ := bytes.Cut(req, []byte(" "))
			safe := string(method) == "GET" || string(method) == "HEAD" || string(method) == "OPTIONS" || string(method) == "TRACE"
			if safe && ctx.Err() == nil && attempt < maxH2Retries && opts.RetryH2CUpgradeWithPriorKnowledge &&
				opts.Scheme == "http" && !http2Opts.HTTP2PriorKnowledge && rejectedH2CUpgradeStream(err) {
				http2Opts.HTTP2PriorKnowledge = true
				continue
			}
			if safe && ctx.Err() == nil && attempt < maxH2Retries && !opts.DisableStaleRetry && http2Opts.ReuseConnection && http2.IsStaleConnError(err) {
				continue
			}
			// DEF-16 (v2.1.4+): Enhanced protocol fallback logic
			// Fallback conditions:
			//   1. Protocol was auto-detected (not explicit) - always fallback
			//   2. Protocol was explicit BUT EnableProtocolFallback is true
			shouldFallback := !protocolExplicit || opts.EnableProtocolFallback
			if shouldFallback && ctx.Err() == nil && shouldFallbackToHTTP1(err) && (safe || stderrors.Is(err, http2.ErrUpgradeDeclined) || stderrors.Is(err, ErrHTTP2NotNegotiated)) {
				return s.client.Do(ctx, http1FallbackRequest(req), opts)
			}
			return nil, err
		}

		// Convert HTTP/2 response to common Response format
		return s.convertHTTP2Response(resp, &store, rawBuf)
	}

	// Use HTTP/1.1 client (default)
	return s.client.Do(ctx, req, opts)
}

// Convert the HTTP/2 input notation when sending the request on HTTP/1.1.
func http1FallbackRequest(req []byte) []byte {
	line, _, _ := bytes.Cut(req, []byte("\n"))
	fields := bytes.Fields(line)
	if len(fields) != 3 || !isHTTP2Version(fields[2]) {
		return req
	}
	offset := bytes.LastIndex(line, fields[2])
	const version = "HTTP/1.1"
	wire := make([]byte, 0, len(req)-len(fields[2])+len(version))
	wire = append(wire, req[:offset]...)
	wire = append(wire, version...)
	return append(wire, req[offset+len(fields[2]):]...)
}

func isHTTP2Version(version []byte) bool {
	return string(version) == "HTTP/2" || string(version) == "HTTP/2.0"
}

func rejectedH2CUpgradeStream(err error) bool {
	var goAway xhttp2.GoAwayError
	var reset xhttp2.StreamError
	var connErr xhttp2.ConnectionError
	return !stderrors.As(err, &reset) && !stderrors.As(err, &connErr) &&
		stderrors.As(err, &goAway) && goAway.ErrCode == xhttp2.ErrCodeNo && goAway.LastStreamID == 1
}

// shouldFallbackToHTTP1 uses protocol signals independent of diagnostic text.
func shouldFallbackToHTTP1(err error) bool {
	var reset xhttp2.StreamError
	var connectionCode xhttp2.ConnectionError
	if stderrors.As(err, &reset) {
		return reset.Code == xhttp2.ErrCodeHTTP11Required
	}
	if stderrors.As(err, &connectionCode) {
		return xhttp2.ErrCode(connectionCode) == xhttp2.ErrCodeHTTP11Required
	}

	var goAway xhttp2.GoAwayError
	if stderrors.As(err, &goAway) {
		return goAway.ErrCode == xhttp2.ErrCodeNo || goAway.ErrCode == xhttp2.ErrCodeHTTP11Required
	}
	var alpn *errors.HTTP2NegotiationError
	if stderrors.As(err, &alpn) {
		return transport.IsHTTP1ALPN(alpn.Selected)
	}
	return stderrors.Is(err, http2.ErrUpgradeDeclined)
}

// detectProtocol determines whether to use HTTP/1.1 or HTTP/2
func (s *Sender) detectProtocol(req []byte, opts Options) string {
	// Check options first - highest priority
	if opts.Protocol != "" {
		return strings.ToLower(opts.Protocol)
	}

	// If proxy is configured and protocol not specified, prefer HTTP/1.1
	// HTTP/2 with proxy support added in v2.0.3+, but HTTP/1.1 is safer default
	// for maximum proxy compatibility (some proxies don't handle HTTP/2 well)
	if opts.Proxy != nil {
		return "http/1.1"
	}

	// If TLSConfig.NextProtos is explicitly set without "h2", prefer HTTP/1.1
	// This respects user's intention to avoid HTTP/2
	if opts.TLSConfig != nil && opts.TLSConfig.NextProtos != nil {
		hasH2 := false
		for _, proto := range opts.TLSConfig.NextProtos {
			if proto == "h2" {
				hasH2 = true
				break
			}
		}
		if !hasH2 {
			// User explicitly excluded h2 from ALPN, use HTTP/1.1
			return "http/1.1"
		}
	}

	// Check request line for HTTP/2 indicator
	line, _, _ := bytes.Cut(req, []byte("\n"))
	fields := bytes.Fields(line)
	if len(fields) == 3 && isHTTP2Version(fields[2]) {
		return "http/2"
	}

	// Default to HTTP/1.1
	return "http/1.1"
}

// convertToHTTP2Options converts client.Options to http2.Options
func (s *Sender) convertToHTTP2Options(opts Options) *http2.Options {
	var h2opts *http2.Options

	if opts.HTTP2Settings == nil {
		// Create default HTTP/2 settings
		h2opts = http2.DefaultOptions()
	} else {
		// Convert client.HTTP2Settings to http2.Options
		// Copy field by field to maintain compatibility
		h2opts = &http2.Options{
			MaxConcurrentStreams: opts.HTTP2Settings.MaxConcurrentStreams,
			InitialWindowSize:    opts.HTTP2Settings.InitialWindowSize,
			MaxFrameSize:         opts.HTTP2Settings.MaxFrameSize,
			MaxHeaderListSize:    opts.HTTP2Settings.MaxHeaderListSize,
			HeaderTableSize:      opts.HTTP2Settings.HeaderTableSize,
			DisableServerPush:    opts.HTTP2Settings.DisableServerPush,
			EnableCompression:    opts.HTTP2Settings.EnableCompression,
		}
		// Copy Debug fields manually due to different struct tags
		h2opts.Debug.LogFrames = opts.HTTP2Settings.Debug.LogFrames
		h2opts.Debug.LogSettings = opts.HTTP2Settings.Debug.LogSettings
		h2opts.Debug.LogHeaders = opts.HTTP2Settings.Debug.LogHeaders
		h2opts.Debug.LogData = opts.HTTP2Settings.Debug.LogData
	}

	// Always override TLS settings from main options
	// This ensures TLS configuration is passed through to HTTP/2
	h2opts.MaxInformationalResponses = opts.MaxInformationalResponses
	h2opts.MaxResponseBodyBytes = opts.MaxResponseBodyBytes
	h2opts.CaptureMismatchedBody = opts.HTTP2CaptureMismatchedBody
	h2opts.DiscardResponseFrames = true
	h2opts.InsecureTLS = opts.InsecureTLS
	h2opts.TLSConfig = opts.TLSConfig
	h2opts.HTTP2PriorKnowledge = opts.HTTP2PriorKnowledge
	h2opts.DisableHealthPing = opts.DisableHTTP2HealthPing
	h2opts.ControlWriteTimeout = opts.HTTP2ControlWriteTimeout
	h2opts.ConnTimeout = opts.ConnTimeout
	h2opts.ConnectIP = opts.ConnectIP
	h2opts.CustomCACerts = opts.CustomCACerts
	h2opts.SNI = opts.SNI
	h2opts.DisableSNI = opts.DisableSNI

	// Pass client certificate configuration for mTLS
	h2opts.ClientCertPEM = opts.ClientCertPEM
	h2opts.ClientKeyPEM = opts.ClientKeyPEM
	h2opts.ClientCertFile = opts.ClientCertFile
	h2opts.ClientKeyFile = opts.ClientKeyFile

	// Pass SSL/TLS version control and cipher suites (v1.2.0+)
	h2opts.MinTLSVersion = opts.MinTLSVersion
	h2opts.MaxTLSVersion = opts.MaxTLSVersion
	h2opts.TLSRenegotiation = opts.TLSRenegotiation
	h2opts.CipherSuites = opts.CipherSuites

	// Pass proxy configuration (v2.0.3+)
	if opts.Proxy != nil {
		h2opts.Proxy = &http2.ProxyConfig{
			Type:               opts.Proxy.Type,
			Host:               opts.Proxy.Host,
			Port:               opts.Proxy.Port,
			Username:           opts.Proxy.Username,
			Password:           opts.Proxy.Password,
			ConnTimeout:        opts.Proxy.ConnTimeout,
			ProxyHeaders:       opts.Proxy.ProxyHeaders,
			TLSConfig:          opts.Proxy.TLSConfig,
			ResolveDNSViaProxy: opts.Proxy.ResolveDNSViaProxy,
		}
	}

	// Pass connection pooling setting (v2.0.3+)
	h2opts.ReuseConnection = opts.ReuseConnection

	// Pass per-request read timeout (v2.2.0+) so the HTTP/2 request goroutine can
	// bound how long it waits for response frames.
	h2opts.ReadTimeout = opts.ReadTimeout
	h2opts.WriteTimeout = opts.WriteTimeout

	// Pass protocol fallback setting (DEF-16, v2.1.4+)
	h2opts.EnableProtocolFallback = opts.EnableProtocolFallback

	return h2opts
}

// On a spill failure the final received frame can still be represented in Raw.
type http2BodyStore struct {
	*buffer.Buffer
	tail        []byte
	omitRaw     bool
	writer      io.Writer
	writerBytes int64
}

func (s *http2BodyStore) Write(data []byte) (int, error) {
	n, err := s.Buffer.Write(data)
	if err != nil && !s.omitRaw {
		s.tail = append(s.tail, data[n:]...)
	}
	if err == nil && n == len(data) && s.writer != nil {
		n, err = s.writer.Write(data)
		if n >= 0 && n <= len(data) {
			s.writerBytes += int64(n)
		}
	}
	return n, err
}

// A failed body open still allows the formatter to emit headers. Returning
// the failure at the body boundary also prevents emission of final trailers.
type unavailableBody struct{ cause error }

func (b unavailableBody) Read([]byte) (int, error) { return 0, b.cause }

// convertHTTP2Response converts HTTP/2 response to common Response format
func (s *Sender) convertHTTP2Response(resp *http2.Response, store *http2BodyStore, rawBuf *buffer.Buffer) (*Response, error) {
	body := store.Buffer
	var storeErr error
	if !store.omitRaw {
		reader, openErr := body.Reader()
		if openErr != nil {
			storeErr = s.http2Client.WriteResponseFrom(rawBuf, resp, unavailableBody{openErr})
			if !stderrors.Is(storeErr, openErr) {
				storeErr = stderrors.Join(openErr, storeErr)
			}
		} else {
			storeErr = stderrors.Join(s.http2Client.WriteResponseFrom(rawBuf, resp, io.MultiReader(reader, bytes.NewReader(store.tail))), reader.Close())
		}
		if storeErr != nil {
			storeErr = stderrors.Join(ErrIncomplete, storeErr)
		}
	}

	// Convert headers to HTTP/1.1 format
	headers := make(map[string][]string)
	for k, v := range resp.Headers {
		headers[k] = v
	}

	// Calculate body and raw sizes
	bodyBytes := body.Size()
	rawBytes := rawBuf.Size()

	// Generate status line
	var statusLine string
	if resp.Status != 0 {
		statusLine = fmt.Sprintf("HTTP/2 %d %s", resp.Status, resp.StatusText)
	}

	// Use metrics from HTTP/2 response if available, otherwise create minimal metrics
	var timingMetrics timing.Metrics
	var metricsPtr *timing.Metrics

	if resp.Metrics != nil {
		timingMetrics = *resp.Metrics
		metricsPtr = resp.Metrics
	} else {
		// Fallback: create minimal metrics with just TotalTime
		timingMetrics = timing.Metrics{
			TotalTime: resp.TotalTime,
		}
		metricsPtr = &timingMetrics
	}

	var interim []InformationalResponse
	for _, v := range resp.Informational {
		interim = append(interim, InformationalResponse{StatusCode: v.Status, StatusLine: fmt.Sprintf("HTTP/2 %d", v.Status), Headers: v.Headers})
	}
	return &Response{Informational: interim,
		Method:          resp.Method,
		StatusCode:      resp.Status,
		Trailers:        resp.Trailers,
		StatusLine:      statusLine,
		Headers:         headers,
		Body:            body,
		Incomplete:      storeErr != nil,
		Raw:             rawBuf,
		HTTPVersion:     resp.HTTPVersion,
		BodyBytes:       bodyBytes,
		BodyWriterBytes: store.writerBytes,
		RawBytes:        rawBytes,

		// Timing metrics (use from HTTP/2 response)
		Timings: timingMetrics,
		Metrics: metricsPtr,

		// Connection metadata
		ConnectedIP:        resp.ConnectedIP,
		ConnectedPort:      resp.ConnectedPort,
		NegotiatedProtocol: resp.NegotiatedProtocol,
		TLSVersion:         resp.TLSVersion,
		TLSCipherSuite:     resp.TLSCipherSuite,
		TLSServerName:      resp.TLSServerName,
		TLSALPN:            resp.NegotiatedProtocol,
		TLSChainVerified:   resp.TLSChainVerified,
		TLSResumed:         resp.TLSResumed,
		LocalAddr:          resp.LocalAddr,
		RemoteAddr:         resp.RemoteAddr,
		ConnectionID:       resp.ConnectionID,
		ConnectionReused:   resp.ConnectionReused,

		// Proxy metadata
		ProxyUsed: resp.ProxyUsed,
		ProxyType: resp.ProxyType,
		ProxyAddr: resp.ProxyAddr,
	}, storeErr
}

// NewBuffer creates a new buffer with the specified memory limit.
func NewBuffer(limit int64) *Buffer {
	return buffer.New(limit)
}

// IsTimeoutError checks if an error is a timeout error.
func IsTimeoutError(err error) bool {
	return errors.IsTimeoutError(err)
}

// IsTemporaryError checks if an error is temporary.
func IsTemporaryError(err error) bool {
	return errors.IsTemporaryError(err)
}

// GetErrorType returns the error type if it's a structured error.
func GetErrorType(err error) string {
	return string(errors.GetErrorType(err))
}

// DefaultOptions returns default options for common use cases.
func DefaultOptions(scheme, host string, port int) Options {
	return Options{
		Scheme:      scheme,
		Host:        host,
		Port:        port,
		ConnTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second,
	}
}

var ErrIncomplete = client.ErrIncomplete

// ErrResponseBodyLimit indicates a stored response exceeded MaxResponseBodyBytes.
var ErrResponseBodyLimit = client.ErrResponseBodyLimit

// ErrResponseContentLength identifies invalid or mismatched response Content-Length.
var ErrResponseContentLength = client.ErrResponseContentLength

// ErrStreamBodyLimit indicates a live response exceeded StreamMaxResponseBodyBytes.
var ErrStreamBodyLimit = client.ErrStreamBodyLimit

// HTTP2NegotiationError records the ALPN selection when a connection cannot use h2.
type HTTP2NegotiationError = errors.HTTP2NegotiationError

// ErrHTTP2NotNegotiated identifies a successful TLS handshake without h2 ALPN.
var ErrHTTP2NotNegotiated = errors.ErrHTTP2NotNegotiated

func (s *Sender) Close() error {
	s.closeOnce.Do(func() {
		s.shutdown()
		s.closeErr = stderrors.Join(s.client.Close(), s.http2Client.Close())
	})
	return s.closeErr
}

// DoRaw sends one HTTP/1 request and returns the unparsed response stream.
// Close the reader to release its dedicated connection.
func (s *Sender) DoRaw(ctx context.Context, request []byte, opts Options) (io.ReadCloser, error) {
	if s.lifetime.Err() != nil {
		return nil, net.ErrClosed
	}
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(s.lifetime, func() { cancel(net.ErrClosed) })
	body, err := s.client.DoRaw(ctx, request, opts)
	stop()
	if err != nil {
		cancel(nil)
		return nil, err
	}
	return &ownedStream{body, func() { cancel(nil) }}, nil
}

type ownedStream struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (s *ownedStream) Close() error { err := s.ReadCloser.Close(); s.cancel(); return err }

type PipelineConfig = client.PipelineConfig
type PipelineResult = client.PipelineResult
type PipelineClient = client.PipelineClient
type InformationalResponse = client.InformationalResponse

var ErrOutcomeUnknown = client.ErrOutcomeUnknown

// ErrResponseQueueLimit identifies a bounded HTTP/2 response queue failure.
var ErrResponseQueueLimit = http2.ErrResponseQueueLimit

func NewPipelineClient(opts Options, config PipelineConfig) (*PipelineClient, error) {
	return client.NewPipelineClient(opts, config)
}
