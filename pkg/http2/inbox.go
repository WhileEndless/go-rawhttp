package http2

import (
	"bytes"
	"errors"
	"sync"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http2"
)

// ErrResponseQueueLimit indicates that a stream exceeded its pending response budget.
var ErrResponseQueueLimit = errors.New("HTTP/2 pending response queue exceeds its limit")

// frameInbox preserves wire order without waiting for the application writer.
// Its bounds cover both payload bytes and frame/field metadata.
type frameInbox struct {
	mu        sync.Mutex
	events    []frameEvent
	head      int
	bytes     int
	byteLimit int
	mergeData bool
	overflow  error
	ready     chan struct{}
}

func newFrameInbox(window, headerLimit uint32, mergeData bool) *frameInbox {
	budget := uint64(max(window, 65535)) + uint64(min(headerLimit, 16<<20)) + (512 << 10)
	return &frameInbox{byteLimit: int(min(budget, 32<<20)), mergeData: mergeData, ready: make(chan struct{}, 1)}
}

// push copies DATA while the framer's input buffer is still valid. It reports
// the first budget overflow so the connection can send one reset.
func (q *frameInbox) push(ev frameEvent) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.overflow != nil {
		return nil
	}
	dataCost := max(len(ev.data), int(ev.flowBytes))
	if q.mergeData && ev.kind == fkData && len(q.events) > q.head {
		last := &q.events[len(q.events)-1]
		if last.kind == fkData && !last.endStream && last.frames < 4096 && len(last.data)+len(ev.data) <= 16<<10 &&
			q.bytes+dataCost <= q.byteLimit {
			last.data = append(last.data, ev.data...)
			last.flowBytes += ev.flowBytes
			last.endStream = ev.endStream
			last.frames += max(ev.frames, 1)
			last.queueCost += dataCost
			q.bytes += dataCost
			return nil
		}
	}
	const maxEvents = 4096
	cost := uint64(128 + dataCost)
	for _, field := range ev.headers {
		cost += uint64(len(field.Name)) + uint64(len(field.Value)) + 32
	}
	if len(q.events)-q.head >= maxEvents || cost > uint64(q.byteLimit-q.bytes) {
		q.overflow = rawerrors.NewIOError("queueing HTTP/2 response", ErrResponseQueueLimit)
		q.signal()
		return q.overflow
	}
	ev.queueCost = int(cost)
	ev.frames = max(ev.frames, 1)
	ev.data = bytes.Clone(ev.data)
	q.events = append(q.events, ev)
	q.bytes += ev.queueCost
	q.signal()
	return nil
}

func (q *frameInbox) signal() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *frameInbox) pop() (frameEvent, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.head == len(q.events) {
		if q.overflow != nil {
			return frameEvent{
				kind: fkStreamErr, errCode: http2.ErrCodeCancel,
				err: q.overflow,
			}, true
		}
		return frameEvent{}, false
	}
	ev := q.events[q.head]
	q.events[q.head] = frameEvent{}
	q.head++
	q.bytes -= ev.queueCost
	switch {
	case q.head == len(q.events):
		if cap(q.events) > 64 {
			q.events = nil
		} else {
			q.events = q.events[:0]
		}
		q.head = 0
	case q.head >= 64 && q.head >= len(q.events)/2:
		n := copy(q.events, q.events[q.head:])
		clear(q.events[n:])
		q.events = q.events[:n]
		q.head = 0
	}
	if len(q.events) > q.head || q.overflow != nil {
		q.signal()
	}
	return ev, true
}
