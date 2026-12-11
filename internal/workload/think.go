package workload

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"time"
)

// ThinkSource returns one think-time sample per call. Implementations must be
// safe for concurrent use by a single agent only; each agent has its own
// source so two agents never share a PRNG and runs stay deterministic.
type ThinkSource interface {
	Next() time.Duration
}

// FixedThink always returns d.
type FixedThink struct{ D time.Duration }

func (f FixedThink) Next() time.Duration { return f.D }

// SampledThink returns a value drawn uniformly from samples. Samples are
// shared across agents but each agent has its own rng, so a run with the
// same seed produces the same per-agent sequence.
type SampledThink struct {
	samples []time.Duration
	rng     *rand.Rand
}

// LoadThinkFile reads a JSON array of milliseconds (the shape #10 produces).
// A file with a wrapper object {"thinkMs": [...]} is also accepted so #10 is
// free to pick either shape.
func LoadThinkFile(path string) ([]time.Duration, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var flat []int64
	if err := json.Unmarshal(b, &flat); err == nil {
		if len(flat) == 0 {
			return nil, fmt.Errorf("think file %s: array is empty", path)
		}
		return toDurations(flat), nil
	}
	var wrapped struct {
		ThinkMs []int64 `json:"thinkMs"`
	}
	if err := json.Unmarshal(b, &wrapped); err != nil {
		return nil, fmt.Errorf("think file %s: not a JSON list of ms or {\"thinkMs\":[...]}", path)
	}
	if len(wrapped.ThinkMs) == 0 {
		return nil, fmt.Errorf("think file %s: thinkMs array is empty", path)
	}
	return toDurations(wrapped.ThinkMs), nil
}

func toDurations(ms []int64) []time.Duration {
	out := make([]time.Duration, len(ms))
	for i, v := range ms {
		if v < 0 {
			v = 0
		}
		out[i] = time.Duration(v) * time.Millisecond
	}
	return out
}

// NewSampledThink builds a per-agent SampledThink. samples is shared.
func NewSampledThink(samples []time.Duration, seed uint64) *SampledThink {
	return &SampledThink{
		samples: samples,
		rng:     rand.New(rand.NewPCG(seed, seed^0x243F6A8885A308D3)),
	}
}

func (s *SampledThink) Next() time.Duration {
	return s.samples[s.rng.IntN(len(s.samples))]
}
