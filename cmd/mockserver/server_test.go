package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type harness struct {
	t     *testing.T
	url   string
	clock *fakeClock
}

func start(t *testing.T, strategy api.Strategy) *harness {
	t.Helper()
	clock := newFakeClock()
	srv := NewServer(Config{
		Strategy:         strategy,
		NodeID:           "test-node",
		LeaseTTL:         500 * time.Millisecond,
		LeaseMaxLifetime: 3 * time.Second,
		Clock:            clock,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &harness{t: t, url: ts.URL, clock: clock}
}

// call sends a request and decodes a JSON response into out (if non-nil).
func (h *harness) call(method, path string, body any, out any) int {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.url+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			h.t.Fatalf("%s %s: decode: %v", method, path, err)
		}
	}
	return resp.StatusCode
}

func (h *harness) get(key string) api.GetResponse {
	h.t.Helper()
	var r api.GetResponse
	if code := h.call("GET", "/kv/"+key, nil, &r); code != 200 {
		h.t.Fatalf("GET %s: status %d", key, code)
	}
	return r
}

func (h *harness) commitOCC(key string, expected uint64, value, reqID string) api.CommitResponse {
	h.t.Helper()
	var r api.CommitResponse
	code := h.call("POST", "/kv/"+key+"/commit-occ",
		api.CommitOCCRequest{ExpectedVersion: expected, Value: value, RequestID: reqID}, &r)
	if code != 200 {
		h.t.Fatalf("commit-occ: status %d", code)
	}
	return r
}

func (h *harness) acquire(key string, ttlMs int64) api.LeaseResponse {
	h.t.Helper()
	var r api.LeaseResponse
	if code := h.call("POST", "/kv/"+key+"/lease", api.LeaseRequest{TTLMs: ttlMs}, &r); code != 200 {
		h.t.Fatalf("acquire: status %d", code)
	}
	return r
}

func (h *harness) renew(key, leaseID string) string {
	h.t.Helper()
	var r api.ResultResponse
	if code := h.call("POST", "/kv/"+key+"/lease/"+leaseID+"/renew", nil, &r); code != 200 {
		h.t.Fatalf("renew: status %d", code)
	}
	return r.Result
}

func (h *harness) release(key, leaseID string) string {
	h.t.Helper()
	var r api.ResultResponse
	if code := h.call("DELETE", "/kv/"+key+"/lease/"+leaseID, nil, &r); code != 200 {
		h.t.Fatalf("release: status %d", code)
	}
	return r.Result
}

func (h *harness) commitLocked(key, leaseID string, gen uint64, value, reqID string) api.CommitResponse {
	h.t.Helper()
	var r api.CommitResponse
	code := h.call("POST", "/kv/"+key+"/commit-locked",
		api.CommitLockedRequest{LeaseID: leaseID, FencingGeneration: gen, Value: value, RequestID: reqID}, &r)
	if code != 200 {
		h.t.Fatalf("commit-locked: status %d", code)
	}
	return r
}

func TestConcurrentOCCCommitsExactlyOneWins(t *testing.T) {
	h := start(t, api.OCC)
	for i := 0; i < 50; i++ {
		key := fmt.Sprintf("k%d", i)
		var wg sync.WaitGroup
		gate := make(chan struct{})
		results := make([]string, 2)
		for j := 0; j < 2; j++ {
			wg.Add(1)
			body, _ := json.Marshal(api.CommitOCCRequest{
				ExpectedVersion: 0, Value: fmt.Sprint(j), RequestID: fmt.Sprintf("c-t%d-a1-c-%d", i, j),
			})
			go func(j int) { // t.Fatal is not allowed off the test goroutine, so report with t.Error
				defer wg.Done()
				<-gate
				resp, err := http.Post(h.url+"/kv/"+key+"/commit-occ", "application/json", bytes.NewReader(body))
				if err != nil {
					t.Error(err)
					return
				}
				defer resp.Body.Close()
				var r api.CommitResponse
				if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
					t.Error(err)
					return
				}
				results[j] = r.Result
			}(j)
		}
		close(gate)
		wg.Wait()
		committed, conflict := 0, 0
		for _, r := range results {
			switch r {
			case api.ResultCommitted:
				committed++
			case api.ResultConflict:
				conflict++
			}
		}
		if committed != 1 || conflict != 1 {
			t.Fatalf("key %s: results %v, want one committed and one conflict", key, results)
		}
		if v := h.get(key).Version; v != 1 {
			t.Fatalf("key %s: version %d, want 1", key, v)
		}
	}
}

