package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
)

func TestDownloadRangeIntegrity(t *testing.T) {
	const payload = "A\x00BCDEFG"
	for _, mode := range []string{"valid", "offset", "size", "total", "version", "changed coding", "equivalent coding", "no validator", "duplicate probe validator", "duplicate segment validator"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode != "no validator" {
					w.Header().Set("ETag", `"v1"`)
				}
				if mode == "duplicate probe validator" && r.Header.Get("Range") == "bytes=0-0" {
					w.Header().Add("ETag", `"other"`)
				}
				if mode == "equivalent coding" {
					w.Header().Set("Content-Encoding", "x-archive, x-piece")
				}
				rangeValue := r.Header.Get("Range")
				if rangeValue == "" {
					fmt.Fprint(w, payload)
					return
				}
				var start, end int
				if _, err := fmt.Sscanf(rangeValue, "bytes=%d-%d", &start, &end); err != nil {
					t.Error(err)
					return
				}
				body := payload[start : end+1]
				total := len(payload)
				if rangeValue != "bytes=0-0" {
					if r.Header.Get("If-Match") != `"v1"` {
						t.Error("missing version condition")
					}
					switch mode {
					case "offset":
						body = "XX"
						start++
					case "size":
						body = body[:1]
					case "total":
						total++
					case "changed coding":
						w.Header().Set("Content-Encoding", "x-archive")
					case "equivalent coding":
						w.Header().Set("Content-Encoding", "X-Archive")
						w.Header().Add("Content-Encoding", "X-Piece")
					case "version":
						w.Header().Set("ETag", `"v2"`)
					case "duplicate segment validator":
						w.Header().Add("ETag", `"other"`)
					case "no validator", "duplicate probe validator":
						t.Error("unexpected segmented request")
					}
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
				w.WriteHeader(206)
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			out := filepath.Join(t.TempDir(), "out")
			if err := os.WriteFile(out, []byte("previous"), 0600); err != nil {
				t.Fatal(err)
			}
			code := run([]string{"--download", "-s", "-j", "2", "--chunk-size", "2", "-o", out, server.URL})
			got, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			success := mode == "valid" || mode == "equivalent coding" || mode == "no validator" || mode == "duplicate probe validator"
			if success && (code != 0 || string(got) != payload) || !success && (code == 0 || string(got) != "previous") {
				t.Fatalf("exit %d file %q", code, got)
			}
		})
	}
}

func TestDownloadFullProbeOnce(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(r.Body)
		if r.Method != "GET" || len(body) != 0 || err != nil || r.Header.Get("Content-Type") != "" {
			t.Errorf("download request %s body %q err %v", r.Method, body, err)
		}
		io.WriteString(w, "full body")
	}))
	defer server.Close()
	out := filepath.Join(t.TempDir(), "out")
	if rc := run([]string{"--download", "-s", "-j", "3", "--data-urlencode", "unused=field", "-o", out, server.URL}); rc != 0 {
		t.Fatal(rc)
	}
	got, err := os.ReadFile(out)
	if err != nil || string(got) != "full body" || calls.Load() != 1 {
		t.Fatalf("body %q requests %d err %v", got, calls.Load(), err)
	}
}

func TestDownloadInterruptedSegmentCleanup(t *testing.T) {
	for _, protocol := range []string{"--http1.1", "--http2"} {
		modes := []string{"normal"}
		if runtime.GOOS == "linux" {
			modes = append(modes, "unlinked")
		}
		for _, mode := range modes {
			t.Run(protocol+"/"+mode, func(t *testing.T) {
				spillDir, outputDir := t.TempDir(), t.TempDir()
				for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
					t.Setenv(key, spillDir)
				}
				out := filepath.Join(outputDir, "target")
				if err := os.WriteFile(out, []byte("previous"), 0600); err != nil {
					t.Fatal(err)
				}
				const total = 65536
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if (protocol == "--http2") != (r.ProtoMajor == 2) {
						t.Errorf("unexpected protocol %s", r.Proto)
					}
					w.Header().Set("ETag", `"same"`)
					if r.Header.Get("Range") == "bytes=0-0" {
						w.Header().Set("Content-Range", "bytes 0-0/65536")
						w.WriteHeader(206)
						w.Write([]byte{0})
						return
					}
					if r.Header.Get("Range") != "bytes=0-65535" {
						t.Errorf("range %s", r.Header.Get("Range"))
					}
					w.Header().Set("Content-Length", "65536")
					w.Header().Set("Content-Range", "bytes 0-65535/65536")
					w.WriteHeader(206)
					if _, err := w.Write(bytes.Repeat([]byte{0xff}, total/2)); err != nil {
						t.Error(err)
						return
					}
					w.(http.Flusher).Flush()
					deadline := time.Now().Add(3 * time.Second)
					for {
						files, err := filepath.Glob(filepath.Join(spillDir, "rawhttp-buffer-*.tmp"))
						if err != nil {
							t.Error(err)
							return
						}
						if len(files) > 0 {
							if mode == "unlinked" {
								if err := os.Remove(files[0]); err != nil {
									t.Error(err)
								}
							}
							break
						}
						if time.Now().After(deadline) {
							t.Error("response did not spill before interruption")
							return
						}
						time.Sleep(5 * time.Millisecond)
					}
					panic(http.ErrAbortHandler)
				}))
				server.EnableHTTP2 = true
				server.StartTLS()
				defer server.Close()
				log, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
				if err != nil {
					t.Fatal(err)
				}
				previous := os.Stderr
				os.Stderr = log
				defer func() { os.Stderr = previous; log.Close() }()
				code := run([]string{"--download", "-s", "-k", protocol, "-m", "5", "--body-mem-limit", "1K", "-j", "2", "--chunk-size", "64K", "-o", out, server.URL})
				diagnostic, err := os.ReadFile(log.Name())
				if err != nil {
					t.Fatal(err)
				}
				if code == 0 || !strings.Contains(string(diagnostic), "incomplete HTTP response") {
					t.Fatalf("exit %d diagnostic %s", code, diagnostic)
				}
				if mode == "unlinked" && !strings.Contains(string(diagnostic), "removing temp file") {
					t.Errorf("lost cleanup failure: %s", diagnostic)
				}
				got, err := os.ReadFile(out)
				if err != nil || string(got) != "previous" {
					t.Fatalf("destination %q error %v", got, err)
				}
				for _, pattern := range []string{filepath.Join(spillDir, "rawhttp-buffer-*"), filepath.Join(outputDir, ".rawhttp-download-*")} {
					files, err := filepath.Glob(pattern)
					if err != nil || len(files) != 0 {
						t.Fatalf("temporary files %v error %v", files, err)
					}
				}
			})
		}
	}
}

