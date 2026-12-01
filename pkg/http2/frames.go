package http2

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"slices"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// FrameHandler handles raw HTTP/2 frame operations
type FrameHandler struct {
	framer    *http2.Framer
	input     *frameInput
	converter *Converter
}

// frameInput copies control payloads while the framer parses and validates them.
type frameInput struct {
	reader  io.Reader
	capture *bytes.Buffer
}

func (in *frameInput) Read(p []byte) (int, error) {
	n, err := in.reader.Read(p)
	if in.capture != nil {
		in.capture.Write(p[:n])
	}
	return n, err
}

// NewFrameHandler creates a new frame handler
func NewFrameHandler(rw io.ReadWriter) *FrameHandler {
	converter := NewConverter()
	input := &frameInput{reader: rw}
	framer := http2.NewFramer(rw, input)
	framer.ReadMetaHeaders = converter.decoder
	return &FrameHandler{framer: framer, input: input, converter: converter}
}

// SetMaxReadFrameSize limits the payload size of each inbound frame, including
// CONTINUATION frames. Configure it between reads to match the receive budget.
// Zero accepts only empty frames. The default is the 24-bit protocol maximum.
func (h *FrameHandler) SetMaxReadFrameSize(size uint32) {
	h.framer.SetMaxReadFrameSize(size)
}

// SetMaxHeaderListSize limits decoded field sizes across one HEADERS block
// and its CONTINUATION frames. Zero restores the framer default (16 MiB).
// Configure it between reads.
func (h *FrameHandler) SetMaxHeaderListSize(size uint32) {
	h.framer.MaxHeaderListSize = size
}

// SendFrame sends a single frame
func (h *FrameHandler) SendFrame(frame Frame) error {
	switch f := frame.(type) {
	case *HeadersFrame:
		return h.sendHeadersFrame(f)
	case *DataFrame:
		return h.sendDataFrame(f)
	default:
		return fmt.Errorf("unsupported frame type: %T", frame)
	}
}

// SendFrames sends multiple frames
func (h *FrameHandler) SendFrames(frames []Frame) error {
	for _, frame := range frames {
		if err := h.SendFrame(frame); err != nil {
			return err
		}
	}
	return nil
}

// ReadFrame reads a single frame
func (h *FrameHandler) ReadFrame() (Frame, error) {
	header, err := h.framer.ReadFrameHeader()
	if err != nil {
		return nil, err
	}
	// HEADERS may also consume CONTINUATION frames during HPACK decoding.
	// Both HEADERS and DATA already have dedicated owned representations.
	if header.Type == http2.FrameHeaders || header.Type == http2.FrameData {
		frame, err := h.framer.ReadFrameForHeader(header)
		if err != nil {
			return nil, err
		}
		if f, ok := frame.(*http2.MetaHeadersFrame); ok {
			return h.convertHeadersFrame(f)
		}
		return h.convertDataFrame(frame.(*http2.DataFrame))
	}
	var payload bytes.Buffer
	h.input.capture = &payload
	_, err = h.framer.ReadFrameForHeader(header)
	h.input.capture = nil
	if err != nil {
		return nil, err
	}
	return &GenericFrame{
		frameType: header.Type, streamId: header.StreamID,
		flags: header.Flags, payload: payload.Bytes(),
	}, nil
}

// sendHeadersFrame sends a HEADERS frame
func (h *FrameHandler) sendHeadersFrame(frame *HeadersFrame) error {
	return writeHeaderBlock(h.framer, h.converter.encoder, &h.converter.encBuf, frame, 16384)
}

