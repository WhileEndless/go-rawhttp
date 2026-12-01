package proxytunnel

import (
	"testing"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

func TestBuildRequest(t *testing.T) {
	raw, err := BuildRequest("origin.example:443", map[string]string{
		"X-Second": "two",
		"x-first":  " one\t",
	}, "user", "pass", true)
	want := "CONNECT origin.example:443 HTTP/1.1\r\nHost: origin.example:443\r\n" +
		"Connection: keep-alive\r\nX-Second: two\r\nx-first:  one\t\r\nProxy-Authorization: Basic dXNlcjpwYXNz\r\n\r\n"
	if err != nil || raw != want {
		t.Fatalf("request = %q, error = %v", raw, err)
	}

	raw, err = BuildRequest("[::1]:443", map[string]string{
		"connection":          "close",
		"content-length":      "00",
		"host":                "\t[::1]:443 ",
		"proxy-authorization": "Bearer token",
	}, "", "", true)
	want = "CONNECT [::1]:443 HTTP/1.1\r\nconnection: close\r\ncontent-length: 00\r\nhost: \t[::1]:443 \r\n" +
		"proxy-authorization: Bearer token\r\n\r\n"
	if err != nil || raw != want {
		t.Fatalf("request = %q, error = %v", raw, err)
	}
}

func TestBuildRequestRejectsInvalidHeaders(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
		user    string
	}{
		{"name", map[string]string{"invalid name": "value"}, ""},
		{"value", map[string]string{"X-Trace": "value\x00"}, ""},
		{"host mismatch", map[string]string{"Host": "other.example:443"}, ""},
		{"host repetition", map[string]string{"Host": "origin.example:443", "host": "origin.example:443"}, ""},
		{"explicit and generated credentials", map[string]string{"Proxy-Authorization": "Bearer token"}, "user"},
		{"repeated credentials", map[string]string{"Proxy-Authorization": "Bearer token", "proxy-authorization": "Bearer token"}, ""},
		{"nonzero length", map[string]string{"Content-Length": "3"}, ""},
		{"repeated length", map[string]string{"Content-Length": "0", "content-length": "0"}, ""},
		{"transfer coding", map[string]string{"Transfer-Encoding": "chunked"}, ""},
		{"trailers", map[string]string{"Trailer": "X-Trace"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := BuildRequest("origin.example:443", tc.headers, tc.user, "", false)
			if raw != "" || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeValidation {
				t.Fatalf("request = %q, error = %v", raw, err)
			}
		})
	}
}