func TestHTTP2DownloadUsesOneBodyStore(t *testing.T) {
	data := bytes.Repeat([]byte{0, 1, 0xff, 10}, 512<<10)
	sum := sha256.Sum256(data)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("protocol %s", r.Proto)
		}
		if r.Header.Get("Range") != "" {
			if r.Header.Get("Range") != "bytes=0-2097151" {
				t.Errorf("Range %q", r.Header.Get("Range"))
			}
			w.Header().Set("Content-Range", "bytes 0-2097151/2097152")
			w.WriteHeader(http.StatusPartialContent)
		}
		if _, err := w.Write(data); err != nil {
			t.Error(err)
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	origin, u, err := parseTarget(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	sender := raw.NewSender()
	defer sender.Close()
	for _, tc := range []struct {
		name, header string
		status       int
	}{{"full", "", 200}, {"segment", "bytes=0-2097151", 206}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
				t.Setenv(key, dir)
			}
			cfg, err := parseFlags([]string{"--download", "--http2", "-k", "--body-mem-limit", "1K", server.URL})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resp, err := doRangeRequest(ctx, sender, cfg, origin, u, tc.header)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Close()
			files, err := filepath.Glob(filepath.Join(dir, "rawhttp-buffer-*.tmp"))
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != 1 || resp.RawBytes != 0 || resp.Body.Path() != files[0] {
				t.Fatalf("spill files %d, raw size %d", len(files), resp.RawBytes)
			}
			reader, err := resp.Body.Reader()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			hash := sha256.New()
			n, err := io.Copy(hash, reader)
			if err != nil || n != int64(len(data)) || !bytes.Equal(hash.Sum(nil), sum[:]) || resp.StatusCode != tc.status {
				t.Fatalf("status %d, payload %d: %v", resp.StatusCode, n, err)
			}
		})
	}
}

func TestDownloadOneSegmentWithParallelWorkers(t *testing.T) {
	const payload = "small\x00file"
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("ETag", `"same"`)
		var start, end int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil || start != 0 || (end != 0 && end != len(payload)-1) {
			t.Errorf("unexpected range %q", r.Header.Get("Range"))
			w.WriteHeader(400)
			return
		}
		if end != 0 && r.Header.Get("If-Match") != `"same"` {
			t.Error("missing range validator")
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(206)
		io.WriteString(w, payload[start:end+1])
	}))
	defer server.Close()
	dir := t.TempDir()
	log, err := os.Create(filepath.Join(dir, "download.log"))
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stderr
	os.Stderr = log
	defer func() { os.Stderr = prev; log.Close() }()
	output := filepath.Join(dir, "out")
	rc := run([]string{"--download", "-k", "--no-progress", "-j", "128", "--chunk-size", "1M", "-o", output, server.URL})
	got, err := os.ReadFile(output)
	if err != nil || rc != 0 || calls.Load() != 2 || string(got) != payload {
		t.Fatalf("exit=%d requests=%d bytes=%q err=%v", rc, calls.Load(), got, err)
	}
	report, err := os.ReadFile(log.Name())
	if err != nil || !strings.Contains(string(report), "Connections: 1\n") {
		t.Fatalf("download report %q err=%v", report, err)
	}
}

