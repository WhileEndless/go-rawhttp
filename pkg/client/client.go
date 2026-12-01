// Package client provides the main HTTP client API.
package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	stderrors "errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/WhileEndless/go-rawhttp/internal/connstate"
	"github.com/WhileEndless/go-rawhttp/internal/responsebody"
	"github.com/WhileEndless/go-rawhttp/pkg/buffer"
	"github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/timing"
	"github.com/WhileEndless/go-rawhttp/pkg/transport"
	"golang.org/x/net/http/httpguts"
)

// ErrResponseBodyLimit indicates a stored response exceeded MaxResponseBodyBytes.
var ErrResponseBodyLimit = responsebody.ErrLimit

// ErrResponseContentLength identifies invalid or mismatched response Content-Length.
var ErrResponseContentLength = responsebody.ErrLength

const (
	maxHeaderBytes = 64 * 1024
)

// errStaleFirstRead marks an EOF/timeout encountered on the very first read of a
// reused pooled connection. It signals that the server closed the keep-alive
// connection and the request should be retried transparently on a fresh connection.
var errStaleFirstRead = stderrors.New("stale reused connection on first read")

// isFirstReadStale reports whether a first-read error on a reused connection should
// be treated as a stale-connection condition (server closed the pooled connection).
func isFirstReadStale(err error) bool {
	return stderrors.Is(err, io.EOF) ||
		stderrors.Is(err, io.ErrUnexpectedEOF) ||
		errors.IsTimeoutError(err)
}

// ProxyConfig provides detailed configuration for upstream proxy connections.
// This struct offers fine-grained control over proxy behavior, including
// authentication, timeouts, custom headers, and protocol-specific options.
//
// Supported proxy types:
//   - "http": HTTP proxy using CONNECT method (RFC 7231)
//   - "https": HTTP proxy over TLS connection
//   - "socks4": SOCKS version 4 proxy (IPv4 only, RFC 1928)
//   - "socks5": SOCKS version 5 proxy (full-featured, RFC 1928)
//
// Basic usage:
//
//	proxy := &ProxyConfig{
//	    Type:     "socks5",
//	    Host:     "proxy.example.com",
//	    Port:     1080,
//	    Username: "user",
//	    Password: "secret",
//	}
//
// For simple use cases, use ParseProxyURL instead:
//
//	proxy := ParseProxyURL("socks5://user:secret@proxy.example.com:1080")
type ProxyConfig struct {
	// Type specifies the proxy protocol.
	// Valid values: "http", "https", "socks4", "socks5"
	// Required field.
	Type string `json:"type"`

	// Host is the proxy server hostname or IP address, without a port.
	// IPv6 literals may include brackets.
	// Required field.
	Host string `json:"host"`

	// Port is the proxy server port number.
	// If zero, defaults are used:
	//   - http: 8080
	//   - https: 443
	//   - socks4/socks5: 1080
	Port int `json:"port"`

	// Username for proxy authentication (optional).
	// - HTTP/HTTPS: Used in Proxy-Authorization header (Basic auth)
	// - SOCKS4: Used as user ID field
	// - SOCKS5: Used in username/password authentication
	Username string `json:"username,omitempty"`

	// Password for proxy authentication (optional).
	// Only used for HTTP/HTTPS and SOCKS5 proxies.
	// Ignored for SOCKS4 (which only has username/user ID).
	Password string `json:"password,omitempty"`

	// ConnTimeout bounds proxy connection setup, including negotiation.
	// If zero, Options.ConnTimeout is used.
	// This is separate from the timeout for connecting to the target server.
	ConnTimeout time.Duration `json:"conn_timeout,omitempty"`

	// ProxyHeaders specifies custom headers to include in the HTTP CONNECT request.
	// Only applies to "http" and "https" proxy types.
	// Ignored for SOCKS proxies.
	// An explicit Host must match the tunnel authority. An explicit
	// Proxy-Authorization field is mutually exclusive with Username.
	//
	// Example:
	//   ProxyHeaders: map[string]string{
	//       "X-Custom-Header": "value",
	//       "Proxy-Connection": "keep-alive",
	//   }
	ProxyHeaders map[string]string `json:"proxy_headers,omitempty"`

	// TLSConfig specifies custom TLS configuration for the proxy connection.
	// Only applies when Type="https" (connecting TO the proxy over TLS).
	// This is separate from Options.TLSConfig, which configures TLS to the target server.
	//
	// Use case: Proxy server uses self-signed certificate
	//   TLSConfig: &tls.Config{InsecureSkipVerify: true}
	TLSConfig *tls.Config `json:"-"`

	// ResolveDNSViaProxy sends the origin hostname through an HTTP/HTTPS
	// CONNECT or SOCKS5 tunnel when ConnectIP is unset. The byte-oriented
	// HTTP/2 CONNECT path already forwards the hostname by default.
	// SOCKS4 requires local IPv4 resolution.
	ResolveDNSViaProxy bool `json:"resolve_dns_via_proxy,omitempty"`
}

