package http2

import (
	"bufio"
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// B4: stream-ID exhaustion on a connection must produce a stale-classified error
// (so the request-level retry opens a fresh connection) and tear the connection down.
func TestOpenStream_Exhaustion(t *testing.T) {
	c := NewClient(nil)
	conn := &Connection{
		Streams:      make(map[uint32]*Stream),
		NextStreamID: maxClientStreamID + 2, // already past the limit
		closedCh:     make(chan struct{}),
	}

	_, err := c.openStream(context.Background(), conn, &Request{}, 0)
	if err == nil {
		t.Fatal("expected stream-ID exhaustion error, got nil")
	}
	if !stderrors.Is(err, errStreamIDExhausted) {
		t.Fatalf("expected errStreamIDExhausted, got: %v", err)
	}
	if !IsStaleConnError(err) {
		t.Fatalf("exhaustion error must be stale-classified for retry, got: %v", err)
	}
	if !conn.isClosed() {
		t.Fatal("connection must be torn down after stream-ID exhaustion")
	}
}

// A caller may already hold a pooled connection when another goroutine claims
// the last ID. The failed allocation must leave every existing stream alive.
func TestExhaustionWhileStreamActive(t *testing.T) {
	client := NewClient(nil)
	defer client.Close()
	active := &Stream{ID: maxClientStreamID, done: make(chan struct{})}
	conn := &Connection{
		Streams:      map[uint32]*Stream{active.ID: active},
		NextStreamID: maxClientStreamID + 2,
		PeerSettings: map[http2.SettingID]uint32{http2.SettingMaxConcurrentStreams: 1},
		closedCh:     make(chan struct{}),
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := client.openStream(ctx, conn, &Request{}, 0)
	if !stderrors.Is(err, errStreamIDExhausted) || conn.isClosed() {
		t.Fatalf("allocation error %v, closed %v", err, conn.isClosed())
	}
	client.unregisterStream(conn, active)
	if !conn.isClosed() {
		t.Fatal("last stream completed without closing exhausted connection")
	}
}

func TestIsStaleConnError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"eof", io.EOF, true},
		{"unexpected eof", io.ErrUnexpectedEOF, true},
		{"epipe", syscall.EPIPE, true},
		{"econnreset", syscall.ECONNRESET, true},
		{"econnaborted", syscall.ECONNABORTED, true},
		{"wrapped conn closed", wrapStaleHTTP2Error("reading frame", errConnClosed), true},
		{"wrapped goaway", wrapStaleHTTP2Error("goaway", errGoAway), true},
		{"connection error with EOF", stderrors.Join(http2.ConnectionError(http2.ErrCodeFrameSize), io.EOF), false},
		{"connection error after graceful GOAWAY", stderrors.Join(http2.GoAwayError{ErrCode: http2.ErrCodeNo}, http2.ConnectionError(http2.ErrCodeProtocol)), false},
		{"peer rejection with EOF", stderrors.Join(http2.GoAwayError{ErrCode: http2.ErrCodeEnhanceYourCalm}, io.EOF), false},
		{"goaway string", fmt.Errorf("http2: server sent GOAWAY: x"), false},
		{"reset string", fmt.Errorf("read tcp: connection reset by peer"), false},
		{"unrelated", fmt.Errorf("some validation error"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsStaleConnError(tc.err); got != tc.want {
				t.Fatalf("IsStaleConnError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestHTTP2ReadTimeoutRetainsCause(t *testing.T) {
	timeout := &net.OpError{Op: "read", Net: "tcp", Err: context.DeadlineExceeded}
	err := classifyReadErr(timeout)
	if !IsStaleConnError(err) || !rawerrors.IsTimeoutError(err) || !stderrors.Is(err, timeout) {
		t.Fatalf("timeout cause lost: %v", err)
	}
}

func TestReadQueuedResponseAfterEOF(t *testing.T) {
	conn := &Connection{closedCh: make(chan struct{}), connErr: io.EOF}
	stream := &Stream{ID: 1, inbox: newFrameInbox(0, 0, false)}
	stream.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}}})
	stream.inbox.push(frameEvent{kind: fkData, data: []byte{1, 0, 2}, endStream: true})
	close(conn.closedCh)
	resp, err := new(Client).readResponse(context.Background(), conn, stream, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 200 || string(resp.Body) != "\x01\x00\x02" {
		t.Fatalf("status %d body %x", resp.Status, resp.Body)
	}
	if _, err := new(Client).readResponse(context.Background(), conn, stream, nil); !stderrors.Is(err, io.EOF) {
		t.Fatalf("empty inbox returned %v", err)
	}
}

func TestPeerStreamLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limit   uint32
		upgrade bool
	}{
		{"zero", 0, false}, {"occupied", 1, false}, {"upgrade", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &Connection{PeerSettings: map[http2.SettingID]uint32{http2.SettingMaxConcurrentStreams: tc.limit}, Streams: map[uint32]*Stream{}, NextStreamID: 3, upgradeStreamOpen: tc.upgrade, closedCh: make(chan struct{})}
			if tc.name == "occupied" {
				conn.Streams[1] = &Stream{ID: 1, done: make(chan struct{})}
			}
			cause := stderrors.New("queue budget exhausted")
			ctx, cancel := context.WithTimeoutCause(context.Background(), 5*time.Millisecond, cause)
			defer cancel()
			_, err := new(Client).openStream(ctx, conn, &Request{}, 0)
			if !stderrors.Is(err, context.DeadlineExceeded) || !stderrors.Is(err, cause) || conn.NextStreamID != 3 {
				t.Fatalf("err %v, next stream %d", err, conn.NextStreamID)
			}
			changed := conn.streamChanged
			var wire bytes.Buffer
			conn.Framer = http2.NewFramer(&wire, &wire)
			conn.EncoderBuf = new(bytes.Buffer)
			conn.Encoder = hpack.NewEncoder(conn.EncoderBuf)
			client := &Client{converter: &Converter{}}
			switch tc.name {
			case "occupied":
				client.unregisterStream(conn, conn.Streams[1])
			case "upgrade":
				conn.routeEvent(1, frameEvent{kind: fkHeaders, endStream: true})
			case "zero":
				conn.windowChanged = make(chan struct{})
				if err := conn.Framer.WriteSettings(http2.Setting{ID: http2.SettingMaxConcurrentStreams, Val: 1}); err != nil {
					t.Fatal(err)
				}
				f, err := conn.Framer.ReadFrame()
				if err != nil {
					t.Fatal(err)
				}
				if err := conn.applySettings(f.(*http2.SettingsFrame)); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-changed:
			default:
				t.Fatal("capacity change did not wake waiting requests")
			}
			stream, err := client.openStream(context.Background(), conn, &Request{Method: "GET", Path: "/", Scheme: "https", Authority: "local.test"}, 0)
			if err != nil {
				t.Fatal(err)
			}
			f, err := conn.Framer.ReadFrame()
			if err != nil {
				t.Fatal(err)
			}
			if f.Header().Type != http2.FrameHeaders || f.Header().StreamID != 3 {
				t.Fatalf("first frame %v", f.Header())
			}
			client.unregisterStream(conn, stream)

		})
	}
}

