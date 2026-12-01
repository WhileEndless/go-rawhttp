package nginx_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"github.com/gobwas/ws"
	"github.com/gorilla/websocket"
)

// verify.sh starts NGINX and mounts the fixture directory at /fixture.
func TestWebSocketProxy(t *testing.T) {
	dir := os.Getenv("FIXTURE_DIR")
	payload, err := os.ReadFile(filepath.Join(dir, "data.bin"))
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(filepath.Join(dir, "cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "echo.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chmod(path, 0666); err != nil {
		t.Fatal(err)
	}

	const fragmentSize = 64 << 10
	reply := append([]byte("received:"), payload...)
	upgrader := websocket.Upgrader{Subprotocols: []string{"echo"}}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if r.URL.Query().Get("stop") == "mid-message" {
			// Send a complete non-final fragment, then drop the upstream socket.
			fragment := ws.NewFrame(ws.OpBinary, false, payload[:fragmentSize])
			if err := ws.WriteFrame(conn.UnderlyingConn(), fragment); err != nil {
				t.Error(err)
			}
			return
		}
		kind, got, err := conn.ReadMessage()
		if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(got, payload) {
			t.Errorf("upstream received type %d, %d bytes, error %v", kind, len(got), err)
			return
		}
		if err := conn.WriteMessage(websocket.BinaryMessage, reply); err != nil {
			t.Error(err)
			return
		}
		if err := conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1000, "verified")); err != nil {
			t.Error(err)
		}
	})}
	go server.Serve(listener)
	defer server.Close()
	sender := raw.NewSender()
	defer sender.Close()
	for _, tc := range []struct{ name, addr string }{{"ws", "WS_ADDR"}, {"wss", "WSS_ADDR"}} {
		for _, mode := range []string{"echo", "interrupted"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				opts := raw.WebSocketOptions{Subprotocols: []string{"echo"}, Header: http.Header{"X-Fixture": {"ws-proxy-" + tc.name + "-" + mode}}}
				opts.Transport.CustomCACerts = [][]byte{ca}
				target := tc.name + "://" + os.Getenv(tc.addr) + "/websocket"
				if mode == "interrupted" {
					target += "?stop=mid-message"
				}
				conn, resp, err := sender.DialWebSocket(ctx, target, opts)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if resp.StatusCode != 101 || conn.Subprotocol() != "echo" {
					t.Fatalf("handshake %d %q", resp.StatusCode, conn.Subprotocol())
				}
				deadline, _ := ctx.Deadline()
				conn.SetReadDeadline(deadline)
				conn.SetWriteDeadline(deadline)
				if mode == "interrupted" {
					kind, reader, err := conn.NextReader()
					if err != nil || kind != websocket.BinaryMessage {
						t.Fatalf("message type %d: %v", kind, err)
					}
					got, err := io.ReadAll(reader)
					if !websocket.IsCloseError(err, websocket.CloseAbnormalClosure) || !bytes.Equal(got, payload[:fragmentSize]) {
						t.Fatalf("interrupted message: %d bytes, error %v", len(got), err)
					}
					return
				}
				if err := conn.WriteMessage(websocket.BinaryMessage, payload); err != nil {
					t.Fatal(err)
				}
				kind, got, err := conn.ReadMessage()
				if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(got, reply) {
					t.Fatalf("client received type %d, %d bytes, error %v", kind, len(got), err)
				}
				_, _, err = conn.ReadMessage()
				if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
					t.Fatalf("close: %v", err)
				}
			})
		}
	}
}

func TestNGINXRepeatedCookies(t *testing.T) {
	host, port, err := net.SplitHostPort(os.Getenv("COOKIE_ADDR"))
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(filepath.Join(os.Getenv("FIXTURE_DIR"), "cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile(filepath.Join(os.Getenv("FIXTURE_DIR"), "data.bin"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"id=root; Path=/; Expires=Wed, 09 Jun 2027 10:18:14 GMT", "id=app; Path=/app; HttpOnly"}
	s := raw.NewSender()
	defer s.Close()
	for _, proto := range []string{"http/1.1", "http/2"} {
		opts := raw.DefaultOptions("https", host, n)
		opts.Protocol = proto
		opts.CustomCACerts = [][]byte{ca}
		for _, storage := range []string{"memory", "disk"} {
			t.Run(proto+"/"+storage, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				storeOpts := opts
				marker := "cookies"
				if storage == "disk" {
					storeOpts.BodyMemLimit = 1024
					marker = "cookies-spilled"
				}
				request := fmt.Sprintf("GET /cookies HTTP/1.1\r\nHost: localhost\r\nX-Fixture: %s\r\n\r\n", marker)
				resp, err := s.Do(ctx, []byte(request), storeOpts)
				if resp != nil {
					defer resp.Close()
				}
				if err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != 200 || resp.BodyBytes != int64(len(fixture)) || !slices.Equal(resp.HeaderValues("Set-Cookie"), want) {
					t.Fatalf("status %d cookies %q body bytes %d", resp.StatusCode, resp.HeaderValues("Set-Cookie"), resp.BodyBytes)
				}
				if storage == "memory" {
					if !bytes.Equal(resp.Body.Bytes(), fixture) {
						t.Fatal("in-memory response differs from fixture")
					}
					return
				}
				if !resp.Body.IsSpilled() {
					t.Fatal("response did not spill to disk")
				}
				path := resp.Body.Path()
				reader, err := resp.Body.Reader()
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				if err := resp.Close(); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("spill file cleanup: stat returned %v", err)
				}
				sum := sha256.New()
				n, err := io.Copy(sum, reader)
				wantSum := sha256.Sum256(fixture)
				if err != nil || n != int64(len(fixture)) || !bytes.Equal(sum.Sum(nil), wantSum[:]) {
					t.Fatalf("post-close reader returned %d bytes, digest %x, error %v", n, sum.Sum(nil), err)
				}
			})
		}
		t.Run(proto+"/streamed-range", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+os.Getenv("COOKIE_ADDR")+"/cookies", nil)
			if err != nil {
				t.Fatal(err)
			}
			start := len(fixture) / 2
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
			req.Header.Set("X-Fixture", "cookies-stream")
			resp, err := s.DoStream(req, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusPartialContent || !slices.Equal(resp.Header.Values("Set-Cookie"), want) {
				t.Fatalf("status %d cookies %q", resp.StatusCode, resp.Header.Values("Set-Cookie"))
			}
			wantRange := fmt.Sprintf("bytes %d-%d/%d", start, len(fixture)-1, len(fixture))
			if got := resp.Header.Get("Content-Range"); got != wantRange {
				t.Fatalf("Content-Range %q, want %q", got, wantRange)
			}
			digest := sha256.New()
			count, err := io.Copy(digest, resp.Body)
			wantDigest := sha256.Sum256(fixture[start:])
			if err != nil || count != int64(len(fixture)-start) || !bytes.Equal(digest.Sum(nil), wantDigest[:]) {
				t.Fatalf("streamed %d bytes, digest %x, error %v", count, digest.Sum(nil), err)
			}
		})
	}
}