// Options controls how the Client establishes connections and reads responses.
type Options struct {
	// MaxInformationalResponses bounds 1xx blocks in stored responses, DoStream and WebSocket handshakes.
	// Zero uses 32. Without a Got1xxResponse hook, DoStream and extended
	// CONNECT use the transport header byte budget instead.
	MaxInformationalResponses uint32

	Scheme    string
	Host      string
	Port      int
	ConnectIP string // Optional: specific IP to connect to (bypasses DNS)

	// TLS/SNI Configuration
	// SNI specifies custom Server Name Indication for TLS handshake.
	// Priority: TLSConfig.ServerName > SNI > Host (if DisableSNI is false)
	SNI string

	// DisableSNI completely disables SNI extension in TLS handshake.
	// Cannot be used together with SNI option (validation error).
	DisableSNI bool

	// InsecureTLS skips TLS certificate verification (for testing/development).
	// IMPORTANT (DEF-13): This flag ALWAYS overrides TLSConfig.InsecureSkipVerify,
	// even when custom TLSConfig is provided. This is intentional to support proxy
	// MITM scenarios where you need custom TLS settings AND disabled verification.
	// Example: InsecureTLS=true + custom TLSConfig → verification is DISABLED.
	InsecureTLS bool

	// Timeouts
	ConnTimeout  time.Duration
	DNSTimeout   time.Duration // DNS resolution timeout (0 = use ConnTimeout)
	ReadTimeout  time.Duration
	WriteTimeout time.Duration

	// ExpectContinueTimeout bounds the HTTP/1.1 wait before sending a body
	// when Expect: 100-continue is present. Zero uses one second.
	ExpectContinueTimeout time.Duration

	// DisableReadDeadlineFallback controls the read-deadline safety net (v2.2.0+).
	//
	// When ReadTimeout == 0, the client normally applies a fallback deadline to the
	// initial response read (status line + headers) so that a dead/half-open reused
	// keep-alive connection fails fast instead of blocking forever. The body read is
	// left unbounded so streaming / long-poll responses are unaffected.
	//
	// Set this to true to opt out and keep ReadTimeout == 0 as a truly unlimited read
	// (including the response head). Default: false (fallback active).
	DisableReadDeadlineFallback bool

	// HTTP1MaxResponseHeaderBytes limits each status line and each complete
	// header or trailer block in Do and PipelineClient, including line endings.
	// Nonpositive values use 64 KiB.
	HTTP1MaxResponseHeaderBytes int

	// HTTP1MaxChunkLineBytes limits each response chunk-size line, including
	// extensions and the line ending. Nonpositive values use 64 KiB.
	HTTP1MaxChunkLineBytes int

	// HTTP1MaxContentLength bounds the declared size of fixed-length response
	// bodies in Do and PipelineClient. Nonpositive values use 1 TiB.
	HTTP1MaxContentLength int64
	// HTTP1CaptureMismatchedBody captures a stored response through EOF on
	// a connection declared nonpersistent. It applies to single requests.
	HTTP1CaptureMismatchedBody bool

	// StreamMaxResponseHeaderBytes configures net/http response header limits in
	// DoStream. Zero uses the transport default. HTTP/2 accounts for field overhead.
	StreamMaxResponseHeaderBytes uint32

	// StreamBodyReadTimeout bounds each DoStream response body Read. A positive
	// timeout terminates a stalled exchange. Time between reads is unrestricted.
	// Nonpositive values disable this timeout. Protocol upgrades are excluded.
	StreamBodyReadTimeout time.Duration

	// StreamMaxResponseBodyBytes caps the payload returned by DoStream.
	// Nonpositive values are unlimited. Protocol upgrades are excluded.
	StreamMaxResponseBodyBytes int64

	// Body memory limit before spilling to disk (default: 4MB)
	BodyMemLimit int64

	// MaxResponseBodyBytes bounds stored response payload before content
	// decoding. A nonpositive value disables the limit.
	MaxResponseBodyBytes int64

	// HTTP2CaptureMismatchedBody reads stored HTTP/2 response DATA through
	// END_STREAM despite an invalid or mismatched Content-Length.
	HTTP2CaptureMismatchedBody bool

	// OmitHTTP2Raw skips the reconstructed text copy of an HTTP/2 response.
	// Body, headers, trailers and partial-response diagnostics remain available.
	OmitHTTP2Raw bool

	// ResponseBodyWriter optionally receives response payload as it arrives.
	// Writes are synchronous. The caller owns the writer.
	ResponseBodyWriter io.Writer

	// Protocol selection (http/1.1 or http/2)
	Protocol string
	// HTTP2PriorKnowledge sends the HTTP/2 preface directly on cleartext connections.
	HTTP2PriorKnowledge bool
	// RetryH2CUpgradeWithPriorKnowledge permits one direct HTTP/2 attempt after
	// a clean legacy Upgrade GOAWAY that excludes the application stream.
	RetryH2CUpgradeWithPriorKnowledge bool
	// DisableHTTP2HealthPing suppresses periodic probes on idle pooled HTTP/2 connections.
	DisableHTTP2HealthPing bool
	// HTTP2ControlWriteTimeout bounds control processing on Sender.Do HTTP/2 connections.
	// Nonpositive values use one second.
	HTTP2ControlWriteTimeout time.Duration

	// EnableProtocolFallback controls automatic protocol downgrade behavior (DEF-16, v2.1.4+).
	//
	// When Protocol is explicitly set (e.g., "http/2"):
	//   - false (default): If HTTP/2 fails, return error immediately (strict mode)
	//   - true: If HTTP/2 fails, automatically fallback to HTTP/1.1
	//
	// When Protocol is empty (auto-detect):
	//   - Fallback is always enabled regardless of this setting
	//
	// This gives users full control: explicit protocol = strict, auto = flexible.
	EnableProtocolFallback bool

	// HTTP/2 specific options (deprecated: this is now a placeholder for backward compatibility)
	// TLS settings (InsecureTLS, TLSConfig) are now automatically passed to HTTP/2
	HTTP2Settings *HTTP2Settings

	// Connection pooling and reuse
	ReuseConnection   bool // Enable Keep-Alive and connection pooling
	DisableStaleRetry bool // Return the first stale-connection error from Do, including when pooling is enabled.

	// Upstream proxy configuration (v2.0.0+)
	// Use ParseProxyURL for simple cases or create ProxyConfig for advanced control.
	//
	// Simple usage:
	//   Proxy: ParseProxyURL("socks5://user:pass@proxy.com:1080")
	//
	// Advanced usage:
	//   Proxy: &ProxyConfig{
	//       Type: "socks5",
	//       Host: "proxy.com",
	//       Port: 1080,
	//       Username: "user",
	//       Password: "pass",
	//       ConnTimeout: 10 * time.Second,
	//   }
	Proxy *ProxyConfig

	// Custom TLS configuration
	CustomCACerts [][]byte // Custom root CA certificates in PEM format

	// Client certificate for mutual TLS (mTLS authentication)
	// Option 1: Provide PEM-encoded certificate and key directly
	ClientCertPEM []byte // Client certificate in PEM format
	ClientKeyPEM  []byte // Client private key in PEM format (unencrypted)

	// Option 2: Provide file paths (will be loaded automatically)
	ClientCertFile string // Path to client certificate file (.crt, .pem)
	ClientKeyFile  string // Path to client private key file (.key, .pem)

	// TLSConfig allows direct passthrough of crypto/tls.Config for full TLS control.
	// If nil, default configuration will be used based on other options (InsecureTLS, SNI, etc.).
	// Note: InsecureTLS flag will override InsecureSkipVerify if set to true (DEF-13).
	// Note: Client certificates can also be added via TLSConfig.Certificates, but using
	// ClientCertPEM/ClientKeyPEM or ClientCertFile/ClientKeyFile is more convenient.
	TLSConfig *tls.Config `json:"-"`

	// SSL/TLS Protocol Version Control (v1.2.0+)
	// These provide user-friendly version control without requiring direct TLSConfig manipulation
	// Priority: TLSConfig.MinVersion/MaxVersion > MinTLSVersion/MaxTLSVersion > defaults
	MinTLSVersion uint16 // Minimum SSL/TLS version (e.g., tls.VersionTLS12, tls.VersionSSL30)
	MaxTLSVersion uint16 // Maximum SSL/TLS version (e.g., tls.VersionTLS13)

	// SSL/TLS Renegotiation Support (v1.2.0+)
	// Controls whether TLS renegotiation is allowed (default: never)
	// Options: tls.RenegotiateNever, tls.RenegotiateOnceAsClient, tls.RenegotiateFreelyAsClient
	// WARNING: Renegotiation can have security implications, use with caution
	TLSRenegotiation tls.RenegotiationSupport

	// Cipher Suite Control (v1.2.0+)
	// Allowed cipher suites for TLS 1.2 and earlier. A nil list uses Go defaults.
	// An explicitly empty list permits no suites for those versions.
	// Use CipherSuites field in TLSConfig for more control
	CipherSuites []uint16
}

