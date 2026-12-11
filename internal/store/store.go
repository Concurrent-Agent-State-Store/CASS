// Package store is the in-memory versioned key-value map behind a storage node.
// Every committed write bumps the key's version by exactly 1; a missing key
// reads as {"", 0}. Each key's check-and-write runs under that key's stripe
// lock, so it is atomic and never spans a network call. When a *wal.Manager
// is attached, Commit also appends and fsyncs a WAL record (under the same
// stripe lock) before the in-memory map is updated — a crash after fsync
// replays to the same state, and a client that lost the 200 can retry with
// the same requestId and get the recorded result back.
package store

import (
	"sync"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/wal"
)

const stripes = 256

type Entry struct {
	Value   string
	Version uint64
}

type stripe struct {
	mu sync.Mutex
	m  map[string]Entry
}

type Store struct {
	s   [stripes]stripe
	wal *wal.Manager
}

func New() *Store {
	st := &Store{}
	for i := range st.s {
		st.s[i].m = map[string]Entry{}
	}
	return st
}

// NewWithWAL returns a store that logs every commit through w. w may be nil,
// in which case the store behaves as New().
func NewWithWAL(w *wal.Manager) *Store {
	st := New()
	st.wal = w
	return st
}

// AttachWAL swaps in a *wal.Manager after construction. Used by cmd/storage,
// which builds an empty store, replays WAL records into it, and only then
// attaches the manager so steady-state commits go through dedup. Replay
// itself must not go through the WAL (it would log every replayed record a
// second time).
func (st *Store) AttachWAL(w *wal.Manager) { st.wal = w }

// stripe hashes key with FNV-1a inline, avoiding a hasher and []byte allocation per call.
func (st *Store) stripe(key string) *stripe {
	h := uint32(2166136261)
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return &st.s[h%stripes]
}

func (st *Store) Get(key string) Entry {
	s := st.stripe(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[key]
}

// ApplyReplay installs an entry during startup replay, skipping the stripe
// lock because cmd/storage calls this before serving. The caller enforces the
// per-key version-monotone replay invariant before calling.
func (st *Store) ApplyReplay(key, value string, version uint64) {
	s := st.stripe(key)
	s.m[key] = Entry{Value: value, Version: version}
}

// Commit writes value if check accepts the key's current entry, all under the
// key's stripe lock. When a WAL is attached, dedup + fsync happen under the
// same lock; see wal.Manager.Commit for the full contract.
//
// Returns (outcome, error). outcome.Entry is the authoritative entry after
// the call; outcome.Result is "committed" on apply or dedup hit, or whatever
// check returned on reject. outcome.Deduped is true when the dedup table
// answered. A non-nil error is a server failure (wal.ErrReusedRequest for
// §1.1 reuse violations, or an fsync error) and the handler maps it to 400
// or 503 respectively.
//
// check runs with the stripe lock held: it must not call back into the Store.
// A strategy's validation goes here (an always-committed check for baseline, a
// version compare for OCC, lease validation for locking in #7).
func (st *Store) Commit(key, value, requestID string, check wal.CheckFunc) (wal.Outcome, error) {
	s := st.stripe(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.m[key]

	// No WAL: evaluate check directly, mirror the old behavior for tests
	// and single-node demos that don't want durability.
	if st.wal == nil {
		result := check(wal.Entry{Value: cur.Value, Version: cur.Version})
		if result != "committed" {
			return wal.Outcome{Entry: wal.Entry{Value: cur.Value, Version: cur.Version}, Result: result}, nil
		}
		e := Entry{Value: value, Version: cur.Version + 1}
		s.m[key] = e
		return wal.Outcome{Entry: wal.Entry{Value: e.Value, Version: e.Version}, Result: "committed"}, nil
	}

	out, err := st.wal.Commit(key, value, requestID, wal.Entry{Value: cur.Value, Version: cur.Version}, check)
	if err != nil {
		return out, err
	}
	// Install in the in-memory map only on a fresh commit. Dedup hits return
	// the recorded entry — the map already reflects it from the original
	// commit (or will after replay). Rejects do not change state.
	if out.Result == "committed" && !out.Deduped {
		s.m[key] = Entry{Value: out.Entry.Value, Version: out.Entry.Version}
	}
	return out, nil
}

// Always accepts every write (baseline).
func Always(wal.Entry) string { return "committed" }

// AtVersion accepts the write only if the key is at version expected
// (0 means the key must not exist yet). On a miss it returns "conflict".
func AtVersion(expected uint64) wal.CheckFunc {
	return func(cur wal.Entry) string {
		if cur.Version == expected {
			return "committed"
		}
		return "conflict"
	}
}
