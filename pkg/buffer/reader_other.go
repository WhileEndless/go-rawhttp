//go:build !windows && !unix

package buffer

import "os"

func openSpillReader(path string) (*os.File, error) {
	return os.Open(path)
}
