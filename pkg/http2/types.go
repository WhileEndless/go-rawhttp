package http2

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/timing"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// ProxyConfig re-export from client package for HTTP/2 support
type ProxyConfig struct {
	Type               string
	Host               string
	Port               int
	Username           string
	Password           string
	ConnTimeout        time.Duration
	ProxyHeaders       map[string]string
	TLSConfig          *tls.Config
	ResolveDNSViaProxy bool
}

// Options contains HTTP/2 specific configuration.
// These settings map to HTTP/2 SETTINGS frame parameters (RFC 7540).
type Options struct {
	// MaxInformationalResponses bounds retained 1xx blocks per stored response. Zero uses 32.
	MaxInformationalResponses uint32

	// DiscardResponseFrames retains the decoded response and frame count only.
	DiscardResponseFrames bool
	// ResponseBodyWriter receives DATA payloads instead of accumulating Response.Body.
	// Use a separate writer per request and enable DiscardResponseFrames to release frame data.
	ResponseBodyWriter io.Writer
	// MaxResponseBodyBytes caps DATA payload bytes delivered to Body or
	// ResponseBodyWriter. Nonpositive values disable the limit.
	MaxResponseBodyBytes int64
	// CaptureMismatchedBody retains HTTP/2 DATA through END_STREAM when
	// Content-Length is invalid or disagrees with the payload. The error remains visible.
	CaptureMismatchedBody bool
	// ConnTimeout bounds establishment through the initial server SETTINGS.
	ConnTimeout   time.Duration
	ConnectIP     string
	CustomCACerts [][]byte
	// MaxConcurrentStreams limits concurrent streams (SETTINGS_MAX_CONCURRENT_STREAMS)
	MaxConcurrentStreams uint32

	// InitialWindowSize sets flow control window (SETTINGS_INITIAL_WINDOW_SIZE)
	InitialWindowSize uint32

	// MaxFrameSize sets maximum frame payload (SETTINGS_MAX_FRAME_SIZE)
	MaxFrameSize uint32

	// MaxHeaderListSize limits header list size (SETTINGS_MAX_HEADER_LIST_SIZE)
	MaxHeaderListSize uint32

	// HeaderTableSize limits the HPACK dynamic table for response headers (SETTINGS_HEADER_TABLE_SIZE)
	HeaderTableSize uint32

	// DisableServerPush disables server push (SETTINGS_ENABLE_PUSH = 0)
	DisableServerPush bool

	// EnableCompression enables HPACK header compression
	EnableCompression bool

	// Multiplexing options
	HTTP2PriorKnowledge bool
	EnableMultiplexing  bool
	ReuseConnection     bool
	// DisableHealthPing suppresses periodic probes on idle pooled sockets.
	DisableHealthPing bool
	// ControlWriteTimeout bounds connection control processing. Nonpositive uses one second.
	ControlWriteTimeout time.Duration

	// ReadTimeout bounds each wait for a response frame. The next wait begins
	// after processing the previous frame. Zero disables this per-stream timer.
	ReadTimeout  time.Duration
	WriteTimeout time.Duration

	// TLS configuration
	// InsecureTLS skips TLS certificate verification (for testing/development).
	// IMPORTANT (DEF-13): This flag ALWAYS overrides TLSConfig.InsecureSkipVerify,
	// even when custom TLSConfig is provided. This is intentional to support proxy
	// MITM scenarios where you need custom TLS settings AND disabled verification.
	// Example: InsecureTLS=true + custom TLSConfig → verification is DISABLED.
	InsecureTLS bool

	// TLSConfig provides custom TLS configuration for fine-grained control.
	// When set, this config is cloned and used instead of defaults.
	// Note: InsecureTLS flag will override InsecureSkipVerify if set to true.
	TLSConfig *tls.Config

	// Client certificate for mutual TLS (mTLS authentication)
	// Option 1: Provide PEM-encoded certificate and key directly
	ClientCertPEM []byte // Client certificate in PEM format
	ClientKeyPEM  []byte // Client private key in PEM format (unencrypted)

	// Option 2: Provide file paths (will be loaded automatically)
	ClientCertFile string // Path to client certificate file (.crt, .pem)
	ClientKeyFile  string // Path to client private key file (.key, .pem)

	// SSL/TLS Protocol Version Control (v1.2.0+)
	MinTLSVersion    uint16                   // Minimum SSL/TLS version
	MaxTLSVersion    uint16                   // Maximum SSL/TLS version
	TLSRenegotiation tls.RenegotiationSupport // TLS renegotiation support
	CipherSuites     []uint16                 // Allowed cipher suites

	// SNI specifies custom Server Name Indication for TLS handshake.
	// Priority: TLSConfig.ServerName > SNI > Host (if DisableSNI is false)
	SNI string

	// DisableSNI completely disables SNI extension in TLS handshake.
	// Cannot be used together with SNI option (validation error).
	DisableSNI bool

	// Proxy specifies upstream proxy configuration for HTTP/2 connections.
	// When set, HTTP/2 will use HTTP CONNECT tunnel through the proxy.
	// All proxy types supported: http, https, socks4, socks5
	Proxy *ProxyConfig

	// EnableProtocolFallback is passed from client.Options (DEF-16, v2.1.4+).
	// Used internally to determine if fallback to HTTP/1.1 should occur on failure.
	EnableProtocolFallback bool

	// ProtocolExplicit indicates if Protocol was explicitly set by user.
	// Used internally for fallback logic.
	ProtocolExplicit bool

	// Priority settings
	Priority *PriorityParam

	// Debug contains HTTP/2 debugging flags (optional, all default to false).
	// These flags enable detailed logging of HTTP/2 protocol operations.
	// Production safe - explicit opt-in with zero overhead when disabled.
	Debug struct {
		LogFrames   bool // Log all HTTP/2 frames
		LogSettings bool // Log SETTINGS frames
		LogHeaders  bool // Log HEADERS frames
		LogData     bool // Log DATA frames
	}

	// Deprecated: Use Debug.LogFrames instead
	ShowFrameDetails bool
	// Deprecated: Use Debug.LogFrames instead
	TraceFrames bool

	// Deprecated: Use DisableServerPush instead (inverted logic)
	EnableServerPush bool
}

