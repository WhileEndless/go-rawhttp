// Package transport provides the low-level HTTP transport implementation.
package transport

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/WhileEndless/go-rawhttp/internal/clientcert"
	"github.com/WhileEndless/go-rawhttp/internal/connid"
	"github.com/WhileEndless/go-rawhttp/internal/originname"
	"github.com/WhileEndless/go-rawhttp/internal/proxytunnel"
	"github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/timing"
)

// ProxyConfig provides detailed configuration for upstream proxy connections.
// This is a transport-layer copy of client.ProxyConfig to avoid circular dependencies.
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

// Config holds transport configuration.
type Config struct {
	// HTTP2 requests h2 ALPN on a dedicated, unpooled connection.
	HTTP2 bool
	// AllowHTTP1ALPN permits HTTP/1.1 selection on a dedicated HTTP2 connection.
	AllowHTTP1ALPN bool
	Scheme         string
	Host           string
	Port           int
	ConnectIP      string // Optional: specific IP to connect to (bypasses DNS)

	// TLS/SNI configuration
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
	DNSTimeout   time.Duration
	ReadTimeout  time.Duration
	WriteTimeout time.Duration

	// Connection pooling
	ReuseConnection bool

	// ForceNewConn forces a brand new connection, bypassing the idle pool (v2.2.0+).
	// Used on retry attempts so a stale-connection failure is not retried on another
	// (potentially equally stale) idle connection. The per-host connection cap
	// (MaxConnsPerHost) is still honored via slot reservation.
	ForceNewConn bool

	// Proxy configuration (v2.0.0+)
	// Holds the proxy configuration for upstream proxy support.
	// This is passed from client.Options.Proxy
	Proxy *ProxyConfig

	// Custom CA certificates (PEM format)
	CustomCACerts [][]byte

	// Client certificate for mutual TLS (mTLS authentication)
	ClientCertPEM  []byte // Client certificate in PEM format
	ClientKeyPEM   []byte // Client private key in PEM format
	ClientCertFile string // Path to client certificate file
	ClientKeyFile  string // Path to client private key file

	// TLSConfig allows direct passthrough of crypto/tls.Config for full TLS control.
	// If nil, default configuration will be used based on other options.
	// Note: InsecureTLS flag will override InsecureSkipVerify if set to true.
	TLSConfig *tls.Config

	// SSL/TLS Protocol Version Control (v1.2.0+)
	MinTLSVersion    uint16                   // Minimum SSL/TLS version
	MaxTLSVersion    uint16                   // Maximum SSL/TLS version
	TLSRenegotiation tls.RenegotiationSupport // TLS renegotiation support
	CipherSuites     []uint16                 // Allowed cipher suites
}

// ConnectionMetadata holds metadata about the established connection
type ConnectionMetadata struct {
	unpooled bool
	// Basic connection info
	ConnectedIP        string
	ConnectedPort      int
	NegotiatedProtocol string
	ConnectionReused   bool

	// Socket-level information
	LocalAddr    string // Local socket address
	RemoteAddr   string // Remote socket address
	ConnectionID uint64 // Unique identifier for this connection

	// TLS information
	TLSVersion     string
	TLSCipherSuite string
	TLSServerName  string

	// Enhanced TLS metadata
	TLSSessionID     string // TLS session ID (hex-encoded)
	TLSALPN          string
	TLSChainVerified bool // Go verified the peer certificate chain.
	TLSResumed       bool // Whether TLS session was resumed

	// Proxy metadata (v2.0.0+)
	ProxyUsed bool   // Whether request went through proxy
	ProxyType string // Proxy type: "http", "https", "socks4", "socks5"
	ProxyAddr string // Proxy address: "proxy.com:8080"

	// Connection pooling (v2.0.3+)
	PoolKey string // Pool key used for this connection (includes proxy info)
}

// PoolConfig holds connection pool configuration.
// All fields have sensible defaults for backward compatibility.
type PoolConfig struct {
	// MaxIdleConnsPerHost is the maximum number of idle connections to keep per host.
	// Default: 2 (matches Go net/http default)
	MaxIdleConnsPerHost int

	// MaxConnsPerHost is the maximum total connections (idle + active) per host.
	// 0 means no limit. Default: 0 (unlimited)
	MaxConnsPerHost int

	// MaxIdleTime is the maximum time a connection can be idle before cleanup.
	// Default: 90 seconds
	MaxIdleTime time.Duration

	// WaitTimeout is how long to wait for a connection when pool is exhausted.
	// 0 means no wait (return error immediately). Default: 0
	WaitTimeout time.Duration

	// --- Stale Connection Handling (v2.1.1+) ---

	// TCPKeepAlive enables OS-level TCP keep-alive probes.
	// This helps detect dead connections at the TCP level.
	// Default: true
	TCPKeepAlive bool

	// TCPKeepAlivePeriod is the interval between TCP keep-alive probes.
	// Only used if TCPKeepAlive is true. Default: 30 seconds
	TCPKeepAlivePeriod time.Duration

	// StaleCheckThreshold is how long after last use to check connection liveness.
	// Connections used more recently than this are assumed alive.
	// Default: 1 second (reduced from 5s in v2.1.0)
	StaleCheckThreshold time.Duration
}

// DefaultPoolConfig returns the default pool configuration.
func DefaultPoolConfig() PoolConfig {
	return PoolConfig{
		MaxIdleConnsPerHost: 2,
		MaxConnsPerHost:     0, // unlimited
		MaxIdleTime:         90 * time.Second,
		WaitTimeout:         0, // no blocking
		TCPKeepAlive:        true,
		TCPKeepAlivePeriod:  30 * time.Second,
		StaleCheckThreshold: 1 * time.Second,
	}
}

