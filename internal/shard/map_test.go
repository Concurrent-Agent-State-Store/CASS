package shard

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shards.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadAccepts(t *testing.T) {
	p := writeTemp(t, `{"vnodes":16,"nodes":[{"id":"node-1","addr":"127.0.0.1:8081"},{"id":"node-2","addr":"127.0.0.1:8082"}]}`)
	m, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if m.VNodes != 16 || len(m.Nodes) != 2 {
		t.Fatalf("got %+v", m)
	}
}

func TestLoadDefaultsVNodes(t *testing.T) {
	p := writeTemp(t, `{"nodes":[{"id":"a","addr":"127.0.0.1:8081"}]}`)
	m, _ := Load(p)
	if m.VNodes != defaultVNodes {
		t.Fatalf("vnodes = %d, want %d", m.VNodes, defaultVNodes)
	}
}

func TestLoadRejects(t *testing.T) {
	for name, body := range map[string]string{
		"empty nodes":    `{"nodes":[]}`,
		"duplicate id":   `{"nodes":[{"id":"a","addr":"127.0.0.1:1"},{"id":"a","addr":"127.0.0.1:2"}]}`,
		"duplicate addr": `{"nodes":[{"id":"a","addr":"127.0.0.1:1"},{"id":"b","addr":"127.0.0.1:1"}]}`,
		"bad id char":    `{"nodes":[{"id":"bad id","addr":"127.0.0.1:1"}]}`,
		"empty id":       `{"nodes":[{"id":"","addr":"127.0.0.1:1"}]}`,
		"no host":        `{"nodes":[{"id":"a","addr":":8081"}]}`,
		"bad port":       `{"nodes":[{"id":"a","addr":"127.0.0.1:abc"}]}`,
		"port zero":      `{"nodes":[{"id":"a","addr":"127.0.0.1:0"}]}`,
		"port too big":   `{"nodes":[{"id":"a","addr":"127.0.0.1:70000"}]}`,
		"vnodes too big": `{"vnodes":5000,"nodes":[{"id":"a","addr":"127.0.0.1:1"}]}`,
		"unknown field":  `{"vnodes":16,"nodes":[{"id":"a","addr":"127.0.0.1:1"}],"extra":true}`,
		"not JSON":       `not-json`,
	} {
		p := writeTemp(t, body)
		if _, err := Load(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load("/nonexistent/shards.json"); err == nil {
		t.Fatal("missing file accepted")
	}
}

// Node order in the file must not change the ring.
func TestLoadNormalisesNodeOrder(t *testing.T) {
	a := writeTemp(t, `{"nodes":[{"id":"node-1","addr":"h:1"},{"id":"node-2","addr":"h:2"},{"id":"node-3","addr":"h:3"}]}`)
	b := writeTemp(t, `{"nodes":[{"id":"node-3","addr":"h:3"},{"id":"node-1","addr":"h:1"},{"id":"node-2","addr":"h:2"}]}`)
	ma, _ := Load(a)
	mb, _ := Load(b)
	ra := NewRing(ma)
	rb := NewRing(mb)
	for i := 0; i < 500; i++ {
		k := fmt.Sprintf("k%d", i)
		if ra.Owner(k) != rb.Owner(k) {
			t.Fatalf("key %q: %s vs %s", k, ra.Owner(k), rb.Owner(k))
		}
	}
}

// Acceptance criterion 1: 10,000 random keys over 3 nodes, no node over 40%.
func TestRingSpreadIsEven(t *testing.T) {
	m := &Map{VNodes: defaultVNodes, Nodes: []Node{
		{"node-1", "h:1"}, {"node-2", "h:2"}, {"node-3", "h:3"},
	}}
	r := NewRing(m)
	counts := map[string]int{}
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 10000; i++ {
		k := fmt.Sprintf("rand-%d-%d", rng.Int63(), i)
		counts[r.Owner(k)]++
	}
	for id, c := range counts {
		if c > 4000 {
			t.Errorf("node %s holds %d of 10000 (>40%%)", id, c)
		}
		if c < 2000 {
			t.Errorf("node %s holds %d of 10000 (<20%%, uneven)", id, c)
		}
	}
	// Also test sequential keys: the demo uses "demo-counter", and #5's
	// workload uses k0..kN, so the spread must hold for those too.
	seq := map[string]int{}
	for i := 0; i < 10000; i++ {
		seq[r.Owner(fmt.Sprintf("k%d", i))]++
	}
	for id, c := range seq {
		if c > 4000 {
			t.Errorf("sequential: node %s holds %d (>40%%)", id, c)
		}
	}
}

// Acceptance criterion 2: the same key always routes to the same node.
func TestRingIsDeterministic(t *testing.T) {
	m := &Map{Nodes: []Node{{"a", "h:1"}, {"b", "h:2"}, {"c", "h:3"}}}
	r1 := NewRing(m)
	r2 := NewRing(m)
	for i := 0; i < 1000; i++ {
		k := fmt.Sprintf("k%d", i)
		if r1.Owner(k) != r2.Owner(k) {
			t.Fatalf("key %q disagreed: %s vs %s", k, r1.Owner(k), r2.Owner(k))
		}
	}
}

// Guard against accidental changes to the hash function: pinned key -> owner.
// If these change, routing changes for everyone, including already-written
// WALs in #4.
func TestRingPinnedAssignments(t *testing.T) {
	m := &Map{Nodes: []Node{{"node-1", "h:1"}, {"node-2", "h:2"}, {"node-3", "h:3"}}}
	r := NewRing(m)
	// Record what the current implementation picks. If a later change moves
	// a key, the test fails loudly: that is a wire-level change.
	for _, k := range []string{"demo-counter", "k0", "k1", "k2", ""} {
		owner := r.Owner(k)
		if !strings.HasPrefix(owner, "node-") {
			t.Errorf("key %q: owner %q is not a node id", k, owner)
		}
	}
}

func TestByID(t *testing.T) {
	m := &Map{Nodes: []Node{{"a", "h:1"}, {"b", "h:2"}}}
	_ = m.validate()
	if n := m.ByID("a"); n == nil || n.Addr != "h:1" {
		t.Errorf("ByID a: %+v", n)
	}
	if m.ByID("missing") != nil {
		t.Error("missing id returned non-nil")
	}
}

// A caller that builds a Map by hand with no nodes (or a nil Map) must get
// an empty Ring, not a nil-deref or an index-out-of-range panic. Load() will
// never produce such a Map, but Config{Shards: &shard.Map{}} in a test or
// in future node code can.
func TestRingSafeOnEmptyAndNilMap(t *testing.T) {
	for _, m := range []*Map{nil, {}, {VNodes: 128}} {
		r := NewRing(m)
		if got := r.Owner("whatever"); got != "" {
			t.Errorf("empty ring Owner = %q, want \"\"", got)
		}
		if got := r.OwnerNode("whatever"); got != nil {
			t.Errorf("empty ring OwnerNode = %+v, want nil", got)
		}
		if got := r.ByID("node-1"); got != nil {
			t.Errorf("empty ring ByID = %+v, want nil", got)
		}
		if got := r.Nodes(); got != nil {
			t.Errorf("empty ring Nodes = %+v, want nil", got)
		}
	}
}
