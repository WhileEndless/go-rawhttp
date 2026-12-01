package proxytunnel

import (
	"net"
	"strconv"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http/httpguts"
)

// Authority converts an origin address to a valid HTTP CONNECT authority.
func Authority(addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	n, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || host == "" || n <= 0 || n > 65535 {
		return "", rawerrors.NewValidationError("invalid CONNECT authority")
	}
	wire, err := httpguts.PunycodeHostPort(addr)
	if err != nil || !httpguts.ValidHostHeader(wire) {
		return "", rawerrors.NewValidationError("invalid CONNECT authority")
	}
	return wire, nil
}
