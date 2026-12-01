package http2

import (
	"context"
	stderrors "errors"
	"math"
	"net"
	"time"

	"github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http2"
)

// Changes to send credit and its notification channel are serialized with
// frame writes. Waiters release writeMu so the read loop can process updates.
func (c *Connection) notifyWindow() {
	close(c.windowChanged)
	c.windowChanged = make(chan struct{})
}

func (c *Connection) applySettings(frame *http2.SettingsFrame) error {
	err := frame.ForeachSetting(func(s http2.Setting) error {
		if err := s.Valid(); err != nil {
			return err
		}
		switch s.ID {
		case http2.SettingInitialWindowSize:
			delta := int64(s.Val) - int64(c.PeerSettings[s.ID])
			c.mu.Lock()
			defer c.mu.Unlock()
			for _, stream := range c.Streams {
				next := int64(stream.PeerWindowSize) + delta
				if next > math.MaxInt32 {
					return http2.ConnectionError(http2.ErrCodeFlowControl)
				}
				stream.PeerWindowSize = int32(next)
			}
		case http2.SettingMaxConcurrentStreams:
			c.mu.Lock()
			c.notifyStreamWaitersLocked()
			c.mu.Unlock()
		case http2.SettingHeaderTableSize:
			c.Encoder.SetMaxDynamicTableSizeLimit(s.Val)
			c.Encoder.SetMaxDynamicTableSize(min(s.Val, 4096))
		}
		c.PeerSettings[s.ID] = s.Val
		return nil
	})
	c.notifyWindow()
	return err
}

func (c *Connection) addCredit(frame *http2.WindowUpdateFrame) error {
	window := &c.PeerWindowSize
	if frame.StreamID != 0 {
		c.mu.RLock()
		stream := c.Streams[frame.StreamID]
		c.mu.RUnlock()
		if stream == nil {
			return nil
		}
		window = &stream.PeerWindowSize
	}
	if int64(*window)+int64(frame.Increment) > math.MaxInt32 {
		if frame.StreamID != 0 {
			return http2.StreamError{StreamID: frame.StreamID, Code: http2.ErrCodeFlowControl}
		}
		return http2.ConnectionError(http2.ErrCodeFlowControl)
	}
	*window += int32(frame.Increment)
	c.notifyWindow()
	return nil
}

func effectiveControlWriteTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return time.Second
	}
	return timeout
}

// controlWrite bounds the total time spent waiting for the write slot and
// writing a control frame. The read loop must be able to reach teardown
// even if a peer has stopped reading or another writer owns the slot.
func (conn *Connection) controlWrite(op string, timeout time.Duration, stop <-chan struct{}, write func() error) error {
	if timeout <= 0 {
		timeout = effectiveControlWriteTimeout(conn.controlWriteTimeout)
	}
	deadline := time.Now().Add(timeout)
	if !conn.writeMu.TryLock() {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		if err := conn.writeMu.lockUntil(ctx, stop); err != nil {
			if writeStopped(stop) {
				return nil
			}
			return controlWriteFailure(op, timeout, err)
		}
	}
	defer conn.writeMu.Unlock()
	if writeStopped(stop) {
		return nil
	}
	if conn.isClosed() {
		return net.ErrClosed
	}
	if conn.Conn == nil {
		return write()
	}
	if err := conn.Conn.SetWriteDeadline(deadline); err != nil {
		return controlWriteFailure(op, timeout, err)
	}
	err := write()
	clearErr := conn.Conn.SetWriteDeadline(time.Time{})
	if clearErr != nil {
		err = stderrors.Join(err, clearErr)
	}
	return controlWriteFailure(op, timeout, err)
}

var errWriteStopped = stderrors.New("HTTP/2 write stopped")

func writeStopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

func controlWriteFailure(op string, timeout time.Duration, err error) error {
	if errors.IsTimeoutError(err) {
		failure := errors.NewTimeoutError(op, timeout)
		failure.Cause = err
		return failure
	}
	return err
}

// Caller holds writeMu, which also serializes incoming SETTINGS updates.
func (c *Connection) peerFrameSize() int {
	return int(max(c.PeerSettings[http2.SettingMaxFrameSize], 16384))
}