func TestOCCStaleVersionConflictsAndLeavesStateUnchanged(t *testing.T) {
	h := start(t, api.OCC)
	h.commitOCC("k0", 0, "1", "c-t1-a1-c")
	r := h.commitOCC("k0", 0, "2", "c-t2-a1-c")
	if r.Result != api.ResultConflict || r.Version != 1 {
		t.Fatalf("got %+v, want conflict at current version 1", r)
	}
	if g := h.get("k0"); g.Value != "1" || g.Version != 1 {
		t.Fatalf("state changed: %+v", g)
	}
}

func TestExpectedVersionZeroOnExistingKeyConflicts(t *testing.T) {
	h := start(t, api.OCC)
	h.commitOCC("k0", 0, "1", "c-t1-a1-c")
	if r := h.commitOCC("k0", 0, "x", "c-t2-a1-c"); r.Result != api.ResultConflict {
		t.Fatalf("got %+v, want conflict", r)
	}
}

func TestMissingKeyReadsEmptyAtVersionZero(t *testing.T) {
	h := start(t, api.Baseline)
	if g := h.get("nope"); g.Value != "" || g.Version != 0 {
		t.Fatalf("got %+v", g)
	}
}

func TestLeaseExpiresAfterTTLWithoutRenewal(t *testing.T) {
	h := start(t, api.Locking)
	a := h.acquire("k0", 0)
	if a.Result != api.ResultAcquired {
		t.Fatalf("acquire: %+v", a)
	}
	h.clock.Advance(499 * time.Millisecond)
	if r := h.acquire("k0", 0); r.Result != api.ResultHeld {
		t.Fatalf("before TTL: %+v, want held", r)
	}
	h.clock.Advance(1 * time.Millisecond)
	if r := h.renew("k0", a.LeaseID); r != api.ResultExpired {
		t.Fatalf("renew after TTL: %s, want expired", r)
	}
	if r := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c"); r.Result != api.ResultRejected {
		t.Fatalf("commit with expired lease: %+v, want rejected", r)
	}
	b := h.acquire("k0", 0)
	if b.Result != api.ResultAcquired || b.FencingGeneration <= a.FencingGeneration {
		t.Fatalf("reacquire: %+v, want acquired with generation above %d", b, a.FencingGeneration)
	}
}

func TestRenewalCannotPassMaxLifetime(t *testing.T) {
	h := start(t, api.Locking)
	a := h.acquire("k0", 0)
	for elapsed := 250 * time.Millisecond; elapsed < 3*time.Second; elapsed += 250 * time.Millisecond {
		h.clock.Advance(250 * time.Millisecond)
		if r := h.renew("k0", a.LeaseID); r != api.ResultRenewed {
			t.Fatalf("renew at %s: %s, want renewed", elapsed, r)
		}
	}
	h.clock.Advance(250 * time.Millisecond) // now exactly at the 3s max lifetime
	if r := h.renew("k0", a.LeaseID); r != api.ResultExpired {
		t.Fatalf("renew at max lifetime: %s, want expired", r)
	}
	if r := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c"); r.Result != api.ResultRejected {
		t.Fatalf("commit after max lifetime: %+v, want rejected", r)
	}
	if r := h.acquire("k0", 0); r.Result != api.ResultAcquired {
		t.Fatalf("key not free after max lifetime: %+v", r)
	}
}

func TestRenewalNeverExtendsPastMaxLifetime(t *testing.T) {
	h := start(t, api.Locking)
	a := h.acquire("k0", 0)
	h.clock.Advance(2800 * time.Millisecond)
	for i := 0; i < 5; i++ { // keep renewing; expiry is capped at 3s
		h.renew("k0", a.LeaseID)
	}
	h.clock.Advance(200 * time.Millisecond)
	if r := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c"); r.Result != api.ResultRejected {
		t.Fatalf("commit at 3s: %+v, want rejected", r)
	}
}

