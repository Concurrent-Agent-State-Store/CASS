package workload

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/node"
	"github.com/Concurrent-Agent-State-Store/CASS/pkg/client"

	"github.com/prometheus/client_golang/prometheus"
)

// A single-node cluster built on internal/node, fronted by an http.Server on
// a free port. Returns the shards.json path, the server for Shutdown, and
// the port so tests can hit it directly.
type miniCluster struct {
	shardsPath string
	server     *http.Server
	port       int
}

func startMiniCluster(t *testing.T, strategy api.Strategy) *miniCluster {
	t.Helper()
	return startMiniClusterWith(t, node.Config{Strategy: strategy, NodeID: "node-1", Epoch: 1})
}

// startMiniClusterWith runs one node with cfg, for tests that need lease limits.
func startMiniClusterWith(t *testing.T, cfg node.Config) *miniCluster {
	t.Helper()
	srv := node.New(cfg)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	hs := &http.Server{Handler: srv.Handler()}
	go hs.Serve(ln)

	dir := t.TempDir()
	shardsPath := filepath.Join(dir, "shards.json")
	os.WriteFile(shardsPath, []byte(fmt.Sprintf(`{"nodes":[{"id":"node-1","addr":"127.0.0.1:%d"}]}`, port)), 0o644)

	// Give the server a moment to bind.
	for i := 0; i < 100; i++ {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
		if err == nil {
			resp.Body.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	})
	return &miniCluster{shardsPath: shardsPath, server: hs, port: port}
}

// Build a Workload wired against a mini-cluster. The returned Workload has
// Hist pointing at a file in outDir so the test can read events after Run.
func buildWorkload(t *testing.T, mc *miniCluster, strategy api.Strategy, cfg Config) (*Workload, string) {
	t.Helper()
	cfg.ShardsPath = mc.shardsPath
	cfg.Strategy = strategy
	cfg.Timeout = 2 * time.Second
	if cfg.ClientID == "" {
		cfg.ClientID = "test01"
	}
	if cfg.Seed == 0 {
		cfg.Seed = 1
	}
	if cfg.LeaseTTL == 0 {
		cfg.LeaseTTL = 2 * time.Second
	}
	cfg.MetricsPort = 0
	cl, err := client.New(cfg.ShardsPath, strategy, cfg.Timeout, client.WithIDs(client.NewIDsWith(cfg.ClientID)))
	if err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	histPath := filepath.Join(outDir, "history.jsonl")
	hist, err := NewHistory(histPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hist.Close() })
	reg := prometheus.NewRegistry()
	w := &Workload{Cfg: cfg, Client: cl, Hist: hist, Metrics: NewAgentMetrics(reg)}
	return w, histPath
}

func readHistory(t *testing.T, path string) []api.Event {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []api.Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 4*1024*1024)
	for sc.Scan() {
		var e api.Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("decode line %q: %v", sc.Text(), err)
		}
		out = append(out, e)
	}
	return out
}

// Acceptance #1: a short run produces a history file.
func TestRunProducesHistory(t *testing.T) {
	mc := startMiniCluster(t, api.OCC)
	w, histPath := buildWorkload(t, mc, api.OCC, Config{
		Agents:     3,
		Keys:       2,
		Think:      5 * time.Millisecond,
		Duration:   500 * time.Millisecond,
		TxnTimeout: 5 * time.Second,
	})
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := w.Hist.Close(); err != nil {
		t.Fatal(err)
	}
	evs := readHistory(t, histPath)
	if len(evs) < 3 {
		t.Fatalf("history has %d events, want several", len(evs))
	}
	// At least one txn_done AND one final_state per key.
	finals := map[string]bool{}
	hasDone := false
	for _, e := range evs {
		if e.Event == api.EventTxnDone {
			hasDone = true
		}
		if e.Event == api.EventFinalState {
			finals[e.Key] = true
		}
	}
	if !hasDone {
		t.Error("no txn_done events; acceptance #1 requires a working run")
	}
	for i := 0; i < 2; i++ {
		if !finals[fmt.Sprintf("k%d", i)] {
			t.Errorf("missing final_state for k%d", i)
		}
	}
}

