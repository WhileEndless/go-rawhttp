package http2_test

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"github.com/WhileEndless/go-rawhttp/pkg/http2"
	gohttp2 "golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func TestRawFrameBuilder(t *testing.T) {
	builder := http2.NewRawFrameBuilder()

	t.Run("BuildDataFrame", func(t *testing.T) {
		payload := []byte("test data")
		frame := builder.BuildFrame(gohttp2.FrameData, gohttp2.FlagDataEndStream, 1, payload)

		// Verify frame structure
		if len(frame) < 9 {
			t.Fatalf("frame too short: %d bytes", len(frame))
		}

		// Check length field (first 3 bytes)
		length := uint32(frame[0])<<16 | uint32(frame[1])<<8 | uint32(frame[2])
		if length != uint32(len(payload)) {
			t.Errorf("expected length %d, got %d", len(payload), length)
		}

		// Check type
		if frame[3] != byte(gohttp2.FrameData) {
			t.Errorf("expected type %d, got %d", gohttp2.FrameData, frame[3])
		}

		// Check flags
		if frame[4] != byte(gohttp2.FlagDataEndStream) {
			t.Errorf("expected flags %d, got %d", gohttp2.FlagDataEndStream, frame[4])
		}

		// Check stream ID
		streamID := (uint32(frame[5])<<24 | uint32(frame[6])<<16 | uint32(frame[7])<<8 | uint32(frame[8])) & 0x7fffffff
		if streamID != 1 {
			t.Errorf("expected stream ID 1, got %d", streamID)
		}

		// Check payload
		if !bytes.Equal(frame[9:], payload) {
			t.Errorf("payload mismatch: expected %v, got %v", payload, frame[9:])
		}
	})

	t.Run("BuildSettingsFrame", func(t *testing.T) {
		settings := map[gohttp2.SettingID]uint32{
			gohttp2.SettingMaxConcurrentStreams: 100,
			gohttp2.SettingInitialWindowSize:    65535,
		}

		frame := builder.BuildSettingsFrame(settings, false)

		// Check frame header
		if frame[3] != byte(gohttp2.FrameSettings) {
			t.Errorf("expected SETTINGS frame type, got %d", frame[3])
		}

		// Stream ID should be 0 for SETTINGS
		streamID := (uint32(frame[5])<<24 | uint32(frame[6])<<16 | uint32(frame[7])<<8 | uint32(frame[8])) & 0x7fffffff
		if streamID != 0 {
			t.Errorf("SETTINGS frame should have stream ID 0, got %d", streamID)
		}

		// Check payload size (6 bytes per setting)
		expectedLen := len(settings) * 6
		length := uint32(frame[0])<<16 | uint32(frame[1])<<8 | uint32(frame[2])
		if length != uint32(expectedLen) {
			t.Errorf("expected payload length %d, got %d", expectedLen, length)
		}
	})

	t.Run("BuildPingFrame", func(t *testing.T) {
		data := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
		frame := builder.BuildPingFrame(data, false)

		// Check frame type
		if frame[3] != byte(gohttp2.FramePing) {
			t.Errorf("expected PING frame type, got %d", frame[3])
		}

		// Check payload (should be exactly 8 bytes)
		length := uint32(frame[0])<<16 | uint32(frame[1])<<8 | uint32(frame[2])
		if length != 8 {
			t.Errorf("PING frame should have 8 byte payload, got %d", length)
		}

		// Check data
		if !bytes.Equal(frame[9:17], data[:]) {
			t.Errorf("PING data mismatch")
		}
	})

	t.Run("BuildWindowUpdateFrame", func(t *testing.T) {
		frame := builder.BuildWindowUpdateFrame(3, 1024)

		// Check frame type
		if frame[3] != byte(gohttp2.FrameWindowUpdate) {
			t.Errorf("expected WINDOW_UPDATE frame type, got %d", frame[3])
		}

		// Check stream ID
		streamID := (uint32(frame[5])<<24 | uint32(frame[6])<<16 | uint32(frame[7])<<8 | uint32(frame[8])) & 0x7fffffff
		if streamID != 3 {
			t.Errorf("expected stream ID 3, got %d", streamID)
		}

		// Check increment value
		increment := (uint32(frame[9])<<24 | uint32(frame[10])<<16 | uint32(frame[11])<<8 | uint32(frame[12])) & 0x7fffffff
		if increment != 1024 {
			t.Errorf("expected increment 1024, got %d", increment)
		}
	})

	t.Run("BuildGoAwayFrame", func(t *testing.T) {
		debugData := []byte("connection error")
		frame := builder.BuildGoAwayFrame(7, uint32(gohttp2.ErrCodeProtocol), debugData)

		// Check frame type
		if frame[3] != byte(gohttp2.FrameGoAway) {
			t.Errorf("expected GOAWAY frame type, got %d", frame[3])
		}

		// Stream ID should be 0 for GOAWAY
		streamID := (uint32(frame[5])<<24 | uint32(frame[6])<<16 | uint32(frame[7])<<8 | uint32(frame[8])) & 0x7fffffff
		if streamID != 0 {
			t.Errorf("GOAWAY frame should have stream ID 0, got %d", streamID)
		}

		// Check last stream ID
		lastStreamID := (uint32(frame[9])<<24 | uint32(frame[10])<<16 | uint32(frame[11])<<8 | uint32(frame[12])) & 0x7fffffff
		if lastStreamID != 7 {
			t.Errorf("expected last stream ID 7, got %d", lastStreamID)
		}

		// Check error code
		errorCode := uint32(frame[13])<<24 | uint32(frame[14])<<16 | uint32(frame[15])<<8 | uint32(frame[16])
		if errorCode != uint32(gohttp2.ErrCodeProtocol) {
			t.Errorf("expected error code %d, got %d", gohttp2.ErrCodeProtocol, errorCode)
		}

		// Check debug data
		if !bytes.Equal(frame[17:], debugData) {
			t.Errorf("debug data mismatch")
		}
	})
}

