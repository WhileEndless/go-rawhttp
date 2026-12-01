package integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
)

func TestNodeFormUploads(t *testing.T) {
	if os.Getenv("RAWHTTP_TEST_NODE") != "1" {
		t.Skip("set RAWHTTP_TEST_NODE=1 with Node.js 18 or later installed")
	}
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "node", "testdata/forms.cjs", proto)
			cmd.Stderr = os.Stderr
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { cancel(); cmd.Wait() }()
			scanner := bufio.NewScanner(stdout)
			if !scanner.Scan() {
				t.Fatalf("listener: %v", scanner.Err())
			}
			port, err := strconv.ParseUint(scanner.Text(), 10, 16)
			if err != nil || port == 0 {
				t.Fatalf("listener port %q", scanner.Text())
			}
			target := fmt.Sprintf("http://127.0.0.1:%d/", port)
			s := raw.NewSender()
			defer s.Close()
			send := func(body io.Reader, length int64, contentType string, want [][]string) {
				t.Helper()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, body)
				if err != nil {
					t.Fatal(err)
				}
				req.ContentLength = length
				req.Header.Set("Content-Type", contentType)
				resp, err := s.DoStream(req, raw.Options{Protocol: proto})
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var got struct {
					Version                  int
					Length, TransferEncoding string
					Parts                    [][]string
				}
				if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
					t.Fatal(err)
				}
				var wantLength, wantEncoding string
				if length >= 0 {
					wantLength = strconv.FormatInt(length, 10)
				} else if proto == "http/1.1" {
					wantEncoding = "chunked"
				}
				if got.Length != wantLength || got.TransferEncoding != wantEncoding {
					t.Fatalf("origin framing: length %q, encoding %q; want %q, %q", got.Length, got.TransferEncoding, wantLength, wantEncoding)
				}
				if resp.StatusCode != 200 || (got.Version == 2) != (proto == "http/2") || !reflect.DeepEqual(got.Parts, want) {
					t.Fatalf("status %d, received %+v", resp.StatusCode, got)
				}
			}
			fields := [][]string{{"item", "a+b & ç"}, {"item", ""}, {"empty", ""}}
			encoded := "item=a%2Bb+%26+%C3%A7&item=&empty="
			send(strings.NewReader(encoded), int64(len(encoded)), "application/x-www-form-urlencoded", fields)

			source, sink := io.Pipe()
			defer source.Close()
			form := multipart.NewWriter(sink)
			contentType := form.FormDataContentType()
			block := bytes.Repeat([]byte{0, 255, 13, 10}, 8192)
			const blocks = 64
			digest := sha256.New()
			for range blocks {
				digest.Write(block)
			}
			want := append(fields, []string{"file", "sample.bin", strconv.Itoa(len(block) * blocks), fmt.Sprintf("%x", digest.Sum(nil))})
			done := make(chan error, 1)
			go func() {
				var err error
				for _, field := range fields {
					if err = form.WriteField(field[0], field[1]); err != nil {
						break
					}
				}
				if err == nil {
					var part io.Writer
					part, err = form.CreateFormFile("file", "sample.bin")
					for i := 0; err == nil && i < blocks; i++ {
						_, err = part.Write(block)
					}
				}
				if err == nil {
					err = form.Close()
				}
				sink.CloseWithError(err)
				done <- err
			}()
			send(source, -1, contentType, want)
			if err := <-done; err != nil {
				t.Fatal(err)
			}

			// Keep only multipart metadata in memory for an upload that requires a length.
			file, err := os.Create(filepath.Join(t.TempDir(), "résumé.bin"))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			for range blocks {
				if _, err := file.Write(block); err != nil {
					t.Fatal(err)
				}
			}
			info, err := file.Stat()
			if err != nil {
				t.Fatal(err)
			}
			var metadata bytes.Buffer
			fixed := multipart.NewWriter(&metadata)
			if err := fixed.WriteField("item", "before"); err != nil {
				t.Fatal(err)
			}
			if _, err := fixed.CreateFormFile("file", info.Name()); err != nil {
				t.Fatal(err)
			}
			split := metadata.Len()
			if _, err := fixed.CreateFormFile("file", "empty.bin"); err != nil {
				t.Fatal(err)
			}
			if err := fixed.WriteField("item", "after"); err != nil {
				t.Fatal(err)
			}
			if err := fixed.Close(); err != nil {
				t.Fatal(err)
			}

			body := io.MultiReader(bytes.NewReader(metadata.Bytes()[:split]),
				io.NewSectionReader(file, 0, info.Size()), bytes.NewReader(metadata.Bytes()[split:]))
			send(body, int64(metadata.Len())+info.Size(), fixed.FormDataContentType(), [][]string{
				{"item", "before"},
				{"file", info.Name(), strconv.FormatInt(info.Size(), 10), fmt.Sprintf("%x", digest.Sum(nil))},
				{"file", "empty.bin", "0", fmt.Sprintf("%x", sha256.Sum256(nil))},
				{"item", "after"},
			})
		})
	}
}

func TestMultipartSourceFailure(t *testing.T) {
	for _, proto := range []string{"http/1.1", "http/2"} {
		t.Run(proto, func(t *testing.T) {
			prefix := bytes.Repeat([]byte{0, 255, 13, 7}, 8192)
			received := make(chan struct{})
			peerDone := make(chan error, 1)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				form, err := req.MultipartReader()
				if err != nil {
					peerDone <- err
					return
				}
				part, err := form.NextPart()
				if err != nil {
					peerDone <- err
					return
				}
				got := make([]byte, len(prefix))
				if _, err := io.ReadFull(part, got); err != nil {
					peerDone <- err
					return
				}
				if !bytes.Equal(got, prefix) || part.FileName() != "sample.bin" || part.FormName() != "file" {
					peerDone <- errors.New("wrong multipart field or prefix")
					return
				}
				close(received)
				n, err := io.Copy(io.Discard, part)
				if n != 0 || err == nil {
					peerDone <- fmt.Errorf("expected incomplete part after prefix, additional bytes=%d err=%v", n, err)
					return
				}
				peerDone <- nil
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			pr, pw := io.Pipe()
			defer pr.Close()
			form := multipart.NewWriter(pw)
			req, err := http.NewRequestWithContext(ctx, "POST", srv.URL, pr)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", form.FormDataContentType())
			sourceErr := errors.New("file read interrupted")
			go func() {
				part, err := form.CreateFormFile("file", "sample.bin")
				if err == nil {
					_, err = part.Write(prefix)
				}
				// Fail the producer only after the peer has confirmed the prefix.
				if err == nil {
					select {
					case <-received:
						err = sourceErr
					case <-ctx.Done():
						err = ctx.Err()
					}
				}
				pw.CloseWithError(err)
			}()
			sender := raw.NewSender()
			defer sender.Close()
			resp, err := sender.DoStream(req, raw.Options{Protocol: proto, InsecureTLS: true})
			if resp != nil {
				defer resp.Body.Close()
			}
			if !errors.Is(err, sourceErr) || raw.GetErrorType(err) != "io" {
				t.Fatalf("source error category=%q err=%v", raw.GetErrorType(err), err)
			}
			select {
			case err := <-peerDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("peer remained blocked reading incomplete part")
			}
		})
	}
}
