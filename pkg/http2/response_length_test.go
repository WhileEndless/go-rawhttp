package http2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func TestHTTP2ResponseLength(t *testing.T) {
	for _, tc := range []struct {
		name, method, status string
		lengths              []string
		data                 string
		trailers, valid      bool
	}{
		{"exact", "GET", "200", []string{"3"}, "a\x00b", false, true},
		{"short", "GET", "200", []string{"4"}, "abc", false, false},
		{"long", "GET", "200", []string{"2"}, "abc", false, false},
		{"empty", "GET", "200", []string{"1"}, "", false, false},
		{"trailers", "GET", "200", []string{"4"}, "abc", true, false},
		{"unknown", "GET", "200", nil, "abc", true, true},
		{"duplicate identical", "GET", "200", []string{"3", "3"}, "abc", false, true},
		{"combined identical", "GET", "200", []string{"003, 3"}, "abc", false, true},
		{"duplicate conflicting", "GET", "200", []string{"2", "3"}, "", false, false},
		{"invalid", "GET", "200", []string{"+3"}, "", false, false},
		{"head", "HEAD", "200", []string{"12345678901234567890123456"}, "", false, true},
		{"head with data", "HEAD", "200", nil, "abc", false, false},
		{"not modified", "GET", "304", []string{"42"}, "", false, true},
		{"no content", "GET", "204", nil, "abc", false, false},
		{"reset content", "GET", "205", nil, "abc", false, false},
		{"connect tunnel data", "CONNECT", "200", []string{"invalid"}, "a\x00b", false, true},
		{"connect refusal invalid length", "CONNECT", "403", []string{"invalid"}, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Stream{ID: 1, Request: &Request{Method: tc.method}, inbox: newFrameInbox(0, 0, false)}
			fields := []hpack.HeaderField{{Name: ":status", Value: tc.status}}
			for _, length := range tc.lengths {
				fields = append(fields, hpack.HeaderField{Name: "content-length", Value: length})
			}
			s.inbox.push(frameEvent{kind: fkHeaders, headers: fields, endStream: tc.data == "" && !tc.trailers})
			if tc.data != "" {
				s.inbox.push(frameEvent{kind: fkData, data: []byte(tc.data), endStream: !tc.trailers})
			}
			if tc.trailers {
				s.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: "x-end", Value: "ok"}}, endStream: true})
			}
			var wire bytes.Buffer
			fr := http2.NewFramer(&wire, &wire)
			resp, err := new(Client).readResponse(context.Background(), &Connection{Framer: fr}, s, nil)
			if (err == nil) != tc.valid || resp == nil || string(resp.Body) != tc.data {
				t.Fatalf("response %+v error %v", resp, err)
			}
			short := tc.name == "short" || tc.name == "empty" || tc.name == "trailers"
			if errors.Is(err, io.ErrUnexpectedEOF) != short {
				t.Fatalf("short body=%v, error=%v", short, err)
			}
			if !tc.valid {
				f, err := fr.ReadFrame()
				if err != nil {
					t.Fatal(err)
				}
				rst, ok := f.(*http2.RSTStreamFrame)
				if !ok || rst.StreamID != 1 || rst.ErrCode != http2.ErrCodeProtocol {
					t.Fatalf("unexpected reset %v", f)
				}
			}
		})
	}
}

func TestCaptureMismatchedHTTP2Body(t *testing.T) {
	for _, tc := range []struct {
		name, length, want string
		limit              int64
	}{
		{"overlong", "1", "a\x00b", 0},
		{"invalid field", "invalid", "a\x00b", 0},
		{"short", "5", "a\x00b", 0},
		{"body limit", "1", "a\x00", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Stream{ID: 1, inbox: newFrameInbox(0, 0, false)}
			s.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}, {Name: "content-length", Value: tc.length}}})
			s.inbox.push(frameEvent{kind: fkData, data: []byte("a\x00")})
			s.inbox.push(frameEvent{kind: fkData, data: []byte("b")})
			s.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: "x-end", Value: "observed"}}, endStream: true})
			var wire bytes.Buffer
			conn := &Connection{Framer: http2.NewFramer(&wire, &wire)}
			resp, err := new(Client).readResponse(context.Background(), conn, s, &Options{
				CaptureMismatchedBody: true, MaxResponseBodyBytes: tc.limit,
			})
			if err == nil || resp == nil || string(resp.Body) != tc.want || !resp.Incomplete {
				t.Fatalf("response=%+v, error=%v", resp, err)
			}
			if tc.limit > 0 {
				if !strings.Contains(err.Error(), "expected 1") || len(resp.Trailers) != 0 {
					t.Fatalf("limit did not retain length diagnostic: response=%+v, error=%v", resp, err)
				}
				return
			}
			if !slices.Equal(resp.Trailers["x-end"], []string{"observed"}) || errors.Is(err, io.ErrUnexpectedEOF) != (tc.name == "short") {
				t.Fatalf("trailers=%v, error=%v", resp.Trailers, err)
			}
		})
	}
}

