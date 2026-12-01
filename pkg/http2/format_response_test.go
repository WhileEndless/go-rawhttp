package http2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httputil"
	"slices"
	"testing"
	"testing/iotest"
	"time"

	wireh2 "golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func TestResponseFrameRetention(t *testing.T) {
	for _, discard := range []bool{false, true} {
		t.Run(fmt.Sprintf("discard=%t", discard), func(t *testing.T) {
			s := &Stream{ID: 1, inbox: newFrameInbox(0, 0, false)}
			s.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}}})
			s.inbox.push(frameEvent{kind: fkData, data: []byte{0, 1}})
			s.inbox.push(frameEvent{kind: fkData, data: []byte{255}, endStream: true})
			resp, err := new(Client).readResponse(context.Background(), new(Connection), s, &Options{DiscardResponseFrames: discard})
			want := 3
			if discard {
				want = 0
			}
			if err != nil || len(resp.Frames) != want || resp.FrameStats.FramesReceived != 3 || !bytes.Equal(resp.Body, []byte{0, 1, 255}) {
				t.Fatalf("response %+v err %v", resp, err)
			}
		})
	}
}

func TestWriteFormattedResponseFailure(t *testing.T) {
	resp := &Response{Status: 200, Body: make([]byte, 1<<20), Trailers: map[string][]string{"x-end": {"ok"}}}
	c := &Client{converter: NewConverter()}
	want := errors.New("storage full")
	if err := c.WriteFormattedResponse(failedDestination{want}, resp); !errors.Is(err, want) {
		t.Fatalf("writer error %v", err)
	}
}

type failedDestination struct{ err error }

func (d failedDestination) Write([]byte) (int, error) { return 0, d.err }