func TestHealthProbeBoundedWrite(t *testing.T) {
	sock, peer := net.Pipe()
	defer sock.Close()
	defer peer.Close()
	conn := &Connection{Conn: sock, Framer: http2.NewFramer(sock, sock), PoolKey: "test", LastActivity: time.Now().Add(-time.Minute), closedCh: make(chan struct{})}
	tr := &Transport{options: &Options{WriteTimeout: 30 * time.Millisecond}, connections: map[string]*Connection{"test": conn}}
	done := make(chan struct{})
	go func() { tr.checkConnectionHealth(); close(done) }()
	select {
	case <-done:
		if !conn.isClosed() || tr.GetPoolStats().ActiveConnections != 0 {
			t.Error("stalled connection retained")
		}
	case <-time.After(time.Second):
		t.Fatal("health check blocked on PING")
	}
}

func TestUploadWindowTimeoutDespiteOtherStreams(t *testing.T) {
	conn := &Connection{PeerWindowSize: 65535, windowChanged: make(chan struct{})}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- new(Client).sendBody(ctx, conn, &Stream{}, []byte("blocked"), 40*time.Millisecond) }()
	ticker := time.NewTicker(3 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			conn.writeMu.Lock()
			conn.notifyWindow()
			conn.writeMu.Unlock()
		case err := <-done:
			if !rawerrors.IsTimeoutError(err) || ctx.Err() != nil {
				t.Fatalf("upload error %v (context %v)", err, ctx.Err())
			}
			return
		}
	}
}

func TestHeaderWriteInterruption(t *testing.T) {
	for _, stage := range []string{"headers", "continuation", "cancel", "goaway"} {
		t.Run(stage, func(t *testing.T) {
			sock, peer := net.Pipe()
			defer peer.Close()
			defer sock.Close()
			client := NewClient(nil)
			defer client.Close()
			conn := &Connection{Conn: sock, Framer: http2.NewFramer(sock, sock), EncoderBuf: new(bytes.Buffer), Streams: make(map[uint32]*Stream), NextStreamID: 1, closedCh: make(chan struct{})}
			conn.Encoder = hpack.NewEncoder(conn.EncoderBuf)
			req := &Request{Method: "GET", Scheme: "https", Authority: "localhost", Path: "/", Headers: map[string]string{"X-Large": strings.Repeat("abcd", 16000)}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			timeout := 50 * time.Millisecond
			if stage == "cancel" || stage == "goaway" {
				timeout = 0
			}
			go func() { _, err := client.openStream(ctx, conn, req, timeout); done <- err }()
			if stage != "headers" {
				peer.SetReadDeadline(time.Now().Add(time.Second))
				f, err := http2.NewFramer(peer, peer).ReadFrame()
				if err != nil || f.Header().Type != http2.FrameHeaders || f.Header().Flags.Has(http2.FlagHeadersEndHeaders) {
					t.Fatalf("first frame %v, error %v", f, err)
				}
			}
			if stage == "cancel" {
				cancel()
			}
			if stage == "goaway" {
				peerErr := http2.GoAwayError{ErrCode: http2.ErrCodeNo}
				conn.mu.Lock()
				conn.goAwayErr = rawerrors.NewProtocolError("server sent GOAWAY", peerErr)
				conn.mu.Unlock()
				conn.fail(conn.goAwayErr)
			}
			select {
			case err := <-done:
				var n net.Error
				if stage == "cancel" {
					if !stderrors.Is(err, context.Canceled) {
						t.Fatalf("error %v", err)
					}
				} else if stage == "goaway" {
					var peerErr http2.GoAwayError
					if !stderrors.As(err, &peerErr) || peerErr.ErrCode != http2.ErrCodeNo ||
						!stderrors.Is(err, io.ErrClosedPipe) {
						t.Fatalf("expected peer and write errors: %v", err)
					}
				} else if !stderrors.As(err, &n) || !n.Timeout() {
					t.Fatalf("error %v", err)
				}
				if !conn.isClosed() || len(conn.Streams) != 0 {
					t.Fatal("incomplete header block left connection or stream open")
				}
			case <-time.After(time.Second):
				peer.Close()
				<-done
				t.Fatal("header write remained blocked")
			}
		})
	}
}

func TestGracefulCloseUnresponsivePeer(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("writer-busy=%t", busy), func(t *testing.T) {
			sock, peer := net.Pipe()
			defer peer.Close()
			conn := &Connection{Conn: sock, Framer: http2.NewFramer(sock, sock), closedCh: make(chan struct{})}
			done := make(chan error, 1)
			if busy {
				conn.writeMu.Lock()
			}
			go func() { done <- conn.Close() }()
			select {
			case err := <-done:
				if busy {
					conn.writeMu.Unlock()
				}
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				if busy {
					conn.writeMu.Unlock()
				}
				peer.Close()
				<-done
				t.Fatal("close was blocked by peer")
			}
		})
	}
}

func TestStreamResetWithBlockedPeer(t *testing.T) {
	for _, tc := range []string{"cancel", "invalid response", "busy writer"} {
		t.Run(tc, func(t *testing.T) {
			socket, peer := net.Pipe()
			defer peer.Close()
			defer socket.Close()
			conn := &Connection{Conn: socket, Framer: http2.NewFramer(socket, socket), closedCh: make(chan struct{})}
			stream := &Stream{ID: 1, inbox: newFrameInbox(0, 0, false)}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc == "busy writer" {
				conn.writeMu.Lock()
				go func() { defer conn.writeMu.Unlock(); conn.Framer.WritePing(false, [8]byte{}) }()
			}
			if tc == "invalid response" {
				stream.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "invalid"}}})
			} else {
				cancel()
			}
			done := make(chan error, 1)
			go func() {
				_, err := new(Client).readResponse(ctx, conn, stream, &Options{WriteTimeout: 30 * time.Millisecond})
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil || !conn.isClosed() {
					t.Fatalf("read error %v, closed %t", err, conn.isClosed())
				}
				if tc != "invalid response" && !stderrors.Is(err, context.Canceled) {
					t.Fatalf("lost cancellation cause: %v", err)
				}
			case <-time.After(time.Second):
				peer.Close()
				<-done
				t.Fatal("stream reset blocked the caller")
			}
		})
	}
}

func TestPeerClosureReleasesPendingLocalReset(t *testing.T) {
	for _, name := range []string{"RST_STREAM", "GOAWAY"} {
		t.Run(name, func(t *testing.T) {
			var wire bytes.Buffer
			stream := &Stream{ID: 3, rejected: make(chan struct{}), peerDone: make(chan struct{}), inbox: newFrameInbox(0, 0, false)}
			conn := &Connection{Framer: http2.NewFramer(&wire, nil), Streams: map[uint32]*Stream{1: {ID: 1}, 3: stream},
				closedCh: make(chan struct{})}
			conn.writeMu.Lock()
			defer conn.writeMu.Unlock()
			done := make(chan struct{})
			go func() {
				conn.resetStream(stream, http2.ErrCodeCancel, &Options{WriteTimeout: 10 * time.Second})
				close(done)
			}()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for !stream.resetHandled.Load() {
				select {
				case <-ctx.Done():
					t.Fatal("local reset did not start")
				case <-ticker.C:
				}
			}

			if name == "GOAWAY" {
				var incoming bytes.Buffer
				framer := http2.NewFramer(&incoming, &incoming)
				if err := framer.WriteGoAway(1, http2.ErrCodeNo, nil); err != nil {
					t.Fatal(err)
				}
				frame, err := framer.ReadFrame()
				if err != nil {
					t.Fatal(err)
				}
				if err := new(Transport).dispatchFrame(conn, frame); err != nil {
					t.Fatalf("GOAWAY did not leave stream 1 active: %v", err)
				}
			} else {
				conn.routeEvent(3, frameEvent{kind: fkRST, errCode: http2.ErrCodeCancel})
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("local reset still waiting for the write slot")
			}
			if conn.isClosed() || wire.Len() != 0 {
				t.Fatalf("peer signal affected the connection: closed=%t, bytes written=%d", conn.isClosed(), wire.Len())
			}
		})
	}
}

