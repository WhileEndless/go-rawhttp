// Package buffer provides memory-efficient data storage with disk spilling.
package buffer

import (
	"bytes"
	stderrors "errors"
	"io"
	"os"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/WhileEndless/go-rawhttp/pkg/errors"
)

const (
	// DefaultMemoryLimit is the default memory threshold before spilling to disk.
	DefaultMemoryLimit = 4 * 1024 * 1024 // 4MB
)

// Buffer stores data either in memory or spooled to a temporary file when
// exceeding a threshold.
type Buffer struct {
	buf    bytes.Buffer
	file   *os.File
	path   string
	size   int64
	limit  int64
	mu     sync.Mutex // Protects Close() and other operations
	closed bool       // Track if already closed
}

// New creates a new Buffer with the provided memory limit.
func New(limit int64) *Buffer {
	if limit <= 0 {
		limit = DefaultMemoryLimit
	}
	return &Buffer{limit: limit}
}

// NewResponseBuffers allocates body and raw stores with additional space
// for headers in the raw store. Both spill to disk above their thresholds.
func NewResponseBuffers(bodyLimit int64) (body, raw *Buffer) {
	if bodyLimit <= 0 {
		bodyLimit = DefaultMemoryLimit
	}
	const headerAllowance = 1 << 20
	const maxRawLimit = 100 << 20
	rawLimit := min(bodyLimit, maxRawLimit-headerAllowance) + headerAllowance
	return New(bodyLimit), New(rawLimit)
}

// NewWithData creates a new buffer with existing data.
func NewWithData(data []byte) *Buffer {
	b := &Buffer{
		limit: DefaultMemoryLimit,
		size:  int64(len(data)),
	}
	b.buf.Write(data)
	return b
}

// Write stores the provided bytes, spilling to disk once above the configured
// memory threshold.
func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Check if closed
	if b.closed {
		return 0, errors.NewIOError("buffer is closed", os.ErrClosed)
	}

	if len(p) == 0 {
		return 0, nil
	}

	// If still under limit and no file yet, write to memory
	if b.file == nil && int64(len(p)) <= b.limit-int64(b.buf.Len()) {
		n, err := b.buf.Write(p)
		b.size += int64(n)
		return n, err
	}

	// Need to spill to disk
	if b.file == nil {
		tmp, err := os.CreateTemp("", "rawhttp-buffer-*.tmp")
		if err != nil {
			return 0, errors.NewIOError("creating temp file", err)
		}

		// Store file reference immediately to ensure cleanup if Close() is called
		b.file = tmp
		b.path = tmp.Name()

		// Write existing buffer content to file
		if b.buf.Len() > 0 {
			if _, err := tmp.Write(b.buf.Bytes()); err != nil {
				// Retain the in-memory prefix if spilling fails.
				return 0, stderrors.Join(errors.NewIOError("writing to temp file", err), b.closeSpill())
			}
		}

		// The file now owns the prefix. Release its in-memory backing array.
		b.buf = bytes.Buffer{}
	}

	// Write new data to file
	n, err := b.file.Write(p)
	b.size += int64(n)
	if err != nil {
		return n, errors.NewIOError("writing to temp file", err)
	}
	return n, nil
}

// Bytes returns the in-memory data. If the payload spilled to disk this will be
// empty. The view shares the stored bytes and its capacity ends at its length.
func (b *Buffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.file != nil {
		return nil
	}
	return slices.Clip(b.buf.Bytes())
}

// Path returns the filesystem path backing the spilled payload.
func (b *Buffer) Path() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.path
}

// Size returns the total number of bytes written.
func (b *Buffer) Size() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.size
}

// IsSpilled returns true if the buffer has spilled to disk.
func (b *Buffer) IsSpilled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.file != nil
}

// Reader provides a fresh reader limited to the bytes stored when it opens.
// Later appends and resets do not change its readable range.
func (b *Buffer) Reader() (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return nil, errors.NewIOError("buffer is closed", os.ErrClosed)
	}

	if b.file != nil {
		owner, err := b.checkSpillPath()
		if err != nil {
			return nil, errors.NewIOError("checking temp file for reading", err)
		}
		f, err := openSpillReader(b.path)
		if err != nil {
			return nil, errors.NewIOError("opening temp file for reading", err)
		}
		// The pathname can change between the lookup and open. Check the
		// opened handle itself before exposing any bytes.
		actual, err := f.Stat()
		if err == nil && !os.SameFile(owner, actual) {
			err = errSpillReplaced
		}
		if err != nil {
			return nil, errors.NewIOError("checking opened temp file", stderrors.Join(err, f.Close()))
		}
		return spillSnapshot{io.NewSectionReader(spillReaderAt{f}, 0, b.size), f}, nil
	}

	// Return in-memory data
	snapshot := new(memorySnapshot)
	if data := slices.Clip(b.buf.Bytes()); len(data) != 0 {
		snapshot.data.Store(&data)
	}
	return snapshot, nil
}

