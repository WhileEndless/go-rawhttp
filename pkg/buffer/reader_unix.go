//go:build unix

package buffer

import (
	"os"

	"golang.org/x/sys/unix"
)

func openSpillReader(path string) (*os.File, error) {
	// A changed path must not block the caller while opening a pipe. The
	// buffer verifies the identity of the returned handle before reading.
	return os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
}
