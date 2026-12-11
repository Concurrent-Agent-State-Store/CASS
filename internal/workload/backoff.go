// Package workload is the synthetic agent workload generator (issue #5). It
// runs N agents that loop over logical transactions — read, think, write —
// against a CASS cluster through pkg/client, emitting one history event per
// step to history-<run>-<clientId>.jsonl so #8's correctness checker and #12's
// experiments can reason about outcomes.
package workload

import (
	"math/rand/v2"
	"time"
)

// Backoff is exponential with full jitter: sleep = rand(0, min(cap,
// base * 2^attempt)). docs/plan: base 50ms, cap 2s, identical across
// strategies so ticket #5 acceptance #8 ("fair to both strategies") holds.
type Backoff struct {
	Base, Cap time.Duration
	rng       *rand.Rand
}

// NewBackoff returns a Backoff with its own PRNG derived from seed. Giving
// each agent its own PRNG keeps runs with the same seed deterministic even
// when agents race.
func NewBackoff(seed uint64, base, cap time.Duration) *Backoff {
	// rand/v2 PCG constructed from two seed halves; splitting a uint64 keeps
	// per-agent seeds uncorrelated without introducing a hashing step.
	return &Backoff{Base: base, Cap: cap, rng: rand.New(rand.NewPCG(seed, seed^0x9E3779B97F4A7C15))}
}

// Duration returns the wait for the given 0-indexed retry (attempt 0 is the
// first retry, not the first attempt). Full jitter is uniform over [floor,
// min(cap, base*2^retry)). A 1ms floor keeps the retry loop from
// hot-spinning if rng ever lands near zero or Base is misconfigured.
func (b *Backoff) Duration(retry int) time.Duration {
	// Cap the exponent so 2^retry does not overflow. 30 shifts of a 50ms base
	// is well past the 2s cap, so anything above 30 is pinned to Cap anyway.
	shift := retry
	if shift > 30 {
		shift = 30
	}
	cap := b.Cap
	if cap <= 0 {
		// A misconfigured Cap would make rng.Int64N panic on 0 and return
		// negative durations on negatives; pin to a safe default so a
		// workload with weird flags still progresses.
		cap = 50 * time.Millisecond
	}
	max := b.Base << shift
	if max > cap || max <= 0 {
		max = cap
	}
	d := time.Duration(b.rng.Int64N(int64(max)))
	const floor = time.Millisecond
	if d < floor {
		return floor
	}
	return d
}