// Keep the zero-copy WriterTo path while advancing only by a valid
// destination count. A broken writer cannot move the snapshot out of range.
type memorySnapshot struct {
	data atomic.Pointer[[]byte]
}

func (s *memorySnapshot) Close() error {
	s.data.Store(nil)
	return nil
}

func (s *memorySnapshot) advance(data *[]byte, n int) {
	if n == len(*data) {
		s.data.Store(nil)
	} else {
		*data = (*data)[n:]
	}
}

func (s *memorySnapshot) Read(p []byte) (int, error) {
	data := s.data.Load()
	if data == nil {
		return 0, io.EOF
	}
	n := copy(p, *data)
	s.advance(data, n)
	return n, nil
}

func (s *memorySnapshot) WriteTo(dst io.Writer) (int64, error) {
	data := s.data.Load()
	if data == nil {
		return 0, nil
	}
	n, err := writeSnapshotChunk(dst, *data)
	s.advance(data, n)
	return int64(n), err
}

func writeSnapshotChunk(dst io.Writer, data []byte) (int, error) {
	n, err := dst.Write(data)
	if n < 0 || n > len(data) {
		return 0, stderrors.Join(io.ErrShortWrite, err)
	}
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return n, err
}

type spillSnapshot struct {
	*io.SectionReader
	io.Closer
}

var spillCopyBuffers = sync.Pool{New: func() any { return new([32 << 10]byte) }}

func (s spillSnapshot) WriteTo(dst io.Writer) (int64, error) {
	buf := spillCopyBuffers.Get().(*[32 << 10]byte)
	defer func() {
		clear(buf[:])
		spillCopyBuffers.Put(buf)
	}()
	var total int64
	for {
		n, readErr := s.Read(buf[:])
		if n > 0 {
			accepted, err := writeSnapshotChunk(dst, buf[:n:n])
			total += int64(accepted)
			if err != nil {
				// Restore the unread suffix for the next copy attempt.
				if accepted < n {
					_, seekErr := s.Seek(int64(accepted-n), io.SeekCurrent)
					if seekErr != nil {
						err = stderrors.Join(err, seekErr)
					}
				}
				if readErr != nil && readErr != io.EOF {
					err = stderrors.Join(err, readErr)
				}
				return total, err
			}
		}
		if readErr == io.EOF {
			return total, nil
		}
		if readErr != nil {
			return total, readErr
		}
	}
}

// SectionReader bounds each read to the recorded size. EOF inside that
// range means some of the stored payload is missing.
type spillReaderAt struct{ file *os.File }

func (r spillReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.file.ReadAt(p, off)
	if err == io.EOF && n < len(p) {
		err = errors.NewIOError("reading truncated spill file", io.ErrUnexpectedEOF)
	} else if err != nil && err != io.EOF {
		err = errors.NewIOError("reading spill file", err)
	}
	return n, err
}

// Close flushes and closes the underlying file, if any, and removes the temp file.
// Safe for concurrent calls and idempotent.
func (b *Buffer) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.closeLocked()
}

// ReleasePayload closes the buffer and drops its reference to any in-memory
// data. Size remains available. Existing byte views and readers own their
// references independently. This also works after Close.
func (b *Buffer) ReleasePayload() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = bytes.Buffer{}
	return b.closeLocked()
}

func (b *Buffer) closeLocked() error {
	// Already closed, make it idempotent
	if b.closed {
		return nil
	}

	b.closed = true

	if b.file != nil {
		return b.closeSpill()
	}
	return nil
}

var errSpillReplaced = stderrors.New("temp file path no longer identifies the stored response")

func (b *Buffer) checkSpillPath() (os.FileInfo, error) {
	pathInfo, err := os.Lstat(b.path)
	if err != nil {
		return nil, err
	}
	owner, err := b.file.Stat()
	if err != nil {
		return nil, err
	}
	if !pathInfo.Mode().IsRegular() || !os.SameFile(owner, pathInfo) {
		return nil, errSpillReplaced
	}
	return owner, nil
}

func (b *Buffer) closeSpill() error {
	_, pathErr := b.checkSpillPath()
	closeErr := b.file.Close()
	if closeErr != nil {
		closeErr = errors.NewIOError("closing temp file", closeErr)
	}
	if pathErr == nil {
		pathErr = os.Remove(b.path)
	}
	if pathErr != nil {
		pathErr = errors.NewIOError("removing temp file", pathErr)
	}
	b.file = nil
	b.path = ""
	return stderrors.Join(closeErr, pathErr)
}

// Reset clears the buffer and prepares it for reuse.
func (b *Buffer) Reset() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.closeLocked(); err != nil {
		return err
	}

	// Existing memory readers retain the previous backing array.
	b.buf = bytes.Buffer{}
	b.size = 0
	b.closed = false // Allow reuse after reset
	return nil
}