func TestParseFrame(t *testing.T) {
	builder := http2.NewRawFrameBuilder()

	t.Run("ParseValidFrame", func(t *testing.T) {
		// Build a frame
		payload := []byte("test payload")
		frame := builder.BuildFrame(gohttp2.FrameData, gohttp2.FlagDataEndStream, 5, payload)

		// Parse it back
		header, parsedPayload, err := http2.ParseFrame(frame)
		if err != nil {
			t.Fatalf("ParseFrame() error = %v", err)
		}

		// Verify header
		if header.Type != gohttp2.FrameData {
			t.Errorf("expected type %d, got %d", gohttp2.FrameData, header.Type)
		}
		if header.Flags != gohttp2.FlagDataEndStream {
			t.Errorf("expected flags %d, got %d", gohttp2.FlagDataEndStream, header.Flags)
		}
		if header.StreamID != 5 {
			t.Errorf("expected stream ID 5, got %d", header.StreamID)
		}

		// Verify payload
		if !bytes.Equal(parsedPayload, payload) {
			t.Errorf("payload mismatch: expected %v, got %v", payload, parsedPayload)
		}
	})

	t.Run("ParseInvalidFrame", func(t *testing.T) {
		// Too short frame
		_, _, err := http2.ParseFrame([]byte{1, 2, 3})
		if err == nil {
			t.Error("expected error for short frame")
		}

		// Incomplete frame
		frame := make([]byte, 9)
		frame[0] = 10 // Length = 10
		_, _, err = http2.ParseFrame(frame)
		if err == nil {
			t.Error("expected error for incomplete frame")
		}
	})
}

