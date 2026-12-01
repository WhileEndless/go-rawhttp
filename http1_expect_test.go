package rawhttp_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	raw "github.com/WhileEndless/go-rawhttp"
)

func TestExpectContinue(t *testing.T) {
	const body = "hello"
	const wire = "POST / HTTP/1.1\r\nHost: localhost\r\nExpect: 100-continue\r\nContent-Length: 5\r\n\r\n" + body
	for _, mode := range []string{"continue", "silent", "early", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			opts := peer(t, func(c net.Conn) error {
				reader := bufio.NewReader(c)
				req, err := http.ReadRequest(reader)
				if err != nil {
					return err
				}
				if reader.Buffered() != 0 {
					return fmt.Errorf("body arrived with headers")
				}
				if mode == "cancel" {
					cancel()
				} else if mode == "early" {
					fmt.Fprint(c, "HTTP/1.1 413 Too Large\r\nContent-Length: 0\r\n\r\n")
				} else {
					if mode == "continue" {
						fmt.Fprint(c, "HTTP/1.1 103 Early Hints\r\n\r\n")
						c.SetReadDeadline(time.Now().Add(15 * time.Millisecond))
						_, err := reader.Peek(1)
						var ne net.Error
						if !errors.As(err, &ne) || !ne.Timeout() {
							return fmt.Errorf("body before 100: %v", err)
						}
						c.SetReadDeadline(time.Now().Add(time.Second))
						fmt.Fprint(c, "HTTP/1.1 100 Continue\r\n\r\n")
					}
					got, err := io.ReadAll(req.Body)
					if err != nil || string(got) != body {
						return fmt.Errorf("body %q: %v", got, err)
					}
					fmt.Fprint(c, "HTTP/1.1 201 Created\r\nContent-Length: 0\r\n\r\n")
				}
				_, err = reader.ReadByte()
				if err != io.EOF {
					return fmt.Errorf("extra body or missing close: %v", err)
				}
				return nil
			})
			if mode == "silent" {
				opts.ExpectContinueTimeout = 20 * time.Millisecond
			}
			sender := raw.NewSender()
			defer sender.Close()
			resp, err := sender.Do(ctx, []byte(wire), opts)
			if resp != nil {
				defer resp.Close()
			}
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				return
			}
			want := 201
			if mode == "early" {
				want = 413
			}
			if err != nil || resp.StatusCode != want {
				t.Fatalf("response %v error %v", resp, err)
			}
			if mode == "continue" && (len(resp.Informational) != 2 || resp.Informational[1].StatusCode != 100) {
				t.Fatalf("interim responses: %v", resp.Informational)
			}
		})
	}
}