type writeWaitContext struct {
	context.Context
	reached chan<- struct{}
}

func (c writeWaitContext) Deadline() (time.Time, bool) {
	select {
	case c.reached <- struct{}{}:
	default:
	}
	return c.Context.Deadline()
}

func TestReceiveEndReleasesPendingStreamCredit(t *testing.T) {
	for _, event := range []struct {
		name  string
		frame frameEvent
	}{
		{"END_STREAM", frameEvent{kind: fkData, endStream: true}},
		{"RST_STREAM", frameEvent{kind: fkRST, errCode: http2.ErrCodeCancel}},
	} {
		t.Run(event.name, func(t *testing.T) {
			var wire bytes.Buffer
			stream := &Stream{ID: 1, receiveWindow: 32, inbox: newFrameInbox(0, 0, false),
				rejected: make(chan struct{}), peerDone: make(chan struct{}), receiveDone: make(chan struct{})}
			conn := &Connection{Framer: http2.NewFramer(&wire, nil), Streams: map[uint32]*Stream{1: stream},
				WindowSize: 64, closedCh: make(chan struct{})}
			conn.writeMu.Lock()
			defer conn.writeMu.Unlock()
			reached, done := make(chan struct{}, 1), make(chan struct{})
			go func() {
				ctx := writeWaitContext{Context: context.Background(), reached: reached}
				conn.acknowledgeStreamData(ctx, stream, 32, &Options{WriteTimeout: 10 * time.Second})
				close(done)
			}()
			select {
			case <-reached:
			case <-time.After(time.Second):
				t.Fatal("stream credit writer did not start")
			}
			conn.routeEvent(1, event.frame)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("ended stream still waiting for the write slot")
			}
			if conn.isClosed() || wire.Len() != 0 || stream.receiveWindow != 32 {
				t.Fatalf("ended stream: closed=%t, bytes written=%d, window=%d", conn.isClosed(), wire.Len(), stream.receiveWindow)
			}
		})
	}
}

func TestTruncatedFinalDataFrame(t *testing.T) {
	var wire, headers bytes.Buffer
	if err := hpack.NewEncoder(&headers).WriteField(hpack.HeaderField{Name: ":status", Value: "200"}); err != nil {
		t.Fatal(err)
	}
	out := http2.NewFramer(&wire, nil)
	if err := out.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, EndHeaders: true, BlockFragment: headers.Bytes()}); err != nil {
		t.Fatal(err)
	}
	if err := out.WriteData(1, false, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	start := wire.Len()
	if err := out.WriteData(1, true, []byte{0, 255}); err != nil {
		t.Fatal(err)
	}
	for cut := start; cut <= wire.Len(); cut++ {
		t.Run(fmt.Sprint(cut-start), func(t *testing.T) {
			socket, peer := net.Pipe()
			defer peer.Close()
			s := &Stream{ID: 1, receiveWindow: 65535, inbox: newFrameInbox(0, 0, false)}
			conn := &Connection{Conn: socket, receiveWindow: 65535, Framer: http2.NewFramer(io.Discard, socket), Streams: map[uint32]*Stream{1: s}, closedCh: make(chan struct{})}
			conn.Framer.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
			tr := new(Transport)
			tr.wg.Add(1)
			go tr.runReadLoop(conn)
			if _, err := peer.Write(wire.Bytes()[:cut]); err != nil {
				t.Fatal(err)
			}
			peer.Close()
			tr.wg.Wait()
			resp, err := new(Client).readResponse(context.Background(), conn, s, nil)
			want := "abc"
			if cut == wire.Len() {
				want += "\x00\xff"
				if err != nil {
					t.Fatal(err)
				}
			} else if !stderrors.Is(err, io.ErrUnexpectedEOF) || !IsStaleConnError(err) {
				t.Fatalf("incomplete frame error: %v", err)
			}
			if resp == nil || resp.Status != 200 || string(resp.Body) != want {
				t.Fatalf("response %+v, wanted body %x", resp, want)
			}
		})
	}
}

func TestRequestBlockedWriter(t *testing.T) {
	for _, stage := range []string{"admission", "data", "trailers"} {
		t.Run(stage, func(t *testing.T) {
			conn := &Connection{NextStreamID: 3}
			conn.writeMu.Lock()
			defer conn.writeMu.Unlock()
			cause := stderrors.New("waiting request expired")
			ctx, cancel := context.WithTimeoutCause(context.Background(), 10*time.Millisecond, cause)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				c := new(Client)
				switch stage {
				case "admission":
					_, err := c.openStream(ctx, conn, &Request{}, 0)
					done <- err
				case "data":
					done <- c.sendBody(ctx, conn, &Stream{}, []byte("body"), 0)
				case "trailers":
					req := &Request{Trailers: []hpack.HeaderField{{Name: "x-end", Value: "ok"}}}
					done <- c.sendBody(ctx, conn, &Stream{Request: req}, nil, 0)
				}
			}()
			select {
			case err := <-done:
				if !stderrors.Is(err, context.DeadlineExceeded) || !stderrors.Is(err, cause) || conn.NextStreamID != 3 || conn.isClosed() {
					t.Fatalf("waiting request: %v, next stream %d", err, conn.NextStreamID)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatal("waiting for a writer blocked request cancellation")
			}
		})
	}
}

func TestUploadDataPaddingCredit(t *testing.T) {
	body := bytes.Repeat([]byte{1, 0, 255}, 6000)
	cost := len(body) + 18
	var wire bytes.Buffer
	conn := &Connection{Framer: http2.NewFramer(&wire, &wire), PeerWindowSize: int32(cost)}
	stream := &Stream{ID: 1, PeerWindowSize: int32(cost)}
	frame := &DataFrame{StreamId: 1, Data: body, PadLength: 17, EndStream: true}
	if err := new(Client).sendData(context.Background(), conn, stream, frame, 0); err != nil {
		t.Fatal(err)
	}
	if conn.PeerWindowSize != 0 || stream.PeerWindowSize != 0 {
		t.Fatalf("remaining credit %d/%d", conn.PeerWindowSize, stream.PeerWindowSize)
	}
	for i, want := range [][]byte{body[:16384], body[16384:]} {
		raw, err := conn.Framer.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		f := raw.(*http2.DataFrame)
		end := i == 1
		padded, length := dataPadding(f)
		if f.StreamEnded() != end || padded != end || (end && length != 17) || !bytes.Equal(f.Data(), want) {
			t.Fatalf("fragment %d flags %v padding %d data length %d", i, f.Flags, length, len(f.Data()))
		}
	}
}

