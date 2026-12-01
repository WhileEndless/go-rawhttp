package http2

import (
	stderrors "errors"
	"fmt"
	"io"

	"github.com/WhileEndless/go-rawhttp/internal/connstate"
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http2"
)

// Sentinel errors describing connection-level conditions that make an HTTP/2
// connection unusable. They are wrapped into the errors returned from a request
// so the request-level retry logic (rawhttp.Do) can recover transparently on a
// fresh connection.
var (
	// errConnClosed indicates the connection was closed (EOF / reset) before the
	// in-flight stream completed.
	errConnClosed = stderrors.New("http2: connection closed before response complete")

	// errGoAway indicates the server sent a GOAWAY frame, retiring the connection.
	errGoAway = stderrors.New("http2: server sent GOAWAY")

	// errStreamIDExhausted indicates the connection ran out of client stream IDs
	// (2^31-1) and must be replaced with a new connection.
	errStreamIDExhausted = stderrors.New("http2: stream ID exhausted")
)

func peerResetError(streamID uint32, code http2.ErrCode, previous error) error {
	var cause error = http2.StreamError{StreamID: streamID, Code: code}
	if previous != nil {
		cause = stderrors.Join(cause, previous)
	}
	return rawerrors.NewProtocolError("stream reset", cause)
}

type staleConnError struct {
	op    string
	cause error
}

func (e *staleConnError) Error() string {
	if e.cause == nil {
		return fmt.Sprintf("http2 stale connection: %s", e.op)
	}
	return fmt.Sprintf("http2 stale connection: %s: %v", e.op, e.cause)
}

func (e *staleConnError) Unwrap() error { return e.cause }

func wrapStaleHTTP2Error(op string, cause error) error {
	return &staleConnError{op: op, cause: cause}
}

// IsStaleConnError reports whether a known shutdown signal or socket failure
// makes an HTTP/2 connection unusable.
func IsStaleConnError(err error) bool {
	if err == nil || rawerrors.IsProxyError(err) {
		return false
	}

	// Peer protocol errors take precedence over EOF and stale-looking debug text.
	var reset http2.StreamError
	var connErr http2.ConnectionError
	if stderrors.As(err, &reset) || stderrors.As(err, &connErr) {
		return false
	}

	var goAway http2.GoAwayError
	if stderrors.As(err, &goAway) {
		return goAway.ErrCode == http2.ErrCodeNo
	}

	var stale *staleConnError
	return stderrors.As(err, &stale) ||
		stderrors.Is(err, errConnClosed) ||
		stderrors.Is(err, errGoAway) ||
		stderrors.Is(err, errStreamIDExhausted) ||
		stderrors.Is(err, io.EOF) ||
		stderrors.Is(err, io.ErrUnexpectedEOF) ||
		connstate.IsClosed(err)
}
