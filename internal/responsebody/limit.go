package responsebody

import (
	"errors"
	"io"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

var ErrLimit = errors.New("stored response body exceeds configured limit")

// Limit keeps the available prefix and reports overflow only when the
// caller actually offers bytes beyond the budget.
func Limit(dst io.Writer, size int64) io.Writer {
	if size <= 0 {
		return dst
	}
	return &limitedWriter{dst: dst, remaining: size}
}

type limitedWriter struct {
	dst       io.Writer
	remaining int64
}

// Prefix clips the payload to the remaining budget. A negative budget
// allows all bytes. The result never includes padding or wire framing.
func Prefix(p []byte, remaining int64) ([]byte, error) {
	if remaining >= 0 && int64(len(p)) > remaining {
		return p[:remaining:remaining], rawerrors.NewIOError("storing response body", ErrLimit)
	}
	return p, nil
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	p, limitErr := Prefix(p, w.remaining)
	if len(p) == 0 {
		return 0, limitErr
	}
	n, err := w.dst.Write(p)
	if n < 0 || n > len(p) {
		n = 0
		err = errors.Join(io.ErrShortWrite, err)
	}
	w.remaining -= int64(n)
	if limitErr != nil {
		return n, errors.Join(limitErr, err)
	}
	return n, err
}
