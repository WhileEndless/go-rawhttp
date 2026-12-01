package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	rawhttp "github.com/WhileEndless/go-rawhttp"
)

// segment is one byte range [start, end] of the target file.
type segment struct {
	start int64
	end   int64
}

// downloadInfo is the result of probing the remote resource.
type downloadInfo struct {
	complete     *rawhttp.Response
	etag         string
	coding       string
	total        int64 // total size in bytes, -1 if unknown
	acceptRanges bool
}

// runDownload drives the segmented, multi-connection download manager. It is
// triggered by --download or -j/--parallel > 1.
func runDownload(ctx context.Context, sender *rawhttp.Sender, cfg *Config, u *url.URL) int {
	t, _, err := parseTarget(cfg.URL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "rawhttp: %v\n", err)
		return exitURLError
	}

	cfg = cloneConfig(cfg)
	if cfg.RawRequest != "" {
		wire, _, err := buildRawRequest(cfg.RawRequest, cfg.MaxRawRequestBytes, cfg.RejectRawNormalization)
		if err != nil {
			reportError(cfg, err)
			return exitGenericError
		}
		// Download requests are GETs. Extract a single reusable header
		// template before the range probe, including for stdin input.
		template, effective, err := redirectRequest(wire, u, "", 303)
		if err != nil {
			reportError(cfg, err)
			return exitGenericError
		}
		head, _, _ := bytes.Cut(template, []byte("\r\n\r\n"))
		cfg.Headers = splitCRLFLines(string(head))[1:]
		cfg.RawRequest = ""
		cfg.User, cfg.Cookie = "", ""
		t, u, err = parseTarget(effective.String())
		if err != nil {
			reportError(cfg, err)
			return exitURLError
		}
	}

	outName := downloadFilename(cfg, u)
	parallel := cfg.Parallel
	if parallel < 1 {
		parallel = 1
	}
	chunkSize, err := parseSize(cfg.ChunkSize)
	if err != nil {
		fmt.Fprintf(os.Stderr, "rawhttp: %v\n", err)
		return exitGenericError
	}

	// Resolve redirects (when -L) to the final URL before probing/segmenting, so
	// a download URL that 302s to a CDN works instead of failing on the 3xx.
	info, ft, fu, err := resolveAndProbe(ctx, sender, cfg, t, u)
	if err != nil {
		fmt.Fprintf(os.Stderr, "rawhttp: download probe failed: %v\n", err)
		return classifyError(err)
	}
	t, u = ft, fu

	workers := effectiveConnections(info, parallel, chunkSize)
	progressOn := !cfg.Silent && !cfg.NoProgress
	if !cfg.Silent {
		fmt.Fprintf(os.Stderr, "Downloading %s -> %s\n", cfg.URL, outName)
		if info.total >= 0 {
			fmt.Fprintf(os.Stderr, "Size: %s  Ranges: %v  Connections: %d\n",
				humanBytes(info.total), info.acceptRanges, workers)
		}
	}

	bar := newProgressBar(info.total, progressOn)
	bar.startRender()

	// No range support or unknown size → single streamed download.
	if info.complete != nil {
		defer closeResp(info.complete)
		err = saveDownloadBody(info.complete, outName, bar)
	} else if !info.acceptRanges || info.total < 0 || parallel == 1 {
		err = downloadSingle(ctx, sender, cfg, t, u, outName, bar)
	} else {
		err = downloadRangesToFile(ctx, sender, cfg, t, u, outName, bar, info, chunkSize, workers)
	}
	bar.finish()

	if err != nil {
		fmt.Fprintf(os.Stderr, "rawhttp: download failed: %v\n", err)
		return classifyError(err)
	}

	if !cfg.Silent {
		fmt.Fprintf(os.Stderr, "Saved %s (%s)\n", outName, humanBytes(atomicTotal(bar)))
	}
	return exitOK
}