func TestStreamProcessorRepeatedFields(t *testing.T) {
	const cookie1 = "id=one; Expires=Wed, 09 Jun 2027 10:18:14 GMT; Path=/"
	const cookie2 = "id=two; Path=/account; HttpOnly"
	fields := []hpack.HeaderField{
		{Name: ":status", Value: "200"},
		{Name: "set-cookie", Value: cookie1}, {Name: "x-tag", Value: ""},
		{Name: "set-cookie", Value: cookie2}, {Name: "x-tag", Value: "two,three"},
	}
	var block bytes.Buffer
	encoder := hpack.NewEncoder(&block)
	for _, field := range fields {
		if err := encoder.WriteField(field); err != nil {
			t.Fatal(err)
		}
	}
	decoded, err := NewConverter().DecodeHeaderFields(block.Bytes())
	if err != nil || !slices.Equal(decoded, fields) {
		t.Fatalf("HPACK fields %v, error %v", decoded, err)
	}
	var wire bytes.Buffer
	handler := NewFrameHandler(&wire)
	if err := handler.SendFrame(&HeadersFrame{StreamId: 1, Fields: fields, EndHeaders: true}); err != nil {
		t.Fatal(err)
	}
	frame, err := handler.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	m := NewStreamManager(1)
	if err := NewStreamProcessor(m).ProcessHeadersFrame(frame.(*HeadersFrame)); err != nil {
		t.Fatal(err)
	}
	stream, _ := m.GetStream(1)
	h := stream.Response.Headers
	if !slices.Equal(h["set-cookie"], []string{cookie1, cookie2}) || !slices.Equal(h["x-tag"], []string{"", "two,three"}) || stream.Response.Status != 200 {
		t.Fatalf("status %d headers %v", stream.Response.Status, h)
	}
	client := NewClient(nil)
	defer client.Close()
	text := string(client.FormatResponse(stream.Response))
	want := "Set-Cookie: " + cookie1 + "\r\nX-Tag: \r\nSet-Cookie: " + cookie2 + "\r\nX-Tag: two,three\r\n"
	if !strings.Contains(text, want) {
		t.Fatalf("unexpected header order: %q", text)
	}

}

func TestStreamProcessorHeaderBlocks(t *testing.T) {
	manager := NewStreamManager(1)
	p := NewStreamProcessor(manager)
	var wire bytes.Buffer
	h := NewFrameHandler(&wire)
	for _, block := range []struct {
		status, stage string
		last          bool
	}{
		{"103", "hint", false}, {"200", "final", false}, {"", "trailer", true},
	} {
		var fields []hpack.HeaderField
		if block.status != "" {
			fields = append(fields, hpack.HeaderField{Name: ":status", Value: block.status})
		}
		fields = append(fields,
			hpack.HeaderField{Name: "x-stage", Value: block.stage + "-1"},
			hpack.HeaderField{Name: "x-between", Value: block.stage},
			hpack.HeaderField{Name: "x-stage", Value: block.stage + "-2"})
		if err := h.SendFrame(&HeadersFrame{StreamId: 1, Fields: fields, EndHeaders: true, EndStream: block.last}); err != nil {
			t.Fatal(err)
		}
		f, err := h.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		if err := p.ProcessHeadersFrame(f.(*HeadersFrame)); err != nil {
			t.Fatal(err)
		}
	}
	s, _ := manager.GetStream(1)
	r := s.Response
	if r.Status != 200 || len(r.Informational) != 1 || r.Informational[0].Status != 103 ||
		!slices.Equal(r.Informational[0].Headers["x-stage"], []string{"hint-1", "hint-2"}) ||
		!slices.Equal(r.Headers["x-stage"], []string{"final-1", "final-2"}) ||
		!slices.Equal(r.Trailers["x-stage"], []string{"trailer-1", "trailer-2"}) {
		t.Fatalf("status %d hints %v final %v trailers %v", r.Status, r.Informational, r.Headers, r.Trailers)
	}
	r.Headers["x-stage"][1] = "edited"
	client := NewClient(nil)
	defer client.Close()
	text := string(client.FormatResponse(r))
	for _, stage := range []string{"hint", "final", "trailer"} {
		last := stage + "-2"
		if stage == "final" {
			last = "edited"
		}
		want := "X-Stage: " + stage + "-1\r\nX-Between: " + stage + "\r\nX-Stage: " + last + "\r\n"
		if !strings.Contains(text, want) {
			t.Fatalf("missing ordered %s fields in %q", stage, text)
		}
	}

}

func TestReadLoopStreamErrorIsolation(t *testing.T) {
	var wire, block, resets bytes.Buffer
	peerFramer := http2.NewFramer(&wire, nil)
	enc := hpack.NewEncoder(&block)
	for _, item := range []struct {
		id    uint32
		field hpack.HeaderField
		last  bool
	}{
		{1, hpack.HeaderField{Name: ":status", Value: "200"}, false},
		{1, hpack.HeaderField{Name: "X-Trailer", Value: "value"}, true},
		{3, hpack.HeaderField{Name: ":status", Value: "204"}, true},
	} {
		block.Reset()
		if err := enc.WriteField(item.field); err != nil {
			t.Fatal(err)
		}
		if err := peerFramer.WriteHeaders(http2.HeadersFrameParam{StreamID: item.id, EndHeaders: true, EndStream: item.last, BlockFragment: block.Bytes()}); err != nil {
			t.Fatal(err)
		}
	}
	socket, peer := net.Pipe()
	bad := &Stream{ID: 1, inbox: newFrameInbox(0, 0, false)}
	good := &Stream{ID: 3, inbox: newFrameInbox(0, 0, false)}
	conn := &Connection{Conn: socket, Framer: http2.NewFramer(&resets, socket), Streams: map[uint32]*Stream{1: bad, 3: good}, closedCh: make(chan struct{})}
	conn.Framer.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	tr := new(Transport)
	tr.wg.Add(1)
	go tr.runReadLoop(conn)
	defer func() { peer.Close(); tr.wg.Wait() }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	peer.SetWriteDeadline(deadline)
	if _, err := peer.Write(wire.Bytes()); err != nil {
		t.Fatalf("reader stopped before next stream: %v", err)
	}
	response, err := new(Client).readResponse(ctx, conn, bad, nil)
	var se http2.StreamError
	if !stderrors.As(err, &se) || se.StreamID != 1 || se.Code != http2.ErrCodeProtocol || IsStaleConnError(err) || response == nil || response.Status != 200 {
		t.Fatalf("partial response %+v error %v", response, err)
	}
	response, err = new(Client).readResponse(ctx, conn, good, nil)
	if err != nil || response.Status != 204 || conn.isClosed() {
		t.Fatalf("other stream: %+v, %v", response, err)
	}
	f, err := http2.NewFramer(nil, &resets).ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	reset, ok := f.(*http2.RSTStreamFrame)
	if !ok || reset.StreamID != 1 || reset.ErrCode != se.Code || resets.Len() != 0 {
		t.Fatalf("unexpected reset %v", f)
	}
}

