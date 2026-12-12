package workload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/node"
	"github.com/Concurrent-Agent-State-Store/CASS/pkg/client"
	dto "github.com/prometheus/client_model/go"

	"github.com/prometheus/client_golang/prometheus"
)

// Build a Workload against a fake server; the server lets the caller
// choose the response body per request.
type fakeServer struct {
	t          *testing.T
	ts         *httptest.Server
	shardsPath string
	port       int
}

func newFakeServer(t *testing.T, handler http.Handler) *fakeServer {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	// Pull out the port.
	// ts.URL is like http://127.0.0.1:12345
	addr := ts.URL[len("http://"):]
	dir := t.TempDir()
	shards := filepath.Join(dir, "shards.json")
	os.WriteFile(shards, []byte(`{"nodes":[{"id":"node-1","addr":"`+addr+`"}]}`), 0o644)
	return &fakeServer{t: t, ts: ts, shardsPath: shards}
}

// Bug-class 400 responses must abandon the transaction, not loop for the
// full --txn-timeout. (Review finding #3.)
func TestBugClassAbandonsFast(t *testing.T) {
	healthz := []byte(`{"nodeId":"node-1","strategy":"occ","epoch":1}`)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			w.Header().Set("Content-Type", "application/json")
			w.Write(healthz)
		case r.Method == "GET":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"value":"0","version":0}`))
		default:
			// Any commit path: respond 400 like a reused-requestId error
			// from docs/api.md §1.1. The client classifies this as Bug.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"requestId reused with a different request"}`))
		}
	})
	fs := newFakeServer(t, handler)
	cfg := Config{
		ShardsPath: fs.shardsPath, Strategy: api.OCC, Timeout: 2 * time.Second,
		Agents: 1, Keys: 1, Think: 1 * time.Millisecond,
		Duration: 2 * time.Second, TxnTimeout: 30 * time.Second,
		Drain: 1 * time.Second, Seed: 1, ClientID: "bugtest1",
		LeaseTTL: time.Second,
	}
	cl, err := client.New(cfg.ShardsPath, api.OCC, cfg.Timeout, client.WithIDs(client.NewIDsWith(cfg.ClientID)))
	if err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	hist, err := NewHistory(filepath.Join(outDir, "h.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	w := &Workload{Cfg: cfg, Client: cl, Hist: hist, Metrics: NewAgentMetrics(reg)}

	// The run should complete within --duration, not ride --txn-timeout
	// (30s) into the ground.
	start := time.Now()
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	_ = hist.Close()
	if elapsed > 5*time.Second {
		t.Errorf("run took %v; Bug-class 400 must abandon the txn, not loop until txn-timeout", elapsed)
	}
	evs := readHistory(t, filepath.Join(outDir, "h.jsonl"))
	abandoned := 0
	for _, e := range evs {
		if e.Event == api.EventTxnAbandoned {
			abandoned++
		}
	}
	if abandoned == 0 {
		t.Error("no txn_abandoned events; Bug-class 400 should abandon the transaction")
	}
}

// --drain caps how long in-flight transactions run after --duration expires.
// Without the drain cap, a slow txn-timeout keeps the run alive indefinitely.
// (Review finding #4.)
func TestDrainCapsInflightLifetime(t *testing.T) {
	healthz := []byte(`{"nodeId":"node-1","strategy":"occ","epoch":1}`)
	// Slow server: block writes for a long time.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Write(healthz)
			return
		}
		if r.Method == "GET" {
			w.Write([]byte(`{"value":"0","version":0}`))
			return
		}
		// Sleep well past --drain so the request only completes if the
		// agent context is cancelled from Run.
		select {
		case <-time.After(10 * time.Second):
		case <-r.Context().Done():
			return
		}
		w.Write([]byte(`{"result":"committed","version":1}`))
	})
	fs := newFakeServer(t, handler)
	cfg := Config{
		ShardsPath: fs.shardsPath, Strategy: api.OCC, Timeout: 2 * time.Second,
		Agents: 2, Keys: 1, Think: 1 * time.Millisecond,
		Duration: 200 * time.Millisecond, TxnTimeout: 30 * time.Second,
		Drain: 300 * time.Millisecond, Seed: 1, ClientID: "draintst",
		LeaseTTL: time.Second,
	}
	cl, err := client.New(cfg.ShardsPath, api.OCC, cfg.Timeout, client.WithIDs(client.NewIDsWith(cfg.ClientID)))
	if err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	hist, err := NewHistory(filepath.Join(outDir, "h.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	w := &Workload{Cfg: cfg, Client: cl, Hist: hist, Metrics: NewAgentMetrics(reg)}

	start := time.Now()
	_ = w.Run(context.Background())
	elapsed := time.Since(start)
	_ = hist.Close()
	// Bound: duration + drain + a generous slack for final_state GET.
	if elapsed > 4*time.Second {
		t.Errorf("run took %v; drain should cap this to ~duration+drain", elapsed)
	}
}

// NewHistoryWriter + Close must not panic. (Review finding #6.)
func TestHistoryWriterCloseNoPanic(t *testing.T) {
	buf := &devNull{}
	h := NewHistoryWriter(buf)
	if err := h.Close(); err != nil {
		t.Errorf("Close on writer-only History: %v", err)
	}
}

type devNull struct{}

func (devNull) Write(p []byte) (int, error) { return len(p), nil }

// A history write failure is latched on Workload. (Review finding #5.)
func TestHistErrLatches(t *testing.T) {
	w := &Workload{}
	if w.HistErr() != nil {
		t.Fatal("fresh workload must have no latched error")
	}
	first := errors.New("disk full")
	w.SetHistErr(first)
	w.SetHistErr(errors.New("second one"))
	if got := w.HistErr(); got != first {
		t.Errorf("HistErr returned %v, want first-latched %v", got, first)
	}
}

// A lease response with an unexpected result (neither acquired nor held)
// must abandon the transaction, not GET/CommitLocked with an empty leaseId.
// (Review finding #2.)
func TestUnexpectedLeaseStatusAbandons(t *testing.T) {
	healthz := []byte(`{"nodeId":"node-1","strategy":"locking","epoch":1}`)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Write(healthz)
			return
		}
		if r.Method == "POST" && len(r.URL.Path) > 6 && r.URL.Path[len(r.URL.Path)-6:] == "/lease" {
			// Reply with an invented result so attemptLocking takes the
			// default switch branch.
			w.Write([]byte(`{"result":"something-else"}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	fs := newFakeServer(t, handler)
	cfg := Config{
		ShardsPath: fs.shardsPath, Strategy: api.Locking, Timeout: 2 * time.Second,
		Agents: 1, Keys: 1, Think: 1 * time.Millisecond,
		Duration: 500 * time.Millisecond, TxnTimeout: 5 * time.Second,
		Drain: 500 * time.Millisecond, Seed: 1, ClientID: "leasetst",
		LeaseTTL: time.Second,
	}
	cl, err := client.New(cfg.ShardsPath, api.Locking, cfg.Timeout, client.WithIDs(client.NewIDsWith(cfg.ClientID)))
	if err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	hist, err := NewHistory(filepath.Join(outDir, "h.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	w := &Workload{Cfg: cfg, Client: cl, Hist: hist, Metrics: NewAgentMetrics(reg)}

	_ = w.Run(context.Background())
	_ = hist.Close()

	evs := readHistory(t, filepath.Join(outDir, "h.jsonl"))
	abandoned := 0
	for _, e := range evs {
		if e.Event == api.EventTxnAbandoned {
			abandoned++
		}
		// No locked commit attempts should appear — we abandoned before
		// issuing any.
		if e.Event == api.EventCommitInvoke {
			t.Error("commit_invoke emitted after an unexpected lease status")
		}
	}
	if abandoned == 0 {
		t.Error("expected at least one txn_abandoned event on unexpected lease result")
	}
}

// TestFaultFlagsDoNotStretchTheRun guards a bug where a faulted agent parked
// on ctx.Done() instead of the supervisor's stop flag. Because Run only
// cancels the agent context when its drain timer fires, and --drain defaults
// to --txn-timeout, a 2s run with --crash-agent-after or --rogue-renewer
// blocked for the whole txn-timeout (10 minutes with default flags).
//
// Both faults must let Run return shortly after --duration even when the
// txn-timeout and drain budgets are far longer.
func TestFaultFlagsDoNotStretchTheRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*Config)
	}{
		{"crash", func(c *Config) { c.CrashAgentAfter = 150 * time.Millisecond }},
		{"rogue", func(c *Config) { c.RogueRenewer = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc := startMiniCluster(t, api.Locking)
			cfg := Config{
				Agents:     3,
				Keys:       2,
				Think:      10 * time.Millisecond,
				Duration:   600 * time.Millisecond,
				LeaseTTL:   500 * time.Millisecond,
				TxnTimeout: 20 * time.Second,
				Drain:      20 * time.Second, // what --drain defaults to
			}
			tc.mut(&cfg)
			w, _ := buildWorkload(t, mc, api.Locking, cfg)

			start := time.Now()
			done := make(chan error, 1)
			go func() { done <- w.Run(context.Background()) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("Run did not return within 10s: the %s fault is holding "+
					"the drain phase open for the whole txn-timeout", tc.name)
			}
			if el := time.Since(start); el > 5*time.Second {
				t.Fatalf("run took %s for a 600ms duration: the %s fault is "+
					"stretching the drain phase", el, tc.name)
			}
		})
	}
}

// The rogue renewer used to ignore the renew answer, so after the server cut
// its lease off at the max lifetime it kept renewing and the history never
// showed when the cap fired. Now it logs lease_expired, abandons, and another
// agent gets the key.
func TestRogueRenewerLogsMaxLifetimeCutoff(t *testing.T) {
	const ttl, maxLife = 300 * time.Millisecond, 600 * time.Millisecond
	mc := startMiniClusterWith(t, node.Config{Strategy: api.Locking, NodeID: "node-1", Epoch: 1,
		LeaseTTL: ttl, LeaseMaxLifetime: maxLife})
	w, histPath := buildWorkload(t, mc, api.Locking, Config{
		Agents:       2,
		Keys:         1,
		Think:        10 * time.Millisecond,
		Duration:     2 * time.Second,
		LeaseTTL:     ttl,
		TxnTimeout:   20 * time.Second,
		Drain:        5 * time.Second,
		RogueRenewer: true,
	})
	if err := w.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := w.Hist.Close(); err != nil {
		t.Fatalf("hist close: %v", err)
	}

	events := readHistory(t, histPath)
	isRogue := func(e api.Event) bool { return e.AgentID != nil && strings.HasSuffix(*e.AgentID, "-0") }
	var acquiredAt, expiredAt int64
	for i, e := range events {
		if !isRogue(e) {
			continue
		}
		if e.Event == api.EventLeaseAcquired && acquiredAt == 0 {
			acquiredAt = e.TS
		}
		if e.Event == api.EventLeaseExpired && expiredAt == 0 {
			expiredAt = e.TS
			if e.Result == nil || *e.Result != api.ResultExpired {
				t.Errorf("lease_expired result %v, want expired", e.Result)
			}
			// The rogue's transaction ends right after.
			next := ""
			for _, f := range events[i+1:] {
				if isRogue(f) {
					next = f.Event
					break
				}
			}
			if next != api.EventTxnAbandoned {
				t.Errorf("after lease_expired the rogue logged %q, want txn_abandoned", next)
			}
		}
	}
	if acquiredAt == 0 || expiredAt == 0 {
		t.Fatalf("rogue acquired at %d, expired at %d: want both", acquiredAt, expiredAt)
	}
	// Renewals come every TTL/3, so the cut-off is seen within one renewal
	// after the max lifetime. Allow some scheduling slack on top.
	if held := time.Duration(expiredAt-acquiredAt) * time.Millisecond; held < maxLife-50*time.Millisecond || held > maxLife+ttl {
		t.Errorf("rogue held the lease %s, want about %s", held, maxLife)
	}

	// The other agent gets the key after the cut-off.
	other := false
	for _, e := range events {
		if !isRogue(e) && e.Event == api.EventLeaseAcquired && e.TS >= expiredAt-50 {
			other = true
		}
	}
	if !other {
		t.Error("no other agent acquired the key after the rogue was cut off")
	}

	// Wasted time is counted once. The checker adds wastedMs over every event
	// except txn_done, so that sum must equal what the attempts themselves
	// logged. txn_abandoned used to repeat the transaction's total, which
	// doubled the rogue's held time.
	var checkerSum, attemptSum int64
	for _, e := range events {
		if e.Event != api.EventTxnDone {
			checkerSum += e.WastedMs
		}
		switch e.Event {
		case api.EventCommitConflict, api.EventCommitRejected, api.EventLeaseExpired:
			attemptSum += e.WastedMs
		}
	}
	if attemptSum == 0 {
		t.Fatal("the rogue's cut-off logged no wasted time")
	}
	if checkerSum != attemptSum {
		t.Errorf("wastedMs adds up to %d, but the attempts logged %d: some time is counted twice", checkerSum, attemptSum)
	}

	// The metric labels the cut-off max_lifetime, one of the reasons
	// docs/api.md section 4 lists. It used to be renew_failed, so the
	// max_lifetime series never had any data.
	maxLifeSec := wastedSeconds(t, w, "max_lifetime")
	renewSec := wastedSeconds(t, w, "renew_failed")
	if maxLifeSec <= 0 || renewSec != 0 {
		t.Errorf("wasted seconds: max_lifetime %.3f, renew_failed %.3f; want the cut-off under max_lifetime only", maxLifeSec, renewSec)
	}
}

// wastedSeconds reads the locking run's cass_agent_wasted_seconds_total for
// one reason label.
func wastedSeconds(t *testing.T, w *Workload, reason string) float64 {
	t.Helper()
	var m dto.Metric
	if err := w.Metrics.Wasted.WithLabelValues(string(api.Locking), reason).Write(&m); err != nil {
		t.Fatalf("read wasted metric: %v", err)
	}
	return m.GetCounter().GetValue()
}

// With every agent started at once, the rogue renewer could lose the key to
// the others for a whole run and never hold a lease to be cut off (#9's rogue
// scenario failed this way). Run now starts the rogue first, so it holds the
// key before any other agent gets it. With 8 agents, a run without the head
// start gives the rogue the first acquire only about 1 time in 8.
func TestRogueRenewerHoldsTheKeyFirst(t *testing.T) {
	const ttl = 300 * time.Millisecond
	mc := startMiniClusterWith(t, node.Config{Strategy: api.Locking, NodeID: "node-1", Epoch: 1,
		LeaseTTL: ttl, LeaseMaxLifetime: 10 * time.Second})
	w, histPath := buildWorkload(t, mc, api.Locking, Config{
		Agents:       8,
		Keys:         1,
		Think:        5 * time.Millisecond,
		Duration:     300 * time.Millisecond,
		LeaseTTL:     ttl,
		TxnTimeout:   20 * time.Second,
		Drain:        5 * time.Second,
		RogueRenewer: true,
	})
	if err := w.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := w.Hist.Close(); err != nil {
		t.Fatalf("hist close: %v", err)
	}
	for _, e := range readHistory(t, histPath) {
		if e.Event != api.EventLeaseAcquired {
			continue
		}
		if e.AgentID == nil || !strings.HasSuffix(*e.AgentID, "-0") {
			t.Fatalf("first lease_acquired is by %v, want the rogue (agent 0)", e.AgentID)
		}
		return
	}
	t.Fatal("no lease_acquired in the history")
}

// If the rogue cannot get the key (someone else holds it), Run must not wait
// for it past the end of the run. The head start ends at the earliest of the
// rogue's first lease, rogueHeadStart, or --duration.
func TestRogueHeadStartEndsWithTheRun(t *testing.T) {
	mc := startMiniClusterWith(t, node.Config{Strategy: api.Locking, NodeID: "node-1", Epoch: 1,
		LeaseTTL: time.Minute, LeaseMaxLifetime: time.Minute})
	w, _ := buildWorkload(t, mc, api.Locking, Config{
		Agents:       3,
		Keys:         1,
		Think:        5 * time.Millisecond,
		Duration:     300 * time.Millisecond,
		LeaseTTL:     300 * time.Millisecond,
		TxnTimeout:   20 * time.Second,
		Drain:        time.Second,
		RogueRenewer: true,
	})
	// Hold k0 for a minute from outside the workload.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if l, err := w.Client.AcquireLease(ctx, "k0", time.Minute.Milliseconds()); err != nil || l.Result != api.ResultAcquired {
		t.Fatalf("pre-acquire: %+v %v", l, err)
	}

	start := time.Now()
	if err := w.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if took := time.Since(start); took >= rogueHeadStart {
		t.Errorf("Run took %s, want it to end with the run (300ms + 1s drain), not wait out the %s head start", took, rogueHeadStart)
	}
}

// A crash that fell between transactions used to park the agent silently, so
// under locking it held no lease and the history had no crash at all (#9 found
// this). Now the crash always lands inside a transaction: right after a lease
// acquire under locking, right after a read under OCC. Several crash times
// are tried so some of them fall between transactions.
func TestCrashAlwaysLandsInsideATransaction(t *testing.T) {
	for _, strategy := range []api.Strategy{api.OCC, api.Locking} {
		for _, after := range []time.Duration{100, 113, 127, 141, 155} {
			after := after * time.Millisecond
			t.Run(fmt.Sprintf("%s/%s", strategy, after), func(t *testing.T) {
				mc := startMiniCluster(t, strategy)
				w, histPath := buildWorkload(t, mc, strategy, Config{
					Agents:          1,
					Keys:            1,
					Think:           5 * time.Millisecond,
					Duration:        400 * time.Millisecond,
					LeaseTTL:        time.Second,
					TxnTimeout:      10 * time.Second,
					Drain:           5 * time.Second,
					CrashAgentAfter: after,
				})
				if err := w.Run(context.Background()); err != nil {
					t.Fatalf("Run: %v", err)
				}
				if err := w.Hist.Close(); err != nil {
					t.Fatalf("hist close: %v", err)
				}
				events := readHistory(t, histPath)
				// Under locking the crashed transaction must hold a lease;
				// under OCC it must have read. Either way it never commits.
				want := api.EventReadOK
				if strategy == api.Locking {
					want = api.EventLeaseAcquired
				}
				crashes := 0
				for i, e := range events {
					if e.Event != api.EventTxnAbandoned || e.Result == nil || *e.Result != ReasonAgentCrashed {
						continue
					}
					crashes++
					found, committed := false, false
					for _, f := range events[:i] {
						if f.TxnID == nil || *f.TxnID != *e.TxnID {
							continue
						}
						found = found || f.Event == want
						committed = committed || f.Event == api.EventCommitInvoke
					}
					if !found || committed {
						t.Errorf("crashed transaction: %s seen %v, commit sent %v; want %s and no commit", want, found, committed, want)
					}
					// Nothing after the crash except the end-of-run final_state lines.
					for _, f := range events[i+1:] {
						if f.Event != api.EventFinalState {
							t.Errorf("agent logged %s after it crashed", f.Event)
						}
					}
				}
				if crashes != 1 {
					t.Fatalf("%d crashes logged, want 1", crashes)
				}
			})
		}
	}
}

// TestCrashedAgentGoesQuiet guards two bugs that an end-to-end run exposed
// and that the earlier timing-only test missed.
//
//  1. A crashed agent used to park on ctx.Done(), which Run only cancels when
//     its drain timer fires (--drain defaults to --txn-timeout), stretching a
//     2s run to the full timeout.
//  2. Fixing (1) by waking on the stop flag made the crash path return
//     "retry", so runTxn looped: the crashed agent kept issuing GETs until
//     --txn-timeout. A crashed agent must ABANDON, not retry.
//
// The think time is deliberately much longer than the crash delay so the
// fault lands MID-THINK. With a short think the crash lands between
// transactions, where loop()'s own check handles it, and neither bug shows.
func TestCrashedAgentGoesQuiet(t *testing.T) {
	for _, strategy := range []api.Strategy{api.OCC, api.Locking} {
		t.Run(string(strategy), func(t *testing.T) {
			mc := startMiniCluster(t, strategy)
			const crashAfter = 300 * time.Millisecond
			cfg := Config{
				Agents:          3,
				Keys:            3,
				Think:           2 * time.Second, // >> crashAfter: forces mid-think
				Duration:        700 * time.Millisecond,
				LeaseTTL:        3 * time.Second,
				TxnTimeout:      25 * time.Second,
				Drain:           25 * time.Second, // what --drain defaults to
				CrashAgentAfter: crashAfter,
			}
			w, histPath := buildWorkload(t, mc, strategy, cfg)

			start := time.Now()
			done := make(chan error, 1)
			go func() { done <- w.Run(context.Background()) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("Run did not return: the crash fault is holding the run open")
			}
			if el := time.Since(start); el > 8*time.Second {
				t.Fatalf("run took %s for a 700ms duration: crash fault stretched it", el)
			}

			// Flush the buffered writer before reading. Close is
			// idempotent, so the t.Cleanup close is harmless.
			if err := w.Hist.Close(); err != nil {
				t.Fatalf("hist close: %v", err)
			}
			events := readHistory(t, histPath)
			if len(events) == 0 {
				t.Fatal("no events")
			}
			runStart := events[0].TS
			crashMs := runStart + crashAfter.Milliseconds()

			// Agent 0 is the only crash target. It must issue no request
			// after the crash instant (small grace for scheduling).
			const graceMs = 250
			var stray []string
			for _, e := range events {
				if e.AgentID == nil || !strings.HasSuffix(*e.AgentID, "-0") {
					continue
				}
				if !strings.HasSuffix(e.Event, "_invoke") {
					continue
				}
				if e.TS > crashMs+graceMs {
					stray = append(stray, fmt.Sprintf("%s at +%dms", e.Event, e.TS-runStart))
				}
			}
			if len(stray) > 0 {
				t.Errorf("crashed agent issued %d request(s) after the crash: %v",
					len(stray), stray)
			}
		})
	}
}

// TestUnknownCommitRetriesIdentically pins the workload-side half of the
// Unknown-commit contract: when a commit's response is lost, the retry must
// be byte-identical -- same requestId, same value, same expectedVersion --
// so the server's dedup (#4) can recognise it as the same write instead of
// applying a second one.
//
// Scope note: whether the server absorbs the duplicate is the server's
// property, and internal/node deliberately implements no dedup, so this
// test asserts only what internal/workload controls -- that the resend is
// identical. Re-deriving the value or minting a fresh requestId on retry
// would make a duplicate apply possible, and that is what this catches.
//
// The proxy forwards each commit upstream (so the write lands) and masks the
// FIRST response per requestId with a 503, which the client classifies as
// Unknown.
func TestUnknownCommitRetriesIdentically(t *testing.T) {
	upstream := node.New(node.Config{Strategy: api.OCC, NodeID: "node-1", Epoch: 1})
	up := httptest.NewServer(upstream.Handler())
	defer up.Close()

	var mu sync.Mutex
	bodiesByReqID := map[string][]string{}
	masked := map[string]bool{}

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()

		fwd, err := http.NewRequest(r.Method, up.URL+r.URL.Path, bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(500)
			return
		}
		fwd.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(fwd)
		if err != nil {
			w.WriteHeader(599)
			return
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)

		if strings.HasSuffix(r.URL.Path, "/commit-occ") && resp.StatusCode == 200 {
			var req struct {
				RequestID string `json:"requestId"`
			}
			_ = json.Unmarshal(body, &req)
			if req.RequestID != "" {
				mu.Lock()
				bodiesByReqID[req.RequestID] = append(bodiesByReqID[req.RequestID], string(body))
				first := !masked[req.RequestID]
				masked[req.RequestID] = true
				mu.Unlock()
				if first {
					// The write landed upstream; hide the result.
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"detail":"masked"}`))
					return
				}
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(out)
	}))
	defer proxy.Close()

	dir := t.TempDir()
	shardsPath := filepath.Join(dir, "shards.json")
	host := strings.TrimPrefix(proxy.URL, "http://")
	if err := os.WriteFile(shardsPath,
		[]byte(fmt.Sprintf(`{"nodes":[{"id":"node-1","addr":%q}]}`, host)), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		ShardsPath: shardsPath,
		Strategy:   api.OCC,
		Timeout:    3 * time.Second,
		ClientID:   "dedup1",
		Seed:       7,
		Agents:     3,
		Keys:       2,
		Think:      2 * time.Millisecond,
		Duration:   1200 * time.Millisecond,
		TxnTimeout: 4 * time.Second,
		Drain:      3 * time.Second,
		LeaseTTL:   time.Second,
	}
	cl, err := client.New(cfg.ShardsPath, cfg.Strategy, cfg.Timeout,
		client.WithIDs(client.NewIDsWith(cfg.ClientID)))
	if err != nil {
		t.Fatal(err)
	}
	histPath := filepath.Join(dir, "history.jsonl")
	hist, err := NewHistory(histPath)
	if err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	w := &Workload{Cfg: cfg, Client: cl, Hist: hist, Metrics: NewAgentMetrics(reg)}
	if err := w.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := hist.Close(); err != nil {
		t.Fatalf("hist close: %v", err)
	}

	// The run must actually have gone through the Unknown path.
	var unknowns int
	for _, e := range readHistory(t, histPath) {
		if e.Event == api.EventCommitUnknown {
			unknowns++
		}
	}
	if unknowns == 0 {
		t.Fatal("no commit_unknown events: the Unknown path was not exercised")
	}

	mu.Lock()
	defer mu.Unlock()
	var retried int
	for rid, bodies := range bodiesByReqID {
		if len(bodies) < 2 {
			continue
		}
		retried++
		for i, b := range bodies[1:] {
			if b != bodies[0] {
				t.Fatalf("requestId %s resend %d differs from the original:\n first: %s\n  then: %s",
					rid, i+1, bodies[0], b)
			}
		}
	}
	if retried == 0 {
		t.Fatal("no requestId was resent: the same-requestId retry never reached the server")
	}
	t.Logf("verified %d resent requestIds were byte-identical (%d commit_unknown events)",
		retried, unknowns)
}