// PriorityParam represents stream priority settings
type PriorityParam struct {
	StreamDependency uint32
	Exclusive        bool
	Weight           uint8
}

// Frame represents a generic HTTP/2 frame
type Frame interface {
	Type() http2.FrameType
	StreamID() uint32
	Flags() http2.Flags
	Payload() []byte
}

// HeadersFrame represents an HTTP/2 HEADERS frame
type HeadersFrame struct {
	StreamId   uint32
	Fields     []hpack.HeaderField // Fields in wire order, including pseudo-fields and duplicates.
	Headers    map[string]string   // Compatibility lookup: last received value per name.
	EndStream  bool
	EndHeaders bool
	Priority   *PriorityParam
	PadLength  uint8
}

func (f *HeadersFrame) pseudoHeader(name string) string {
	if len(f.Fields) == 0 {
		return f.Headers[name]
	}
	for _, field := range f.Fields {
		if field.Name == name {
			return field.Value
		}
	}
	return ""
}

// HeaderValues returns every value for name in field order, including empty
// values. A frame constructed with Headers alone uses sorted key order. The
// returned slice can be modified independently of the frame.
func (f *HeadersFrame) HeaderValues(name string) []string {
	var values []string
	if len(f.Fields) > 0 {
		for _, field := range f.Fields {
			if strings.EqualFold(field.Name, name) {
				values = append(values, field.Value)
			}
		}
		return values
	}
	var keys []string
	for key := range f.Headers {
		if strings.EqualFold(key, name) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		values = append(values, f.Headers[key])
	}
	return values
}