func BenchmarkRepeatedResponseLength(b *testing.B) {
	values := []string{strings.Repeat("003, ", 4096) + "3"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		length, err := expectedBodyLength("GET", 200, values)
		if err != nil || length != "3" {
			b.Fatalf("length %q, error %v", length, err)
		}
	}
}

type payloadRecorder struct {
	bytes.Buffer
	calls int
}

func (w *payloadRecorder) Write(p []byte) (int, error) {
	w.calls++
	return w.Buffer.Write(p)
}

func TestEmptyDataBodyWriter(t *testing.T) {
	for _, length := range []string{"3", "4"} {
		t.Run(length, func(t *testing.T) {
			s := &Stream{ID: 1, Request: &Request{Method: "GET"}, inbox: newFrameInbox(0, 0, false)}
			s.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}, {Name: "content-length", Value: length}}})
			s.inbox.push(frameEvent{kind: fkData})
			s.inbox.push(frameEvent{kind: fkData, data: []byte("a\x00b")})
			s.inbox.push(frameEvent{kind: fkData, padded: true, padLength: 3, endStream: true})

			var wire bytes.Buffer
			var dst payloadRecorder
			conn := &Connection{Framer: http2.NewFramer(&wire, &wire)}
			resp, err := new(Client).readResponse(context.Background(), conn, s, &Options{ResponseBodyWriter: &dst})
			if length == "3" && err != nil || length == "4" && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("length %s, error %v", length, err)
			}
			if dst.calls != 1 || dst.String() != "a\x00b" {
				t.Fatalf("writer received %d calls, data %x", dst.calls, dst.Bytes())
			}
			if resp == nil || len(resp.Frames) != 4 || resp.FrameStats.FramesReceived != 4 {
				t.Fatalf("incomplete frame history: %+v", resp)
			}
			last := resp.Frames[3].(*DataFrame)
			if !last.Padded || last.PadLength != 3 || !last.EndStream || len(last.Data) != 0 {
				t.Fatalf("final frame %+v", last)
			}
		})
	}
}

func TestRejectedLengthFrameHistory(t *testing.T) {
	fields := []hpack.HeaderField{
		{Name: ":status", Value: "200"},
		{Name: "set-cookie", Value: "id=one"},
		{Name: "content-length", Value: "invalid"},
		{Name: "set-cookie", Value: "id=two"},
	}
	for _, discard := range []bool{false, true} {
		t.Run("discard="+strconv.FormatBool(discard), func(t *testing.T) {
			s := &Stream{ID: 1, Request: &Request{Method: "GET"}, inbox: newFrameInbox(0, 0, false)}
			s.inbox.push(frameEvent{kind: fkHeaders, headers: fields, endStream: true})
			var wire bytes.Buffer
			conn := &Connection{Framer: http2.NewFramer(&wire, &wire)}
			resp, err := new(Client).readResponse(context.Background(), conn, s, &Options{DiscardResponseFrames: discard})
			if err == nil || resp == nil || resp.Status != 200 || resp.FrameStats.FramesReceived != 1 ||
				!slices.Equal(resp.Headers["set-cookie"], []string{"id=one", "id=two"}) {
				t.Fatalf("partial response %+v, error %v", resp, err)
			}
			if discard {
				if len(resp.Frames) != 0 {
					t.Fatal("discarded frame retained")
				}
				return
			}
			if len(resp.Frames) != 1 {
				t.Fatalf("frame count %d", len(resp.Frames))
			}
			head, ok := resp.Frames[0].(*HeadersFrame)
			if !ok || !head.EndStream || !slices.Equal(head.Fields, fields) {
				t.Fatalf("recorded headers %+v", head)
			}
		})
	}
}

