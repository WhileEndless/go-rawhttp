package client

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

type requestWriteConn struct {
	net.Conn
	write func([]byte) (int, error)
}

func (c requestWriteConn) Write(p []byte) (int, error) { return c.write(p) }

func TestRequestWriteProgress(t *testing.T) {
	cause := errors.New("transport failure")
	for _, tc := range []struct {
		name string
		n    int
		err  error
	}{
		{"zero", 0, nil}, {"negative", -1, nil}, {"excess", 8, nil}, {"invalid_with_error", 8, cause},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			conn := requestWriteConn{write: func([]byte) (int, error) {
				writes++
				if writes > 1 {
					t.Fatal("retried invalid write")
				}
				return tc.n, tc.err
			}}
			err := new(Client).sendRequest(conn, []byte("abc"), 0)
			if !errors.Is(err, io.ErrShortWrite) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO || (tc.err != nil && !errors.Is(err, tc.err)) {
				t.Fatalf("write returned %v", err)
			}
		})
	}
	var got bytes.Buffer
	conn := requestWriteConn{write: func(p []byte) (int, error) { return got.Write(p[:1]) }}
	if err := new(Client).sendRequest(conn, []byte("abc"), 0); err != nil || got.String() != "abc" {
		t.Fatalf("sent %q: %v", got.String(), err)
	}
}

type requestDeadlineConn struct {
	requestWriteConn
	deadline func(time.Time) error
}

func (c requestDeadlineConn) SetWriteDeadline(t time.Time) error { return c.deadline(t) }

func TestRequestWriteDeadlineFailures(t *testing.T) {
	setup := errors.New("set failed")
	write := errors.New("write failed")
	clear := errors.New("clear failed")
	for _, tc := range []struct {
		name                string
		setup, write, clear error
	}{
		{"setup", setup, nil, nil}, {"clear", nil, nil, clear}, {"both", nil, write, clear}, {"success", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events string
			conn := requestDeadlineConn{requestWriteConn{write: func(p []byte) (int, error) {
				events += "W"
				if tc.write != nil {
					return 0, tc.write
				}
				return len(p), nil
			}}, func(d time.Time) error {
				if d.IsZero() {
					events += "C"
					return tc.clear
				}
				events += "S"
				return tc.setup
			}}
			err := new(Client).sendRequest(conn, []byte("abc"), time.Second)
			wantEvents := "SWC"
			if tc.setup != nil {
				wantEvents = "S"
			}
			if events != wantEvents {
				t.Fatalf("calls %q want %q", events, wantEvents)
			}
			for _, cause := range []error{tc.setup, tc.write, tc.clear} {
				if cause != nil && (!errors.Is(err, cause) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO) {
					t.Fatalf("lost %v in %v", cause, err)
				}
			}
			if tc.setup == nil && tc.write == nil && tc.clear == nil && err != nil {
				t.Fatal(err)
			}
		})
	}
}

type rawSetupConn struct {
	requestWriteConn
	deadlineErr, closeErr error
	closes                int
}

func (c *rawSetupConn) SetReadDeadline(time.Time) error { return c.deadlineErr }
func (c *rawSetupConn) Close() error                    { c.closes++; return c.closeErr }

func TestRawStreamSetupErrors(t *testing.T) {
	for _, stage := range []string{"write", "deadline", "close"} {
		t.Run(stage, func(t *testing.T) {
			primary := errors.New("setup failure")
			cleanup := errors.New("socket close failure")
			conn := &rawSetupConn{closeErr: cleanup}
			conn.write = func(p []byte) (int, error) {
				if stage == "write" {
					return 0, primary
				}
				return len(p), nil
			}
			if stage == "deadline" {
				conn.deadlineErr = primary
			}
			r, err := new(Client).startRawStream(context.Background(), conn, []byte("request"), Options{ReadTimeout: time.Second})
			if stage == "close" {
				if err != nil || r == nil {
					t.Fatal(err)
				}
				err = r.Close()
				if again := r.Close(); again != err {
					t.Fatalf("second Close: %v; first: %v", again, err)
				}
			} else if r != nil || !errors.Is(err, primary) {
				t.Fatalf("reader %v, setup error %v", r, err)
			}
			if conn.closes != 1 || !errors.Is(err, cleanup) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO {
				t.Fatalf("closes %d, error %v", conn.closes, err)
			}
		})
	}
}

func BenchmarkBufferedResponseChunks(b *testing.B) {
	const count = 1024
	const size = 32
	data := bytes.Repeat([]byte{'x'}, count*size)
	var src bytes.Reader
	reader := bufio.NewReaderSize(&src, 4096)
	dst := io.MultiWriter(io.Discard, io.Discard)
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		src.Reset(data)
		reader.Reset(&src)
		for range count {
			if err := copyBodyBytes(reader, dst, size); err != nil {
				b.Fatal(err)
			}
		}
	}
}

type rawEOFOnCloseConn struct {
	net.Conn
	reading chan struct{}
}

func (c rawEOFOnCloseConn) Read(p []byte) (int, error) {
	close(c.reading)
	n, err := c.Conn.Read(p)
	if errors.Is(err, io.ErrClosedPipe) {
		return n, io.EOF
	}
	return n, err
}

func TestRawStreamLocalEOF(t *testing.T) {
	for _, mode := range []string{"close", "cancel", "peer"} {
		t.Run(mode, func(t *testing.T) {
			conn, peer := net.Pipe()
			defer conn.Close()
			defer peer.Close()
			reading := make(chan struct{})
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			r, err := new(Client).startRawStream(ctx, rawEOFOnCloseConn{Conn: conn, reading: reading}, nil, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			done := make(chan error, 1)
			go func() {
				var p [1]byte
				_, err := r.Read(p[:])
				done <- err
			}()
			<-reading
			cause := errors.New("raw capture stopped")
			switch mode {
			case "close":
				r.Close()
			case "cancel":
				cancel(cause)
			case "peer":
				peer.Close()
			}
			select {
			case err := <-done:
				switch mode {
				case "close":
					if !errors.Is(err, net.ErrClosed) || errors.Is(err, context.Canceled) {
						t.Fatalf("local close cause: %v", err)
					}
					if _, err := r.Read(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
						t.Fatalf("read after close: %v", err)
					}
				case "cancel":
					if !errors.Is(err, net.ErrClosed) || !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
						t.Fatalf("cancellation cause: %v", err)
					}
				case "peer":
					if err != io.EOF {
						t.Fatalf("peer EOF: %v", err)
					}
				}
			case <-time.After(time.Second):
				t.Fatal("read remained blocked")
			}
		})
	}
}
