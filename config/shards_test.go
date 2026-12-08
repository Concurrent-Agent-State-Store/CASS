// Package config_test checks that the shipped shard maps stay in sync.
package config_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
)

// A key must route to the same node id from the local map and the docker map,
// otherwise a client on the host and a container in docker would disagree
// about who owns a key and 421 chasing would loop.
func TestLocalAndDockerMapsAgreeOnOwnership(t *testing.T) {
	local, err := shard.Load(filepath.Join(".", "shards.local.json"))
	if err != nil {
		t.Fatal(err)
	}
	dock, err := shard.Load(filepath.Join(".", "shards.docker.json"))
	if err != nil {
		t.Fatal(err)
	}
	if local.VNodes != dock.VNodes {
		t.Fatalf("vnodes differ: local %d, docker %d", local.VNodes, dock.VNodes)
	}
	if len(local.Nodes) != len(dock.Nodes) {
		t.Fatalf("node counts differ: local %d, docker %d", len(local.Nodes), len(dock.Nodes))
	}
	for i := range local.Nodes {
		if local.Nodes[i].ID != dock.Nodes[i].ID {
			t.Fatalf("node %d id differs: local %q, docker %q", i, local.Nodes[i].ID, dock.Nodes[i].ID)
		}
	}
	lr := shard.NewRing(local)
	dr := shard.NewRing(dock)
	for i := 0; i < 2000; i++ {
		k := fmt.Sprintf("k%d", i)
		if lr.Owner(k) != dr.Owner(k) {
			t.Fatalf("key %q: local picks %s, docker picks %s", k, lr.Owner(k), dr.Owner(k))
		}
	}
}
