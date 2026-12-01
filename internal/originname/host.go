package originname

import (
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http/httpguts"
)

// ASCII converts a host or host:port to the form used on the network.
func ASCII(host string) (string, error) {
	name, err := httpguts.PunycodeHostPort(host)
	if err != nil {
		failure := rawerrors.NewValidationError("invalid internationalized origin host")
		failure.Cause = err
		return "", failure
	}
	return name, nil
}
