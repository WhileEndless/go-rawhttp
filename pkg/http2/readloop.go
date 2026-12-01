package http2

import (
	stderrors "errors"
	"io"
	"net"
	"time"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// frameEventKind classifies a dispatched stream event.
type frameEventKind int

const (
	fkHeaders   frameEventKind = iota // decoded HEADERS for the stream
	fkData                            // a copy of a DATA payload
	fkRST                             // RST_STREAM for the stream
	fkStreamErr                       // local receive error confined to this stream
)

// frameEvent is a safe, owned snapshot of a frame routed from the connection's
// single read loop to a waiting request goroutine. DATA payloads and decoded
// headers are copied/owned here because the underlying http2.Framer reuses its
// buffers after each ReadFrame call.
type frameEvent struct {
	kind      frameEventKind
	headers   []hpack.HeaderField
	priority  *PriorityParam
	data      []byte
	padded    bool
	padLength uint8
	flowBytes uint32 // DATA payload and padding charged to flow control
	frames    int
	queueCost int
	endStream bool
	flags     http2.Flags
	errCode   http2.ErrCode
	err       error
}

// touch records connection activity (used for idle/keepalive tracking).
func (c *Connection) touch() {
	c.mu.Lock()
	c.LastActivity = time.Now()
	c.mu.Unlock()
}

// routeEvent delivers events without blocking on an application writer.
func (c *Connection) routeEvent(streamID uint32, ev frameEvent) {
	if streamID == 1 && (ev.endStream || ev.kind == fkRST) {
		c.mu.Lock()
		if c.upgradeStreamOpen {
			c.upgradeStreamOpen = false
			c.notifyStreamWaitersLocked()
		}
		c.mu.Unlock()
	}
	c.mu.RLock()
	s := c.Streams[streamID]
	c.mu.RUnlock()
	if s == nil {
		return
	}
	if ev.kind == fkRST {
		s.stopByPeer()
	}
	select {
	case <-s.rejected:
		return
	case <-s.done:
		return
	case <-c.closedCh:
		return
	default:
	}
	if ev.endStream || ev.kind == fkRST {
		s.endReceive()
	}
	if ev.kind == fkRST {
		ev.err = peerResetError(streamID, ev.errCode, ev.err)
	}
	overflow := s.inbox.push(ev)
	var rejection error
	switch {
	case ev.kind == fkRST:
		rejection = ev.err
	case overflow != nil:
		rejection = overflow
	case ev.kind == fkStreamErr:
		rejection = ev.err
	}
	if rejection != nil {
		c.mu.Lock()
		s.rejectLocked(rejection)
		c.mu.Unlock()
	}
	if overflow != nil {
		c.resetStream(s, http2.ErrCodeCancel, nil)
	}
}

// rejectLocked publishes the terminal cause after previously received bytes
// have been queued. The caller holds the connection mutex.
func (s *Stream) rejectLocked(err error) {
	if s.rejectedErr == nil {
		s.rejectedErr = err
		s.endReceive()
		if s.rejected != nil {
			close(s.rejected)
		}
	}
}

// Only the connection reader processes peer resets and GOAWAY.
func (s *Stream) stopByPeer() {
	if s.peerDone != nil && !writeStopped(s.peerDone) {
		close(s.peerDone)
	}
}

const receiveCreditBatch = 16 << 10

// chargeReceiveWindow accounts for all DATA octets, including padding and
// bytes received after a stream has closed. Only live streams consume their
// own stream window.
func (c *Connection) chargeReceiveWindow(id, size uint32) error {
	if size > c.receiveWindow {
		return http2.ConnectionError(http2.ErrCodeFlowControl)
	}
	c.receiveWindow -= size
	c.mu.Lock()
	defer c.mu.Unlock()
	var window *uint32
	if stream := c.Streams[id]; stream != nil && !stream.receiveEnded.Load() {
		window = &stream.receiveWindow
	} else if id == 1 && c.upgradeStreamOpen {
		window = &c.upgradeWindow
	}
	if window != nil {
		if size > *window {
			return http2.StreamError{StreamID: id, Code: http2.ErrCodeFlowControl}
		}
		*window -= size
	}
	return nil
}

// Return connection credit as frames arrive, so one unread stream does not
// spend the connection window. Ordinary stream credit follows consumption.
func (c *Connection) returnReceiveCredit(f *http2.DataFrame) error {
	c.receiveCredit += f.Length
	var upgradeCredit uint32
	if f.StreamID == 1 && !f.StreamEnded() {
		c.mu.RLock()
		upgrade := c.upgradeStreamOpen
		c.mu.RUnlock()
		if upgrade {
			c.upgradeCredit += f.Length
			if c.upgradeCredit >= c.receiveCreditThreshold() {
				upgradeCredit, c.upgradeCredit = c.upgradeCredit, 0
			}
		}
	}
	if upgradeCredit == 0 && c.receiveCredit < receiveCreditBatch {
		return nil
	}
	err := c.controlWrite("writing HTTP/2 receive credit", 0, nil, func() error {
		if upgradeCredit > 0 {
			if err := c.Framer.WriteWindowUpdate(1, upgradeCredit); err != nil {
				return err
			}
			c.mu.Lock()
			c.upgradeWindow += upgradeCredit
			c.mu.Unlock()
		}
		if c.receiveCredit >= receiveCreditBatch {
			if err := c.Framer.WriteWindowUpdate(0, c.receiveCredit); err != nil {
				return err
			}
			c.receiveWindow += c.receiveCredit
			c.receiveCredit = 0
		}
		return nil
	})
	if err != nil {
		return wrapStaleHTTP2Error("window update", err)
	}
	return nil
}

func (c *Connection) receiveCreditThreshold() uint32 {
	return min(receiveCreditBatch, max(1, uint32(c.WindowSize)/2))
}

// removeConnection evicts a connection from the pool. It only removes the exact
// connection still mapped under its pool key (identity check) so a fresh
// replacement that reused the key during a race is never evicted. It does NOT
// close the socket; the read loop's fail() owns socket teardown.
func (t *Transport) removeConnection(conn *Connection) {
	if conn == nil {
		return
	}
	t.mu.Lock()
	if conn.PoolKey != "" {
		if cur, ok := t.connections[conn.PoolKey]; ok && cur == conn {
			delete(t.connections, conn.PoolKey)
		}
	}
	t.mu.Unlock()
}

// runReadLoop is the single per-connection reader. It owns all reads from the
// Framer, decodes/copies frame contents, and dispatches them to the right stream.
// When it terminates (connection error or GOAWAY drain), it evicts the connection
// from the pool and fails it so every waiting request observes the error.
func (t *Transport) runReadLoop(conn *Connection) {
	// Note: t.wg.Add(1) is performed by the caller (Connect) before starting this
	// goroutine, so Transport.Close() can never observe an Add racing with Wait.
	defer t.wg.Done()

	var termErr error
	for {
		// No read deadline here: an idle pooled connection must be able to block
		// waiting for server frames (GOAWAY/PING) without being torn down. Per-request
		// read timeouts are enforced by the request goroutine, which cancels its stream
		// (or fails a dead reused connection) on timeout.
		conn.Conn.SetReadDeadline(time.Time{})

		f, err := conn.Framer.ReadFrame()
		if err != nil {
			var streamErr http2.StreamError
			if stderrors.As(err, &streamErr) {
				conn.touch()
				conn.routeEvent(streamErr.StreamID, frameEvent{
					kind: fkStreamErr, endStream: true, errCode: streamErr.Code,
					err: rawerrors.NewProtocolError("reading HTTP/2 stream", err),
				})
				continue
			}
			termErr = classifyReadErr(err)
			break
		}
		conn.touch()
		if term := t.dispatchFrame(conn, f); term != nil {
			termErr = term
			break
		}
	}

	t.removeConnection(conn)
	conn.fail(termErr)
	t.mu.Lock()
	delete(t.active, conn)
	t.mu.Unlock()
}

// rejectStreamWindow preserves the queued prefix and immediately tells the
// peer to stop sending on the affected stream.
func (c *Connection) rejectStreamWindow(f *http2.DataFrame, streamErr http2.StreamError) error {
	c.mu.RLock()
	stream := c.Streams[f.StreamID]
	upgrade := f.StreamID == 1 && c.upgradeStreamOpen && stream == nil
	c.mu.RUnlock()
	c.routeEvent(f.StreamID, frameEvent{
		kind: fkStreamErr, errCode: streamErr.Code, endStream: true,
		err: rawerrors.NewProtocolError("HTTP/2 DATA exceeds the stream receive window", streamErr),
	})
	if stream != nil {
		c.resetStream(stream, streamErr.Code, nil)
	} else if upgrade {
		c.resetStream(&Stream{ID: f.StreamID}, streamErr.Code, nil)
	}
	return c.returnReceiveCredit(f)
}

// dispatchFrame handles a single inbound frame. It returns a non-nil error only
// for connection-terminal conditions (the read loop then stops).
func (t *Transport) dispatchFrame(conn *Connection, raw http2.Frame) error {
	switch f := raw.(type) {
	case *http2.MetaHeadersFrame:
		if f.Truncated {
			conn.routeEvent(f.StreamID, frameEvent{kind: fkStreamErr, err: headerListLimitError(f.StreamID), errCode: http2.ErrCodeProtocol, endStream: true})
			return nil
		}
		conn.routeEvent(f.StreamID, frameEvent{
			kind: fkHeaders, headers: append([]hpack.HeaderField(nil), f.Fields...),
			priority: receivedHeaderPriority(f), endStream: f.StreamEnded(),
		})

	case *http2.DataFrame:
		if err := conn.chargeReceiveWindow(f.StreamID, f.Length); err != nil {
			var streamErr http2.StreamError
			if stderrors.As(err, &streamErr) {
				return conn.rejectStreamWindow(f, streamErr)
			}
			return rawerrors.NewProtocolError("HTTP/2 DATA exceeds the connection receive window", err)
		}
		// Copy the payload: the Framer reuses its read buffer after this returns.
		padded, padLength := dataPadding(f)
		conn.routeEvent(f.StreamID, frameEvent{
			kind:      fkData,
			data:      f.Data(),
			padded:    padded,
			padLength: padLength,
			flowBytes: f.Length,
			endStream: f.StreamEnded(),
		})

		return conn.returnReceiveCredit(f)

	case *http2.RSTStreamFrame:
		conn.mu.Lock()
		priorGoAway := conn.goAwayErr
		conn.mu.Unlock()
		conn.routeEvent(f.StreamID, frameEvent{kind: fkRST, flags: f.Flags, errCode: f.ErrCode, err: priorGoAway})

	case *http2.SettingsFrame:
		if !f.IsAck() {
			err := conn.controlWrite("writing HTTP/2 SETTINGS acknowledgment", 0, nil, func() error {
				if err := conn.applySettings(f); err != nil {
					return err
				}
				return conn.Framer.WriteSettingsAck()
			})
			if err != nil {
				var code http2.ConnectionError
				if stderrors.As(err, &code) {
					return rawerrors.NewProtocolError("applying HTTP/2 settings", err)
				}
				return wrapStaleHTTP2Error("settings ack", err)
			}
		}

	case *http2.PingFrame:
		// Only ACK peer-initiated PINGs; never ACK an ACK (avoids a ping loop).
		if !f.IsAck() {
			err := conn.controlWrite("writing HTTP/2 PING acknowledgment", 0, nil, func() error {
				return conn.Framer.WritePing(true, f.Data)
			})
			if err != nil {
				return wrapStaleHTTP2Error("ping ack", err)
			}
		}

	case *http2.GoAwayFrame:
		return t.handleGoAway(conn, f)

	case *http2.WindowUpdateFrame:
		var updateErr error
		if err := conn.controlWrite("applying HTTP/2 send credit", 0, nil, func() error {
			updateErr = conn.addCredit(f)
			return nil
		}); err != nil {
			return wrapStaleHTTP2Error("window update", err)
		}
		if updateErr != nil {
			failure := rawerrors.NewProtocolError("updating HTTP/2 flow-control window", updateErr)
			if streamErr, ok := updateErr.(http2.StreamError); ok {
				conn.routeEvent(f.StreamID, frameEvent{kind: fkStreamErr, err: failure, errCode: streamErr.Code, endStream: true})
				return nil
			}
			return failure
		}

	case *http2.PushPromiseFrame:
		// Server push is disabled by default; ignore promised streams.
	}

	return nil
}

// handleGoAway evicts the connection from the pool and notifies any streams the
// server will not service (ID greater than LastStreamID) so they retry on a fresh
// connection. Streams at or below LastStreamID are allowed to finish; the read loop
// keeps running until the server closes the connection (EOF) or all work drains.
func (t *Transport) handleGoAway(conn *Connection, f *http2.GoAwayFrame) error {
	t.removeConnection(conn)

	peerErr := http2.GoAwayError{LastStreamID: f.LastStreamID, ErrCode: f.ErrCode, DebugData: string(f.DebugData())}
	goErr := rawerrors.NewProtocolError("server sent GOAWAY", stderrors.Join(errGoAway, peerErr))

	conn.mu.Lock()
	conn.goAwayErr = goErr
	conn.notifyStreamWaitersLocked()
	remaining := 0
	for id, s := range conn.Streams {
		if id > f.LastStreamID {
			s.stopByPeer()
			s.rejectLocked(goErr)
		} else if s.rejectedErr == nil {
			remaining++
		}
	}
	conn.mu.Unlock()

	// If nothing remains to be serviced, terminate the loop now.
	if remaining == 0 {
		return goErr
	}
	return nil
}

// classifyReadErr maps a Framer read error to a stale-classifiable error so the
// request-level retry can recover on a fresh connection.
func classifyReadErr(err error) error {
	if stderrors.Is(err, http2.ErrFrameTooLarge) {
		return rawerrors.NewProtocolError("HTTP/2 frame exceeds advertised size", stderrors.Join(err, http2.ConnectionError(http2.ErrCodeFrameSize)))
	}
	var protocolErr http2.ConnectionError
	if stderrors.As(err, &protocolErr) {
		return rawerrors.NewProtocolError("reading HTTP/2 frame", err)
	}
	if stderrors.Is(err, io.EOF) || stderrors.Is(err, io.ErrUnexpectedEOF) {
		return wrapStaleHTTP2Error("reading frame", stderrors.Join(errConnClosed, err))
	}
	var nerr net.Error
	if stderrors.As(err, &nerr) && nerr.Timeout() {
		return wrapStaleHTTP2Error("read timeout", stderrors.Join(errConnClosed, err))
	}
	return wrapStaleHTTP2Error("reading frame", err)
}
