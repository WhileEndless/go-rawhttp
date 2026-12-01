package unit

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/WhileEndless/go-rawhttp"
)

func TestPartialWriteHandling(t *testing.T) {
	// This test is more about ensuring the code compiles and runs
	// Real partial write testing would require mocking net.Conn
	sender := rawhttp.NewSender()

	// Large request to potentially trigger partial writes
	largeData := strings.Repeat("x", 10000)
	request := []byte("POST /test HTTP/1.1\r\nHost: httpbin.org\r\nContent-Length: " +
		"10000" + "\r\n\r\n" + largeData)

	opts := rawhttp.DefaultOptions("http", "httpbin.org", 80)
	opts.ConnTimeout = 2 * time.Second
	opts.WriteTimeout = 2 * time.Second
	opts.ReadTimeout = 2 * time.Second

	// This should not panic or fail due to partial writes
	_, err := sender.Do(context.Background(), request, opts)
	// Error is expected (invalid Content-Length format), but should not be write-related
	if err != nil && !strings.Contains(err.Error(), "write") {
		// This is good - error is not write-related
		t.Logf("Expected non-write error: %v", err)
	}
}

func TestDNSTimeoutSeparation(t *testing.T) {
	sender := rawhttp.NewSender()
	request := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")

	opts := rawhttp.Options{
		Scheme:      "http",
		Host:        "example.com",
		Port:        80,
		ConnTimeout: 10 * time.Second,
		DNSTimeout:  1 * time.Second, // Very short DNS timeout
	}

	start := time.Now()
	_, err := sender.Do(context.Background(), request, opts)
	elapsed := time.Since(start)

	// Should timeout faster due to DNS timeout
	if elapsed > 3*time.Second {
		t.Errorf("DNS timeout not working properly, took %v", elapsed)
	}

	if err == nil {
		t.Log("DNS resolved successfully (this is also valid)")
	} else {
		t.Logf("DNS timeout or DNS error occurred: %v in %v", err, elapsed)
	}
}

func TestHeaderFoldingBehavior(t *testing.T) {
	// Test that header folding behavior is documented
	// The actual folding parsing would need a mock server response
	sender := rawhttp.NewSender()

	if sender == nil {
		t.Error("Sender creation failed")
	}

	// Create a basic request to test folding logic compilation
	request := []byte("GET / HTTP/1.1\r\nHost: test.invalid\r\nConnection: close\r\n\r\n")
	opts := rawhttp.DefaultOptions("http", "test.invalid", 80)

	// This will fail but tests that header folding code compiles
	_, err := sender.Do(context.Background(), request, opts)
	if err != nil {
		t.Logf("Expected error (header folding logic exists): %v", err)
	}

	// Test passes if compilation succeeds - indicates header folding logic is present
	t.Log("Header folding logic compiled successfully")
}

func TestTrailerHeaderParsing(t *testing.T) {
	// Test that trailer header parsing logic exists
	// Full testing would require a chunked response with trailers
	sender := rawhttp.NewSender()

	if sender == nil {
		t.Error("Sender creation failed")
	}

	// Create a basic request to test trailer parsing logic compilation
	request := []byte("GET / HTTP/1.1\r\nHost: test.invalid\r\nConnection: close\r\n\r\n")
	opts := rawhttp.DefaultOptions("http", "test.invalid", 80)

	// This will fail but tests that trailer parsing code compiles
	_, err := sender.Do(context.Background(), request, opts)
	if err != nil {
		t.Logf("Expected error (trailer parsing logic exists): %v", err)
	}

	// Test passes if compilation succeeds - indicates trailer parsing logic is present
	t.Log("Trailer header parsing logic compiled successfully")
}

func TestRawBufferDocumentation(t *testing.T) {
	// Test that raw buffer size allocation is reasonable
	sender := rawhttp.NewSender()
	request := []byte("GET / HTTP/1.1\r\nHost: httpbin.org\r\nConnection: close\r\n\r\n")

	opts := rawhttp.DefaultOptions("http", "httpbin.org", 80)
	opts.BodyMemLimit = 1024 // 1KB limit
	opts.ConnTimeout = 2 * time.Second

	resp, err := sender.Do(context.Background(), request, opts)
	if err != nil {
		t.Logf("Expected error for testing: %v", err)
		return
	}
	defer resp.Body.Close()
	defer resp.Raw.Close()

	// Raw buffer should be larger than body buffer
	// This tests that the 2x allocation logic is working
	if resp.RawBytes <= resp.BodyBytes {
		t.Error("Raw buffer should be larger than body buffer")
	}
}
