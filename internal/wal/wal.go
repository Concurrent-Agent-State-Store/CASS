package wal

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
)

// Entry is a key's value and version. It mirrors store.Entry but lives in
// this package so wal has no store import.
type Entry struct {
	Value   string
	Version uint64
}

// Outcome is what Manager.Commit returns on a successful decision. It tells
// the caller what to put in the HTTP response body and whether the write
// actually happened or came from the dedup table.
type Outcome struct {
	// Entry is the authoritative state for the key: the new entry on commit,
	// the recorded entry on dedup hit, the current entry on reject.
	Entry Entry
	// Result is one of api.ResultCommitted / ResultConflict / ResultRejected.
	Result string
	// Deduped is true when the call was answered from the dedup table, not
	// evaluated by the check function.
	Deduped bool
}

// ErrReusedRequest is returned by Commit when requestID was committed before
// with a different (key, value). The handler maps this to HTTP 400
// {"error":"requestId reused with a different request"} per
// docs/api.md section 1.1.
var ErrReusedRequest = errors.New("requestId reused with a different request")

// CheckFunc is the strategy-specific predicate the caller passes to Commit.
// It runs with the per-key stripe lock held and must not block or call back
// into the Store. Return api.ResultCommitted to accept; any other string
// ("conflict", "rejected") rejects without logging.
type CheckFunc func(cur Entry) (result string)

// Manager owns the WAL file, the dedup table and the node epoch. It is the
// only type cmd/storage and internal/store use from this package.
type Manager struct {
	log   *log // may be nil for in-memory managers used by tests
	epoch uint32

	dedupMu sync.RWMutex
	dedup   map[string]Record // requestId -> recorded record

	// shuttingDown stops the fail-fast exit after Shutdown is called, so a
	// graceful stop does not race the fsync-fail watchdog into os.Exit.
	shuttingDown atomic.Bool
	// exit is the hook the fail-fast path calls after two consecutive fsync
	// errors. Overridable so tests can assert the escalation instead of
	// killing the test process.
	exit func(code int)
}

// Open sets up a durable manager on <dir>: takes the WAL flock, replays
// every record into the in-memory map (via setStore), rebuilds the dedup
// table, bumps the node epoch, and returns a manager ready to Commit.
//
// setStore is called in file order for every valid record; the caller
// rebuilds its in-memory store there. The caller also enforces the per-key
// strict-monotone replay invariant (record.version == lastSeen[K]+1 and
// starting at 1) — Manager cannot see keys, only records.
//
// A torn trailing record is truncated silently. A mid-log bad record (bad
// CRC, over-cap length, unknown field, or duplicate requestId with a
// different (key, value) payload) returns an error and the node refuses to
// start.
func Open(dir string, fsync bool, logger *slog.Logger, setStore func(Record) error) (*Manager, error) {
	l, err := openLog(dir, fsync)
	if err != nil {
		return nil, err
	}
	m := &Manager{log: l, dedup: map[string]Record{}, exit: os.Exit}
	err = l.replay(func(r Record) error {
		// Per-call dedup replay: a record with the same requestId as an
		// earlier one is corruption (Commit is atomic under per-key lock,
		// so it cannot have been appended twice in normal operation).
		// We tolerate an identical (key, value, version) only as paranoia
		// against a hand-written WAL; a differing payload is a hard fail
		// per the plan.
		if prev, ok := m.dedup[r.RequestID]; ok {
			if prev.Key == r.Key && prev.Value == r.Value && prev.Version == r.Version {
				return nil
			}
			return fmt.Errorf("duplicate requestId %q with different payload: prev %+v, this %+v", r.RequestID, prev, r)
		}
		if err := setStore(r); err != nil {
			return err
		}
		m.dedup[r.RequestID] = r
		return nil
	})
	if err != nil {
		_ = l.close()
		return nil, err
	}
	// Bump the node epoch BEFORE serving, so /healthz reports the post-bump
	// value from the first request onward.
	ep, err := bumpEpoch(dir)
	if err != nil {
		_ = l.close()
		return nil, err
	}
	m.epoch = ep
	if logger != nil {
		logger.Info("wal open", "dir", dir, "epoch", ep, "records", len(m.dedup))
	}
	return m, nil
}

