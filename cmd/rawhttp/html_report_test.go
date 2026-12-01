package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	raw "github.com/WhileEndless/go-rawhttp"
)

func TestHTMLRequestSizeLimit(t *testing.T) {
	const limit = 1024
	for _, proto := range []string{"HTTP/1.1", "HTTP/2"} {
		for _, size := range []int{limit, limit + 1, 1 << 20} {
			t.Run(fmt.Sprintf("%s/%d", proto, size), func(t *testing.T) {
				cfg := &Config{MaxRenderSize: limit, HTMLOut: filepath.Join(t.TempDir(), "report.html"), Silent: true}
				payload := bytes.Repeat([]byte("x"), size)
				res := &result{reqHead: []string{"POST / HTTP/1.1", "Host: localhost", "Content-Type: text/plain"}, reqBody: payload, resp: &raw.Response{HTTPVersion: proto, StatusCode: 200}}
				if rc := emitHTMLReport(cfg, res, nil); rc != 0 {
					t.Fatal(rc)
				}
				report, err := os.ReadFile(cfg.HTMLOut)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("report size %d", len(report))
				included := size <= limit
				for _, probe := range []struct {
					marker string
					want   bool
				}{
					{"Copy HTTP/1.1", included},
					{"Copy HTTP/2", included && proto == "HTTP/2"},
					{"too large to render", !included},
					{string(payload[:32]), included},
				} {
					if bytes.Contains(report, []byte(probe.marker)) != probe.want {
						t.Errorf("marker %q should be present: %t", probe.marker, probe.want)
					}
				}
			})
		}
	}
}
