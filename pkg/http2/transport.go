package http2

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/WhileEndless/go-rawhttp/internal/clientcert"
	"github.com/WhileEndless/go-rawhttp/internal/connid"
	"github.com/WhileEndless/go-rawhttp/internal/originname"
	"github.com/WhileEndless/go-rawhttp/internal/proxytunnel"
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/transport"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

const (
	// HTTP/2 connection preface
	ClientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
)

// Transport manages HTTP/2 connections
type Transport struct {
	connections map[string]*Connection
	connecting  map[string]chan struct{}
	mu          sync.RWMutex
	options     *Options

	// Lifecycle management
	lifetime  context.Context
	stop      context.CancelFunc
	closeOnce sync.Once
	closeErr  error
	active    map[*Connection]struct{} // includes dedicated and draining connections
	wg        sync.WaitGroup           // WaitGroup to track running goroutines
}

// NewTransport creates a new HTTP/2 transport
func NewTransport(opts *Options) *Transport {
	if opts == nil {
		opts = DefaultOptions()
	}

	lifetime, stop := context.WithCancel(context.Background())
	t := &Transport{
		connections: make(map[string]*Connection),
		connecting:  make(map[string]chan struct{}),
		options:     opts,
		lifetime:    lifetime, stop: stop, active: make(map[*Connection]struct{}),
	}

	// Start connection health checker
	t.wg.Add(1)
	go t.healthChecker()

	return t
}

// healthChecker periodically checks connection health
func (t *Transport) healthChecker() {
	defer t.wg.Done()

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			t.checkConnectionHealth()
		case <-t.lifetime.Done():
			// Cleanup and exit
			return
		}
	}
}

// checkConnectionHealth sends PING frames and removes unhealthy connections
func (t *Transport) checkConnectionHealth() {
	t.mu.RLock()
	conns := make([]*Connection, 0, len(t.connections))
	for _, conn := range t.connections {
		conns = append(conns, conn)
	}
	t.mu.RUnlock()
	for _, conn := range conns {
		// A busy writer already provides activity. Health probes must not
		// queue behind it or hold the pool lock across a network write.
		if !conn.writeMu.TryLock() {
			continue
		}
		conn.mu.Lock()
		active := len(conn.Streams) > 0 || conn.openingStreams > 0
		expired := !conn.Closed && !active && !conn.lastPoolUse.IsZero() && time.Since(conn.lastPoolUse) > 5*time.Minute
		if expired {
			conn.Ready = false
		}
		probe := !conn.disableHealthPing && !conn.Closed && !active && time.Since(conn.LastActivity) > 15*time.Second
		conn.mu.Unlock()
		if expired {
			conn.fail(errConnClosed)
			conn.writeMu.Unlock()
			t.removeConnection(conn)
			continue
		}
		if !probe {
			conn.writeMu.Unlock()
			continue
		}
		timeout := t.options.WriteTimeout
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		conn.Conn.SetWriteDeadline(time.Now().Add(timeout))
		err := conn.Framer.WritePing(false, [8]byte{})
		conn.Conn.SetWriteDeadline(time.Time{})
		conn.writeMu.Unlock()
		if err != nil {
			t.removeConnection(conn)
			conn.fail(err)
		}
	}
}

// Certificates on disk and caller-owned TLS policies can change between requests.
func (opts *Options) canReuseConnection() bool {
	return opts.ReuseConnection && opts.TLSConfig == nil && opts.ClientCertFile == "" && opts.ClientKeyFile == "" && (opts.Proxy == nil || opts.Proxy.TLSConfig == nil)
}

// Connect establishes an HTTP/2 connection with the given options.
// The opts parameter takes precedence over the transport's default options.
func (t *Transport) Connect(ctx context.Context, host string, port int, scheme string, opts *Options) (*Connection, error) {
	conn, _, err := t.connect(ctx, host, port, scheme, opts)
	return conn, err
}