// pooledConnection wraps a connection with metadata
type pooledConnection struct {
	conn      net.Conn
	metadata  ConnectionMetadata
	lastUsed  time.Time
	keepAlive bool
	createdAt time.Time // v2.1.0+: for connection age tracking
}

// hostPool manages connections for a single host:port key.
type hostPool struct {
	mu        sync.Mutex
	idle      []*pooledConnection // slice of idle connections (LIFO)
	numActive int                 // count of connections currently in use
	waiters   int                 // capacity waiters registered with cond
	retired   bool                // removed by idle cleanup
	cond      *sync.Cond          // condition variable for blocking wait
}

// newHostPool creates a new host pool.
func newHostPool() *hostPool {
	hp := &hostPool{
		idle: make([]*pooledConnection, 0, 4),
	}
	hp.cond = sync.NewCond(&hp.mu)
	return hp
}

// Transport handles the network connection and protocol negotiation.
type Transport struct {
	resolver   *net.Resolver
	hostPools  sync.Map   // map[string]*hostPool (key: "host:port" or proxy-aware key)
	poolConfig PoolConfig // Pool configuration

	// Pool statistics (atomic counters)
	statsConnectionsReused  atomic.Uint64 // Lifetime count of reused connections
	statsConnectionsCreated atomic.Uint64 // Lifetime count of new connections
	statsWaitTimeouts       atomic.Uint64 // Count of wait timeouts (when MaxConnsPerHost exceeded)

	// Lifecycle management
	poolMu    sync.RWMutex // serializes host pool creation with shutdown
	closeOnce sync.Once
	closeErr  error
	stopChan  chan struct{}  // Channel to signal cleanup goroutine to stop
	wg        sync.WaitGroup // WaitGroup to track running goroutines
}

// PoolStats provides read-only statistics about the connection pool.
type PoolStats struct {
	ActiveConns  int                      // Currently in use (checked out)
	IdleConns    int                      // Idle in pool (available)
	TotalReused  int                      // Lifetime reuse count
	TotalCreated int                      // Lifetime creation count (v2.1.0+)
	WaitTimeouts int                      // Lifetime wait timeout count (v2.1.0+)
	HostStats    map[string]HostPoolStats // Per-host statistics (v2.1.0+)
}

// HostPoolStats provides statistics for a single host pool.
type HostPoolStats struct {
	ActiveConns int
	IdleConns   int
}

// New creates a new Transport instance with default pool configuration.
func New() *Transport {
	return NewWithConfig(DefaultPoolConfig())
}

// NewWithConfig creates a new Transport with custom pool configuration.
func NewWithConfig(config PoolConfig) *Transport {
	// Apply defaults for zero values
	if config.MaxIdleConnsPerHost <= 0 {
		config.MaxIdleConnsPerHost = 2
	}
	if config.MaxIdleTime <= 0 {
		config.MaxIdleTime = 90 * time.Second
	}
	// v2.1.1+: Apply defaults for stale connection handling
	if config.TCPKeepAlivePeriod <= 0 {
		config.TCPKeepAlivePeriod = 30 * time.Second
	}
	if config.StaleCheckThreshold <= 0 {
		config.StaleCheckThreshold = 1 * time.Second
	}
	// Note: TCPKeepAlive defaults to false (zero value), but DefaultPoolConfig sets it to true

	t := &Transport{
		resolver:   net.DefaultResolver,
		poolConfig: config,
		stopChan:   make(chan struct{}),
	}
	// Start connection pool cleanup goroutine
	t.wg.Add(1)
	go t.cleanupIdleConnections()
	return t
}

// NewWithResolver creates a new Transport with a custom resolver and default pool config.
func NewWithResolver(resolver *net.Resolver) *Transport {
	return NewWithResolverAndConfig(resolver, DefaultPoolConfig())
}

// NewWithResolverAndConfig creates a new Transport with custom resolver and pool config.
func NewWithResolverAndConfig(resolver *net.Resolver, config PoolConfig) *Transport {
	// Apply defaults for zero values
	if config.MaxIdleConnsPerHost <= 0 {
		config.MaxIdleConnsPerHost = 2
	}
	if config.MaxIdleTime <= 0 {
		config.MaxIdleTime = 90 * time.Second
	}
	// v2.1.1+: Apply defaults for stale connection handling
	if config.TCPKeepAlivePeriod <= 0 {
		config.TCPKeepAlivePeriod = 30 * time.Second
	}
	if config.StaleCheckThreshold <= 0 {
		config.StaleCheckThreshold = 1 * time.Second
	}

	t := &Transport{
		resolver:   resolver,
		poolConfig: config,
		stopChan:   make(chan struct{}),
	}
	t.wg.Add(1)
	go t.cleanupIdleConnections()
	return t
}

// GetPoolConfig returns the current pool configuration.
func (t *Transport) GetPoolConfig() PoolConfig {
	return t.poolConfig
}

