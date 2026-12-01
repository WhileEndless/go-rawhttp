package proxytunnel

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

func TestSOCKS4Reply(t *testing.T) {
	for _, tc := range []struct {
		name            string
		version, status byte
		ok              bool
	}{
		{"accepted", 0, 90, true}, {"wrong version", 4, 90, false}, {"refused", 0, 91, false},
		{"ident unavailable", 0, 92, false}, {"ident mismatch", 0, 93, false}, {"unknown status", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tunnel := []byte{0, 255, 193}
			buf := bytes.NewBuffer(append([]byte{tc.version, tc.status, 0, 80, 127, 0, 0, 1}, tunnel...))
			err := ReadSOCKS4Reply(iotest.OneByteReader(buf))
			if (err == nil) != tc.ok || !bytes.Equal(buf.Bytes(), tunnel) {
				t.Fatalf("reply error %v, remaining %x", err, buf.Bytes())
			}
		})
	}
	if err := ReadSOCKS4Reply(bytes.NewReader([]byte{0, 90, 0})); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short reply: %v", err)
	}
}