// Keep the destination intact until every range has been validated. Publishing
// through the destination file preserves its permissions and link semantics.
func downloadRangesToFile(ctx context.Context, sender *rawhttp.Sender, cfg *Config, t *target, u *url.URL, outName string, bar *progressBar, info *downloadInfo, chunkSize int64, parallel int) error {
	stage, err := os.CreateTemp(filepath.Dir(outName), ".rawhttp-download-*")
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	defer stage.Close()
	rc := cloneConfig(cfg)
	hasCondition := false
	for _, line := range rc.Headers {
		if name, _, ok := splitHeader(line); ok && strings.EqualFold(name, "If-Match") {
			hasCondition = true
			break
		}
	}
	if !hasCondition {
		rc.Headers = append(rc.Headers, "If-Match: "+info.etag)
	}
	if err := downloadSegmented(ctx, sender, rc, t, u, stage, bar, info, chunkSize, parallel); err != nil {
		return err
	}
	if _, err := stage.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return saveDownload(outName, stage)
}

func saveDownload(path string, src io.Reader) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, src)
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// downloadSegmented splits the file into chunkSize segments and downloads them
// with a pool of `parallel` workers, each writing to its own file offset.
func downloadSegmented(ctx context.Context, sender *rawhttp.Sender, cfg *Config, t *target, u *url.URL,
	f *os.File, bar *progressBar, info *downloadInfo, chunkSize int64, parallel int) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	segs := make(chan segment)
	var wg sync.WaitGroup
	var once sync.Once
	var firstErr error
	for i := 0; i < parallel; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for seg := range segs {
				if err := fetchSegment(ctx, sender, cfg, t, u, f, bar, seg, info); err != nil {
					once.Do(func() { firstErr = err; cancel() })
					return
				}
			}
		}()
	}
send:
	for start := int64(0); start < info.total; {
		next := start + min(chunkSize, info.total-start)
		select {
		case segs <- segment{start: start, end: next - 1}:
			start = next
		case <-ctx.Done():
			break send
		}
	}
	close(segs)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// fetchSegment downloads one byte range and writes it at the correct offset.
func fetchSegment(ctx context.Context, sender *rawhttp.Sender, cfg *Config, t *target, u *url.URL,
	f *os.File, bar *progressBar, seg segment, info *downloadInfo) error {

	rangeHeader := fmt.Sprintf("bytes=%d-%d", seg.start, seg.end)
	resp, err := doRangeRequest(ctx, sender, cfg, t, u, rangeHeader)
	if err != nil {
		return err
	}
	defer closeResp(resp)

	// Only 206 is safe in segmented mode. A 200 means the server returned the full
	// body for a ranged request; writing it at this segment's offset would corrupt
	// the file, so fail loudly instead.
	if resp.StatusCode != 206 {
		return fmt.Errorf("server did not honour Range (status %d for %s); cannot segment", resp.StatusCode, rangeHeader)
	}

	got, total, ok := responseRange(resp)
	if !ok || got != seg || total != info.total || resp.BodyBytes != seg.end-seg.start+1 {
		return fmt.Errorf("invalid partial response for %s", rangeHeader)
	}
	if downloadCoding(resp.Headers) != info.coding {
		return fmt.Errorf("content encoding changed during download for %s", rangeHeader)
	}
	if singleResponseHeader(resp.Headers, "ETag") != info.etag {
		return fmt.Errorf("representation changed during download")
	}
	r, err := resp.Body.Reader()
	if err != nil {
		return err
	}
	defer r.Close()

	ow := &offsetWriter{f: f, off: seg.start, bar: bar}
	n, err := io.Copy(ow, r)
	if err == nil && n != seg.end-seg.start+1 {
		return io.ErrUnexpectedEOF
	}
	return err
}

// downloadSingle streams the whole resource in one request (used when the
// server does not support ranges or the user requested a single connection).
func downloadSingle(ctx context.Context, sender *rawhttp.Sender, cfg *Config, t *target, u *url.URL,
	outName string, bar *progressBar) error {

	resp, err := doRangeRequest(ctx, sender, cfg, t, u, "")
	if err != nil {
		return err
	}
	defer closeResp(resp)

	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusResetContent, http.StatusPartialContent, http.StatusIMUsed:
		return fmt.Errorf("status %d does not provide a complete download", resp.StatusCode)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("server returned status %d", resp.StatusCode)
	}
	if len(resp.HeaderValues("Content-Range")) > 0 {
		return fmt.Errorf("unexpected Content-Range in full download response")
	}
	return saveDownloadBody(resp, outName, bar)
}