// Connect establishes a connection based on the configuration.
// Returns the connection and metadata about the connection.
func (t *Transport) Connect(ctx context.Context, config Config, timer *timing.Timer) (net.Conn, *ConnectionMetadata, error) {
	if t.isClosed() {
		return nil, nil, net.ErrClosed
	}
	if err := config.ValidateTarget(); err != nil {
		return nil, nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, nil, errors.WithContextCause(ctx, err)
	}
	originHost, err := originname.ASCII(config.Host)
	if err != nil {
		return nil, nil, err
	}

	// Mutable trust stores, certificate callbacks and certificate files have no
	// stable pool identity.
	if config.HTTP2 || config.TLSConfig != nil || config.ClientCertFile != "" || config.ClientKeyFile != "" || (config.Proxy != nil && config.Proxy.TLSConfig != nil) {
		config.ReuseConnection = false
	}
	metadata := &ConnectionMetadata{unpooled: !config.ReuseConnection}

	// Create a connection pool key that includes proxy information if present
	// This ensures different proxies use different pooled connections
	var poolKey string
	var endpoint proxytunnel.Endpoint
	if config.Proxy != nil {
		proxy := config.Proxy
		var err error
		endpoint, err = proxytunnel.NormalizeEndpoint(proxy.Type, proxy.Host, proxy.Port)
		if err != nil {
			return nil, nil, err
		}
		poolKey = fmt.Sprintf("%s:%s->%s:%d", proxy.Type, endpoint.Address, config.Host, config.Port)
	} else {
		// Direct connection: just use target address
		poolKey = fmt.Sprintf("%s:%d", config.Host, config.Port)
	}
	config.Host = originHost

	if strings.EqualFold(config.Scheme, "https") || config.ConnectIP != "" || config.SNI != "" {
		poolKey += fmt.Sprintf("|%q|%q|%q|%t|%t|%d|%d|%#v|%d", config.Scheme, config.ConnectIP, config.SNI, config.DisableSNI, config.InsecureTLS, config.MinTLSVersion, config.MaxTLSVersion, config.CipherSuites, config.TLSRenegotiation)
	}
	if config.ReuseConnection && (config.Proxy != nil || len(config.CustomCACerts) > 0 || len(config.ClientCertPEM) > 0 || len(config.ClientKeyPEM) > 0) {
		// Hash rather than expose credentials in pool statistics and errors.
		identity := []any{config.CustomCACerts, config.ClientCertPEM, config.ClientKeyPEM}
		if p := config.Proxy; p != nil {
			// Quote proxy strings before JSON encoding so opaque credential and
			// header bytes retain their identity even outside UTF-8.
			identity = append(identity, fmt.Sprintf("%#v", p))
			if p.Type == "https" {
				identity = append(identity, config.InsecureTLS)
			}
		}
		secret, _ := json.Marshal(identity)
		poolKey += fmt.Sprintf("|%x", sha256.Sum256(secret))
	}

	if config.ReuseConnection {
		conn, meta, err := t.checkout(ctx, poolKey, &config)
		if err != nil {
			return nil, nil, err
		}
		if conn != nil {
			meta.ConnectionReused = true
			meta.PoolKey = poolKey
			return conn, meta, nil
		}
	}

	dialSucceeded := false
	if config.ReuseConnection {
		defer func() {
			if !dialSucceeded {
				value, ok := t.hostPools.Load(poolKey)
				if !ok {
					return
				}
				hp := value.(*hostPool)
				hp.mu.Lock()
				hp.numActive--
				hp.cond.Signal()
				hp.mu.Unlock()
			}
		}()
	}
	var tlsConfig *tls.Config
	if config.Scheme == "https" {
		var err error
		tlsConfig, err = clientcert.Prepare(config.TLSConfig, clientcert.Options{
			Bundles: config.CustomCACerts,
			CertPEM: config.ClientCertPEM, KeyPEM: config.ClientKeyPEM,
			CertFile: config.ClientCertFile, KeyFile: config.ClientKeyFile,
			MinVersion: config.MinTLSVersion, MaxVersion: config.MaxTLSVersion,
			CipherSuites: config.CipherSuites, Renegotiation: config.TLSRenegotiation,
		})
		if err != nil {
			return nil, nil, errors.NewTLSError(config.Host, config.Port, err)
		}
	}
	// Setup timeouts
	connTimeout := config.ConnTimeout
	if connTimeout <= 0 {
		connTimeout = 10 * time.Second
	}

	// Resolve DNS if needed
	addresses, err := t.resolveAddresses(ctx, config, timer)
	if err != nil {
		return nil, nil, err
	}

	// Store resolved IP in metadata
	dialAddr := addresses[0]
	host, portStr, _ := net.SplitHostPort(dialAddr)
	metadata.ConnectedIP = host
	if port, err := strconv.Atoi(portStr); err == nil {
		metadata.ConnectedPort = port
	}

	var conn net.Conn

	// Connect through proxy if configured
	if config.Proxy != nil {
		conn, metadata, err = t.connectViaProxy(ctx, config, endpoint, dialAddr, connTimeout, timer, metadata)
		if err != nil {
			return nil, nil, err // Error already wrapped by connectViaProxy
		}
	} else {
		// Direct TCP connection
		dialCtx, cancel := context.WithTimeout(ctx, connTimeout)
		defer cancel()
		for i, addr := range addresses {
			deadline, _ := dialCtx.Deadline()
			conn, err = t.connectTCP(dialCtx, addr, time.Until(deadline)/time.Duration(len(addresses)-i), timer)
			if err == nil {
				metadata.ConnectedIP, _, _ = net.SplitHostPort(addr)
				break
			}
			if dialCtx.Err() != nil {
				break
			}
		}
		if err != nil {
			return nil, nil, errors.NewConnectionError(config.Host, config.Port, err)
		}
	}

	// Populate socket-level metadata
	if conn.LocalAddr() != nil {
		metadata.LocalAddr = conn.LocalAddr().String()
	}
	if conn.RemoteAddr() != nil {
		metadata.RemoteAddr = conn.RemoteAddr().String()
	}
	// Generate unique connection ID
	metadata.ConnectionID = connid.Next()

	// Upgrade to TLS if needed
	if strings.EqualFold(config.Scheme, "https") {
		plain := conn
		conn, err = t.upgradeTLS(ctx, conn, config, tlsConfig, timer, metadata)
		if err != nil {
			// conn may be nil if upgradeTLS failed, add defensive check
			plain.Close()
			return nil, nil, errors.NewTLSError(config.Host, config.Port, err)
		}
		requireHTTP2 := config.HTTP2 && !(config.AllowHTTP1ALPN && IsHTTP1ALPN(metadata.TLSALPN))
		if err := CheckOriginALPN(config.Host, config.Port, metadata.TLSALPN, requireHTTP2); err != nil {
			conn.Close()
			return nil, nil, err
		}
	} else {
		metadata.NegotiatedProtocol = "HTTP/1.1"
	}

	// Store pool key in metadata for release/close operations
	metadata.PoolKey = poolKey

	// Track new connection creation for stats
	if config.ReuseConnection {
		t.statsConnectionsCreated.Add(1)
	}

	if t.isClosed() {
		conn.Close()
		return nil, nil, net.ErrClosed
	}
	dialSucceeded = true
	return conn, metadata, nil
}