func TestDownloadSingleByteProbe(t *testing.T) {
	for _, proto := range []string{"--http1.1", "--http2"} {
		t.Run(proto, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if (r.ProtoMajor == 2) != (proto == "--http2") || r.Header.Get("Range") != "bytes=0-0" {
					t.Errorf("unexpected probe %s %q", r.Proto, r.Header.Get("Range"))
				}
				w.Header().Set("Content-Range", "bytes 0-0/1")
				w.WriteHeader(206)
				w.Write([]byte{0xff})
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			out := filepath.Join(t.TempDir(), "out")
			rc := run([]string{"--download", proto, "-k", "-s", "-j", "8", "-o", out, server.URL})
			got, err := os.ReadFile(out)
			if err != nil || rc != 0 || calls.Load() != 1 || !bytes.Equal(got, []byte{0xff}) {
				t.Fatalf("exit=%d requests=%d bytes=%x err=%v", rc, calls.Load(), got, err)
			}
		})
	}
}

func TestDownloadWorkerLimit(t *testing.T) {
	for _, tc := range []struct {
		size, chunk int64
		want        int
	}{
		{8, 4, 2}, {9, 4, 3}, {7, 1, 4}, {math.MaxInt64, math.MaxInt64 - 1, 2},
	} {
		if got := effectiveConnections(&downloadInfo{acceptRanges: true, total: tc.size}, 4, tc.chunk); got != tc.want {
			t.Errorf("size=%d chunk=%d workers=%d want=%d", tc.size, tc.chunk, got, tc.want)
		}
	}
}

func TestDownloadRejectsInconsistentSingleByteProbe(t *testing.T) {
	var probes, full atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			probes.Add(1)
			w.Header().Set("Content-Range", "bytes 0-0/1")
			w.WriteHeader(206)
			io.WriteString(w, "xx")
			return
		}
		full.Add(1)
		io.WriteString(w, "correct")
	}))
	defer server.Close()
	out := filepath.Join(t.TempDir(), "out")
	code := run([]string{"--download", "-s", "-j", "4", "-o", out, server.URL})
	got, err := os.ReadFile(out)
	if code != 0 || err != nil || string(got) != "correct" || probes.Load() != 1 || full.Load() != 1 {
		t.Fatalf("exit=%d probes=%d full=%d file=%q err=%v", code, probes.Load(), full.Load(), got, err)
	}
}

func TestDownloadAmbiguousFullResponse(t *testing.T) {
	for _, protocol := range []string{"--http1.1", "--http2"} {
		for _, validFull := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/validFull=%t", protocol, validFull), func(t *testing.T) {
				var probes, full atomic.Int32
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if (r.ProtoMajor == 2) != (protocol == "--http2") {
						t.Error("unexpected protocol")
					}
					if r.Header.Get("Range") != "" {
						probes.Add(1)
					} else {
						full.Add(1)
						if validFull {
							io.WriteString(w, "whole file")
							return
						}
					}
					w.Header().Add("Content-Range", "")
					w.Header().Add("Content-Range", "bytes 0-0/10")
					io.WriteString(w, "w")
				}))
				server.EnableHTTP2 = true
				server.StartTLS()
				defer server.Close()
				out := filepath.Join(t.TempDir(), "out")
				if err := os.WriteFile(out, []byte("previous"), 0600); err != nil {
					t.Fatal(err)
				}
				code := run([]string{protocol, "-k", "--download", "-s", "-o", out, server.URL})
				got, err := os.ReadFile(out)
				want, wantCode := "previous", exitGenericError
				if validFull {
					want, wantCode = "whole file", exitOK
				}
				if err != nil || string(got) != want || code != wantCode || probes.Load() != 1 || full.Load() != 1 {
					t.Fatalf("file %q exit %d probes %d full %d err %v", got, code, probes.Load(), full.Load(), err)
				}
			})
		}
	}
}

func TestDownloadWithoutRepresentation(t *testing.T) {
	for _, protocol := range []string{"--http1.1", "--http2"} {
		for _, status := range []int{200, 204, 205, 226} {
			t.Run(fmt.Sprintf("%s/%d", protocol, status), func(t *testing.T) {
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Range") != "" {
						w.Header().Set("Content-Range", "bytes */0")
						w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
						return
					}
					if (r.ProtoMajor == 2) != (protocol == "--http2") {
						t.Error("unexpected protocol")
					}
					w.WriteHeader(status)
					if status == 226 {
						io.WriteString(w, "delta bytes")
					}
				}))
				server.EnableHTTP2 = true
				server.StartTLS()
				defer server.Close()
				out := filepath.Join(t.TempDir(), "file")
				if err := os.WriteFile(out, []byte("previous"), 0600); err != nil {
					t.Fatal(err)
				}
				code := run([]string{protocol, "-k", "--download", "-s", "-o", out, server.URL})
				got, err := os.ReadFile(out)
				wantCode, want := exitGenericError, "previous"
				if status == 200 {
					wantCode, want = exitOK, ""
				}
				if err != nil || code != wantCode || string(got) != want {
					t.Fatalf("exit %d, file %q, read error %v", code, got, err)
				}
			})
		}
	}
}
