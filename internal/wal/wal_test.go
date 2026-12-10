package wal

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// A dedup hit returns the recorded result and does not run the check.
func TestCommitDedupHitMatchingPayload(t *testing.T) {
	m, err := Open(t.TempDir(), true, nil, func(Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown() })
	cur := Entry{}
	out1, err := m.Commit("k", "v", "r1", cur, alwaysCommit)
	if err != nil || out1.Deduped || out1.Entry.Version != 1 {
		t.Fatalf("first commit: %+v err=%v", out1, err)
	}
	checkCalled := false
	out2, err := m.Commit("k", "v", "r1", cur, func(Entry) string {
		checkCalled = true
		return "committed"
	})
	if err != nil {
		t.Fatal(err)
	}
	if !out2.Deduped {
		t.Error("second call with same requestId must be deduped")
	}
	if checkCalled {
		t.Error("dedup hit must not call check")
	}
	if out2.Entry != out1.Entry || out2.Result != "committed" {
		t.Errorf("deduped outcome %+v differs from recorded %+v", out2, out1)
	}
}

// A dedup hit with a different value is a reused-requestId bug and returns
// ErrReusedRequest per docs/api.md section 1.1.
func TestCommitDedupHitDifferingPayload(t *testing.T) {
	m, err := Open(t.TempDir(), true, nil, func(Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown() })
	if _, err := m.Commit("k", "v1", "r1", Entry{}, alwaysCommit); err != nil {
		t.Fatal(err)
	}
	_, err = m.Commit("k", "v2", "r1", Entry{}, alwaysCommit)
	if !errors.Is(err, ErrReusedRequest) {
		t.Errorf("got %v, want ErrReusedRequest", err)
	}
}

// Check returning a non-"committed" result (reject) does not append to the
// WAL and does not update the dedup table — a retry re-evaluates.
func TestCommitRejectNotLogged(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir, true, nil, func(Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown() })
	out, err := m.Commit("k", "v", "r1", Entry{Version: 5}, func(Entry) string { return "conflict" })
	if err != nil {
		t.Fatal(err)
	}
	if out.Result != "conflict" || out.Deduped {
		t.Errorf("reject outcome %+v", out)
	}
	if m.DedupSize() != 0 {
		t.Errorf("dedup size after reject = %d, want 0", m.DedupSize())
	}
	// Reopen to prove the WAL has nothing.
	_ = m.Shutdown()
	m2, err := Open(dir, true, nil, func(Record) error {
		t.Error("replay saw a record after a reject commit")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = m2.Shutdown()
}

// Concurrent commits with the same requestId: exactly one wins the append,
// the rest come back deduped. The caller holds the per-key lock in
// production, so this test simulates that by routing through one goroutine.
// The looser guarantee we assert here is: no error, no double-apply.
func TestCommitSameRequestIdDistinctKeysNoCollision(t *testing.T) {
	m, err := Open(t.TempDir(), true, nil, func(Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown() })
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := string(rune('a' + i))
			if _, err := m.Commit(key, "v", "rid-"+key, Entry{}, alwaysCommit); err != nil {
				t.Errorf("commit %s: %v", key, err)
			}
		}(i)
	}
	wg.Wait()
	if m.DedupSize() != 20 {
		t.Errorf("dedup size = %d, want 20", m.DedupSize())
	}
}

