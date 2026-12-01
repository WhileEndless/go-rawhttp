package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestCLIStaleRetry(t *testing.T) {
	for _, disable := range []bool{false, true} {
		t.Run(fmt.Sprintf("disable=%t", disable), func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/" {
					http.Redirect(w, r, "/next", http.StatusFound)
					return
				}
				if attempts.Add(1) == 1 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
					return
				}
				fmt.Fprint(w, "ok")
			}))
			defer server.Close()
			args := []string{"-s", "-L", "--reuse", "--http1.1", "-m", "3", "-o", filepath.Join(t.TempDir(), "out")}
			if disable {
				args = append(args, "--no-stale-retry")
			}
			code := run(append(args, server.URL))
			if disable && (code == 0 || attempts.Load() != 1) || !disable && (code != 0 || attempts.Load() != 2) {
				t.Fatalf("exit=%d requests to redirected resource=%d", code, attempts.Load())
			}
		})
	}
}
