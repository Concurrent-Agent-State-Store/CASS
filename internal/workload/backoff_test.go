package workload

import (
	"testing"
	"time"
)

// Full jitter is uniform over [1ms, min(cap, base*2^retry)). On retry=0 we
// sample from [0, 50ms) then clamp sub-ms values up to 1ms. Durations
// never exceed Cap, never go below 1ms (the hot-loop floor).
func TestBackoffBoundedByCap(t *testing.T) {
	b := NewBackoff(1, 50*time.Millisecond, 2*time.Second)
	for retry := 0; retry < 100; retry++ {
		for i := 0; i < 50; i++ {
			d := b.Duration(retry)
			if d < time.Millisecond || d >= 2*time.Second {
				t.Fatalf("retry %d: got %v, want [1ms, 2s)", retry, d)
			}
		}
	}
}

// A Cap of 0 must not panic or return negative durations.
func TestBackoffMisconfiguredCap(t *testing.T) {
	b := NewBackoff(1, 50*time.Millisecond, 0)
	for i := 0; i < 20; i++ {
		d := b.Duration(0)
		if d <= 0 {
			t.Fatalf("got %v on cap=0, want a positive fallback", d)
		}
	}
}

// Backoff is seeded, so two instances with the same seed produce the same
// sequence. #5 acceptance #5 relies on this.
func TestBackoffDeterministicFromSeed(t *testing.T) {
	b1 := NewBackoff(42, 50*time.Millisecond, 2*time.Second)
	b2 := NewBackoff(42, 50*time.Millisecond, 2*time.Second)
	for retry := 0; retry < 20; retry++ {
		if a, b := b1.Duration(retry), b2.Duration(retry); a != b {
			t.Fatalf("retry %d: %v vs %v", retry, a, b)
		}
	}
}
