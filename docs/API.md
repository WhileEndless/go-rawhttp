# API Documentation

Complete API reference for go-rawhttp library.

## Core API

### Sender

The main client for making HTTP requests.

```go
type Sender struct {
    // private fields
}
```

#### Functions

##### NewSender
```go
func NewSender() *Sender
```
Creates a new Sender instance with default pool configuration.

**Example:**
```go
sender := rawhttp.NewSender()
```

##### NewSenderWithPoolConfig
```go
func NewSenderWithPoolConfig(config PoolConfig) *Sender
```
Creates a new Sender with custom connection pool configuration.

**Parameters:**
- `config`: Pool configuration options

**Example:**
```go
sender := rawhttp.NewSenderWithPoolConfig(rawhttp.PoolConfig{
    MaxIdleConnsPerHost: 5,
    MaxConnsPerHost:     10,
    MaxIdleTime:         90 * time.Second,
})
```

##### PoolStats
```go
func (s *Sender) PoolStats() PoolStats
```
Returns HTTP/1 connection pool statistics. For HTTP/2 exchanges made with
Do, use `sender.HTTP2PoolStats()`. Each entry has the origin Address,
StreamsActive for requests currently registered, and StreamsTotal for all
application streams created on that connection. TotalStreams sums StreamsTotal
across the current pool. Evicting a connection removes its contribution.
Dedicated connections used by DoStream and WebSocket sessions are outside
this pool.

For HTTP/2, a pre-canceled Do call returns before request parsing or stream
allocation. Use errors.Is to match context.Canceled and the caller’s cause.

When an HTTP/2 response finishes during an upload, an in-flight frame may
finish writing within the earlier of its write deadline and one additional
second. Canceling the request context also interrupts that write during this
interval. A failed partial frame write retires the connection.

Waiting for an HTTP/1 pool slot uses the same idle-age and liveness rules
as an immediate checkout. If a fresh dial is required at the per-host total
connection limit, the pool retires its oldest idle socket before dialing.
A positive `StaleCheckThreshold` still permits skipping the liveness probe
on recently returned sockets.

At the lower-level `pkg/transport.Transport`, `Close` releases idle sockets
and wakes callers waiting for a per-host slot. A waiting or subsequent
`Connect` reports `net.ErrClosed`. Return checked-out sockets with the usual
release method so they close after shutdown. Concurrent and repeated
`Close` calls share one result. Failures closing idle sockets have the
library category `io` and preserve individual causes for `errors.Is`.

**Example:**
```go
stats := sender.PoolStats()
fmt.Printf("Active: %d, Idle: %d\n", stats.ActiveConns, stats.IdleConns)
```

##### Do
```go
func (s *Sender) Do(ctx context.Context, req []byte, opts Options) (*Response, error)
```
Executes an HTTP request using raw sockets.

**Parameters:**
- `ctx`: Context for cancellation and timeout
- `req`: Raw HTTP request bytes (including headers and body)
- `opts`: Configuration options for the request

**Returns:**
- `*Response`: HTTP response (may be partial on error)
- `error`: Structured error or nil on success

**Example:**
```go
request := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
resp, err := sender.Do(context.Background(), request, opts)
```

### Options

Configuration for HTTP requests.

```go
type Options struct {
    Scheme       string        // "http" or "https"
    Host         string        // Target hostname
    Port         int           // Target port (80 for HTTP, 443 for HTTPS)
    ConnectIP    string        // Optional: specific IP to connect to
    SNI          string        // Optional: custom SNI hostname for TLS
    DisableSNI   bool          // Disable SNI extension
    InsecureTLS  bool          // Skip TLS certificate verification
    ConnTimeout  time.Duration // Connection timeout (default: 10s)
    DNSTimeout   time.Duration // DNS resolution timeout (0 = use ConnTimeout, default: 5s)
    ReadTimeout  time.Duration // Read timeout (0 = no timeout)
    WriteTimeout time.Duration // Write timeout (0 = no timeout)
    BodyMemLimit int64         // Memory limit before spilling to disk (default: 4MB)

    // Protocol selection
    Protocol     string        // Sender.Do: "http/1.0", "http/1.1", "http/2", or empty for detection

    // HTTP/2 specific options
    HTTP2Settings   *HTTP2TransportSettings // HTTP/2 configuration
    HTTP2PriorKnowledge bool       // Start cleartext HTTP/2 with the client preface

    // TLS Configuration
    TLSConfig      *tls.Config // Custom TLS configuration (full control)
    CustomCACerts  [][]byte    // Custom root CA certificates in PEM format

    // Client certificate for mutual TLS (mTLS authentication)
    // Option 1: Provide PEM-encoded certificate and key directly
    ClientCertPEM  []byte      // Client certificate in PEM format
    ClientKeyPEM   []byte      // Client private key in PEM format (unencrypted)

    // Option 2: Provide file paths (will be loaded automatically)
    ClientCertFile string      // Path to client certificate file (.crt, .pem)
    ClientKeyFile  string      // Path to client private key file (.key, .pem)

    // TLS protocol version control
    MinTLSVersion    uint16                   // Minimum SSL/TLS version (e.g., tls.VersionTLS12)
    MaxTLSVersion    uint16                   // Maximum SSL/TLS version (e.g., tls.VersionTLS13)
    TLSRenegotiation tls.RenegotiationSupport // TLS renegotiation (default: RenegotiateNever)
    CipherSuites     []uint16                 // Allowed cipher suites (default: Go secure defaults)

    // Proxy configuration
    ProxyURL       string      // Upstream proxy URL (e.g., "http://proxy:8080")

    // Connection pooling
    ReuseConnection bool       // Enable Keep-Alive and connection pooling
    DisableStaleRetry bool     // Suppress the stale-connection retry in Do
}
```

#### Helper Functions

##### DefaultOptions
```go
func DefaultOptions(scheme, host string, port int) Options
```
Creates default options for common use cases.

**Example:**
```go
opts := rawhttp.DefaultOptions("https", "api.example.com", 443)
```

### Response

HTTP response with parsed components and metadata.

```go
type Response struct {
    StatusLine string                // Full HTTP status line
    StatusCode int                   // HTTP status code (200, 404, etc.)
    Headers    map[string][]string   // Response headers (canonical keys)
    Body       *Buffer               // Response body
    Raw        *Buffer               // Complete raw response (headers + body)
    Timings    Metrics              // Performance timing information
    BodyBytes  int64                // Body size in bytes
    RawBytes   int64                // Total response size in bytes
    HTTPVersion string               // "HTTP/1.1" or "HTTP/2"
    Metrics     *Metrics             // Same as Timings for compatibility
}
```

**Important:** Always close `Body` and `Raw` buffers:
```go
defer resp.Body.Close()
defer resp.Raw.Close()
```

## Buffer API

Memory-efficient storage with automatic disk spilling.

### Buffer

```go
type Buffer struct {
    // private fields
}
```

#### Functions

##### NewBuffer
```go
func NewBuffer(limit int64) *Buffer
```
Creates a new buffer with specified memory limit.

##### Write
```go
func (b *Buffer) Write(p []byte) (int, error)
```
Writes data to the buffer, spilling to disk if over limit. If creating the
temporary file fails, the write accepts zero new bytes and the existing
prefix remains readable. After restoring the temporary directory, retry
the rejected buffer write to append the missing bytes.

##### Bytes
```go
func (b *Buffer) Bytes() []byte
```
Returns in-memory data (nil if spilled to disk). A buffer created with
`buffer.NewWithData` initially holds its payload in memory. An empty write
preserves that view. A nonempty append that exceeds the memory threshold
spills the accumulated data to disk.

##### Reader
```go
func (b *Buffer) Reader() (io.ReadCloser, error)
```
Returns an independent reader covering the bytes stored when it opens.
Later appends are visible to a newly opened reader. This applies in memory
and on disk. An open reader remains readable after its owning Buffer is
closed or reset. Close each reader when finished. An in-memory reader
drops its reference to the payload when closed or fully consumed. A later
Read on that reader returns EOF. A write already in progress may finish. Opening a reader or writing after Close returns
a library I/O error matching `os.ErrClosed`. A rejected write adds zero
bytes to Size. Spill reader file errors have the I/O category and retain their
OS cause, including `os.ErrClosed` when reading a closed handle. If the spill
file is shortened, a reader returns the available prefix and an I/O error matching `io.ErrUnexpectedEOF` when it reaches the
missing bytes.

##### Size
```go
func (b *Buffer) Size() int64
```
Returns total bytes written.

##### IsSpilled
```go
func (b *Buffer) IsSpilled() bool
```
Returns true if data has spilled to disk.

##### Path
```go
func (b *Buffer) Path() string
```
Returns filesystem path of spilled data (empty if in memory).

##### Close
```go
func (b *Buffer) Close() error
```
Closes the spill file and attempts to remove it even if closing fails.
Record the error from the first Close. If both operations fail, it contains
both filesystem causes with category `io`. Response.Close propagates these
errors for both the body and raw response buffers. Subsequent Close calls
are idempotent.

##### ReleasePayload

For a history view that retains a response object, call
`resp.ReleasePayload()` after consuming its contents. It drops both
buffers' references to their in-memory arrays and closes and removes
any spill files. Status, headers, timing and byte counts remain available.
Check the returned error for cleanup failures. Repeated calls are safe.
An individual buffer also provides `ReleasePayload()`.

A reader or a byte slice obtained earlier keeps its own reference to the
data. Release those references once the view is finished with them.
Memory becomes eligible for garbage collection once the last reference
is gone.

##### Reset
```go
func (b *Buffer) Reset() error
```
Resets buffer for reuse.

**Example:**
```go
buf := rawhttp.NewBuffer(1024 * 1024) // 1MB limit
defer buf.Close()

buf.Write(data)
if buf.IsSpilled() {
    fmt.Printf("Data spilled to: %s", buf.Path())
}

reader, err := buf.Reader()
if err != nil {
    return err
}
defer reader.Close()

content, err := io.ReadAll(reader)
```

When `io.Copy` reads a Buffer.Reader snapshot, a destination write advances the reader by the accepted byte count. An invalid count returns zero and an error matching io.ErrShortWrite, preserves any destination error, and leaves the snapshot position intact for that write. For disk-backed snapshots, the copy uses at most 32 KiB of scratch space and can resume after a partial write.

## Timing API

Performance measurement utilities.

### Metrics

```go
type Metrics struct {
    DNS   time.Duration `json:"dns"`   // DNS resolution time
    TCP   time.Duration `json:"tcp"`   // TCP connection time
    TLS   time.Duration `json:"tls"`   // TLS handshake time
    TTFB  time.Duration `json:"ttfb"`  // Time to first byte
    Total time.Duration `json:"total"` // Total request time
}
```

For stored HTTP/1 responses, TTFB measures from the start of response reading to the first status-line byte. For stored HTTP/2 responses it measures from stream opening until the request reader observes its first decoded response header block. Both include an initial informational response such as 103. TotalTime includes the subsequent body transfer and writes to the response body writer.

#### Methods

##### GetConnectionTime
```go
func (m Metrics) GetConnectionTime() time.Duration
```
Returns total connection establishment time (DNS + TCP + TLS).

##### GetServerTime
```go
func (m Metrics) GetServerTime() time.Duration
```
Returns the client-observed TTFB interval.

##### GetNetworkTime
```go
func (m Metrics) GetNetworkTime() time.Duration
```
Returns TotalTime minus TTFB.

##### String
```go
func (m Metrics) String() string
```
Returns human-readable representation.

**Example:**
```go
fmt.Printf("Connection: %v\n", resp.Timings.GetConnectionTime())
fmt.Printf("Server: %v\n", resp.Timings.GetServerTime())
fmt.Printf("Details: %s\n", resp.Timings.String())
```

## Error API

Structured error handling with context information.

### Error Types

```go
const (
    ErrorTypeDNS        = "dns"        // DNS resolution errors
    ErrorTypeConnection = "connection" // TCP connection errors
    ErrorTypeTLS        = "tls"        // TLS handshake errors
    ErrorTypeTimeout    = "timeout"    // Timeout errors
    ErrorTypeProtocol   = "protocol"   // HTTP protocol errors
    ErrorTypeIO         = "io"         // I/O errors
    ErrorTypeValidation = "validation" // Input validation errors
    ErrorTypeProxy      = "proxy"      // Proxy negotiation, authentication or tunnel errors
)
```

### Error

```go
type Error struct {
    Type      ErrorType `json:"type"`      // Error category
    Op        string    `json:"op"`       // Operation that failed
    Addr      string    `json:"addr,omitempty"` // Endpoint when available
    Message   string    `json:"message"`   // Human-readable message
    Cause     error     `json:"cause"`     // Underlying error
    Host      string    `json:"host"`      // Target host (if applicable)
    Port      int       `json:"port"`      // Target port (if applicable)
    Timestamp time.Time `json:"timestamp"` // When error occurred
}
```

#### Methods

##### Error
```go
func (e *Error) Error() string
```
Implements error interface.

##### Unwrap
```go
func (e *Error) Unwrap() error
```
Returns underlying error for error wrapping.

##### Is
```go
func (e *Error) Is(target error) bool
```
Checks if error matches target type.

#### Helper Functions

##### IsTimeoutError
```go
func IsTimeoutError(err error) bool
```
Checks if error is timeout-related.

##### IsTemporaryError
```go
func IsTemporaryError(err error) bool
```
Reports whether a network cause reports Temporary. Request replay also depends on the method and how much data reached the peer.

##### GetErrorType
```go
func GetErrorType(err error) string
```
Returns the first library category in Go error-tree traversal order, or the empty string for an unclassified error. A wrapped ProxyError has category `proxy`. Timeout, cancellation and incomplete response are independent conditions. A single operation can match several. HTTP status, HTTP/2 peer error codes and WebSocket close codes have separate meanings.