func TestCloseConnectionByRouteOrPoolKey(t *testing.T) {
	const direct = "example.test:443"
	const proxy = "http:localhost:8080->example.test:443"
	for _, tc := range []struct {
		input string
		want  []bool
	}{
		{direct, []bool{true, true, false}},
		{proxy, []bool{false, false, true}},
		{direct + "|second", []bool{false, true, false}},
	} {
		t.Run(tc.input, func(t *testing.T) {
			tr := &Transport{connections: make(map[string]*Connection)}
			var conns []*Connection
			for _, key := range []string{direct + "|first", direct + "|second", proxy + "|third"} {
				c := &Connection{PoolKey: key}
				tr.connections[key] = c
				conns = append(conns, c)
			}
			if err := tr.CloseConnection(tc.input); err != nil {
				t.Fatal(err)
			}
			for i, conn := range conns {
				_, pooled := tr.connections[conn.PoolKey]
				if pooled == tc.want[i] || conn.isClosed() != tc.want[i] {
					t.Fatalf("key %q pooled=%v closed=%v", conn.PoolKey, pooled, conn.isClosed())
				}
			}
		})
	}
}

type gatedCloseSocket struct {
	net.Conn
	started chan struct{}
	release chan struct{}
}

func (s *gatedCloseSocket) Close() error {
	close(s.started)
	<-s.release
	return s.Conn.Close()
}

func TestCloseConnectionReleasesPoolLock(t *testing.T) {
	for _, input := range []string{"target.test:80", "target.test:80|policy"} {
		t.Run(input, func(t *testing.T) {
			sock, peer := net.Pipe()
			defer peer.Close()
			wire := &gatedCloseSocket{sock, make(chan struct{}), make(chan struct{})}
			defer close(wire.release)
			const key = "target.test:80|policy"
			tr := &Transport{connections: map[string]*Connection{key: {Conn: wire, PoolKey: key}}}
			result := make(chan error, 1)
			go func() { result <- tr.CloseConnection(input) }()
			select {
			case <-wire.started:
			case err := <-result:
				t.Fatalf("returned before socket shutdown: %v", err)
			case <-time.After(time.Second):
				t.Fatal("socket shutdown did not start")
			}
			stats := make(chan *ConnectionPoolStats, 1)
			go func() { stats <- tr.GetPoolStats() }()
			select {
			case view := <-stats:
				if view.ActiveConnections != 0 {
					t.Fatal("closing socket still pooled")
				}
			case <-time.After(time.Second):
				t.Fatal("unrelated pool access blocked by socket shutdown")
			}
		})
	}
}

func TestIdleRetirementIgnoresControlTraffic(t *testing.T) {
	for _, state := range []string{"idle", "checked out", "waiting for capacity", "stream open", "stream released"} {
		t.Run(state, func(t *testing.T) {
			conn := &Connection{PoolKey: "pooled", Ready: true, Streams: make(map[uint32]*Stream), lastPoolUse: time.Now().Add(-6 * time.Minute)}
			conn.touch() // Recent wire activity, such as a PING acknowledgment.
			switch state {
			case "checked out":
				if !conn.tryReuse() {
					t.Fatal("checkout failed")
				}
			case "waiting for capacity":
				conn.openingStreams = 1
			case "stream open", "stream released":
				stream := &Stream{ID: 1, done: make(chan struct{})}
				conn.Streams[1] = stream
				if state == "stream released" {
					new(Client).unregisterStream(conn, stream)
				}
			}
			tr := &Transport{connections: map[string]*Connection{conn.PoolKey: conn}}
			tr.checkConnectionHealth()
			_, pooled := tr.connections[conn.PoolKey]
			if pooled != (state != "idle") || conn.isClosed() == pooled {
				t.Fatalf("state %q pooled=%v closed=%v", state, pooled, conn.isClosed())
			}
		})
	}
}

func TestDisableIdleHealthPing(t *testing.T) {
	sock, peer := net.Pipe()
	defer sock.Close()
	defer peer.Close()
	conn := &Connection{Conn: sock, Framer: http2.NewFramer(sock, sock), PoolKey: "idle", disableHealthPing: true, lastPoolUse: time.Now(), LastActivity: time.Now().Add(-time.Minute)}
	tr := &Transport{options: &Options{WriteTimeout: time.Millisecond}, connections: map[string]*Connection{conn.PoolKey: conn}}
	tr.checkConnectionHealth()
	if conn.isClosed() {
		t.Fatal("a blocked health probe closed the socket despite opt-out")
	}
	conn.lastPoolUse = time.Now().Add(-6 * time.Minute)
	tr.checkConnectionHealth()
	if !conn.isClosed() {
		t.Fatal("probe opt-out prevented idle cleanup")
	}
}

func TestFlowControlErrorScope(t *testing.T) {
	var out bytes.Buffer
	conn := &Connection{
		Streams: map[uint32]*Stream{
			1: {ID: 1, PeerWindowSize: maxClientStreamID, rejected: make(chan struct{}), inbox: newFrameInbox(0, 0, false)},
			3: {ID: 3, PeerWindowSize: 12},
		},
		PeerWindowSize: 64,
		windowChanged:  make(chan struct{}),
		Framer:         http2.NewFramer(&out, &out),
	}
	tr := new(Transport)
	update := func(id uint32) error {
		return tr.dispatchFrame(conn, &http2.WindowUpdateFrame{FrameHeader: http2.FrameHeader{StreamID: id}, Increment: 1})
	}
	if err := update(1); err != nil {
		t.Fatalf("stream error stopped connection: %v", err)
	}
	c := new(Client)
	var streamErr http2.StreamError
	err := c.sendData(context.Background(), conn, conn.Streams[1], &DataFrame{Data: []byte("late upload")}, 0)
	if !stderrors.As(err, &streamErr) || streamErr.Code != http2.ErrCodeFlowControl || streamErr.StreamID != 1 || out.Len() != 0 {
		t.Fatalf("upload after flow-control rejection: error=%v, bytes written=%d", err, out.Len())
	}
	_, err = c.readResponse(context.Background(), conn, conn.Streams[1], nil)
	if !stderrors.As(err, &streamErr) || streamErr.Code != http2.ErrCodeFlowControl || streamErr.StreamID != 1 {
		t.Fatalf("stream failure: %v", err)
	}
	frame, err := conn.Framer.ReadFrame()
	reset, ok := frame.(*http2.RSTStreamFrame)
	if err != nil || !ok || reset.StreamID != 1 || reset.ErrCode != http2.ErrCodeFlowControl {
		t.Fatalf("stream reset %v, %v", frame, err)
	}
	if err := update(3); err != nil || conn.Streams[3].PeerWindowSize != 13 {
		t.Fatalf("sibling lost credit: %v", err)
	}
	conn.PeerWindowSize = maxClientStreamID
	err = update(0)
	var code http2.ConnectionError
	if !stderrors.As(err, &code) || http2.ErrCode(code) != http2.ErrCodeFlowControl {
		t.Fatalf("connection failure: %v", err)
	}
	conn.fail(err)
	frame, err = conn.Framer.ReadFrame()
	goaway, ok := frame.(*http2.GoAwayFrame)
	if err != nil || !ok || goaway.ErrCode != http2.ErrCodeFlowControl {
		t.Fatalf("connection shutdown %v, %v", frame, err)
	}
}

type cancelingResponseWriter struct {
	bytes.Buffer
	cancel context.CancelCauseFunc
	cause  error
}

func (w *cancelingResponseWriter) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	w.cancel(w.cause)
	return n, err
}

