package rawhttp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"

	"github.com/WhileEndless/go-rawhttp/pkg/client"
	"github.com/gorilla/websocket"
)

type WebSocketOptions = client.WebSocketOptions

// DialWebSocket opens a ws or wss session. The caller owns the connection
// after the handshake and should close it when finished.
func (s *Sender) DialWebSocket(ctx context.Context, target string, opts WebSocketOptions) (*websocket.Conn, *http.Response, error) {
	if s.lifetime.Err() != nil {
		return nil, nil, net.ErrClosed
	}
	ctx, release := s.requestContext(ctx)
	defer release()
	conn, resp, err := s.client.DialWebSocket(ctx, target, opts)
	return conn, resp, s.webSocketOpeningError(ctx, err)
}

// ReadWebSocketMessageTo copies one decoded HTTP/1.1 message to dst. A
// positive limit bounds accepted bytes. Zero allows any message size.
// On error the destination may already contain the returned byte count.
func ReadWebSocketMessageTo(conn *websocket.Conn, dst io.Writer, limit int64) (kind int, written int64, err error) {
	return client.ReadWebSocketMessageTo(conn, dst, limit)
}

// ReadWebSocketMessageToContext streams one decoded HTTP/1.1 message. Canceling
// a pending receive closes conn and returns the number of bytes accepted by dst.
// The caller owns interruption of a destination blocked inside Write.
func ReadWebSocketMessageToContext(ctx context.Context, conn *websocket.Conn, dst io.Writer, limit int64) (kind int, written int64, err error) {
	return client.ReadWebSocketMessageToContext(ctx, conn, dst, limit)
}

// WriteWebSocketBinaryFrom streams one HTTP/1.1 binary message from src.
func WriteWebSocketBinaryFrom(conn *websocket.Conn, src io.Reader) (int64, error) {
	return client.WriteWebSocketBinaryFrom(conn, src)
}

// WriteWebSocketBinaryFromContext cancels an active upload by closing conn.
// The caller must arrange to unblock a stalled src.Read.
func WriteWebSocketBinaryFromContext(ctx context.Context, conn *websocket.Conn, src io.Reader) (int64, error) {
	return client.WriteWebSocketBinaryFromContext(ctx, conn, src)
}

// WriteWebSocketMessageFrom streams one HTTP/1.1 text or binary message.
func WriteWebSocketMessageFrom(conn *websocket.Conn, kind int, src io.Reader) (int64, error) {
	return client.WriteWebSocketMessageFrom(conn, kind, src)
}

// WriteWebSocketMessageFromContext streams a message and closes conn if an
// active upload is canceled. The caller owns interruption of a stalled Read.
func WriteWebSocketMessageFromContext(ctx context.Context, conn *websocket.Conn, kind int, src io.Reader) (int64, error) {
	return client.WriteWebSocketMessageFromContext(ctx, conn, kind, src)
}

type HTTP2WebSocket = client.HTTP2WebSocket

// DialHTTP2WebSocket opens an RFC 8441 session on a dedicated HTTP/2
// connection. Close the returned session, or the response body on refusal.
func (s *Sender) DialHTTP2WebSocket(ctx context.Context, target string, opts WebSocketOptions) (*HTTP2WebSocket, *http.Response, error) {
	if s.lifetime.Err() != nil {
		return nil, nil, net.ErrClosed
	}
	ctx, release := s.requestContext(ctx)
	defer release()
	conn, resp, err := s.client.DialHTTP2WebSocket(ctx, target, opts)
	return conn, resp, s.webSocketOpeningError(ctx, err)
}

// Closing the transport can release an opening handshake before the sender's
// asynchronous cancellation callback has run.
func (s *Sender) webSocketOpeningError(ctx context.Context, err error) error {
	if err != nil && s.lifetime.Err() != nil {
		return errors.Join(err, net.ErrClosed, context.Canceled, context.Cause(ctx))
	}
	return err
}
