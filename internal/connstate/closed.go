package connstate

import (
	"errors"
	"net"
	"runtime"
	"syscall"
)

// IsClosed reports a typed transport error for a closed or reset socket.
func IsClosed(err error) bool {
	if errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) {
		return true
	}
	// Winsock returns native codes, while Go also defines portable errno values.
	const wsaConnAborted = syscall.Errno(10053)
	const wsaConnReset = syscall.Errno(10054)
	return runtime.GOOS == "windows" &&
		(errors.Is(err, wsaConnAborted) || errors.Is(err, wsaConnReset))
}