func writeHeaderBlock(framer *http2.Framer, encoder *hpack.Encoder, buf *bytes.Buffer, frame *HeadersFrame, maxSize int) error {
	buf.Reset()
	if err := encodeHeaderFields(encoder, frame.Fields, frame.Headers); err != nil {
		return fmt.Errorf("failed to encode headers: %w", err)
	}
	firstSize := maxSize
	if frame.Priority != nil {
		firstSize -= 5
	}
	if frame.PadLength > 0 {
		firstSize -= 1 + int(frame.PadLength)
	}
	block := buf.Bytes()
	n := min(firstSize, len(block))
	err := framer.WriteHeaders(http2.HeadersFrameParam{
		StreamID: frame.StreamId, EndStream: frame.EndStream,
		BlockFragment: block[:n], EndHeaders: frame.EndHeaders && n == len(block),
		Priority: convertPriority(frame.Priority), PadLength: frame.PadLength,
	})
	for block = block[n:]; err == nil && len(block) > 0; block = block[n:] {
		n = min(maxSize, len(block))
		err = framer.WriteContinuation(frame.StreamId, frame.EndHeaders && n == len(block), block[:n])
	}
	return err
}

// sendDataFrame sends a DATA frame
func (h *FrameHandler) sendDataFrame(frame *DataFrame) error {
	if err := frame.writeTo(h.framer); err != nil {
		return fmt.Errorf("failed to write data frame: %w", err)
	}
	return nil
}

func (f *DataFrame) writeTo(framer *http2.Framer) error {
	var padding []byte
	if f.Padded || f.PadLength > 0 {
		padding = make([]byte, f.PadLength)
	}
	return framer.WriteDataPadded(f.StreamId, f.EndStream, f.Data, padding)
}

// dataPadding reads the framing overhead after the framer has validated it.
func dataPadding(f *http2.DataFrame) (bool, uint8) {
	if !f.Flags.Has(http2.FlagDataPadded) {
		return false, 0
	}
	return true, uint8(int(f.Length) - len(f.Data()) - 1)
}

// convertHeadersFrame converts http2.HeadersFrame to our HeadersFrame
func (h *FrameHandler) convertHeadersFrame(f *http2.MetaHeadersFrame) (Frame, error) {
	if f.Truncated {
		return nil, headerListLimitError(f.StreamID)
	}
	return &HeadersFrame{
		StreamId:   f.StreamID,
		Fields:     slices.Clone(f.Fields),
		Headers:    headerFieldsToMap(f.Fields),
		EndStream:  f.StreamEnded(),
		EndHeaders: true,
		Priority:   receivedHeaderPriority(f),
	}, nil
}

func headerListLimitError(id uint32) error {
	return rawerrors.NewProtocolError("HTTP/2 header list exceeds configured limit",
		http2.StreamError{StreamID: id, Code: http2.ErrCodeProtocol})
}

func receivedHeaderPriority(f *http2.MetaHeadersFrame) *PriorityParam {
	if !f.HasPriority() {
		return nil
	}
	return &PriorityParam{
		StreamDependency: f.Priority.StreamDep,
		Exclusive:        f.Priority.Exclusive,
		Weight:           f.Priority.Weight,
	}
}

// convertDataFrame converts http2.DataFrame to our DataFrame
func (h *FrameHandler) convertDataFrame(f *http2.DataFrame) (*DataFrame, error) {
	padded, padLength := dataPadding(f)
	data := bytes.Clone(f.Data())

	return &DataFrame{
		StreamId:  f.StreamID,
		Data:      data,
		Padded:    padded,
		PadLength: padLength,
		EndStream: f.StreamEnded(),
	}, nil
}

func receivedResetFrame(id uint32, flags http2.Flags, code http2.ErrCode) *GenericFrame {
	return &GenericFrame{
		frameType: http2.FrameRSTStream,
		streamId:  id,
		flags:     flags,
		payload:   binary.BigEndian.AppendUint32(nil, uint32(code)),
	}
}

// GenericFrame represents a generic HTTP/2 frame
type GenericFrame struct {
	frameType http2.FrameType
	streamId  uint32
	flags     http2.Flags
	payload   []byte
}

func (f *GenericFrame) Type() http2.FrameType { return f.frameType }
func (f *GenericFrame) StreamID() uint32      { return f.streamId }
func (f *GenericFrame) Flags() http2.Flags    { return f.flags }
func (f *GenericFrame) Payload() []byte       { return f.payload }