func saveDownloadBody(resp *rawhttp.Response, outName string, bar *progressBar) error {
	r, err := resp.Body.Reader()
	if err != nil {
		return err
	}
	defer r.Close()

	if err := saveDownload(outName, r); err != nil {
		return err
	}
	bar.add(resp.BodyBytes)
	return nil
}

// doRangeRequest builds and sends a GET for the given Range (empty = full body),
// reusing the user's headers, proxy, TLS and protocol options.
func doRangeRequest(ctx context.Context, sender *rawhttp.Sender, cfg *Config, t *target, u *url.URL, rangeHeader string) (*rawhttp.Response, error) {
	rc := cloneConfig(cfg)
	rc.Method = "GET"
	rc.Get = false
	rc.Data = nil
	rc.Forms = nil
	rc.Head = false
	rc.Range = ""
	rc.Headers = dropHeaders(rc.Headers, "range", "content-length", "transfer-encoding", "trailer", "expect")
	if rangeHeader != "" {
		rc.Headers = append(rc.Headers, "Range: "+rangeHeader)
	}

	req, _, err := BuildRequest(rc, t, u)
	if err != nil {
		return nil, err
	}
	opts, err := BuildOptions(rc, t)
	if err != nil {
		return nil, err
	}
	// Downloads consume the payload and headers only.
	opts.OmitHTTP2Raw = true
	resp, err := sender.Do(ctx, req, opts)
	if err != nil {
		if resp != nil {
			err = errors.Join(err, resp.Close())
		}
		return nil, err
	}
	return resp, nil
}

// resolveAndProbe follows redirects (when -L) using lightweight Range probes and
// returns the final target plus its download info. The returned target/URL are
// what every subsequent range/segment request must use.
func resolveAndProbe(ctx context.Context, sender *rawhttp.Sender, cfg *Config, t *target, u *url.URL) (*downloadInfo, *target, *url.URL, error) {
	maxHops := cfg.MaxRedirs
	if maxHops < 0 {
		maxHops = 50
	}
	for hop := 0; ; hop++ {
		resp, err := doRangeRequest(ctx, sender, cfg, t, u, "bytes=0-0")
		if err != nil {
			return nil, nil, nil, err
		}

		if cfg.FollowRedirects && isRedirect(resp.StatusCode) {
			loc, err := redirectLocation(resp)
			if err != nil {
				closeResp(resp)
				return nil, nil, nil, err
			}
			if loc != "" {
				if hop >= maxHops {
					closeResp(resp)
					return nil, nil, nil, errTooManyRedirects
				}
				next, perr := u.Parse(loc)
				closeResp(resp)
				if perr != nil {
					return nil, nil, nil, fmt.Errorf("invalid redirect target %q: %w", loc, perr)
				}
				if next.Hostname() == "" || (next.Scheme != "http" && next.Scheme != "https") {
					return nil, nil, nil, fmt.Errorf("unsupported redirect target %q", next.String())
				}
				nt, nu, terr := parseTarget(next.String())
				if terr != nil {
					return nil, nil, nil, terr
				}
				stripRedirectCredentials(cfg, u, nu)
				t, u = nt, nu
				continue
			}
		}

		info := classifyProbe(resp)
		if info.complete == nil {
			closeResp(resp)
		}
		return info, t, u, nil
	}
}

