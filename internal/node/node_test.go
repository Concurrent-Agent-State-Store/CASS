package node

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
)

// syncBuffer lets the server log from handler goroutines while the test reads.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type harness struct {
	t      *testing.T
	url    string
	log    *syncBuffer
	client *http.Client
}

func start(t *testing.T, strategy api.Strategy) *harness {
	t.Helper()
	return startWith(t, Config{Strategy: strategy, NodeID: "test-node", Epoch: 1})
}

// startWith runs a node with cfg. It sets the logger so tests can read the logs.
func startWith(t *testing.T, cfg Config) *harness {
	t.Helper()
	logs := &syncBuffer{}
	cfg.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	srv := New(cfg)
	ts := httptest.NewServer(srv.Handler())
	// The default transport keeps 2 idle connections per host, so 100 concurrent
	// agents would churn through ephemeral ports; keep enough idle to reuse.
	tr := &http.Transport{MaxIdleConns: 256, MaxIdleConnsPerHost: 256}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		ts.Close()
	})
	client := &http.Client{
		Transport: tr,
		Timeout:   10 * time.Second,
		// Show redirects to the test instead of following them.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &harness{t: t, url: ts.URL, log: logs, client: client}
}

// send is safe to call from any goroutine: it returns errors instead of failing the test.
func (h *harness) send(method, path, body string, out any) (int, error) {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.url+path, rd)
	if err != nil {
		return 0, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("%s %s: decode: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

// call is for the test goroutine only.
func (h *harness) call(method, path, body string, out any) int {
	h.t.Helper()
	code, err := h.send(method, path, body, out)
	if err != nil {
		h.t.Fatal(err)
	}
	return code
}

func (h *harness) get(key string) api.GetResponse {
	h.t.Helper()
	var r api.GetResponse
	if code := h.call("GET", "/kv/"+key, "", &r); code != 200 {
		h.t.Fatalf("GET %s: status %d", key, code)
	}
	return r
}

func occBody(expected uint64, value, reqID string) string {
	b, _ := json.Marshal(api.CommitOCCRequest{ExpectedVersion: expected, Value: value, RequestID: reqID})
	return string(b)
}

func putBody(value, reqID string) string {
	b, _ := json.Marshal(api.PutRequest{Value: value, RequestID: reqID})
	return string(b)
}

func counter(r api.GetResponse) int {
	n, _ := strconv.Atoi(r.Value)
	return n
}

// maxAttempts bounds each agent's retries so a server that always answers
// conflict fails the test instead of hanging it.
const maxAttempts = 1000

// runIncrements starts n agents together; each reads, thinks 10 ms, and writes value+1.
func runIncrements(t *testing.T, h *harness, key string, n int, write func(id int, read api.GetResponse) (committed bool, err error)) {
	t.Helper()
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-gate
			for attempt := 1; ; attempt++ {
				if attempt > maxAttempts {
					t.Errorf("agent %d: no commit after %d attempts", id, maxAttempts)
					return
				}
				var r api.GetResponse
				code, err := h.send("GET", "/kv/"+key, "", &r)
				if err == nil && code != http.StatusOK {
					err = fmt.Errorf("agent %d: GET %s returned status %d", id, key, code)
				}
				if err != nil {
					t.Error(err)
					return
				}
				time.Sleep(10 * time.Millisecond)
				ok, err := write(id, r)
				if err != nil {
					t.Error(err)
					return
				}
				if ok {
					return
				}
			}
		}(i)
	}
	close(gate)
	wg.Wait()
}

func TestBaselineLosesUpdates(t *testing.T) {
	h := start(t, api.Baseline)
	for rep := 0; rep < 5; rep++ {
		key := fmt.Sprintf("counter%d", rep)
		runIncrements(t, h, key, 100, func(id int, r api.GetResponse) (bool, error) {
			var c api.CommitResponse
			_, err := h.send("POST", "/kv/"+key+"/put", putBody(strconv.Itoa(counter(r)+1), fmt.Sprintf("b%d-t%d-a1-c", rep, id)), &c)
			if err == nil && c.Result != api.ResultCommitted {
				err = fmt.Errorf("put: %+v", c)
			}
			return true, err
		})
		got := h.get(key)
		if counter(got) >= 100 {
			t.Fatalf("rep %d: final value %d, want < 100 (lost updates)", rep, counter(got))
		}
		if got.Version != 100 {
			t.Fatalf("rep %d: version %d, want 100 (every put commits)", rep, got.Version)
		}
		t.Logf("rep %d: final value %d after 100 committed puts", rep, counter(got))
	}
}

