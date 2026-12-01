package rawhttp_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	"github.com/gorilla/websocket"
	"golang.org/x/net/http2"
)

// Run alone so that process-wide counters describe this workload.
func TestStoredResponseResources(t *testing.T) {
	if os.Getenv("RAWHTTP_TEST_RESOURCES") != "1" {
		t.Skip("set RAWHTTP_TEST_RESOURCES=1 for the isolated Linux resource test")
	}
	const workers, perWorker, waves = 8, 16, 10
	payload := bytes.Repeat([]byte{0, 255, 1, 127}, 32<<10)
	want := sha256.Sum256(payload)
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write(payload)
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			s := raw.NewSender()
			defer s.Close()
			addr := server.Listener.Addr().(*net.TCPAddr)
			opts := raw.DefaultOptions("https", addr.IP.String(), addr.Port)
			opts.Protocol, opts.InsecureTLS, opts.ReuseConnection = proto, true, true
			opts.BodyMemLimit = 1024
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			requestBytes := request("GET", "/")
			one := func() (err error) {
				resp, err := s.Do(ctx, requestBytes, opts)
				if resp != nil {
					defer func() {
						if closeErr := resp.Close(); err == nil {
							err = closeErr
						}
					}()
				}
				if err != nil {
					return err
				}
				if !resp.Body.IsSpilled() || resp.BodyBytes != int64(len(payload)) {
					return fmt.Errorf("spill=%t body bytes=%d", resp.Body.IsSpilled(), resp.BodyBytes)
				}
				r, err := resp.Body.Reader()
				if err != nil {
					return err
				}
				digest := sha256.New()
				n, readErr := io.Copy(digest, r)
				closeErr := r.Close()
				if readErr != nil {
					return readErr
				}
				if closeErr != nil {
					return closeErr
				}
				if n != int64(len(payload)) || !bytes.Equal(digest.Sum(nil), want[:]) {
					return fmt.Errorf("incorrect response digest or length %d", n)
				}
				return nil
			}
			baseFD, baseG := sampleResources(t, dir, "server ready")
			for wave := 1; wave <= waves; wave++ {
				runResourceWave(t, workers, perWorker, one)
				sampleResources(t, dir, fmt.Sprintf("after %d responses", wave*workers*perWorker))
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			server.Close()
			waitResourceCleanup(t, dir, baseFD, baseG)
		})
	}
}

func sampleResources(t *testing.T, dir, stage string) (int, int) {
	runtime.GC()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	fd, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("%s: %d spill files left, error %v", stage, len(files), err)
	}
	g := runtime.NumGoroutine()
	t.Logf("%s fd=%d goroutines=%d heap_live_bytes=%d spill_files=%d", stage, len(fd), g, mem.HeapAlloc, len(files))
	return len(fd), g
}

func runResourceWave(t *testing.T, workers, perWorker int, one func() error) {
	t.Helper()
	var wg sync.WaitGroup
	failures := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				if err := one(); err != nil {
					failures <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
}

func waitResourceCleanup(t *testing.T, dir string, baseFD, baseG int) {
	t.Helper()
	end := time.Now().Add(3 * time.Second)
	for {
		fd, g := sampleResources(t, dir, "closed")
		if fd <= baseFD && g <= baseG {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("resources did not settle to baseline fd=%d goroutines=%d", baseFD, baseG)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestWebSocketResources(t *testing.T) {
	if os.Getenv("RAWHTTP_TEST_RESOURCES") != "1" {
		t.Skip("set RAWHTTP_TEST_RESOURCES=1 and GODEBUG=http2xconnect=1 for the isolated Linux resource test")
	}
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			upgrader := websocket.Upgrader{}
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor == 1 {
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					kind, p, err := conn.ReadMessage()
					if err == nil {
						err = conn.WriteMessage(kind, p)
					}
					if err != nil {
						t.Error(err)
					}
					return
				}
				if r.Method != "CONNECT" || r.Header.Get(":protocol") != "websocket" {
					t.Error("unexpected extended CONNECT")
					w.WriteHeader(400)
					return
				}
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				p, err := wsutil.ReadClientBinary(struct {
					io.Reader
					io.Writer
				}{r.Body, w})
				if err == nil {
					err = wsutil.WriteServerBinary(w, p)
				}
				if err == nil {
					err = ws.WriteFrame(w, ws.NewCloseFrame(websocket.FormatCloseMessage(1000, "")))
				}
				if err == nil {
					w.(http.Flusher).Flush()
					reply, readErr := ws.ReadFrame(r.Body)
					err = readErr
					if err == nil && reply.Header.OpCode != ws.OpClose {
						err = fmt.Errorf("unexpected close reply %v", reply.Header.OpCode)
					}
				}
				if err != nil {
					t.Error(err)
				}
			}))
			server.EnableHTTP2 = true
			if err := http2.ConfigureServer(server.Config, new(http2.Server)); err != nil {
				t.Fatal(err)
			}
			server.TLS = server.Config.TLSConfig
			server.StartTLS()
			defer server.Close()
			s := raw.NewSender()
			defer s.Close()
			target := "ws" + strings.TrimPrefix(server.URL, "http")
			payload := bytes.Repeat([]byte{0, 127, 255, 1}, 16<<10)
			opts := raw.WebSocketOptions{Transport: raw.Options{InsecureTLS: true}}
			one := func() error {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				deadline, _ := ctx.Deadline()
				var kind int
				var p []byte
				var err error
				if proto == "http/2" {
					conn, resp, dialErr := s.DialHTTP2WebSocket(ctx, target, opts)
					if dialErr != nil {
						if resp != nil {
							resp.Body.Close()
						}
						return dialErr
					}
					defer conn.Close()
					conn.SetReadDeadline(deadline)
					if err = conn.WriteMessageContext(ctx, websocket.BinaryMessage, payload); err == nil {
						kind, p, err = conn.ReadMessage()
						if err == nil {
							_, _, closeErr := conn.ReadMessage()
							if !websocket.IsCloseError(closeErr, websocket.CloseNormalClosure) {
								return fmt.Errorf("expected normal WebSocket close, got %v", closeErr)
							}
						}
					}
				} else {
					conn, resp, dialErr := s.DialWebSocket(ctx, target, opts)
					if dialErr != nil {
						if resp != nil {
							resp.Body.Close()
						}
						return dialErr
					}
					defer conn.Close()
					conn.SetReadDeadline(deadline)
					conn.SetWriteDeadline(deadline)
					if err = conn.WriteMessage(websocket.BinaryMessage, payload); err == nil {
						kind, p, err = conn.ReadMessage()
					}
				}
				if err != nil {
					return err
				}
				if kind != websocket.BinaryMessage || !bytes.Equal(p, payload) {
					return fmt.Errorf("invalid echo kind=%d length=%d", kind, len(p))
				}
				return nil
			}
			baseFD, baseG := sampleResources(t, dir, "server ready")
			for wave := 1; wave <= 5; wave++ {
				runResourceWave(t, 4, 16, one)
				sampleResources(t, dir, fmt.Sprintf("after %d sessions", wave*64))
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			server.Close()
			waitResourceCleanup(t, dir, baseFD, baseG)
			if proto == "http/2" {
				// x/net/http2 v0.47 may retain a closed direct ClientConn for
				// five seconds before its delayed pool cleanup fires.
				time.Sleep(6 * time.Second)
				sampleResources(t, dir, "six seconds after close")
			}
		})
	}
}
