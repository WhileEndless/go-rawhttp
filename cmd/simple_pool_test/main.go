package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	rawhttp "github.com/WhileEndless/go-rawhttp"
)

func main() {
	host := flag.String("host", "", "HTTPS server hostname for the pooling test")
	flag.Parse()
	if *host == "" {
		flag.Usage()
		os.Exit(2)
	}
	fmt.Print("=== Simple Connection Pooling Test (No Proxy) ===\n\n")

	sender := rawhttp.NewSender()
	ctx := context.Background()

	opts := rawhttp.Options{
		Host:            *host,
		Port:            443,
		Scheme:          "https",
		Protocol:        "http/1.1",
		ReuseConnection: true,
		InsecureTLS:     true,
	}

	rawReq := []byte("GET / HTTP/1.1\r\nHost: " + *host + "\r\n\r\n")

	// Request 1
	fmt.Println("Making Request 1...")
	resp1, err := sender.Do(ctx, rawReq, opts)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}

	fmt.Printf("Request 1:\n")
	fmt.Printf("  Connection Reused: %v\n", resp1.ConnectionReused)
	fmt.Printf("  Body Size: %d bytes\n", resp1.BodyBytes)

	resp1.Body.Close()
	resp1.Raw.Close()

	time.Sleep(100 * time.Millisecond)

	// Request 2
	fmt.Println("\nMaking Request 2...")
	resp2, err := sender.Do(ctx, rawReq, opts)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}

	fmt.Printf("Request 2:\n")
	fmt.Printf("  Connection Reused: %v\n", resp2.ConnectionReused)
	fmt.Printf("  Body Size: %d bytes\n", resp2.BodyBytes)

	resp2.Body.Close()
	resp2.Raw.Close()

	if resp2.ConnectionReused {
		fmt.Println("\n✅ SUCCESS: Connection pooling works without proxy!")
	} else {
		fmt.Println("\n❌ FAILURE: Connection pooling not working even without proxy!")
	}
}
