package node

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
)

// fakeClock only moves when the test calls advance, so lease tests never sleep.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func startLocking(t *testing.T, epoch uint32, clock *fakeClock, ttl, maxLife time.Duration) *harness {
	t.Helper()
	cfg := Config{Strategy: api.Locking, NodeID: "test-node", Epoch: epoch, LeaseTTL: ttl, LeaseMaxLifetime: maxLife}
	if clock != nil {
		cfg.Clock = clock
	}
	return startWith(t, cfg)
}

func (h *harness) acquire(key, body string) api.LeaseResponse {
	h.t.Helper()
	var r api.LeaseResponse
	if code := h.call("POST", "/kv/"+key+"/lease", body, &r); code != 200 {
		h.t.Fatalf("acquire %s: status %d", key, code)
	}
	return r
}

func (h *harness) renew(key, leaseID, body string) string {
	h.t.Helper()
	var r api.ResultResponse
	if code := h.call("POST", "/kv/"+key+"/lease/"+leaseID+"/renew", body, &r); code != 200 {
		h.t.Fatalf("renew %s: status %d", key, code)
	}
	return r.Result
}

func (h *harness) release(key, leaseID string) string {
	h.t.Helper()
	var r api.ResultResponse
	if code := h.call("DELETE", "/kv/"+key+"/lease/"+leaseID, "", &r); code != 200 {
		h.t.Fatalf("release %s: status %d", key, code)
	}
	return r.Result
}

func lockedBody(leaseID string, gen uint64, value, reqID string) string {
	b, _ := json.Marshal(api.CommitLockedRequest{LeaseID: leaseID, FencingGeneration: gen, Value: value, RequestID: reqID})
	return string(b)
}

func (h *harness) commitLocked(key, leaseID string, gen uint64, value, reqID string) api.CommitResponse {
	h.t.Helper()
	var r api.CommitResponse
	if code := h.call("POST", "/kv/"+key+"/commit-locked", lockedBody(leaseID, gen, value, reqID), &r); code != 200 {
		h.t.Fatalf("commit-locked %s: status %d", key, code)
	}
	return r
}

func TestLockingHandoff(t *testing.T) {
	h := startLocking(t, 1, newFakeClock(), 0, 0)
	a := h.acquire("k0", "")
	if a.Result != api.ResultAcquired || a.LeaseID == "" || a.FencingGeneration == 0 {
		t.Fatalf("A acquire: %+v", a)
	}
	if b := h.acquire("k0", ""); b.Result != api.ResultHeld || b.LeaseID != "" {
		t.Fatalf("B acquire while A holds: %+v, want held with no lease", b)
	}
	if c := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c"); c.Result != api.ResultCommitted || c.Version != 1 {
		t.Fatalf("A commit: %+v", c)
	}
	if r := h.release("k0", a.LeaseID); r != api.ResultReleased {
		t.Fatalf("A release: %s", r)
	}
	b := h.acquire("k0", "")
	if b.Result != api.ResultAcquired || b.FencingGeneration <= a.FencingGeneration {
		t.Fatalf("B acquire after release: %+v, want a higher generation than %d", b, a.FencingGeneration)
	}
	// A's lease is gone, so its late commit is rejected and reports the current version.
	if c := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "stale", "c-t2-a1-c"); c.Result != api.ResultRejected || c.Version != 1 {
		t.Fatalf("stale commit: %+v, want rejected at version 1", c)
	}
	if c := h.commitLocked("k0", b.LeaseID, b.FencingGeneration, "2", "c-t3-a2-c"); c.Result != api.ResultCommitted || c.Version != 2 {
		t.Fatalf("B commit: %+v", c)
	}
	if g := h.get("k0"); g.Value != "2" || g.Version != 2 {
		t.Fatalf("final state %+v", g)
	}
}