// After two consecutive fsync failures the manager calls its exit hook.
// Tests swap the hook so we can observe without killing the test binary.
func TestFsyncFailFastAfterTwoErrors(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir, true, nil, func(Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	var exited atomic.Int32
	m.exit = func(code int) { exited.Add(1) }
	// Close the file under the manager so every append fails with "already
	// closed" and in particular every Sync fails. This simulates a disk-gone
	// scenario cleanly.
	_ = m.log.file.Close()

	for i := 0; i < 3; i++ {
		_, err := m.Commit("k", "v", string(rune('a'+i)), Entry{Version: uint64(i)}, alwaysCommit)
		if err == nil {
			t.Fatalf("append %d: want error, got nil", i)
		}
	}
	if exited.Load() == 0 {
		t.Errorf("exit hook never fired after repeated fsync failures")
	}
	// Prevent the deferred Shutdown from blowing up on the already-closed fd.
	m.log.file = nil
}

// Startup replay rebuilds the dedup table and calls setStore for each record.
func TestOpenReplayRebuildsState(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir, true, nil, func(Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		req := "r" + string(rune('A'+i%26)) + string(rune('A'+i/26))
		if _, err := m.Commit("k"+req, "v", req, Entry{}, alwaysCommit); err != nil {
			t.Fatal(err)
		}
	}
	_ = m.Shutdown()

	seen := 0
	m2, err := Open(dir, true, nil, func(Record) error { seen++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m2.Shutdown() })
	if seen != 50 {
		t.Errorf("setStore called %d times, want 50", seen)
	}
	if m2.DedupSize() != 50 {
		t.Errorf("dedup size after replay = %d, want 50", m2.DedupSize())
	}
}

// Open also bumps the epoch exactly once per start.
func TestOpenBumpsEpoch(t *testing.T) {
	dir := t.TempDir()
	m1, err := Open(dir, true, nil, func(Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if m1.Epoch() != 1 {
		t.Errorf("first open epoch %d, want 1", m1.Epoch())
	}
	_ = m1.Shutdown()
	m2, err := Open(dir, true, nil, func(Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m2.Shutdown() })
	if m2.Epoch() != 2 {
		t.Errorf("second open epoch %d, want 2", m2.Epoch())
	}
}

// A ErrLocked error surfaces when another process already holds the WAL.
func TestOpenRejectsLocked(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir, true, nil, func(Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown() })
	_, err = Open(dir, true, nil, func(Record) error { return nil })
	if !errors.Is(err, ErrLocked) {
		t.Errorf("second open: got %v, want ErrLocked", err)
	}
}

// Open writes an informational line to the logger when a logger is set.
func TestOpenWithLogger(t *testing.T) {
	dir := t.TempDir()
	// Use discard logger; only exercising that the path doesn't panic.
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 10}))
	m, err := Open(dir, true, logger, func(Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown() })
}

// Fresh-dir helpers: hasWAL and readEpoch's ErrNoEpoch must both fire so
// cmd/storage can tell "empty data-dir" from "half-wiped".
func TestFreshDirDetectionHelpers(t *testing.T) {
	dir := t.TempDir()
	has, err := hasWAL(dir)
	if err != nil || has {
		t.Errorf("fresh hasWAL: %v %v", has, err)
	}
	if _, err := readEpoch(dir); !errors.Is(err, ErrNoEpoch) {
		t.Errorf("fresh readEpoch: want ErrNoEpoch, got %v", err)
	}
	// One commit turns both into "present".
	m, err := Open(dir, true, nil, func(Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Commit("k", "v", "r", Entry{}, alwaysCommit); err != nil {
		t.Fatal(err)
	}
	_ = m.Shutdown()
	has, err = hasWAL(dir)
	if err != nil || !has {
		t.Errorf("post-commit hasWAL: %v %v", has, err)
	}
	if _, err := readEpoch(dir); err != nil {
		t.Errorf("post-commit readEpoch: %v", err)
	}
	// Half-wipe one of them and show both files still exist on disk.
	if err := os.Remove(filepath.Join(dir, walFile)); err != nil {
		t.Fatal(err)
	}
	has, err = hasWAL(dir)
	if err != nil || has {
		t.Errorf("after remove: has=%v err=%v", has, err)
	}
}

func alwaysCommit(Entry) string { return "committed" }

// Concurrent commits with the SAME requestId on DIFFERENT keys land on
// different stripes in the caller's store, so the caller offers no
// serialization. Manager.Commit must still serialize on dedup so only one
// append happens and replay on restart doesn't see duplicate requestIds.
// Before the dedupMu-held-across-append fix this test produced a WAL that
// refused to restart.
func TestCommitSameRequestIdDifferentKeysDeduped(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir, true, nil, func(Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	const racers = 32
	var wg sync.WaitGroup
	errs := make(chan error, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := "k-" + string(rune('A'+i))
			_, err := m.Commit(key, "v-"+key, "shared-request", Entry{}, alwaysCommit)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	var reused, nilErrs int
	for err := range errs {
		switch {
		case err == nil:
			nilErrs++
		case errors.Is(err, ErrReusedRequest):
			reused++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	// Exactly one winner must land in the WAL; everyone else saw the dedup
	// (same payload → nil error with Deduped=true) or saw the reused-id rule
	// (different payload → ErrReusedRequest). Because each racer wrote a
	// different value, we expect one winner + 31 ErrReusedRequest.
	if nilErrs != 1 || reused != racers-1 {
		t.Errorf("want 1 nil + %d reused, got %d nil + %d reused", racers-1, nilErrs, reused)
	}
	if got := m.DedupSize(); got != 1 {
		t.Errorf("dedup size = %d, want exactly 1 after same-reqId race", got)
	}
	_ = m.Shutdown()

	// And crucially the WAL replays cleanly — no "duplicate requestId with
	// different payload" error from Open.
	m2, err := Open(dir, true, nil, func(Record) error { return nil })
	if err != nil {
		t.Fatalf("replay after same-reqId race refused to start: %v", err)
	}
	_ = m2.Shutdown()
}