func TestTTLIsCappedAtServerDefault(t *testing.T) {
	h := start(t, api.Locking)
	a := h.acquire("k0", 60_000)
	h.clock.Advance(500 * time.Millisecond)
	if r := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c"); r.Result != api.ResultRejected {
		t.Fatalf("ttlMs was not capped: %+v", r)
	}
	var e api.ErrorResponse
	if code := h.call("POST", "/kv/k1/lease", map[string]int{"ttlMs": -1}, &e); code != 400 {
		t.Fatalf("negative ttlMs: status %d, want 400", code)
	}
}

func TestHugeTTLIsCappedWithoutOverflow(t *testing.T) {
	// converted to a Duration in ns, these wrap around to 1ms and to -1ms
	for _, ttlMs := range []int64{288230376151711745, math.MaxInt64} {
		h := start(t, api.Locking)
		if a := h.acquire("k0", ttlMs); a.Result != api.ResultAcquired {
			t.Fatalf("ttlMs %d: acquire %+v", ttlMs, a)
		}
		h.clock.Advance(499 * time.Millisecond)
		if r := h.acquire("k0", 0); r.Result != api.ResultHeld {
			t.Fatalf("ttlMs %d: at 499ms %+v, want held", ttlMs, r)
		}
		h.clock.Advance(1 * time.Millisecond)
		if r := h.acquire("k0", 0); r.Result != api.ResultAcquired {
			t.Fatalf("ttlMs %d: at 500ms %+v, want acquired", ttlMs, r)
		}
	}
}

func TestLockedCommitHappyPathAndFencing(t *testing.T) {
	h := start(t, api.Locking)
	a := h.acquire("k0", 0)
	if r := h.acquire("k0", 0); r.Result != api.ResultHeld {
		t.Fatalf("second acquire: %+v, want held", r)
	}
	if r := h.commitLocked("k0", a.LeaseID, a.FencingGeneration+1, "1", "c-t1-a1-c"); r.Result != api.ResultRejected {
		t.Fatalf("wrong generation: %+v, want rejected", r)
	}
	if r := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a2-c"); r.Result != api.ResultCommitted || r.Version != 1 {
		t.Fatalf("valid commit: %+v", r)
	}
	if r := h.release("k0", "lbogus"); r != api.ResultExpired {
		t.Fatalf("release with wrong id: %s, want expired", r)
	}
	if r := h.release("k0", a.LeaseID); r != api.ResultReleased {
		t.Fatalf("release: %s, want released", r)
	}
	if r := h.release("k0", a.LeaseID); r != api.ResultExpired {
		t.Fatalf("double release: %s, want expired", r)
	}
	b := h.acquire("k0", 0)
	if b.Result != api.ResultAcquired || b.FencingGeneration <= a.FencingGeneration {
		t.Fatalf("acquire after release: %+v", b)
	}
	if b.FencingGeneration>>32 != uint64(mockEpoch) {
		t.Fatalf("generation %d does not carry epoch %d in its high 32 bits", b.FencingGeneration, mockEpoch)
	}
}

func TestRepeatedRequestIDReturnsOriginalResultOCC(t *testing.T) {
	h := start(t, api.OCC)
	first := h.commitOCC("k0", 0, "1", "c-t1-a1-c")
	h.commitOCC("k0", 1, "2", "c-t2-a1-c") // another writer moves the key on
	again := h.commitOCC("k0", 0, "1", "c-t1-a1-c")
	if again != first || again.Result != api.ResultCommitted || again.Version != 1 {
		t.Fatalf("retry: %+v, want original %+v", again, first)
	}
	if g := h.get("k0"); g.Version != 2 || g.Value != "2" {
		t.Fatalf("retry changed state: %+v", g)
	}
}

