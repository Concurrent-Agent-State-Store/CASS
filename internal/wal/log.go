package wal

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// walFile is the on-disk WAL under <data-dir>.
const walFile = "WAL"

// ErrNoWAL means <data-dir>/WAL does not exist. Fresh-data-dir detection
// uses this together with ErrNoEpoch.
var ErrNoWAL = errors.New("wal file not found")

// ErrLocked means another process already holds the exclusive flock on the
// WAL. Two storage nodes sharing a data-dir would double-append and corrupt
// the log; refuse the second open.
var ErrLocked = errors.New("wal is already locked by another process")

// log owns the WAL file handle, the append mutex, and the fsync counter.
// It is the lower half of Manager; Manager adds the dedup table on top.
type log struct {
	path      string
	fsync     bool
	appendMu  sync.Mutex // serializes append+fsync; one file, one mutex
	file      *os.File
	offset    int64
	fsyncFail uint32 // consecutive fsync errors; reset to 0 on each success
	metrics   logMetrics
}

// logMetrics is swapped in by Manager; keeping it a struct here keeps the
// file writer free of a prometheus import.
type logMetrics struct {
	observeFsync func(seconds float64)
}

// openLog takes an exclusive advisory flock on <dir>/WAL (creating the file
// if missing) and returns a log ready for append. The caller runs replay()
// before the first append so replay can rebuild the dedup table and truncate
// any torn trailing record. opened separately from New so cmd/storage can
// race-free detect the fresh-data-dir case before constructing the manager.
func openLog(dir string, fsync bool) (*log, error) {
	path := filepath.Join(dir, walFile)
	// Open read-write so replay can read and the appender can append through
	// the same handle; truncation at the end of replay uses the same fd.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open wal: %w", err)
	}
	// Exclusive advisory lock. POSIX releases this on process death (SIGKILL
	// included) so the crash-recovery test is reliable; a mkdir-based lock
	// would leak on SIGKILL and break it.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("flock wal: %w", err)
	}
	return &log{path: path, fsync: fsync, file: f}, nil
}

// close releases the flock and closes the file. appendMu is taken so an
// in-flight append cannot race the nil-out of l.file; the flock is released
// when the fd is closed, so no explicit unlock call is needed.
func (l *log) close() error {
	if l == nil {
		return nil
	}
	l.appendMu.Lock()
	defer l.appendMu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

// hasWAL reports whether <dir>/WAL exists on disk. Used for fresh-data-dir
// detection in cmd/storage before any open.
func hasWAL(dir string) (bool, error) {
	_, err := os.Stat(filepath.Join(dir, walFile))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

// append writes r as one framed record, fsyncs (if enabled) and advances the
// internal offset. It is called under l.appendMu by Manager.Commit, which
// also holds the per-key store lock. On ANY append-path error (seek, write,
// fsync) l.fsyncFail is bumped and the error is returned; two consecutive
// failures trip Manager's fail-fast exit path. The counter name "fsyncFail"
// is historical — we count any durable-write failure, because the operational
// response is the same: the disk is probably gone, stop before we lose data.
func (l *log) append(r Record) error {
	bumpFail := func(err error) error {
		l.fsyncFail++
		return err
	}
	if l.file == nil {
		return bumpFail(fmt.Errorf("wal file is closed"))
	}
	if _, err := l.file.Seek(l.offset, io.SeekStart); err != nil {
		return bumpFail(fmt.Errorf("seek wal: %w", err))
	}
	n, err := Encode(l.file, r)
	if err != nil {
		return bumpFail(fmt.Errorf("encode wal: %w", err))
	}
	if l.fsync {
		start := time.Now()
		if err := l.file.Sync(); err != nil {
			return bumpFail(fmt.Errorf("fsync wal: %w", err))
		}
		if l.metrics.observeFsync != nil {
			l.metrics.observeFsync(time.Since(start).Seconds())
		}
	}
	l.fsyncFail = 0
	l.offset += int64(n)
	return nil
}

// replayCB receives every record in file order during replay. Returning an
// error aborts replay and surfaces the error to cmd/storage.
type replayCB func(r Record) error

// replay reads every framed record and calls cb in order. A torn trailing
// record is truncated silently (that is the normal "process died mid-fsync"
// case). Any other decode error is a hard failure and surfaces to the caller
// with the byte offset. replay also sets l.offset to the first clean byte so
// the next append picks up there.
func (l *log) replay(cb replayCB) error {
	if _, err := l.file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seek wal for replay: %w", err)
	}
	var at int64
	for {
		r, n, err := Decode(l.file, at)
		if err == io.EOF {
			l.offset = at
			return nil
		}
		if IsTornTrailing(err) {
			// Truncate the file at the start of the torn frame so the next
			// append does not see it. This is the only edit replay makes.
			if err := l.file.Truncate(at); err != nil {
				return fmt.Errorf("truncate torn trailing at %d: %w", at, err)
			}
			if _, err := l.file.Seek(at, io.SeekStart); err != nil {
				return fmt.Errorf("seek after truncate: %w", err)
			}
			l.offset = at
			return nil
		}
		if IsOverCap(err) {
			// A length field above MaxPayloadBytes is a torn header when it
			// is the final frame (no bytes follow the 8-byte header) and
			// real corruption otherwise. Peek one byte at `at+8` to tell:
			// EOF -> torn tail, truncate and stop; any byte -> hard fail.
			var peek [1]byte
			n, perr := l.file.ReadAt(peek[:], at+8)
			if perr == io.EOF || n == 0 {
				if err := l.file.Truncate(at); err != nil {
					return fmt.Errorf("truncate torn over-cap at %d: %w", at, err)
				}
				if _, err := l.file.Seek(at, io.SeekStart); err != nil {
					return fmt.Errorf("seek after truncate: %w", err)
				}
				l.offset = at
				return nil
			}
			return fmt.Errorf("replay stopped at offset %d: mid-log over-cap: %w", at, err)
		}
		if err != nil {
			return fmt.Errorf("replay stopped at offset %d: %w", at, err)
		}
		if err := cb(r); err != nil {
			return err
		}
		at += int64(n)
	}
}