func (f *HeadersFrame) Type() http2.FrameType { return http2.FrameHeaders }
func (f *HeadersFrame) StreamID() uint32      { return f.StreamId }
func (f *HeadersFrame) Flags() http2.Flags {
	var flags http2.Flags
	if f.EndStream {
		flags |= http2.FlagHeadersEndStream
	}
	if f.EndHeaders {
		flags |= http2.FlagHeadersEndHeaders
	}
	if f.Priority != nil {
		flags |= http2.FlagHeadersPriority
	}
	if f.PadLength > 0 {
		flags |= http2.FlagHeadersPadded
	}
	return flags
}
func (f *HeadersFrame) Payload() []byte { return nil } // Handled by HPACK encoder

// DataFrame represents an HTTP/2 DATA frame
type DataFrame struct {
	StreamId  uint32
	Data      []byte
	EndStream bool
	PadLength uint8
	Padded    bool // Set to encode the padding length byte even when PadLength is zero.
}

func (f *DataFrame) Type() http2.FrameType { return http2.FrameData }
func (f *DataFrame) StreamID() uint32      { return f.StreamId }
func (f *DataFrame) Flags() http2.Flags {
	var flags http2.Flags
	if f.EndStream {
		flags |= http2.FlagDataEndStream
	}
	if f.Padded || f.PadLength > 0 {
		flags |= http2.FlagDataPadded
	}
	return flags
}
func (f *DataFrame) Payload() []byte { return f.Data }

// Stream represents an HTTP/2 stream
type Stream struct {
	resetHandled    atomic.Bool   // a local reset was requested
	peerDone        chan struct{} // closed by the read loop on peer reset or exclusion
	receiveEnded    atomic.Bool   // no further receive credit is needed
	receiveDone     chan struct{} // wakes stream credit writes when the receive side ends
	receiveWindow   uint32        // remaining local stream window; guarded by Connection.mu
	receiveCredit   uint32        // consumed DATA bytes pending a stream WINDOW_UPDATE; response reader only
	responseTimer   *timing.Timer
	ID              uint32
	State           StreamState
	Request         *Request
	Response        *Response
	WindowSize      int32
	PeerWindowSize  int32
	Priority        *PriorityParam
	HeadersReceived bool
	DataReceived    bool
	Closed          bool

	// Multiplexing dispatch (v2.2.0+): the connection's single read loop routes
	// decoded frames for this stream into inbox. done is closed by the owning
	// request goroutine when it stops reading, so the read loop never blocks on a
	// finished/abandoned stream.
	inbox *frameInbox
	done  chan struct{}

	// Stream rejection wakes readers and writers even when the inbox is full.
	// The read loop publishes rejectedErr before closing rejected.
	rejected    chan struct{}
	rejectedErr error
}

func (s *Stream) endReceive() {
	if s.receiveEnded.CompareAndSwap(false, true) && s.receiveDone != nil {
		close(s.receiveDone)
	}
}

// StreamState represents the state of an HTTP/2 stream
type StreamState int

const (
	StateIdle StreamState = iota
	StateReservedLocal
	StateReservedRemote
	StateOpen
	StateHalfClosedLocal
	StateHalfClosedRemote
	StateClosed
)

// Request represents an HTTP/2 request
type Request struct {
	explicitTarget bool
	Trailers       []hpack.HeaderField
	headerFields   []hpack.HeaderField
	Method         string
	Path           string
	Authority      string
	Scheme         string
	Headers        map[string]string
	Body           []byte
	RawText        []byte // Original HTTP/1.1-style raw request
}

// Response represents an HTTP/2 response
type InformationalResponse struct {
	fieldOrder []string
	Status     int
	Headers    map[string][]string
}