func TestOCCWithRetryLosesNothing(t *testing.T) {
	h := start(t, api.OCC)
	var mu sync.Mutex
	attempts := map[int]int{}
	runIncrements(t, h, "counter", 100, func(id int, r api.GetResponse) (bool, error) {
		mu.Lock()
		attempts[id]++
		a := attempts[id]
		mu.Unlock()
		var c api.CommitResponse
		if _, err := h.send("POST", "/kv/counter/commit-occ", occBody(r.Version, strconv.Itoa(counter(r)+1), fmt.Sprintf("o-t%d-a%d-c", id, a)), &c); err != nil {
			return false, err
		}
		switch c.Result {
		case api.ResultCommitted:
			return true, nil
		case api.ResultConflict:
			return false, nil
		}
		return false, fmt.Errorf("commit-occ: %+v", c)
	})
	if got := h.get("counter"); counter(got) != 100 || got.Version != 100 {
		t.Fatalf("got %+v, want value and version 100", got)
	}
	total := 0
	for _, a := range attempts {
		total += a
	}
	if total <= 100 {
		t.Fatalf("%d attempts for 100 commits: the conflict-and-retry path never ran", total)
	}
	t.Logf("%d attempts for 100 commits", total)
}

func TestOCCStaleVersionConflictsAndLeavesStateUnchanged(t *testing.T) {
	h := start(t, api.OCC)
	var first, stale api.CommitResponse
	h.call("POST", "/kv/k0/commit-occ", occBody(0, "1", "c-t1-a1-c"), &first)
	if first != (api.CommitResponse{Result: api.ResultCommitted, Version: 1}) {
		t.Fatalf("first commit: %+v, want committed at version 1", first)
	}
	h.call("POST", "/kv/k0/commit-occ", occBody(0, "2", "c-t2-a1-c"), &stale)
	if stale != (api.CommitResponse{Result: api.ResultConflict, Version: 1}) {
		t.Fatalf("stale commit: %+v, want conflict at current version 1", stale)
	}
	if g := h.get("k0"); g.Value != "1" || g.Version != 1 {
		t.Fatalf("state changed: %+v", g)
	}
}

func TestMissingKeyReadsEmptyAtVersionZero(t *testing.T) {
	h := start(t, api.OCC)
	if g := h.get("nope"); g.Value != "" || g.Version != 0 {
		t.Fatalf("got %+v", g)
	}
}

func TestInactiveStrategyAndLeaseEndpointsReturnRejected(t *testing.T) {
	occ := start(t, api.OCC)
	occ.call("POST", "/kv/k0/commit-occ", occBody(0, "1", "c-t1-a1-c"), nil)

	var c api.CommitResponse
	occ.call("POST", "/kv/k0/put", putBody("x", "c-t2-a1-c"), &c)
	if c.Result != api.ResultRejected || c.Version != 1 {
		t.Fatalf("put under occ: %+v, want rejected at version 1", c)
	}
	occ.call("POST", "/kv/k0/commit-locked", `{"leaseId":"l1","fencingGeneration":1,"value":"x","requestId":"c-t3-a1-c"}`, &c)
	if c.Result != api.ResultRejected || c.Version != 1 {
		t.Fatalf("commit-locked: %+v, want rejected at version 1", c)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/kv/k0/lease", ""},
		{"POST", "/kv/k0/lease", `{"ttlMs":500}`},
		{"POST", "/kv/k0/lease/l1/renew", ""},
		{"POST", "/kv/k0/lease/l1/renew", `{"ttlMs":500}`},
		{"DELETE", "/kv/k0/lease/l1", ""},
	} {
		var r api.ResultResponse
		if code := occ.call(tc.method, tc.path, tc.body, &r); code != 200 || r.Result != api.ResultRejected {
			t.Fatalf("%s %s: status %d %+v, want 200 rejected", tc.method, tc.path, code, r)
		}
	}
	if g := occ.get("k0"); g.Value != "1" || g.Version != 1 {
		t.Fatalf("a rejected call changed state: %+v", g)
	}

	base := start(t, api.Baseline)
	base.call("POST", "/kv/k0/put", putBody("1", "c-t1-a1-c"), nil)
	base.call("POST", "/kv/k0/commit-occ", occBody(1, "2", "c-t2-a1-c"), &c)
	if c.Result != api.ResultRejected || c.Version != 1 {
		t.Fatalf("commit-occ under baseline: %+v, want rejected at version 1", c)
	}
	if g := base.get("k0"); g.Value != "1" || g.Version != 1 {
		t.Fatalf("commit-occ under baseline changed state: %+v", g)
	}
}