// connect records whether this particular caller acquired a pooled connection.
func (t *Transport) connect(ctx context.Context, host string, port int, scheme string, opts *Options) (*Connection, bool, error) {
	if t.lifetime.Err() != nil {
		return nil, false, net.ErrClosed
	}
	ctx, cancelDial := context.WithCancelCause(ctx)
	stopDial := context.AfterFunc(t.lifetime, func() { cancelDial(net.ErrClosed) })
	defer func() { stopDial(); cancelDial(nil) }()

	// Use provided options or fall back to transport defaults
	if opts == nil {
		opts = t.options
	}

	if err := ValidateOptions(opts); err != nil {
		return nil, false, err
	}
	target := transport.Config{Scheme: scheme, Host: host, Port: port, SNI: opts.SNI, DisableSNI: opts.DisableSNI}
	if err := target.ValidateTarget(); err != nil {
		return nil, false, err
	}
	originHost, err := originname.ASCII(host)
	if err != nil {
		return nil, false, err
	}
	reuse := opts.canReuseConnection()
	// Create pool key that includes proxy information if present
	// This ensures different proxies use different pooled connections
	var poolKey string
	var endpoint proxytunnel.Endpoint
	if opts.Proxy != nil {
		proxy := opts.Proxy
		var err error
		endpoint, err = proxytunnel.NormalizeEndpoint(proxy.Type, proxy.Host, proxy.Port)
		if err != nil {
			return nil, false, err
		}
		poolKey = fmt.Sprintf("%s:%s->%s:%d", proxy.Type, endpoint.Address, host, port)
	} else {
		// Direct connection: just use target address
		poolKey = fmt.Sprintf("%s:%d", host, port)
	}

	if reuse {
		identity, _ := json.Marshal([]any{scheme, opts.HTTP2PriorKnowledge, opts.DisableHealthPing, effectiveControlWriteTimeout(opts.ControlWriteTimeout), opts.EnableMultiplexing, opts.ConnectIP, opts.SNI, opts.DisableSNI, opts.InsecureTLS, opts.MinTLSVersion, opts.MaxTLSVersion, opts.CipherSuites, opts.TLSRenegotiation, opts.CustomCACerts, opts.ClientCertPEM, opts.ClientKeyPEM, fmt.Sprintf("%#v", opts.Proxy), opts.MaxConcurrentStreams, opts.HeaderTableSize, opts.MaxHeaderListSize, opts.MaxFrameSize, opts.InitialWindowSize, opts.EnableServerPush})
		poolKey += fmt.Sprintf("|%x", sha256.Sum256(identity))
	}
	if opts.ConnTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.ConnTimeout)
		defer cancel()
	}
	if reuse {
		for {
			if err := contextFailure(ctx); err != nil {
				return nil, false, err
			}
			t.mu.Lock()
			if conn := t.connections[poolKey]; conn != nil && conn.tryReuse() {
				t.mu.Unlock()
				return conn, true, nil
			}
			pending := t.connecting[poolKey]
			if pending == nil {
				pending = make(chan struct{})
				t.connecting[poolKey] = pending
				t.mu.Unlock()
				defer func() {
					t.mu.Lock()
					delete(t.connecting, poolKey)
					close(pending)
					t.mu.Unlock()
				}()
				break
			}
			t.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, false, contextFailure(ctx)
			case <-pending:
			}
		}
	}

	// Establish new connection
	var rawConn net.Conn
	var chainVerified bool

	dialHost := originHost
	if opts.ConnectIP != "" {
		dialHost = opts.ConnectIP
	}
	targetAddr := net.JoinHostPort(dialHost, strconv.Itoa(port))
	if scheme == "https" {
		// TLS connection with ALPN (with optional proxy support)
		rawConn, chainVerified, err = t.connectTLS(ctx, targetAddr, originHost, port, endpoint, opts)
	} else {
		// Plain TCP connection (H2C), proxy-aware
		rawConn, err = t.connectH2C(ctx, targetAddr, originHost, endpoint, opts)
	}

	if err != nil {
		if canceled := contextFailure(ctx); canceled != nil && rawerrors.GetErrorType(err) != rawerrors.ErrorTypeProxy {
			return nil, false, canceled
		}
		return nil, false, fmt.Errorf("failed to connect: %w", err)
	}

	// Stream 1 carries the HTTP/1.1 request that initiated a legacy Upgrade.
	firstStream := uint32(1)
	if _, upgraded := rawConn.(*upgradedConn); upgraded {
		firstStream = 3
	}
	// Create HTTP/2 connection
	conn := &Connection{
		chainVerified:       chainVerified,
		id:                  connid.Next(),
		address:             net.JoinHostPort(host, strconv.Itoa(port)),
		proxyAddress:        endpoint.Address,
		Conn:                rawConn, // Store the underlying connection
		Framer:              http2.NewFramer(rawConn, rawConn),
		Streams:             make(map[uint32]*Stream),
		upgradeStreamOpen:   firstStream == 3,
		disableHealthPing:   opts.DisableHealthPing,
		controlWriteTimeout: opts.ControlWriteTimeout,
		NextStreamID:        firstStream, // Client streams use odd IDs
		MaxConcurrent:       opts.MaxConcurrentStreams,
		WindowSize:          int32(opts.InitialWindowSize),
		Settings:            make(map[http2.SettingID]uint32),
		PeerSettings:        map[http2.SettingID]uint32{http2.SettingInitialWindowSize: 65535},
		windowChanged:       make(chan struct{}), PeerWindowSize: 65535,
		LastActivity: time.Now(),
		closedCh:     make(chan struct{}),
	}
	if opts.Proxy != nil {
		conn.proxyType = opts.Proxy.Type
	}

	// Initialize HPACK encoder/decoder for this connection
	// Each connection needs its own HPACK context
	conn.EncoderBuf = &bytes.Buffer{}
	conn.Encoder = hpack.NewEncoder(conn.EncoderBuf)
	// Peer SETTINGS control the request encoder. Our setting limits response decoding.
	conn.Decoder = hpack.NewDecoder(opts.HeaderTableSize, nil)
	conn.Framer.ReadMetaHeaders = conn.Decoder
	conn.Framer.MaxHeaderListSize = opts.MaxHeaderListSize

	// Send initial settings (this can block waiting for ACK). This performs the only
	// reads done outside the read loop; the loop takes over all reads afterwards.
	if err := t.sendInitialSettings(ctx, conn, opts); err != nil {
		conn.fail(err)
		// Cancellation interrupts the read through a synthetic socket deadline.
		if ctx.Err() == context.Canceled && rawerrors.IsTimeoutError(err) {
			return nil, false, contextFailure(ctx)
		}
		return nil, false, fmt.Errorf("initial HTTP/2 settings exchange: %w", rawerrors.WithContextCause(ctx, err))
	}

	conn.PoolKey = poolKey
	conn.setReady()
	t.mu.Lock()
	if t.lifetime.Err() != nil {
		t.mu.Unlock()
		rawConn.Close()
		return nil, false, net.ErrClosed
	}
	t.active[conn] = struct{}{}
	if reuse {
		t.connections[poolKey] = conn
	}
	t.wg.Add(1)
	go t.runReadLoop(conn)
	t.mu.Unlock()
	return conn, false, nil
}