// ValidateTarget checks the origin and SNI options before opening or reusing a connection.
func (config Config) ValidateTarget() error {
	if config.Host == "" {
		return errors.NewValidationError("host cannot be empty")
	}
	if config.Port <= 0 || config.Port > 65535 {
		return errors.NewValidationError("port must be between 1 and 65535")
	}
	if config.Scheme != "http" && config.Scheme != "https" {
		return errors.NewValidationError("scheme must be http or https")
	}

	// Validate conflicting options (DEF-1)
	if config.DisableSNI && config.SNI != "" {
		return errors.NewValidationError("cannot set both DisableSNI=true and SNI (conflicting options)")
	}

	return nil
}

func (t *Transport) resolveAddresses(ctx context.Context, config Config, timer *timing.Timer) ([]string, error) {
	// If ConnectIP is specified, use it directly
	if config.ConnectIP != "" {
		dialAddr := net.JoinHostPort(config.ConnectIP, strconv.Itoa(config.Port))
		return []string{dialAddr}, nil
	}

	if config.Proxy != nil && config.Proxy.ResolveDNSViaProxy {
		switch config.Proxy.Type {
		case "http", "https", "socks5":
			return []string{net.JoinHostPort(config.Host, strconv.Itoa(config.Port))}, nil
		}
	}

	// Perform DNS resolution with separate timeout
	timer.StartDNS()
	defer timer.EndDNS()

	dnsTimeout := config.DNSTimeout
	if dnsTimeout <= 0 {
		dnsTimeout = config.ConnTimeout // Fallback to connection timeout
	}
	if dnsTimeout <= 0 {
		dnsTimeout = 5 * time.Second // Default DNS timeout
	}

	ctxLookup, cancel := context.WithTimeout(ctx, dnsTimeout)
	defer cancel()

	if config.Proxy != nil && config.Proxy.Type == "socks4" {
		ip, err := proxytunnel.SOCKS4IPv4(ctxLookup, t.resolver, config.Host)
		if err != nil {
			return nil, err
		}
		return []string{net.JoinHostPort(ip.String(), strconv.Itoa(config.Port))}, nil
	}

	lookupHost := config.Host
	if config.Proxy != nil && config.Proxy.Type == "socks5" {
		var err error
		lookupHost, err = proxytunnel.SOCKS5Host(lookupHost)
		if err != nil {
			return nil, err
		}
	}
	addrs, err := t.resolver.LookupIPAddr(ctxLookup, lookupHost)
	if err != nil {
		return nil, errors.NewDNSError(config.Host, err)
	}

	if len(addrs) == 0 {
		return nil, errors.NewDNSError(config.Host, errors.NewValidationError("no IP addresses found"))
	}

	addresses := make([]string, 0, len(addrs))
	for _, ip := range addrs {
		addresses = append(addresses, net.JoinHostPort(ip.String(), strconv.Itoa(config.Port)))
	}
	return addresses, nil
}

func (t *Transport) connectTCP(ctx context.Context, dialAddr string, timeout time.Duration, timer *timing.Timer) (net.Conn, error) {
	timer.StartTCP()
	defer timer.EndTCP()

	dialer := &net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", dialAddr)
	if err != nil {
		return nil, err
	}

	// Enable TCP Keep-Alive if configured (v2.1.1+)
	if t.poolConfig.TCPKeepAlive {
		if tcpConn, ok := conn.(*net.TCPConn); ok {
			tcpConn.SetKeepAlive(true)
			tcpConn.SetKeepAlivePeriod(t.poolConfig.TCPKeepAlivePeriod)
		}
	}

	return conn, nil
}

// IsHTTP1ALPN reports whether a TLS connection can carry HTTP/1.1.
func IsHTTP1ALPN(selected string) bool {
	return selected == "" || selected == "http/1.1"
}