func TestBadRequests(t *testing.T) {
	h := start(t, api.OCC)
	cases := []struct{ name, method, path, body string }{
		{"bad char in key", "GET", "/kv/bad!key", ""},
		{"encoded slash in key", "GET", "/kv/a%2Fb", ""},
		{"key too long", "GET", "/kv/" + strings.Repeat("a", 129), ""},
		{"empty body", "POST", "/kv/k0/commit-occ", ""},
		{"missing expectedVersion", "POST", "/kv/k0/commit-occ", `{"value":"1","requestId":"r"}`},
		{"empty requestId", "POST", "/kv/k0/commit-occ", `{"expectedVersion":0,"value":"1","requestId":""}`},
		{"unknown field", "POST", "/kv/k0/commit-occ", `{"expectedVersion":0,"value":"1","requestId":"r","x":1}`},
		{"trailing data", "POST", "/kv/k0/commit-occ", `{"expectedVersion":0,"value":"1","requestId":"r"} x`},
		{"put missing value", "POST", "/kv/k0/put", `{"requestId":"r"}`},
		{"commit-locked missing gen", "POST", "/kv/k0/commit-locked", `{"leaseId":"l","value":"1","requestId":"r"}`},
		{"put empty requestId", "POST", "/kv/k0/put", `{"value":"1","requestId":""}`},
		{"commit-locked empty requestId", "POST", "/kv/k0/commit-locked", `{"leaseId":"l","fencingGeneration":1,"value":"1","requestId":""}`},
		{"bad key on commit-occ", "POST", "/kv/bad!key/commit-occ", `{"expectedVersion":0,"value":"1","requestId":"r"}`},
		{"bad key on put", "POST", "/kv/bad!key/put", `{"value":"1","requestId":"r"}`},
		{"bad key on lease", "POST", "/kv/bad!key/lease", ""},
		{"key too long on commit-occ", "POST", "/kv/" + strings.Repeat("a", 129) + "/commit-occ", `{"expectedVersion":0,"value":"1","requestId":"r"}`},
		{"double slash before key", "POST", "/kv//k0/commit-occ", `{"expectedVersion":0,"value":"1","requestId":"r"}`},
		{"dot segment", "GET", "/kv/./k0", ""},
		{"trailing slash", "GET", "/kv/k0/", ""},
		{"lease garbage body", "POST", "/kv/k0/lease", "garbage"},
		{"lease negative ttlMs", "POST", "/kv/k0/lease", `{"ttlMs":-1}`},
		{"renew negative ttlMs", "POST", "/kv/k0/lease/l1/renew", `{"ttlMs":-1}`},
		{"lease unknown field", "POST", "/kv/k0/lease", `{"ttl":5}`},
		{"invalid UTF-8 value", "POST", "/kv/k0/commit-occ", "{\"expectedVersion\":0,\"value\":\"\xff\",\"requestId\":\"r\"}"},
		{"lone surrogate value", "POST", "/kv/k0/commit-occ", `{"expectedVersion":0,"value":"\ud800","requestId":"r"}`},
	}
	for _, c := range cases {
		var e api.ErrorResponse
		if code := h.call(c.method, c.path, c.body, &e); code != 400 || e.Error == "" {
			t.Errorf("%s: status %d body %+v, want 400 with error", c.name, code, e)
		}
	}
	if g := h.get("k0"); g.Version != 0 {
		t.Fatalf("a bad request wrote to k0: %+v", g)
	}
}

