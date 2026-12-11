package wal

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A fresh data-dir has no EPOCH; readEpoch returns ErrNoEpoch so cmd/storage
// can tell "empty data-dir" apart from "half-wiped".
func TestReadEpochMissing(t *testing.T) {
	dir := t.TempDir()
	_, err := readEpoch(dir)
	if !errors.Is(err, ErrNoEpoch) {
		t.Errorf("got %v, want ErrNoEpoch", err)
	}
}

// bumpEpoch on a fresh dir writes 1, matching the frozen initial epoch.
func TestBumpEpochFromEmpty(t *testing.T) {
	dir := t.TempDir()
	got, err := bumpEpoch(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != 1 {
		t.Errorf("first bump returned %d, want 1", got)
	}
	readBack, err := readEpoch(dir)
	if err != nil || readBack != 1 {
		t.Errorf("read back %d err=%v, want 1", readBack, err)
	}
}

// Sequential bumps return strictly increasing counters and persist to disk.
func TestBumpEpochSequential(t *testing.T) {
	dir := t.TempDir()
	for want := uint32(1); want <= 5; want++ {
		got, err := bumpEpoch(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("bump #%d returned %d", want, got)
		}
	}
}

// A stale EPOCH.tmp left by a crash between tmp-fsync and rename is cleaned
// up on the next readEpoch, so the next bump doesn't trip over it.
func TestStaleEpochTmpIsCleanedUp(t *testing.T) {
	dir := t.TempDir()
	if _, err := bumpEpoch(dir); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash that left garbage in EPOCH.tmp.
	tmp := filepath.Join(dir, epochTmp)
	if err := os.WriteFile(tmp, []byte("garbage!"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := bumpEpoch(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != 2 {
		t.Errorf("post-crash bump returned %d, want 2", got)
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("EPOCH.tmp still present after bump: %v", err)
	}
}

// A corrupt EPOCH file (wrong size) is a hard failure: the node should refuse
// to start rather than silently reset.
func TestReadEpochCorrupt(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, epochFile), []byte{1, 2, 3}, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readEpoch(dir); err == nil || errors.Is(err, ErrNoEpoch) {
		t.Errorf("want hard error, got %v", err)
	}
}