func (c *Client) sendBody(ctx context.Context, conn *Connection, stream *Stream, data []byte, timeout time.Duration) error {
	hasTrailers := stream.Request != nil && len(stream.Request.Trailers) > 0
	if len(data) > 0 {
		frame := &DataFrame{StreamId: stream.ID, Data: data, EndStream: !hasTrailers}
		if err := c.sendData(ctx, conn, stream, frame, timeout); err != nil {
			return err
		}
	}
	if hasTrailers {
		if err := conn.writeMu.lockStream(ctx, stream); err != nil {
			return err
		}
		defer conn.writeMu.Unlock()
		release := conn.writeDeadline(ctx, timeout)
		err := c.sendFrameLocked(conn, c.converter.requestTrailerFrame(stream.Request, stream.ID))
		release()
		if err != nil {
			conn.fail(err)
			return err
		}
	}
	return nil
}

func (c *Client) sendData(ctx context.Context, conn *Connection, stream *Stream, frame *DataFrame, timeout time.Duration) error {
	// Unrelated streams can wake windowChanged without granting this stream
	// credit. Keep the same timer until this upload actually makes progress.
	var stall *time.Timer
	defer func() {
		if stall != nil {
			stall.Stop()
		}
	}()
	data := frame.Data
	padding := 0
	if frame.Padded || frame.PadLength > 0 {
		padding = 1 + int(frame.PadLength)
	}
	for {
		if err := conn.writeMu.lockStream(ctx, stream); err != nil {
			return err
		}
		credit := max(0, min(conn.peerFrameSize(), int(conn.PeerWindowSize), int(stream.PeerWindowSize)))
		// Unpadded empty DATA consumes no window, including after a window reduction.
		final := len(data) <= credit-padding
		n := min(len(data), credit)
		if final || n > 0 {
			fragment := DataFrame{StreamId: stream.ID}
			cost := n
			if final {
				n = len(data)
				fragment.EndStream = frame.EndStream
				fragment.Padded = frame.Padded
				fragment.PadLength = frame.PadLength
				cost = n + padding
			}
			fragment.Data = data[:n]
			if stall != nil {
				stall.Stop()
				stall = nil
			}
			release := conn.writeDeadline(ctx, timeout)
			err := fragment.writeTo(conn.Framer)
			release()
			conn.PeerWindowSize -= int32(cost)
			stream.PeerWindowSize -= int32(cost)
			conn.writeMu.Unlock()
			if err != nil {
				conn.fail(err)
				return err
			}
			if final {
				return nil
			}
			data = data[n:]
			continue
		}
		changed := conn.windowChanged
		conn.writeMu.Unlock()
		var expired <-chan time.Time
		if timeout > 0 {
			if stall == nil {
				stall = time.NewTimer(timeout)
			}
			expired = stall.C
		}
		select {
		case <-ctx.Done():
			return contextFailure(ctx)
		case <-conn.closedCh:
			return errConnClosed
		case <-stream.rejected:
			return stream.rejectedErr
		case <-expired:
			return errors.NewTimeoutError("waiting for HTTP/2 upload window", timeout)
		case <-changed:
		}
	}
}

// Caller holds writeMu until release returns, including any racing callback.
func (conn *Connection) writeDeadline(ctx context.Context, timeout time.Duration) func() {
	if timeout <= 0 && ctx.Done() == nil {
		return func() {}
	}
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
		conn.Conn.SetWriteDeadline(deadline)
	}
	done := make(chan struct{})
	var stopRequest func() bool
	var requestDone chan struct{}
	stop := context.AfterFunc(ctx, func() {
		cutoff := time.Now()
		complete, early := context.Cause(ctx).(*responseComplete)
		if early {
			// A partial frame would make the shared socket unusable. Finish this
			// write within its original deadline, allowing at most one more second.
			cutoff = cutoff.Add(time.Second)
			if !deadline.IsZero() && deadline.Before(cutoff) {
				cutoff = deadline
			}
		}
		conn.Conn.SetWriteDeadline(cutoff)
		if early && complete.request.Done() != nil {
			requestDone = make(chan struct{})
			stopRequest = context.AfterFunc(complete.request, func() {
				conn.Conn.SetWriteDeadline(time.Now())
				close(requestDone)
			})
		}
		close(done)
	})
	return func() {
		if !stop() {
			<-done
			if stopRequest != nil && !stopRequest() {
				<-requestDone
			}
		}
		conn.Conn.SetWriteDeadline(time.Time{})
	}
}