// CheckOriginALPN validates the selected origin protocol before application I/O.
func CheckOriginALPN(host string, port int, selected string, requireHTTP2 bool) error {
	var failure *errors.Error
	if requireHTTP2 {
		if selected == "h2" {
			return nil
		}
		failure = errors.NewHTTP2NegotiationError(selected)
	} else {
		if IsHTTP1ALPN(selected) {
			return nil
		}
		failure = errors.NewProtocolError(fmt.Sprintf("HTTP/1 cannot use negotiated ALPN %q", selected), nil)
		failure.Op = "alpn"
	}
	failure.Host, failure.Port = host, port
	failure.Addr = net.JoinHostPort(host, strconv.Itoa(port))
	return failure
}

func (t *Transport) upgradeTLS(ctx context.Context, conn net.Conn, config Config, tlsConfig *tls.Config, timer *timing.Timer, metadata *ConnectionMetadata) (net.Conn, error) {
	timer.StartTLS()
	defer timer.EndTLS()

	// Set TLS handshake timeout (default to connection timeout or 10s)
	handshakeTimeout := config.ConnTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = 10 * time.Second
	}

	// Create a context with TLS-specific timeout
	tlsCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()

	if tlsConfig.NextProtos == nil {
		if config.HTTP2 && config.AllowHTTP1ALPN {
			tlsConfig.NextProtos = []string{"h2", "http/1.1"}
		} else if config.HTTP2 {
			tlsConfig.NextProtos = []string{"h2"}
		} else {
			tlsConfig.NextProtos = []string{"http/1.1"}
		}
	}
	if config.InsecureTLS {
		tlsConfig.InsecureSkipVerify = true
	}

	verifyChain := !tlsConfig.InsecureSkipVerify
	ConfigureSNI(tlsConfig, config.SNI, config.DisableSNI, config.Host)

	tlsConn := tls.Client(conn, tlsConfig)
	if err := tlsConn.HandshakeContext(tlsCtx); err != nil {
		conn.Close() // Close original TCP connection to prevent resource leak
		return nil, err
	}

	// Fill TLS metadata
	state := tlsConn.ConnectionState()
	metadata.TLSServerName = state.ServerName
	metadata.TLSVersion = t.tlsVersionString(state.Version)
	metadata.TLSCipherSuite = tls.CipherSuiteName(state.CipherSuite)
	metadata.TLSALPN = state.NegotiatedProtocol
	metadata.NegotiatedProtocol = state.NegotiatedProtocol
	if metadata.NegotiatedProtocol == "" && (!config.HTTP2 || config.AllowHTTP1ALPN) {
		metadata.NegotiatedProtocol = "HTTP/1.1"
	}

	// Enhanced TLS metadata
	// Without SNI the transport verifies the DNS identity in its callback.
	metadata.TLSChainVerified = verifyChain || len(state.VerifiedChains) > 0
	metadata.TLSResumed = state.DidResume

	// BUG-10: TLS Session ID handling
	// IMPORTANT: TLSSessionID is unreliable and should not be used for session tracking.
	// Reasons:
	// 1. TLS 1.3 uses session tickets instead of session IDs (not exposed in Go's crypto/tls)
	// 2. Go's crypto/tls does not expose the actual session ID from TLS 1.2 handshake
	// 3. state.TLSUnique is a channel binding value (RFC 5929), NOT a session ID
	//
	// RECOMMENDATION: Use TLSResumed field instead to detect session resumption.
	// This field is reliable across all TLS versions.
	//
	// We set TLSSessionID to TLSUnique for backward compatibility, but it should
	// only be used for debugging, not for security-critical session tracking.
	if len(state.TLSUnique) > 0 {
		metadata.TLSSessionID = hex.EncodeToString(state.TLSUnique)
	} else {
		// TLS 1.3 or session resumption - no TLSUnique available
		metadata.TLSSessionID = ""
	}

	return tlsConn, nil
}

// tlsVersionString converts TLS version constant to string
func (t *Transport) tlsVersionString(version uint16) string {
	switch version {
	case tls.VersionTLS10:
		return "TLS 1.0"
	case tls.VersionTLS11:
		return "TLS 1.1"
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS13:
		return "TLS 1.3"
	default:
		return fmt.Sprintf("Unknown TLS version: 0x%04X", version)
	}
}

// getOrCreateHostPool retrieves or creates a host pool for the given key.
func (t *Transport) getOrCreateHostPool(key string) *hostPool {
	if val, ok := t.hostPools.Load(key); ok {
		return val.(*hostPool)
	}
	t.poolMu.RLock()
	defer t.poolMu.RUnlock()
	if t.isClosed() {
		return nil
	}
	val, _ := t.hostPools.LoadOrStore(key, newHostPool())
	return val.(*hostPool)
}

// checkout returns an idle socket or reserves one active slot for a new dial.
func (t *Transport) checkout(ctx context.Context, key string, config *Config) (net.Conn, *ConnectionMetadata, error) {
	var hp *hostPool
	for {
		hp = t.getOrCreateHostPool(key)
		if hp == nil {
			return nil, nil, net.ErrClosed
		}
		hp.mu.Lock()
		if !hp.retired {
			break
		}
		// A sweep removed this key between lookup and lock acquisition.
		hp.mu.Unlock()
	}
	defer hp.mu.Unlock()
	if err := t.waitForCapacity(ctx, hp, config); err != nil {
		return nil, nil, err
	}
	if config.ForceNewConn {
		// A forced dial occupies a new physical socket. At the total limit
		// retire the oldest idle socket, preserving the most recently used ones.
		if limit := t.poolConfig.MaxConnsPerHost; limit > 0 && hp.numActive+len(hp.idle) >= limit {
			oldest := hp.idle[0]
			hp.idle[0] = nil
			hp.idle = hp.idle[1:]
			oldest.conn.Close()
		}
		hp.numActive++
		return nil, nil, nil
	}

	// Try to get an idle connection (LIFO - most recently used first)
	for len(hp.idle) > 0 {
		n := len(hp.idle)
		pc := hp.idle[n-1]
		hp.idle = slices.Delete(hp.idle, n-1, n)

		// Skip stale connections
		if time.Since(pc.lastUsed) > t.poolConfig.MaxIdleTime {
			pc.conn.Close()
			continue
		}

		// Skip liveness check for recently used connections (configurable since v2.1.1)
		recentlyUsed := time.Since(pc.lastUsed) < t.poolConfig.StaleCheckThreshold
		if !recentlyUsed && !t.isConnectionAlive(pc.conn) {
			pc.conn.Close()
			continue
		}

		// Found a valid connection - mark as active
		hp.numActive++
		t.statsConnectionsReused.Add(1)

		metaCopy := pc.metadata
		return pc.conn, &metaCopy, nil
	}

	// Reserve a slot for new connection
	hp.numActive++
	return nil, nil, nil
}