// Response represents a parsed HTTP response.
type Response struct {
	Informational   []InformationalResponse
	Trailers        map[string][]string
	Incomplete      bool
	StatusLine      string
	StatusCode      int
	Method          string // HTTP method from the request (e.g., "GET", "POST", "HEAD")
	Headers         map[string][]string
	Body            *buffer.Buffer
	Raw             *buffer.Buffer
	Timings         timing.Metrics
	BodyBytes       int64
	BodyWriterBytes int64 // Bytes the application ResponseBodyWriter reported accepting.
	RawBytes        int64
	HTTPVersion     string // "HTTP/1.1" or "HTTP/2"
	Metrics         *timing.Metrics

	// Connection metadata - Basic network information
	ConnectedIP        string // Actual IP address connected to (after DNS resolution)
	ConnectedPort      int    // Actual port connected to
	NegotiatedProtocol string // Negotiated protocol (e.g., "HTTP/1.1", "HTTP/2", "h2")
	ConnectionReused   bool   // Whether the connection was reused from pool

	// Enhanced connection metadata - Socket-level information
	LocalAddr    string // Local socket address (e.g., "192.168.1.100:54321")
	RemoteAddr   string // Remote socket address (e.g., "93.184.216.34:443")
	ConnectionID uint64 // Unique connection identifier for tracking

	// TLS metadata - Standard TLS information
	TLSVersion     string // TLS version used (e.g., "TLS 1.3")
	TLSCipherSuite string // TLS cipher suite used
	TLSServerName  string // TLS Server Name (SNI)

	// Enhanced TLS metadata - Session information
	TLSSessionID     string // TLS session ID (hex-encoded)
	TLSALPN          string // Exact ALPN selected by the origin TLS handshake, empty if none.
	TLSChainVerified bool   // Origin handshake has at least one verified certificate chain.
	TLSResumed       bool   // Whether TLS session was resumed

	// Proxy metadata (v2.0.0+)
	ProxyUsed bool   // Whether the request was routed through an upstream proxy
	ProxyType string // Proxy protocol type: "http", "https", "socks4", "socks5" (only if ProxyUsed=true)
	ProxyAddr string // Proxy server address "host:port" (only if ProxyUsed=true)
}