func TestPeerResetFrameHistory(t *testing.T) {
	const streamID = 3
	const code = http2.ErrCodeCancel
	var wire bytes.Buffer
	if err := http2.NewFramer(&wire, nil).WriteRSTStream(streamID, code); err != nil {
		t.Fatal(err)
	}
	checkReset := func(f Frame) {
		t.Helper()
		if f.Type() != http2.FrameRSTStream || f.StreamID() != streamID || f.Flags() != 0 || !bytes.Equal(f.Payload(), []byte{0, 0, 0, 8}) {
			t.Errorf("reset frame %v stream %d flags %d payload %x", f.Type(), f.StreamID(), f.Flags(), f.Payload())
		}
	}
	f, err := NewFrameHandler(&wire).ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	checkReset(f)
	for _, discard := range []bool{false, true} {
		s := &Stream{ID: streamID, inbox: newFrameInbox(0, 0, false)}
		s.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}}})
		s.inbox.push(frameEvent{kind: fkData, data: []byte("part")})
		s.inbox.push(frameEvent{kind: fkRST, errCode: code})
		resp, err := new(Client).readResponse(context.Background(), &Connection{}, s, &Options{DiscardResponseFrames: discard})
		var reset http2.StreamError
		if !errors.As(err, &reset) || reset.Code != code || reset.StreamID != streamID || resp == nil || string(resp.Body) != "part" || resp.FrameStats.FramesReceived != 3 {
			t.Fatalf("discard %t, partial response %+v, error %v", discard, resp, err)
		}
		if discard {
			if len(resp.Frames) != 0 {
				t.Fatalf("retained %d frames", len(resp.Frames))
			}
		} else {
			if len(resp.Frames) != 3 {
				t.Fatalf("retained %d frames", len(resp.Frames))
			}
			checkReset(resp.Frames[2])
		}
	}
}

func TestResponseRejectsInvalidTrailerFields(t *testing.T) {
	for _, name := range []string{"content-length", ":path", ":status", "upgrade"} {
		t.Run(name, func(t *testing.T) {
			s := &Stream{ID: 1, Request: &Request{Method: "GET"}, inbox: newFrameInbox(0, 0, false)}
			s.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}, {Name: "x-stage", Value: "final"}}})
			s.inbox.push(frameEvent{kind: fkData, data: []byte("abc")})
			s.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: name, Value: ""}, {Name: "x-stage", Value: "trailer"}}, endStream: true})
			var wire bytes.Buffer
			fr := http2.NewFramer(&wire, &wire)
			resp, err := new(Client).readResponse(context.Background(), &Connection{Framer: fr}, s, nil)
			if err == nil || resp == nil || !resp.Incomplete || resp.Status != 200 || string(resp.Body) != "abc" || resp.Trailers != nil || !slices.Equal(resp.Headers["x-stage"], []string{"final"}) {
				t.Fatalf("response %+v, error %v", resp, err)
			}
			f, err := fr.ReadFrame()
			rst, ok := f.(*http2.RSTStreamFrame)
			if err != nil || !ok || rst.StreamID != 1 || rst.ErrCode != http2.ErrCodeProtocol {
				t.Fatalf("reset %v, error %v", f, err)
			}
		})
	}
}

func TestStreamProcessorRejectsInvalidTrailerMaps(t *testing.T) {
	for _, name := range []string{"content-length", ":method", "upgrade"} {
		manager := NewStreamManager(1)
		p := NewStreamProcessor(manager)
		if err := p.ProcessHeadersFrame(&HeadersFrame{StreamId: 1, Headers: map[string]string{":status": "200", "x-stage": "final"}}); err != nil {
			t.Fatal(err)
		}
		err := p.ProcessHeadersFrame(&HeadersFrame{StreamId: 1, EndStream: true, Headers: map[string]string{name: "", "x-stage": "trailer"}})
		stream, _ := manager.GetStream(1)
		if err == nil || stream.Response.Trailers != nil || !slices.Equal(stream.Response.Headers["x-stage"], []string{"final"}) {
			t.Fatalf("field %q, trailers %v, error %v", name, stream.Response.Trailers, err)
		}
	}
}
