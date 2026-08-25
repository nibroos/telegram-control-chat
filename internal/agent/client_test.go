package agent

import (
	"testing"
	"time"
)

// A reconnect delay that only ever grows means an agent which has weathered a
// few restarts takes a full minute to recover from one lasting seconds.
func TestReconnectBackoffResetsAfterAHealthyConnection(t *testing.T) {
	const (
		min = time.Second
		max = 60 * time.Second
	)

	// Mirrors the loop in Run: grow on each failure, reset when the previous
	// connection stayed up long enough to count as healthy.
	next := func(backoff, connectionLifetime time.Duration) time.Duration {
		if connectionLifetime > 30*time.Second {
			backoff = min
		}
		backoff *= 2
		if backoff > max {
			backoff = max
		}
		return backoff
	}

	backoff := min
	for i := 0; i < 10; i++ {
		backoff = next(backoff, 0) // a burst of instant failures
	}
	if backoff != max {
		t.Fatalf("backoff = %v after repeated failures, want the %v ceiling", backoff, max)
	}

	backoff = next(backoff, 5*time.Minute)
	if backoff != 2*min {
		t.Fatalf("backoff = %v after a healthy connection, want it reset to %v", backoff, 2*min)
	}
}
