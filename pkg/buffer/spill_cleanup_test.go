package buffer

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"weak"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

func TestCloseReportsBothSpillFailures(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pending")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(dir, "spill")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// The descriptor is closed and the cleanup path is independently absent.
	b := Buffer{file: f, path: filepath.Join(dir, "missing"), size: 3}
	err = b.Close()
	if rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO || !errors.Is(err, os.ErrClosed) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup errors: %v", err)
	}
	if b.Size() != 3 {
		t.Fatalf("stored size %d", b.Size())
	}
	if err := b.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestClosedBufferErrorCauses(t *testing.T) {
	b := New(1)
	if _, err := b.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	n, writeErr := b.Write([]byte("discarded"))
	r, readErr := b.Reader()
	if n != 0 || r != nil || b.Size() != 4 {
		t.Fatalf("write count %d, reader %v, size %d", n, r, b.Size())
	}
	for _, err := range []error{writeErr, readErr} {
		if !errors.Is(err, os.ErrClosed) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO {
			t.Fatalf("closed buffer: %v", err)
		}
	}
}

func TestRetryAfterSpillCreationFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "later")
	for _, key := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(key, dir)
	}
	b := New(3)
	defer b.Close()
	if _, err := b.Write([]byte("one")); err != nil {
		t.Fatal(err)
	}
	n, err := b.Write([]byte("two"))
	if n != 0 || !errors.Is(err, os.ErrNotExist) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO || b.Size() != 3 || string(b.Bytes()) != "one" {
		t.Fatalf("size %d, stored %q, write %d: %v", b.Size(), b.Bytes(), n, err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if n, err := b.Write([]byte("two")); n != 3 || err != nil {
		t.Fatalf("retry %d: %v", n, err)
	}
	r, err := b.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "onetwo" || !b.IsSpilled() || b.Size() != 6 {
		t.Fatalf("stored %q size %d: %v", got, b.Size(), err)
	}
}

func TestReleasePayloadDropsMemoryStorage(t *testing.T) {
	const size = 1 << 20
	b := New(size)
	data := bytes.Repeat([]byte("abcd"), size/4)
	if _, err := b.Write(data); err != nil {
		t.Fatal(err)
	}
	view := b.Bytes()
	r, err := b.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.ReleasePayload(); err != nil {
		t.Fatal(err)
	}
	if b.buf.Cap() != 0 || b.Bytes() != nil || b.Size() != size {
		t.Errorf("closed buffer capacity %d, byte view length %d, recorded size %d", b.buf.Cap(), len(b.Bytes()), b.Size())
	}
	if err := b.Reset(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("next")); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, data) || !bytes.Equal(view, data) {
		t.Fatal("closing or reusing the owner changed an outstanding reader or byte view", err)
	}
}

func BenchmarkOpenReaderAfterSpill(b *testing.B) {
	dir := b.TempDir()
	for _, key := range []string{"TMP", "TEMP", "TMPDIR"} {
		b.Setenv(key, dir)
	}
	data := bytes.Repeat([]byte("abcd"), 16<<10)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		store := New(1024)
		if _, err := store.Write(data); err != nil {
			b.Fatal(err)
		}
		r, err := store.Reader()
		if err != nil {
			b.Fatal(err)
		}
		if err := store.Close(); err != nil {
			b.Fatal(err)
		}
		n, err := io.Copy(io.Discard, r)
		if err != nil || n != int64(len(data)) {
			b.Fatalf("read %d: %v", n, err)
		}
		if err := r.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func TestReaderReportsShortenedSpill(t *testing.T) {
	for _, remaining := range []int64{0, 3} {
		t.Run(strconv.FormatInt(remaining, 10), func(t *testing.T) {
			b := New(1)
			defer b.Close()
			const original = "abcdef"
			if _, err := b.Write([]byte(original)); err != nil {
				t.Fatal(err)
			}
			r, err := b.Reader()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if err := b.file.Truncate(remaining); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(r)
			if string(got) != original[:remaining] || !errors.Is(err, io.ErrUnexpectedEOF) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO {
				t.Fatalf("read %q, error %v", got, err)
			}
			at := r.(io.ReaderAt)
			dst := make([]byte, len(original))
			n, err := at.ReadAt(dst, 0)
			if int64(n) != remaining || string(dst[:n]) != original[:remaining] || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("ReadAt returned %q, error %v", dst[:n], err)
			}
			if _, err := at.ReadAt(dst, int64(len(original))); err != io.EOF {
				t.Fatalf("at snapshot boundary: %v", err)
			}
		})
	}
}

