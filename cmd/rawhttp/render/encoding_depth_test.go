package render

import (
	"bytes"
	"compress/gzip"
	"io"
	"strings"
	"testing"
)

func TestContentCodingDepth(t *testing.T) {
	payload := []byte{0, 255, 42}
	wire := payload
	for i := 0; i < maxContentCodings; i++ {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		if _, err := w.Write(wire); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		wire = buf.Bytes()
	}
	header := strings.Repeat("identity, GZip,", maxContentCodings)
	got, err := io.ReadAll(DecompressStream(bytes.NewReader(wire), header))
	if err != nil || !bytes.Equal(got, payload) || !bytes.Equal(Decompress(wire, header, 4096), payload) {
		t.Fatalf("decode at limit: %x, %v", got, err)
	}
	header += "br"
	source := bytes.NewReader(wire)
	got, err = io.ReadAll(DecompressStream(source, header))
	if err == nil || len(got) != 0 || source.Len() != len(wire) {
		t.Fatalf("depth failure: bytes=%d remaining=%d error=%v", len(got), source.Len(), err)
	}
	if !bytes.Equal(Decompress(wire, header, 4096), wire) {
		t.Fatal("buffered decoder discarded input")
	}
	if DecompressStream(source, header+",unknown") != source {
		t.Fatal("unknown coding should preserve source")
	}
}

func TestBufferedDecodeSizeBoundary(t *testing.T) {
	payload := bytes.Repeat([]byte("abcd"), 256)
	var encoded bytes.Buffer
	w := gzip.NewWriter(&encoded)
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	wire := encoded.Bytes()
	for _, delta := range []int{-1, 0, 1} {
		want := payload
		if delta < 0 {
			want = wire
		}
		got := Decompress(wire, "gzip", int64(len(payload)+delta))
		if !bytes.Equal(got, want) {
			t.Errorf("limit %d: got %d bytes, want %d", len(payload)+delta, len(got), len(want))
		}
	}
	truncated := wire[:len(wire)-1]
	if got := Decompress(truncated, "gzip", int64(len(payload))); !bytes.Equal(got, truncated) {
		t.Errorf("missing gzip footer at exact output limit: got %d bytes", len(got))
	}
}
