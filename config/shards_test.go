// Package config_test checks that the shipped shard maps stay in sync.
package config_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
)

// A key must route to the same node id from every shipped shard map; a
// client on the host and a container in docker (or on EC2) must agree about
// who owns a key or 421 chasing would loop.
func TestShardMapsAgreeOnOwnership(t *testing.T) {
	maps := []string{"shards.local.json", "shards.docker.json", "shards.ec2.json"}
	loaded := make(map[string]*shard.Map, len(maps))
	for _, name := range maps {
		m, err := shard.Load(filepath.Join(".", name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		loaded[name] = m
	}
	ref := loaded[maps[0]]
	for _, name := range maps[1:] {
		m := loaded[name]
		if m.VNodes != ref.VNodes {
			t.Fatalf("vnodes differ: %s %d, %s %d", maps[0], ref.VNodes, name, m.VNodes)
		}
		if len(m.Nodes) != len(ref.Nodes) {
			t.Fatalf("node counts differ: %s %d, %s %d", maps[0], len(ref.Nodes), name, len(m.Nodes))
		}
		for i := range ref.Nodes {
			if m.Nodes[i].ID != ref.Nodes[i].ID {
				t.Fatalf("node %d id differs: %s %q, %s %q", i, maps[0], ref.Nodes[i].ID, name, m.Nodes[i].ID)
			}
		}
	}
	rings := make(map[string]*shard.Ring, len(maps))
	for name, m := range loaded {
		rings[name] = shard.NewRing(m)
	}
	refRing := rings[maps[0]]
	for i := 0; i < 2000; i++ {
		k := fmt.Sprintf("k%d", i)
		want := refRing.Owner(k)
		for _, name := range maps[1:] {
			if got := rings[name].Owner(k); got != want {
				t.Fatalf("key %q: %s picks %s, %s picks %s", k, maps[0], want, name, got)
			}
		}
	}
}
