package client

import (
	"errors"
	"net/http/httptrace"
	"net/textproto"
	"sync/atomic"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

type informationalTraceFailure struct {
	cause atomic.Pointer[error]
}

// Keep the transport's cumulative byte budget when the caller has neither
// configured a count nor registered an informational response hook.
func limitInformationalTrace(trace *httptrace.ClientTrace, remaining uint32, message string) *informationalTraceFailure {
	gotHint := trace.Got1xxResponse
	if remaining == 0 {
		if gotHint == nil {
			return nil
		}
		remaining = 32
	}
	failure := new(informationalTraceFailure)
	trace.Got1xxResponse = func(code int, headers textproto.MIMEHeader) error {
		var err error
		if remaining == 0 {
			err = rawerrors.NewProtocolError(message, nil)
		} else {
			remaining--
			if gotHint != nil {
				err = gotHint(code, headers)
			}
		}
		if err != nil {
			failure.cause.Store(&err)
		}
		return err
	}
	return failure
}

// Some HTTP/2 transports report the hook error inside a stream error
// without exposing it through errors.Is or errors.As.
func (f *informationalTraceFailure) withCause(err error) error {
	if f != nil && err != nil {
		if cause := f.cause.Load(); cause != nil && !errors.Is(err, *cause) {
			return errors.Join(*cause, err)
		}
	}
	return err
}