type Response struct {
	headerOrder, trailerOrder []string
	Incomplete                bool   // Response processing stopped before a valid END_STREAM.
	Method                    string // Original request method for this stream.
	Informational             []InformationalResponse
	Status                    int
	StatusText                string
	Trailers                  map[string][]string
	Headers                   map[string][]string
	Body                      []byte
	BodyWriterBytes           int64 // Bytes accepted by Options.ResponseBodyWriter.
	Frames                    []Frame
	RawFrames                 [][]byte
	HTTPVersion               string

	// HTTP/2 specific metadata
	StreamID   uint32
	ServerPush []*PushPromise
	HPACKStats *HPACKStats
	FrameStats *FrameStats

	// Timing information
	TotalTime time.Duration   // Total time taken for the request
	Metrics   *timing.Metrics // Detailed timing metrics (DNS, TCP, TLS, TTFB)

	// Connection metadata (added for compatibility with HTTP/1.1 Response)
	TLSChainVerified      bool
	TLSResumed            bool
	LocalAddr, RemoteAddr string
	ConnectionID          uint64
	ConnectedIP           string // Actual IP address connected to
	ConnectedPort         int    // Actual port connected to
	NegotiatedProtocol    string // Negotiated protocol via ALPN (e.g., "h2")
	TLSVersion            string // TLS version used (e.g., "TLS 1.3")
	TLSCipherSuite        string // TLS cipher suite used
	TLSServerName         string // TLS Server Name (SNI)
	ConnectionReused      bool   // Whether connection was reused from pool

	// Proxy metadata (added for consistency with HTTP/1.1)
	ProxyUsed bool   // Whether an upstream proxy was used
	ProxyType string // Proxy type (http, https, socks4, socks5)
	ProxyAddr string // Proxy server address
}

// PushPromise represents a server push promise
type PushPromise struct {
	PromisedStreamID uint32
	Headers          map[string]string
	Response         *Response
}

// HPACKStats contains HPACK compression statistics
type HPACKStats struct {
	CompressedSize   int
	UncompressedSize int
	TableSize        int
	TableEntries     int
}

// FrameStats contains frame-level statistics
type FrameStats struct {
	FramesSent     int
	FramesReceived int
	BytesSent      int
	BytesReceived  int
	StreamsOpened  int
	StreamsClosed  int
}

// ConnectionPoolStats contains HTTP/2 connection pool statistics (DEF-5)
type ConnectionPoolStats struct {
	// Active connections currently in the pool
	ActiveConnections int

	// Total application streams created on connections currently in the pool
	TotalStreams int

	// Connection details (map of address to connection stats)
	Connections map[string]ConnectionStats
}

// ConnectionStats contains statistics for a single HTTP/2 connection
type ConnectionStats struct {
	Address       string    // Connection address (host:port)
	StreamsActive int       // Currently active streams on this connection
	StreamsTotal  int       // Total streams created on this connection
	LastActivity  time.Time // Last activity timestamp
	Ready         bool      // True if connection is ready for use
}

// frameWriteMutex serializes writes to the shared framer. Request-scoped
// waiters can leave the queue without interrupting the active writer.
type frameWriteMutex struct {
	once sync.Once
	slot chan struct{}
}

func (m *frameWriteMutex) slots() chan struct{} {
	m.once.Do(func() { m.slot = make(chan struct{}, 1) })
	return m.slot
}
func (m *frameWriteMutex) Lock()   { m.slots() <- struct{}{} }
func (m *frameWriteMutex) Unlock() { <-m.slot }
func (m *frameWriteMutex) TryLock() bool {
	select {
	case m.slots() <- struct{}{}:
		return true
	default:
		return false
	}
}
func (m *frameWriteMutex) lockContext(ctx context.Context) error {
	return m.lockUntil(ctx, nil)
}

func (m *frameWriteMutex) lockStream(ctx context.Context, stream *Stream) error {
	err := m.lockUntil(ctx, stream.rejected)
	if err == errWriteStopped {
		return stream.rejectedErr
	}
	return err
}