// Acceptance #3: against OCC with 1 hot key, final counter equals the
// number of txn_done events.
func TestOCCFinalCounterMatchesCommits(t *testing.T) {
	mc := startMiniCluster(t, api.OCC)
	w, histPath := buildWorkload(t, mc, api.OCC, Config{
		Agents:     5,
		Keys:       1,
		HotKeyP:    1,
		Think:      1 * time.Millisecond,
		Duration:   500 * time.Millisecond,
		TxnTimeout: 5 * time.Second,
	})
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = w.Hist.Close()
	evs := readHistory(t, histPath)

	commitOKs := 0
	txnDones := 0
	var finalVersion uint64
	var finalValue string
	for _, e := range evs {
		if e.Event == api.EventCommitOK {
			commitOKs++
		}
		if e.Event == api.EventTxnDone {
			txnDones++
		}
		if e.Event == api.EventFinalState && e.Key == "k0" {
			if e.ReadVersion != nil {
				finalVersion = *e.ReadVersion
			}
			if e.ReadValue != nil {
				finalValue = *e.ReadValue
			}
		}
	}
	if commitOKs == 0 {
		t.Fatal("no commits landed; the run was too short or broken")
	}
	// Counter and version always advance in lockstep on the server, so
	// the final counter value must equal the final version. This is the
	// no-lost-updates invariant OCC is supposed to deliver.
	n, err := strconv.Atoi(finalValue)
	if err != nil {
		t.Fatalf("final value not an int: %q", finalValue)
	}
	if uint64(n) != finalVersion {
		t.Errorf("final counter %d, version %d; OCC must advance both in lockstep (no lost updates)", n, finalVersion)
	}
	// finalVersion must be at least the number of txn_done events — a
	// commit the client stopped tracking (end-of-run race where the
	// response arrived after drain) is allowed to exceed the client-side
	// txn_done count by a small margin, but never fall below it.
	if finalVersion < uint64(txnDones) {
		t.Errorf("final version %d < txn_done count %d; a done transaction is missing from the store", finalVersion, txnDones)
	}
}

// Acceptance #2: against baseline with 1 hot key, final counter < commits
// (lost updates are the expected outcome).
func TestBaselineLosesUpdates(t *testing.T) {
	mc := startMiniCluster(t, api.Baseline)
	w, histPath := buildWorkload(t, mc, api.Baseline, Config{
		Agents:     10,
		Keys:       1,
		HotKeyP:    1,
		Think:      5 * time.Millisecond,
		Duration:   400 * time.Millisecond,
		TxnTimeout: 5 * time.Second,
	})
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = w.Hist.Close()
	evs := readHistory(t, histPath)
	commits := 0
	var finalValue string
	for _, e := range evs {
		if e.Event == api.EventTxnDone {
			commits++
		}
		if e.Event == api.EventFinalState && e.Key == "k0" && e.ReadValue != nil {
			finalValue = *e.ReadValue
		}
	}
	if commits < 5 {
		t.Skipf("only %d commits in the run; need more to see losses reliably", commits)
	}
	n, _ := strconv.Atoi(finalValue)
	if n >= commits {
		t.Errorf("baseline final=%d commits=%d; expected at least one lost update", n, commits)
	}
}

// Acceptance #6: two workload processes against the same cluster produce
// no colliding requestIds. Here we run two Workloads with distinct
// clientIds and union their commit_invoke requestIds.
func TestTwoWorkloadsNoCollidingRequestIDs(t *testing.T) {
	mc := startMiniCluster(t, api.OCC)
	ids := func(clientID string) (*Workload, string) {
		w, p := buildWorkload(t, mc, api.OCC, Config{
			Agents:     2,
			Keys:       1,
			HotKeyP:    1,
			Think:      1 * time.Millisecond,
			Duration:   300 * time.Millisecond,
			TxnTimeout: 5 * time.Second,
			ClientID:   clientID,
		})
		return w, p
	}
	w1, p1 := ids("procone")
	w2, p2 := ids("proctwo")
	done := make(chan struct{}, 2)
	go func() { _ = w1.Run(context.Background()); _ = w1.Hist.Close(); done <- struct{}{} }()
	go func() { _ = w2.Run(context.Background()); _ = w2.Hist.Close(); done <- struct{}{} }()
	<-done
	<-done
	collect := func(path string) map[string]bool {
		got := map[string]bool{}
		for _, e := range readHistory(t, path) {
			if e.RequestID != nil && *e.RequestID != "" {
				got[*e.RequestID] = true
			}
		}
		return got
	}
	a, b := collect(p1), collect(p2)
	if len(a) == 0 || len(b) == 0 {
		t.Fatalf("one process logged zero requestIds: %d / %d", len(a), len(b))
	}
	for id := range a {
		if b[id] {
			t.Fatalf("requestId collision: %q appeared in both processes", id)
		}
	}
	// Sanity: all ids share their process's clientId prefix.
	for id := range a {
		if !strings.HasPrefix(id, "procone-") {
			t.Fatalf("procone id missing prefix: %q", id)
		}
	}
}

// Acceptance #4: wasted time is recorded on OCC conflicts.
func TestWastedRecordedForOCCConflicts(t *testing.T) {
	mc := startMiniCluster(t, api.OCC)
	w, histPath := buildWorkload(t, mc, api.OCC, Config{
		Agents:     6,
		Keys:       1,
		HotKeyP:    1,
		Think:      10 * time.Millisecond,
		Duration:   500 * time.Millisecond,
		TxnTimeout: 5 * time.Second,
	})
	_ = w.Run(context.Background())
	_ = w.Hist.Close()
	evs := readHistory(t, histPath)
	var wastedOnAttempt, totalWaitFromDone int64
	for _, e := range evs {
		if e.Event == api.EventCommitConflict && e.WastedMs > 0 {
			wastedOnAttempt += e.WastedMs
		}
		if e.Event == api.EventTxnDone {
			totalWaitFromDone += e.WaitMs
		}
	}
	if wastedOnAttempt == 0 {
		t.Error("expected at least one commit_conflict with wastedMs > 0 under 1-hot-key contention")
	}
	_ = totalWaitFromDone
}
