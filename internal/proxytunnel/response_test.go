package proxytunnel

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

func TestOpenPreservesTunnelBytes(t *testing.T) {
	const prefix = "HTTP/1.1 103 Early Hints\r\n\r\nHTTP/1.1 200 Established\r\nX-Fill: "
	const end = "\r\n\r\n"
	payload := bytes.Repeat([]byte{0, 255, '\r', '\n', 'x'}, maxReplyHeaderBytes/4)
	for _, tc := range []struct {
		name string
		size int
	}{
		{"read ahead", 256},
		{"exact header limit", maxReplyHeaderBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := prefix + strings.Repeat("x", tc.size-len(prefix)-len(end)) + end + string(payload)
			conn := pipeReply(t, reply)
			tunnel, err := Open(conn)
			if err != nil {
				t.Fatal(err)
			}
			defer tunnel.Close()
			got, err := io.ReadAll(tunnel)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("tunnel read %d of %d exact bytes, error %v", len(got), len(payload), err)
			}
		})
	}
}

func TestOpenRejectsIncompleteReply(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		protocolErr bool
	}{
		{"missing terminator", "HTTP/1.1 200 Established\r\nVia: 1.1 fixture\r\n", false},
		{"over limit", "HTTP/1.1 103 Early Hints\r\n\r\nHTTP/1.1 200 Established\r\nX-Fill: " +
			strings.Repeat("x", maxReplyHeaderBytes) + "\r\n\r\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := pipeReply(t, tc.reply)
			tunnel, err := Open(conn)
			if tunnel != nil {
				tunnel.Close()
				t.Fatal("unexpected open tunnel")
			}
			if tc.protocolErr {
				if rawerrors.GetErrorType(err) != rawerrors.ErrorTypeProtocol {
					t.Fatalf("want protocol error, got %v", err)
				}
			} else if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("want unexpected EOF, got %v", err)
			}
			if _, err := conn.Write([]byte("probe")); !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("failed tunnel wasn't closed: %v", err)
			}
		})
	}
}

func pipeReply(t *testing.T, reply string) net.Conn {
	t.Helper()
	client, peer := net.Pipe()
	if err := client.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer peer.Close()
		io.WriteString(peer, reply)
	}()
	t.Cleanup(func() {
		client.Close()
		<-done
	})
	return client
}
