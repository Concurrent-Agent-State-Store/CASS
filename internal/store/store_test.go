package store

import (
	"fmt"
	"hash/fnv"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/wal"
)

func TestMissingKeyIsEmptyAtVersionZero(t *testing.T) {
	if e := New().Get("k0"); e != (Entry{}) {
		t.Fatalf("got %+v", e)
	}
}

func TestAlwaysBumpsVersionByOne(t *testing.T) {
	st := New()
	for i := uint64(1); i <= 3; i++ {
		out, err := st.Commit("k0", fmt.Sprint(i), reqID(i), Always)
		if err != nil || out.Result != "committed" || out.Entry.Version != i {
			t.Fatalf("write %d: %+v err=%v", i, out, err)
		}
	}
}

func TestAtVersion(t *testing.T) {
	st := New()
	out, err := st.Commit("k0", "x", "r0", AtVersion(1))
	if err != nil || out.Result != "conflict" {
		t.Fatalf("wrong-version write: got %+v err=%v, want conflict", out, err)
	}
	out, err = st.Commit("k0", "a", "r1", AtVersion(0))
	if err != nil || out.Result != "committed" || out.Entry != (wal.Entry{Value: "a", Version: 1}) {
		t.Fatalf("create: %+v err=%v", out, err)
	}
	out, err = st.Commit("k0", "b", "r2", AtVersion(0))
	if err != nil || out.Result != "conflict" || out.Entry != (wal.Entry{Value: "a", Version: 1}) {
		t.Fatalf("stale create: %+v err=%v, want current entry and conflict", out, err)
	}
	if got := st.Get("k0"); got != (Entry{"a", 1}) {
		t.Fatalf("stale write changed state: %+v", got)
	}
}

func TestStripeMatchesFNV1a(t *testing.T) {
	st := New()
	for _, key := range []string{"", "k0", "demo-counter", "a.b:c_d-1"} {
		h := fnv.New32a()
		h.Write([]byte(key))
		if got, want := st.stripe(key), &st.s[h.Sum32()%stripes]; got != want {
			t.Fatalf("key %q: inline hash picks a different stripe than hash/fnv", key)
		}
	}
}

func TestRefusedCheckSeesCurrentEntryAndWritesNothing(t *testing.T) {
	st := New()
	st.Commit("k0", "a", "r0", Always)
	var seen wal.Entry
	st.Commit("k0", "b", "r1", func(cur wal.Entry) string { seen = cur; return "conflict" })
	if seen != (wal.Entry{Value: "a", Version: 1}) {
		t.Fatalf("check saw %+v, want the current entry", seen)
	}
	if got := st.Get("k0"); got != (Entry{"a", 1}) {
		t.Fatalf("refused check changed state: %+v", got)
	}
}

// Many goroutines race read-increment-commit on one key with no HTTP in the
// way. If check-and-write were not atomic, two would commit from the same
// version and the final value would fall short.
func TestConcurrentOCCIncrementIsExact(t *testing.T) {
	st := New()
	const workers, each = 32, 200
	var seq atomic.Uint64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				for {
					cur := st.Get("hot")
					n, _ := strconv.Atoi(cur.Value)
					out, _ := st.Commit("hot", strconv.Itoa(n+1), reqID(seq.Add(1)), AtVersion(cur.Version))
					if out.Result == "committed" {
						break
					}
				}
			}
		}()
	}
	wg.Wait()
	got := st.Get("hot")
	if got.Value != strconv.Itoa(workers*each) || got.Version != workers*each {
		t.Fatalf("got %+v, want value and version %d", got, workers*each)
	}
}

func TestKeysAreIndependent(t *testing.T) {
	st := New()
	var seq atomic.Uint64
	var wg sync.WaitGroup
	for k := 0; k < 64; k++ {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				st.Commit(fmt.Sprintf("k%d", k), "v", reqID(seq.Add(1)), Always)
			}
		}(k)
	}
	wg.Wait()
	for k := 0; k < 64; k++ {
		if v := st.Get(fmt.Sprintf("k%d", k)).Version; v != 50 {
			t.Fatalf("k%d: version %d, want 50", k, v)
		}
	}
}

// When a WAL is attached, Commit deduplicates repeat requestIds without
// re-applying the write. This mirrors node-level test cases but keeps the
// focus on the store+wal glue.
func TestCommitDedupeWithWAL(t *testing.T) {
	w := wal.NewInMemory()
	st := NewWithWAL(w)
	out1, err := st.Commit("k", "v", "r1", Always)
	if err != nil || out1.Entry.Version != 1 {
		t.Fatalf("first: %+v err=%v", out1, err)
	}
	out2, err := st.Commit("k", "v", "r1", Always)
	if err != nil || !out2.Deduped || out2.Entry.Version != 1 {
		t.Fatalf("second: %+v err=%v", out2, err)
	}
	if got := st.Get("k"); got.Version != 1 {
		t.Fatalf("version advanced to %d after dedup", got.Version)
	}
}

func reqID(n uint64) string { return "t-" + strconv.FormatUint(n, 10) }