func TestFrameHandlerReadsRetainedResponse(t *testing.T) {
	var wire, block bytes.Buffer
	peer := gohttp2.NewFramer(&wire, nil)
	fields := []hpack.HeaderField{
		{Name: ":status", Value: "200"},
		{Name: "set-cookie", Value: "first=1", Sensitive: true},
		{Name: "set-cookie", Value: "second=2", Sensitive: true},
	}
	encoder := hpack.NewEncoder(&block)
	for _, field := range fields {
		if err := encoder.WriteField(field); err != nil {
			t.Fatal(err)
		}
	}
	if err := peer.WriteHeaders(gohttp2.HeadersFrameParam{StreamID: 1, BlockFragment: block.Next(2)}); err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteContinuation(1, true, block.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteData(1, false, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteData(1, true, []byte("final")); err != nil {
		t.Fatal(err)
	}
	reader := http2.NewFrameHandler(&wire)
	h, err := reader.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	headers := h.(*http2.HeadersFrame)
	if !slices.Equal(headers.Fields, fields) || headers.Headers["set-cookie"] != "second=2" || !headers.EndHeaders {
		t.Errorf("decoded headers %+v", headers)
	}
	cookies := headers.HeaderValues("Set-Cookie")
	if !slices.Equal(cookies, []string{"first=1", "second=2"}) {
		t.Fatalf("cookies after CONTINUATION: %q", cookies)
	}
	cookies[0] = "changed"
	if headers.Fields[1].Value != "first=1" || headers.HeaderValues("missing") != nil {
		t.Fatal("lookup changed the frame or returned an absent field")
	}
	a, err := reader.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	b, err := reader.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	if string(a.(*http2.DataFrame).Data) != "first" || string(b.(*http2.DataFrame).Data) != "final" {
		t.Fatal("buffered DATA frames changed after reading")
	}
}

func TestHeadersFrameHeaderValues(t *testing.T) {
	frame := http2.HeadersFrame{Headers: map[string]string{"X-Tag": "", "x-tag": "a,b"}}
	if got := frame.HeaderValues("X-TAG"); !slices.Equal(got, []string{"", "a,b"}) {
		t.Fatalf("map-only frame: %q", got)
	}
	frame.Fields = []hpack.HeaderField{{Name: ":status", Value: "204"}}
	if got := frame.HeaderValues("X-Tag"); got != nil {
		t.Fatalf("map overrode ordered fields: %q", got)
	}
}

func TestFrameHandlerWritesOrderedHeaders(t *testing.T) {
	var wire bytes.Buffer
	writer := http2.NewFrameHandler(&wire)
	fields := []hpack.HeaderField{
		{Name: ":status", Value: "200"},
		{Name: "set-cookie", Value: "a=1", Sensitive: true},
		{Name: "x-text", Value: strings.Repeat("abcdef", 8192)},
		{Name: "set-cookie", Value: "b=2", Sensitive: true},
	}
	frame := &http2.HeadersFrame{StreamId: 3, EndHeaders: true, EndStream: true,
		Headers: map[string]string{"set-cookie": "last"}, Fields: fields, PadLength: 17,
		Priority: &http2.PriorityParam{StreamDependency: 1, Exclusive: true, Weight: 12},
	}
	if err := writer.SendFrame(frame); err != nil {
		t.Fatal(err)
	}
	peer := gohttp2.NewFramer(nil, &wire)
	peer.SetMaxReadFrameSize(16384)
	peer.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	f, err := peer.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	got := f.(*gohttp2.MetaHeadersFrame)
	if !slices.Equal(got.Fields, fields) || !got.StreamEnded() || !got.HasPriority() || got.Priority.StreamDep != 1 || !got.Priority.Exclusive || got.Priority.Weight != 12 || !got.Flags.Has(gohttp2.FlagHeadersPadded) || got.HeadersEnded() || wire.Len() != 0 {
		t.Fatalf("incorrect fields or framing: fields=%d flags=%v priority=%+v", len(got.Fields), got.Flags, got.Priority)
	}
}

func TestDataFramePaddingRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name    string
		padding []byte
		data    []byte
	}{
		{"none", nil, []byte{0, 1, 255}},
		{"explicit_zero", []byte{}, []byte{255}},
		{"padding_only", make([]byte, 17), nil},
		{"maximum", make([]byte, 255), []byte{1, 0, 255}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire bytes.Buffer
			peer := gohttp2.NewFramer(&wire, nil)
			if err := peer.WriteDataPadded(3, true, tc.data, tc.padding); err != nil {
				t.Fatal(err)
			}
			expected := bytes.Clone(wire.Bytes())
			h := http2.NewFrameHandler(&wire)
			frame, err := h.ReadFrame()
			if err != nil {
				t.Fatal(err)
			}
			d := frame.(*http2.DataFrame)
			if !bytes.Equal(d.Data, tc.data) || int(d.PadLength) != len(tc.padding) || d.Flags().Has(gohttp2.FlagDataPadded) != (tc.padding != nil) {
				t.Errorf("decoded DATA payload=%x padding=%d flags=%v", d.Data, d.PadLength, d.Flags())
			}
			if err := h.SendFrame(d); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(wire.Bytes(), expected) {
				t.Fatal("re-encoded DATA differs on wire")
			}
		})
	}
}

