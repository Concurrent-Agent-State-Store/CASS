package node

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/wal"
)

// dropper counts how often the node asks whether to drop, and drops the
// first n replies it is asked about.
type dropper struct {
	mu    sync.Mutex
	n     int
	asked int
}

func (d *dropper) drop() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked++
	return d.asked <= d.n
}

func (d *dropper) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.asked
}

// For each strategy: the first reply is dropped, the write still lands, and
// a retry with the same requestId gets the original answer from the dedup
// table without writing again.
func TestDropResponseWriteLandsAndRetryGetsAnswer(t *testing.T) {
	for _, st := range []api.Strategy{api.Baseline, api.OCC, api.Locking} {
		t.Run(string(st), func(t *testing.T) {
			d := &dropper{n: 1}
			h := startWith(t, Config{Strategy: st, NodeID: "test-node", Epoch: 1, WAL: wal.NewInMemory(),
				LeaseTTL: time.Minute, LeaseMaxLifetime: time.Minute, DropResponse: d.drop})

			var path, body string
			switch st {
			case api.Baseline:
				b, _ := json.Marshal(api.PutRequest{Value: "1", RequestID: "r1"})
				path, body = "/kv/k/put", string(b)
			case api.OCC:
				path, body = "/kv/k/commit-occ", occBody(0, "1", "r1")
			case api.Locking:
				l := h.acquire("k", "")
				path, body = "/kv/k/commit-locked", lockedBody(l.LeaseID, l.FencingGeneration, "1", "r1")
			}

			// First send: the node writes, then closes the connection.
			var resp api.CommitResponse
			if code, err := h.send("POST", path, body, &resp); err == nil {
				t.Fatalf("first send got status %d and %+v, want the connection dropped", code, resp)
			}
			if g := h.get("k"); g.Value != "1" || g.Version != 1 {
				t.Fatalf("after the dropped reply: %+v, want 1 at version 1", g)
			}
			if !strings.Contains(h.log.String(), `"dropped":true`) {
				t.Errorf("no dropped request in the log: %s", h.log.String())
			}

			// Retry: same requestId, same answer, no second write.
			if code := h.call("POST", path, body, &resp); code != 200 || resp.Result != api.ResultCommitted || resp.Version != 1 {
				t.Fatalf("retry: status %d %+v, want committed at version 1", code, resp)
			}
			if g := h.get("k"); g.Value != "1" || g.Version != 1 {
				t.Fatalf("after the retry: %+v, want 1 at version 1", g)
			}
			if d.count() != 2 {
				t.Errorf("asked to drop %d times, want 2 (the commit and its retry)", d.count())
			}
		})
	}
}

// The retry can be dropped too. Each send asks again, so after two dropped
// replies the third send gets the answer, and the write still happened once.
func TestDropResponseRetryDroppedToo(t *testing.T) {
	d := &dropper{n: 2}
	h := startWith(t, Config{Strategy: api.OCC, NodeID: "test-node", Epoch: 1, WAL: wal.NewInMemory(), DropResponse: d.drop})
	body := occBody(0, "1", "r1")
	for i := 1; i <= 2; i++ {
		if code, err := h.send("POST", "/kv/k/commit-occ", body, nil); err == nil {
			t.Fatalf("send %d got status %d, want the connection dropped", i, code)
		}
	}
	var resp api.CommitResponse
	if code := h.call("POST", "/kv/k/commit-occ", body, &resp); code != 200 || resp.Result != api.ResultCommitted || resp.Version != 1 {
		t.Fatalf("third send: status %d %+v, want committed at version 1", code, resp)
	}
	if g := h.get("k"); g.Value != "1" || g.Version != 1 {
		t.Fatalf("after three sends: %+v, want 1 at version 1", g)
	}
	if d.count() != 3 {
		t.Errorf("asked to drop %d times, want 3", d.count())
	}
}