// waitForCapacity runs under hp.mu. Once a slot is available, all ordinary
// checkouts inspect idle sockets using the same age and liveness checks.
func (t *Transport) waitForCapacity(ctx context.Context, hp *hostPool, config *Config) error {
	maxConns := t.poolConfig.MaxConnsPerHost
	var deadline time.Time
	for {
		if t.isClosed() {
			return net.ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return errors.WithContextCause(ctx, err)
		}
		if maxConns <= 0 || hp.numActive < maxConns {
			return nil
		}
		if t.poolConfig.WaitTimeout <= 0 {
			err := errors.NewConnectionError(config.Host, config.Port, fmt.Errorf("connection pool exhausted (max: %d)", maxConns))
			err.Op = "pool_wait"
			return err
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(t.poolConfig.WaitTimeout)
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			t.statsWaitTimeouts.Add(1)
			err := errors.NewTimeoutError("pool_wait", t.poolConfig.WaitTimeout)
			err.Host, err.Port = config.Host, config.Port
			err.Addr = net.JoinHostPort(config.Host, strconv.Itoa(config.Port))
			return err
		}
		hp.waiters++
		waitPool(ctx, hp, wait)
		hp.waiters--
	}
}

// waitPool holds hp.mu across registration, avoiding a lost wakeup when a
// cancellation or timer fires just before Cond.Wait unlocks the mutex.
func waitPool(ctx context.Context, hp *hostPool, wait time.Duration) {
	wake := func() { hp.mu.Lock(); hp.cond.Broadcast(); hp.mu.Unlock() }
	stop := context.AfterFunc(ctx, wake)
	timer := time.AfterFunc(wait, wake)
	hp.cond.Wait()
	stop()
	timer.Stop()
}

// ReleaseConnection marks a connection as available for reuse
func (t *Transport) ReleaseConnection(host string, port int, conn net.Conn) {
	t.ReleaseConnectionWithMetadata(host, port, conn, nil)
}

// ReleaseConnectionWithMetadata marks a connection as available for reuse using metadata pool key
func (t *Transport) ReleaseConnectionWithMetadata(host string, port int, conn net.Conn, metadata *ConnectionMetadata) {
	if metadata != nil && metadata.unpooled {
		conn.Close()
		return
	}
	// Use pool key from metadata if available (v2.0.3+), otherwise fallback to old format
	var key string
	if metadata != nil && metadata.PoolKey != "" {
		key = metadata.PoolKey
	} else {
		key = fmt.Sprintf("%s:%d", host, port)
	}

	val, ok := t.hostPools.Load(key)
	if !ok {
		// No pool for this key, just close the connection
		conn.Close()
		return
	}

	hp := val.(*hostPool)
	hp.mu.Lock()
	defer hp.mu.Unlock()

	if t.isClosed() {
		conn.Close()
		return
	}

	// Connection is no longer active
	hp.numActive--

	// Check if we can add this connection back to idle pool
	idleCount := len(hp.idle)
	if idleCount >= t.poolConfig.MaxIdleConnsPerHost {
		// Too many idle connections, close this one
		conn.Close()
		hp.cond.Signal()
		return
	}

	// Add connection back to idle pool
	pc := &pooledConnection{
		conn:      conn,
		lastUsed:  time.Now(),
		keepAlive: true,
		createdAt: time.Now(),
	}
	// Copy metadata if available
	if metadata != nil {
		pc.metadata = *metadata
	}

	hp.idle = append(hp.idle, pc)

	// Signal waiting goroutines
	hp.cond.Signal()
}

// CloseConnection closes and removes a connection from the pool
func (t *Transport) CloseConnection(host string, port int, conn net.Conn) {
	t.CloseConnectionWithMetadata(host, port, conn, nil)
}

// CloseConnectionWithMetadata closes and removes a connection from the pool using metadata pool key
func (t *Transport) CloseConnectionWithMetadata(host string, port int, conn net.Conn, metadata *ConnectionMetadata) {
	if metadata != nil && metadata.unpooled {
		conn.Close()
		return
	}
	// Use pool key from metadata if available (v2.0.3+), otherwise fallback to old format
	var key string
	if metadata != nil && metadata.PoolKey != "" {
		key = metadata.PoolKey
	} else {
		key = fmt.Sprintf("%s:%d", host, port)
	}

	val, ok := t.hostPools.Load(key)
	if !ok {
		// Not in pool, just close it
		conn.Close()
		return
	}

	hp := val.(*hostPool)
	hp.mu.Lock()
	defer hp.mu.Unlock()

	// Check if connection is in idle list
	for i, pc := range hp.idle {
		if pc.conn == conn {
			// Connection was idle, remove from list and close
			hp.idle = slices.Delete(hp.idle, i, i+1)
			pc.conn.Close()
			hp.cond.Signal()
			return
		}
	}

	// Connection was active (checked out), decrement counter and close
	hp.numActive--
	conn.Close()
	hp.cond.Signal()
}

