package workload

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"sync"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
)

// History writes history events to history-<run>-<clientId>.jsonl, one event
// per line. All agent goroutines share one History: writes happen under a
// mutex so lines never interleave. We buffer and flush on close rather than
// fsync per write — the crash-recovery boundary is the storage node's WAL,
// not the agent's history.
type History struct {
	mu     sync.Mutex
	w      *bufio.Writer
	f      *os.File
	enc    *json.Encoder
	closed bool
	// startMs is the wall time at construction; agents call Now() so every
	// event's ts is agent-local wall clock per docs/api.md section 5.1.
	// (Kept here because a fake clock in tests overrides it.)
}

// NewHistory opens path for writing. The caller must Close() to flush and
// release the file handle.
func NewHistory(path string) (*History, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	w := bufio.NewWriterSize(f, 64*1024)
	return &History{w: w, f: f, enc: json.NewEncoder(w)}, nil
}

// Write writes one event. Thread-safe.
func (h *History) Write(e api.Event) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.enc.Encode(e)
}

// Close flushes and closes the underlying file. A History built with
// NewHistoryWriter has no file: Close flushes only. Idempotent: calling it
// twice returns nil the second time rather than an "already closed" error.
func (h *History) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	if err := h.w.Flush(); err != nil {
		if h.f != nil {
			_ = h.f.Close()
		}
		return err
	}
	if h.f == nil {
		return nil
	}
	return h.f.Close()
}

// NowMs returns the current time in ms since Unix epoch. Isolated behind a
// helper so a test can swap in a fake clock.
func NowMs() int64 { return time.Now().UnixMilli() }

// NewHistoryWriter is for tests: write to any io.Writer with no file. The
// returned History cannot be Close()d (nothing to flush beyond the enc).
func NewHistoryWriter(w io.Writer) *History {
	bw := bufio.NewWriter(w)
	return &History{w: bw, enc: json.NewEncoder(bw)}
}

// Flush exposes the buffered writer's Flush for test-side History values
// that have no underlying file.
func (h *History) Flush() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.w.Flush()
}
