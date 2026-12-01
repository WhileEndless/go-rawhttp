package unit

import (
	"testing"
	"time"

	"github.com/WhileEndless/go-rawhttp/pkg/timing"
)

func TestTimer(t *testing.T) {
	timer := timing.NewTimer()
	checkPhase := func(name string, start, end func(), duration time.Duration, read func(timing.Metrics) time.Duration) {
		t.Helper()
		beforeStart := time.Now()
		start()
		afterStart := time.Now()
		time.Sleep(duration)
		beforeEnd := time.Now()
		end()
		afterEnd := time.Now()

		got := read(timer.GetMetrics())
		minimum, maximum := beforeEnd.Sub(afterStart), afterEnd.Sub(beforeStart)
		if got < minimum || got > maximum {
			t.Errorf("%s timing = %v, want [%v, %v]", name, got, minimum, maximum)
		}
	}

	checkPhase("DNS", timer.StartDNS, timer.EndDNS, 10*time.Millisecond, func(m timing.Metrics) time.Duration { return m.DNS })
	checkPhase("TCP", timer.StartTCP, timer.EndTCP, 20*time.Millisecond, func(m timing.Metrics) time.Duration { return m.TCP })
	checkPhase("TLS", timer.StartTLS, timer.EndTLS, 30*time.Millisecond, func(m timing.Metrics) time.Duration { return m.TLS })
	checkPhase("TTFB", timer.StartTTFB, timer.EndTTFB, 40*time.Millisecond, func(m timing.Metrics) time.Duration { return m.TTFB })

	metrics := timer.GetMetrics()
	if metrics.Total < metrics.DNS+metrics.TCP+metrics.TLS+metrics.TTFB {
		t.Errorf("total timing should cover the measured phases: %v", metrics)
	}
}

func TestMetricsCalculations(t *testing.T) {
	metrics := timing.Metrics{
		DNSLookup:    10 * time.Millisecond,
		TCPConnect:   20 * time.Millisecond,
		TLSHandshake: 30 * time.Millisecond,
		TTFB:         40 * time.Millisecond,
		TotalTime:    150 * time.Millisecond,
		// Backward compatibility fields (auto-set by GetMetrics, but we set manually for test)
		DNS:   10 * time.Millisecond,
		TCP:   20 * time.Millisecond,
		TLS:   30 * time.Millisecond,
		Total: 150 * time.Millisecond,
	}

	// Test connection time calculation
	expectedConnectionTime := 10 + 20 + 30 // DNSLookup + TCPConnect + TLSHandshake
	if metrics.GetConnectionTime() != time.Duration(expectedConnectionTime)*time.Millisecond {
		t.Errorf("expected connection time %v, got %v",
			time.Duration(expectedConnectionTime)*time.Millisecond,
			metrics.GetConnectionTime())
	}

	// Test server time
	if metrics.GetServerTime() != 40*time.Millisecond {
		t.Errorf("expected server time %v, got %v", 40*time.Millisecond, metrics.GetServerTime())
	}

	// Test network time
	expectedNetworkTime := 150 - 40 // TotalTime - TTFB
	if metrics.GetNetworkTime() != time.Duration(expectedNetworkTime)*time.Millisecond {
		t.Errorf("expected network time %v, got %v",
			time.Duration(expectedNetworkTime)*time.Millisecond,
			metrics.GetNetworkTime())
	}
}

func TestMetricsString(t *testing.T) {
	metrics := timing.Metrics{
		DNSLookup:    10 * time.Millisecond,
		TCPConnect:   20 * time.Millisecond,
		TLSHandshake: 30 * time.Millisecond,
		TTFB:         40 * time.Millisecond,
		TotalTime:    100 * time.Millisecond,
	}

	str := metrics.String()
	if str == "" {
		t.Error("string representation should not be empty")
	}

	// Check that it contains the new field names
	expectedSubstrings := []string{"DNSLookup:", "TCPConnect:", "TLSHandshake:", "TTFB:", "TotalTime:"}
	for _, substr := range expectedSubstrings {
		if !contains(str, substr) {
			t.Errorf("string representation should contain %q", substr)
		}
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr ||
		len(s) > len(substr) && (s[:len(substr)] == substr ||
			s[len(s)-len(substr):] == substr ||
			containsMiddle(s, substr)))
}

func containsMiddle(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