func TestLockingWrongIDOrGenerationIsRejected(t *testing.T) {
	h := startLocking(t, 1, newFakeClock(), 0, 0)
	a := h.acquire("k0", "")
	if c := h.commitLocked("k0", a.LeaseID, a.FencingGeneration+1, "x", "c-t1-a1-c"); c.Result != api.ResultRejected {
		t.Fatalf("wrong generation: %+v", c)
	}
	if c := h.commitLocked("k0", "l999", a.FencingGeneration, "x", "c-t2-a1-c"); c.Result != api.ResultRejected {
		t.Fatalf("wrong lease id: %+v", c)
	}
	// A lease on k0 does not let its holder write k1.
	if c := h.commitLocked("k1", a.LeaseID, a.FencingGeneration, "x", "c-t3-a1-c"); c.Result != api.ResultRejected {
		t.Fatalf("lease used on another key: %+v", c)
	}
	// Wrong ids cannot renew or release someone else's lease.
	if r := h.renew("k0", "l999", ""); r != api.ResultExpired {
		t.Fatalf("renew with wrong id: %s", r)
	}
	if r := h.release("k0", "l999"); r != api.ResultExpired {
		t.Fatalf("release with wrong id: %s", r)
	}
	if b := h.acquire("k0", ""); b.Result != api.ResultHeld {
		t.Fatalf("holder lost its lease to a wrong-id call: %+v", b)
	}
	if g := h.get("k0"); g.Version != 0 {
		t.Fatalf("a rejected commit wrote: %+v", g)
	}
	if c := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t4-a1-c"); c.Result != api.ResultCommitted {
		t.Fatalf("holder commit: %+v", c)
	}
}

func TestLockingExpiredLease(t *testing.T) {
	clock := newFakeClock()
	h := startLocking(t, 1, clock, 500*time.Millisecond, 0)
	a := h.acquire("k0", "")
	clock.advance(500 * time.Millisecond)
	if c := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c"); c.Result != api.ResultRejected || c.Version != 0 {
		t.Fatalf("commit at expiry: %+v, want rejected at version 0", c)
	}
	if r := h.renew("k0", a.LeaseID, ""); r != api.ResultExpired {
		t.Fatalf("renew after expiry: %s", r)
	}
	if r := h.release("k0", a.LeaseID); r != api.ResultExpired {
		t.Fatalf("release after expiry: %s", r)
	}
	if b := h.acquire("k0", ""); b.Result != api.ResultAcquired {
		t.Fatalf("acquire after expiry: %+v", b)
	}
}

// A hung agent that keeps renewing still loses its lease at the max lifetime.
func TestLockingMaxLifetime(t *testing.T) {
	clock := newFakeClock()
	h := startLocking(t, 1, clock, time.Second, 2*time.Second)
	a := h.acquire("k0", "")
	for i := 0; i < 3; i++ {
		clock.advance(500 * time.Millisecond)
		if r := h.renew("k0", a.LeaseID, ""); r != api.ResultRenewed {
			t.Fatalf("renew %d: %s", i, r)
		}
	}
	// Now 1.5s in. The last renew asked for 2.5s but got 2s.
	clock.advance(499 * time.Millisecond)
	if c := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c"); c.Result != api.ResultCommitted {
		t.Fatalf("commit just before max lifetime: %+v", c)
	}
	clock.advance(time.Millisecond)
	if r := h.renew("k0", a.LeaseID, ""); r != api.ResultExpired {
		t.Fatalf("renew at max lifetime: %s", r)
	}
	if c := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "2", "c-t2-a1-c"); c.Result != api.ResultRejected {
		t.Fatalf("commit at max lifetime: %+v", c)
	}
}