func TestCancelBeforeQueuedResponseData(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cause := stderrors.New("destination has enough data")
	dst := &cancelingResponseWriter{cancel: cancel, cause: cause}
	stream := &Stream{ID: 1, inbox: newFrameInbox(0, 0, false)}
	stream.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}}})
	stream.inbox.push(frameEvent{kind: fkData, data: []byte("first")})
	stream.inbox.push(frameEvent{kind: fkData, data: []byte("next"), endStream: true})
	var wire bytes.Buffer
	conn := &Connection{Framer: http2.NewFramer(&wire, &wire)}
	resp, err := new(Client).exchange(ctx, conn, stream, &Options{ResponseBodyWriter: dst}, nil)
	if !stderrors.Is(err, cause) || !stderrors.Is(err, context.Canceled) || resp == nil || resp.BodyWriterBytes != 5 || dst.String() != "first" {
		t.Fatalf("accepted=%q err=%v", dst.String(), err)
	}
	f, err := http2.NewFramer(nil, &wire).ReadFrame()
	reset, ok := f.(*http2.RSTStreamFrame)
	if err != nil || !ok || reset.StreamID != 1 || reset.ErrCode != http2.ErrCodeCancel {
		t.Fatalf("frame=%v err=%v", f, err)
	}
}

type testResponseWriter func([]byte) (int, error)

func (w testResponseWriter) Write(p []byte) (int, error) { return w(p) }

func TestExchangePreservesUploadAndResponseErrors(t *testing.T) {
	var wire bytes.Buffer
	conn := &Connection{Framer: http2.NewFramer(&wire, &wire), closedCh: make(chan struct{})}
	stream := &Stream{ID: 1, inbox: newFrameInbox(0, 0, false)}
	stream.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}}})
	stream.inbox.push(frameEvent{kind: fkData, data: []byte("data"), endStream: true})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	writing, uploaded := make(chan struct{}), make(chan struct{})
	sinkErr := stderrors.New("response destination failed")
	opts := &Options{ResponseBodyWriter: testResponseWriter(func([]byte) (int, error) {
		close(writing)
		select {
		case <-uploaded:
			return 1, sinkErr
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	})}
	client := new(Client)
	resp, err := client.exchange(ctx, conn, stream, opts, func(uploadCtx context.Context) error {
		defer close(uploaded)
		select {
		case <-writing:
			return client.sendData(uploadCtx, conn, stream, &DataFrame{Data: []byte("outgoing")}, 15*time.Millisecond)
		case <-uploadCtx.Done():
			return contextFailure(uploadCtx)
		}
	})
	if !stderrors.Is(err, sinkErr) || !rawerrors.IsTimeoutError(err) || stderrors.Is(err, context.Canceled) {
		t.Fatalf("wanted response error and upload window timeout, got %v", err)
	}
	if resp == nil || resp.Status != 200 || !resp.Incomplete || resp.BodyWriterBytes != 1 {
		t.Fatalf("partial response: %+v", resp)
	}
}

func TestContainsUploadErrorKeepsSeparateTimeouts(t *testing.T) {
	readErr := rawerrors.NewTimeoutError("reading response", time.Second)
	uploadErr := rawerrors.NewTimeoutError("waiting for upload credit", time.Second)
	if containsUploadError(readErr, uploadErr) || !containsUploadError(fmt.Errorf("wrapped: %w", uploadErr), uploadErr) {
		t.Fatal("upload error identity must distinguish separate timeouts")
	}
}

func TestPeerResetStopsUpload(t *testing.T) {
	for _, mode := range []string{"available credit", "waiting for credit", "waiting for writer"} {
		t.Run(mode, func(t *testing.T) {
			var outgoing, incoming bytes.Buffer
			local, peer := net.Pipe()
			defer local.Close()
			defer peer.Close()
			if err := http2.NewFramer(&incoming, nil).WriteRSTStream(1, http2.ErrCodeCancel); err != nil {
				t.Fatal(err)
			}
			stream := &Stream{ID: 1, PeerWindowSize: 64, rejected: make(chan struct{}), peerDone: make(chan struct{}), inbox: newFrameInbox(0, 0, false)}
			conn := &Connection{Conn: local, Framer: http2.NewFramer(&outgoing, &incoming), Streams: map[uint32]*Stream{1: stream},
				PeerWindowSize: 64, closedCh: make(chan struct{}), windowChanged: make(chan struct{})}
			if mode == "waiting for credit" {
				stream.PeerWindowSize = 0
			}
			if mode == "waiting for writer" {
				conn.writeMu.Lock()
			}
			stream.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}}})
			stream.inbox.push(frameEvent{kind: fkData, data: []byte("part")})
			frame, err := conn.Framer.ReadFrame()
			if err != nil {
				t.Fatal(err)
			}
			if err := new(Transport).dispatchFrame(conn, frame); err != nil {
				t.Fatal(err)
			}
			c := new(Client)
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			err = c.sendData(ctx, conn, stream, &DataFrame{Data: []byte("stopped")}, 0)
			if mode == "waiting for writer" {
				conn.writeMu.Unlock()
			}
			var reset http2.StreamError
			if !stderrors.As(err, &reset) || reset.StreamID != 1 || reset.Code != http2.ErrCodeCancel || outgoing.Len() != 0 {
				t.Fatalf("upload error=%v, bytes written=%d", err, outgoing.Len())
			}
			resp, err := c.readResponse(ctx, conn, stream, &Options{})
			if !stderrors.As(err, &reset) || resp == nil || !resp.Incomplete || string(resp.Body) != "part" ||
				len(resp.Frames) != 3 || resp.Frames[2].Type() != http2.FrameRSTStream {
				t.Fatalf("partial response=%+v, error=%v", resp, err)
			}
			other := &Stream{ID: 3, PeerWindowSize: 64}
			if err := c.sendData(ctx, conn, other, &DataFrame{Data: []byte("ok"), EndStream: true}, 0); err != nil {
				t.Fatal(err)
			}
			f, err := http2.NewFramer(nil, &outgoing).ReadFrame()
			data, ok := f.(*http2.DataFrame)
			if err != nil || !ok || data.StreamID != other.ID || string(data.Data()) != "ok" || outgoing.Len() != 0 {
				t.Fatalf("other stream frame=%v, error=%v", f, err)
			}
		})
	}
}

func TestPeerResetAfterCompleteResponse(t *testing.T) {
	var outgoing bytes.Buffer
	stream := &Stream{ID: 1, rejected: make(chan struct{}), peerDone: make(chan struct{}), inbox: newFrameInbox(0, 0, false)}
	conn := &Connection{Framer: http2.NewFramer(&outgoing, nil), Streams: map[uint32]*Stream{1: stream}, closedCh: make(chan struct{})}
	conn.routeEvent(1, frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "413"}}})
	conn.routeEvent(1, frameEvent{kind: fkData, data: []byte("limit"), endStream: true})
	conn.routeEvent(1, frameEvent{kind: fkRST, errCode: http2.ErrCodeNo})
	c := new(Client)
	resp, err := c.exchange(context.Background(), conn, stream, &Options{}, func(ctx context.Context) error {
		return c.sendData(ctx, conn, stream, &DataFrame{Data: []byte("stopped"), EndStream: true}, 0)
	})
	if err != nil || resp == nil || resp.Incomplete || resp.Status != 413 || string(resp.Body) != "limit" || outgoing.Len() != 0 {
		t.Fatalf("complete response=%+v, error=%v, bytes written=%d", resp, err, outgoing.Len())
	}
}