// isConnectionAlive checks if a connection is still alive
// Note: This is a best-effort check. It may return false positives (marking
// good connections as dead) if server sends unexpected data like late frames.
// This is acceptable as it only causes unnecessary connection recreation.
func (t *Transport) isConnectionAlive(conn net.Conn) bool {
	// Set a very short read deadline to check if connection is alive
	conn.SetReadDeadline(time.Now().Add(1 * time.Millisecond))
	defer conn.SetReadDeadline(time.Time{})

	one := make([]byte, 1)
	_, err := conn.Read(one)

	// Check for timeout first (expected for idle connection)
	if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		return true
	}

	// If we read data without error, connection is alive
	// Note: This shouldn't happen in HTTP/1.1 keep-alive, but it's not necessarily
	// an error. For HTTP/2, servers might send frames. We conservatively mark as dead
	// to avoid dealing with buffering the data, but this is safe (just inefficient).
	if err == nil {
		return false // Conservative: mark as dead to recreate connection
	}

	// Any other error (EOF, etc.) means connection is dead
	return false
}

// PoolStats returns current connection pool statistics.
// This is a read-only snapshot of the pool state.
func (t *Transport) PoolStats() PoolStats {
	stats := PoolStats{
		HostStats: make(map[string]HostPoolStats),
	}

	t.hostPools.Range(func(key, value interface{}) bool {
		hp := value.(*hostPool)
		hp.mu.Lock()

		idleCount := len(hp.idle)
		activeCount := hp.numActive

		hostStats := HostPoolStats{
			ActiveConns: activeCount,
			IdleConns:   idleCount,
		}

		stats.ActiveConns += activeCount
		stats.IdleConns += idleCount
		stats.HostStats[key.(string)] = hostStats

		hp.mu.Unlock()
		return true
	})

	stats.TotalReused = int(t.statsConnectionsReused.Load())
	stats.TotalCreated = int(t.statsConnectionsCreated.Load())
	stats.WaitTimeouts = int(t.statsWaitTimeouts.Load())

	return stats
}

// cleanupIdleConnections periodically removes stale idle connections from pool
func (t *Transport) cleanupIdleConnections() {
	defer t.wg.Done()

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			t.expireIdlePools(time.Now())
		case <-t.stopChan:
			// Cleanup and exit
			return
		}
	}
}

func (t *Transport) expireIdlePools(now time.Time) {
	t.hostPools.Range(func(key, value any) bool {
		hp := value.(*hostPool)
		hp.mu.Lock()
		defer hp.mu.Unlock()

		hp.idle = slices.DeleteFunc(hp.idle, func(pc *pooledConnection) bool {
			if now.Sub(pc.lastUsed) <= t.poolConfig.MaxIdleTime {
				return false
			}
			pc.conn.Close()
			return true
		})
		if len(hp.idle) == 0 {
			hp.idle = nil
			if hp.numActive == 0 && hp.waiters == 0 {
				hp.retired = true
				t.hostPools.CompareAndDelete(key, hp)
			}
		}
		return true
	})
}

// connectViaProxy connects to the target through an upstream proxy.
// Returns connection and updates metadata with proxy information.
func (t *Transport) connectViaProxy(ctx context.Context, config Config, endpoint proxytunnel.Endpoint, targetAddr string, timeout time.Duration, timer *timing.Timer, metadata *ConnectionMetadata) (net.Conn, *ConnectionMetadata, error) {
	proxy := config.Proxy
	// Use proxy-specific timeout if configured
	proxyTimeout := proxy.ConnTimeout
	if proxyTimeout <= 0 {
		proxyTimeout = timeout
	}
	ctx, cancel := context.WithTimeout(ctx, proxyTimeout)
	defer cancel()

	// Update metadata
	proxyAddr := endpoint.Address
	metadata.ProxyUsed = true
	metadata.ProxyType = proxy.Type
	metadata.ProxyAddr = proxyAddr

	timer.StartTCP()
	defer timer.EndTCP()

	var conn net.Conn
	var err error

	// Route to appropriate proxy handler
	switch proxy.Type {
	case "http", "https":
		conn, err = t.connectViaHTTPProxy(ctx, proxy, endpoint, config, targetAddr)
	case "socks4":
		conn, err = proxytunnel.DialSOCKS4(ctx, t.resolver, proxyAddr, targetAddr, proxy.Username)
	case "socks5":
		conn, err = proxytunnel.DialSOCKS5(ctx, proxyAddr, targetAddr, proxy.Username, proxy.Password, nil)
	default:
		return nil, nil, errors.NewValidationError(fmt.Sprintf("unsupported proxy type: %s", proxy.Type))
	}

	if err != nil {
		if errors.GetErrorType(err) == errors.ErrorTypeValidation {
			return nil, nil, err
		}
		return nil, nil, errors.NewProxyError(proxy.Type, proxyAddr, "connect", errors.WithContextCause(ctx, err))
	}

	// Update metadata with actual connected address (proxy, not target)
	if remoteAddr := conn.RemoteAddr(); remoteAddr != nil {
		if tcpAddr, ok := remoteAddr.(*net.TCPAddr); ok {
			metadata.ConnectedIP = tcpAddr.IP.String()
			metadata.ConnectedPort = tcpAddr.Port
		}
	}

	return conn, metadata, nil
}