// ttlMs of 0, missing or above --lease-ttl means --lease-ttl. A huge value must
// not overflow into a short or negative lease.
func TestLockingTTLRules(t *testing.T) {
	clock := newFakeClock()
	h := startLocking(t, 1, clock, 500*time.Millisecond, 0)
	for i, tc := range []struct {
		body string
		ttl  time.Duration
	}{
		{"", 500 * time.Millisecond},
		{`{}`, 500 * time.Millisecond},
		{`{"ttlMs":0}`, 500 * time.Millisecond},
		{`{"ttlMs":60000}`, 500 * time.Millisecond},
		{`{"ttlMs":288230376151711745}`, 500 * time.Millisecond},
		{`{"ttlMs":200}`, 200 * time.Millisecond},
	} {
		key := fmt.Sprintf("ttl%d", i)
		a := h.acquire(key, tc.body)
		clock.advance(tc.ttl - time.Millisecond)
		if c := h.commitLocked(key, a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c"); c.Result != api.ResultCommitted {
			t.Errorf("%s: commit 1ms before %v: %+v", tc.body, tc.ttl, c)
		}
		clock.advance(time.Millisecond)
		if c := h.commitLocked(key, a.LeaseID, a.FencingGeneration, "2", "c-t2-a1-c"); c.Result != api.ResultRejected {
			t.Errorf("%s: commit at %v: %+v", tc.body, tc.ttl, c)
		}
	}

	// Renew follows the same rule.
	a := h.acquire("renew", "")
	if r := h.renew("renew", a.LeaseID, `{"ttlMs":60000}`); r != api.ResultRenewed {
		t.Fatalf("renew: %s", r)
	}
	clock.advance(500 * time.Millisecond)
	if c := h.commitLocked("renew", a.LeaseID, a.FencingGeneration, "1", "c-t3-a1-c"); c.Result != api.ResultRejected {
		t.Fatalf("renew ttl was not capped: %+v", c)
	}
}

// After a restart the epoch is higher, so new generations are higher and a
// lease from before the restart cannot commit.
func TestLockingNewEpochRejectsOldLease(t *testing.T) {
	clock := newFakeClock()
	before := startLocking(t, 1, clock, 0, 0)
	old := before.acquire("k0", "")

	after := startLocking(t, 2, clock, 0, 0)
	cur := after.acquire("k0", "")
	if cur.Result != api.ResultAcquired || cur.FencingGeneration <= old.FencingGeneration || cur.LeaseID == old.LeaseID {
		t.Fatalf("after restart: %+v, old %+v", cur, old)
	}
	if c := after.commitLocked("k0", old.LeaseID, old.FencingGeneration, "x", "c-t1-a1-c"); c.Result != api.ResultRejected {
		t.Fatalf("old lease committed after restart: %+v", c)
	}
	if c := after.commitLocked("k0", cur.LeaseID, old.FencingGeneration, "x", "c-t2-a1-c"); c.Result != api.ResultRejected {
		t.Fatalf("old generation committed after restart: %+v", c)
	}
	if c := after.commitLocked("k0", cur.LeaseID, cur.FencingGeneration, "1", "c-t3-a2-c"); c.Result != api.ResultCommitted {
		t.Fatalf("new holder: %+v", c)
	}
}

// 100 agents each acquire, read, think, write value+1 and release. Locking
// must keep all 100 increments, the same check the OCC test makes.
func TestLockingLosesNothing(t *testing.T) {
	h := startLocking(t, 1, nil, 0, 0)
	const agents = 100
	deadline := time.Now().Add(20 * time.Second)
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i := 0; i < agents; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-gate
			var l api.LeaseResponse
			for {
				if time.Now().After(deadline) {
					t.Errorf("agent %d: no lease before the deadline", id)
					return
				}
				code, err := h.send("POST", "/kv/k0/lease", "", &l)
				if err != nil || code != 200 {
					t.Errorf("agent %d: acquire status %d err %v", id, code, err)
					return
				}
				if l.Result == api.ResultAcquired {
					break
				}
				time.Sleep(time.Millisecond)
			}
			var r api.GetResponse
			if code, err := h.send("GET", "/kv/k0", "", &r); err != nil || code != 200 {
				t.Errorf("agent %d: GET status %d err %v", id, code, err)
				return
			}
			n, _ := strconv.Atoi(r.Value)
			time.Sleep(time.Millisecond)
			var c api.CommitResponse
			body := lockedBody(l.LeaseID, l.FencingGeneration, strconv.Itoa(n+1), fmt.Sprintf("c-t1-a%d-c", id))
			if code, err := h.send("POST", "/kv/k0/commit-locked", body, &c); err != nil || code != 200 || c.Result != api.ResultCommitted {
				t.Errorf("agent %d: commit status %d err %v %+v", id, code, err, c)
				return
			}
			var rel api.ResultResponse
			if code, err := h.send("DELETE", "/kv/k0/lease/"+l.LeaseID, "", &rel); err != nil || code != 200 || rel.Result != api.ResultReleased {
				t.Errorf("agent %d: release status %d err %v %+v", id, code, err, rel)
			}
		}(i)
	}
	close(gate)
	wg.Wait()
	if g := h.get("k0"); g.Value != strconv.Itoa(agents) || g.Version != agents {
		t.Fatalf("got %+v, want value and version %d", g, agents)
	}
}

