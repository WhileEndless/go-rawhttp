package client

import (
	"net/http"
	"testing"
)

func TestPipelineChunkBoundaries(t *testing.T) {
	trailers := http.Header{"X-End": nil}
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"empty", "0\r\n\r\n", true},
		{"extensions", "1;one; two=token; three=\"quoted; \\\"value\\\"\"\r\nA\r\n00\r\nx-End: yes\r\n\r\n", true},
		{"binary delimiter", "2\r\n\r\n\r\n0\r\n\r\n", true},
		{"missing terminator", "1\r\nA\r\n0\r\n", false},
		{"short data", "3\r\nA", false},
		{"too large", "FFFFFFFFFFFFFFFFF\r\n", false},
		{"trailing data", "0\r\n\r\nX", false},
		{"undeclared trailer", "0\r\nX-Other: no\r\n\r\n", false},
		{"open quote", "1;name=\"unfinished\r\nA\r\n0\r\n\r\n", false},
		{"empty extension", "1;\r\nA\r\n0\r\n\r\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validPipelineChunks([]byte(tc.body), trailers); got != tc.valid {
				t.Fatalf("got %t want %t", got, tc.valid)
			}
		})
	}
}