// connectTLS establishes a TLS connection with ALPN negotiation (supports proxy)
func (t *Transport) connectTLS(ctx context.Context, addr, serverName string, port int, endpoint proxytunnel.Endpoint, opts *Options) (net.Conn, bool, error) {
	var conn net.Conn
	tlsConfig, err := clientcert.Prepare(opts.TLSConfig, clientcert.Options{
		Bundles: opts.CustomCACerts,
		CertPEM: opts.ClientCertPEM, KeyPEM: opts.ClientKeyPEM,
		CertFile: opts.ClientCertFile, KeyFile: opts.ClientKeyFile,
		MinVersion: opts.MinTLSVersion, MaxVersion: opts.MaxTLSVersion,
		CipherSuites: opts.CipherSuites, Renegotiation: opts.TLSRenegotiation,
	})
	if err != nil {
		return nil, false, rawerrors.NewTLSError(serverName, port, err)
	}

	// Check if we need to use a proxy
	if opts.Proxy != nil {
		// Connect via proxy using CONNECT tunnel
		conn, err = t.connectViaProxy(ctx, addr, endpoint, opts)
		if err != nil {
			return nil, false, err
		}
	} else {
		// Direct connection
		timeout := opts.ConnTimeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		dialer := &net.Dialer{Timeout: timeout}
		conn, err = dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, false, err
		}
	}

	if tlsConfig.NextProtos == nil {
		tlsConfig.NextProtos = []string{"h2", "http/1.1"}
	}
	if opts.InsecureTLS {
		tlsConfig.InsecureSkipVerify = true
	}

	verifyChain := !tlsConfig.InsecureSkipVerify
	transport.ConfigureSNI(tlsConfig, opts.SNI, opts.DisableSNI, serverName)

	tlsConn := tls.Client(conn, tlsConfig)

	release := handshakeDeadline(ctx, conn, opts.ConnTimeout)
	defer release()
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, false, rawerrors.NewTLSError(serverName, port, err)
	}

	// Verify ALPN negotiation
	state := tlsConn.ConnectionState()
	if err := transport.CheckOriginALPN(serverName, port, state.NegotiatedProtocol, true); err != nil {
		tlsConn.Close()
		return nil, false, err
	}

	// Send HTTP/2 preface
	if _, err := tlsConn.Write([]byte(ClientPreface)); err != nil {
		tlsConn.Close()
		return nil, false, fmt.Errorf("failed to send HTTP/2 preface: %w", err)
	}

	return tlsConn, verifyChain || len(state.VerifiedChains) > 0, nil
}

