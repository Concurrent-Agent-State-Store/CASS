package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// epochFile is the on-disk counter that goes up by one every time a node
// starts, before it answers any request. Width is uint32 to match
// docs/api.md section 6 (NewManager(epoch uint32, ...)) and
// HealthResponse.Epoch.
const epochFile = "EPOCH"

// epochTmp is the write-then-rename staging name. Replace-via-rename is the
// only reliable atomic-update recipe on POSIX. On a crash between the tmp
// fsync and the rename, EPOCH stays at the last durable value and EPOCH.tmp
// is left behind; openEpoch cleans it up on startup.
const epochTmp = "EPOCH.tmp"

// readEpoch returns the counter stored in <dir>/EPOCH, or 0 and ErrNoEpoch
// when the file does not exist. A stale <dir>/EPOCH.tmp from a crash during
// bumpEpoch is removed first.
func readEpoch(dir string) (uint32, error) {
	// Any EPOCH.tmp is a leftover from a crash between tmp-fsync and rename;
	// the real value is still in EPOCH. Removing it before reading keeps
	// startup deterministic: a later bump would collide otherwise.
	_ = os.Remove(filepath.Join(dir, epochTmp))

	b, err := os.ReadFile(filepath.Join(dir, epochFile))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, ErrNoEpoch
	}
	if err != nil {
		return 0, fmt.Errorf("read epoch: %w", err)
	}
	if len(b) != 4 {
		return 0, fmt.Errorf("epoch file is %d bytes, want 4", len(b))
	}
	return binary.BigEndian.Uint32(b), nil
}

// ErrNoEpoch means the EPOCH file does not exist. Fresh-data-dir detection
// in cmd/storage checks this together with the WAL file presence.
var ErrNoEpoch = errors.New("epoch file not found")

// bumpEpoch writes next = prev+1 to <dir>/EPOCH, using write-tmp,
// fsync-tmp, rename, fsync-dir. Returns the new value. If prev is zero (no
// EPOCH yet), writes 1 — matching the frozen initial epoch for cmd/storage
// and the mock.
func bumpEpoch(dir string) (uint32, error) {
	prev, err := readEpoch(dir)
	switch {
	case errors.Is(err, ErrNoEpoch):
		prev = 0
	case err != nil:
		return 0, err
	}
	next := prev + 1
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], next)

	tmp := filepath.Join(dir, epochTmp)
	target := filepath.Join(dir, epochFile)

	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, fmt.Errorf("open epoch tmp: %w", err)
	}
	if _, err := f.Write(buf[:]); err != nil {
		_ = f.Close()
		return 0, fmt.Errorf("write epoch tmp: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return 0, fmt.Errorf("fsync epoch tmp: %w", err)
	}
	if err := f.Close(); err != nil {
		return 0, fmt.Errorf("close epoch tmp: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		return 0, fmt.Errorf("rename epoch: %w", err)
	}
	// fsync the directory so the rename is durable. On most filesystems the
	// rename is not flushed to the directory inode until the next sync of the
	// enclosing directory; without this a crash could leave EPOCH pointing at
	// the old inode.
	d, err := os.Open(dir)
	if err != nil {
		return 0, fmt.Errorf("open dir for fsync: %w", err)
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return 0, fmt.Errorf("fsync dir: %w", err)
	}
	if err := d.Close(); err != nil {
		return 0, fmt.Errorf("close dir: %w", err)
	}
	return next, nil
}
