// Package proxytunnel handles the HTTP/1 response that opens a CONNECT tunnel.
package proxytunnel

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

const maxReplyHeaderBytes = 64 << 10

type bufferedConn struct {
	net.Conn
	reader io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// Open consumes proxy response headers and closes the connection on failure.
func Open(conn net.Conn) (net.Conn, error) {
	limited := &io.LimitedReader{R: conn, N: maxReplyHeaderBytes}
	reader := bufio.NewReader(limited)
	head := textproto.NewReader(reader)
	for {
		status, code, err := readReplyHead(head)
		if err != nil {
			conn.Close()
			if err == io.EOF {
				if limited.N == 0 {
					return nil, rawerrors.NewProtocolError("CONNECT response headers exceed 64 KiB", nil)
				}
				err = io.ErrUnexpectedEOF
			}
			return nil, fmt.Errorf("reading CONNECT response: %w", err)
		}
		if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
			continue
		}
		if code < 200 || code >= 300 {
			conn.Close()
			return nil, &rawerrors.ProxyConnectStatusError{StatusCode: code, Status: status}
		}
		// The bytes after the header terminator belong to the tunneled protocol.
		if n := reader.Buffered(); n > 0 {
			prefix, _ := reader.Peek(n)
			return &bufferedConn{conn, io.MultiReader(bytes.NewReader(prefix), conn)}, nil
		}
		return conn, nil
	}
}

// readReplyHead parses only the response head. RFC 9112 defines the end of
// a successful CONNECT head as the start of the tunnel regardless of framing
// fields. A refused tunnel is closed without reading its response body.
func readReplyHead(reader *textproto.Reader) (string, int, error) {
	line, err := reader.ReadLine()
	if err != nil {
		return "", 0, err
	}
	protocol, status, _ := strings.Cut(line, " ")
	if major, _, ok := http.ParseHTTPVersion(protocol); !ok || major != 1 {
		return "", 0, rawerrors.NewProtocolError("expected an HTTP/1 CONNECT response", nil)
	}
	status = strings.TrimLeft(status, " ")
	code, _, _ := strings.Cut(status, " ")
	n, err := strconv.ParseUint(code, 10, 16)
	if err != nil || len(code) != 3 {
		return "", 0, rawerrors.NewProtocolError("invalid CONNECT response status code", nil)
	}
	if _, err := reader.ReadMIMEHeader(); err != nil {
		return "", 0, err
	}
	return status, int(n), nil
}