func TestLockingBadBodies(t *testing.T) {
	h := startLocking(t, 1, newFakeClock(), 0, 0)
	for _, c := range []struct{ name, method, path, body string }{
		{"lease negative ttlMs", "POST", "/kv/k0/lease", `{"ttlMs":-1}`},
		{"lease wrong case", "POST", "/kv/k0/lease", `{"TTLMS":100}`},
		{"lease not an object", "POST", "/kv/k0/lease", `[1]`},
		{"renew negative ttlMs", "POST", "/kv/k0/lease/l1/renew", `{"ttlMs":-1}`},
		{"commit wrong case", "POST", "/kv/k0/commit-locked", `{"LEASEID":"l1","fencingGeneration":1,"value":"x","requestId":"r"}`},
		{"commit missing gen", "POST", "/kv/k0/commit-locked", `{"leaseId":"l1","value":"x","requestId":"r"}`},
		{"commit empty requestId", "POST", "/kv/k0/commit-locked", `{"leaseId":"l1","fencingGeneration":1,"value":"x","requestId":""}`},
		{"commit empty body", "POST", "/kv/k0/commit-locked", ""},
	} {
		var e api.ErrorResponse
		if code := h.call(c.method, c.path, c.body, &e); code != 400 || e.Error == "" {
			t.Errorf("%s: status %d body %+v, want 400 with error", c.name, code, e)
		}
	}
	// None of the bad calls took the lease or wrote.
	if a := h.acquire("k0", ""); a.Result != api.ResultAcquired {
		t.Fatalf("a bad lease call took the lease: %+v", a)
	}
	if g := h.get("k0"); g.Version != 0 {
		t.Fatalf("a bad request wrote: %+v", g)
	}
}

func metricsText(t *testing.T, h *harness) string {
	t.Helper()
	resp, err := h.client.Get(h.url + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// Each lease result has a different count so swapped labels would show.
func TestLockingMetrics(t *testing.T) {
	h := startLocking(t, 1, newFakeClock(), 0, 0)
	a := h.acquire("k0", "")
	h.acquire("k0", "")
	h.acquire("k0", "")
	h.renew("k0", a.LeaseID, "")
	h.renew("k0", "l999", "")
	h.release("k0", "l999")
	h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c")
	h.commitLocked("k0", a.LeaseID, a.FencingGeneration+1, "2", "c-t2-a1-c")
	h.release("k0", a.LeaseID)
	h.call("POST", "/kv/k0/lease", `{"ttlMs":-1}`, nil) // 400, not counted as a lease result

	text := metricsText(t, h)
	for _, want := range []string{
		`cass_leases_total{result="acquired"} 1`,
		`cass_leases_total{result="held"} 2`,
		`cass_leases_total{result="renewed"} 1`,
		`cass_leases_total{result="expired"} 2`,
		`cass_leases_total{result="released"} 1`,
		`cass_commits_total{result="committed",strategy="locking"} 1`,
		`cass_commits_total{result="rejected",strategy="locking"} 1`,
		`cass_requests_total{op="lease_acquire",result="held",strategy="locking"} 2`,
		`cass_requests_total{op="lease_acquire",result="bad_request",strategy="locking"} 1`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	if strings.Contains(text, `cass_leases_total{result="bad_request"`) {
		t.Error("a 400 was counted in cass_leases_total")
	}

	// A node that is not locking answers rejected, which is not a lease result.
	occ := start(t, api.OCC)
	occ.call("POST", "/kv/k0/lease", "", nil)
	if text := metricsText(t, occ); strings.Contains(text, `cass_leases_total{result="rejected"`) {
		t.Error("an OCC node counted a lease result")
	}
}