func TestFrameHandlerRetainsExtensionPayload(t *testing.T) {
	const typ gohttp2.FrameType = 0xec
	var wire bytes.Buffer
	peer := gohttp2.NewFramer(&wire, nil)
	payloads := [][]byte{{0, 255, 0, 42}, {1, 2, 3, 4}, {}}
	for _, payload := range payloads {
		if err := peer.WriteRawFrame(typ, 0xa1, 3, payload); err != nil {
			t.Fatal(err)
		}
	}
	reader := http2.NewFrameHandler(&wire)
	var frames []http2.Frame
	for range payloads {
		f, err := reader.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, f)
	}
	for i, f := range frames {
		if f.Type() != typ || f.Flags() != 0xa1 || f.StreamID() != 3 || !bytes.Equal(f.Payload(), payloads[i]) {
			t.Fatalf("frame %d: type %v flags %x stream %d payload %x", i, f.Type(), f.Flags(), f.StreamID(), f.Payload())
		}
	}
}

func TestFrameHandlerControlPayloads(t *testing.T) {
	var wire bytes.Buffer
	peer := gohttp2.NewFramer(&wire, nil)
	if err := peer.WriteSettings(gohttp2.Setting{ID: 0xb1, Val: 0x89abcdef}, gohttp2.Setting{ID: 0xb1, Val: 0}); err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteSettingsAck(); err != nil {
		t.Fatal(err)
	}
	ping := [8]byte{0, 255, 0, 1, 2, 3, 4, 5}
	if err := peer.WritePing(true, ping); err != nil {
		t.Fatal(err)
	}
	if err := peer.WritePriority(3, gohttp2.PriorityParam{Exclusive: true, StreamDep: 1, Weight: 255}); err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteWindowUpdate(3, 0x1234567); err != nil {
		t.Fatal(err)
	}
	reader := http2.NewFrameHandler(&wire)
	for _, want := range []struct {
		typ    gohttp2.FrameType
		flags  gohttp2.Flags
		stream uint32
		data   []byte
	}{
		{gohttp2.FrameSettings, 0, 0, []byte{0, 0xb1, 0x89, 0xab, 0xcd, 0xef, 0, 0xb1, 0, 0, 0, 0}},
		{gohttp2.FrameSettings, gohttp2.FlagSettingsAck, 0, nil},
		{gohttp2.FramePing, gohttp2.FlagPingAck, 0, ping[:]},
		{gohttp2.FramePriority, 0, 3, []byte{0x80, 0, 0, 1, 255}},
		{gohttp2.FrameWindowUpdate, 0, 3, []byte{1, 0x23, 0x45, 0x67}},
	} {
		f, err := reader.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		if f.Type() != want.typ || f.Flags() != want.flags || f.StreamID() != want.stream || !bytes.Equal(f.Payload(), want.data) {
			t.Errorf("%v flags %v payload %x, want %x", f.Type(), f.Flags(), f.Payload(), want.data)
		}
	}
}

func TestFrameHandlerGoAwayPayload(t *testing.T) {
	var wire bytes.Buffer
	writer := gohttp2.NewFramer(&wire, nil)
	if err := writer.WriteGoAway(0x1234567, 0x89abcdef, []byte{0, 255, 42}); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteGoAway(0, gohttp2.ErrCodeNo, nil); err != nil {
		t.Fatal(err)
	}
	reader := http2.NewFrameHandler(&wire)
	first, err := reader.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	second, err := reader.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	if first.Type() != gohttp2.FrameGoAway || first.StreamID() != 0 || first.Flags() != 0 ||
		!bytes.Equal(first.Payload(), []byte{1, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0, 255, 42}) ||
		!bytes.Equal(second.Payload(), make([]byte, 8)) {
		t.Fatalf("GOAWAY payloads %x and %x", first.Payload(), second.Payload())
	}
}

