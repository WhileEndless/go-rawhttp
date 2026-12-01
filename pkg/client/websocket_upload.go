package client

import (
	"context"
	"fmt"
	"io"
	"sync"
	"unicode/utf8"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/gobwas/ws/wsutil"
	"github.com/gorilla/websocket"
)

// WriteWebSocketBinaryFrom streams one HTTP/1.1 WebSocket message from src.
// The count covers payload accepted by the message writer.
func WriteWebSocketBinaryFrom(conn *websocket.Conn, src io.Reader) (int64, error) {
	return WriteWebSocketBinaryFromContext(context.Background(), conn, src)
}

// WriteWebSocketBinaryFromContext closes the connection on cancellation
// during the upload. The caller owns the source and concurrent writer access.
func WriteWebSocketBinaryFromContext(ctx context.Context, conn *websocket.Conn, src io.Reader) (int64, error) {
	return WriteWebSocketMessageFromContext(ctx, conn, websocket.BinaryMessage, src)
}

// WriteWebSocketMessageFrom streams one HTTP/1.1 text or binary message.
func WriteWebSocketMessageFrom(conn *websocket.Conn, kind int, src io.Reader) (int64, error) {
	return WriteWebSocketMessageFromContext(context.Background(), conn, kind, src)
}

// WriteWebSocketMessageFromContext streams one message and closes the
// connection if the caller cancels an active upload.
func WriteWebSocketMessageFromContext(ctx context.Context, conn *websocket.Conn, kind int, src io.Reader) (int64, error) {
	if conn == nil || src == nil {
		return 0, rawerrors.NewValidationError("expected WebSocket connection and source reader")
	}
	if err := validateWebSocketUploadKind(kind); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, rawerrors.WithContextCause(ctx, err)
	}
	closeSession := sync.OnceValue(conn.Close)
	return webSocketIOContext(ctx, closeSession, func() (int64, error) {
		return writeWebSocketMessageFrom(ctx, conn, kind, src, closeSession)
	})
}

func writeWebSocketMessageFrom(ctx context.Context, conn *websocket.Conn, kind int, src io.Reader, closeSession func() error) (written int64, err error) {
	scratch := webSocketPayloadBuffers.Get().(*[32 << 10]byte)
	defer releaseWebSocketPayloadBuffer(scratch)
	source := webSocketUploadReader{source: src, text: kind == websocket.TextMessage}
	var writer io.WriteCloser
	defer func() {
		if err != nil && writer != nil {
			// Retire the socket before releasing the writer. Closing a live
			// message writer would otherwise mark the failed message complete.
			err = joinPayloadErrors(err, closeSession())
			err = joinPayloadErrors(err, writer.Close())
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		n, readErr := source.read(scratch[:])
		if err := ctx.Err(); err != nil {
			if readErr != io.EOF {
				err = joinPayloadErrors(err, readErr)
			}
			return written, err
		}
		if n == 0 && readErr != io.EOF {
			if readErr != nil {
				return written, readErr
			}
			continue
		}
		if writer == nil {
			// A failed source before the first payload leaves the session usable.
			writer, err = conn.NextWriter(kind)
			if err != nil {
				return written, joinPayloadErrors(rawerrors.NewIOError("opening WebSocket upload message", err), nonEOF(readErr))
			}
		}
		if n > 0 {
			count, writeErr := writer.Write(scratch[:n:n])
			written += int64(count)
			if writeErr == nil && count != n {
				writeErr = io.ErrShortWrite
			}
			if writeErr != nil {
				return written, joinPayloadErrors(rawerrors.NewIOError("writing WebSocket upload message", writeErr), nonEOF(readErr))
			}
		}
		if readErr != io.EOF {
			if readErr != nil {
				return written, readErr
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			return written, err
		}
		flushErr := writer.Close()
		writer = nil
		if flushErr != nil {
			return written, joinPayloadErrors(rawerrors.NewIOError("finishing WebSocket upload message", flushErr), closeSession())
		}
		return written, nil
	}
}

func nonEOF(err error) error {
	if err == io.EOF {
		return nil
	}
	return err
}

type webSocketUploadReader struct {
	source     io.Reader
	emptyReads int
	text       bool
	tail       [utf8.UTFMax - 1]byte
	tailLen    int
}

func (r *webSocketUploadReader) read(p []byte) (int, error) {
	if !r.text {
		return r.readSource(p)
	}
	carried := copy(p, r.tail[:r.tailLen])
	r.tailLen = 0
	n, err := r.readSource(p[carried:])
	data := p[:carried+n]
	if utf8.Valid(data) {
		return len(data), err
	}
	for i := 0; i < len(data); {
		suffix := data[i:]
		if !utf8.FullRune(suffix) {
			if err != io.EOF {
				if err == nil {
					r.tailLen = copy(r.tail[:], suffix)
				}
				return i, err
			}
			return i, invalidWebSocketUploadText(err)
		}
		ch, size := utf8.DecodeRune(suffix)
		if ch == utf8.RuneError && size == 1 {
			return i, invalidWebSocketUploadText(err)
		}
		i += size
	}
	return len(data), err
}

func invalidWebSocketUploadText(sourceErr error) error {
	invalid := rawerrors.NewValidationError("WebSocket text message must be valid UTF-8")
	invalid.Cause = joinPayloadErrors(wsutil.ErrInvalidUTF8, nonEOF(sourceErr))
	return invalid
}

func validateWebSocketUploadKind(kind int) error {
	if kind != websocket.TextMessage && kind != websocket.BinaryMessage {
		return rawerrors.NewValidationError("expected WebSocket text or binary message type")
	}
	return nil
}

func (r *webSocketUploadReader) readSource(p []byte) (int, error) {
	n, err := r.source.Read(p)
	if n < 0 || n > len(p) {
		invalid := rawerrors.NewValidationError(fmt.Sprintf("invalid reader byte count %d for buffer length %d", n, len(p)))
		invalid.Cause = err
		return 0, invalid
	}
	if n == 0 && err == nil {
		r.emptyReads++
		if r.emptyReads < 100 {
			return 0, nil
		}
		err = io.ErrNoProgress
	}
	r.emptyReads = 0
	if err != nil && err != io.EOF {
		err = rawerrors.NewIOError("reading WebSocket upload source", err)
	}
	return n, err
}