type snapshotWriter struct {
	t *testing.T
}

func (w snapshotWriter) Write(p []byte) (int, error) {
	if string(p) != "abc" || cap(p) != len(p) {
		w.t.Errorf("snapshot bytes=%q len=%d cap=%d", p, len(p), cap(p))
	}
	return len(p), nil
}

func TestMemorySnapshotExtent(t *testing.T) {
	b := NewWithData([]byte("abc"))
	defer b.Close()
	view := b.Bytes()
	reader, err := b.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := b.Write([]byte("def")); err != nil {
		t.Fatal(err)
	}
	extended := append(view, '!')
	if string(extended) != "abc!" || string(b.Bytes()) != "abcdef" {
		t.Errorf("appending to old view changed buffer: %q", b.Bytes())
	}
	if _, err := io.Copy(snapshotWriter{t}, reader); err != nil {
		t.Fatal(err)
	}
}

func TestReplacedSpillPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	b := New(1)
	defer b.Close()
	if _, err := b.Write([]byte("body")); err != nil {
		t.Fatal(err)
	}
	reader, err := b.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	path := b.Path()
	original := filepath.Join(dir, "original")
	if err := os.Rename(path, original); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("requires renaming an open file")
		}
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("peer"), 0600); err != nil {
		t.Fatal(err)
	}
	wrong, err := b.Reader()
	if wrong != nil {
		wrong.Close()
	}
	if wrong != nil || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO {
		t.Errorf("replacement reader=%t err=%v", wrong != nil, err)
	}
	if err := b.Close(); rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO {
		t.Errorf("replacement cleanup: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "peer" {
		t.Errorf("replacement after cleanup: %q %v", got, err)
	}
	got, err = io.ReadAll(reader)
	if err != nil || string(got) != "body" {
		t.Errorf("original snapshot: %q %v", got, err)
	}
}

type snapshotCountWriter struct {
	count int
	err   error
}

func (w snapshotCountWriter) Write([]byte) (int, error) { return w.count, w.err }

func TestSnapshotWriterCounts(t *testing.T) {
	cause := errors.New("destination failed")
	for _, tc := range []struct {
		name            string
		count, accepted int
		err             error
		short           bool
	}{
		{"negative", -1, 0, nil, true},
		{"excess", 4, 0, cause, true},
		{"short", 1, 1, nil, true},
		{"partial failure", 2, 2, cause, false},
		{"complete", 3, 3, nil, false},
	} {
		for _, limit := range []int64{1, 3} {
			t.Run(tc.name+"/"+strconv.FormatInt(limit, 10), func(t *testing.T) {
				b := New(limit)
				if _, err := b.Write([]byte("abc")); err != nil {
					t.Fatal(err)
				}
				defer b.Close()
				reader, err := b.Reader()
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				n, err := io.Copy(snapshotCountWriter{tc.count, tc.err}, reader)
				if n != int64(tc.accepted) || errors.Is(err, io.ErrShortWrite) != tc.short || tc.err != nil && !errors.Is(err, tc.err) || !tc.short && tc.err == nil && err != nil {
					t.Fatalf("count %d, error %v", n, err)
				}
				tail, err := io.ReadAll(reader)
				if err != nil || string(tail) != "abc"[tc.accepted:] {
					t.Fatalf("remaining %q, error %v", tail, err)
				}
			})
		}
	}
}

func TestSpillCopyInterruptedAfterPrefix(t *testing.T) {
	data := bytes.Repeat([]byte("abcd"), 24<<10)
	b := New(1)
	defer b.Close()
	if _, err := b.Write(data); err != nil {
		t.Fatal(err)
	}
	r, err := b.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	const prefix = 48 << 10
	if err := os.Truncate(b.Path(), prefix+4); err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(io.Discard, r, prefix); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("destination full")
	n, err := io.Copy(snapshotCountWriter{2, cause}, r)
	if n != 2 || !errors.Is(err, cause) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("copied %d, error %v", n, err)
	}
	got, err := io.ReadAll(r)
	if !bytes.Equal(got, data[prefix+2:prefix+4]) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("remaining %q, error %v", got, err)
	}
}