// connectH2C establishes a cleartext HTTP/2 connection. When a proxy is
// configured it tunnels through it (HTTP/HTTPS CONNECT or SOCKS) instead of
// dialing the target directly, so an explicit HTTP/2 request over a proxy is
// never silently downgraded to a direct HTTP/1.1 connection (the proxy is
// honored, not bypassed).
func (t *Transport) connectH2C(ctx context.Context, addr, serverName string, endpoint proxytunnel.Endpoint, opts *Options) (net.Conn, error) {
	var conn net.Conn
	var err error

	if opts != nil && opts.Proxy != nil {
		// Establish a tunnel to the cleartext target through the proxy, then
		// speak H2C (preface / upgrade) over that tunnel.
		conn, err = t.connectViaProxy(ctx, addr, endpoint, opts)
		if err != nil {
			return nil, err
		}
	} else {
		timeout := opts.ConnTimeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		dialer := &net.Dialer{Timeout: timeout}
		conn, err = dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
	}

	release := handshakeDeadline(ctx, conn, opts.ConnTimeout)
	defer release()
	if !opts.HTTP2PriorKnowledge && !opts.EnableMultiplexing {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			conn.Close()
			return nil, err
		}
		if serverName != "" {
			host = serverName
		}
		host = net.JoinHostPort(host, port)
		settings := NewRawFrameBuilder().BuildSettingsFrame(initialSettings(opts), false)
		req := fmt.Sprintf("OPTIONS / HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: %s\r\n\r\n", host, base64.RawURLEncoding.EncodeToString(settings[9:]))
		if _, err := io.WriteString(conn, req); err != nil {
			conn.Close()
			return nil, err
		}
		limit := &io.LimitedReader{R: conn, N: 64 << 10}
		reader := bufio.NewReader(limit)
		if err := readH2CUpgrade(reader, opts.MaxInformationalResponses); err != nil {
			conn.Close()
			return nil, err
		}
		limit.N = math.MaxInt64
		conn = &upgradedConn{Conn: conn, reader: reader}
	}
	if _, err := io.WriteString(conn, ClientPreface); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func readH2CUpgrade(reader *bufio.Reader, maxHints uint32) error {
	if maxHints == 0 {
		maxHints = 32
	}
	probe := &http.Request{Method: http.MethodOptions}
	for {
		resp, err := http.ReadResponse(reader, probe)
		if err != nil {
			return fmt.Errorf("reading h2c upgrade: %w", err)
		}
		switch {
		case resp.StatusCode == http.StatusSwitchingProtocols:
			if !headerHasToken(resp.Header, "Connection", "upgrade") || !headerHasToken(resp.Header, "Upgrade", "h2c") {
				return rawerrors.NewProtocolError("invalid h2c switching response", nil)
			}
			return nil
		case resp.StatusCode >= 100 && resp.StatusCode < 200:
			if maxHints == 0 {
				return rawerrors.NewProtocolError("too many h2c upgrade informational responses", nil)
			}
			maxHints--
		default:
			return fmt.Errorf("%w: HTTP %d", ErrUpgradeDeclined, resp.StatusCode)
		}
	}
}

// ErrUpgradeDeclined means only the OPTIONS negotiation request was sent.
var ErrUpgradeDeclined = errors.New("h2c upgrade declined")

type upgradedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *upgradedConn) Read(b []byte) (int, error) { return c.reader.Read(b) }

func headerHasToken(h http.Header, name, want string) bool {
	for _, v := range h.Values(name) {
		for _, token := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), want) {
				return true
			}
		}
	}
	return false
}

// Keep both the standard cancellation sentinel and the caller-supplied cause.
func contextFailure(ctx context.Context) error {
	err := ctx.Err()
	if err == nil {
		return nil
	}
	cause := context.Cause(ctx)
	if errors.Is(cause, err) {
		return cause
	}
	return errors.Join(err, cause)
}

// Bound handshake reads and writes, including cancellation without a deadline.
func handshakeDeadline(ctx context.Context, conn net.Conn, timeout time.Duration) func() {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	deadline := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	conn.SetDeadline(deadline)
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()); close(done) })
	return func() {
		if !stop() {
			<-done
		}
		conn.SetDeadline(time.Time{})
	}
}

func initialSettings(opts *Options) map[http2.SettingID]uint32 {
	settings := map[http2.SettingID]uint32{
		http2.SettingEnablePush:        boolToUint32(opts.EnableServerPush),
		http2.SettingInitialWindowSize: opts.InitialWindowSize,
		http2.SettingMaxFrameSize:      max(opts.MaxFrameSize, 16384),
		http2.SettingMaxHeaderListSize: opts.MaxHeaderListSize,
	}
	if opts.MaxConcurrentStreams != 0 {
		settings[http2.SettingMaxConcurrentStreams] = opts.MaxConcurrentStreams
	}
	if opts.HeaderTableSize != 4096 {
		settings[http2.SettingHeaderTableSize] = opts.HeaderTableSize
	}
	return settings
}

// sendInitialSettings sends initial SETTINGS frame (aligned with Go's approach)
func (t *Transport) sendInitialSettings(ctx context.Context, conn *Connection, opts *Options) error {
	release := handshakeDeadline(ctx, conn.Conn, opts.ConnTimeout)
	defer release()
	settings := initialSettings(opts)
	conn.Framer.SetMaxReadFrameSize(settings[http2.SettingMaxFrameSize])
	// Store our settings
	for id, value := range settings {
		conn.Settings[id] = value
	}

	// Send SETTINGS frame
	if err := conn.Framer.WriteSettings(convertSettings(settings)...); err != nil {
		return fmt.Errorf("failed to write settings: %w", err)
	}

	// The peer's initial SETTINGS establishes its limits. Its ACK and the
	// Upgrade response on stream 1 can then be processed by the normal read loop.
	frame, err := conn.Framer.ReadFrame()
	var code http2.ConnectionError
	if errors.Is(err, http2.ErrFrameTooLarge) || errors.As(err, &code) {
		return classifyReadErr(err)
	}
	if err != nil {
		return err
	}
	peer, ok := frame.(*http2.SettingsFrame)
	if !ok || peer.IsAck() {
		return rawerrors.NewProtocolError("missing initial peer SETTINGS", http2.ConnectionError(http2.ErrCodeProtocol))
	}
	if err := conn.applySettings(peer); err != nil {
		return rawerrors.NewProtocolError("applying initial HTTP/2 settings", err)
	}
	if err := conn.Framer.WriteSettingsAck(); err != nil {
		return err
	}

	// Send connection-level window update (like Go's HTTP/2 does)
	// Go sends a WINDOW_UPDATE to increase the connection window size
	if opts.InitialWindowSize > 65535 {
		increment := opts.InitialWindowSize - 65535
		if err := conn.Framer.WriteWindowUpdate(0, increment); err != nil {
			return fmt.Errorf("failed to write connection window update: %w", err)
		}
	}

	conn.receiveWindow = max(65535, opts.InitialWindowSize)
	conn.upgradeWindow = opts.InitialWindowSize

	return nil
}

// Close gracefully shuts down the HTTP/2 Transport by stopping background goroutines
// and closing all active connections. This method should be called when the
// Transport is no longer needed to prevent goroutine leaks.
func (t *Transport) Close() error {
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.stop()
		conns := make([]*Connection, 0, len(t.active))
		for conn := range t.active {
			conns = append(conns, conn)
		}
		clear(t.connections)
		t.mu.Unlock()
		for _, conn := range conns {
			if err := conn.Close(); err != nil {
				t.closeErr = errors.Join(t.closeErr, err)
			}
		}
		t.wg.Wait()
	})
	return t.closeErr
}