// RawFrameBuilder builds raw HTTP/2 frames at the byte level
type RawFrameBuilder struct {
	buf bytes.Buffer
}

// NewRawFrameBuilder creates a new raw frame builder
func NewRawFrameBuilder() *RawFrameBuilder {
	return &RawFrameBuilder{}
}

// BuildFrame builds a raw frame from components
func (b *RawFrameBuilder) BuildFrame(frameType http2.FrameType, flags http2.Flags, streamID uint32, payload []byte) []byte {
	b.buf.Reset()

	// Frame header (9 bytes)
	header := make([]byte, 9)

	// Length (24 bits)
	length := uint32(len(payload))
	header[0] = byte(length >> 16)
	header[1] = byte(length >> 8)
	header[2] = byte(length)

	// Type (8 bits)
	header[3] = byte(frameType)

	// Flags (8 bits)
	header[4] = byte(flags)

	// Stream ID (31 bits, R bit = 0)
	binary.BigEndian.PutUint32(header[5:9], streamID&0x7fffffff)

	// Combine header and payload
	b.buf.Write(header)
	if len(payload) > 0 {
		b.buf.Write(payload)
	}

	return b.buf.Bytes()
}

// BuildSettingsFrame builds a SETTINGS frame
func (b *RawFrameBuilder) BuildSettingsFrame(settings map[http2.SettingID]uint32, ack bool) []byte {
	var payload bytes.Buffer

	for id, value := range settings {
		binary.Write(&payload, binary.BigEndian, uint16(id))
		binary.Write(&payload, binary.BigEndian, value)
	}

	flags := http2.Flags(0)
	if ack {
		flags = http2.FlagSettingsAck
	}

	return b.BuildFrame(http2.FrameSettings, flags, 0, payload.Bytes())
}

// BuildPingFrame builds a PING frame
func (b *RawFrameBuilder) BuildPingFrame(data [8]byte, ack bool) []byte {
	flags := http2.Flags(0)
	if ack {
		flags = http2.FlagPingAck
	}

	return b.BuildFrame(http2.FramePing, flags, 0, data[:])
}

// BuildWindowUpdateFrame builds a WINDOW_UPDATE frame
func (b *RawFrameBuilder) BuildWindowUpdateFrame(streamID uint32, increment uint32) []byte {
	payload := make([]byte, 4)
	binary.BigEndian.PutUint32(payload, increment&0x7fffffff)

	return b.BuildFrame(http2.FrameWindowUpdate, 0, streamID, payload)
}

// BuildGoAwayFrame builds a GOAWAY frame
func (b *RawFrameBuilder) BuildGoAwayFrame(lastStreamID uint32, errorCode uint32, debugData []byte) []byte {
	var payload bytes.Buffer

	binary.Write(&payload, binary.BigEndian, lastStreamID&0x7fffffff)
	binary.Write(&payload, binary.BigEndian, errorCode)
	if len(debugData) > 0 {
		payload.Write(debugData)
	}

	return b.BuildFrame(http2.FrameGoAway, 0, 0, payload.Bytes())
}

// ParseFrame parses a raw frame
func ParseFrame(data []byte) (*http2.FrameHeader, []byte, error) {
	if len(data) < 9 {
		return nil, nil, fmt.Errorf("frame too short: %d bytes", len(data))
	}

	// Parse header
	length := uint32(data[0])<<16 | uint32(data[1])<<8 | uint32(data[2])
	frameType := http2.FrameType(data[3])
	flags := http2.Flags(data[4])
	streamID := binary.BigEndian.Uint32(data[5:9]) & 0x7fffffff

	header := &http2.FrameHeader{
		Length:   length,
		Type:     frameType,
		Flags:    flags,
		StreamID: streamID,
	}

	// Extract payload
	if len(data) < int(9+length) {
		return nil, nil, fmt.Errorf("incomplete frame: expected %d bytes, got %d", 9+length, len(data))
	}

	payload := data[9 : 9+length]

	return header, payload, nil
}
