package integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
	"github.com/gorilla/websocket"
)

func TestNodeHTTP2WebSocket(t *testing.T) {
	if os.Getenv("RAWHTTP_TEST_NODE") != "1" {
		t.Skip("set RAWHTTP_TEST_NODE=1 with node and ws installed")
	}
	for _, scheme := range []string{"ws", "wss"} {
		t.Run(scheme, func(t *testing.T) { testNodeEcho(t, scheme, 0) })
	}
	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		t.Run(tls.VersionName(version), func(t *testing.T) { testNodeEcho(t, "wss", version) })
	}
}

func testNodeEcho(t *testing.T, scheme string, version uint16) {
	opts := raw.WebSocketOptions{Subprotocols: []string{"binary.echo"}}
	args := []string{"testdata/websocket_h2.cjs"}
	if scheme == "wss" {
		cert, err := generateSelfSigned()
		if err != nil {
			t.Fatal(err)
		}
		key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
		if err := os.WriteFile(certPath, certPEM, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600); err != nil {
			t.Fatal(err)
		}
		args = append(args, certPath, keyPath)
		opts.Transport.CustomCACerts = [][]byte{certPEM}
		opts.Transport.MinTLSVersion, opts.Transport.MaxTLSVersion = version, version
		if version == tls.VersionTLS12 {
			opts.Transport.CipherSuites = []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", args...)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			cmd.Wait()
		}
	}()
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		t.Fatalf("node server startup: %v", scanner.Err())
	}
	port, err := strconv.Atoi(scanner.Text())
	if err != nil || port < 1 || port > 65535 {
		t.Fatalf("unexpected listener port %q", scanner.Text())
	}
	s := raw.NewSender()
	defer s.Close()
	checkTLS := func(resp *http.Response, alpn string) {
		t.Helper()
		state := resp.TLS
		if state == nil || len(state.VerifiedChains) == 0 || version != 0 && state.Version != version || state.NegotiatedProtocol != alpn || resp.Header.Get("X-Peer-Cipher") != tls.CipherSuiteName(state.CipherSuite) {
			t.Fatalf("client TLS state %+v, peer cipher %q", state, resp.Header.Get("X-Peer-Cipher"))
		}
		if version == tls.VersionTLS12 && state.CipherSuite != opts.Transport.CipherSuites[0] {
			t.Fatalf("cipher %x", state.CipherSuite)
		}
	}
	if scheme == "wss" {
		upgrade, resp, err := s.DialWebSocket(ctx, scheme+"://127.0.0.1:"+strconv.Itoa(port)+"/upgrade", opts)
		if err != nil {
			t.Fatal(err)
		}
		defer upgrade.Close()
		checkTLS(resp, "http/1.1")
		deadline, _ := ctx.Deadline()
		upgrade.SetReadDeadline(deadline)
		if err := upgrade.WriteMessage(websocket.BinaryMessage, []byte{0, 255}); err != nil {
			t.Fatal(err)
		}
		kind, data, err := upgrade.ReadMessage()
		if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(data, []byte{0, 255}) {
			t.Fatalf("Upgrade echo %x, kind %d, error %v", data, kind, err)
		}
		if err := upgrade.Close(); err != nil {
			t.Fatal(err)
		}
	}
	target := scheme + "://127.0.0.1:" + strconv.Itoa(port) + "/echo%2Fbytes?value=%2B"
	if version == tls.VersionTLS12 {
		disjoint := opts
		disjoint.Transport.CipherSuites = []uint16{tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384}
		conn, resp, err := s.DialHTTP2WebSocket(ctx, target, disjoint)
		if conn != nil {
			conn.Close()
		}
		if resp != nil {
			resp.Body.Close()
		}
		if conn != nil || resp != nil || raw.GetErrorType(err) != "tls" {
			t.Fatalf("disjoint suites: session %t, response %t, error %v", conn != nil, resp != nil, err)
		}
	}
	conn, resp, err := s.DialHTTP2WebSocket(ctx, target, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if resp.StatusCode != 200 || conn.Subprotocol() != "binary.echo" {
		t.Fatalf("handshake %v protocol %q", resp.Status, conn.Subprotocol())
	}
	if scheme == "wss" {
		checkTLS(resp, "h2")
	}
	payload := make([]byte, 128<<10)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	if n, err := conn.WriteBinaryFrom(bytes.NewReader(payload)); err != nil || n != int64(len(payload)) {
		t.Fatalf("sent %d bytes, error %v", n, err)
	}
	var echoed bytes.Buffer
	kind, n, err := conn.ReadMessageTo(&echoed)
	if err != nil || kind != websocket.BinaryMessage || n != int64(len(payload)) || !bytes.Equal(payload, echoed.Bytes()) {
		t.Fatalf("echo kind %d, bytes %d, error %v", kind, n, err)
	}
	_, _, err = conn.ReadMessage()
	var closed *websocket.CloseError
	if !errors.As(err, &closed) || closed.Code != 1000 || closed.Text != "received" {
		t.Fatalf("close response: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}