// CloseConnection closes the exact pool key, or all pooled configurations of
// a legacy direct or proxy route. New checkouts can proceed during shutdown.
func (t *Transport) CloseConnection(addr string) error {
	t.mu.Lock()
	if conn := t.connections[addr]; conn != nil {
		delete(t.connections, addr)
		t.mu.Unlock()
		return conn.Close()
	}
	var closing []*Connection
	for key, conn := range t.connections {
		if i := strings.LastIndexByte(key, '|'); i >= 0 && key[:i] == addr {
			closing = append(closing, conn)
			delete(t.connections, key)
		}
	}
	t.mu.Unlock()

	var err error
	for _, conn := range closing {
		if closeErr := conn.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}
	return err
}

// GetPoolStats returns current HTTP/2 connection pool statistics (DEF-5).
// This provides visibility into connection reuse, active streams, and pool health.
func (t *Transport) GetPoolStats() *ConnectionPoolStats {
	t.mu.RLock()
	defer t.mu.RUnlock()

	stats := &ConnectionPoolStats{
		ActiveConnections: len(t.connections),
		Connections:       make(map[string]ConnectionStats),
	}

	totalStreams := 0
	for addr, conn := range t.connections {
		conn.mu.RLock()
		totalStreams += conn.streamsCreated
		stats.Connections[addr] = ConnectionStats{
			Address:       conn.address,
			StreamsActive: len(conn.Streams),
			StreamsTotal:  conn.streamsCreated,
			LastActivity:  conn.LastActivity,
			Ready:         conn.Ready,
		}
		conn.mu.RUnlock()
	}

	stats.TotalStreams = totalStreams
	return stats
}

// Helper functions

func boolToUint32(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}

func convertSettings(settings map[http2.SettingID]uint32) []http2.Setting {
	var result []http2.Setting
	for id, val := range settings {
		result = append(result, http2.Setting{
			ID:  id,
			Val: val,
		})
	}
	return result
}

// connectViaProxy establishes connection through HTTP/HTTPS/SOCKS proxy
func (t *Transport) connectViaProxy(ctx context.Context, targetAddr string, endpoint proxytunnel.Endpoint, opts *Options) (net.Conn, error) {
	proxy := opts.Proxy
	proxyAddr := endpoint.Address
	timeout := proxy.ConnTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var conn net.Conn
	var err error
	switch proxy.Type {
	case "http", "https":
		conn, err = t.connectViaHTTPProxy(ctx, proxy, endpoint, targetAddr, opts)
	case "socks4":
		conn, err = proxytunnel.DialSOCKS4(ctx, net.DefaultResolver, proxyAddr, targetAddr, proxy.Username)
	case "socks5":
		var resolver *net.Resolver
		if !proxy.ResolveDNSViaProxy {
			resolver = net.DefaultResolver
		}
		conn, err = proxytunnel.DialSOCKS5(ctx, proxyAddr, targetAddr, proxy.Username, proxy.Password, resolver)
	default:
		return nil, rawerrors.NewValidationError(fmt.Sprintf("unsupported proxy type: %s", proxy.Type))
	}
	if err != nil {
		if rawerrors.GetErrorType(err) == rawerrors.ErrorTypeValidation {
			return nil, err
		}
		return nil, rawerrors.NewProxyError(proxy.Type, proxyAddr, "connect", rawerrors.WithContextCause(ctx, err))
	}
	return conn, nil
}

func (t *Transport) connectViaHTTPProxy(ctx context.Context, proxy *ProxyConfig, endpoint proxytunnel.Endpoint, targetAddr string, opts *Options) (net.Conn, error) {
	request, err := proxytunnel.BuildRequest(targetAddr, proxy.ProxyHeaders, proxy.Username, proxy.Password, false)
	if err != nil {
		return nil, err
	}
	var proxyTLS *tls.Config
	if proxy.Type == "https" {
		proxyTLS = proxytunnel.TLSConfig(proxy.TLSConfig, endpoint.Host, opts.InsecureTLS)
	}
	return proxytunnel.DialHTTP(ctx, endpoint.Address, request, proxyTLS)
}
