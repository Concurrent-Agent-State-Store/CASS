package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/node"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
)

// cluster starts N storage nodes on real local ports, writes a shard map file
// pointing at them, and returns the path and a Client.
func cluster(t *testing.T, strategy api.Strategy, n int) (*Client, string, []*httptest.Server) {
	t.Helper()
	// Pre-pick addresses so the nodes know the full map at startup.
	listeners := make([]net.Listener, n)
	addrs := make([]string, n)
	for i := range listeners {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners[i] = l
		addrs[i] = l.Addr().String()
	}
	m := &shard.Map{VNodes: 128}
	for i := range listeners {
		m.Nodes = append(m.Nodes, shard.Node{ID: fmt.Sprintf("node-%d", i+1), Addr: addrs[i]})
	}
	servers := make([]*httptest.Server, n)
	for i, l := range listeners {
		srv := node.New(node.Config{
			Strategy: strategy,
			NodeID:   fmt.Sprintf("node-%d", i+1),
			Epoch:    1,
			Shards:   m,
		})
		ts := &httptest.Server{Listener: l, Config: &http.Server{Handler: srv.Handler()}}
		ts.Start()
		servers[i] = ts
	}
	t.Cleanup(func() {
		for _, ts := range servers {
			ts.Close()
		}
	})
	mapPath := filepath.Join(t.TempDir(), "shards.json")
	mapJSON := `{"vnodes":128,"nodes":[`
	for i, nd := range m.Nodes {
		if i > 0 {
			mapJSON += ","
		}
		mapJSON += fmt.Sprintf(`{"id":%q,"addr":%q}`, nd.ID, nd.Addr)
	}
	mapJSON += "]}"
	if err := os.WriteFile(mapPath, []byte(mapJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{MaxIdleConns: 64, MaxIdleConnsPerHost: 64}
	t.Cleanup(tr.CloseIdleConnections)
	c, err := New(mapPath, strategy, 2*time.Second,
		WithHTTPClient(&http.Client{Transport: tr, Timeout: 2 * time.Second}))
	if err != nil {
		t.Fatal(err)
	}
	return c, mapPath, servers
}

// Client routes each call to the owning node.
func TestClientRoutesToOwner(t *testing.T) {
	c, _, _ := cluster(t, api.OCC, 3)
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		k := fmt.Sprintf("rk-%d", i)
		if _, err := c.CommitOCC(ctx, k, 0, "v", fmt.Sprintf("r%d", i)); err != nil {
			t.Fatalf("commit %s: %v", k, err)
		}
		g, err := c.Get(ctx, k)
		if err != nil || g.Value != "v" || g.Version != 1 {
			t.Fatalf("get %s: %+v err=%v", k, g, err)
		}
	}
}

// Client refuses to start on strategy mismatch.
func TestClientRefusesOnStrategyMismatch(t *testing.T) {
	_, mapPath, _ := cluster(t, api.OCC, 3)
	if _, err := New(mapPath, api.Baseline, time.Second); err == nil || !strings.Contains(err.Error(), "strategy") {
		t.Fatalf("got %v", err)
	}
}

// Sending directly to a non-owner yields 421 with X-Owner-Id and X-Owner in
// the stash; the client's do() uses the id to hop via its own map.
func TestClientSendOneReturns421WithStash(t *testing.T) {
	c, _, _ := cluster(t, api.OCC, 3)
	ctx := context.Background()
	k := "demo-counter"
	ownerID := c.ring.Owner(k)
	owner := c.ring.ByID(ownerID)
	var nonOwner *shard.Node
	for _, n := range c.ring.Nodes() {
		if n.ID != ownerID {
			nn := n
			nonOwner = &nn
			break
		}
	}
	var out api.CommitResponse
	err := c.sendOne(ctx, "POST", nonOwner.Addr, "/kv/"+k+"/commit-occ",
		api.CommitOCCRequest{ExpectedVersion: 0, Value: "1", RequestID: "r"}, &out)
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusMisdirectedRequest {
		t.Fatalf("got %v, want 421", err)
	}
	wantPrefix := ownerID + "|"
	if !strings.HasPrefix(e.Err.Error(), wantPrefix) {
		t.Fatalf("stash %q, want prefix %q", e.Err.Error(), wantPrefix)
	}
	if !strings.HasSuffix(e.Err.Error(), owner.Addr) {
		t.Fatalf("stash %q, want suffix %q", e.Err.Error(), owner.Addr)
	}

	// do() routes CommitOCC to the right owner from the start, so a round
	// trip to the same key succeeds without any hop.
	resp, err := c.CommitOCC(ctx, k, 0, "1", "r2")
	if err != nil || resp.Result != api.ResultCommitted {
		t.Fatalf("CommitOCC: %+v err=%v", resp, err)
	}
}

// A connection-refused error (node down before the request) comes back as
// Unknown — the client can't prove whether the write landed, but with these
// servers it never did.
func TestClientReportsUnknownOnDown(t *testing.T) {
	c, _, servers := cluster(t, api.OCC, 3)
	// Shut one server down.
	servers[0].Close()
	ctx := context.Background()
	// Find a key owned by node-1.
	var key string
	for i := 0; ; i++ {
		k := fmt.Sprintf("probe-%d", i)
		if c.ring.Owner(k) == "node-1" {
			key = k
			break
		}
	}
	_, err := c.Put(ctx, key, "1", "r")
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("got %T, want *Error", err)
	}
	if e.Class != Unknown {
		t.Errorf("class %d, want Unknown (%d) because the connection failed after Do", e.Class, Unknown)
	}
}

func TestIDs(t *testing.T) {
	ids := NewIDsWith("abcd")
	if got := ids.AgentID(7); got != "abcd-agent-7" {
		t.Errorf("AgentID: %q", got)
	}
	t1 := ids.NewTxn()
	if t1.ID() != "abcd-t1" {
		t.Errorf("txn1 id %q", t1.ID())
	}
	a1, r1 := t1.NextAttempt()
	if a1 != "abcd-t1-a1" || r1 != "abcd-t1-a1-c" {
		t.Errorf("attempt1: %q %q", a1, r1)
	}
	if ids := NewIDs(); len(ids.ClientID) != 8 {
		t.Errorf("auto clientId len %d, want 8", len(ids.ClientID))
	}
}