func TestRepeatedRequestIDReturnsOriginalResultBaseline(t *testing.T) {
	h := start(t, api.Baseline)
	var first, again api.CommitResponse
	h.call("POST", "/kv/k0/put", api.PutRequest{Value: "a", RequestID: "c-t1-a1-c"}, &first)
	h.call("POST", "/kv/k0/put", api.PutRequest{Value: "a", RequestID: "c-t1-a1-c"}, &again)
	if again != first || h.get("k0").Version != 1 {
		t.Fatalf("baseline retry applied twice: first %+v again %+v", first, again)
	}
}

func TestRepeatedRequestIDAfterLeaseExpiryStillCommitted(t *testing.T) {
	h := start(t, api.Locking)
	a := h.acquire("k0", 0)
	first := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c")
	h.clock.Advance(time.Second)
	again := h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c")
	if again != first || again.Result != api.ResultCommitted {
		t.Fatalf("retry after expiry: %+v, want original %+v", again, first)
	}
}

func TestRequestIDReuseWithDifferentRequestIs400(t *testing.T) {
	h := start(t, api.OCC)
	h.commitOCC("k0", 0, "1", "c-t1-a1-c")
	var e api.ErrorResponse
	code := h.call("POST", "/kv/k0/commit-occ", api.CommitOCCRequest{ExpectedVersion: 0, Value: "9", RequestID: "c-t1-a1-c"}, &e)
	if code != 400 || e.Error == "" {
		t.Fatalf("status %d body %+v, want 400 with error", code, e)
	}
}

func TestBadRequests(t *testing.T) {
	h := start(t, api.OCC)
	cases := []struct {
		name, method, path string
		body               any
	}{
		{"bad char in key", "GET", "/kv/bad!key", nil},
		{"key too long", "GET", "/kv/" + strings.Repeat("a", 129), nil},
		{"missing requestId", "POST", "/kv/k0/commit-occ", api.CommitOCCRequest{Value: "1"}},
		{"unknown field", "POST", "/kv/k0/commit-occ", map[string]any{"expectedVersion": 0, "value": "1", "requestId": "r", "bogus": 1}},
		{"empty body", "POST", "/kv/k0/commit-occ", nil},
		{"missing expectedVersion", "POST", "/kv/k0/commit-occ", map[string]any{"value": "1", "requestId": "r"}},
		{"missing value", "POST", "/kv/k0/commit-occ", map[string]any{"expectedVersion": 0, "requestId": "r"}},
		{"null requestId", "POST", "/kv/k0/commit-occ", map[string]any{"expectedVersion": 0, "value": "1", "requestId": nil}},
	}
	for _, c := range cases {
		var e api.ErrorResponse
		if code := h.call(c.method, c.path, c.body, &e); code != 400 || e.Error == "" {
			t.Errorf("%s: status %d body %+v, want 400 with error", c.name, code, e)
		}
	}
	if g := h.get("k0"); g.Version != 0 {
		t.Errorf("a rejected request wrote to k0: %+v", g)
	}
	if !api.ValidKey("a.b:c_d-1") || api.ValidKey("..") || api.ValidKey("") {
		t.Error("ValidKey rules wrong")
	}
}

