package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
)

// Write only the last range to a sparse file so 32-bit test binaries exercise
// large offsets without allocating or transferring the preceding gigabytes.
func TestDownloadRangeAboveFourGiB(t *testing.T) {
	const offset int64 = 1<<32 + 17
	const tail = "\x00\xffend"
	const total = offset + int64(len(tail))
	const etag = `"large-file"`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Range"); got != fmt.Sprintf("bytes=%d-%d", offset, total-1) {
			t.Errorf("Range %q", got)
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, total-1, total))
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusPartialContent)
		fmt.Fprint(w, tail)
	}))
	defer server.Close()
	file, err := os.Create(filepath.Join(t.TempDir(), "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	target, url, err := parseTarget(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	sender := raw.NewSender()
	defer sender.Close()
	bar := newProgressBar(total, false)
	bar.add(offset)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = fetchSegment(ctx, sender, &Config{}, target, url, file, bar, segment{start: offset, end: total - 1}, &downloadInfo{total: total, etag: etag})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(tail)+1)
	if _, err := file.ReadAt(got, offset-1); err != nil {
		t.Fatal(err)
	}
	stat, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "\x00"+tail || stat.Size() != total || atomicTotal(bar) != total {
		t.Fatalf("tail %x, file length %d, progress %d", got, stat.Size(), atomicTotal(bar))
	}
}