// NewInMemory returns a Manager with no file at all: dedup table only, no
// fsync, no flock. Used by tests that want dedup semantics without a disk.
// Epoch reports 1 to match the frozen single-node default.
func NewInMemory() *Manager {
	return &Manager{dedup: map[string]Record{}, epoch: 1, exit: os.Exit}
}

// SetFsyncMetricObserver wires in the cass_wal_fsync_duration_seconds hook.
// Set after Open so the manager's log calls back into prometheus without
// pulling a prometheus import into this package.
func (m *Manager) SetFsyncMetricObserver(fn func(seconds float64)) {
	if m.log != nil {
		m.log.metrics.observeFsync = fn
	}
}

// Shutdown releases the WAL file and stops the fsync-fail watchdog. Called
// from cmd/storage's SIGTERM handler.
func (m *Manager) Shutdown() error {
	m.shuttingDown.Store(true)
	return m.log.close()
}

// Epoch returns the node epoch bumped once at Open, before serving.
func (m *Manager) Epoch() uint32 { return m.epoch }

// Commit runs the atomic dedup-or-strategy-check-or-commit sequence under
// the caller's per-key lock. See the top-of-plan docstring for the full
// contract; briefly:
//
//   - Dedup hit, (key, value) match      -> Outcome{recorded, "committed", true}, nil
//   - Dedup hit, (key, value) differ     -> ErrReusedRequest
//   - check returns "committed"          -> append+fsync+dedup, Outcome{new, "committed", false}, nil
//   - check returns anything else        -> Outcome{cur, result, false}, nil (no logging)
//   - fsync fails                        -> Outcome{}, err (handler returns 503)
//
// cur is the current entry for the key; the caller has it under the stripe
// lock. Commit never reads the store itself.
func (m *Manager) Commit(key, value, requestID string, cur Entry, check CheckFunc) (Outcome, error) {
	// Dedup lookup, check, append+fsync, and install must all happen under a
	// single lock. The caller's per-key stripe lock serializes same-key
	// writers, but two concurrent calls with the SAME requestId on
	// DIFFERENT keys land on different stripes. Without one serialization
	// point here, both would miss the dedup table, both would append, and
	// replay on restart would refuse to start ("duplicate requestId with
	// different payload"). dedupMu held for the whole call is the simplest
	// fix: the dedup table is small (one entry per committed request) and
	// the check+append cost is tens of microseconds, so this is not a hot
	// path contention point.
	m.dedupMu.Lock()
	defer m.dedupMu.Unlock()

	if prev, hit := m.dedup[requestID]; hit {
		if prev.Key != key || prev.Value != value {
			return Outcome{}, ErrReusedRequest
		}
		return Outcome{
			Entry:   Entry{Value: prev.Value, Version: prev.Version},
			Result:  prev.Result,
			Deduped: true,
		}, nil
	}

	result := check(cur)
	if result != "committed" {
		return Outcome{Entry: cur, Result: result}, nil
	}

	next := Entry{Value: value, Version: cur.Version + 1}
	rec := Record{
		Key:               key,
		Value:             value,
		Version:           next.Version,
		RequestID:         requestID,
		Result:            "committed",
		FencingGeneration: nil, // locking sets this in #7
	}

	if m.log != nil {
		m.log.appendMu.Lock()
		if err := m.log.append(rec); err != nil {
			fails := m.log.fsyncFail
			m.log.appendMu.Unlock()
			if fails >= 2 && !m.shuttingDown.Load() {
				// Two consecutive append/fsync failures: the disk is likely
				// gone or the inode is marked clean under us (Linux
				// fsync-gate). Rather than keep accepting writes that will
				// silently drop, exit non-zero so the supervisor restarts
				// us and replay can reckon with whatever is on disk.
				m.exit(1)
			}
			return Outcome{}, err
		}
		m.log.appendMu.Unlock()
	}

	m.dedup[requestID] = rec
	return Outcome{Entry: next, Result: "committed"}, nil
}

// DedupSize returns the number of entries in the dedup table. Useful for
// tests and operational dashboards that want to track memory.
func (m *Manager) DedupSize() int {
	m.dedupMu.RLock()
	defer m.dedupMu.RUnlock()
	return len(m.dedup)
}