// A conflict is not in the dedup table, so a retry after its reply was lost
// is checked again. It is still a conflict: the version only grows, so it can
// never match the old expectedVersion again, and nothing is written.
func TestDropResponseOnConflictRetryConflictsAgain(t *testing.T) {
	d := &dropper{}
	h := startWith(t, Config{Strategy: api.OCC, NodeID: "test-node", Epoch: 1, WAL: wal.NewInMemory(), DropResponse: d.drop})
	var resp api.CommitResponse
	if code := h.call("POST", "/kv/k/commit-occ", occBody(0, "1", "r1"), &resp); code != 200 || resp.Result != api.ResultCommitted {
		t.Fatalf("first commit: status %d %+v", code, resp)
	}

	// r2 still expects version 0: a conflict, and its reply is lost. The
	// dropper counts every call, so drop just the next one.
	d.mu.Lock()
	d.n = d.asked + 1
	d.mu.Unlock()
	body := occBody(0, "1", "r2")
	if code, err := h.send("POST", "/kv/k/commit-occ", body, nil); err == nil {
		t.Fatalf("conflict reply got status %d, want the connection dropped", code)
	}
	if code := h.call("POST", "/kv/k/commit-occ", body, &resp); code != 200 || resp.Result != api.ResultConflict {
		t.Fatalf("retry of r2: status %d %+v, want conflict", code, resp)
	}
	if g := h.get("k"); g.Value != "1" || g.Version != 1 {
		t.Fatalf("after the retry: %+v, want 1 at version 1 (nothing written)", g)
	}
}

// Only 200 answers from commit endpoints can be dropped. Reads, health checks,
// lease calls and error answers always get their reply.
func TestDropResponseOnlyCommits(t *testing.T) {
	d := &dropper{n: 1 << 30} // would drop every reply it is asked about
	h := startWith(t, Config{Strategy: api.Locking, NodeID: "test-node", Epoch: 1, WAL: wal.NewInMemory(),
		LeaseTTL: time.Minute, LeaseMaxLifetime: time.Minute, DropResponse: d.drop})

	h.get("k")
	if code := h.call("GET", "/healthz", "", nil); code != 200 {
		t.Fatalf("healthz: status %d", code)
	}
	l := h.acquire("k", "")
	if l.Result != api.ResultAcquired {
		t.Fatalf("acquire: %+v", l)
	}
	if r := h.renew("k", l.LeaseID, ""); r != api.ResultRenewed {
		t.Fatalf("renew: %q", r)
	}
	// A bad body is a 400, which is not dropped.
	if code := h.call("POST", "/kv/k/commit-locked", `{"value":"1"}`, nil); code != 400 {
		t.Fatalf("bad commit: status %d, want 400", code)
	}
	if r := h.release("k", l.LeaseID); r != api.ResultReleased {
		t.Fatalf("release: %q", r)
	}
	if d.count() != 0 {
		t.Fatalf("asked to drop %d times for non-commit or non-200 replies, want 0", d.count())
	}

	// A rejected locked commit is still a 200 commit answer, so it can be
	// dropped: the client cannot tell a lost reply from a lost write.
	var resp api.CommitResponse
	if _, err := h.send("POST", "/kv/k/commit-locked", lockedBody(l.LeaseID, l.FencingGeneration, "1", "r2"), &resp); err == nil {
		t.Fatalf("rejected commit got a reply %+v, want it dropped", resp)
	}
	if d.count() != 1 {
		t.Fatalf("asked to drop %d times, want 1", d.count())
	}
}

// With DropResponse nil, nothing is dropped.
func TestDropResponseNilNeverDrops(t *testing.T) {
	h := startWith(t, Config{Strategy: api.OCC, NodeID: "test-node", Epoch: 1, WAL: wal.NewInMemory()})
	var resp api.CommitResponse
	if code := h.call("POST", "/kv/k/commit-occ", occBody(0, "1", "r1"), &resp); code != 200 || resp.Result != api.ResultCommitted {
		t.Fatalf("commit: status %d %+v", code, resp)
	}
	if strings.Contains(h.log.String(), `"dropped"`) {
		t.Fatalf("log mentions dropped: %s", h.log.String())
	}
}