func BenchmarkResponseTextStorage(b *testing.B) {
	resp := &Response{Status: 200, Body: make([]byte, 8<<20)}
	c := &Client{converter: NewConverter()}
	b.Run("byte-slice", func(b *testing.B) {
		for b.Loop() {
			if len(c.FormatResponse(resp)) < len(resp.Body) {
				b.Fatal("short response")
			}
		}
	})
	b.Run("writer", func(b *testing.B) {
		for b.Loop() {
			if err := c.WriteFormattedResponse(io.Discard, resp); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestRetainedDataPaddingAndFlowCredit(t *testing.T) {
	var wire bytes.Buffer
	framer := wireh2.NewFramer(&wire, &wire)
	data := []byte{0, 255, 1}
	if err := framer.WriteDataPadded(3, true, data, make([]byte, 17)); err != nil {
		t.Fatal(err)
	}
	raw, err := framer.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	stream := &Stream{ID: 3, receiveWindow: 65535, inbox: newFrameInbox(0, 0, false)}
	conn := &Connection{Framer: framer, receiveWindow: 65535, Streams: map[uint32]*Stream{3: stream}}
	stream.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}, {Name: "content-length", Value: "3"}}})
	if err := new(Transport).dispatchFrame(conn, raw); err != nil {
		t.Fatal(err)
	}
	resp, err := new(Client).readResponse(context.Background(), conn, stream, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := resp.Frames[1].(*DataFrame)
	if !bytes.Equal(resp.Body, data) || !f.Padded || f.PadLength != 17 || !f.EndStream {
		t.Fatalf("unexpected padded response %v frame %+v", resp.Body, f)
	}
	if wire.Len() != 0 || conn.receiveCredit != 21 || stream.receiveWindow != 65535-21 || conn.receiveWindow != 65535-21 {
		t.Fatalf("terminal DATA wrote %d bytes, pending connection credit %d", wire.Len(), conn.receiveCredit)
	}
}

func TestReceiveCreditAcrossStreams(t *testing.T) {
	var wire bytes.Buffer
	framer := wireh2.NewFramer(&wire, &wire)
	socket, peer := net.Pipe()
	defer socket.Close()
	defer peer.Close()
	stream := &Stream{ID: 3, receiveWindow: 6}
	conn := &Connection{
		Conn: socket, Framer: framer, WindowSize: 6, Streams: map[uint32]*Stream{3: stream},
		receiveWindow: 65535,
	}
	credit := func(id, size uint32, final bool) {
		t.Helper()
		frame := &wireh2.DataFrame{FrameHeader: wireh2.FrameHeader{StreamID: id, Length: size}}
		if final {
			frame.Flags = wireh2.FlagDataEndStream
		}
		if err := conn.chargeReceiveWindow(id, size); err != nil {
			t.Fatal(err)
		}
		if err := conn.returnReceiveCredit(frame); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id, increment uint32) {
		t.Helper()
		frame, err := framer.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		update, ok := frame.(*wireh2.WindowUpdateFrame)
		if !ok || update.StreamID != id || update.Increment != increment {
			t.Fatalf("expected credit %d on %d, got %v", increment, id, frame)
		}
	}
	credit(3, 2, false)
	if wire.Len() != 0 {
		t.Fatal("premature credit")
	}
	credit(3, 1, false)
	if wire.Len() != 0 {
		t.Fatal("returned stream credit before consumption")
	}
	conn.acknowledgeStreamData(context.Background(), stream, 2, nil)
	if wire.Len() != 0 {
		t.Fatal("returned stream credit before batch threshold")
	}
	conn.acknowledgeStreamData(context.Background(), stream, 1, nil)
	check(3, 3)
	if stream.receiveWindow != 6 {
		t.Fatalf("stream credit = %d", stream.receiveWindow)
	}
	credit(3, 3, true)
	for id := uint32(5); id < 5+2*(16384-6); id += 2 {
		credit(id, 1, true)
	}
	check(0, 16384)
	if wire.Len() != 0 || conn.receiveCredit != 0 || conn.receiveWindow != 65535 {
		t.Fatal("unexpected remaining flow credit")
	}
}

func BenchmarkResponseHeaderRetention(b *testing.B) {
	fields := []hpack.HeaderField{{Name: ":status", Value: "200"}, {Name: "set-cookie", Value: "a=1"}}
	for i := 0; i < 128; i++ {
		fields = append(fields, hpack.HeaderField{Name: fmt.Sprintf("x-item-%d", i), Value: "present"})
	}
	fields = append(fields, hpack.HeaderField{Name: "set-cookie", Value: "b=2"})
	ev := frameEvent{kind: fkHeaders, headers: fields, endStream: true}
	for _, discard := range []bool{false, true} {
		b.Run(fmt.Sprintf("discard=%t", discard), func(b *testing.B) {
			s := &Stream{ID: 1, inbox: newFrameInbox(0, 0, false)}
			client, conn := new(Client), new(Connection)
			opts := &Options{DiscardResponseFrames: discard}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s.inbox.push(ev)
				r, err := client.readResponse(context.Background(), conn, s, opts)
				if err != nil || len(r.Headers) != 129 || !slices.Equal(r.Headers["set-cookie"], []string{"a=1", "b=2"}) {
					b.Fatalf("invalid response: %v", err)
				}
				if !discard {
					frame := r.Frames[0].(*HeadersFrame)
					if frame.Headers["set-cookie"] != "b=2" || !slices.Equal(frame.Fields, fields) {
						b.Fatal("changed retained frame")
					}
				}
			}
		})
	}
}