func (m *frameWriteMutex) lockUntil(ctx context.Context, stop <-chan struct{}) error {
	select {
	case m.slots() <- struct{}{}:
		if err := contextFailure(ctx); err != nil {
			m.Unlock()
			return err
		}
		select {
		case <-stop:
			m.Unlock()
			return errWriteStopped
		default:
			return nil
		}
	case <-ctx.Done():
		return contextFailure(ctx)
	case <-stop:
		return errWriteStopped
	}
}

// Connection represents an HTTP/2 connection
type Connection struct {
	chainVerified       bool // Origin handshake verified the certificate chain, including without SNI.
	id                  uint64
	address             string // configured origin, host:port
	proxyAddress        string // normalized proxy endpoint used to open the connection
	proxyType           string
	streamsCreated      int      // guarded by mu
	Conn                net.Conn // Underlying network connection
	Framer              *http2.Framer
	Encoder             *hpack.Encoder
	EncoderBuf          *bytes.Buffer // Buffer used by the encoder
	Decoder             *hpack.Decoder
	Streams             map[uint32]*Stream
	NextStreamID        uint32
	MaxConcurrent       uint32
	WindowSize          int32
	PeerWindowSize      int32
	Settings            map[http2.SettingID]uint32
	PeerSettings        map[http2.SettingID]uint32
	Closed              bool
	Ready               bool      // True when SETTINGS handshake is complete
	LastActivity        time.Time // Most recent wire or request activity
	disableHealthPing   bool
	controlWriteTimeout time.Duration
	lastPoolUse         time.Time    // Checkout, stream allocation completion or final stream release
	openingStreams      int          // Includes waiters for peer stream capacity
	PoolKey             string       // Pool key for this connection (v2.0.3+)
	Reused              bool         // True if connection was reused from pool (v2.0.3+)
	mu                  sync.RWMutex // Protects connection state (fields above)

	// Multiplexing (v2.2.0+): a single read loop owns all reads from Framer and
	// dispatches frames to per-stream inboxes. writeMu serializes ALL Framer writes
	// (request frames, window updates, settings/ping ACKs). closedCh is closed when
	// the read loop terminates; connErr holds the terminal error. goAway* record a
	// received GOAWAY so streams beyond LastStreamID can be retried.
	streamChanged     chan struct{} // guarded by mu
	receiveWindow     uint32        // remaining local connection window; read loop only
	upgradeWindow     uint32        // remaining legacy negotiation stream window; guarded by mu
	receiveCredit     uint32        // consumed DATA bytes across streams; read loop only
	upgradeCredit     uint32        // consumed DATA on negotiation stream 1; read loop only
	upgradeStreamOpen bool          // legacy h2c OPTIONS occupies stream 1
	windowChanged     chan struct{} // guarded by writeMu
	writeMu           frameWriteMutex
	closedCh          chan struct{}
	connErr           error
	goAwayErr         error // latest peer GOAWAY, guarded by mu
}

// Close gracefully closes the HTTP/2 connection (sends a GOAWAY).
func (c *Connection) Close() error {
	return c.shutdown(nil)
}

// fail tears the connection down due to a terminal error, recording cause as the
// connErr observed by waiting request goroutines. A connection protocol error triggers a best-effort GOAWAY.
// Repeated calls leave the original shutdown result intact.
func (c *Connection) fail(cause error) {
	_ = c.shutdown(cause)
}