For a peer RST_STREAM received by Sender.Do, use
`var reset http2.StreamError` from `golang.org/x/net/http2` and
`errors.As(err, &reset)`. Its StreamID and Code identify the affected
stream and the 32-bit peer code. When the reset follows response headers,
inspect the returned partial response and close it after use.

For a GOAWAY that rejects the request stream, errors.As can retrieve an
`http2.GoAwayError` with LastStreamID, ErrCode and DebugData. An accepted
stream can finish after GOAWAY. Once the last active stream finishes, the
client closes the retired connection. The lower-level pkg/http2 Client.Close
also interrupts pending connection setup and closes dedicated and pooled
connections. Concurrent and repeated Close calls share the shutdown result.
A subsequent request on that client returns an error matching net.ErrClosed. If the peer disconnects before the
response finishes, inspect the partial response and the GOAWAY error.

```go
resp, err := sender.Do(ctx, request, opts)
if resp != nil {
    defer resp.Close()
}
if err != nil {
    slog.Error("HTTP exchange failed",
        "category", rawhttp.GetErrorType(err), "detail", err.Error(),
        "incomplete", errors.Is(err, rawhttp.ErrIncomplete),
        "timeout", rawhttp.IsTimeoutError(err),
        "canceled", errors.Is(err, context.Canceled))
    if resp != nil {
        slog.Info("received response", "status", resp.StatusCode,
            "bodyBytes", resp.BodyBytes, "rawBytes", resp.RawBytes)
    }
    return err
}
```

For TCP connection and TLS handshake errors, `TransportError.Host` and
`Port` hold the target separately. `Addr` combines them using Go's
`net.JoinHostPort` format, including brackets for IPv6. For example,
`net.SplitHostPort("[::1]:443")` returns the host `::1` and port `443`.

Use `errors.Is` to match a specific cause and `errors.As` to inspect a typed cause. For example, an HTTP/1 peer can send 413 and close during upload. If copying the received body to the application's writer also fails, the partial result carries the HTTP status and the error joins the upload and writer failures. For DoStream, record errors from reading or copying the returned body as well as the initial request error.

## TLS Configuration

### SSL/TLS Version Control

Control SSL/TLS protocol versions for security and compatibility.

#### Basic Version Control

```go
import "github.com/WhileEndless/go-rawhttp/pkg/tlsconfig"

// Force TLS 1.3 only (most secure)
opts := rawhttp.Options{
    Scheme:        "https",
    Host:          "modern-server.com",
    Port:          443,
    MinTLSVersion: tlsconfig.VersionTLS13,
    MaxTLSVersion: tlsconfig.VersionTLS13,
}

// TLS 1.2+ (recommended for production)
opts := rawhttp.Options{
    Scheme:        "https",
    Host:          "api.example.com",
    Port:          443,
    MinTLSVersion: tlsconfig.VersionTLS12,
    MaxTLSVersion: tlsconfig.VersionTLS13,
}

// Legacy SSL 3.0 support (use with extreme caution)
opts := rawhttp.Options{
    Scheme:        "https",
    Host:          "legacy-system.com",
    Port:          443,
    MinTLSVersion: tlsconfig.VersionSSL30,
    InsecureTLS:   true, // Required for deprecated versions
}
```

#### Using Security Profiles

```go
import "github.com/WhileEndless/go-rawhttp/pkg/tlsconfig"

// Apply pre-configured secure profile
tlsConf := &tls.Config{}
tlsconfig.ApplyVersionProfile(tlsConf, tlsconfig.ProfileSecure)
// Result: TLS 1.2-1.3 with secure defaults

opts := rawhttp.Options{
    Scheme:    "https",
    Host:      "example.com",
    Port:      443,
    TLSConfig: tlsConf,
}

// Available profiles:
// - ProfileModern:     TLS 1.3 only
// - ProfileSecure:     TLS 1.2-1.3 (recommended)
// - ProfileCompatible: TLS 1.0-1.3
// - ProfileLegacy:     SSL 3.0-TLS 1.3 (includes insecure versions)
```

#### Cipher Suite Control

```go
import "github.com/WhileEndless/go-rawhttp/pkg/tlsconfig"

// Use secure TLS 1.2 cipher suites
opts := rawhttp.Options{
    Scheme:       "https",
    Host:         "api.example.com",
    Port:         443,
    CipherSuites: tlsconfig.CipherSuitesTLS12Secure,
}

// Custom cipher suite selection
opts := rawhttp.Options{
    Scheme: "https",
    Host:   "example.com",
    Port:   443,
    CipherSuites: []uint16{
        tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
        tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
    },
}

// Automatic cipher suite selection based on TLS version
tlsConf := &tls.Config{}
tlsconfig.ApplyCipherSuites(tlsConf, tlsconfig.VersionTLS12)
```

#### TLS Renegotiation

```go
// Disable renegotiation (default, most secure)
opts := rawhttp.Options{
    Scheme:           "https",
    Host:             "example.com",
    Port:             443,
    TLSRenegotiation: tls.RenegotiateNever,
}

// Allow renegotiation once
opts := rawhttp.Options{
    Scheme:           "https",
    Host:             "example.com",
    Port:             443,
    TLSRenegotiation: tls.RenegotiateOnceAsClient,
}
```

**Warning**: TLS renegotiation can have security implications. Use `RenegotiateNever` unless specifically required.

### Client Certificates (mTLS)

Mutual TLS (mTLS) allows clients to authenticate themselves to the server using client certificates.
For the client identity options, supply a complete certificate and private key
pair as PEM bytes or as file paths. A complete PEM pair takes precedence
over files. If any identity field is set and neither pair is complete,
HTTPS requests return a TLS error before sending the HTTP request. File
loading failures retain their filesystem cause for errors.Is and errors.As.
HTTP/1.1 and HTTP/2 add the request's client identity to a separate
certificate slice when combining these options with `TLSConfig.Certificates`.

#### Using PEM Byte Arrays

```go
clientCertPEM := []byte(`-----BEGIN CERTIFICATE-----
MIICljCCAX4CCQCFcV9...
-----END CERTIFICATE-----`)

clientKeyPEM := []byte(`-----BEGIN PRIVATE KEY-----
MIIEvQIBADANBgkqhk...
-----END PRIVATE KEY-----`)

opts := rawhttp.Options{
    Scheme:        "https",
    Host:          "mtls-server.example.com",
    Port:          443,
    ClientCertPEM: clientCertPEM,
    ClientKeyPEM:  clientKeyPEM,
}

sender := rawhttp.NewSender()
resp, err := sender.Do(context.Background(), request, opts)
if err != nil {
    log.Fatalf("mTLS request failed: %v", err)
}
defer resp.Body.Close()
```

#### Using File Paths

```go
opts := rawhttp.Options{
    Scheme:         "https",
    Host:           "mtls-server.example.com",
    Port:           443,
    ClientCertFile: "/path/to/client.crt",
    ClientKeyFile:  "/path/to/client.key",
}

sender := rawhttp.NewSender()
resp, err := sender.Do(context.Background(), request, opts)
```

#### mTLS with Custom CA

When TLSConfig.RootCAs is unset, each CustomCACerts entry must contain at
least one parseable PEM certificate. If an entry fails to load, the TLS
error identifies its zero-based index. HTTP/1.1 and HTTP/2 both stop before
sending the HTTP request. The CLI reports exit code 60 for this failure.

Combine client certificates with custom CA trust for self-signed server certificates:

```go
caCertPEM, _ := os.ReadFile("server-ca.pem")
clientCertPEM, _ := os.ReadFile("client.crt")
clientKeyPEM, _ := os.ReadFile("client.key")

opts := rawhttp.Options{
    Scheme:        "https",
    Host:          "self-signed-mtls.example.com",
    Port:          8443,
    CustomCACerts: [][]byte{caCertPEM},  // Trust server's CA
    ClientCertPEM: clientCertPEM,        // Client authentication
    ClientKeyPEM:  clientKeyPEM,
}

sender := rawhttp.NewSender()
resp, err := sender.Do(context.Background(), request, opts)
if err != nil {
    log.Fatalf("mTLS handshake failed: %v", err)
}
defer resp.Body.Close()

fmt.Printf("TLS Version: %s\n", resp.TLSVersion)
fmt.Printf("Cipher Suite: %s\n", resp.TLSCipherSuite)
```

#### mTLS with HTTP/2

Client certificates work seamlessly with HTTP/2:

```go
opts := rawhttp.Options{
    Scheme:        "https",
    Host:          "h2-mtls.example.com",
    Port:          443,
    Protocol:      "http/2",
    ClientCertPEM: clientCertPEM,
    ClientKeyPEM:  clientKeyPEM,
}

sender := rawhttp.NewSender()
resp, err := sender.Do(context.Background(), request, opts)
// HTTP/2 with mTLS authentication
```

**Notes:**
- Client certificates can also be provided via `TLSConfig.Certificates`
- PEM data is preferred over file paths for better control
- Private keys must be unencrypted (no password protection)
- Supports both HTTP/1.1 and HTTP/2 protocols
- Certificates are validated during TLS handshake

## Advanced Usage

### Custom Transport Configuration

For advanced users who need custom transport behavior:

```go
import (
    "github.com/WhileEndless/go-rawhttp/pkg/client"
    "github.com/WhileEndless/go-rawhttp/pkg/transport"
)

// Create custom transport
customResolver := &net.Resolver{
    PreferGo: true,
    Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
        // Custom DNS resolution logic
    },
}

transport := transport.NewWithResolver(customResolver)
httpClient := client.NewWithTransport(transport)

// Use with rawhttp
sender := &rawhttp.Sender{Client: httpClient}
```

### Protocol Extension

The modular architecture allows for future protocol extensions:

```go
// Future HTTP/2 support example
type HTTP2Sender struct {
    // HTTP/2 specific implementation
}

func (s *HTTP2Sender) Do(ctx context.Context, req []byte, opts Options) (*Response, error) {
    // HTTP/2 implementation
}
```

## Sharing a Sender across goroutines

For a valid HTTP/1 target, a request canceled before connection setup creates no
per-host pool entry. A caller deadline while waiting for pool capacity preserves
the caller’s cause and leaves the active connection available to its owner.

Create one `Sender` for the application or component and close it after its
workers finish. Each call to `Do` blocks its calling goroutine. Concurrent
goroutines may share the sender across HTTP/1, HTTP/2 and WebSocket opening
handshakes. Give each operation its own response and use a child context when
it needs independent cancellation. Treat shared request bytes and referenced
options (maps, slices, TLS settings) as immutable until the calls finish.

With reuse enabled, ordinary HTTP/1 requests can occupy separate connections
while HTTP/2 requests can use separate streams on one pooled connection. HTTP/1
pipelining is a separate explicit API. A WebSocket dial returns a session
owned by the caller. HTTP/1 Upgrade takes over its connection and HTTP/2
extended CONNECT currently opens a dedicated connection. Keep a session open
across messages and close it when finished. Use one reader per session and
serialize writes when sharing an HTTP/1 WebSocket connection.

To bound work across protocols and destinations, have a fixed number of
workers consume jobs. The HTTP/1 pool's per-host connection limit controls
only that pool. In this example the producer closes `jobs` after submission.
Each job supplies its own context, request bytes and options.

```go
sender := rawhttp.NewSender()
defer sender.Close()

var wg sync.WaitGroup
for range 16 {
    wg.Add(1)
    go func() {
        defer wg.Done()
        for job := range jobs {
            resp, err := sender.Do(job.Context, job.Request, job.Options)
            // Consume the response here, including partial data on error.
            handleResult(resp, err)
            if resp != nil {
                resp.Close()
            }
        }
    }()
}
wg.Wait()
```

## Constants and Defaults

```go
const (
    DefaultMemoryLimit = 4 * 1024 * 1024 // 4MB
    DefaultConnTimeout = 10 * time.Second
    DefaultReadTimeout = 30 * time.Second
    MaxHeaderBytes     = 64 * 1024        // 64KB
)
```

HTTP/1 pool statistics report current destinations. The periodic idle sweep
drops a destination once its idle sockets, active reservations and capacity
waiters are all gone. Lifetime totals remain available after that cleanup.

### PoolConfig

Configuration for connection pool behavior.

```go
type PoolConfig struct {
    MaxIdleConnsPerHost int           // Max idle connections per host (default: 2)
    MaxConnsPerHost     int           // Max total connections per host (0 = unlimited)
    MaxIdleTime         time.Duration // Idle connection timeout (default: 90s)
    WaitTimeout         time.Duration // Wait for available connection (0 = no wait)
}
```

**Fields:**
- `MaxIdleConnsPerHost`: Maximum number of idle connections to keep per host. Default: 2
- `MaxConnsPerHost`: Maximum total connections (idle + active) per host. 0 means unlimited. Default: 0
- `MaxIdleTime`: How long an idle connection can remain in the pool. Default: 90 seconds
- `WaitTimeout`: How long to wait for an available connection when pool is exhausted. Default: 0 (no wait)

**Example:**
```go
config := rawhttp.PoolConfig{
    MaxIdleConnsPerHost: 5,
    MaxConnsPerHost:     10,
    MaxIdleTime:         90 * time.Second,
    WaitTimeout:         5 * time.Second,
}
sender := rawhttp.NewSenderWithPoolConfig(config)
```

### PoolStats

When an HTTP/1 request waits for a per-host slot and `WaitTimeout` expires,
the error category is `timeout`, its operation is `pool_wait`, and
`WaitTimeouts` increases once. The request context can still be active.
With waiting disabled, a full pool returns category `connection` and operation
`pool_wait`. A caller deadline preserves `context.DeadlineExceeded` and
any custom cancellation cause. Both immediate rejection and caller
cancellation leave `WaitTimeouts` unchanged.

```go
type PoolStats struct {
    ActiveConns  int                      // Currently in use (checked out)
    IdleConns    int                      // Idle in pool (available)
    TotalReused  int                      // Lifetime reuse count
    TotalCreated int                      // Lifetime creation count
    WaitTimeouts int                      // Lifetime wait timeout count
    HostStats    map[string]HostPoolStats // Per-host statistics
}

type HostPoolStats struct {
    ActiveConns int // Active connections for this host
    IdleConns   int // Idle connections for this host
}
```