// HTTP2Settings contains HTTP/2 specific configuration.
// These settings map directly to HTTP/2 SETTINGS frame parameters (RFC 7540).
type HTTP2Settings struct {
	// MaxConcurrentStreams advertises the limit for peer-initiated streams.
	// Zero omits this setting. With nil HTTP2Settings the client advertises 100.
	MaxConcurrentStreams uint32

	// InitialWindowSize sets the initial flow control window size (SETTINGS_INITIAL_WINDOW_SIZE).
	// Default: 65535 bytes. Increase for high-throughput scenarios.
	InitialWindowSize uint32

	// MaxFrameSize sets the maximum frame payload size (SETTINGS_MAX_FRAME_SIZE).
	// Default: 16384 bytes. Valid range: 16384 to 16777215.
	MaxFrameSize uint32

	// MaxHeaderListSize limits the maximum size of header list (SETTINGS_MAX_HEADER_LIST_SIZE).
	// Default: unlimited. Set to protect against large header attacks.
	MaxHeaderListSize uint32

	// HeaderTableSize limits the HPACK dynamic table for response headers (SETTINGS_HEADER_TABLE_SIZE).
	// Default: 4096 bytes.
	HeaderTableSize uint32

	// DisableServerPush disables HTTP/2 server push (sets SETTINGS_ENABLE_PUSH to 0).
	// Recommended for security and to reduce unwanted traffic.
	DisableServerPush bool

	// EnableCompression enables HPACK header compression.
	// Default: true. Disable only for debugging.
	EnableCompression bool

	// Debug contains HTTP/2 debugging flags (optional, all default to false).
	// These flags enable detailed logging of HTTP/2 protocol operations.
	// Production safe - explicit opt-in with zero overhead when disabled.
	Debug struct {
		LogFrames   bool `json:"log_frames,omitempty"`   // Log all HTTP/2 frames
		LogSettings bool `json:"log_settings,omitempty"` // Log SETTINGS frames
		LogHeaders  bool `json:"log_headers,omitempty"`  // Log HEADERS frames
		LogData     bool `json:"log_data,omitempty"`     // Log DATA frames
	} `json:"debug,omitempty"`

	// Deprecated: Use DisableServerPush instead (inverted logic for clarity).
	EnableServerPush bool
}

// Client implements raw HTTP/1.1 transport.
type Client struct {
	transport *transport.Transport
}

// New returns a new Client instance.
func New() *Client {
	return &Client{
		transport: transport.New(),
	}
}

// NewWithTransport creates a Client with a custom transport.
func NewWithTransport(t *transport.Transport) *Client {
	return &Client{
		transport: t,
	}
}

// NewWithPoolConfig creates a Client with custom pool configuration.
// This is the recommended way to customize connection pooling behavior.
func NewWithPoolConfig(config transport.PoolConfig) *Client {
	return &Client{
		transport: transport.NewWithConfig(config),
	}
}

// PoolStats returns connection pool statistics.
func (c *Client) PoolStats() transport.PoolStats {
	if c.transport == nil {
		return transport.PoolStats{}
	}
	return c.transport.PoolStats()
}

// convertProxyConfig converts client.ProxyConfig to transport.ProxyConfig.
// Returns nil if input is nil.
func convertProxyConfig(clientProxy *ProxyConfig) *transport.ProxyConfig {
	if clientProxy == nil {
		return nil
	}

	return &transport.ProxyConfig{
		Type:               clientProxy.Type,
		Host:               clientProxy.Host,
		Port:               clientProxy.Port,
		Username:           clientProxy.Username,
		Password:           clientProxy.Password,
		ConnTimeout:        clientProxy.ConnTimeout,
		ProxyHeaders:       clientProxy.ProxyHeaders,
		TLSConfig:          clientProxy.TLSConfig,
		ResolveDNSViaProxy: clientProxy.ResolveDNSViaProxy,
	}
}

// parseMethod extracts the HTTP method from a raw request.
func parseMethod(req []byte) string {
	// Find first space - method is everything before it
	idx := bytes.IndexByte(req, ' ')
	if idx <= 0 {
		return ""
	}
	return string(req[:idx])
}

// Do executes the HTTP request using raw sockets.
// v2.1.1+: Automatically retries on stale connection errors (broken pipe, connection reset).
func (c *Client) Do(ctx context.Context, req []byte, opts Options) (*Response, error) {
	if c.transport == nil {
		return nil, errors.NewValidationError("client transport is nil")
	}

	if len(req) == 0 {
		return nil, errors.NewValidationError("request cannot be empty")
	}

	transportConfig := opts.transportConfig()
	// v2.1.1+: Retry loop for stale connection handling
	// Maximum 1 retry on stale connection error (broken pipe, connection reset)
	const maxRetries = 1
	var lastErr error

	for attempt := 0; attempt <= maxRetries; attempt++ {
		resp, err, shouldRetry := c.doRequest(ctx, req, opts, transportConfig, attempt > 0)
		if canceled := ctx.Err(); canceled != nil {
			// A TLS peer can finish its response as cancellation closes the
			// connection. Preserve both the response and the caller's cause.
			if err == nil {
				err = canceled
			}
			return resp, errors.WithContextCause(ctx, err)
		}
		if err == nil {
			return resp, nil
		}

		lastErr = err

		// Check if we should retry on stale connection error.
		// doRequest only signals shouldRetry for stale-retryable conditions
		// (broken pipe / reset / closed, or an EOF/timeout on the first read of a
		// reused connection), so we trust that signal here. The retry attempt forces
		// a fresh connection (see ForceNewConn threading in doRequest).
		if shouldRetry && !opts.DisableStaleRetry && safeMethod(parseMethod(req)) && ctx.Err() == nil && attempt < maxRetries && opts.ReuseConnection {
			continue
		}

		// Non-retryable error or max retries reached
		return resp, err
	}

	return nil, lastErr
}