func (t *Transport) connectViaHTTPProxy(ctx context.Context, proxy *ProxyConfig, endpoint proxytunnel.Endpoint, config Config, targetAddr string) (net.Conn, error) {
	request, err := proxytunnel.BuildRequest(targetAddr, proxy.ProxyHeaders, proxy.Username, proxy.Password, true)
	if err != nil {
		return nil, err
	}
	var proxyTLS *tls.Config
	if proxy.Type == "https" {
		proxyTLS = proxytunnel.TLSConfig(proxy.TLSConfig, endpoint.Host, config.InsecureTLS)
	}
	return proxytunnel.DialHTTP(ctx, endpoint.Address, request, proxyTLS)
}

// Close gracefully shuts down the Transport by stopping background goroutines
// and closing all pooled connections. This method should be called when the
// Transport is no longer needed to prevent goroutine leaks.
func (t *Transport) Close() error {
	t.closeOnce.Do(func() {
		t.poolMu.Lock()
		close(t.stopChan)
		t.poolMu.Unlock()
		t.wg.Wait()
		var causes []error
		t.hostPools.Range(func(key, value any) bool {
			hp := value.(*hostPool)
			hp.mu.Lock()
			idle := hp.idle
			hp.idle = nil
			hp.cond.Broadcast()
			hp.mu.Unlock()
			t.hostPools.Delete(key)
			for _, pc := range idle {
				if err := pc.conn.Close(); err != nil {
					causes = append(causes, err)
				}
			}
			return true
		})
		if len(causes) > 0 {
			t.closeErr = errors.NewIOError("closing idle connections", stderrors.Join(causes...))
		}
	})
	return t.closeErr
}

func (t *Transport) isClosed() bool {
	select {
	case <-t.stopChan:
		return true
	default:
		return false
	}
}

// ConfigureSNI applies SNI (Server Name Indication) configuration to a TLS config.
// It follows this priority order:
// 1. If tlsConfig.ServerName is already set, it's preserved (highest priority)
// 2. If disableSNI is true, verify fallbackHost without sending the extension.
// 3. If customSNI is set, it's used
// 4. Otherwise, fallbackHost is used as ServerName
//
// This function eliminates code duplication between HTTP/1.1 and HTTP/2 transports (DEF-4).
func ConfigureSNI(tlsConfig *tls.Config, customSNI string, disableSNI bool, fallbackHost string) {
	if tlsConfig == nil {
		return
	}

	// If ServerName is already set (user provided it in TLSConfig), keep it
	if tlsConfig.ServerName != "" {
		return
	}

	// Go omits IP literals from the SNI extension while still verifying
	// the IP SAN through its normal certificate verifier.
	if disableSNI {
		if !tlsConfig.InsecureSkipVerify && fallbackHost != "" {
			if net.ParseIP(fallbackHost) != nil {
				tlsConfig.ServerName = fallbackHost
			} else {
				verifyWithoutSNI(tlsConfig, fallbackHost)
			}
		}
		return
	}

	// Use custom SNI if provided, otherwise use fallback host
	if customSNI != "" {
		tlsConfig.ServerName = customSNI
	} else {
		tlsConfig.ServerName = fallbackHost
	}
}

// crypto/tls normally uses ServerName for both the certificate name and SNI.
// Here the certificate name is independent of the empty ClientHello SNI.
func verifyWithoutSNI(config *tls.Config, host string) {
	if config.ClientSessionCache != nil {
		config.ClientSessionCache = noSNISessionCache{config.ClientSessionCache, host}
	}
	verifyPeer := config.VerifyPeerCertificate
	verifyConnection := config.VerifyConnection
	config.InsecureSkipVerify = true
	config.VerifyPeerCertificate = nil
	config.VerifyConnection = func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return fmt.Errorf("TLS peer did not provide a certificate")
		}
		options := x509.VerifyOptions{DNSName: host, Roots: config.RootCAs, Intermediates: x509.NewCertPool()}
		if config.Time != nil {
			options.CurrentTime = config.Time()
		}
		for _, cert := range state.PeerCertificates[1:] {
			options.Intermediates.AddCert(cert)
		}
		chains, err := state.PeerCertificates[0].Verify(options)
		if err != nil {
			return &tls.CertificateVerificationError{UnverifiedCertificates: state.PeerCertificates, Err: err}
		}
		state.VerifiedChains = chains
		if verifyPeer != nil && !state.DidResume {
			raw := make([][]byte, len(state.PeerCertificates))
			for i, cert := range state.PeerCertificates {
				raw[i] = cert.Raw
			}
			if err := verifyPeer(raw, chains); err != nil {
				return err
			}
		}
		if verifyConnection != nil {
			return verifyConnection(state)
		}
		return nil
	}
}

// Without ServerName, crypto/tls keys tickets by the remote socket address.
// Include the verified DNS identity so origins on one endpoint remain separate.
type noSNISessionCache struct {
	cache tls.ClientSessionCache
	host  string
}

func (c noSNISessionCache) Get(addr string) (*tls.ClientSessionState, bool) {
	return c.cache.Get("no-sni\x00" + c.host + "\x00" + addr)
}
func (c noSNISessionCache) Put(addr string, state *tls.ClientSessionState) {
	c.cache.Put("no-sni\x00"+c.host+"\x00"+addr, state)
}