type deadlineObserver struct {
	net.Conn
	deadlines chan time.Time
}

func (c deadlineObserver) SetWriteDeadline(deadline time.Time) error {
	err := c.Conn.SetWriteDeadline(deadline)
	c.deadlines <- deadline
	return err
}

func TestEarlyResponseFinishesInFlightWrite(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	deadlines := make(chan time.Time, 3)
	conn := &Connection{Conn: deadlineObserver{client, deadlines}}
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	release := conn.writeDeadline(ctx, 750*time.Millisecond)
	defer release()
	initial := <-deadlines
	written := make(chan error, 1)
	go func() {
		_, err := conn.Conn.Write([]byte("ab"))
		written <- err
	}()
	peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	var buf [2]byte
	if _, err := io.ReadFull(peer, buf[:1]); err != nil {
		t.Fatal(err)
	}
	stop(&responseComplete{request: context.Background()})
	select {
	case cutoff := <-deadlines:
		if !cutoff.Equal(initial) {
			t.Fatalf("write deadline changed from %v to %v", initial, cutoff)
		}
	case <-time.After(time.Second):
		t.Fatal("upload stop did not bound the write")
	}
	if _, err := io.ReadFull(peer, buf[1:]); err != nil || string(buf[:]) != "ab" {
		t.Fatalf("partial write: %q, %v", buf, err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
}

func TestCancelDuringEarlyResponseWriteGrace(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	deadlines := make(chan time.Time, 8)
	wire := deadlineObserver{client, deadlines}
	conn := &Connection{Conn: wire, Framer: http2.NewFramer(wire, wire), closedCh: make(chan struct{})}
	stream := &Stream{ID: 1, inbox: newFrameInbox(0, 0, false)}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	result := make(chan error, 1)
	go func() {
		_, err := new(Client).exchange(ctx, conn, stream, &Options{}, func(upload context.Context) error {
			release := conn.writeDeadline(upload, 0)
			_, err := wire.Write([]byte("ab"))
			release()
			if err != nil {
				conn.fail(err)
			}
			return err
		})
		result <- err
	}()
	peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	var first [1]byte
	if _, err := io.ReadFull(peer, first[:]); err != nil {
		t.Fatal(err)
	}
	stream.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "413"}}, endStream: true})
	select {
	case deadline := <-deadlines:
		if remaining := time.Until(deadline); remaining <= 0 || remaining > time.Second {
			t.Fatalf("unexpected grace for in-flight write: %v", remaining)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unbounded write after early response")
	}
	cause := stderrors.New("user stopped upload")
	cancel(cause)
	select {
	case cutoff := <-deadlines:
		if cutoff.IsZero() || cutoff.After(time.Now()) {
			t.Fatalf("caller cancellation did not interrupt the write: deadline %v", cutoff)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing write deadline after caller cancellation")
	}
	select {
	case err := <-result:
		if !stderrors.Is(err, cause) || !stderrors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("exchange did not return after caller cancellation")
	}
}

func TestEarlyResponseBoundsWriteWithoutConfiguredTimeout(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	conn := &Connection{Conn: client}
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	release := conn.writeDeadline(ctx, 0)
	defer release()
	written := make(chan error, 1)
	go func() {
		_, err := client.Write([]byte("ab"))
		written <- err
	}()
	peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	var first [1]byte
	if _, err := io.ReadFull(peer, first[:]); err != nil {
		t.Fatal(err)
	}
	stop(&responseComplete{request: context.Background()})
	select {
	case err := <-written:
		var timeout net.Error
		if !stderrors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatalf("expected socket write timeout, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("write still blocked after response completed")
	}
}

func TestReadH2CUpgradeInformationalResponses(t *testing.T) {
	const hints = "HTTP/1.1 103 Early Hints\r\nLink: </asset>\r\n\r\n"
	const switching = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"
	for _, tc := range []struct {
		name          string
		response      string
		limit         uint32
		decline       bool
		protocolError bool
	}{
		{name: "exact limit", response: hints + switching, limit: 1},
		{name: "default limit", response: strings.Repeat(hints, 32) + switching},
		{name: "over limit", response: hints + hints + switching, limit: 1, protocolError: true},
		{name: "over default limit", response: strings.Repeat(hints, 33) + switching, protocolError: true},
		{name: "declined", response: hints + "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n", decline: true},
		{name: "wrong protocol", response: hints + strings.Replace(switching, "h2c", "other", 1), protocolError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var frame bytes.Buffer
			w := http2.NewFramer(&frame, nil)
			if err := w.WriteSettings(http2.Setting{ID: http2.SettingMaxConcurrentStreams, Val: 10}); err != nil {
				t.Fatal(err)
			}
			input := bufio.NewReader(io.MultiReader(strings.NewReader(tc.response), &frame))
			err := readH2CUpgrade(input, tc.limit)
			switch {
			case tc.decline:
				if !stderrors.Is(err, ErrUpgradeDeclined) {
					t.Fatalf("decline: %v", err)
				}
			case tc.protocolError:
				if rawerrors.GetErrorType(err) != rawerrors.ErrorTypeProtocol {
					t.Fatalf("protocol error: %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				settings, err := http2.NewFramer(nil, input).ReadFrame()
				if err != nil {
					t.Fatal(err)
				}
				if f, ok := settings.(*http2.SettingsFrame); !ok || f.NumSettings() != 1 {
					t.Fatalf("unexpected frame %#v", settings)
				}
			}
		})
	}
}

func TestGoAwayWithFullRejectedStreamInbox(t *testing.T) {
	makeStream := func(id uint32) *Stream {
		return &Stream{ID: id, inbox: newFrameInbox(0, 0, false), done: make(chan struct{}), rejected: make(chan struct{})}
	}
	survivor, rejected := makeStream(1), makeStream(3)
	conn := &Connection{
		Streams:  map[uint32]*Stream{survivor.ID: survivor, rejected.ID: rejected},
		closedCh: make(chan struct{}),
	}
	rejected.inbox.push(frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}}})
	rejected.inbox.push(frameEvent{kind: fkData, data: []byte("partial")})
	rejected.inbox.byteLimit = rejected.inbox.bytes

	var frames bytes.Buffer
	w := http2.NewFramer(&frames, nil)
	for _, debug := range []string{"first cut", "second notice"} {
		if err := w.WriteGoAway(survivor.ID, http2.ErrCodeNo, []byte(debug)); err != nil {
			t.Fatal(err)
		}
	}
	fr := http2.NewFramer(nil, &frames)
	tr := new(Transport)
	routed := make(chan error, 1)
	go func() {
		for range 2 {
			f, err := fr.ReadFrame()
			if err != nil {
				routed <- err
				return
			}
			if err := tr.dispatchFrame(conn, f); err != nil {
				routed <- err
				return
			}
		}
		conn.routeEvent(survivor.ID, frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}}})
		conn.routeEvent(survivor.ID, frameEvent{kind: fkData, data: []byte("complete"), endStream: true})
		routed <- nil
	}()
	select {
	case err := <-routed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		close(rejected.done)
		t.Fatal("full rejected stream inbox blocked delivery to the accepted stream")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client := new(Client)
	resp, err := client.readResponse(ctx, conn, survivor, nil)
	if err != nil || resp == nil || string(resp.Body) != "complete" {
		t.Fatalf("accepted stream: response=%v err=%v", resp, err)
	}
	resp, err = client.readResponse(ctx, conn, rejected, nil)
	var peerErr http2.GoAwayError
	if !stderrors.As(err, &peerErr) || peerErr.LastStreamID != survivor.ID || peerErr.DebugData != "first cut" ||
		resp == nil || !resp.Incomplete || string(resp.Body) != "partial" {
		t.Fatalf("rejected stream: response=%v err=%v", resp, err)
	}
}