func (opts Options) expectContinueWait() time.Duration {
	if opts.ExpectContinueTimeout == 0 {
		return time.Second
	}
	return opts.ExpectContinueTimeout
}

func (opts Options) transportConfig() transport.Config {
	// Create transport config
	return transport.Config{
		Scheme:           opts.Scheme,
		Host:             opts.Host,
		Port:             opts.Port,
		ConnectIP:        opts.ConnectIP,
		SNI:              opts.SNI,
		DisableSNI:       opts.DisableSNI,
		InsecureTLS:      opts.InsecureTLS,
		ConnTimeout:      opts.ConnTimeout,
		DNSTimeout:       opts.DNSTimeout,
		ReadTimeout:      opts.ReadTimeout,
		WriteTimeout:     opts.WriteTimeout,
		ReuseConnection:  opts.ReuseConnection,
		Proxy:            convertProxyConfig(opts.Proxy),
		CustomCACerts:    opts.CustomCACerts,
		ClientCertPEM:    opts.ClientCertPEM,
		ClientKeyPEM:     opts.ClientKeyPEM,
		ClientCertFile:   opts.ClientCertFile,
		ClientKeyFile:    opts.ClientKeyFile,
		TLSConfig:        opts.TLSConfig,
		MinTLSVersion:    opts.MinTLSVersion,
		MaxTLSVersion:    opts.MaxTLSVersion,
		CipherSuites:     opts.CipherSuites,
		TLSRenegotiation: opts.TLSRenegotiation,
	}
}

// doRequest performs the actual HTTP request.
// Returns (response, error, shouldRetry).
func (c *Client) doRequest(ctx context.Context, req []byte, opts Options, transportConfig transport.Config, isRetry bool) (*Response, error, bool) {
	// Create timer for performance measurement
	timer := timing.NewTimer()

	// On a retry attempt, force a brand new connection so we never pull another
	// (potentially equally stale) idle connection out of the pool (v2.2.0+).
	cfg := transportConfig
	if isRetry {
		cfg.ForceNewConn = true
	}

	// Establish connection
	conn, connMetadata, err := c.transport.Connect(ctx, cfg, timer)
	if err != nil {
		return nil, err, false
	}

	// Track whether we encountered a stale connection error
	var staleError bool

	// reusable tracks whether the connection may be safely returned to the pool.
	// Central invariant (v2.2.0): a connection is only pooled when the response was
	// fully and unambiguously consumed per its framing. Any framing violation, short
	// read, or read/write error flips this to false so the socket is closed, not pooled.
	reusable := true

	// Handle connection cleanup based on pooling settings and errors
	defer func() {
		if !opts.ReuseConnection {
			conn.Close()
			return
		}
		if ctx.Err() != nil || staleError || !reusable {
			// Close connection on error, ambiguous framing, or when pooling is disabled
			c.transport.CloseConnectionWithMetadata(opts.Host, opts.Port, conn, connMetadata)
		} else {
			// Return healthy connection to pool
			c.transport.ReleaseConnectionWithMetadata(opts.Host, opts.Port, conn, connMetadata)
		}
	}()

	// Parse HTTP method from request for RFC 9110 compliance
	method := parseMethod(req)

	// Initialize response
	response := newResponse(opts, method, connMetadata)
	reader := bufio.NewReader(conn)
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	// Send request
	head, pendingBody := splitExpectRequest(req)
	if err := c.sendRequest(conn, head, opts.WriteTimeout); err != nil {
		// The server may have rejected the request early (e.g. a WAF/load balancer)
		// and already written a complete response, then closed/RST the socket while
		// we were still writing the request body. A broken-pipe / connection-reset
		// on write does NOT mean the response is gone — it may already be waiting in
		// the receive buffer. Try to read it (exactly like curl) before treating the
		// write error as fatal.
		if connstate.IsClosed(err) {
			readErr := c.readResponse(ctx, reader, conn, response, opts, timer, &reusable, nil)
			if readErr == nil {
				// A complete, well-framed response arrived despite the failed write.
				reusable = false // half-written/closing socket: never pool it
				response.Timings = timer.GetMetrics()
				response.BodyBytes = response.Body.Size()
				response.RawBytes = response.Raw.Size()
				return response, nil, false
			}
			if response.Raw.Size() > 0 {
				reusable = false
				response.Incomplete = true
				response.RawBytes = response.Raw.Size()
				response.BodyBytes = response.Body.Size()
				response.Timings = timer.GetMetrics()
				return response, stderrors.Join(ErrIncomplete, err, readErr), false
			}
			// No usable response on the wire: fall back to stale handling.
			staleError = true
			response.Body.Close()
			response.Raw.Close()
			return nil, err, true // Signal retry
		}
		// Non-stale write error: the socket is in an unknown state, never pool it.
		reusable = false
		return nil, err, false
	}

	// Read response
	if err := c.readResponse(ctx, reader, conn, response, opts, timer, &reusable, pendingBody); err != nil {
		// EOF/timeout on the very first read of a reused connection means the server
		// closed the pooled keep-alive connection; retry transparently on a fresh one.
		if stderrors.Is(err, errStaleFirstRead) {
			staleError = true
			response.Body.Close()
			response.Raw.Close()
			return nil, err, true // Signal retry
		}

		// Check for stale connection during read (broken pipe / reset mid-response)
		if response.Raw.Size() == 0 && connstate.IsClosed(err) {
			staleError = true
			response.Body.Close()
			response.Raw.Close()
			return nil, err, true // Signal retry
		}

		// Any other read error leaves the socket in an ambiguous state: do not pool it.
		reusable = false

		// Set metrics even for partial responses
		response.Timings = timer.GetMetrics()
		response.BodyBytes = response.Body.Size()
		response.RawBytes = response.Raw.Size()

		// Auto-close buffers on specific errors to prevent leaks
		if response.Raw.Size() == 0 && (errors.IsTimeoutError(err) || errors.IsContextCanceled(err) || ctx.Err() != nil) {
			response.Body.Close()
			response.Raw.Close()
			return nil, err, false
		}
		if response.RawBytes > 0 {
			response.Incomplete = true
			err = stderrors.Join(ErrIncomplete, err)
		}
		return response, err, false
	}

	if reader.Buffered() > 0 || !requestPersistent(req) {
		reusable = false
	}
	// Set final metrics
	response.Timings = timer.GetMetrics()
	response.BodyBytes = response.Body.Size()
	response.RawBytes = response.Raw.Size()

	return response, nil, false
}

