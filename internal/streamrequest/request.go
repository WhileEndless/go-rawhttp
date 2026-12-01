// Package streamrequest handles validation and ownership of structured uploads.
package streamrequest

import (
	"errors"
	"fmt"
	"net/http"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

func Validate(req *http.Request, protocol string) error {
	if req == nil {
		return rawerrors.NewValidationError("nil streaming request")
	}
	if req.URL == nil || req.URL.Hostname() == "" || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return rawerrors.NewValidationError("streaming request requires an absolute HTTP or HTTPS URL")
	}
	if protocol != "" && protocol != "http/1.1" && protocol != "http/2" {
		return rawerrors.NewValidationError(fmt.Sprintf("unsupported streaming protocol %q", protocol))
	}
	return nil
}

// Reject releases the upload before ownership passes to the HTTP transport.
func Reject(req *http.Request, cause error) error {
	if req != nil && req.Body != nil {
		if err := req.Body.Close(); err != nil {
			return errors.Join(cause, rawerrors.NewIOError("closing rejected streaming request body", err))
		}
	}
	return cause
}
