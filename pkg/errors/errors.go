// Package errors provides structured error types for the rawhttp library.
package errors

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// ErrorType represents the category of error that occurred.
type ErrorType string

const (
	// ErrorTypeDNS represents DNS resolution errors
	ErrorTypeDNS ErrorType = "dns"
	// ErrorTypeConnection represents TCP connection errors
	ErrorTypeConnection ErrorType = "connection"
	// ErrorTypeTLS represents TLS handshake errors
	ErrorTypeTLS ErrorType = "tls"
	// ErrorTypeTimeout represents timeout errors
	ErrorTypeTimeout ErrorType = "timeout"
	// ErrorTypeProtocol represents HTTP protocol errors
	ErrorTypeProtocol ErrorType = "protocol"
	// ErrorTypeIO represents I/O errors
	ErrorTypeIO ErrorType = "io"
	// ErrorTypeValidation represents validation errors
	ErrorTypeValidation ErrorType = "validation"
	// ErrorTypeProxy represents proxy-specific errors (v2.0.0+)
	ErrorTypeProxy ErrorType = "proxy"
)

// Error represents a structured error with context information.
// This provides detailed transport-layer error classification for debugging and error handling.
type Error struct {
	Type      ErrorType `json:"type"`            // Error category (dns, tcp, tls, etc.)
	Op        string    `json:"op"`              // Operation that failed (dial, handshake, read, write, etc.)
	Message   string    `json:"message"`         // Human-readable error message
	Cause     error     `json:"cause,omitempty"` // Underlying error
	Host      string    `json:"host,omitempty"`  // Target host
	Port      int       `json:"port,omitempty"`  // Target port
	Addr      string    `json:"addr,omitempty"`  // Full address (host:port)
	Timestamp time.Time `json:"timestamp"`       // When the error occurred
}

// TransportError is an alias for Error, provided for API compatibility
// with transport error naming conventions.
type TransportError = Error

// Error implements the error interface.
// Format: [type] op addr: message: cause
func (e *Error) Error() string {
	var parts []string

	// Add type
	parts = append(parts, fmt.Sprintf("[%s]", e.Type))

	// Add operation if present
	if e.Op != "" {
		parts = append(parts, e.Op)
	}

	// Add address if present
	if e.Addr != "" {
		parts = append(parts, e.Addr)
	} else if e.Host != "" {
		if e.Port > 0 {
			parts = append(parts, net.JoinHostPort(e.Host, strconv.Itoa(e.Port)))
		} else {
			parts = append(parts, e.Host)
		}
	}

	// Build error string
	errStr := strings.Join(parts, " ")
	if e.Message != "" {
		errStr += ": " + e.Message
	}
	if e.Cause != nil {
		errStr += ": " + e.Cause.Error()
	}

	return errStr
}

// Unwrap returns the underlying error.
func (e *Error) Unwrap() error {
	return e.Cause
}

// Is checks if the error matches the target type.
func (e *Error) Is(target error) bool {
	if t, ok := target.(*Error); ok {
		return e.Type == t.Type
	}
	return false
}

// NewDNSError creates a DNS resolution error.
func NewDNSError(host string, cause error) *Error {
	return &Error{
		Type:      ErrorTypeDNS,
		Op:        "lookup",
		Message:   fmt.Sprintf("DNS lookup failed for host %s", host),
		Cause:     cause,
		Host:      host,
		Addr:      host,
		Timestamp: time.Now(),
	}
}

// NewConnectionError creates a connection error.
func NewConnectionError(host string, port int, cause error) *Error {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	return &Error{
		Type:      ErrorTypeConnection,
		Op:        "dial",
		Message:   fmt.Sprintf("failed to connect to %s", addr),
		Cause:     cause,
		Host:      host,
		Port:      port,
		Addr:      addr,
		Timestamp: time.Now(),
	}
}

// NewTLSError creates a TLS handshake error.
func NewTLSError(host string, port int, cause error) *Error {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	return &Error{
		Type:      ErrorTypeTLS,
		Op:        "handshake",
		Message:   fmt.Sprintf("TLS handshake failed for %s", addr),
		Cause:     cause,
		Host:      host,
		Port:      port,
		Addr:      addr,
		Timestamp: time.Now(),
	}
}

// NewTimeoutError creates a timeout error.
func NewTimeoutError(operation string, timeout time.Duration) *Error {
	return &Error{
		Type:      ErrorTypeTimeout,
		Op:        operation,
		Message:   fmt.Sprintf("operation timed out after %v", timeout),
		Timestamp: time.Now(),
	}
}

// ErrHTTP2NotNegotiated means a completed TLS handshake did not select h2.
var ErrHTTP2NotNegotiated = errors.New("server does not support HTTP/2")

// HTTP2NegotiationError records the ALPN result of a successful handshake.
type HTTP2NegotiationError struct {
	Selected string
}

func (e *HTTP2NegotiationError) Error() string { return ErrHTTP2NotNegotiated.Error() }
func (e *HTTP2NegotiationError) Unwrap() error { return ErrHTTP2NotNegotiated }

func NewHTTP2NegotiationError(selected string) *Error {
	return &Error{
		Type:      ErrorTypeProtocol,
		Op:        "alpn",
		Message:   fmt.Sprintf("expected h2, ALPN selected %q", selected),
		Cause:     &HTTP2NegotiationError{Selected: selected},
		Timestamp: time.Now(),
	}
}

// NewProtocolError creates a protocol error.
func NewProtocolError(message string, cause error) *Error {
	return &Error{
		Type:      ErrorTypeProtocol,
		Op:        "parse",
		Message:   message,
		Cause:     cause,
		Timestamp: time.Now(),
	}
}