// classifyProbe extracts size and range support from a probe response. Range
// support is trusted ONLY when the server actually answered the bytes=0-0 probe
// with 206 — a bare Accept-Ranges header is advisory and some servers still
// return a full 200 per range, which would corrupt a segmented download.
func classifyProbe(resp *rawhttp.Response) *downloadInfo {
	info := &downloadInfo{total: -1}

	switch resp.StatusCode {
	case 206:
		r, total, ok := responseRange(resp)
		if ok && r == (segment{0, 0}) && resp.BodyBytes == 1 {
			info.total = total
			if total == 1 {
				// The validated probe already contains the entire representation.
				info.complete = resp
			}
			info.etag = singleResponseHeader(resp.Headers, "ETag")
			info.coding = downloadCoding(resp.Headers)
			info.acceptRanges = strongETag(info.etag)
		}
	default:
		if resp.StatusCode == 200 && len(resp.HeaderValues("Content-Range")) == 0 {
			info.complete = resp
		}
		// 200 (or anything else): the server did not honour our range probe, so we
		// must NOT segment. Use Content-Length only for the progress total.
		if cl := firstHeader(resp.Headers, "Content-Length"); cl != "" {
			if n, err := strconv.ParseInt(strings.TrimSpace(cl), 10, 64); err == nil {
				info.total = n
			}
		}
	}
	return info
}

// Range offsets refer to the coded representation. Compare ordered coding
// names across the probe and segments, allowing equivalent field formatting.
func downloadCoding(headers map[string][]string) string {
	var codings []string
	for token := range strings.SplitSeq(contentEncoding(headers), ",") {
		name := strings.ToLower(strings.Trim(token, " \t"))
		if name != "" && name != "identity" {
			codings = append(codings, name)
		}
	}
	return strings.Join(codings, ",")
}

func singleResponseHeader(headers map[string][]string, name string) string {
	for k, values := range headers {
		if strings.EqualFold(k, name) && len(values) == 1 {
			return values[0]
		}
	}
	return ""
}

func strongETag(v string) bool {
	if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
		return false
	}
	for _, b := range []byte(v[1 : len(v)-1]) {
		if b < 0x21 || b == '"' || b == 0x7f {
			return false
		}
	}
	return true
}

func responseRange(resp *rawhttp.Response) (segment, int64, bool) {
	unit, spec, ok := strings.Cut(singleResponseHeader(resp.Headers, "Content-Range"), " ")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return segment{}, 0, false
	}
	bounds, size, _ := strings.Cut(spec, "/")
	a, b, _ := strings.Cut(bounds, "-")
	parse := func(s string) (int64, bool) {
		n, err := strconv.ParseUint(s, 10, 63)
		return int64(n), err == nil
	}
	start, aok := parse(a)
	end, bok := parse(b)
	total, tok := parse(size)
	return segment{start, end}, total, aok && bok && tok && start <= end && end < total
}

// offsetWriter writes sequential data to a fixed file offset and reports
// progress to the bar.
type offsetWriter struct {
	f   *os.File
	off int64
	bar *progressBar
}

func (w *offsetWriter) Write(p []byte) (int, error) {
	n, err := w.f.WriteAt(p, w.off)
	w.off += int64(n)
	if w.bar != nil {
		w.bar.add(int64(n))
	}
	return n, err
}

// downloadFilename resolves the output path for a download.
func downloadFilename(cfg *Config, u *url.URL) string {
	if cfg.OutputFile != "" && cfg.OutputFile != "-" {
		return cfg.OutputFile
	}
	return remoteName(u.String())
}

func effectiveConnections(info *downloadInfo, parallel int, chunkSize int64) int {
	if !info.acceptRanges || info.total <= 0 {
		return 1
	}
	segments := 1 + (info.total-1)/chunkSize
	return int(min(int64(parallel), segments))
}

func atomicTotal(bar *progressBar) int64 {
	return atomic.LoadInt64(&bar.done)
}

// parseSize parses a human size like "512K", "4M", "1G" or a plain byte count.
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 4 << 20, nil
	}
	mult := int64(1)
	switch last := s[len(s)-1]; last {
	case 'k', 'K':
		mult = 1 << 10
		s = s[:len(s)-1]
	case 'm', 'M':
		mult = 1 << 20
		s = s[:len(s)-1]
	case 'g', 'G':
		mult = 1 << 30
		s = s[:len(s)-1]
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64/mult {
		return 0, fmt.Errorf("invalid chunk size %q", s)
	}
	return n * mult, nil
}
