package store

import (
	"fmt"
	"hash/fnv"
	"strconv"
	"sync"
	"testing"
)

func TestMissingKeyIsEmptyAtVersionZero(t *testing.T) {
	if e := New().Get("k0"); e != (Entry{}) {
		t.Fatalf("got %+v", e)
	}
}

func TestAlwaysBumpsVersionByOne(t *testing.T) {
	st := New()
	for i := uint64(1); i <= 3; i++ {
		if e, ok := st.Commit("k0", fmt.Sprint(i), Always); !ok || e.Version != i {
			t.Fatalf("write %d: %+v %v", i, e, ok)
		}
	}
}

func TestAtVersion(t *testing.T) {
	st := New()
	if _, ok := st.Commit("k0", "x", AtVersion(1)); ok {
		t.Fatal("wrote with expected 1 on a missing key")
	}
	e, ok := st.Commit("k0", "a", AtVersion(0))
	if !ok || e != (Entry{"a", 1}) {
		t.Fatalf("create: %+v %v", e, ok)
	}
	e, ok = st.Commit("k0", "b", AtVersion(0))
	if ok || e != (Entry{"a", 1}) {
		t.Fatalf("stale create: %+v %v, want current entry and no write", e, ok)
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
	st.Commit("k0", "a", Always)
	var seen Entry
	st.Commit("k0", "b", func(cur Entry) bool { seen = cur; return false })
	if seen != (Entry{"a", 1}) {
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
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				for {
					cur := st.Get("hot")
					n, _ := strconv.Atoi(cur.Value)
					if _, ok := st.Commit("hot", strconv.Itoa(n+1), AtVersion(cur.Version)); ok {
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
	var wg sync.WaitGroup
	for k := 0; k < 64; k++ {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				st.Commit(fmt.Sprintf("k%d", k), "v", Always)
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
