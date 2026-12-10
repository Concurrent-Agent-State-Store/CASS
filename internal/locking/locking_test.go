package locking

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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
	deadline := time.Now().Add(10 * time.Second) // fail instead of hanging
	var wg sync.WaitGroup
	for i := 0; i < agents; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for attempt := 0; ; attempt++ {
				if time.Now().After(deadline) {
					t.Errorf("agent %d did not commit within 10s", id)
					return
				}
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
	if _, err := n.CommitLocked("other", a.LeaseID, a.FencingGeneration, "7", "req-1"); err != ErrReusedRequest {
		t.Fatalf("same requestId on another key: err=%v, want ErrReusedRequest", err)
	}
}

// Only committed results go in the dedup table, so a requestId whose first
// try was rejected is checked again on retry.
func TestRejectedCommitIsNotRemembered(t *testing.T) {
	clk := newFakeClock()
	n := NewNode("node-1", 1, clk, ttl, maxLifetime)

	a := n.Acquire("k", ttl)
	clk.Advance(ttl)
	if resp, _ := n.CommitLocked("k", a.LeaseID, a.FencingGeneration, "1", "req-1"); resp.Result != api.ResultRejected {
		t.Fatalf("commit with an expired lease = %q, want rejected", resp.Result)
	}

	b := n.Acquire("k", ttl)
	resp, err := n.CommitLocked("k", b.LeaseID, b.FencingGeneration, "1", "req-1")
	if err != nil || resp.Result != api.ResultCommitted {
		t.Fatalf("retry with a valid lease = %+v err=%v, want committed", resp, err)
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

	if g := getHTTP(t, srv.URL, "k"); g.Value != "9" || g.Version != 1 {
		t.Fatalf("get = %+v, want value 9 at version 1", g)
	}
}

// Over HTTP a lease lasts exactly the 500ms default whatever ttlMs asks for,
// including a value so large it would overflow time.Duration.
func TestHandlerTTLIsCapped(t *testing.T) {
	for _, body := range []string{`{}`, `{"ttlMs":60000}`, `{"ttlMs":288230376151711745}`} {
		clk := newFakeClock()
		srv := httptest.NewServer(NewNode("node-1", 1, clk, ttl, maxLifetime).Handler())

		a := acquireHTTP(t, srv.URL, "a", body)
		b := acquireHTTP(t, srv.URL, "b", body)
		clk.Advance(ttl - time.Millisecond)
		if got := commitHTTP(t, srv.URL, "a", a, "r1"); got != api.ResultCommitted {
			t.Errorf("%s: commit at 499ms = %q, want committed", body, got)
		}
		clk.Advance(time.Millisecond)
		if got := commitHTTP(t, srv.URL, "b", b, "r2"); got != api.ResultRejected {
			t.Errorf("%s: commit at 500ms = %q, want rejected", body, got)
		}
		srv.Close()
	}
}

func TestHandlerRejectsBadBodies(t *testing.T) {
	srv := httptest.NewServer(NewNode("node-1", 1, newFakeClock(), ttl, maxLifetime).Handler())
	defer srv.Close()

	good := `"leaseId":"l1","fencingGeneration":1,"value":"1","requestId":"r1"`
	cases := []struct{ path, body string }{
		{"/kv/k/commit-locked", ``},
		{"/kv/k/commit-locked", `null`},
		{"/kv/k/commit-locked", `{"leaseId":"l1","fencingGeneration":1,"requestId":"r1"}`},
		{"/kv/k/commit-locked", `{"leaseId":"l1","fencingGeneration":1,"value":null,"requestId":"r1"}`},
		{"/kv/k/commit-locked", `{"leaseId":"l1","fencingGeneration":1,"value":"1","requestId":""}`},
		{"/kv/k/commit-locked", `{` + good + `,"VALUE":"999"}`},
		{"/kv/k/commit-locked", `{` + good + `,"extra":1}`},
		{"/kv/k/commit-locked", `{` + good + `} {}`},
		{"/kv/k/lease", `{"TTLMS":100}`},
		{"/kv/k/lease", `null`},
		{"/kv/k/lease", `[]`},
		{"/kv/k/lease", `{"ttlMs":-1}`},
		{"/kv/bad$key/lease", `{}`},
	}
	for _, c := range cases {
		var e api.ErrorResponse
		if code := post(t, srv.URL+c.path, c.body, &e); code != http.StatusBadRequest {
			t.Errorf("POST %s %s: status %d, want 400", c.path, c.body, code)
		}
	}

	if g := getHTTP(t, srv.URL, "k"); g.Version != 0 {
		t.Fatalf("a bad body changed the store: %+v", g)
	}
}

func TestMetricsCounts(t *testing.T) {
	n := NewNode("node-1", 1, newFakeClock(), ttl, maxLifetime)

	// Counts differ on purpose, so swapped labels would show up.
	a := n.Acquire("k", ttl)
	n.Acquire("k", ttl)
	n.Acquire("k", ttl)
	n.Renew("k", a.LeaseID, ttl)
	n.Renew("k", "lbogus", ttl)
	n.Renew("k", "lbogus", ttl)
	n.CommitLocked("k", a.LeaseID, a.FencingGeneration, "1", "r1")
	n.CommitLocked("k", a.LeaseID, a.FencingGeneration, "1", "r1") // replay, must not count again
	n.Release("k", a.LeaseID)
	n.CommitLocked("k", a.LeaseID, a.FencingGeneration, "2", "r2")

	srv := httptest.NewServer(n.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	for _, line := range []string{
		`cass_leases_total{result="acquired"} 1`,
		`cass_leases_total{result="held"} 2`,
		`cass_leases_total{result="renewed"} 1`,
		`cass_leases_total{result="expired"} 2`,
		`cass_leases_total{result="released"} 1`,
		`cass_commits_total{result="committed",strategy="locking"} 1`,
		`cass_commits_total{result="rejected",strategy="locking"} 1`,
	} {
		if !strings.Contains(string(body), line+"\n") {
			t.Errorf("metrics missing %q", line)
		}
	}
}

// acquireHTTP takes a lease over HTTP and fails the test if it is not granted.
func acquireHTTP(t *testing.T, url, key, body string) api.LeaseResponse {
	t.Helper()
	var lr api.LeaseResponse
	if code := post(t, url+"/kv/"+key+"/lease", body, &lr); code != http.StatusOK || lr.Result != api.ResultAcquired {
		t.Fatalf("acquire %s with %s = %d %+v", key, body, code, lr)
	}
	return lr
}

// commitHTTP sends commit-locked with the given lease and returns the result.
func commitHTTP(t *testing.T, url, key string, lr api.LeaseResponse, reqID string) string {
	t.Helper()
	body := `{"leaseId":"` + lr.LeaseID + `","fencingGeneration":` + strconv.FormatUint(lr.FencingGeneration, 10) +
		`,"value":"1","requestId":"` + reqID + `"}`
	var cr api.CommitResponse
	if code := post(t, url+"/kv/"+key+"/commit-locked", body, &cr); code != http.StatusOK {
		t.Fatalf("commit on %s: status %d", key, code)
	}
	return cr.Result
}

func getHTTP(t *testing.T, url, key string) api.GetResponse {
	t.Helper()
	resp, err := http.Get(url + "/kv/" + key)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var g api.GetResponse
	if err := json.NewDecoder(resp.Body).Decode(&g); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("get %s: status %d err=%v", key, resp.StatusCode, err)
	}
	return g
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