func TestMemorySnapshotReleasesBacking(t *testing.T) {
	for _, action := range []string{"close", "read", "copy"} {
		t.Run(action, func(t *testing.T) {
			r, backing := func() (io.ReadCloser, weak.Pointer[byte]) {
				store := NewWithData(make([]byte, 1<<20))
				backing := weak.Make(&store.Bytes()[0])
				r, err := store.Reader()
				if err != nil {
					t.Fatal(err)
				}
				if err := store.ReleasePayload(); err != nil {
					t.Fatal(err)
				}
				return r, backing
			}()
			defer r.Close()
			switch action {
			case "close":
				if err := r.Close(); err != nil {
					t.Fatal(err)
				}
			case "read":
				if _, err := io.Copy(io.Discard, struct{ io.Reader }{r}); err != nil {
					t.Fatal(err)
				}
			case "copy":
				if _, err := io.Copy(io.Discard, r); err != nil {
					t.Fatal(err)
				}
			}
			runtime.GC()
			if backing.Value() != nil {
				t.Fatal("reader retained released payload")
			}
			runtime.KeepAlive(r)
		})
	}
}

func TestCloseMemorySnapshotDuringCopy(t *testing.T) {
	store := NewWithData([]byte("abc"))
	defer store.Close()
	r, err := store.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	dst, output := io.Pipe()
	defer dst.Close()
	defer output.Close()
	done := make(chan error, 1)
	go func() {
		n, err := io.Copy(output, r)
		if n != 1 || !errors.Is(err, io.ErrClosedPipe) {
			done <- fmt.Errorf("accepted %d, error %v", n, err)
			return
		}
		done <- nil
	}()
	var prefix [1]byte
	if _, err := io.ReadFull(dst, prefix[:]); err != nil || prefix[0] != 'a' {
		t.Fatalf("prefix %q, error %v", prefix, err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	dst.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(prefix[:]); err != io.EOF {
		t.Fatalf("read after close: %v", err)
	}
}

func TestSpillReaderClosedHandleError(t *testing.T) {
	store := New(1)
	defer store.Close()
	if _, err := store.Write([]byte("snapshot")); err != nil {
		t.Fatal(err)
	}
	r, err := store.Reader()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	var p [1]byte
	for _, read := range []func() (int64, error){
		func() (int64, error) { n, err := r.Read(p[:]); return int64(n), err },
		func() (int64, error) { n, err := r.(io.ReaderAt).ReadAt(p[:], 0); return int64(n), err },
		func() (int64, error) { return io.Copy(io.Discard, r) },
	} {
		n, err := read()
		if n != 0 || !errors.Is(err, os.ErrClosed) || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeIO {
			t.Fatalf("count %d, error %v, category %q", n, err, rawerrors.GetErrorType(err))
		}
	}
	fresh, err := store.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	got, err := io.ReadAll(fresh)
	if string(got) != "snapshot" || err != nil {
		t.Fatalf("%q, %v", got, err)
	}
}

func TestCloseOneSpillReaderDuringCopy(t *testing.T) {
	store := New(1)
	defer store.Close()
	data := bytes.Repeat([]byte{0, 255, 17, 93, 5}, 32<<10)
	if _, err := store.Write(data); err != nil {
		t.Fatal(err)
	}
	first, err := store.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := store.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()
	copyDone := make(chan error, 1)
	go func() {
		n, err := io.Copy(pw, first)
		if n != 1 || !errors.Is(err, io.ErrClosedPipe) {
			copyDone <- fmt.Errorf("copied %d bytes: %w", n, err)
			return
		}
		copyDone <- nil
	}()

	var prefix [1]byte
	if _, err := io.ReadFull(pr, prefix[:]); err != nil || prefix[0] != data[0] {
		t.Fatalf("copy prefix %x: %v", prefix, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleasePayload(); err != nil {
		t.Fatal(err)
	}
	if err := pr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-copyDone; err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if n, err := io.Copy(&got, second); err != nil || n != int64(len(data)) || !bytes.Equal(got.Bytes(), data) {
		t.Fatalf("surviving reader copied %d bytes: %v", n, err)
	}
}

func TestEmptyWriteToPreloadedBuffer(t *testing.T) {
	payload := bytes.Repeat([]byte{127}, DefaultMemoryLimit+1)
	store := NewWithData(payload)
	defer store.Close()
	for _, empty := range [][]byte{nil, {}} {
		if n, err := store.Write(empty); n != 0 || err != nil || store.IsSpilled() || !bytes.Equal(payload, store.Bytes()) {
			t.Fatalf("empty write: count=%d err=%v spilled=%t", n, err, store.IsSpilled())
		}
	}
	if n, err := store.Write([]byte{42}); n != 1 || err != nil || !store.IsSpilled() {
		t.Fatalf("append: count=%d err=%v spilled=%t", n, err, store.IsSpilled())
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := store.Write(nil); n != 0 || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("closed empty write: count=%d err=%v", n, err)
	}
}
