package client

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

type eofOnCancelReader struct{ ctx context.Context }

func (r eofOnCancelReader) Read(p []byte) (int, error) {
	<-r.ctx.Done()
	return copy(p, "part"), io.EOF
}

func TestStreamTimeoutWithFinalBytesAndEOF(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	body := &streamingResponseBody{
		ReadCloser: io.NopCloser(eofOnCancelReader{ctx}),
		ctx:        ctx, cancelRead: cancel, timeout: time.Millisecond,
	}
	defer body.Close()
	var buf [16]byte
	n, err := body.Read(buf[:])
	if string(buf[:n]) != "part" || !errors.Is(err, ErrIncomplete) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("final bytes %q, error %v", buf[:n], err)
	}
}

type closeAfterStreamCancel struct {
	io.Reader
	ctx   context.Context
	calls atomic.Int32
	err   error
}

func (b *closeAfterStreamCancel) Close() error {
	b.calls.Add(1)
	<-b.ctx.Done()
	return b.err
}

func TestStreamResponseBodyConcurrentClose(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	closeFailure := errors.New("transport cleanup failed")
	source := &closeAfterStreamCancel{Reader: eofOnCancelReader{ctx}, ctx: ctx, err: closeFailure}
	body := &streamingResponseBody{ReadCloser: source, ctx: ctx, cancelRead: cancel}
	done := make(chan error, 4)
	for range cap(done) {
		go func() { done <- body.Close() }()
	}
	var first error
	guard := time.NewTimer(time.Second)
	defer guard.Stop()
	for i := range cap(done) {
		select {
		case err := <-done:
			if !errors.Is(err, closeFailure) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO {
				t.Fatalf("cleanup error %v", err)
			}
			if i == 0 {
				first = err
			} else if err != first {
				t.Fatal("concurrent closes returned different results")
			}
		case <-guard.C:
			t.Fatal("Close waited for I/O before canceling it")
		}
	}
	if n, err := body.Read(make([]byte, 1)); n != 0 || !errors.Is(err, net.ErrClosed) || source.calls.Load() != 1 {
		t.Fatalf("post-close count=%d error=%v cleanup calls=%d", n, err, source.calls.Load())
	}
}

func TestStreamBodyLimitProbeRacingClose(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	started := make(chan struct{})
	source := webSocketTestReader(func(p []byte) (int, error) {
		close(started)
		<-ctx.Done()
		return copy(p, "x"), io.EOF
	})
	body := &limitedStreamBody{
		streamingResponseBody: &streamingResponseBody{ReadCloser: io.NopCloser(source), ctx: ctx, cancelRead: cancel},
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := body.Read(make([]byte, 1))
		done <- result{n, err}
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("boundary probe did not start")
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.n != 0 || !errors.Is(got.err, net.ErrClosed) || errors.Is(got.err, ErrStreamBodyLimit) || errors.Is(got.err, ErrIncomplete) {
			t.Fatalf("boundary probe returned bytes=%d error=%v", got.n, got.err)
		}
	case <-time.After(time.Second):
		t.Fatal("boundary probe stayed blocked after Close")
	}
}

func TestStreamCanceledUploadSourceError(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	reason := errors.New("operation withdrawn")
	sourceErr := errors.New("file read stopped")
	calls := 0
	body := streamingUploadBody{ctx: ctx, Reader: webSocketTestReader(func(p []byte) (int, error) {
		calls++
		cancel(reason)
		return copy(p, "unused"), sourceErr
	})}
	var buf [16]byte
	n, err := body.Read(buf[:])
	if n != 0 || !errors.Is(err, reason) || !errors.Is(err, context.Canceled) || !errors.Is(err, sourceErr) {
		t.Fatalf("returned %d bytes, error %v", n, err)
	}
	n, err = body.Read(buf[:])
	if n != 0 || !errors.Is(err, reason) || calls != 1 {
		t.Fatalf("returned %d bytes after cancellation, %d source reads, error %v", n, calls, err)
	}
}