// rawPost sends a body exactly as given, for malformed-JSON cases.
func (h *harness) rawPost(path, body string) int {
	h.t.Helper()
	resp, err := http.Post(h.url+path, "application/json", strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestStrictBodiesOnOtherEndpoints(t *testing.T) {
	base := start(t, api.Baseline)
	if code := base.rawPost("/kv/k0/put", `{"requestId":"c-t1-a1-c"}`); code != 400 {
		t.Errorf("put without value: status %d, want 400", code)
	}

	lock := start(t, api.Locking)
	cases := map[string]struct{ path, body string }{
		"commit-locked without fencingGeneration": {"/kv/k0/commit-locked", `{"leaseId":"l1","value":"1","requestId":"c-t1-a1-c"}`},
		"commit-locked without leaseId":           {"/kv/k0/commit-locked", `{"fencingGeneration":1,"value":"1","requestId":"c-t1-a1-c"}`},
		"lease with trailing data":                {"/kv/k0/lease", `{"ttlMs":100} garbage`},
		"lease with two objects":                  {"/kv/k0/lease", `{"ttlMs":100}{}`},
		"commit with trailing data":               {"/kv/k0/commit-locked", `{"leaseId":"l1","fencingGeneration":1,"value":"1","requestId":"r"} x`},
	}
	for name, c := range cases {
		if code := lock.rawPost(c.path, c.body); code != 400 {
			t.Errorf("%s: status %d, want 400", name, code)
		}
	}
	if code := lock.rawPost("/kv/k0/lease", ""); code != 200 {
		t.Errorf("lease with empty body: status %d, want 200", code)
	}
}

// encoding/json matches names without regard to case, so "VALUE" must be
// checked by the server or it would overwrite "value".
func TestCommitFieldNamesMatchExactly(t *testing.T) {
	base := start(t, api.Baseline)
	occ := start(t, api.OCC)
	lock := start(t, api.Locking)
	a := lock.acquire("k0", 0)
	// each case has its own requestId, so a wrongly accepted case cannot
	// make a later case fail as a reused requestId instead
	locked := fmt.Sprintf(`{"leaseId":%q,"fencingGeneration":%d,"value":"1","requestId":`, a.LeaseID, a.FencingGeneration)
	cases := []struct {
		name       string
		h          *harness
		path, body string
	}{
		{"put with VALUE", base, "/kv/k0/put", `{"value":"1","requestId":"r1","VALUE":"999"}`},
		{"put with RequestId", base, "/kv/k0/put", `{"value":"1","requestId":"r2","RequestId":"r9"}`},
		{"commit-occ with VALUE", occ, "/kv/k0/commit-occ", `{"expectedVersion":0,"value":"1","requestId":"r3","VALUE":"999"}`},
		{"commit-occ with ExpectedVersion", occ, "/kv/k0/commit-occ", `{"expectedVersion":0,"value":"1","requestId":"r4","ExpectedVersion":5}`},
		{"commit-locked with VALUE", lock, "/kv/k0/commit-locked", locked + `"r5","VALUE":"999"}`},
		{"commit-locked with LeaseID", lock, "/kv/k0/commit-locked", locked + `"r6","LeaseID":"x"}`},
		{"null put body", base, "/kv/k0/put", `null`},
		{"null commit-occ body", occ, "/kv/k0/commit-occ", `null`},
		{"null commit-locked body", lock, "/kv/k0/commit-locked", `null`},
	}
	for _, c := range cases {
		if code := c.h.rawPost(c.path, c.body); code != 400 {
			t.Errorf("%s: status %d, want 400", c.name, code)
		}
		if g := c.h.get("k0"); g.Version != 0 {
			t.Errorf("%s: a rejected request wrote to k0: %+v", c.name, g)
		}
	}
}

func TestLeaseFieldNamesMatchExactly(t *testing.T) {
	h := start(t, api.Locking)
	bad := []string{`{"TTLMS":100}`, `{"ttlms":100}`, `null`}
	for _, body := range bad {
		if code := h.rawPost("/kv/k0/lease", body); code != 400 {
			t.Errorf("acquire with %s: status %d, want 400", body, code)
		}
	}
	// the bad calls must not have taken the lease
	a := h.acquire("k0", 0)
	if a.Result != api.ResultAcquired {
		t.Fatalf("acquire after bad bodies: %+v, want acquired", a)
	}
	h.clock.Advance(400 * time.Millisecond)
	for _, body := range bad {
		if code := h.rawPost("/kv/k0/lease/"+a.LeaseID+"/renew", body); code != 400 {
			t.Errorf("renew with %s: status %d, want 400", body, code)
		}
	}
	// the bad renews must not have extended the lease past 500ms
	h.clock.Advance(100 * time.Millisecond)
	if r := h.renew("k0", a.LeaseID); r != api.ResultExpired {
		t.Fatalf("renew at 500ms: %s, want expired", r)
	}
}

func TestInactiveStrategyEndpointsReturnRejected(t *testing.T) {
	occ := start(t, api.OCC)
	var c api.CommitResponse
	occ.call("POST", "/kv/k0/put", api.PutRequest{Value: "1", RequestID: "c-t1-a1-c"}, &c)
	if c.Result != api.ResultRejected {
		t.Fatalf("put under occ: %+v", c)
	}
	if r := occ.acquire("k0", 0); r.Result != api.ResultRejected {
		t.Fatalf("lease under occ: %+v", r)
	}
	if r := occ.commitLocked("k0", "l1", 1, "1", "c-t2-a1-c"); r.Result != api.ResultRejected {
		t.Fatalf("commit-locked under occ: %+v", r)
	}

	base := start(t, api.Baseline)
	if r := base.commitOCC("k0", 0, "1", "c-t1-a1-c"); r.Result != api.ResultRejected {
		t.Fatalf("commit-occ under baseline: %+v", r)
	}
	if r := base.renew("k0", "l1"); r != api.ResultRejected {
		t.Fatalf("renew under baseline: %s", r)
	}

	lock := start(t, api.Locking)
	if r := lock.commitOCC("k0", 0, "1", "c-t1-a1-c"); r.Result != api.ResultRejected {
		t.Fatalf("commit-occ under locking: %+v", r)
	}
}

func TestHealthz(t *testing.T) {
	h := start(t, api.Locking)
	var r api.HealthResponse
	if code := h.call("GET", "/healthz", nil, &r); code != 200 {
		t.Fatalf("status %d", code)
	}
	if r != (api.HealthResponse{NodeID: "test-node", Strategy: api.Locking, Epoch: mockEpoch}) {
		t.Fatalf("got %+v", r)
	}
}

func TestMetricsExposeFrozenNames(t *testing.T) {
	h := start(t, api.Locking)
	a := h.acquire("k0", 0)
	h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c")
	h.commitLocked("k0", a.LeaseID, a.FencingGeneration, "1", "c-t1-a1-c") // dedup replay
	h.get("k0")
	resp, err := http.Get(h.url + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	text := string(b)
	for _, want := range []string{
		`cass_requests_total{op="commit_locked",result="committed",strategy="locking"} 2`,
		`cass_request_duration_seconds_bucket{op="get",strategy="locking"`,
		`cass_commits_total{result="committed",strategy="locking"} 1`,
		`cass_leases_total{result="acquired"} 1`,
		`cass_wal_fsync_duration_seconds_count 0`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}

func TestNonCanonicalPathIs400NotRedirect(t *testing.T) {
	h := start(t, api.OCC)
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/kv//a/commit-occ", `{"expectedVersion":0,"value":"x","requestId":"c-t1-a1-c"}`},
		{"POST", "/kv/./a/commit-occ", `{"expectedVersion":0,"value":"x","requestId":"c-t2-a1-c"}`},
		{"GET", "/kv/a/", ""},
		{"GET", "//healthz", ""},
	} {
		req, err := http.NewRequest(tc.method, h.url+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := noFollow.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s %s: status %d, want 400", tc.method, tc.path, resp.StatusCode)
		}
	}
	if g := h.get("a"); g.Version != 0 {
		t.Fatalf("key a was written through a non-canonical path: %+v", g)
	}
}

func TestRejectedLeaseCallsAreNotCountedInLeasesTotal(t *testing.T) {
	h := start(t, api.OCC)
	h.acquire("k0", 0)
	h.renew("k0", "l1")
	h.release("k0", "l1")
	resp, err := http.Get(h.url + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(b), `cass_leases_total{result="rejected"}`) {
		t.Fatal(`cass_leases_total has a "rejected" series, which docs/api.md §4 does not allow`)
	}
}

// A malformed lease body is a 400 under every strategy, as with commit bodies.
func TestLeaseBodyValidatedBeforeStrategyGate(t *testing.T) {
	for _, st := range []api.Strategy{api.OCC, api.Locking} {
		h := start(t, st)
		for _, tc := range []struct{ path, body string }{
			{"/kv/k0/lease", "garbage"},
			{"/kv/k0/lease", `{"ttlMs":-1}`},
			{"/kv/k0/lease/l1/renew", `{"ttlMs":-1}`},
		} {
			if code := h.rawPost(tc.path, tc.body); code != 400 {
				t.Errorf("%s: POST %s %s: status %d, want 400", st, tc.path, tc.body, code)
			}
		}
	}
}