**Example:**
```go
stats := sender.PoolStats()
fmt.Printf("Active: %d, Idle: %d\n", stats.ActiveConns, stats.IdleConns)
fmt.Printf("Total Created: %d, Total Reused: %d\n", stats.TotalCreated, stats.TotalReused)

for host, hostStats := range stats.HostStats {
    fmt.Printf("%s: Active=%d, Idle=%d\n", host, hostStats.ActiveConns, hostStats.IdleConns)
}
```

### HTTP2TransportSettings

Use `rawhttp.DefaultHTTP2TransportSettings()` to change individual Sender settings while preserving the other defaults. `rawhttp.HTTP2Settings` aliases the low-level HTTP/2 client options.

```go
type HTTP2TransportSettings struct {
    EnableServerPush     bool   // Advertise SETTINGS_ENABLE_PUSH (default false); pushed responses are not delivered
    EnableCompression    bool   // Enable HPACK compression (default: true) 
    MaxConcurrentStreams uint32 // Advertised peer-initiated stream limit (default: 100, zero omits setting)
    InitialWindowSize    uint32 // Flow control window size (default: 4 MiB)
    MaxFrameSize         uint32 // Maximum frame size (default: 16384)
    MaxHeaderListSize    uint32 // Maximum header list size (default: 10 MiB)
    HeaderTableSize      uint32 // HPACK table size (default: 4096)
}
```

**Example:**
```go
http2Settings := rawhttp.DefaultHTTP2TransportSettings()
http2Settings.MaxHeaderListSize = 1 << 20

opts := rawhttp.Options{
    Scheme:        "https", 
    Host:          "api.example.com",
    Port:          443,
    Protocol:      "http/2",
    HTTP2Settings: http2Settings,
}
```

### Parsing a proxy URL

`rawhttp.ParseProxyURLChecked(input)` returns `(*ProxyConfig, error)`.
On failure, `GetErrorType(err)` returns `"validation"` and the diagnostic
omits the supplied URL. Check the error before assigning `opts.Proxy`.
The single-result `ParseProxyURL` returns nil on invalid input, and a nil
`Options.Proxy` selects a direct connection.

For a manually configured `ProxyConfig`, put the hostname or IP address in
`Host` and the port in `Port`. Zero selects the proxy type's default port.
IPv6 addresses may include brackets, and internationalized names use their
ASCII DNS form. An invalid endpoint returns a validation error before lookup
or dialing. An IPv6 zone identifies the interface for the proxy connection
and is omitted from its default TLS identity.
Buffered HTTP/1.1 and HTTP/2 responses report the normalized endpoint in
`ProxyAddr` and the connected peer separately in `RemoteAddr`.

## Compatibility