// NewIOError creates an I/O error.
func NewIOError(operation string, cause error) *Error {
	// Extract operation type (read/write) from message
	op := operation
	if strings.Contains(strings.ToLower(operation), "read") {
		op = "read"
	} else if strings.Contains(strings.ToLower(operation), "writ") {
		op = "write"
	}

	return &Error{
		Type:      ErrorTypeIO,
		Op:        op,
		Message:   fmt.Sprintf("I/O error during %s", operation),
		Cause:     cause,
		Timestamp: time.Now(),
	}
}

// NewValidationError creates a validation error.
func NewValidationError(message string) *Error {
	return &Error{
		Type:      ErrorTypeValidation,
		Op:        "validate",
		Message:   message,
		Timestamp: time.Now(),
	}
}

// IsTimeoutError checks if an error is a timeout error.
func IsTimeoutError(err error) bool {
	if errors.Is(err, &Error{Type: ErrorTypeTimeout}) {
		return true
	}
	// Also check for net timeout errors
	return errors.Is(err, context.DeadlineExceeded) || anyNetworkError(err, net.Error.Timeout)
}

// anyNetworkError checks every branch, including causes behind another net.Error.
func anyNetworkError(err error, matches func(net.Error) bool) bool {
	for err != nil {
		if e, ok := err.(net.Error); ok && matches(e) {
			return true
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, cause := range joined.Unwrap() {
				if anyNetworkError(cause, matches) {
					return true
				}
			}
			return false
		}
		err = errors.Unwrap(err)
	}
	return false
}

// IsTemporaryError reports whether any network cause reports Temporary.
func IsTemporaryError(err error) bool { return anyNetworkError(err, net.Error.Temporary) }

func (e *Error) errorType() ErrorType {
	if e == nil {
		return ""
	}
	return e.Type
}
func (e *ProxyError) errorType() ErrorType { return ErrorTypeProxy }

// GetErrorType returns the first library category in standard error-tree order.
func GetErrorType(err error) ErrorType {
	var classified interface{ errorType() ErrorType }
	if errors.As(err, &classified) {
		return classified.errorType()
	}
	return ""
}

// WithContextCause preserves an operation failure together with the cancellation
// sentinel and any distinct cause supplied by the caller.
func WithContextCause(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	cause := context.Cause(ctx)
	if !errors.Is(err, cause) {
		err = errors.Join(err, cause)
	}
	if stopped := ctx.Err(); !errors.Is(err, stopped) {
		err = errors.Join(err, stopped)
	}
	return err
}

// IsContextCanceled checks if an error is due to context cancellation.
func IsContextCanceled(err error) bool {
	return errors.Is(err, context.Canceled)
}

// IsContextTimeout checks if an error is due to context deadline exceeded.
func IsContextTimeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded)
}

// ProxyError represents a proxy-specific error with detailed context.
// Introduced in v2.0.0 to provide better error reporting for proxy failures.
//
// ProxyError includes information about:
//   - The proxy type (http, https, socks4, socks5)
//   - The proxy server address
//   - The operation that failed (connect, auth, handshake, tunnel)
//   - The underlying error cause
//
// Example usage:
//
//	if err != nil {
//	    var proxyErr *ProxyError
//	    if errors.As(err, &proxyErr) {
//	        fmt.Printf("Proxy %s at %s failed during %s: %v\n",
//	            proxyErr.ProxyType, proxyErr.ProxyAddr,
//	            proxyErr.Operation, proxyErr.Err)
//	    }
//	}
type ProxyError struct {
	ProxyType string // Proxy protocol: "http", "https", "socks4", "socks5"
	ProxyAddr string // Proxy server address: "proxy.com:8080"
	Operation string // Failed operation: "connect", "auth", "handshake", "tunnel"
	Err       error  // Underlying error
	Timestamp time.Time
}

// Error implements the error interface for ProxyError.
// Format: proxy error (type addr) during operation: cause
func (e *ProxyError) Error() string {
	return fmt.Sprintf("proxy error (%s %s) during %s: %v",
		e.ProxyType, e.ProxyAddr, e.Operation, e.Err)
}

// Unwrap returns the underlying error for error chain compatibility.
func (e *ProxyError) Unwrap() error {
	return e.Err
}

// ProxyConnectStatusError describes an HTTP proxy refusal to open a tunnel.
type ProxyConnectStatusError struct {
	StatusCode int
	Status     string
}

func (e *ProxyConnectStatusError) Error() string {
	return fmt.Sprintf("proxy CONNECT failed: %s", e.Status)
}

// NewProxyError creates a new ProxyError with the specified details.
//
// Parameters:
//   - proxyType: The proxy protocol type ("http", "https", "socks4", "socks5")
//   - proxyAddr: The proxy server address ("proxy.com:8080")
//   - operation: The operation that failed ("connect", "auth", "handshake", "tunnel")
//   - err: The underlying error that caused the failure
//
// Example:
//
//	err := NewProxyError("socks5", "proxy.com:1080", "auth",
//	    fmt.Errorf("authentication failed"))
func NewProxyError(proxyType, proxyAddr, operation string, err error) *ProxyError {
	return &ProxyError{
		ProxyType: proxyType,
		ProxyAddr: proxyAddr,
		Operation: operation,
		Err:       err,
		Timestamp: time.Now(),
	}
}

// IsProxyError checks if an error is a ProxyError or wraps one.
func IsProxyError(err error) bool {
	var proxyErr *ProxyError
	return errors.As(err, &proxyErr)
}
