package client

import (
	"bytes"
	"net/http"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// The standard decoder checks the decoded body. Also check its original
// delimiters and trailer lines before retaining this wire representation.
func validPipelineChunks(body []byte, declared http.Header) bool {
	for {
		line, rest, ok := bytes.Cut(body, []byte("\r\n"))
		if !ok {
			return false
		}
		n, err := parseChunkSize(string(line))
		if err != nil || n > int64(len(rest)) {
			return false
		}
		body = rest
		if n == 0 {
			break
		}
		body, ok = bytes.CutPrefix(body[int(n):], []byte("\r\n"))
		if !ok {
			return false
		}
	}
	for {
		line, rest, ok := bytes.Cut(body, []byte("\r\n"))
		if !ok {
			return false
		}
		if len(line) == 0 {
			return len(rest) == 0
		}
		name, value, ok := strings.Cut(string(line), ":")
		if !ok || !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidTrailerHeader(name) || !httpguts.ValidHeaderFieldValue(value) {
			return false
		}
		if _, ok := declared[http.CanonicalHeaderKey(name)]; !ok {
			return false
		}
		body = rest
	}
}