func newResponse(opts Options, method string, connMetadata *transport.ConnectionMetadata) *Response {
	body, raw := buffer.NewResponseBuffers(opts.BodyMemLimit)

	return &Response{
		Method:             method,
		Headers:            make(map[string][]string),
		Body:               body,
		Raw:                raw,
		ConnectedIP:        connMetadata.ConnectedIP,
		ConnectedPort:      connMetadata.ConnectedPort,
		NegotiatedProtocol: connMetadata.NegotiatedProtocol,
		ConnectionReused:   connMetadata.ConnectionReused,
		LocalAddr:          connMetadata.LocalAddr,
		RemoteAddr:         connMetadata.RemoteAddr,
		ConnectionID:       connMetadata.ConnectionID,
		TLSVersion:         connMetadata.TLSVersion,
		TLSCipherSuite:     connMetadata.TLSCipherSuite,
		TLSServerName:      connMetadata.TLSServerName,
		TLSSessionID:       connMetadata.TLSSessionID,
		TLSALPN:            connMetadata.TLSALPN,
		TLSChainVerified:   connMetadata.TLSChainVerified,
		TLSResumed:         connMetadata.TLSResumed,
		ProxyUsed:          connMetadata.ProxyUsed,
		ProxyType:          connMetadata.ProxyType,
		ProxyAddr:          connMetadata.ProxyAddr,
	}
}

func (c *Client) sendRequest(conn net.Conn, req []byte, writeTimeout time.Duration) (result error) {
	if writeTimeout > 0 {
		if err := conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
			return errors.NewIOError("setting write deadline", err)
		}
		defer func() {
			if err := conn.SetWriteDeadline(time.Time{}); err != nil {
				result = stderrors.Join(result, errors.NewIOError("clearing write deadline", err))
			}
		}()
	}

	// Handle partial writes by writing all data
	written := 0
	for written < len(req) {
		remaining := req[written:]
		n, err := conn.Write(remaining)
		if n < 0 || n > len(remaining) || n == 0 && err == nil {
			return errors.NewIOError("writing request", stderrors.Join(io.ErrShortWrite, err))
		}
		if err != nil {
			return errors.NewIOError("writing request", err)
		}
		written += n
	}

	return nil
}

