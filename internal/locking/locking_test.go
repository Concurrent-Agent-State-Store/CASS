package locking

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/lease"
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

// Small limits, as #7 asks, so the tests stay fast.
const (
	ttl         = 500 * time.Millisecond
	maxLifetime = 3 * time.Second
)

func TestTwoAgentsHandoff(t *testing.T) {
	n := NewNode("node-1", 1, newFakeClock(), ttl, maxLifetime)

	a := n.Acquire("k", ttl)
	if a.Result != api.ResultAcquired {
		t.Fatalf("A acquire = %q, want acquired", a.Result)
	}
	if b := n.Acquire("k", ttl); b.Result != api.ResultHeld {
		t.Fatalf("B acquire = %q, want held", b.Result)
	}

	resp, err := n.CommitLocked("k", a.LeaseID, a.FencingGeneration, "1", "reqA")
	if err != nil || resp.Result != api.ResultCommitted {
		t.Fatalf("A commit = %+v err=%v, want committed", resp, err)
	}
	if r := n.Release("k", a.LeaseID); r.Result != api.ResultReleased {
		t.Fatalf("A release = %q, want released", r.Result)
	}

	b := n.Acquire("k", ttl)
	if b.Result != api.ResultAcquired {
		t.Fatalf("B acquire after release = %q, want acquired", b.Result)
	}
	if b.FencingGeneration <= a.FencingGeneration {
		t.Fatalf("B generation %d must be above A's %d", b.FencingGeneration, a.FencingGeneration)
	}
}

func TestExpiredLeaseCommitRejected(t *testing.T) {
	clk := newFakeClock()
	n := NewNode("node-1", 1, clk, ttl, maxLifetime)

	a := n.Acquire("k", ttl)
	clk.Advance(ttl) // A never renews

	resp, err := n.CommitLocked("k", a.LeaseID, a.FencingGeneration, "1", "reqA")
	if err != nil || resp.Result != api.ResultRejected {
		t.Fatalf("late commit = %+v err=%v, want rejected", resp, err)
	}
}

func TestHungAgentStopsAtMaxLifetime(t *testing.T) {
	clk := newFakeClock()
	n := NewNode("node-1", 1, clk, ttl, maxLifetime)

	a := n.Acquire("k", ttl)

	// A is stuck but its renew loop keeps running every TTL/2.
	var elapsed time.Duration
	for {
		clk.Advance(ttl / 2)
		elapsed += ttl / 2
		got := n.Renew("k", a.LeaseID, ttl)
		if elapsed >= maxLifetime {
			if got.Result != api.ResultExpired {
				t.Fatalf("renew at %s = %q, want expired", elapsed, got.Result)
			}
			break
		}
		if got.Result != api.ResultRenewed {
			t.Fatalf("renew at %s = %q, want renewed", elapsed, got.Result)
		}
	}

	resp, _ := n.CommitLocked("k", a.LeaseID, a.FencingGeneration, "1", "reqA")
	if resp.Result != api.ResultRejected {
		t.Fatalf("commit after max lifetime = %q, want rejected", resp.Result)
	}
	if b := n.Acquire("k", ttl); b.Result != api.ResultAcquired {
		t.Fatalf("key should be free after max lifetime, got %q", b.Result)
	}
}

func TestRestartRejectsOldLease(t *testing.T) {
	n := NewNode("node-1", 1, newFakeClock(), ttl, maxLifetime)
	a := n.Acquire("k", ttl)

	n2 := n.Restart()
	if n2.Epoch() <= n.Epoch() {
		t.Fatalf("epoch after restart %d must be above %d", n2.Epoch(), n.Epoch())
	}

	resp, _ := n2.CommitLocked("k", a.LeaseID, a.FencingGeneration, "1", "reqA")
	if resp.Result != api.ResultRejected {
		t.Fatalf("commit with a lease from before the crash = %q, want rejected", resp.Result)
	}

	b := n2.Acquire("k", ttl)
	if b.Result != api.ResultAcquired || b.FencingGeneration <= a.FencingGeneration {
		t.Fatalf("acquire after restart = %+v, want a generation above %d", b, a.FencingGeneration)
	}
}

// The counter workload from #2. Each agent adds one to the same key, so with
// no lost updates the final value equals the number of agents.
func TestNoLostUpdatesUnderContention(t *testing.T) {
	// Real clock and a long TTL, so no lease expires while it is held.
	n := NewNode("node-1", 1, lease.RealClock{}, 2*time.Second, 10*time.Second)

	const agents = 100
	var wg sync.WaitGroup
	for i := 0; i < agents; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for attempt := 0; ; attempt++ {
				a := n.Acquire("counter", 0)
				if a.Result != api.ResultAcquired {
					time.Sleep(time.Millisecond) // held, back off and try again
					continue
				}
				v, _ := strconv.Atoi(n.Get("counter").Value)
				reqID := "agent" + strconv.Itoa(id) + "-a" + strconv.Itoa(attempt) + "-c"
				resp, err := n.CommitLocked("counter", a.LeaseID, a.FencingGeneration, strconv.Itoa(v+1), reqID)
				n.Release("counter", a.LeaseID)
				if err == nil && resp.Result == api.ResultCommitted {
					return
				}
			}
		}(i)
	}
	wg.Wait()

	if got := n.Get("counter").Value; got != strconv.Itoa(agents) {
		t.Fatalf("final counter = %s, want %d", got, agents)
	}
}