// shutdown is the single teardown path for the connection. It marks the connection
// closed, records the terminal error, closes closedCh to wake every waiting request
// goroutine, optionally emits a best-effort GOAWAY, and closes the
// underlying socket (which unblocks the read loop). Idempotent.
func (c *Connection) shutdown(cause error) error {
	c.mu.Lock()
	if c.Closed {
		c.mu.Unlock()
		return nil
	}
	c.Closed = true
	c.connErr = cause
	if c.connErr == nil {
		c.connErr = net.ErrClosed
	}
	if c.goAwayErr != nil && !errors.Is(c.connErr, errGoAway) {
		c.connErr = errors.Join(c.goAwayErr, c.connErr)
	}
	if c.closedCh != nil {
		close(c.closedCh)
	}
	c.mu.Unlock()

	// Send a bounded best-effort GOAWAY for graceful or protocol shutdown.
	var code http2.ConnectionError
	if (cause == nil || errors.As(cause, &code)) && c.Framer != nil && c.writeMu.TryLock() {
		// A closing peer may never read GOAWAY. Bound this best-effort
		// notification and let socket closure interrupt any active writer.
		if c.Conn != nil {
			c.Conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		}
		c.Framer.WriteGoAway(0, http2.ErrCode(code), nil)
		c.writeMu.Unlock()
	}

	if c.Conn != nil {
		return c.Conn.Close()
	}
	return nil
}

// setReady marks the connection ready for use (SETTINGS handshake complete).
func (c *Connection) setReady() {
	c.mu.Lock()
	c.Ready = true
	c.lastPoolUse = time.Now()
	c.mu.Unlock()
}

// tryReuse checks eligibility and records checkout before idle retirement can win.
func (c *Connection) tryReuse() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.Ready || c.Closed || c.NextStreamID > maxClientStreamID || c.goAwayErr != nil {
		return false
	}
	c.Reused = true
	c.lastPoolUse = time.Now()
	return true
}

// isClosed reports whether the connection has been closed.
func (c *Connection) isClosed() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Closed
}

// DefaultOptions returns default HTTP/2 options (aligned with Go's native HTTP/2).
// All SETTINGS values are set to recommended defaults per RFC 7540.
func DefaultOptions() *Options {
	opts := &Options{
		MaxConcurrentStreams: 100,
		InitialWindowSize:    4194304,  // 4MB (same as Go's HTTP/2)
		MaxFrameSize:         16384,    // 16KB (RFC 7540 default)
		MaxHeaderListSize:    10485760, // 10MB (same as Go's HTTP/2)
		HeaderTableSize:      4096,     // 4KB (RFC 7540 default)
		DisableServerPush:    true,     // Disabled by default for security
		EnableCompression:    true,
		EnableMultiplexing:   false,
		ReuseConnection:      false,
		ShowFrameDetails:     false, // Deprecated
		TraceFrames:          false, // Deprecated
		EnableServerPush:     false, // Deprecated: kept for backward compatibility
	}
	// Debug flags default to false (zero values)
	opts.Debug.LogFrames = false
	opts.Debug.LogSettings = false
	opts.Debug.LogHeaders = false
	opts.Debug.LogData = false
	return opts
}

// ValidateOptions validates HTTP/2 options for RFC 7540 compliance (DEF-9)
func ValidateOptions(opts *Options) error {
	if opts == nil {
		return nil // nil options are OK, defaults will be used
	}

	// Validate MaxFrameSize (RFC 7540 Section 6.5.2)
	// MUST be between 16384 (2^14) and 16777215 (2^24-1)
	if opts.MaxFrameSize > 0 && (opts.MaxFrameSize < 16384 || opts.MaxFrameSize > 16777215) {
		return rawerrors.NewValidationError(fmt.Sprintf("MaxFrameSize must be between 16384 and 16777215 (RFC 7540), got %d", opts.MaxFrameSize))
	}

	// Validate InitialWindowSize (RFC 7540 Section 6.5.2)
	// MUST NOT exceed 2^31-1
	if opts.InitialWindowSize > (1<<31 - 1) {
		return rawerrors.NewValidationError(fmt.Sprintf("InitialWindowSize must not exceed 2147483647 (2^31-1), got %d", opts.InitialWindowSize))
	}

	return nil
}
