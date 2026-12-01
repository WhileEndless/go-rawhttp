package http2

import (
	"bytes"
	"strings"
	"testing"
)

func TestHTTP2RequestTrailerRoundTrip(t *testing.T) {
	c := NewConverter()
	request := []byte("POST /coded%2Fpath? HTTP/1.1\r\nHost: localhost\r\nConnection: x-hop\r\nX-Hop: hop\r\nTE: trailers\r\nTransfer-Encoding: chunked\r\nTrailer: X-End\r\n\r\n3\r\na\x00b\r\n0\r\nX-End: one\r\nX-End: two\r\n\r\n")
	frames, err := c.TextToFrames(request, 1)
	if err != nil {
		t.Fatal(err)
	}
	head := frames[0].(*HeadersFrame)
	if head.EndStream || head.Headers["x-hop"] != "" || head.Headers["te"] != "trailers" || frames[1].(*DataFrame).EndStream || !frames[2].(*HeadersFrame).EndStream {
		t.Fatal("unexpected frames", frames)
	}
	text, err := c.FramesToText(frames, true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.ParseHTTP11Request(text)
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != "/coded%2Fpath?" || got.Authority != "localhost" || !bytes.Equal(got.Body, []byte{'a', 0, 'b'}) || len(got.Trailers) != 2 || got.Trailers[0].Value != "one" || got.Trailers[1].Value != "two" {
		t.Fatalf("decoded request %+v", got)
	}
}

func TestHTTP2RejectInvalidChunkedUpload(t *testing.T) {
	head := "POST / HTTP/1.1\r\nHost: localhost\r\nTransfer-Encoding: chunked\r\n\r\n"
	for _, input := range []string{head + "3\r\nab", head + "0\r\n", head + "0\r\n\r\nextra", head + "0\r\nContent-Length: 0\r\n\r\n", strings.Replace(head, "chunked", "gzip", 1)} {
		if _, err := NewConverter().TextToFrames([]byte(input), 1); err == nil {
			t.Fatalf("accepted invalid upload %q", input)
		}
	}
}

func TestAbsoluteTargetPseudoHeaders(t *testing.T) {
	c := NewConverter()
	frames, err := c.TextToFrames([]byte("GET HTTPS://[::1]:8443/p%2f? HTTP/1.1\r\nHost: ignored.test\r\n\r\n"), 1)
	if err != nil {
		t.Fatal(err)
	}
	fields := frames[0].(*HeadersFrame).Headers
	if fields[":scheme"] != "https" || fields[":authority"] != "[::1]:8443" || fields[":path"] != "/p%2f?" {
		t.Fatalf("unexpected fields: %v", fields)
	}
	for _, target := range []string{"http://", "http://user@edge.test/", "http://edge.test/#part", "https://edge.test/%zz"} {
		if _, err := c.TextToFrames([]byte("GET "+target+" HTTP/1.1\r\n\r\n"), 1); err == nil {
			t.Errorf("accepted %q", target)
		}
	}
}

func BenchmarkParseUpload8MiB(b *testing.B) {
	const size = 8 << 20
	raw := append([]byte("POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 8388608\r\n\r\n"), make([]byte, size)...)
	c := NewConverter()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req, err := c.parseHTTP11Request(raw, false)
		if err != nil || len(req.Body) != size {
			b.Fatal(err)
		}
	}
}

func TestUploadBodyOwnership(t *testing.T) {
	payload := bytes.Repeat([]byte{0, 255, 13, 10}, 4096)
	for _, padding := range []int{0, 4095, 8192} {
		raw := append([]byte("POST / HTTP/1.1\r\nX-Label: "+strings.Repeat("x", padding)+"\r\n\r\n"), payload...)
		c := NewConverter()
		request, err := c.parseHTTP11Request(raw, false)
		if err != nil || !bytes.Equal(request.Body, payload) || &request.Body[0] != &raw[len(raw)-len(payload)] {
			t.Fatalf("upload slice with %d header padding: %v", padding, err)
		}
		parsed, err := c.ParseHTTP11Request(raw)
		if err != nil {
			t.Fatal(err)
		}
		frames, err := c.TextToFrames(raw, 1)
		if err != nil {
			t.Fatal(err)
		}
		raw[len(raw)-1]++
		if !bytes.Equal(parsed.Body, payload) || !bytes.Equal(frames[1].(*DataFrame).Data, payload) {
			t.Fatal("exported converter retained caller-owned body")
		}
	}
}

func TestConverterSchemeAndApplicationHeader(t *testing.T) {
	for _, tc := range []struct{ target, scheme string }{
		{"/path", "https"},
		{"http://example.test/path", "http"},
	} {
		frames, err := NewConverter().TextToFrames([]byte("GET "+tc.target+" HTTP/1.1\r\nHost: example.test\r\nX-Scheme: application\r\n\r\n"), 1)
		if err != nil {
			t.Fatal(err)
		}
		head := frames[0].(*HeadersFrame)
		if head.Headers[":scheme"] != tc.scheme || head.Headers["x-scheme"] != "application" {
			t.Errorf("target %q fields %v", tc.target, head.Fields)
		}
	}
}
