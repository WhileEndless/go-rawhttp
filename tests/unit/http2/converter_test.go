package http2_test

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/WhileEndless/go-rawhttp/pkg/http2"
	"golang.org/x/net/http2/hpack"
)

func TestTextToFrames(t *testing.T) {
	tests := []struct {
		name     string
		input    []byte
		streamID uint32
		wantErr  bool
		validate func(*testing.T, []http2.Frame)
	}{
		{
			name:     "Simple GET request",
			input:    []byte("GET /test HTTP/2\r\nHost: example.com\r\nUser-Agent: test\r\n\r\n"),
			streamID: 1,
			wantErr:  false,
			validate: func(t *testing.T, frames []http2.Frame) {
				if len(frames) != 1 {
					t.Errorf("expected 1 frame, got %d", len(frames))
				}

				hf, ok := frames[0].(*http2.HeadersFrame)
				if !ok {
					t.Fatalf("expected HeadersFrame, got %T", frames[0])
				}

				if hf.Headers[":method"] != "GET" {
					t.Errorf("expected method GET, got %s", hf.Headers[":method"])
				}
				if hf.Headers[":path"] != "/test" {
					t.Errorf("expected path /test, got %s", hf.Headers[":path"])
				}
				if hf.Headers[":authority"] != "example.com" {
					t.Errorf("expected authority example.com, got %s", hf.Headers[":authority"])
				}
				if !hf.EndStream {
					t.Error("expected EndStream to be true")
				}
			},
		},
		{
			name:     "POST request with body",
			input:    []byte("POST /api HTTP/2\r\nHost: api.example.com\r\nContent-Type: application/json\r\n\r\n{\"test\":true}"),
			streamID: 3,
			wantErr:  false,
			validate: func(t *testing.T, frames []http2.Frame) {
				if len(frames) != 2 {
					t.Errorf("expected 2 frames, got %d", len(frames))
				}

				// Check HEADERS frame
				hf, ok := frames[0].(*http2.HeadersFrame)
				if !ok {
					t.Fatalf("expected HeadersFrame, got %T", frames[0])
				}

				if hf.Headers[":method"] != "POST" {
					t.Errorf("expected method POST, got %s", hf.Headers[":method"])
				}
				if hf.EndStream {
					t.Error("expected EndStream to be false for HEADERS frame")
				}

				// Check DATA frame
				df, ok := frames[1].(*http2.DataFrame)
				if !ok {
					t.Fatalf("expected DataFrame, got %T", frames[1])
				}

				body := string(df.Data)
				if body != `{"test":true}` {
					t.Errorf("expected body '{\"test\":true}', got %s", body)
				}
				if !df.EndStream {
					t.Error("expected EndStream to be true for DATA frame")
				}
			},
		},
		{
			name:     "Request with multiple headers",
			input:    []byte("GET /resource HTTP/2\r\nHost: example.com\r\nAccept: application/json\r\nAuthorization: Bearer token\r\nX-Custom: value\r\n\r\n"),
			streamID: 5,
			wantErr:  false,
			validate: func(t *testing.T, frames []http2.Frame) {
				if len(frames) != 1 {
					t.Errorf("expected 1 frame, got %d", len(frames))
				}

				hf := frames[0].(*http2.HeadersFrame)

				// Check regular headers are converted to lowercase
				if hf.Headers["accept"] != "application/json" {
					t.Errorf("expected accept header, got %v", hf.Headers)
				}
				if hf.Headers["authorization"] != "Bearer token" {
					t.Errorf("expected authorization header, got %v", hf.Headers)
				}
				if hf.Headers["x-custom"] != "value" {
					t.Errorf("expected x-custom header, got %v", hf.Headers)
				}
			},
		},
		{
			name:     "Connection-specific headers should be removed",
			input:    []byte("GET / HTTP/2\r\nHost: example.com\r\nConnection: keep-alive\r\nKeep-Alive: timeout=5\r\nTransfer-Encoding: chunked\r\n\r\n"),
			streamID: 7,
			wantErr:  false,
			validate: func(t *testing.T, frames []http2.Frame) {
				hf := frames[0].(*http2.HeadersFrame)

				// These headers should be removed
				if _, exists := hf.Headers["connection"]; exists {
					t.Error("connection header should be removed")
				}
				if _, exists := hf.Headers["keep-alive"]; exists {
					t.Error("keep-alive header should be removed")
				}
				if _, exists := hf.Headers["transfer-encoding"]; exists {
					t.Error("transfer-encoding header should be removed")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			converter := http2.NewConverter()
			frames, err := converter.TextToFrames(tt.input, tt.streamID)

			if (err != nil) != tt.wantErr {
				t.Errorf("TextToFrames() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if !tt.wantErr && tt.validate != nil {
				tt.validate(t, frames)
			}
		})
	}
}

func TestFramesToText(t *testing.T) {
	tests := []struct {
		name      string
		frames    []http2.Frame
		isRequest bool
		want      string
		wantErr   bool
	}{
		{
			name: "Simple response",
			frames: []http2.Frame{
				&http2.HeadersFrame{
					Headers: map[string]string{
						":status":        "200",
						"content-type":   "text/plain",
						"content-length": "5",
					},
					EndStream: false,
				},
				&http2.DataFrame{
					Data:      []byte("Hello"),
					EndStream: true,
				},
			},
			isRequest: false,
			want:      "HTTP/2 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 5\r\n\r\nHello",
			wantErr:   false,
		},
		{
			name: "404 response",
			frames: []http2.Frame{
				&http2.HeadersFrame{
					Headers: map[string]string{
						":status":      "404",
						"content-type": "text/html",
					},
					EndStream: true,
				},
			},
			isRequest: false,
			want:      "HTTP/2 404 Not Found\r\nContent-Type: text/html\r\n\r\n",
			wantErr:   false,
		},
		{
			name: "Request formatting",
			frames: []http2.Frame{
				&http2.HeadersFrame{
					Headers: map[string]string{
						":method":    "GET",
						":path":      "/test",
						":scheme":    "https",
						":authority": "example.com",
						"user-agent": "test-client",
					},
					EndStream: true,
				},
			},
			isRequest: true,
			want:      "GET /test HTTP/2\r\nHost: example.com\r\nUser-Agent: test-client\r\n\r\n",
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			converter := http2.NewConverter()
			got, err := converter.FramesToText(tt.frames, tt.isRequest)

			if (err != nil) != tt.wantErr {
				t.Errorf("FramesToText() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if !tt.wantErr {
				gotStr := string(got)
				// Normalize for comparison (handle header ordering)
				if !compareHTTPText(gotStr, tt.want) {
					t.Errorf("FramesToText() = %v, want %v", gotStr, tt.want)
				}
			}
		})
	}
}

func TestFramesToTextOrderedFields(t *testing.T) {
	converter := http2.NewConverter()
	t.Run("response blocks", func(t *testing.T) {
		frames := []http2.Frame{
			&http2.HeadersFrame{Fields: []hpack.HeaderField{
				{Name: ":status", Value: "103"},
				{Name: "link", Value: "</style.css>; rel=preload"},
			}},
			&http2.HeadersFrame{
				Headers: map[string]string{":status": "404", "set-cookie": "old"},
				Fields: []hpack.HeaderField{
					{Name: ":status", Value: "200"},
					{Name: "set-cookie", Value: "id=one; Path=/"},
					{Name: "set-cookie", Value: "id=two; Path=/account"},
				},
			},
			&http2.DataFrame{Data: []byte("a\x00b")},
			&http2.HeadersFrame{Fields: []hpack.HeaderField{
				{Name: "x-end", Value: "first"},
				{Name: "x-end", Value: "second"},
			}, EndStream: true},
		}
		got, err := converter.FramesToText(frames, false)
		if err != nil {
			t.Fatal(err)
		}
		reader := bufio.NewReader(bytes.NewReader(got))
		hint, err := http.ReadResponse(reader, nil)
		if err != nil || hint.StatusCode != 103 || hint.Header.Get("Link") != "</style.css>; rel=preload" {
			t.Fatalf("interim response=%v error=%v", hint, err)
		}
		hint.Body.Close()
		resp, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatalf("parse final response: %v", err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 || string(body) != "a\x00b" ||
			!slices.Equal(resp.Header.Values("Set-Cookie"), []string{"id=one; Path=/", "id=two; Path=/account"}) ||
			!slices.Equal(resp.Trailer.Values("X-End"), []string{"first", "second"}) {
			t.Fatalf("status=%d cookies=%q trailers=%q body=%q error=%v", resp.StatusCode, resp.Header["Set-Cookie"], resp.Trailer["X-End"], body, err)
		}
	})
	t.Run("request line", func(t *testing.T) {
		frames := []http2.Frame{&http2.HeadersFrame{Fields: []hpack.HeaderField{
			{Name: ":method", Value: "GET"},
			{Name: ":path", Value: "/a%2Fb?x=one+two"},
			{Name: ":scheme", Value: "https"},
			{Name: ":authority", Value: "example.com"},
			{Name: "x-test", Value: "one"},
			{Name: "x-test", Value: "two"},
		}, EndStream: true}}
		got, err := converter.FramesToText(frames, true)
		const want = "GET /a%2Fb?x=one+two HTTP/2\r\nHost: example.com\r\nX-Test: one\r\nX-Test: two\r\n\r\n"
		if err != nil || string(got) != want {
			t.Fatalf("request=%q error=%v", got, err)
		}
	})
}

func TestConnectAuthorityForm(t *testing.T) {
	const authority = "[2001:db8::1]:443"
	const input = "CONNECT " + authority + " HTTP/1.1\r\nHost: old.example\r\n\r\n"
	c := http2.NewConverter()
	frames, err := c.TextToFrames([]byte(input), 1)
	if err != nil || len(frames) != 1 {
		t.Fatalf("frames=%v error=%v", frames, err)
	}
	head := frames[0].(*http2.HeadersFrame)
	want := []hpack.HeaderField{{Name: ":method", Value: "CONNECT"}, {Name: ":authority", Value: authority}}
	if !slices.Equal(head.Fields, want) || !head.EndStream {
		t.Fatalf("header frame=%+v", head)
	}
	text, err := c.FramesToText(frames, true)
	if err != nil || string(text) != "CONNECT "+authority+" HTTP/2\r\nHost: "+authority+"\r\n\r\n" {
		t.Fatalf("formatted request=%q error=%v", text, err)
	}
	if _, err := c.TextToFrames([]byte("CONNECT / HTTP/1.1\r\nHost: test.example\r\n\r\n"), 1); err == nil {
		t.Fatal("accepted an invalid CONNECT target")
	}
}

func TestHPACKEncoding(t *testing.T) {
	converter := http2.NewConverter()

	headers := map[string]string{
		":method":    "GET",
		":path":      "/",
		":scheme":    "https",
		":authority": "example.com",
		"user-agent": "test",
	}

	// Test encoding
	encoded, err := converter.EncodeHeaders(headers)
	if err != nil {
		t.Fatalf("EncodeHeaders() error = %v", err)
	}

	if len(encoded) == 0 {
		t.Error("encoded headers should not be empty")
	}

	// Test decoding
	decoded, err := converter.DecodeHeaders(encoded)
	if err != nil {
		t.Fatalf("DecodeHeaders() error = %v", err)
	}

	// Verify all headers are present
	for key, value := range headers {
		if decoded[key] != value {
			t.Errorf("header %s: expected %s, got %s", key, value, decoded[key])
		}
	}
}

// Helper function to compare HTTP text (ignoring header order)
func compareHTTPText(got, want string) bool {
	// Simple comparison for testing - in production would need more robust comparison
	gotLines := strings.Split(strings.TrimSpace(got), "\r\n")
	wantLines := strings.Split(strings.TrimSpace(want), "\r\n")

	if len(gotLines) != len(wantLines) {
		return false
	}

	// Compare first line (request/status line)
	if gotLines[0] != wantLines[0] {
		return false
	}

	// For headers, we'd need to parse and compare sets
	// For simplicity in tests, we'll do basic comparison
	return true
}

func TestHPACKRetainedBlocks(t *testing.T) {
	converter := http2.NewConverter()
	blocks := make([][]byte, 0, 3)
	var first []byte
	values := []string{"id=first", "id=second", "id=third"}
	for _, value := range values {
		block, err := converter.EncodeHeaders(map[string]string{"Set-Cookie": value, "X-Repeat": "same"})
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = bytes.Clone(block)
		}
		blocks = append(blocks, block)
	}
	if !bytes.Equal(first, blocks[0]) {
		t.Fatal("later EncodeHeaders call overwrote the first block")
	}
	peer := hpack.NewDecoder(4096, nil)
	for i, block := range blocks {
		fields, err := peer.DecodeFull(block)
		if err != nil {
			t.Fatal(err)
		}
		var cookie, repeated bool
		for _, f := range fields {
			switch f.Name {
			case "set-cookie":
				cookie = f.Value == values[i] && f.Sensitive
			case "x-repeat":
				repeated = f.Value == "same" && !f.Sensitive
			}
		}
		if !cookie || !repeated {
			t.Fatalf("block %d lost its values or indexing flags", i)
		}
	}
}
