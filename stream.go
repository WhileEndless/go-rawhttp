package rawhttp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"

	"github.com/WhileEndless/go-rawhttp/internal/streamrequest"
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

// DoStream sends req.Body incrementally and returns a live response body.
// req.URL selects the endpoint. Protocol "" or "http/1.1" uses HTTP/1.1,
// "http/2" uses h2 over TLS or prior knowledge over cleartext.
// The request context controls the whole exchange. A custom request body must
// allow Close to unblock a concurrent Read. Close the returned response body
// and check its error for upload source and response cleanup failures.
func (s *Sender) DoStream(req *http.Request, opts Options) (*http.Response, error) {
	// Active requests are validated by the client. Reject locally before
	// linking contexts when the sender is closed or there is no request.
	if req == nil || s.lifetime.Err() != nil {
		if err := streamrequest.Validate(req, opts.Protocol); err != nil {
			return nil, streamrequest.Reject(req, err)
		}
		return nil, streamrequest.Reject(req, net.ErrClosed)
	}
	ctx, release := s.requestContext(req.Context())
	resp, err := s.client.DoStream(req.WithContext(ctx), opts)
	// A response can race the asynchronous shutdown callback, including
	// when the upload reader closes this sender inside RoundTrip.
	if s.lifetime.Err() != nil {
		release()
		if resp != nil {
			err = errors.Join(err, resp.Body.Close())
		}
		return nil, rawerrors.WithContextCause(ctx, errors.Join(net.ErrClosed, err))
	}
	if err != nil {
		release()
		return nil, err
	}
	if upgraded, ok := resp.Body.(io.ReadWriteCloser); ok && resp.StatusCode == http.StatusSwitchingProtocols {
		// net/http hands ownership of the socket to the caller after a 101.
		closeSocket := sync.OnceValue(upgraded.Close)
		stopClose := context.AfterFunc(ctx, func() { closeSocket() })
		resp.Body = &upgradedStream{ReadWriteCloser: upgraded, close: func() error {
			stopClose()
			defer release()
			return closeSocket()
		}}
	} else {
		resp.Body = &ownedStream{resp.Body, release}
	}
	return resp, nil
}

type upgradedStream struct {
	io.ReadWriteCloser
	close func() error
}

func (s *upgradedStream) Close() error { return s.close() }

// Link shutdown to request cancellation without holding a lock across user callbacks.
func (s *Sender) requestContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	stop := context.AfterFunc(s.lifetime, func() { cancel(net.ErrClosed) })
	return ctx, func() { stop(); cancel(nil) }
}