func TestFrameHandlerPreservesReservedPayloadBits(t *testing.T) {
	var wire bytes.Buffer
	writer := gohttp2.NewFramer(&wire, nil)
	cases := []struct {
		typ  gohttp2.FrameType
		data []byte
	}{
		{gohttp2.FrameGoAway, []byte{0x80, 0, 0, 1, 0, 0, 0, 0, 0xff}},
		{gohttp2.FrameWindowUpdate, []byte{0x80, 0, 0, 2}},
	}
	for _, tc := range cases {
		if err := writer.WriteRawFrame(tc.typ, 0, 0, tc.data); err != nil {
			t.Fatal(err)
		}
	}
	reader := http2.NewFrameHandler(struct {
		io.Reader
		io.Writer
	}{iotest.OneByteReader(&wire), io.Discard})
	for _, tc := range cases {
		frame, err := reader.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(frame.Payload(), tc.data) {
			t.Errorf("%s payload %x, want %x", tc.typ, frame.Payload(), tc.data)
		}
	}
}

func TestFrameHandlerRejectsInvalidWindowIncrement(t *testing.T) {
	var wire bytes.Buffer
	peer := gohttp2.NewFramer(&wire, nil)
	if err := peer.WriteRawFrame(gohttp2.FrameWindowUpdate, 0, 0, []byte{0x80, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	frame, err := http2.NewFrameHandler(&wire).ReadFrame()
	if err != gohttp2.ConnectionError(gohttp2.ErrCodeProtocol) || frame != nil {
		t.Fatalf("zero increment returned frame %v and error %v", frame, err)
	}
}

func TestFrameHandlerMaxReadFrameSize(t *testing.T) {
	const size = 16385
	body := bytes.Repeat([]byte{42}, size)
	for _, limit := range []uint32{size - 1, size} {
		var wire bytes.Buffer
		if err := gohttp2.NewFramer(&wire, nil).WriteData(1, true, body); err != nil {
			t.Fatal(err)
		}
		reader := http2.NewFrameHandler(&wire)
		reader.SetMaxReadFrameSize(limit)
		frame, err := reader.ReadFrame()
		if limit < size {
			if err != gohttp2.ErrFrameTooLarge || frame != nil || wire.Len() != size {
				t.Fatalf("limit %d: frame %T, err %v, unread %d", limit, frame, err, wire.Len())
			}
		} else if err != nil || !bytes.Equal(frame.(*http2.DataFrame).Data, body) {
			t.Fatalf("exact limit: err %v", err)
		}
	}

	var wire bytes.Buffer
	peer := gohttp2.NewFramer(&wire, nil)
	if err := peer.WriteHeaders(gohttp2.HeadersFrameParam{StreamID: 1, BlockFragment: []byte{0x88}}); err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteContinuation(1, true, body); err != nil {
		t.Fatal(err)
	}
	reader := http2.NewFrameHandler(&wire)
	reader.SetMaxReadFrameSize(size - 1)
	if frame, err := reader.ReadFrame(); err != gohttp2.ErrFrameTooLarge || frame != nil || wire.Len() != size {
		t.Fatalf("oversized continuation: frame %T, err %v, unread %d", frame, err, wire.Len())
	}
}

func TestFrameHandlerMaxHeaderListSize(t *testing.T) {
	var block bytes.Buffer
	encoder := hpack.NewEncoder(&block)
	var size uint32
	for _, field := range []hpack.HeaderField{
		{Name: ":status", Value: "200"},
		{Name: "set-cookie", Value: "a=1"},
		{Name: "set-cookie", Value: "a=2"},
	} {
		size += field.Size()
		if err := encoder.WriteField(field); err != nil {
			t.Fatal(err)
		}
	}
	for _, limit := range []uint32{size - 1, size, 0} {
		var wire bytes.Buffer
		peer := gohttp2.NewFramer(&wire, nil)
		if err := peer.WriteHeaders(gohttp2.HeadersFrameParam{StreamID: 1, BlockFragment: block.Bytes()[:1]}); err != nil {
			t.Fatal(err)
		}
		if err := peer.WriteContinuation(1, true, block.Bytes()[1:]); err != nil {
			t.Fatal(err)
		}
		reader := http2.NewFrameHandler(&wire)
		reader.SetMaxHeaderListSize(limit)
		f, err := reader.ReadFrame()
		if limit == size-1 {
			if f != nil || rawerrors.GetErrorType(err) != "protocol" {
				t.Fatalf("limit %d: frame %T error %v", limit, f, err)
			}
		} else if err != nil || !slices.Equal(f.(*http2.HeadersFrame).HeaderValues("Set-Cookie"), []string{"a=1", "a=2"}) {
			t.Fatalf("limit %d: frame %v error %v", limit, f, err)
		}
	}
}