func (c *Client) readResponse(ctx context.Context, reader *bufio.Reader, conn net.Conn, response *Response, opts Options, timer *timing.Timer, reusable *bool, pendingBody []byte) error {
	readTimeout := opts.ReadTimeout

	// Apply a read deadline. When ReadTimeout is set, it bounds the whole response.
	// When ReadTimeout is unset (0), apply a fallback deadline to JUST the response
	// head (status line + headers) so a dead/half-open reused keep-alive connection
	// fails fast instead of blocking forever; the body read is left unbounded so
	// streaming / long-poll responses are unaffected (v2.2.0+, opt-out available).
	headFallback := readTimeout <= 0 && !opts.DisableReadDeadlineFallback
	var readDeadline time.Time
	if readTimeout > 0 {
		readDeadline = time.Now().Add(readTimeout)
	} else if headFallback {
		wait := opts.ConnTimeout
		if wait <= 0 {
			wait = 10 * time.Second
		}
		readDeadline = time.Now().Add(wait)
	}
	if err := conn.SetReadDeadline(readDeadline); err != nil {
		return errors.NewIOError("setting read deadline", err)
	}
	defer conn.SetReadDeadline(time.Time{})
	var expectDeadline time.Time
	if len(pendingBody) > 0 {
		expectDeadline = time.Now().Add(opts.expectContinueWait())
	}
	headerLimit := opts.HTTP1MaxResponseHeaderBytes
	if headerLimit <= 0 {
		headerLimit = maxHeaderBytes
	}
	maxHints := opts.MaxInformationalResponses
	if maxHints == 0 {
		maxHints = 32
	}
	timer.StartTTFB()
	for {
		if len(pendingBody) > 0 && (readDeadline.IsZero() || expectDeadline.Before(readDeadline)) {
			if err := conn.SetReadDeadline(expectDeadline); err != nil {
				return err
			}
			_, peekErr := reader.Peek(1)
			var timeout net.Error
			if stderrors.As(peekErr, &timeout) && timeout.Timeout() {
				if err := c.sendRequest(conn, pendingBody, opts.WriteTimeout); err != nil {
					return err
				}
				pendingBody = nil
			}
			if err := conn.SetReadDeadline(readDeadline); err != nil {
				return err
			}
		}

		var line string
		var err error
		if len(response.Informational) == 0 {
			if _, err = reader.Peek(1); err == nil {
				timer.EndTTFB()
			}
		}
		if err == nil {
			line, err = readWireLine(reader, response.Raw, headerLimit, false)
		}
		response.StatusLine = line
		if err != nil {
			if response.ConnectionReused && response.Raw.Size() == 0 && isFirstReadStale(err) {
				return fmt.Errorf("%w: %w", errStaleFirstRead, err)
			}
			return err
		}
		if err := c.parseStatusLine(line, response); err != nil {
			return err
		}
		informational := response.StatusCode >= 100 && response.StatusCode < 200 && response.StatusCode != 101
		if informational && uint64(len(response.Informational)) >= uint64(maxHints) {
			response.StatusCode = 0
			response.StatusLine = ""
			return errors.NewProtocolError("too many informational responses", nil)
		}
		headers, err := c.readHeaders(reader, response.Raw, headerLimit, false)
		if informational {
			code := response.StatusCode
			response.Informational = append(response.Informational, InformationalResponse{StatusLine: line, StatusCode: code, Headers: headers, Incomplete: err != nil})
			response.StatusCode = 0
			response.StatusLine = ""
			if err != nil {
				return err
			}
			if code == 100 && len(pendingBody) > 0 {
				if err := c.sendRequest(conn, pendingBody, opts.WriteTimeout); err != nil {
					return err
				}
				pendingBody = nil
			}
			continue
		}
		response.Headers = headers
		if err != nil {
			return err
		}
		if len(pendingBody) > 0 {
			*reusable = false
		}
		if headFallback {
			conn.SetReadDeadline(time.Time{})
		}
		if headerToken(headers, "Connection", "close") || (response.HTTPVersion == "HTTP/1.0" && !headerToken(headers, "Connection", "keep-alive")) {
			*reusable = false
		} else {
			opts.HTTP1CaptureMismatchedBody = false
		}
		return c.readBody(ctx, reader, response, headers, reusable, &opts, headerLimit)
	}
}

func (c *Client) parseStatusLine(statusLine string, response *Response) error {
	parts := strings.SplitN(statusLine, " ", 3)
	if len(parts) < 2 || (parts[0] != "HTTP/1.1" && parts[0] != "HTTP/1.0") || len(parts[1]) != 3 {
		return errors.NewProtocolError("invalid status line format", nil)
	}

	// Extract HTTP version
	if len(parts[0]) > 0 {
		response.HTTPVersion = parts[0] // e.g., "HTTP/1.1" or "HTTP/1.0"
	}

	code, err := strconv.Atoi(parts[1])
	if err != nil || code < 100 || code > 999 {
		return errors.NewProtocolError("invalid status code", err)
	}

	response.StatusCode = code
	return nil
}

func (c *Client) readHeaders(reader *bufio.Reader, raw *buffer.Buffer, headerLimit int, trailers bool) (map[string][]string, error) {
	headers := make(map[string][]string)
	total := 0
	var key string
	var value strings.Builder
	storeField := func() {
		if key != "" {
			headers[key] = append(headers[key], strings.Trim(value.String(), " \t"))
			value.Reset()
			key = ""
		}
	}
	for {
		start := raw.Size()
		line, err := readWireLine(reader, raw, headerLimit-total, trailers)
		if err != nil {
			storeField()
			return headers, err
		}
		total += int(raw.Size() - start)
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			if key == "" {
				return headers, errors.NewProtocolError("HTTP header continuation without a field", nil)
			}
			if !httpguts.ValidHeaderFieldValue(line) {
				return headers, errors.NewProtocolError("invalid HTTP header value", nil)
			}
			value.WriteByte(' ')
			value.WriteString(strings.Trim(line, " \t"))
			continue
		}
		storeField()
		if line == "" {
			break
		}
		name, fieldValue, ok := strings.Cut(line, ":")
		if !ok || !httpguts.ValidHeaderFieldName(name) {
			return headers, errors.NewProtocolError("invalid HTTP header", nil)
		}
		if trailers && (!httpguts.ValidTrailerHeader(name) || strings.EqualFold(name, "Upgrade")) {
			return headers, errors.NewProtocolError("forbidden HTTP trailer field", nil)
		}
		if !httpguts.ValidHeaderFieldValue(fieldValue) {
			return headers, errors.NewProtocolError("invalid HTTP header value", nil)
		}
		key = textproto.CanonicalMIMEHeaderKey(name)
		value.WriteString(strings.Trim(fieldValue, " \t"))
	}

	return headers, nil
}