func TestRetryAfterLeaseGoneGetsFirstAnswer(t *testing.T) {
	clk := newFakeClock()
	n := NewNode("node-1", 1, clk, ttl, maxLifetime)

	a := n.Acquire("k", ttl)
	first, _ := n.CommitLocked("k", a.LeaseID, a.FencingGeneration, "7", "req-1")
	if first.Result != api.ResultCommitted {
		t.Fatalf("first commit = %q, want committed", first.Result)
	}

	// The reply was lost, the lease is gone, and the client retries.
	n.Release("k", a.LeaseID)
	clk.Advance(ttl)
	again, err := n.CommitLocked("k", a.LeaseID, a.FencingGeneration, "7", "req-1")
	if err != nil || again != first {
		t.Fatalf("retry = %+v err=%v, want the first answer %+v", again, err, first)
	}
	if g := n.Get("k"); g.Version != 1 {
		t.Fatalf("retry applied the write twice, version = %d", g.Version)
	}

	if _, err := n.CommitLocked("k", a.LeaseID, a.FencingGeneration, "8", "req-1"); err != ErrReusedRequest {
		t.Fatalf("same requestId with a new value: err=%v, want ErrReusedRequest", err)
	}
}

func TestTTLIsCappedForDirectCalls(t *testing.T) {
	clk := newFakeClock()
	n := NewNode("node-1", 1, clk, ttl, maxLifetime)

	// Ask for a minute. The node default is 500ms, so that is all A gets.
	a := n.Acquire("k", time.Minute)
	clk.Advance(ttl)
	if resp, _ := n.CommitLocked("k", a.LeaseID, a.FencingGeneration, "1", "reqA"); resp.Result != api.ResultRejected {
		t.Fatalf("commit after 500ms = %q, want rejected because the TTL is capped", resp.Result)
	}
}

func TestHandlerHappyPath(t *testing.T) {
	srv := httptest.NewServer(NewNode("node-1", 1, newFakeClock(), ttl, maxLifetime).Handler())
	defer srv.Close()

	var lr api.LeaseResponse
	if code := post(t, srv.URL+"/kv/k/lease", `{}`, &lr); code != http.StatusOK || lr.Result != api.ResultAcquired {
		t.Fatalf("acquire = %d %+v", code, lr)
	}

	var cr api.CommitResponse
	body := `{"leaseId":"` + lr.LeaseID + `","fencingGeneration":` + strconv.FormatUint(lr.FencingGeneration, 10) +
		`,"value":"9","requestId":"c7f3-t1-a1-c"}`
	if code := post(t, srv.URL+"/kv/k/commit-locked", body, &cr); code != http.StatusOK || cr.Result != api.ResultCommitted || cr.Version != 1 {
		t.Fatalf("commit = %d %+v", code, cr)
	}

	resp, err := http.Get(srv.URL + "/kv/k")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var gr api.GetResponse
	if err := json.NewDecoder(resp.Body).Decode(&gr); err != nil || resp.StatusCode != http.StatusOK || gr.Value != "9" {
		t.Fatalf("get = %d %+v err=%v", resp.StatusCode, gr, err)
	}
}

func TestHandlerTTLAndBadInput(t *testing.T) {
	clk := newFakeClock()
	srv := httptest.NewServer(NewNode("node-1", 1, clk, ttl, maxLifetime).Handler())
	defer srv.Close()

	// ttlMs above the default is capped at 500ms.
	var lr api.LeaseResponse
	post(t, srv.URL+"/kv/k/lease", `{"ttlMs":60000}`, &lr)
	clk.Advance(ttl)
	var cr api.CommitResponse
	body := `{"leaseId":"` + lr.LeaseID + `","fencingGeneration":` + strconv.FormatUint(lr.FencingGeneration, 10) +
		`,"value":"1","requestId":"c7f3-t1-a1-c"}`
	post(t, srv.URL+"/kv/k/commit-locked", body, &cr)
	if cr.Result != api.ResultRejected {
		t.Fatalf("commit after 500ms = %q, want rejected", cr.Result)
	}

	var e api.ErrorResponse
	if code := post(t, srv.URL+"/kv/k2/lease", `{"ttlMs":-1}`, &e); code != http.StatusBadRequest {
		t.Fatalf("negative ttlMs status = %d, want 400", code)
	}
	if code := post(t, srv.URL+"/kv/bad$key/lease", `{}`, &e); code != http.StatusBadRequest {
		t.Fatalf("bad key status = %d, want 400", code)
	}
	if code := post(t, srv.URL+"/kv/k/commit-locked", `{"value":"x"}`, &e); code != http.StatusBadRequest {
		t.Fatalf("missing fields status = %d, want 400", code)
	}
}

// post sends a JSON body, decodes the reply into dst and returns the status.
func post(t *testing.T, url, body string, dst any) int {
	t.Helper()
	resp, err := http.Post(url, "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		t.Fatalf("POST %s: decode: %v", url, err)
	}
	return resp.StatusCode
}
