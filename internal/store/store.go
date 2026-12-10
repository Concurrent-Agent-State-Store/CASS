// Package store is the in-memory versioned key-value map behind a storage node.
// Every committed write bumps the key's version by exactly 1; a missing key
// reads as {"", 0}. Each key's check-and-write runs under that key's stripe
// lock, so it is atomic and never spans a network call.
package store

import "sync"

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
	s [stripes]stripe
}

func New() *Store {
	st := &Store{}
	for i := range st.s {
		st.s[i].m = map[string]Entry{}
	}
	return st
}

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

// Commit writes value if check accepts the key's current entry, all under the
// key's stripe lock, so nothing can change between the check and the write.
// It returns the entry after the call and whether the write happened; when
// check refuses, the entry is the current one, unchanged.
//
// check runs with the stripe lock held: it must not call back into the Store.
// A strategy's validation goes here (an always-true check for baseline, a
// version compare for OCC, lease validation for locking).
func (st *Store) Commit(key, value string, check func(cur Entry) bool) (Entry, bool) {
	s := st.stripe(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.m[key]
	if !check(cur) {
		return cur, false
	}
	e := Entry{Value: value, Version: cur.Version + 1}
	s.m[key] = e
	return e, true
}

// Always accepts every write (baseline).
func Always(Entry) bool { return true }

// AtVersion accepts the write only if the key is at version expected
// (0 means the key must not exist yet).
func AtVersion(expected uint64) func(Entry) bool {
	return func(cur Entry) bool { return cur.Version == expected }
}