func TestResponseQueueLimitPreservesOtherStreams(t *testing.T) {
	slow := &Stream{ID: 1, PeerWindowSize: 64, rejected: make(chan struct{}), inbox: newFrameInbox(0, 0, false)}
	fast := &Stream{ID: 3, inbox: newFrameInbox(0, 0, false)}
	var wire bytes.Buffer
	conn := &Connection{Framer: http2.NewFramer(&wire, &wire), PeerWindowSize: 64, Streams: map[uint32]*Stream{1: slow, 3: fast}}
	headers := frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}}}
	conn.routeEvent(1, headers)
	conn.routeEvent(1, frameEvent{kind: fkData, data: []byte("prefix")})
	slow.inbox.byteLimit = slow.inbox.bytes
	conn.routeEvent(1, frameEvent{kind: fkData, data: []byte("excess")})
	conn.routeEvent(1, frameEvent{kind: fkData, data: []byte("late")})
	frame, err := conn.Framer.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	reset, ok := frame.(*http2.RSTStreamFrame)
	if !ok || reset.StreamID != slow.ID || reset.ErrCode != http2.ErrCodeCancel || wire.Len() != 0 {
		t.Fatalf("expected only stream 1 CANCEL, got %v", frame)
	}
	client := new(Client)
	if err := client.sendData(context.Background(), conn, slow, &DataFrame{Data: []byte("late upload")}, 0); !stderrors.Is(err, ErrResponseQueueLimit) || wire.Len() != 0 {
		t.Fatalf("upload after queue overflow: error=%v, written=%d", err, wire.Len())
	}

	conn.routeEvent(3, headers)
	conn.routeEvent(3, frameEvent{kind: fkData, data: []byte("complete"), endStream: true})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	resp, err := client.readResponse(ctx, conn, fast, nil)
	if err != nil || resp == nil || string(resp.Body) != "complete" {
		t.Fatalf("other stream: response=%v err=%v", resp, err)
	}
	resp, err = client.readResponse(ctx, conn, slow, nil)
	if !stderrors.Is(err, ErrResponseQueueLimit) || resp == nil || !resp.Incomplete || string(resp.Body) != "prefix" {
		t.Fatalf("limited stream: response=%v err=%v", resp, err)
	}
	if wire.Len() != 0 {
		t.Fatal("response reader sent a duplicate reset")
	}
}

func TestChargeReceiveWindowBoundaries(t *testing.T) {
	stream := &Stream{ID: 3, receiveWindow: 8}
	conn := &Connection{
		receiveWindow:     32,
		Streams:           map[uint32]*Stream{stream.ID: stream},
		upgradeStreamOpen: true, upgradeWindow: 4,
	}
	if err := conn.chargeReceiveWindow(1, 4); err != nil || conn.upgradeWindow != 0 {
		t.Fatalf("upgrade credit=%d err=%v", conn.upgradeWindow, err)
	}
	if err := conn.chargeReceiveWindow(stream.ID, 8); err != nil || stream.receiveWindow != 0 {
		t.Fatalf("stream credit=%d err=%v", stream.receiveWindow, err)
	}
	if err := conn.chargeReceiveWindow(stream.ID, 0); err != nil {
		t.Fatalf("empty DATA at zero window: %v", err)
	}
	var streamErr http2.StreamError
	err := conn.chargeReceiveWindow(stream.ID, 1)
	if !stderrors.As(err, &streamErr) || streamErr.StreamID != stream.ID || streamErr.Code != http2.ErrCodeFlowControl ||
		conn.receiveWindow != 19 || stream.receiveWindow != 0 {
		t.Fatalf("stream boundary: connection credit=%d stream credit=%d err=%v", conn.receiveWindow, stream.receiveWindow, err)
	}
	stream.endReceive()
	if err := conn.chargeReceiveWindow(stream.ID, 19); err != nil || conn.receiveWindow != 0 {
		t.Fatalf("late DATA connection credit=%d err=%v", conn.receiveWindow, err)
	}
	var connErr http2.ConnectionError
	err = conn.chargeReceiveWindow(stream.ID, 1)
	if !stderrors.As(err, &connErr) || http2.ErrCode(connErr) != http2.ErrCodeFlowControl || conn.receiveWindow != 0 {
		t.Fatalf("connection boundary: credit=%d err=%v", conn.receiveWindow, err)
	}
}

func TestControlFrameTimeoutWakesStreams(t *testing.T) {
	for _, mode := range []string{"ping", "settings", "receive credit", "contended send credit"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			socket, peer := net.Pipe()
			defer socket.Close()
			defer peer.Close()
			conn := &Connection{
				Conn: socket, Framer: http2.NewFramer(socket, socket),
				closedCh: make(chan struct{}), Streams: make(map[uint32]*Stream),
				receiveWindow: 65535, WindowSize: 65535, windowChanged: make(chan struct{}),
				controlWriteTimeout: 45 * time.Millisecond,
			}
			headers := frameEvent{kind: fkHeaders, headers: []hpack.HeaderField{{Name: ":status", Value: "200"}}}
			for _, id := range []uint32{1, 3} {
				stream := &Stream{ID: id, inbox: newFrameInbox(65535, 0, false), receiveWindow: 65535}
				stream.inbox.push(headers)
				conn.Streams[id] = stream
			}
			if mode == "contended send credit" {
				conn.writeMu.Lock()
				defer conn.writeMu.Unlock()
			}
			tr := new(Transport)
			tr.wg.Add(1)
			go tr.runReadLoop(conn)
			peer.SetWriteDeadline(time.Now().Add(time.Second))
			fr := http2.NewFramer(peer, peer)
			var err error
			switch mode {
			case "ping":
				err = fr.WritePing(false, [8]byte{1})
			case "settings":
				err = fr.WriteSettings()
			case "receive credit":
				err = fr.WriteData(1, false, make([]byte, receiveCreditBatch))
			case "contended send credit":
				err = fr.WriteWindowUpdate(0, 1)
			}
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			for _, id := range []uint32{1, 3} {
				resp, err := new(Client).readResponse(ctx, conn, conn.Streams[id], nil)
				if ctx.Err() != nil || rawerrors.GetErrorType(err) != rawerrors.ErrorTypeTimeout ||
					!rawerrors.IsTimeoutError(err) || !strings.Contains(err.Error(), "45ms") || resp == nil || !resp.Incomplete {
					t.Fatalf("stream %d did not receive control timeout: has response=%t err=%v", id, resp != nil, err)
				}
				if mode == "receive credit" && id == 1 && len(resp.Body) != receiveCreditBatch {
					t.Fatalf("lost queued DATA: %d bytes", len(resp.Body))
				}
			}
			tr.wg.Wait()
		})
	}
}