func TestHealthz(t *testing.T) {
	h := start(t, api.Baseline)
	var r api.HealthResponse
	if code := h.call("GET", "/healthz", "", &r); code != 200 {
		t.Fatalf("status %d", code)
	}
	if r != (api.HealthResponse{NodeID: "test-node", Strategy: api.Baseline, Epoch: 1}) {
		t.Fatalf("got %+v", r)
	}
}

func TestMetricsExposeFrozenNames(t *testing.T) {
	h := start(t, api.OCC)
	h.call("POST", "/kv/k0/commit-occ", occBody(0, "1", "c-t1-a1-c"), nil)
	h.call("POST", "/kv/k0/commit-occ", occBody(0, "2", "c-t2-a1-c"), nil)
	h.call("POST", "/kv/k0/commit-occ", `{"value":"3"}`, nil) // 400
	h.get("k0")
	resp, err := h.client.Get(h.url + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	text := string(b)
	for _, want := range []string{
		`cass_requests_total{op="commit_occ",result="committed",strategy="occ"} 1`,
		`cass_requests_total{op="commit_occ",result="conflict",strategy="occ"} 1`,
		`cass_requests_total{op="get",result="ok",strategy="occ"} 1`,
		`cass_request_duration_seconds_bucket{op="commit_occ",strategy="occ"`,
		`cass_commits_total{result="committed",strategy="occ"} 1`,
		`cass_commits_total{result="conflict",strategy="occ"} 1`,
		`cass_leases_total{result="acquired"} 0`,
		`cass_wal_fsync_duration_seconds_count 0`,
		`cass_requests_total{op="commit_occ",result="bad_request",strategy="occ"} 1`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	if strings.Contains(text, `cass_commits_total{result="bad_request"`) {
		t.Error("a 400 was counted in cass_commits_total")
	}
}

func TestOneJSONLogLinePerRequest(t *testing.T) {
	h := start(t, api.OCC)
	h.call("POST", "/kv/k0/commit-occ", occBody(0, "1", "c-t1-a1-c"), nil)
	h.call("GET", "/kv/bad!key", "", nil)

	var lines []map[string]any
	sc := bufio.NewScanner(strings.NewReader(h.log.String()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", sc.Text())
		}
		lines = append(lines, m)
	}
	if len(lines) != 2 {
		t.Fatalf("got %d log lines, want 2:\n%s", len(lines), h.log.String())
	}
	commit := lines[0]
	for field, want := range map[string]any{
		"op": "commit_occ", "key": "k0", "result": "committed", "requestId": "c-t1-a1-c", "version": float64(1),
	} {
		if commit[field] != want {
			t.Errorf("commit log %s = %v, want %v", field, commit[field], want)
		}
	}
	if _, ok := commit["latencyMs"].(float64); !ok {
		t.Errorf("commit log has no numeric latencyMs: %v", commit)
	}
	if bad := lines[1]; bad["result"] != "bad_request" || bad["status"] != float64(400) {
		t.Errorf("bad key log: %v", bad)
	}
}

func TestUnmatchedRequestsAreLogged(t *testing.T) {
	h := start(t, api.OCC)
	if code := h.call("GET", "/nope", "", nil); code != 404 {
		t.Fatalf("unknown path: status %d, want 404", code)
	}
	if code := h.call("PUT", "/kv/k0", "", nil); code != 405 {
		t.Fatalf("wrong method: status %d, want 405", code)
	}
	logs := h.log.String()
	for _, want := range []string{
		`"op":"unmatched","method":"GET","path":"/nope","status":404`,
		`"op":"unmatched","method":"PUT","path":"/kv/k0","status":405`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs missing %s:\n%s", want, logs)
		}
	}
}

// http.ServeMux would answer /kv//a/commit-occ with a redirect to
// /kv/a/commit-occ, and a client that follows it commits to a key it never named.
func TestNonCanonicalPathIs400AndLogged(t *testing.T) {
	h := start(t, api.OCC)
	var e api.ErrorResponse
	if code := h.call("POST", "/kv//a/commit-occ", occBody(0, "x", "c-t1-a1-c"), &e); code != 400 || e.Error == "" {
		t.Fatalf("status %d body %+v, want 400 with error", code, e)
	}
	if g := h.get("a"); g.Version != 0 {
		t.Fatalf("key a was written: %+v", g)
	}
	want := `"op":"unmatched","method":"POST","path":"/kv//a/commit-occ","status":400`
	if logs := h.log.String(); !strings.Contains(logs, want) {
		t.Fatalf("logs missing %s:\n%s", want, logs)
	}
}

// Owns a key the ring assigns to this node; the test can send to it directly.
func mapWith(ids ...string) *shard.Map {
	m := &shard.Map{VNodes: 128}
	for i, id := range ids {
		m.Nodes = append(m.Nodes, shard.Node{ID: id, Addr: fmt.Sprintf("host-%d:8080", i+1)})
	}
	return m
}

func startSharded(t *testing.T, nodeID string, m *shard.Map) *harness {
	t.Helper()
	logs := &syncBuffer{}
	srv := New(Config{
		Strategy: api.OCC, NodeID: nodeID, Epoch: 1,
		Logger: slog.New(slog.NewJSONHandler(logs, nil)),
		Shards: m,
	})
	ts := httptest.NewServer(srv.Handler())
	tr := &http.Transport{MaxIdleConns: 32, MaxIdleConnsPerHost: 32}
	t.Cleanup(func() { tr.CloseIdleConnections(); ts.Close() })
	return &harness{t: t, url: ts.URL, log: logs, client: &http.Client{
		Transport: tr, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// A key the node doesn't own gets 421 with both headers, misrouted in metrics,
// and the store is untouched.
func TestWrongOwnerReturns421WithHeaders(t *testing.T) {
	m := mapWith("node-1", "node-2", "node-3")
	ring := shard.NewRing(m)
	// Find a key owned by node-2 so sending it to node-1 is a sure miss.
	var key string
	for i := 0; ; i++ {
		k := fmt.Sprintf("probe-%d", i)
		if ring.Owner(k) == "node-2" {
			key = k
			break
		}
	}
	h := startSharded(t, "node-1", m)
	req, _ := http.NewRequest("POST", h.url+"/kv/"+key+"/commit-occ",
		strings.NewReader(occBody(0, "1", "r1")))
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("status %d (body %s), want 421", resp.StatusCode, b)
	}
	if got := resp.Header.Get("X-Owner-Id"); got != "node-2" {
		t.Errorf("X-Owner-Id %q, want node-2", got)
	}
	if got := resp.Header.Get("X-Owner"); got != "host-2:8080" {
		t.Errorf("X-Owner %q, want host-2:8080", got)
	}
	// Owned key still works.
	for i := 0; ; i++ {
		k := fmt.Sprintf("own-%d", i)
		if ring.Owner(k) == "node-1" {
			if g := h.get(k); g.Version != 0 {
				t.Fatalf("own key read %+v", g)
			}
			break
		}
	}
	if !strings.Contains(h.log.String(), `"result":"misrouted"`) {
		t.Errorf("no misrouted log line:\n%s", h.log.String())
	}
}

// With no shard map the node owns every key, the old behaviour.
func TestNoShardMapOwnsEveryKey(t *testing.T) {
	h := start(t, api.OCC) // start() passes no Shards
	h.call("POST", "/kv/anything/commit-occ", occBody(0, "1", "r"), nil)
	if g := h.get("anything"); g.Version != 1 {
		t.Fatalf("got %+v", g)
	}
}
