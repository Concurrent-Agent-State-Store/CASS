package lease

import (
	"sync"
	"testing"
	"time"
)

// fakeClock only moves when a test calls Advance.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

const (
	ttl         = 5 * time.Second
	maxLifetime = 120 * time.Second
)

func TestAcquireFailsFastThenFreesAfterTTL(t *testing.T) {
	clk := newFakeClock()
	m := NewManager(1, clk, maxLifetime)

	id1, gen1, ok := m.Acquire("k", ttl)
	if !ok {
		t.Fatal("first acquire should succeed")
	}
	if _, _, ok := m.Acquire("k", ttl); ok {
		t.Fatal("acquire on a held key must fail fast")
	}

	clk.Advance(ttl) // now equals expiresAt, so the lease is expired
	id2, gen2, ok := m.Acquire("k", ttl)
	if !ok {
		t.Fatal("acquire should succeed once the old lease expired")
	}
	if gen2 <= gen1 {
		t.Fatalf("new generation %d must be above old %d", gen2, gen1)
	}
	if id1 == id2 {
		t.Fatal("new lease should have a different id")
	}
}

func TestRenewStopsAtMaxLifetime(t *testing.T) {
	clk := newFakeClock()
	m := NewManager(1, clk, maxLifetime)

	id, _, ok := m.Acquire("k", ttl)
	if !ok {
		t.Fatal("acquire failed")
	}

	// Renew every TTL/2. Every renewal before 120s works, the one at 120s fails.
	var elapsed time.Duration
	for {
		clk.Advance(ttl / 2)
		elapsed += ttl / 2
		got := m.Renew("k", id, ttl)
		if elapsed >= maxLifetime {
			if got {
				t.Fatalf("renew at %s should fail", elapsed)
			}
			break
		}
		if !got {
			t.Fatalf("renew at %s should work", elapsed)
		}
	}
}

func TestValidateFailsForExpiredLease(t *testing.T) {
	clk := newFakeClock()
	m := NewManager(1, clk, maxLifetime)

	id, gen, _ := m.Acquire("k", ttl)
	if !m.Validate("k", id, gen) {
		t.Fatal("fresh lease should validate")
	}

	// Nobody else acquires the key, but the lease is still dead.
	clk.Advance(ttl)
	if m.Validate("k", id, gen) {
		t.Fatal("expired lease must not validate")
	}
}

func TestAcquireCappedByMaxLifetime(t *testing.T) {
	clk := newFakeClock()
	m := NewManager(1, clk, 3*time.Second)

	// Ask for a TTL longer than the max lifetime. The lease still dies at 3s.
	id, gen, _ := m.Acquire("k", 10*time.Second)
	clk.Advance(3*time.Second - time.Millisecond)
	if !m.Validate("k", id, gen) {
		t.Fatal("lease should be alive just before the max lifetime")
	}
	clk.Advance(time.Millisecond)
	if m.Validate("k", id, gen) {
		t.Fatal("lease must not outlive the max lifetime")
	}
}

func TestNewEpochRejectsOldLeases(t *testing.T) {
	clk := newFakeClock()
	m1 := NewManager(1, clk, maxLifetime)

	type held struct {
		key, id string
		gen     uint64
	}
	var old []held
	var maxOldGen uint64
	for _, k := range []string{"a", "b", "c"} {
		id, gen, _ := m1.Acquire(k, ttl)
		old = append(old, held{k, id, gen})
		if gen > maxOldGen {
			maxOldGen = gen
		}
	}

	// A new manager with epoch 2 is what a restarted node creates.
	m2 := NewManager(2, clk, maxLifetime)
	for _, h := range old {
		if m2.Validate(h.key, h.id, h.gen) {
			t.Fatalf("epoch 2 manager accepted the epoch 1 lease on %s", h.key)
		}
	}

	_, gen, ok := m2.Acquire("a", ttl)
	if !ok {
		t.Fatal("acquire on new manager failed")
	}
	if gen <= maxOldGen {
		t.Fatalf("epoch 2 generation %d must be above every epoch 1 generation (max %d)", gen, maxOldGen)
	}
}

func TestConcurrentAcquireOnlyOneWins(t *testing.T) {
	clk := newFakeClock() // time never moves, so no lease expires during the test
	m := NewManager(1, clk, maxLifetime)

	var mu sync.Mutex
	winners := 0
	var winID string
	var winGen uint64

	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, gen, ok := m.Acquire("hot", ttl)
			if ok {
				mu.Lock()
				winners++
				winID, winGen = id, gen
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if winners != 1 {
		t.Fatalf("expected exactly one winner, got %d", winners)
	}
	if !m.Validate("hot", winID, winGen) {
		t.Fatal("the winner's lease should validate")
	}
}

func TestWrongIDDoesNotTouchHolder(t *testing.T) {
	clk := newFakeClock()
	m := NewManager(1, clk, maxLifetime)

	id, gen, _ := m.Acquire("k", ttl)

	if m.Renew("k", "lbogus", ttl) {
		t.Fatal("renew with a wrong id must fail")
	}
	if m.Release("k", "lbogus") {
		t.Fatal("release with a wrong id must fail")
	}
	if !m.Validate("k", id, gen) {
		t.Fatal("the real lease should still be valid")
	}

	if !m.Release("k", id) {
		t.Fatal("release with the right id should work")
	}
	if m.Release("k", id) {
		t.Fatal("a second release should fail")
	}
	if m.Validate("k", id, gen) {
		t.Fatal("a released lease must not validate")
	}

	_, gen2, ok := m.Acquire("k", ttl)
	if !ok || gen2 <= gen {
		t.Fatalf("reacquire after release: ok=%v gen=%d, want a generation above %d", ok, gen2, gen)
	}
}

func TestExpiredOrMissingLease(t *testing.T) {
	clk := newFakeClock()
	m := NewManager(1, clk, maxLifetime)

	if m.Renew("nothing", "l1", ttl) {
		t.Fatal("renew on a key with no lease must fail")
	}

	id, _, _ := m.Acquire("k", ttl)
	clk.Advance(ttl)
	if m.Renew("k", id, ttl) {
		t.Fatal("renew of an expired lease must fail")
	}
	if m.Release("k", id) {
		t.Fatal("release of an expired lease must fail")
	}
}

func TestValidateRejectsWrongGeneration(t *testing.T) {
	clk := newFakeClock()
	m := NewManager(1, clk, maxLifetime)

	id, gen, _ := m.Acquire("k", ttl)
	if m.Validate("k", id, gen+1) {
		t.Fatal("a wrong generation must not validate")
	}
}

func TestGenerationLayout(t *testing.T) {
	g := Generation(7, 42)
	if uint32(g>>32) != 7 || uint32(g) != 42 {
		t.Fatalf("Generation(7, 42) = %#x, want epoch 7 high and counter 42 low", g)
	}
	if Generation(2, 1) <= Generation(1, ^uint32(0)) {
		t.Fatal("a higher epoch must outrank any counter in a lower epoch")
	}
}