func (c *Client) readBody(ctx context.Context, reader *bufio.Reader, response *Response, headers map[string][]string, reusable *bool, opts *Options, headerLimit int) error {
	statusCode := response.StatusCode
	method := response.Method
	transferEncoding := c.getHeaderValue(headers, "Transfer-Encoding")

	if statusCode == 101 || (method == "CONNECT" && statusCode/100 == 2) {
		*reusable = false
		return nil
	}
	if method == "HEAD" || statusCode == 204 || statusCode == 304 {
		return nil
	}
	if len(headers["Transfer-Encoding"]) > 0 && len(headers["Content-Length"]) > 0 {
		*reusable = false
		return errors.NewProtocolError("ambiguous response framing", nil)
	}
	var dst io.Writer = io.MultiWriter(response.Raw, response.Body)
	if opts.ResponseBodyWriter != nil {
		dst = responseBodySink{ctx: ctx, capture: dst, writer: opts.ResponseBodyWriter, accepted: &response.BodyWriterBytes}
	}
	dst = responsebody.Limit(dst, opts.MaxResponseBodyBytes)
	switch {
	case strings.EqualFold(transferEncoding, "chunked") && len(headers["Transfer-Encoding"]) == 1:
		return c.readChunkedBody(reader, response, dst, headerLimit, opts.HTTP1MaxChunkLineBytes)
	case len(headers["Transfer-Encoding"]) > 0:
		*reusable = false
		return errors.NewProtocolError(fmt.Sprintf("unsupported transfer encoding %q", transferEncoding), nil)
	case len(headers["Content-Length"]) > 0:
		contentLength, err := responsebody.ContentLength(headers["Content-Length"])
		if err != nil {
			err = responsebody.LengthError("invalid response content length", err)
			if !opts.HTTP1CaptureMismatchedBody {
				return err
			}
		} else {
			length, parseErr := strconv.ParseUint(contentLength, 10, 63)
			if parseErr != nil {
				return responsebody.LengthError("invalid content-length", parseErr)
			}
			limit := opts.HTTP1MaxContentLength
			if limit <= 0 {
				limit = 1 << 40
			}
			if length > uint64(limit) {
				return errors.NewProtocolError("content-length too large", nil)
			}
			if !opts.HTTP1CaptureMismatchedBody {
				readErr := copyBodyBytes(reader, dst, int64(length))
				if readErr == io.ErrUnexpectedEOF {
					return stderrors.Join(readErr, responsebody.ErrLength)
				}
				return readErr
			}
		}
		_, readErr := io.Copy(dst, reader)
		if err == nil {
			err = responsebody.LengthMismatch("HTTP/1", contentLength, response.Body.Size(), readErr == nil && ctx.Err() == nil)
		}
		if readErr != nil {
			readErr = responseReadError("reading HTTP/1 response through connection close", errors.WithContextCause(ctx, readErr))
			if err != nil {
				return stderrors.Join(readErr, err)
			}
			return readErr
		}
		return err
	default:
		*reusable = false
		_, err := io.Copy(dst, reader)
		return err
	}
}

// Limit the application view to the payload and preserve destination errors.
type responseBodySink struct {
	ctx      context.Context
	capture  io.Writer
	writer   io.Writer
	accepted *int64
}

func (s responseBodySink) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// Closing the socket does not discard payload already in the HTTP reader.
	if err := s.ctx.Err(); err != nil {
		return 0, errors.WithContextCause(s.ctx, err)
	}
	if n, err := s.capture.Write(p); err != nil {
		return n, err
	}
	n, err := s.writer.Write(p[:len(p):len(p)])
	if n < 0 || n > len(p) {
		n = 0
		err = stderrors.Join(io.ErrShortWrite, err)
	}
	*s.accepted += int64(n)
	if n != len(p) && err == nil {
		err = io.ErrShortWrite
	}
	if err != nil {
		return n, errors.NewIOError("writing HTTP/1 response body", err)
	}
	return n, nil
}

// A fixed-length body or chunk is incomplete if the peer closes early.
func copyBodyBytes(reader *bufio.Reader, dst io.Writer, length int64) error {
	if length == 0 {
		return nil
	}
	if length <= int64(reader.Buffered()) {
		// The whole payload is buffered. Leave the following chunk or response
		// in place and avoid allocating a copy buffer for this chunk.
		data, _ := reader.Peek(int(length))
		n, err := dst.Write(data[:len(data):len(data)])
		reader.Discard(len(data))
		if err == nil && n != len(data) {
			return io.ErrShortWrite
		}
		return err
	}
	n, err := io.Copy(dst, io.LimitReader(reader, length))
	if err == nil && n != length {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (c *Client) getHeaderValue(headers map[string][]string, key string) string {
	if headers == nil {
		return ""
	}
	if values, ok := headers[textproto.CanonicalMIMEHeaderKey(key)]; ok && len(values) > 0 {
		return values[0]
	}
	return ""
}

func (c *Client) readChunkedBody(r *bufio.Reader, resp *Response, dst io.Writer, headerLimit, chunkLimit int) error {
	if chunkLimit <= 0 {
		chunkLimit = maxHeaderBytes
	}
	for {
		line, err := readWireLine(r, resp.Raw, chunkLimit, true)
		if err != nil {
			return err
		}
		size, err := parseChunkSize(line)
		if err != nil {
			return err
		}
		if size == 0 {
			resp.Trailers, err = c.readHeaders(r, resp.Raw, headerLimit, true)
			return err
		}
		if err := copyBodyBytes(r, dst, size); err != nil {
			return err
		}
		if err := readChunkDelimiter(r, resp.Raw); err != nil {
			return err
		}
	}
}