- Library module minimum Go 1.24.0. The separate CLI module requires Go 1.25.0.
- HTTP/1.1 and HTTP/2 support
- ALPN negotiation for HTTPS
- H2C support for HTTP/2 over cleartext
- Runtime tests cover Linux/amd64 and Linux/386. The verification plan lists cross-builds for
  Windows/amd64 and macOS/arm64. [Platform verification](HTTP1_PLAN.md#platform-coverage)

## HTTP/1 response ownership

Close each Sender when finished. Close every non-nil Response, including partial
results. A response that started but ended early carries ErrIncomplete and
Incomplete. Body.Reader and Raw.Reader work with both in-memory and spilled
data. Body.Bytes is only available for in-memory data.

```go
resp, err := sender.Do(ctx, request, opts)
if resp != nil {
    defer resp.Close()
}
if errors.Is(err, rawhttp.ErrIncomplete) {
    // resp.Raw.Reader() exposes the received prefix for inspection.
    // A short download must not be treated as a completed transfer.
    return err
}
if err != nil {
    return err
}
```

StatusCode and Headers describe the final message. Informational holds preceding
1xx responses in arrival order. Trailers holds fields following the terminating
chunk. Raw includes the received status lines, headers, chunk encoding and
trailers. Body contains the framed payload. HEAD, 204, 304, 101 and successful
CONNECT have no parsed HTTP body. A lone interim response followed by EOF has
StatusCode zero, the interim message in Informational, and ErrIncomplete.

For buffered HTTP/1 and HTTP/2 calls, set `ReuseConnection: true` and
`DisableStaleRetry: true` to reuse healthy sockets and return the first
stale-connection error to the caller. With retries enabled, a safe method
can be sent once more on a fresh connection. A peer HTTP/2 GOAWAY with a
nonzero error code ends the call and preserves the peer error. Protocol
fallback has its own policy. To require one protocol, set `Protocol`
explicitly and leave `EnableProtocolFallback` false.

For an editor that already holds the complete bytes of a single valid HTTP/1
request, pass those bytes directly to `Sender.DoRaw`. It validates a single
message before dialing and writes the supplied bytes to a dedicated connection.
The method returns the raw response stream. It does not follow redirects,
synthesize HTTP headers, or replay the request. TLS and proxy negotiation,
when configured, have their own transport traffic. On TLS the byte comparison
applies to decrypted HTTP data.

```go
opts := rawhttp.DefaultOptions("https", "example.org", 443)
opts.Protocol = "http/1.1"
body, err := sender.DoRaw(ctx, requestBytes, opts)
if err != nil {
    return err
}
defer body.Close()
_, err = io.Copy(dst, body)
return err
```
Read and close the returned io.ReadCloser. Its dedicated socket is owned by
the caller after DoRaw returns. Reads stop at EOF, cancellation, Close or the
configured read deadline. A persistent server can keep the socket open after
its message ends. Use a context deadline, read the desired amount, or request
Connection: close when reading to EOF. HTTPS yields decrypted HTTP bytes.
If the context interrupts a socket read, errors.Is can identify the context
error, a custom cancellation cause, and the underlying read error. When
local teardown makes the socket return EOF, the read reports net.ErrClosed.
A read started after an explicit Close also reports net.ErrClosed.
Explicit Close can be repeated and returns the same cleanup result on each
call.
A socket close failure has library category `io`. If writing the request
or setting the read deadline fails and closing the socket also fails,
the returned setup error preserves both causes for `errors.Is`.
A peer that closes cleanly produces io.EOF even when
its Content-Length promises more bytes than it sent. DoRaw leaves HTTP
framing validation to the caller.

## HTTP/1.1 pipelining

DoRaw and the pipeline classify locally rejected HTTP/1 request input as
`validation`. For example, empty input also matches `io.EOF` via
`errors.Is`. A pipeline call rejected before queueing has no
`ErrOutcomeUnknown`. An invalid pipeline origin or negative capacity
also returns a validation error.

For an editor submitting HTTP/1.1 requests through a pipeline, use
`PipelineConfig{RequireExactRequest: true, MaxRequestBytes: 1 << 20}` to
accept only requests the pipeline can forward byte-for-byte, with a 1 MiB
input ceiling per request. Forms that would require serialization return
a local validation error. The size limit is checked before parsing and
copying. When reserialization is allowed, the generated request must also fit
the same byte limit. An oversized result gets a validation error before it
enters the queue, and eligible batch entries can still proceed. Zero disables
the size limit. Caller-owned slices, concurrent
submissions, queued responses and disk storage have separate costs.
`BodyMemLimit` controls when a response spills to disk.

NewPipelineClient(opts, PipelineConfig{}) binds a client to one origin.
Keep its TLS and proxy settings immutable during use. Do accepts concurrent
calls. DoBatch submits in input order and returns one PipelineResult per index.
Close every non-nil result.Response and the pipeline itself. The defaults are
one connection, four outstanding requests and 64 queue slots. MaxInFlight and
QueueSize change those limits. Each submission reserves a queue slot before
parsing or copying the request. A full queue waits for space, cancellation
or pipeline closure. While waiting, the library retains the caller's input
without creating another payload-sized copy. Keep the input immutable
until the call returns. Admission limits apply to the client queue and
request preparation. The worker can also hold a request it has dequeued.
An HTTP/1 pipeline releases its request-byte copy when a queued call finishes
without starting a write, even while an earlier response is still pending.

The pipeline validates one HTTP/1.1 message per submission. Origin-form requests
with CRLF headers, a single Host field, and either no body or a single canonical
Content-Length retain their original header order, spelling, whitespace and body
bytes. A single chunked transfer coding with CRLF chunk framing also preserves
the original chunk sizes, extensions and declared trailer fields. The CLI enables RequireExactRequest for pipeline entries when
`--reject-raw-normalization` is set. A rejected entry has its own validation
error and eligible siblings can proceed. By default, other accepted
forms pass through Go's HTTP request writer and can change representation. GET, HEAD, OPTIONS and TRACE may overlap. Other methods and
Connection: close run alone. Upgrade, CONNECT and Expect are rejected on this
API. Responses are always delivered in connection order. A slow first response
holds up later ones. Body completion is required for reuse.

Pipeline requests are never automatically replayed. ErrOutcomeUnknown means a
write started and a complete response could not be confirmed. Cancellation of a
sent request closes its connection and may affect later outstanding requests.
An unstarted queued request may be cancelled independently. With a context
already cancelled at submission, an open pipeline returns the cancellation
error before parsing or copying the HTTP request. DoBatch can return
successful, partial and failed entries in the same slice.

A response body writer can close its pipeline. Shutdown closes the socket
and releases the queue while the active writer finishes. The active
`Do` or `DoBatch` result waits for the writer to return. A fully received
response can succeed. A partial write preserves the accepted count in
`BodyWriterBytes`, the received bytes in `Body` and the writer error.
Later outstanding requests report `ErrOutcomeUnknown`. A queued request
whose write never started reports pipeline closure. A TLS verification
callback can also close the pipeline before the application request is
written. That request returns a closure error without `ErrOutcomeUnknown`.

Run the [local Go example](../examples/http1_pipeline.go) with
`go run examples/http1_pipeline.go`.

For stored and pipelined chunked HTTP/1 responses, a forbidden trailer field produces a protocol error as soon as its line is read. The partial response includes the body, preceding valid trailers and the raw prefix through the offending line. The client closes the connection.

For stored HTTP/2 responses, the client validates the entire trailer block before exposing TrailerValues. A forbidden trailer field (such as Content-Length or a pseudo-header) yields a protocol error and a partial response containing the previously received status, headers and body.

For stored HTTP/1.1 and HTTP/2 responses, `Options.MaxInformationalResponses`
sets the number of informational responses retained per request. Zero uses 32.
A further informational status line ends the exchange with a protocol error
matching `ErrIncomplete`. The previously accepted responses remain available
in order, and the final status code is zero. An HTTP/1.1 101 upgrade is a final response.
If HTTP/1.1 interim headers end prematurely, the interim entry carries
`Incomplete: true` and contains its completed header fields. The raw buffer
retains the received prefix, including any unfinished line.
For a chunked HTTP/1.1 response, a trailer error can follow a fully
received body. Completed trailer fields remain in `Response.Trailers`.
A truncated trailer line matches `io.ErrUnexpectedEOF`, and malformed
trailer syntax returns the protocol error category. Both mark the response
incomplete.

For an HTTP/1.1 request with a body and `Expect: 100-continue`, Sender.Do
writes the headers first. A 100 releases the body; a final response ends the
exchange without uploading it. ExpectContinueTimeout defaults to one second
for a silent peer. ReadTimeout and context cancellation still bound the wait.

## WebSocket over HTTP/1.1

`Sender.DialWebSocket(ctx, url, WebSocketOptions)` accepts ws and wss URLs.
Use `kind, n, err := rawhttp.ReadWebSocketMessageTo(conn, dst, limit)` to
stream one message and count bytes accepted by the writer. A positive limit
applies after decompression. Zero allows any decoded size. A short write
without a writer error matches `io.ErrShortWrite` through `errors.Is`. Destination failures have the library I/O category. On a destination error
you can close the connection, or read the next message to skip the rest
of the current one. Use `conn.NextReader()` for direct reader access.
Keep the returned byte count alongside the error. If the peer closes the
connection after a non-final fragment, the destination can already contain
a prefix. In the NGINX Upgrade fixture the read error matches
`websocket.IsCloseError(err, websocket.CloseAbnormalClosure)` (1006).
A successful HTTP 101 handshake alone does not establish message delivery.
Supply unique, case-sensitive subprotocol tokens through either
`Subprotocols` or the `Sec-WebSocket-Protocol` request header. A successful
handshake may omit the selection. An unoffered or repeated selection closes
the socket and returns the handshake response and an error matching
`websocket.ErrBadHandshake`. Set `EnableCompression` to offer permessage-deflate
with no context takeover in either direction.
During either WebSocket opening handshake, a TLS verification callback can
call `Sender.Close()`. A handshake interrupted by sender shutdown returns an
error matching `net.ErrClosed` and `context.Canceled`. After a successful
dial the caller owns the session and closes it independently.

Each HTTP/2 WebSocket uses a dedicated connection. With x/net/http2 v0.47.0,
closing many short-lived sessions can leave TLS and frame buffers in the Go
heap for several seconds after the sockets close. The underlying transport
schedules delayed pool cleanup for directly created client connections. For
capacity measurements, sample heap both during session churn and after that
cleanup interval. The Linux resource test records both samples.

The URL selects the network destination. Both WebSocket dial methods accept
a single nonempty `Host` header under any capitalization. Its value supplies
the HTTP/1.1 Host or HTTP/2 :authority. Set `Transport.SNI` independently
for TLS. Repeated Host entries produce a `validation` error before dialing.
Both APIs reserve Connection, Upgrade, Sec-WebSocket-Key, Sec-WebSocket-Accept,
Sec-WebSocket-Version and Sec-WebSocket-Extensions for protocol negotiation.
Supplying any of these through `Header`
returns a `validation` error. Invalid field names, pseudo-headers and invalid
field values also fail before dialing. Use `EnableCompression` for the
compression offer.
The Transport field supplies the connection
timeout, proxy, ConnectIP, trust roots, client certificate, TLS versions and
cipher policy. Header, Subprotocols and EnableCompression configure the opening
handshake. A rejected handshake can return an HTTP response alongside the error.
With either WebSocket dial method, an invalid URL or repeated subprotocol
offer has category `validation` and operation `validate`. An HTTP refusal
or an unoffered subprotocol selected by the peer has category `protocol`
and operation `handshake`. Use `errors.As(err, &detail)` with
`var detail *rawhttp.TransportError` to inspect the operation. The HTTP
status remains available on the returned response.

```go
conn, resp, err := sender.DialWebSocket(ctx, "wss://example.com/echo",
    rawhttp.WebSocketOptions{Subprotocols: []string{"echo"}})
if err != nil {
    if resp != nil { resp.Body.Close() }
    return err
}
defer conn.Close()
if err := conn.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
    return err
}
kind, payload, err := conn.ReadMessage()
```

The session is a Gorilla WebSocket connection owned by the caller. Its message
and streaming APIs support one concurrent reader and one concurrent writer.
Set message read/write deadlines on the connection. Keep reading to process
ping, pong and close control messages. Dial's context covers the handshake.
For both WebSocket dial methods, when caller cancellation interrupts a pending
handshake, errors.Is matches context.Canceled and the custom reason supplied
to context.WithCancelCause. The dial error also retains the transport error
when the transport reports one.

### Cleartext HTTP/2 startup

For HTTP/2 SETTINGS, MaxFrameSize equal to zero selects 16384 bytes.
Explicit values from 16384 through 16777215 are advertised as supplied.
HeaderTableSize controls the HPACK dynamic table available for decoding
response headers. A value of zero disables that table. Request headers use
the peer's separately advertised table size; setting the local size to zero
still permits indexed request fields when the peer allows them.

For `pkg/http2.Client.DoFrames`, pass opening HEADERS followed by frames for
that same stream. DATA payloads can exceed the peer's maximum frame size.
The client splits them to fit both send windows and the frame size limit,
and applies the supplied padding and END_STREAM flag to the final fragment.
While an upload waits for credit, the client can receive an early response.
Any returned response, including a partial response, carries the same
connection ID, reuse flag, proxy and TLS information, and timing fields as
`DoWithOptions`.
Choose an odd 31-bit stream ID greater than all previously
opened IDs on that connection. A used or skipped ID returns a library
`validation` error before the client writes the opening HEADERS. Automatic
requests on the same connection continue above the explicitly reserved ID.
Both request paths wait for capacity when the peer limits concurrent streams.
After the final stream ID (2147483647) is reserved, the pool gives subsequent
requests a new connection. Active streams on the exhausted connection can
finish before its socket closes. A caller that acquired that connection
just before the last ID was reserved can receive a stale-connection error
during allocation, before it sends any request bytes.

Configure low-level receive limits between reads with
`handler.SetMaxReadFrameSize(n)` and `handler.SetMaxHeaderListSize(n)`.
The first bounds each wire payload, including each CONTINUATION, before
reading that payload. The default is 16,777,215 bytes and zero permits
only empty payloads. The second bounds the decoded header block, counting
each name and value plus 32 bytes per occurrence. Zero restores the 16 MiB
header-list default. These calls configure the local reader without sending
a SETTINGS frame.

On a managed connection, a fully decoded block marked as truncated by the
framer fails its stream with RST_STREAM(PROTOCOL_ERROR). Other streams can
continue using the same HPACK context. Use `errors.As` with
`golang.org/x/net/http2.StreamError` to read the affected stream ID and
code. The managed read loop also routes framer-reported stream errors to
the affected request. For example, a rejected trailer leaves the previously
received final status available and other streams can finish. A framing
or compression error that prevents the decoder from
finishing the block can still terminate the connection.

When reading a response with `pkg/http2.FrameHandler.ReadFrame`, a HEADERS
frame and its CONTINUATION frames produce one `HeadersFrame`. Use its
`Fields` slice for wire order, repeated fields and HPACK sensitive flags.
Its `Headers` map contains the last value for each name. If the initial
HEADERS frame carries priority, both `FrameHandler.ReadFrame` and retained
`Response.Frames` expose the dependency, exclusive bit and encoded weight
in `HeadersFrame.Priority`. An absent priority yields nil. For control and unknown extension
frames returned as a `GenericFrame`, `Payload()` contains the received payload
bytes, including reserved bits and GOAWAY debug data. The slice stays valid
after subsequent reads. The nine-byte frame header is excluded. Returned DATA
payloads can be retained across subsequent reads. For DATA, `PadLength`
specifies the number of trailing padding octets. Set `Padded: true` with
`PadLength: 0` for a frame with an explicit zero padding length. Positive
lengths imply padding. On receive, `Padded` records the wire flag, including
on DATA frames retained in `pkg/http2.Response.Frames`. Application body
bytes exclude the padding length byte and padding. Receive flow control
accounts for the entire DATA payload, including both.

On send, a nonempty `HeadersFrame.Fields` supplies all fields in order,
including duplicates and their HPACK sensitive flags. With an empty slice
the encoder uses `Headers`. `FrameHandler.SendFrame` splits a large header
block across HEADERS and CONTINUATION frames at 16 KiB, accounting for any
padding and priority prefix on the first frame. The connection-managed
HTTP/2 client follows the peer's negotiated maximum frame size.

Each block returned by `http2.Converter.EncodeHeaders` owns its bytes. Callers
can retain blocks across subsequent calls without copying. Serialize encoding
on a converter created by `NewConverter` and send its blocks in order because
they share an HPACK dynamic table.

For HTTP/2 requests built from text, Sender.Do sends Authorization,
Proxy-Authorization, Cookie and Set-Cookie fields using HPACK's never-indexed
representation. The peer receives the supplied values. Other request fields
can still use the dynamic table across requests on a pooled connection.

For outgoing requests, Sender.Do sizes HEADERS, CONTINUATION and DATA
using the peer's current SETTINGS_MAX_FRAME_SIZE, defaulting to 16384.
DATA is also limited by the available stream and connection flow-control
windows. Changes from the peer apply on the same persistent connection.
The reader enforces the locally advertised payload limit on each incoming frame.
An oversized frame returns a protocol error matching
`golang.org/x/net/http2.ErrFrameTooLarge`. If headers already arrived,
Sender.Do returns the partial response with ErrIncomplete; the oversized
payload contributes no body bytes.
A nonzero frame size outside that range or an InitialWindowSize above
2147483647 returns a validation error before dialing or reusing a connection.
This applies to transport defaults and per-call options.

For a known h2c endpoint, set `opts.Protocol = "http/2"` and
`opts.HTTP2PriorKnowledge = true` on options created with scheme `http`.
The client writes the HTTP/2 connection preface immediately. The CLI exposes
this through `--http2-prior-knowledge`. In legacy Upgrade mode, the client
probes with `OPTIONS /`. The probe accepts up to
`MaxInformationalResponses` interim responses before the switch, with a
default of 32 and a 64 KiB read limit through the switching headers.
After a successful upgrade the application request
uses stream 3. A peer can finish stream 1 and send GOAWAY before accepting
stream 3. If this prevents the request from completing, inspect
`http2.GoAwayError` from `golang.org/x/net/http2` with `errors.As`.
The loopback Apache fixture can either complete stream 3 or close after stream 1, depending on timing. After this specific GOAWAY, a caller can use the same Sender to make a fresh GET with
`HTTP2PriorKnowledge` enabled on that endpoint.

Set `RetryH2CUpgradeWithPriorKnowledge` on `Sender.Do` options to allow
one direct HTTP/2 attempt for a safe method when a legacy Upgrade peer
sends GOAWAY with NO_ERROR and LastStreamID 1 before an application
response. The option is off by default. It uses the existing one-retry
budget. It is independent of `DisableStaleRetry`.

On IIS, use HTTPS for HTTP/2 negotiation. A peer that sends
HTTP_1_1_REQUIRED allows a safe-method retry over HTTP/1.1 when
`EnableProtocolFallback` is set, or when the protocol was inferred
from the request. An explicit HTTP/2 request with fallback disabled
returns the original peer error. Either a stream reset or a connection
GOAWAY can carry this signal.

For HTTPS, a nonzero minimum or maximum version in `TLSConfig` takes priority
over its corresponding option. The default minimum is TLS 1.2. When the
effective maximum is below the minimum, the client returns a TLS error before
opening a connection to the origin or proxy. Both transports also preserve a
nonzero renegotiation setting supplied in `TLSConfig`.

For buffered HTTPS requests with pooling enabled, changing the custom root
certificates or the configured cipher list selects a separate pool. Restoring
the earlier values can reuse its connection while that connection is still idle
and available. Keep referenced settings immutable during active calls.

For an HTTPS origin with custom CA bundles, a new connection validates the
configured trust store before dialing the origin or proxy. Each supplied PEM
bundle must contain a parseable certificate. An explicit `TLSConfig.RootCAs`
takes precedence. A rejected bundle returns a TLS error identifying its index.
A CLI failure to read the `--cacert` file is reported as local I/O.

A new HTTPS connection also loads any configured client certificate and private
key before dialing. An incomplete pair, mismatched key or missing identity file
returns a TLS error. File errors remain accessible through `errors.Is`, including
`os.ErrNotExist`. A complete in-memory identity takes priority over file paths.

For origin TLS, a nil `TLSConfig.NextProtos` selects the transport default.
An explicitly empty slice omits ALPN. A nonempty slice is offered in the
supplied order. If the server selects an incompatible protocol, the client
closes that connection before writing an application request. An HTTP/1
connection can proceed when the server selects no ALPN.

HTTPS negotiates HTTP/2 through TLS ALPN. When TLS completes without
selecting h2, Do (with HTTP/2), DoStream and DialHTTP2WebSocket return
an error matching `rawhttp.ErrHTTP2NotNegotiated` unless Do successfully
falls back. Use `errors.As` with `*rawhttp.HTTP2NegotiationError` to read
the selected ALPN value. HTTP/1.1 fallback permits an empty selection or
`http/1.1`. The category is `protocol` and the operation is `alpn`. For an incompatible
selection, the transport error includes the origin `Host`, `Port` and joined
`Addr`. This also applies to HTTP/1 streaming and WebSocket Upgrade.
Automatic downgrade uses recognized causes, including ALPN negotiation,
an explicit legacy h2c Upgrade refusal and applicable HTTP/2 peer codes.
Proxy reason phrases and diagnostic strings do not trigger fallback.
With connection reuse enabled, stale-connection retry also uses known
socket errors and typed HTTP/2 signals. Text such as "connection reset by
peer" in a proxy response does not cause another connection attempt.
When the certificate verifier rejects the handshake, Do returns the TLS
error directly, including for a GET with protocol fallback enabled.
For an explicitly configured HTTP/2 POST, Do can send the request over
HTTP/1.1 when EnableProtocolFallback is set and TLS selected HTTP/1.1 or no ALPN.
When the input request line uses `HTTP/2` or `HTTP/2.0`, fallback writes
`HTTP/1.1` in the version field. It preserves the target, headers and body
bytes and leaves the caller's request slice intact.

### WebSocket over HTTP/2

Use `Sender.DialHTTP2WebSocket` for RFC 8441 extended CONNECT. It opens a
dedicated connection and waits for the peer to advertise extended CONNECT.
A ws URL starts HTTP/2 directly. A wss URL requires TLS ALPN h2. Transport
options control trust roots, SNI and the dial address. The handshake context
controls setup. After success the caller owns the session and calls Close to
interrupt pending I/O. One reader can run concurrently with writes.

```go
session, resp, err := sender.DialHTTP2WebSocket(ctx, "wss://example.com/echo",
    rawhttp.WebSocketOptions{Subprotocols: []string{"echo"}, EnableCompression: true})
if err != nil {
    if resp != nil {
        defer resp.Body.Close()
    }
    return err
}
defer session.Close()
if err := session.WriteMessage(websocket.BinaryMessage, payload); err != nil {
    return err
}
kind, echoed, err := session.ReadMessage()
```

For HTTP/1 WebSockets, a transport EOF received with the final payload bytes
of a non-final fragment returns abnormal closure (1006). The bytes already
read remain available to the application. If a transport error arrives
with the last bytes of a complete message, the message succeeds and the
next read reports the connection error.

When a control frame between fragments is truncated by EOF,
`ReadMessageTo` returns the number of payload bytes already written and
a WebSocket abnormal closure error (1006).

Set `WebSocketOptions.ReadLimit` to configure the initial incoming
message limit before the dial returns. Both dial methods apply it.
On an HTTP/1.1 WebSocket, Gorilla limits the aggregate encoded payload
and can return previously read fragments with the limit error.
For a separate decoded limit, pass it to `ReadWebSocketMessageTo`.
On an HTTP/2 WebSocket, the setting covers both encoded and decoded bytes.
Call `session.SetReadLimit(n)` between reads to change the limit on an
open session. For HTTP/2 the limit applies to the combined data frame
payloads and to the decompressed message. Control frames consume no message budget. A
nonpositive value (the default) permits any message size. On overflow
`ReadMessage` returns `websocket.ErrReadLimit` with no message data.
An HTTP/2 session attempts Close 1009 for up to one second before
releasing the connection. A shorter read context deadline also bounds
the close attempt. The returned error still matches `websocket.ErrReadLimit`,
and streamed reads retain their accepted byte count.

If a 2xx extended CONNECT response selects an unoffered subprotocol or an
unsupported extension, the dial returns a protocol error matching
`websocket.ErrBadHandshake`. The returned response retains the HTTP status
and handshake headers. Its body is `http.NoBody` because the client has
already released the rejected session. A non-2xx refusal preserves its
HTTP response body for inspection. After reading the desired bytes, close
`resp.Body` to release the dedicated connection, even when the server is
still streaming. Concurrent and repeated closes share a single cleanup
result. If cleanup fails, its library category is `io` and the underlying
causes can be inspected with `errors.Is` or `errors.As`.
ReadMessage handles fragmentation and
responds to ping and close frames. To initiate an orderly shutdown, send a
CloseMessage and read the peer's close response before calling Close.

### Partial HTTP/2 responses

When final response headers have arrived, a subsequent stream failure can
return both a response and an error from Sender.Do. Check
`errors.Is(err, rawhttp.ErrIncomplete)`. The response has `Incomplete` set
and owns its buffers. Inspect the received headers and body and close it as
usual. A partial response stops automatic replay and protocol fallback.

When converting a stored HTTP/2 body to its text representation, a read
failure can occur after bytes have already reached the application writer.
`BodyWriterBytes` counts those accepted bytes. If reading the stored body
stops partway, `Raw` retains the formatted headers and available prefix,
and the conversion error is returned. If the stored body cannot be opened,
the text capture still includes available informational and final headers.
Parsed trailers remain accessible through `TrailerValues`. Before reading a
spill, the buffer checks the pathname and independently opened handle against
the original file. A detected replacement returns an I/O error. Readers
opened earlier retain their original snapshot. Cleanup checks the pathname
before removal. That check and removal are separate filesystem operations,
so use a temporary directory whose entries are controlled by the application. The formatter leaves a chunked
representation open when the source fails before its trailers. A failure
flushing the destination is also accessible through `errors.Is`.
Content-Length is checked against received content bytes. HEAD and 304
responses may describe a representation length while carrying no content.

### TLS verification with SNI disabled

Sender.Do rejects an unsupported explicit Protocol with a validation error,
even with EnableProtocolFallback enabled. The HTTP/1 options select the
transport; the request bytes supply the HTTP/1 version on the wire.
DoStream and DoRaw also report unsupported protocol choices as validation
errors. When DoStream rejects an invalid URL or protocol, or receives a
request after Sender.Close, it closes a supplied request body without
reading it. A cleanup failure is joined to the original rejection as an
`io` error. Use `errors.Is` to inspect the underlying Close error. The
validation category or `net.ErrClosed` remains available. Direct callers of
`pkg/client.Client.DoStream` get the same validation and upload cleanup
for a nil request, missing URL or host, and unsupported scheme or protocol.
Validation runs before connection lookup.

For both HTTP/1 and HTTP/2, supply a nonempty origin Host, a Port from
1 through 65535 and a Scheme of `http` or `https`. Combining `DisableSNI`
with a nonempty `SNI` returns a validation error. These checks precede
pool lookup and TCP dialing, including when ConnectIP is set.

Set `DisableSNI` and leave `TLSConfig.ServerName` empty to omit the SNI
extension. With verification enabled, the TLS client validates the certificate
chain against the configured roots and checks the logical target host. A
`ConnectIP` override changes the dial address. DNS-name verification uses the
configured TLS clock and supplies the verified chains to the application's
verification callbacks. An explicit `TLSConfig.ServerName` retains its
existing precedence. `Response.TLSServerName` records the SNI actually sent.

Internationalized connection hosts are converted to ASCII IDNA for DNS and
the default TLS identity. An explicitly supplied HTTP Host field or request
target remains independent of the connection hostname.

### HTTP/2 flow-control errors

A stream-level WINDOW_UPDATE that overflows the send window fails the
affected stream. Callers can inspect its stream ID and FLOW_CONTROL_ERROR
using `errors.As` with `golang.org/x/net/http2.StreamError`. Other streams
on the connection can continue. Overflow of the connection window closes
the connection and exposes an `http2.ConnectionError`.
[HTTP/2 flow-control windows](https://www.rfc-editor.org/rfc/rfc9113.html#section-6.9.1)

### HTTP/2 idle connections

Set `opts.DisableHTTP2HealthPing = true` to suppress periodic idle probes on
pooled HTTP/2 connections used by `Sender.Do`. The lower-level option is
`http2.Options.DisableHealthPing`. Connections with different probe policies
are pooled separately. The client still acknowledges peer PING frames.

The pool checks idle connections every 30 seconds. After five minutes
without application use, an idle connection is eligible for removal on the
next check, even if the server has answered health probes. Open streams and
requests waiting to open a stream keep their connection in use.

### Closing pooled HTTP/2 connections

With `pkg/http2.Transport`, pass a key from `GetPoolStats().Connections` to
`CloseConnection` to close one pooled configuration. A direct route such as
`example.test:443` closes all pooled configurations of that direct route.
A proxy route key selects only connections through that proxy. Active streams
on a closed connection receive its shutdown error.

### HTTP/2 setup errors

Invalid peer SETTINGS and a missing opening SETTINGS frame yield the library
error category `protocol`. Use `errors.As` with
`golang.org/x/net/http2.ConnectionError` to inspect the HTTP/2 code.
An oversized frame also preserves `http2.ErrFrameTooLarge` for `errors.Is`.

### HTTP/2 connection timeout

A positive `ConnTimeout` bounds setup for a new HTTP/2 request through the
peer's initial SETTINGS, including proxy negotiation, TLS and h2c startup.
The request context can expire sooner. With reuse enabled, concurrent requests
for the same connection configuration share a pending dial. A waiting caller
can time out independently. Expiry during this wait or while reading the
initial SETTINGS returns the library category `timeout`. Explicit cancellation interrupts a pending SETTINGS read and
preserves the caller’s cancellation cause. Once connected, buffered HTTP/2 requests use `ReadTimeout` for the wait
between response frames. Each new wait starts after the previous frame has
been processed, including writes to storage and `ResponseBodyWriter`. A
destination that blocks in `Write` needs its own cancellation mechanism.
If the destination cancels the request while accepting a non-final frame,
the client stops before delivering the next queued frame and preserves the
accepted byte count and cancellation cause.

### Chunked HTTP/1 requests sent over HTTP/2

When the request line specifies HTTP/1.1 and the input uses chunked transfer
coding, the converter decodes the chunks before sending DATA. Trailer fields
are sent in trailing HEADERS with END_STREAM, including when the body is
empty. Repeated trailer values retain their order. The converter returns an
error on a truncated chunked body or trailing bytes after the message.
FramesToText uses HTTP/1.1 chunked framing to represent a message containing
trailers so its content and trailing fields can be parsed separately.

When converting a text request to HTTP/2, regular headers and trailers
retain their relative order, including duplicate names interleaved with other
fields. HTTP/2 pseudo-fields precede regular fields. Host is represented by
`:authority` and hop-by-hop fields are removed during conversion.

An absolute HTTP or HTTPS `OPTIONS` target with neither a path nor a query
becomes `:path: *`. An explicit slash, query marker, or encoded path is
preserved in the HTTP/2 target. The network converter and the CLI request
view use the same target parsing rules.

For classic CONNECT over HTTP/2, put the tunnel authority in the request
line, for example `CONNECT [2001:db8::1]:443 HTTP/1.1`. The converter uses
that target for `:authority` and omits `:scheme` and `:path`. The sender's
transport endpoint still controls where it connects. For a successful
CONNECT response, DATA ends with the HTTP/2 stream. The response retains any
received Content-Length for inspection and ignores it for framing. This
also applies to malformed Content-Length values. See
[RFC 9113, §8.5](https://www.rfc-editor.org/rfc/rfc9113.html#section-8.5).

For HTTP/1 over an HTTPS proxy, changing `InsecureTLS` selects a separate
connection pool even when the origin uses plain HTTP. A request requiring
verification performs a verified proxy handshake before using a new tunnel.

HTTP/1 and HTTP/2 report proxy setup failures through `*rawhttp.ProxyError`.
For an HTTP CONNECT refusal, inspect `*rawhttp.ProxyConnectStatusError`
with `errors.As` to read the status code. An EOF while opening the tunnel
preserves the I/O cause. In HTTP/2 a proxy setup failure stops the attempt
before any application request or stale-connection replay.

The proxy reply header limit is 64 KiB across informational and final
responses. A successful CONNECT starts the tunnel immediately after the
header terminator. Content-Length and Transfer-Encoding in that reply have
no effect on tunnel data. A refusal exposes its status without reading the
proxy response body.

A positive `Proxy.ConnTimeout` sets a single proxy setup budget. For HTTP
and HTTPS proxies it covers dialing, the outer TLS handshake if configured,
and the CONNECT exchange. The request context can end the attempt sooner.
The proxy error preserves the cancellation sentinel and any caller-provided
cause for `errors.Is`. The setup budget stops applying once the tunnel opens.

`Proxy.ProxyHeaders` adds fields to the CONNECT request for either origin
protocol. An explicit `Host` must match the tunnel authority, including its
port. Supply proxy credentials through `Username` and `Password` or through
one `Proxy-Authorization` field. An explicit `Connection` field replaces the
HTTP/1 transport's default. CONNECT carries no request body and accepts a
single `Content-Length: 0` if supplied. Invalid or conflicting proxy fields
return a validation error before dialing the proxy.

Set `Proxy.ResolveDNSViaProxy` to send the origin hostname in HTTP/HTTPS
CONNECT instead of resolving it locally. An explicit `ConnectIP` takes
precedence for the tunnel address. TLS still verifies the origin
identity selected by the origin options, including when ConnectIP is set.
The byte-oriented HTTP/2 CONNECT path forwards the origin name by default.

SOCKS4 uses a locally resolved IPv4 address or an explicit IPv4 ConnectIP.
The request uses one terminating NUL after the user ID. IPv6 targets and
user IDs containing NUL return validation errors before contacting the proxy.

SOCKS5 uses the ASCII DNS form of internationalized names for local and
proxy resolution. Unscoped IPv6 addresses are supported. An IPv6 zone cannot
be carried in a SOCKS5 target. With username/password authentication, each
field may contain up to 255 bytes and a password requires a username.

For HTTPS proxies, the client offers HTTP/1.1 on the outer TLS connection
because it sends an HTTP/1.1 CONNECT request. Configure proxy trust with
`Options.Proxy.TLSConfig.RootCAs` and origin trust with
`Options.TLSConfig.RootCAs`. The origin can negotiate HTTP/2 inside the
tunnel even when the proxy uses HTTP/1.1.

For HTTP/2, `Response.Raw` contains a text representation reconstructed from
the decoded response. Informational responses precede the final status.
Responses with informational headers or trailers use HTTP/1.1 status lines
in this representation. Trailers follow a chunked body. The negotiated
protocol remains available in `Response.HTTPVersion`.

`BodyMemLimit` controls the returned body buffer for both HTTP versions.
Use `Body.Reader()` to read either memory-backed or disk-backed content.
Sender writes HTTP/2 DATA to the body buffer as it arrives. After final
headers and trailers are known, it reads that buffer to build Raw. The
threshold applies to body storage. Protocol queues, headers, TLS and the
raw buffer also use memory.

Set `opts.OmitHTTP2Raw = true` when a history entry needs only the decoded
metadata and the original HTTP/2 body payload. This skips the second pass
over the body and the extra spill file for the reconstructed text.
`resp.Raw` is an empty buffer and `resp.RawBytes` is zero. Read the payload
from `resp.Body` and its length from `resp.BodyBytes`. The same option
applies when a partial HTTP/2 response accompanies an error. HTTP/1 retains
its wire capture. The default is false.

A `ResponseBodyWriter` can call `Sender.Close()` from its Write method.
Shutdown cancels the exchange and releases pooled resources. If the response
is interrupted, inspect the returned partial body and match `ErrIncomplete`
and `net.ErrClosed` with `errors.Is`. Caller-managed writer work may finish
after shutdown returns.

If storing a response body fails partway through a `Sender.Do` call, inspect the
partial response and error together. A storage failure after a payload prefix
matches `ErrIncomplete`. `RawBytes` counts successfully stored raw bytes. `BodyBytes` counts stored payload bytes
and `BodyWriterBytes` counts bytes accepted by the optional writer. For a
missing temporary directory, `errors.Is(err, os.ErrNotExist)` identifies the
storage failure. After restoring the directory, a later request can succeed.
HTTP/1.1 retires the affected connection. HTTP/2 can reuse a healthy connection
after resetting the affected stream. In an HTTP/1 pipeline, a later request
already written on the retired connection can return `ErrOutcomeUnknown`.

On a shared HTTP/2 connection, an error returned by a ResponseBodyWriter
resets that response stream. A concurrent stream on the healthy connection
can continue receiving its own headers, payload and trailers. A GOAWAY
notification is independent of the rejected stream's response queue.
The rejected stream can drain its queued data before returning the error. Inspect
`BodyWriterBytes` on the failed response for the accepted byte count.

To consume HTTP/1 or HTTP/2 payload bytes while the server is still sending,
set `opts.ResponseBodyWriter` before calling `Sender.Do`. For example, with
an open file or another `io.Writer` named `dst`:

```go
opts.BodyMemLimit = 1 << 20
opts.ResponseBodyWriter = dst
resp, err := sender.Do(ctx, req, opts)
if resp != nil {
    defer resp.Close()
}
if err != nil {
    return err
}
```

The sender calls Write synchronously as data arrives, after HTTP framing
is removed and before any content decoding. A slow writer applies backpressure.
For HTTP/2, the peer regains stream credit after the payload is stored
and the writer accepts it. Connection credit is returned separately.
Receive windows count the complete DATA payload, including padding. A
stream-window violation gives HTTP/2 FLOW_CONTROL_ERROR for that stream
and preserves any response prefix. A connection-window violation closes
the connection with FLOW_CONTROL_ERROR. For Sender.Do, set
`HTTP2ControlWriteTimeout` to bound both waiting for the HTTP/2 writer
slot and writing the control frame. A nonpositive value uses one second.
An expired budget tears down the connection and reports a timeout to
pending streams. If a local reset is waiting for the writer and the peer
resets that stream or excludes it with GOAWAY, the pending reset is dropped
and other active streams keep their connection. Connections are pooled by their effective control
timeout. A positive per-request WriteTimeout takes precedence for
application-triggered resets and stream credit writes. A stream credit update
waiting for the writer is dropped when the receive side of its stream ends. Other
streams can use that credit while the slow stream is waiting for its
writer. With frame retention disabled, adjacent queued DATA can be
delivered in one write. Byte order and the received frame count are
preserved. Pending events have a per-stream budget derived from the
receive window and header limit, capped at 32 MiB of accounted data and
4096 events. A stream that exhausts its queue returns its available
partial response and an I/O error matching `ErrResponseQueueLimit`. At the
first overflow, the connection stops further uploads on that stream and
sends one CANCEL reset without waiting for the application writer. Locally
detected stream-level protocol errors also stop the upload. Other streams can
continue. The caller closes the writer and must arrange
for blocked writes to return.
A short write or writer error ends the request with a partial response.
Both HTTP/1.1 and HTTP/2 report the `io` category. Use `errors.Is` to
match the writer's cause or `io.ErrShortWrite` for a short write without
a writer error. The body store can include the whole payload chunk offered
to the writer, including its unaccepted suffix. This also applies when the
body has spilled to disk.
Use `resp.BodyWriterBytes` for the total number of bytes the configured writer
reported accepting, including valid counts returned alongside errors. An
invalid count contributes zero for that call. With no application writer
the counter stays zero. The low-level HTTP/2 response exposes the same field.
In the lower-level HTTP/2 API, FramesReceived
includes the DATA frame that triggered the failure. With frame retention
enabled the partial response also carries that frame's payload and END_STREAM
flag.
Normal Body and Raw storage still applies. Use a separate destination for
each concurrent request, or synchronize shared writers.

Set `MaxResponseBodyBytes` to cap stored HTTP/1 and HTTP/2 payloads,
including pipeline responses. The limit counts bytes after transfer framing
and before content decoding. A nonpositive value leaves the payload size
unlimited. `BodyMemLimit` still determines when storage spills to disk.
An exact fit succeeds. Overflow keeps the allowed prefix in Body and in the
payload portion of Raw and returns an I/O error matching both
`ErrResponseBodyLimit` and `ErrIncomplete`. An optional ResponseBodyWriter
receives up to the same limit. HTTP/1 retires the connection, and requests
already sent behind a limited pipeline response can return
`ErrOutcomeUnknown`. HTTP/2 cancels the affected stream.
The same option is available on the low-level HTTP/2 client, including
`DoFrames`. When a DATA frame crosses the limit, the body or writer receives
the allowed prefix. If frame retention is enabled, Frames keeps the preceding
complete frames. FramesReceived counts the crossing DATA frame.
For live responses, configure `StreamMaxResponseBodyBytes`.

For single stored HTTP/1 responses, set
`opts.HTTP1CaptureMismatchedBody = true` to read through EOF when the peer
declares `Connection: close` or uses HTTP/1.0 without keep-alive. With no
Transfer-Encoding, the client retains the received payload and original
wire bytes even if Content-Length disagrees or has conflicting values.
ReadTimeout, context cancellation, byte limits, and the maximum allowed
declared length still apply. A detected mismatch remains an error, alongside
any timeout or size limit reached. Persistent, pipelined and structured
streaming responses keep their normal framing rules.

For stored HTTP/2 responses, set `opts.HTTP2CaptureMismatchedBody = true`
to collect DATA through END_STREAM when Content-Length is invalid,
conflicting, or different from the payload size. The response retains
the received Content-Length values and trailers. The call returns a
protocol error matching `ErrIncomplete` even if all DATA was captured.
A short payload also matches `io.ErrUnexpectedEOF`. Byte limits, write
errors, cancellation, and read deadlines still stop capture. When a stop
occurs after a length error was detected, both causes are available.
The low-level HTTP/2 option is `CaptureMismatchedBody`.

Use `errors.Is(err, rawhttp.ErrResponseContentLength)` to inspect a stored
response's invalid or mismatched Content-Length. The error can also match
`ErrIncomplete` or wrap an independent timeout or byte-limit error.

For a large download, set `opts.BodyMemLimit = 1 << 20` to spill the body
to a temporary file after 1 MiB. After checking the request error, consume
the stored response incrementally. This example assumes an open `dst`
implementing `io.Writer` and a function returning an error.

```go
defer resp.Close()
reader, err := resp.Body.Reader()
if err != nil {
    return err
}
defer reader.Close()
_, err = io.Copy(dst, reader)
return err
```

Both Body and Raw may spill, so allow disk space for both representations.
`Sender.Do` takes the complete request as a byte slice. Keep the slice
unchanged until the call returns. For an ordinary HTTP/2 upload the sender
reads the body directly from that slice. HTTP/1 chunked input converted
to HTTP/2 additionally allocates the decoded body. The response memory
threshold does not limit upload size.

For HTTP/2 uploads, WriteTimeout also bounds a continuous wait for flow-control
credit. A DATA write that makes progress starts a new waiting period. A
stalled upload is canceled on its own stream. If final response headers
have already arrived, Sender returns the available response with ErrIncomplete.
A complete early response, such as 413, is returned with its response body.
An inbound `RST_STREAM` stops further upload frames on that stream, including
uploads waiting for send credit or a shared writer. Buffered response bytes
preceding the reset are delivered first. A complete response remains usable.
If both reading or storing the response and sending the HTTP/2 upload fail,
the returned error preserves both causes. Any partial response retains the
status and the bytes already accepted by the response destination.

For HTTP/1.1 and HTTP/2 TLS connections, an explicitly supplied
`TLSConfig.CipherSuites` takes precedence over `Options.CipherSuites`.
For TLS 1.2 and earlier, nil uses the Go defaults and an explicitly empty
slice permits no cipher suites. TLS 1.3 suite selection is managed by Go.

### Streaming uploads and downloads

Use `Sender.DoStream(req, opts)` with a standard `*http.Request` to upload
from a file, pipe, or another `io.Reader` and consume a live response.
This example takes `src io.Reader`, `dst io.Writer`, a URL, and a request
context with a deadline.

```go
req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, src)
if err != nil {
    return err
}
req.Header.Set("Content-Type", "application/octet-stream")
resp, err := sender.DoStream(req, rawhttp.Options{Protocol: "http/2"})
if err != nil {
    return err
}
defer resp.Body.Close()
_, err = io.Copy(dst, resp.Body)
return err
```

When a producer can wait indefinitely for its next bytes, supply an
`io.ReadCloser` whose `Close` releases a concurrent `Read`. An
`*io.PipeReader` has this behavior. Pass it directly as the request body.
Canceling the request or closing the sender closes the upload source even
while the producer is idle. If the source returns bytes after its request
context was canceled during Read, DoStream discards that chunk. The origin
may already have received bytes from previous reads. If cancellation is
observed when RoundTrip returns headers, DoStream closes that response and
returns the cancellation cause. If sender shutdown races the return of an active DoStream call, its error matches both context.Canceled and net.ErrClosed. Wrapping a blocking reader with `io.NopCloser`
leaves its pending read dependent on the producer.

For large uploads, set `req.Header.Set("Expect", "100-continue")` if
the server may reject the request based on its headers. DoStream waits
up to one second by default before starting the upload. Set
`opts.ExpectContinueTimeout` to change this interval.

If DoStream times out before returning response headers, it returns a nil response. An unclassified transport timeout receives the timeout category and preserves its cause for errors.As. A response header timeout leaves the caller’s context active until its own deadline or cancellation.

For a DoStream response body with a declared length, premature EOF returns an I/O error matching both ErrIncomplete and io.ErrUnexpectedEOF. A request deadline during a body read produces a timeout error and preserves the deadline cause. Process any bytes returned by Read before inspecting its error.

Repeated or concurrent closes of a live DoStream response body share one
cleanup result. For regular responses, Close cancels pending upload and
response read work before transport cleanup. Later reads return zero bytes
and an I/O error matching `net.ErrClosed`, including after a body-limit failure.

Buffered HTTP/1.1 and HTTP/2 responses and HTTP/1.1 pipelines accept repeated
or comma-separated Content-Length values when each is a valid decimal and
all describe the same length. The original HTTP/1.1 header bytes are
available in Raw. Conflicting or invalid values return a protocol error
before the framed response body is consumed. DoStream uses Go's HTTP
transport for response framing.

Stored HTTP/1.1 responses and pipelines require CRLF at chunk boundaries
and in the trailer section. A malformed delimiter returns a protocol error
as soon as its invalid byte is read. A truncated delimiter preserves
`io.ErrUnexpectedEOF`. The partial response retains payload, complete trailers
already parsed, and wire bytes through the error.
Chunk-size lines require hexadecimal digits and valid extension syntax.
Recognized syntax includes token and quoted values. Extension bytes stay
in Raw. A malformed size or extension returns a protocol error before
reading that chunk's payload.

If a streaming upload source reaches EOF before its positive request ContentLength,
DoStream reports an I/O error matching `errors.Is(err, io.ErrUnexpectedEOF)`
when the transport is reading that upload. If the source produces more bytes
than the declared positive length, the upload fails with the validation error
category. A peer may already have received a prefix of the request body.

A streaming upload source that returns zero bytes and no error 100 consecutive
times fails with an I/O error matching `io.ErrNoProgress`. A source read
failure retains its cause. An out-of-range byte count is a validation error.
If request setup or upload fails before a response is returned, DoStream
closes the upload source and retains its cleanup error alongside the
original failure. The source is closed once across transport and caller
cancellation. If DoStream returns a response, check the error from
`resp.Body.Close()` for upload source cleanup failures. These failures have
the `io` category and preserve the source error for `errors.Is`. Close the
body even when the response has no content or switches protocols.
`DoStream` serializes a structured request using Go's HTTP transport.
Use the HTTP/1 byte-oriented API above when header order, spacing or automatic
header insertion matter.

Set `req.ContentLength` when the exact size is known. An unknown size works
with both protocols. The request URL selects the endpoint. The rawhttp dialer
applies DNS, proxy and TLS options. An empty Protocol selects HTTP/1.1.
Explicit HTTP/2 uses ALPN over HTTPS and prior knowledge over HTTP. For
HTTPS streaming, set `EnableProtocolFallback` to let the server select
HTTP/1.1 during the TLS handshake. The default offer includes h2 and
http/1.1 in this case. A caller-supplied TLSConfig.NextProtos controls the
offer. The request body is sent once using the selected protocol. This
option affects protocol selection before the request starts. Each exchange
uses a dedicated connection. The request context controls its
lifetime, including reading the response. Sender.Close cancels active streams
and can be called from within the upload reader.
The HTTP transport closes the request body. A custom blocking request source
must allow Close to interrupt Read.

DoStream uses Go's HTTP serialization and returns a standard http.Response.
The caller reads resp.Body directly and closes it even on an early exit.
For a live response body, a pending network read interrupted by local
Close reports an I/O error matching `net.ErrClosed`. This includes the
read that probes for EOF at the configured byte limit.
It does not capture Raw or spool the response. ReadTimeout on this path
sets the response-header timeout. Set `StreamMaxResponseHeaderBytes` to
configure the Go transport’s header size limit for this exchange. Zero retains
the transport default. HTTP/1 counts response header bytes and HTTP/2 uses
a decoded header-list budget adjusted for per-field overhead. This option
applies to headers independently of the streamed body size. Set
`StreamBodyReadTimeout` to bound each live body Read, for example
`2 * time.Second`. The timer runs only while a nonempty read is in progress.
A stalled read terminates the exchange, preserves previously received headers
and bytes, and returns a timeout matching ErrIncomplete and
context.DeadlineExceeded. The caller’s context remains available. Nonpositive
values disable this option. A 101 upgrade hands control to the application.
Use a context deadline for a total upload and download time limit. Use Sender.Do for raw request bytes and stored responses.

Set `StreamMaxResponseBodyBytes` to bound the payload delivered by DoStream.
A positive limit applies to live HTTP/1.1 and HTTP/2 bodies. Nonpositive
values allow any size. At the limit, continue reading to observe completion
and trailers. If one further payload byte arrives, the exchange is canceled
and the Read error matches both `rawhttp.ErrStreamBodyLimit` and
`rawhttp.ErrIncomplete`. The extra byte is discarded. The transport may already have buffered more
wire data. A wait for that byte
or the end of the message is subject to the same read timeout. HTTP/1.1
protocol upgrades keep their bidirectional socket semantics.

When a live response body ends with `io.ErrUnexpectedEOF`, its Read error
matches both `rawhttp.ErrIncomplete` and `io.ErrUnexpectedEOF` via
`errors.Is`. Consume any bytes returned by the same Read before handling
the error. A clean end of the response still returns ordinary `io.EOF`.

For an HTTP/1.1 protocol upgrade, set the request's Connection and Upgrade
headers as required by the application protocol. After a successful 101,
the DoStream response body implements `io.ReadWriteCloser`. Read and
write the upgraded protocol's bytes through this same body, including
bytes the peer sent immediately after its response headers. Closing the
body, canceling the request context or closing the Sender closes the socket
and releases a pending read. For WebSocket messages use the WebSocket API
to handle framing.

A received WebSocket close frame is reported by ReadMessage with a
`*websocket.CloseError`. Inspect Code and Text with `errors.As` to record
the peer's status and UTF-8 reason. For HTTP/2, the error also retains any
failure while sending the close reply or waiting for END_STREAM, including
a closing deadline or unexpected bytes after the close frame. The receive
context also bounds the close reply and END_STREAM wait. The client
releases the dedicated connection before returning the peer close result
and retains any cleanup failure in that result.
The HTTP/2 session recognizes 1012
(service restart), 1013 (try again later) and 1014 (bad gateway). The
HTTP/1.1 session returned by DialWebSocket uses Gorilla WebSocket v1.5.3,
whose received-code table recognizes 1012 and 1013 and rejects 1014.

On an HTTP/2 WebSocket, WriteMessage validates text as UTF-8 and accepts
arbitrary bytes in binary messages. A close payload may be empty or contain
a two-byte status code followed by a UTF-8 reason. Use
`websocket.FormatCloseMessage(code, reason)` to build it. Invalid input
returns the library category `validation` before the frame is written.
The caller may correct the input and continue using an open session.

HTTP2WebSocket.WriteMessage accepts a complete message in a byte slice.
Keep that slice stable until the call returns. Client masking uses at most
32 KiB of scratch space per write and leaves the supplied bytes intact.
The frame header describes the entire message, including when several
writes carry its payload. Compression, when negotiated, also needs space
to encode the message.

For files and live binary sources, an HTTP/2 WebSocket can send a single
message whose size is unknown. The following call reads at most 32 KiB from
the source at a time and reuses that buffer for client masking. Other data
messages wait until it returns. Ping, pong
and close frames can be sent between fragments.

```go
sent, err := conn.WriteBinaryFrom(src) // src implements io.Reader
if err != nil {
    return fmt.Errorf("WebSocket upload after %d payload bytes: %w", sent, err)
}
```

EOF finishes the message, including an empty message. Streamed messages are
sent uncompressed even if per-message deflate was negotiated. The count
includes payloads of fully written frames. If the source fails after one or
more fragments, the session closes and the peer sees an unfinished message.
An error before the first fragment leaves the open session usable. The caller
owns the source and must interrupt its Read if it can block indefinitely.
If Read returns a byte count outside its supplied buffer, the error category
is validation. The error retains any underlying source failure. The invalid
read contributes zero bytes to the returned count. Other source errors have the
I/O category. After 100 consecutive empty reads with no error, the operation
returns an I/O error matching io.ErrNoProgress. If aborting a fragmented
message also fails to close the session, errors.Is can match both causes.
Uploads reuse a private 32 KiB buffer per active transfer and clear it before reuse.

For a buffered HTTP/2 WebSocket receive, call
`kind, payload, err := conn.ReadMessage()` or
`conn.ReadMessageContext(ctx)`. If reading fails after a message starts,
the call returns its type, the captured prefix and the error. Check
`err` before treating the bytes as a complete message. Cancellation
during a buffered read closes the session. A pre-canceled context leaves
the open session available for another read.

Use `kind, written, err := conn.ReadMessageTo(dst)` to stream one HTTP/2
WebSocket message into an `io.Writer`. The destination receives the decoded
payload in slices whose capacity is limited to the delivered bytes. The streaming
copy uses a reusable 32 KiB scratch buffer per active copy and clears it on
release. Payload is delivered as it becomes available, including when the peer fragments the
message or negotiates per-message deflate. SetReadLimit bounds encoded and
decoded message sizes. UTF-8 validation spans fragment boundaries. If a read delivers invalid text
and a stream failure together, the returned error exposes both causes.
For an HTTP/2 WebSocket, a stalled automatic pong uses the transport
WriteTimeout, or one second when unset. If that deadline expires, the
session closes. The receive result retains the accepted message prefix and
reports the deadline together with any write or cleanup error.

`written` counts bytes accepted by the destination, including a partial
write with an error. The destination can therefore contain a prefix when
a later read, UTF-8 check, size check or write fails. Use the result only
after checking err when the whole message must be valid. A failed transfer
ends further message reads on this session. The caller owns the destination
and must arrange to unblock its Write if it can stall indefinitely.

If the source returns payload and an error in one Read, and the destination
also fails while accepting that payload, ReadMessageTo retains both errors.
Use `errors.Is` or `errors.As` to inspect them independently. A writer
reporting a count outside the supplied slice contributes zero bytes for
that write and the error matches `io.ErrShortWrite`. Destination write errors have the library I/O category, including when the writer accepts the full slice and returns an error.

For an HTTP/2 WebSocket, concurrent or repeated `Close` calls share one
cleanup result. A cleanup failure has library category `io`. Use `errors.Is`
or `errors.As` to inspect the underlying causes. When local closure interrupts
a network body read or pipe write, the error matches `net.ErrClosed`.
Close also wakes data writers queued behind another message. Their errors
match `net.ErrClosed`, even if the active upload is still waiting inside
its source's `Read`. Sending a WebSocket Close frame also wakes queued
data writers. While the session remains open for the peer's reply, these
writes return `websocket.ErrCloseSent`. A concurrent control write also
returns that error once the close frame has been accepted by the request
pipe. The original close-frame write waits for HTTP/2 upload completion
and returns any transport error from that operation. If the session closes
before completion is available, that wait returns an error matching
`net.ErrClosed`. After a close frame is sent and the session shuts down,
later writes match both `net.ErrClosed` and `websocket.ErrCloseSent`.
The application owns cancellation of that active read
and of any application-supplied destination blocked in `Write`.

Use a per-write context to bound HTTP/2 WebSocket uploads when the peer
stops reading. Both message queueing and HTTP/2 flow-control waits count
toward the deadline.

```go
writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
defer cancel()
sent, err := conn.WriteBinaryFromContext(writeCtx, src)
```

For a byte slice use `conn.WriteMessageContext(writeCtx, kind, data)`.
An already canceled context leaves the session usable. Cancellation during
a pending write closes the dedicated session because the peer may already
have part of a message. A timeout matches `context.DeadlineExceeded`.
A caller-supplied cancellation cause is available via `errors.Is`.
The streaming count covers complete outbound fragments accepted by the
transport. If the source cancels the context during Read, the bytes
returned by that Read are discarded. A simultaneous non-EOF source error
remains accessible via errors.Is. Applications must still arrange cancellation of a source
blocked inside its own `Read`.

For an HTTP/1.1 WebSocket, call
`rawhttp.ReadWebSocketMessageToContext(ctx, conn, dst, limit)` to stream one
decoded message. A positive limit bounds accepted bytes. The copy loop asks
its decoded message reader for at most one byte beyond the remaining limit
to distinguish an exact fit from an oversized message. TLS and compression
can buffer data independently. A pre-canceled call
consumes nothing. Cancellation while reading closes the underlying connection
and returns the message type (if known), the accepted byte count and the
cancellation cause. Canceling the context after the call returns successfully
leaves the next message available. The caller owns interruption of a destination
blocked in its own `Write`. Both WebSocket receive helpers check cancellation
between payload chunks, including data already buffered by the transport. A
write in progress contributes the byte count returned by the destination.
If the destination cancels while accepting a message's final bytes, both
receive helpers return the accepted count and cancellation cause and close
the session. Cleanup errors remain accessible in the returned error.
When a concurrent local Close interrupts a network read, use
`errors.Is(err, net.ErrClosed)` and the returned count to identify the
interruption and the prefix already written.

The WebSocket receive helpers treat invalid text UTF-8 as a protocol error
matching `wsutil.ErrInvalidUTF8`. They retain the prefix accepted by the
destination and any simultaneous underlying error. Both protocols attempt
to send close code 1007, with at most one second for that write, then close
the session. An active context can end the attempt sooner.
See [RFC 6455, §8.1](https://www.rfc-editor.org/rfc/rfc6455.html#section-8.1).

For HTTP/2 WebSocket receives, detected framing violations such as reserved
opcodes, unexpected masks and invalid length bits return a protocol error
that retains the parser cause. The client attempts to send close code 1002
and closes the session. An invalid UTF-8 close reason uses code 1007.
Buffered and streamed receives both preserve the payload prefix.
See [RFC 6455, §7.4.1](https://www.rfc-editor.org/rfc/rfc6455.html#section-7.4.1).

To send one HTTP/1.1 WebSocket binary message incrementally, call
`sent, err := rawhttp.WriteWebSocketBinaryFrom(conn, src)` or pass a deadline
to `rawhttp.WriteWebSocketBinaryFromContext(ctx, conn, src)`. The source is
read in chunks of up to 32 KiB. EOF completes the message, including an
empty message. The returned count is the number of source bytes accepted by
the message writer, which can buffer bytes before transmitting them.
Negotiated compression follows the connection's write compression setting.
Use one data writer at a time, as with the underlying Gorilla connection.

A source failure before the message starts leaves the session usable.
Failure after the message starts closes the session and prevents a final
frame from completing an incomplete message. A pre-canceled context reads
no source bytes. Cancellation during the upload closes the session and
retains a simultaneous source error. The caller owns interruption of a
source blocked in `Read`. Both protocols validate reader counts and return
`io.ErrNoProgress` after 100 consecutive empty reads.

For streamed text, pass `websocket.TextMessage` to
`rawhttp.WriteWebSocketMessageFromContext(ctx, conn, kind, src)` on HTTP/1.1,
or to `conn.WriteMessageFromContext(ctx, kind, src)` on HTTP/2. Both APIs
also accept `websocket.BinaryMessage` and have variants without a context.
Text uploads validate UTF-8 across source reads and hold up to three trailing
bytes until their character is complete. Invalid bytes or a truncated final
character return a validation error matching `wsutil.ErrInvalidUTF8`.
Any error returned by the source with invalid bytes remains inspectable.
If a valid prefix has already started the message, the session closes and
the message stays unfinished.

To cancel an individual HTTP/2 WebSocket receive, pass a context to
`kind, written, err := conn.ReadMessageToContext(readCtx, dst)`. An already
canceled context consumes no message bytes on an open session. Canceling
during a read closes the dedicated session. The returned count includes bytes
already accepted by the destination. Inspect the cause with `errors.Is`.
The caller must arrange to unblock a destination waiting inside its own
`Write`. After a successful read, canceling its context leaves subsequent
messages available.

To bound a network read on a live HTTP/2 WebSocket session, call
`conn.SetReadDeadline(time.Now().Add(timeout))`. This absolute deadline
applies to the session's dedicated HTTP/2 connection, including its
background reader. It can expire while the application is idle. Extend it
before expiry or clear it with `conn.SetReadDeadline(time.Time{})`. A network
timeout is terminal. ReadMessageTo reports any payload bytes already accepted
by the destination. Check the error with `rawhttp.IsTimeoutError(err)`. An
application-supplied writer that blocks in Write needs its own cancellation.

X-Scheme is forwarded as an application header, including repeated values.
For an origin-form request Sender uses the transport scheme for HTTP/2
:scheme. Standalone Converter.TextToFrames defaults to HTTPS for that form.
Use an absolute HTTP target to select HTTP explicitly when converting
without a transport. Earlier converter versions consumed X-Scheme as a hint.

For an HTTP/1 or HTTP/2 Sender.Do exchange canceled during the response body, inspect the
returned response as well as the error. The error can match ErrIncomplete,
context.Canceled or context.DeadlineExceeded, and a caller-supplied
cancellation cause together. If the caller cancels HTTP/2 before any response
headers arrive, Do returns a nil response and the cancellation error.
In the HTTP/1 pipeline, ErrOutcomeUnknown also
indicates a request that may have reached the peer. When a pipeline response completes during caller cancellation, the result includes the complete response and the cancellation cause. ErrOutcomeUnknown is unset for that response. An expired queued
request that never started writing retains its context cause.

For stored HTTP/1 responses, set `opts.HTTP1MaxResponseHeaderBytes` before
calling `Sender.Do` or creating a pipeline. For example, `128 << 10`
allows 128 KiB per status line and per header block. Each informational,
final, or trailer block has its own budget, including CRLF delimiters
and the closing blank line. Zero and negative values select the default
64 KiB. After a limit violation, the partial response retains the raw
prefix up to the limit. DoStream has its own StreamMaxResponseHeaderBytes
option.

If an HTTP/1 response finishes during cancellation, or the HTTP/2 response writer cancels while accepting the final DATA frame with END_STREAM, Sender.Do can return the complete response together with the caller’s cancellation error. Its Incomplete flag describes the received framing.

For stored HTTP/1 responses, a forbidden control byte in a header or trailer value produces a protocol error. The partial response includes previously parsed fields and the consumed raw bytes through the offending line. This also applies to continuation lines.

For chunked responses, `opts.HTTP1MaxChunkLineBytes` limits each chunk-size
line, including extensions and its line ending. Zero and negative values use
64 KiB. Sender.Do and PipelineClient retain the received prefix in Raw and
return a protocol error as soon as an unterminated line exhausts the limit,
even when the peer keeps the connection open. A line ending exactly at the
limit is accepted.

For a fixed-length HTTP/1 response body, `opts.HTTP1MaxContentLength`
sets the largest accepted Content-Length in bytes in Sender.Do and
PipelineClient. Zero and negative values use 1 TiB. A declaration above
the limit returns a partial response with a protocol error before body
delivery. Raising the limit permits streaming larger declared bodies.
Storage uses the received bytes and the separate BodyMemLimit threshold.
Chunked and close-delimited bodies have no fixed length to check with
this option.

If an HTTP/1 peer closes during the status line, the partial response's
`StatusLine` contains the received fragment, including a trailing CR if
the LF never arrived. `StatusCode` stays zero. Completed informational
responses remain available in `Informational`. Check the request error
before treating a status line as complete.

When a peer resets an HTTP/2 stream after response headers, the low-level
HTTP/2 client returns the partial response and a wrapped HTTP/2 StreamError.
With frame retention enabled, the final RST_STREAM record exposes the
four-byte error code in network byte order through `Frame.Payload()`.
The received frame count includes the reset even with DiscardResponseFrames.

HTTP/2 calls ResponseBodyWriter only for DATA frames with payload bytes.
Empty DATA frames, including a padded final frame, still count toward the
frame statistics. END_STREAM still triggers the response length check.

For HTTP/1, cancellation from a body writer stops the next payload write
even if the HTTP reader has already buffered another chunk. This applies to
`Sender.Do` and the pipeline. Closing the pipeline from its writer also
stops later payload writes. The partial response retains the delivered
prefix, and its raw capture can include framing already consumed.

For HTTP/1 and HTTP/2, the slice passed to a response body writer has
capacity equal to its payload length. In-memory `Buffer.Bytes()` shares
the stored bytes and also limits capacity to the current length. Treat the
shared bytes as read-only. Appending to that view allocates separate storage.
A reader opened before subsequent appends exposes its original range even
when copied directly into an application writer.

When a ResponseBodyWriter returns a negative count or a count larger than
the supplied slice, the HTTP/1 and HTTP/2 clients report an I/O error
matching `io.ErrShortWrite`. If the writer also returns an error, that cause
is available through `errors.Is` too. In this case `resp.BodyBytes` measures
the bytes retained by the library before the writer failed.

If an HTTP/2 peer ends a response stream before the declared Content-Length,
`Sender.Do` returns the partial response and an error matching both
`rawhttp.ErrIncomplete` and `io.ErrUnexpectedEOF`. Inspect the received
body and headers on that response and close it as usual.

For DoStream, check errors at both points where an exchange can be canceled:
the call itself while waiting for headers and the subsequent Body.Read.
When canceled with context.WithCancelCause, either error matches both
context.Canceled and the supplied cause. If a body read fails during transfer,
it also matches `rawhttp.ErrIncomplete` and retains the underlying read
error. Bytes already returned to the reader remain available. Closing the
sender during an active transfer also exposes `net.ErrClosed`. A read
after the application explicitly closes the body does not by itself signal
an incomplete network transfer. A clean io.EOF at the end of a
complete message remains a normal end of stream.

### Reading repeated response headers

Use `resp.HeaderValues("Set-Cookie")` on the response from `Sender.Do`.
Each element is one complete field value in received order.
Use `resp.Informational[i].HeaderValues("Link")` for one informational
response and `resp.TrailerValues("X-End")` for trailers. All three
lookups ignore field-name casing, return nil for an absent field, and
return slices backed by the response's storage.
For parsed final cookies, use `resp.Cookies()`. It returns `[]*http.Cookie`
using the same parsing rules and cookie-count limits as Go's
`http.Response.Cookies()`. Keep the original header values if you need
unparseable lines. Reading cookies does not add them to later requests. For example,
a cookie with an Expires date and a second cookie with the same name and a
different Path remain separate. Field lookup works with either HTTP/1.1 or
HTTP/2 casing. For decoded HTTP/2 frames use
`frame.HeaderValues("Set-Cookie")` to obtain an independent slice of values,
or `frame.Fields` to inspect all field names, ordering and sensitive flags. For an
HPACK block use `Converter.DecodeHeaderFields`. The older single-value map
views (`HeadersFrame.Headers` and `Converter.DecodeHeaders`) expose the
last occurrence of each field name.

`Converter.FramesToText` reads both pseudo-fields and regular fields from
`HeadersFrame.Fields` when that slice is populated. Include the pseudo-fields
when constructing an ordered frame. Frames constructed with only
`HeadersFrame.Headers` are also accepted.

The reconstructed HTTP/2 response text preserves the relative order of
received regular fields within each header block, including interleaved
duplicates. The formatter reads current values from the response maps.
Values added after reception appear after the recorded positions.

With `Sender.DoStream`, read final response fields with
`resp.Header.Values("Set-Cookie")` or call `resp.Cookies()` before
reading the body. To see repeated fields in a 103 Early Hints response,
attach an `httptrace.ClientTrace` with `Got1xxResponse` to the request
context and use `header.Values("Link")` in the callback. After reading
the body to EOF, use `resp.Trailer.Values(name)` to read all trailer
values in order. These APIs work for HTTP/1.1 and HTTP/2. A positive
`MaxInformationalResponses` limits interim blocks before the final
response. The first excess block returns a protocol error before it
reaches the callback. A zero value uses a 32-block cap when the caller
installs a callback, or Go's cumulative header-byte budget otherwise.
Errors returned by the callback remain accessible through `errors.Is`.

Both WebSocket dial methods return a standard HTTP opening response.
Read each original cookie field with `resp.Header.Values("Set-Cookie")`
or use `resp.Cookies()` for parsed cookies. Check that resp is non-nil
before reading it on a refused handshake. Cookies sharing a name can
have different paths.

For a stored HTTPS response, TLSChainVerified records certificate chain verification for the origin
handshake. It includes the transport’s DNS verification when SNI is disabled.
Pooled connections retain the original handshake result. This also applies
to resumed TLS sessions. Applications performing certificate
checks exclusively inside custom callbacks must record their own decision.

Read `resp.TLSALPN` for the exact protocol selected in the origin TLS
handshake. An empty value on an HTTPS response means that no ALPN protocol
was selected. The HTTP response version remains available in `HTTPVersion`.

For `DoStream` over HTTPS, inspect `resp.TLS` on the standard HTTP
response. `NegotiatedProtocol`, `Version`, and `CipherSuite` describe
the handshake. With ordinary CA verification, `VerifiedChains` contains
the validated chains. Supply a shared `tls.Config.ClientSessionCache`
to allow session resumption across streaming exchanges, and check
`resp.TLS.DidResume` for the outcome of each handshake.

Both WebSocket dial methods expose the origin TLS connection state through
`resp.TLS` on a WSS opening response, including an HTTP refusal. Check that
`resp` is non-nil first. A cleartext WS opening response has a nil TLS field.

Both WebSocket dial methods convert internationalized URL hostnames to
their ASCII IDNA form. That form is used for the default TLS identity,
HTTP/1.1 Host or HTTP/2 `:authority`. Escaped paths, query values and a final
empty query marker retain their original encoded form.

By default, an HTTP/1 WebSocket refusal saves up to 1024 payload bytes.
The preview returns the captured bytes followed by any framing error detected
during capture. The error has the `io` category and matches `ErrIncomplete`.
A short body relative to Content-Length also matches `io.ErrUnexpectedEOF`.
For unknown lengths a full 1024-byte preview may still be truncated.
HTTP/2 non-2xx extended CONNECT responses have a live body which the caller
can stream and close.

For either WebSocket dial method, a positive Transport.ReadTimeout starts
after the transport connects and bounds the remaining opening handshake.
On HTTP/1 it also covers reading the refusal preview. Expiry matches
context.DeadlineExceeded. After a successful dial the caller can set
session read deadlines separately.

For a refused HTTP/2 WebSocket CONNECT, a positive Transport.ReadTimeout
also bounds each read from the live response body. A stalled read returns
an error with category `timeout` matching ErrIncomplete and a timeout detectable through net.Error.
Keep bytes already delivered and close the response body after use.

If a peer resets a refused HTTP/2 WebSocket stream while its response
body is being read, the body read error matches ErrIncomplete. Use
errors.As to inspect the underlying HTTP/2 StreamError and its reset code.

Set `WebSocketOptions.StreamRefusalBody = true` to stream an HTTP/1
refusal (for example, 401 or 403) from the original connection. The dial
returns the handshake error and response as soon as the refusal headers
are available. Read or copy `resp.Body` and close it even if you only need
the headers. Content-Length and chunked refusals can exceed 1024 bytes.
Transport.ReadTimeout bounds each read.
Closing a live refusal body over either protocol interrupts a pending read.
That read retains any returned bytes and reports local closure through
`errors.Is(err, net.ErrClosed)` and category `io`. Later reads return
the same closure category with zero bytes.

In both refusal-body modes, HTTP/1 WebSocket opening reads past interim
responses such as 103 until the upgrade or refusal arrives. Attach a
`httptrace.ClientTrace.Got1xxResponse` callback to inspect the interim
fields or abort the handshake by returning an error. MaxInformationalResponses
(default 32) bounds the number of interim blocks. Each interim response,
upgrade, or refusal has its own Transport.HTTP1MaxResponseHeaderBytes
budget (default 64 KiB), from the start of its status line through the
terminating blank line. If the budget is exhausted before that blank line,
the dial returns a protocol error immediately, even if the peer stays open.
Subsequent message or body bytes are excluded.

For a complete opening header block that fails HTTP parsing, DialWebSocket
returns a nil response and a protocol error wrapping the parser error. This
applies to informational responses, upgrades and refusals in both body modes.

If the HTTP/1 WebSocket peer closes after sending part of the opening
response, or after an informational response with no final response,
DialWebSocket returns a nil response and an I/O error matching both
ErrIncomplete and io.ErrUnexpectedEOF. A peer that closes before sending
any response bytes leaves ErrIncomplete unset. If the opening read is
interrupted after response bytes arrive, the error also matches ErrIncomplete.
A read timeout has the timeout category. Caller cancellation preserves
context.Canceled and the custom cause from context.WithCancelCause.

For HTTP/2 WebSocket handshakes, `Transport.HTTP2Settings.MaxHeaderListSize` controls the advertised and enforced decoded response header list limit. It counts each field name and value plus 32 bytes per field, including pseudo-headers. A zero value uses the transport default of 10 MiB. The maximum uint32 value omits the setting on the wire and leaves the framing library’s local 16 MiB decoding limit in effect.

For HTTP/2 extended CONNECT, a positive Transport.MaxInformationalResponses sets the maximum number of 1xx blocks before the final response. The first excess block returns a protocol error before reaching Got1xxResponse. With a zero setting, a registered Got1xxResponse callback receives at most 32 blocks. Without that callback, the transport uses its cumulative 1xx header byte budget. Errors returned by the callback are accessible through errors.Is.

For HTTP/2 WebSocket sessions, the returned response request exposes the opening context values. Discarding that response allows unrelated values to be collected while the session remains open. The transport retains registered HTTP trace callbacks for stream events, including completion of the CONNECT request body.

## Streaming form uploads

Pass an `io.PipeReader` as the request body for a multipart upload of unknown
length. The standard multipart writer produces the part headers, delimiters
and final boundary. Copying the file to the part writer bounds client memory
and lets transport backpressure reach the producer. This example takes a regular
file and a response destination. The caller retains ownership of both.

```go
pr, pw := io.Pipe()
form := multipart.NewWriter(pw)
req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, pr)
if err != nil {
    pr.Close()
    pw.Close()
    return err
}
req.Header.Set("Content-Type", form.FormDataContentType())
producerDone := make(chan error, 1)
go func() {
    err := form.WriteField("label", "résumé")
    if err == nil {
        var part io.Writer
        part, err = form.CreateFormFile("upload", "document.bin")
        if err == nil {
            _, err = io.Copy(part, file)
        }
    }
    if err == nil {
        err = form.Close()
    }
    pw.CloseWithError(err)
    producerDone <- err
}()
resp, sendErr := sender.DoStream(req, opts)
if sendErr != nil {
    pr.Close()
    return errors.Join(sendErr, <-producerDone)
}
_, readErr := io.Copy(dst, resp.Body)
closeErr := resp.Body.Close()
pr.Close()
uploadErr := <-producerDone
if resp.StatusCode >= 400 {
    return errors.Join(fmt.Errorf("upload rejected: %s", resp.Status), readErr, closeErr, uploadErr)
}
return errors.Join(readErr, closeErr, uploadErr)
```

If a server requires Content-Length, build the multipart headers and closing
boundary in memory and read the file directly from disk between them.
For example, given an open regular file whose contents are stable during
the request, this prepares a body without a producer goroutine:

```go
info, err := file.Stat()
if err != nil {
    return err
}
var metadata bytes.Buffer
form := multipart.NewWriter(&metadata)
if _, err := form.CreateFormFile("upload", info.Name()); err != nil {
    return err
}
split := metadata.Len()
if err := form.Close(); err != nil {
    return err
}
if info.Size() > math.MaxInt64-int64(metadata.Len()) {
    return fmt.Errorf("multipart length exceeds int64")
}
body := io.MultiReader(bytes.NewReader(metadata.Bytes()[:split]),
    io.NewSectionReader(file, 0, info.Size()), bytes.NewReader(metadata.Bytes()[split:]))
upload := struct {
    io.Reader
    io.Closer
}{body, file}
req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, upload)
if err != nil {
    return err
}
req.ContentLength = int64(metadata.Len()) + info.Size()
req.Header.Set("Content-Type", form.FormDataContentType())
```

The caller owns the file until handing the request to
`sender.DoStream(req, opts)`. Close it on any setup error. Once handed over,
the transport closes the file through the request body, including when the
server responds early. The declared length includes both delimiters and part headers.
Fields written before CreateFormFile precede the file. Fields added after
recording the split follow its bytes.

For URL-encoded forms use `url.Values.Add` for repeated fields, pass
`strings.NewReader(values.Encode())` and set the content type to
`application/x-www-form-urlencoded`. The CLI's `-F` builds a buffered
multipart request before dialing. Its JSON and XML failure categories are
`validation` for an invalid field specification and `io` for a local file
open or read error.

For a streaming upload, use `pw.CloseWithError(err)` if the multipart
producer fails. When the transport encounters this error while sending the
request body, `errors.Is` matches the producer's cause and `GetErrorType`
returns `io`. The peer can already have received part of the file. An early
server response can also arrive while the producer is still active. Wait for
the producer to finish before releasing its source file. This applies to both
HTTP/1.1 and HTTP/2.

## Inspecting a mismatched HTTP/1 response length

A parsed response with a valid Content-Length ends at that many bytes.
A peer that closes sooner yields the received prefix and an incomplete
response error. On a persistent connection subsequent bytes may belong
to another response. For full capture, `DoRaw` opens a dedicated HTTP/1
connection and exposes the response headers and all subsequent bytes until
EOF. A read deadline or context cancellation bounds the wait for a peer
that keeps its connection open. Stream to a writer with an application
byte limit when recording untrusted input.

## CLI redirect handling

With CLI redirect following enabled, both ordinary requests and download probes
require a single Location field before contacting the next origin. Multiple
fields return a protocol error. A comma within one Location value is part of
the URL. The ordinary transaction report retains the redirect status, headers
and body when the destination is ambiguous. If the hop limit is reached or
the next target cannot be prepared, the ordinary transaction report records
the last fetched URL, completed hop count and response alongside the error.

## CLI download integrity

If the initial range probe returns 200 with any Content-Range field, the CLI
requests the complete file separately. If that response also carries a
Content-Range field, the download fails and preserves the destination.
A segmented download requires one strong ETag on the probe and the same
single ETag on each segment.

A full GET returning 204 or 205 leaves the existing file in place. The CLI also
rejects 226 because the downloader does not reconstruct the representation from
instance manipulations. A successful 200 with an empty body saves a zero-byte file.