func TestRetainedResponseHeaderPriority(t *testing.T) {
	var wire, block bytes.Buffer
	enc := hpack.NewEncoder(&block)
	for _, field := range []hpack.HeaderField{{Name: ":status", Value: "200"}, {Name: "x-tag", Value: "two"}} {
		if err := enc.WriteField(field); err != nil {
			t.Fatal(err)
		}
	}
	fr := wireh2.NewFramer(&wire, nil)
	if err := fr.WriteHeaders(wireh2.HeadersFrameParam{
		StreamID: 3, EndStream: true, BlockFragment: block.Next(1),
		Priority: wireh2.PriorityParam{StreamDep: 1, Exclusive: true, Weight: 255},
	}); err != nil {
		t.Fatal(err)
	}
	if err := fr.WriteContinuation(3, true, block.Bytes()); err != nil {
		t.Fatal(err)
	}
	direct, err := NewFrameHandler(bytes.NewBuffer(wire.Bytes())).ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	peer := wireh2.NewFramer(nil, &wire)
	peer.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	raw, err := peer.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	stream := &Stream{ID: 3, inbox: newFrameInbox(0, 0, false)}
	conn := &Connection{Streams: map[uint32]*Stream{3: stream}}
	if err := new(Transport).dispatchFrame(conn, raw); err != nil {
		t.Fatal(err)
	}
	resp, err := new(Client).readResponse(context.Background(), conn, stream, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := PriorityParam{StreamDependency: 1, Exclusive: true, Weight: 255}
	for _, f := range []Frame{direct, resp.Frames[0]} {
		h := f.(*HeadersFrame)
		if !h.Flags().Has(wireh2.FlagHeadersPriority) || h.Priority == nil || *h.Priority != want {
			t.Fatalf("stream %d priority %+v, flags %v", h.StreamID(), h.Priority, h.Flags())
		}
	}
}

func TestHeaderBudgetIsolatedStreams(t *testing.T) {
	var wire, resets, block bytes.Buffer
	writer := wireh2.NewFramer(&wire, nil)
	encoder := hpack.NewEncoder(&block)
	for _, id := range []uint32{1, 3} {
		block.Reset()
		fields := []hpack.HeaderField{{Name: ":status", Value: "200"}, {Name: "x-shared", Value: "value"}}
		if id == 1 {
			fields = append(fields, hpack.HeaderField{Name: "set-cookie", Value: "a=1"})
		}
		for _, field := range fields {
			if err := encoder.WriteField(field); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.WriteHeaders(wireh2.HeadersFrameParam{StreamID: id, EndHeaders: true, EndStream: true, BlockFragment: block.Bytes()}); err != nil {
			t.Fatal(err)
		}
	}
	reader := wireh2.NewFramer(&resets, &wire)
	reader.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	reader.MaxHeaderListSize = 100
	large := &Stream{ID: 1, inbox: newFrameInbox(0, 0, false)}
	small := &Stream{ID: 3, inbox: newFrameInbox(0, 0, false)}
	conn := &Connection{Framer: reader, Streams: map[uint32]*Stream{1: large, 3: small}}
	for range 2 {
		frame, err := reader.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		if err := new(Transport).dispatchFrame(conn, frame); err != nil {
			t.Fatalf("connection failed: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := new(Client).readResponse(ctx, conn, large, nil)
	var se wireh2.StreamError
	if !errors.As(err, &se) || se.StreamID != 1 || se.Code != wireh2.ErrCodeProtocol {
		t.Fatalf("oversized stream: %v", err)
	}
	ok, err := new(Client).readResponse(ctx, conn, small, nil)
	if err != nil || ok.Status != 200 || !slices.Equal(ok.Headers["x-shared"], []string{"value"}) {
		t.Fatalf("other stream: %+v, %v", ok, err)
	}
	f, err := wireh2.NewFramer(nil, &resets).ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	rst, valid := f.(*wireh2.RSTStreamFrame)
	if !valid || rst.StreamID != 1 || rst.ErrCode != se.Code || resets.Len() != 0 {
		t.Fatalf("unexpected reset: %v", f)
	}
}

func TestWriteResponseFromInterruptedSource(t *testing.T) {
	for _, trailers := range []bool{false, true} {
		t.Run(fmt.Sprintf("trailers=%t", trailers), func(t *testing.T) {
			c := &Client{converter: NewConverter()}
			resp := &Response{Status: 200}
			if trailers {
				resp.Trailers = map[string][]string{"x-end": {"complete"}}
			}
			readErr := errors.New("source interrupted")
			for _, size := range []int{13, 65549} {
				prefix := bytes.Repeat([]byte{0xff}, size)
				src := io.MultiReader(bytes.NewReader(prefix), iotest.ErrReader(readErr))
				var output bytes.Buffer
				if err := c.WriteResponseFrom(&output, resp, src); !errors.Is(err, readErr) {
					t.Fatalf("lost source error: %v", err)
				}
				header, body, ok := bytes.Cut(output.Bytes(), []byte("\r\n\r\n"))
				if !ok || !bytes.HasPrefix(header, []byte("HTTP/")) {
					t.Fatalf("missing response head for %d bytes", size)
				}
				if trailers {
					var err error
					body, err = io.ReadAll(httputil.NewChunkedReader(bytes.NewReader(body)))
					if !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Fatalf("incomplete chunked message: %v", err)
					}
				}
				if !bytes.Equal(body, prefix) {
					t.Fatalf("formatted %d of %d bytes", len(body), size)
				}
			}
			writeErr := errors.New("destination unavailable")
			src := io.MultiReader(bytes.NewReader([]byte("prefix")), iotest.ErrReader(readErr))
			err := c.WriteResponseFrom(failedDestination{writeErr}, resp, src)
			if !errors.Is(err, readErr) || !errors.Is(err, writeErr) {
				t.Fatalf("missing write or read failure: %v", err)
			}
		})
	}
}
