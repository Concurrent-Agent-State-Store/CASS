package wal

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// openLog creates the WAL file if missing, replay on it reports zero records.
func TestOpenLogFresh(t *testing.T) {
	dir := t.TempDir()
	if has, _ := hasWAL(dir); has {
		t.Fatalf("fresh dir reports WAL present")
	}
	l, err := openLog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.close() })
	count := 0
	if err := l.replay(func(Record) error { count++; return nil }); err != nil {
		t.Fatalf("replay fresh: %v", err)
	}
	if count != 0 {
		t.Errorf("fresh wal replayed %d records", count)
	}
	if has, _ := hasWAL(dir); !has {
		t.Errorf("WAL file not created on open")
	}
}

// append then replay returns exactly the appended records in order.
func TestAppendReplayRoundTrip(t *testing.T) {
	dir := t.TempDir()
	l, err := openLog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.close() })
	want := []Record{
		{Key: "k1", Value: "v1", Version: 1, RequestID: "r1", Result: "committed"},
		{Key: "k2", Value: "v2", Version: 1, RequestID: "r2", Result: "committed"},
		{Key: "k1", Value: "v1b", Version: 2, RequestID: "r3", Result: "committed"},
	}
	for _, r := range want {
		if err := l.append(r); err != nil {
			t.Fatalf("append %+v: %v", r, err)
		}
	}
	// Close and reopen to prove durability doesn't depend on the in-memory log.
	_ = l.close()
	l2, err := openLog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l2.close() })
	var got []Record
	if err := l2.replay(func(r Record) error { got = append(got, r); return nil }); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("replayed %d records, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Key != want[i].Key || got[i].Version != want[i].Version || got[i].RequestID != want[i].RequestID {
			t.Errorf("record %d: got %+v want %+v", i, got[i], want[i])
		}
	}
}

// A torn trailing record (bytes appended by hand after a clean close) is
// silently truncated by replay; a subsequent append picks up at the clean
// offset and is itself replayable. This is the "process died mid-fsync" case.
func TestTornTrailingTruncated(t *testing.T) {
	dir := t.TempDir()
	l, err := openLog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.append(Record{Key: "k", Value: "v", Version: 1, RequestID: "r1", Result: "committed"}); err != nil {
		t.Fatal(err)
	}
	cleanOff := l.offset
	_ = l.close()

	// Append a partial frame directly to the file.
	path := filepath.Join(dir, walFile)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	l2, err := openLog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l2.close() })
	count := 0
	if err := l2.replay(func(Record) error { count++; return nil }); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if count != 1 {
		t.Errorf("replayed %d records, want 1 (the torn trailer should be ignored)", count)
	}
	if l2.offset != cleanOff {
		t.Errorf("offset after replay = %d, want clean %d", l2.offset, cleanOff)
	}
	// The next append must succeed and be replayable.
	if err := l2.append(Record{Key: "k", Value: "v2", Version: 2, RequestID: "r2", Result: "committed"}); err != nil {
		t.Fatal(err)
	}
}

// A mid-log corrupted record is a hard failure: replay returns a non-nil
// error so cmd/storage refuses to start and does not silently drop writes.
func TestMidLogCorruptionHardFails(t *testing.T) {
	dir := t.TempDir()
	l, err := openLog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := l.append(Record{Key: "k", Value: "v", Version: uint64(i + 1), RequestID: string(rune('a' + i)), Result: "committed"}); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.close()

	// Flip a byte inside the FIRST record's payload so both later records
	// still frame correctly on disk; replay should fail on record #1, not
	// run past it.
	path := filepath.Join(dir, walFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Byte 10 lands inside record #1's payload (header is 8 bytes).
	raw[10] ^= 0x01
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	l2, err := openLog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l2.close() })
	if err := l2.replay(func(Record) error { return nil }); err == nil {
		t.Errorf("mid-log corruption should refuse to start, got nil error")
	}
}

// An over-cap length field at the file tail is torn-trailing: replay
// truncates it silently so the node can start. This is the common
// "process died mid-fsync between the length and the payload" case.
func TestOverCapAtTailTruncates(t *testing.T) {
	dir := t.TempDir()
	l, err := openLog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.append(Record{Key: "k", Value: "v", Version: 1, RequestID: "r1", Result: "committed"}); err != nil {
		t.Fatal(err)
	}
	cleanOff := l.offset
	_ = l.close()

	// Write a header with payloadLen > MaxPayloadBytes and NOTHING after it.
	path := filepath.Join(dir, walFile)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], MaxPayloadBytes+1)
	binary.BigEndian.PutUint32(hdr[4:8], 0)
	if _, err := f.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	l2, err := openLog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l2.close() })
	count := 0
	if err := l2.replay(func(Record) error { count++; return nil }); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if count != 1 {
		t.Errorf("replayed %d records, want 1 (torn over-cap at tail should truncate)", count)
	}
	if l2.offset != cleanOff {
		t.Errorf("offset after replay = %d, want clean %d", l2.offset, cleanOff)
	}
}

// An over-cap length field in the MIDDLE of a log (bytes follow it) is real
// corruption: replay refuses to start rather than silently truncate every
// durable record past the bad header.
func TestOverCapMidLogHardFails(t *testing.T) {
	dir := t.TempDir()
	l, err := openLog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.append(Record{Key: "k", Value: "v", Version: 1, RequestID: "r1", Result: "committed"}); err != nil {
		t.Fatal(err)
	}
	firstRecordEnd := l.offset
	_ = l.close()

	// Corrupt the first record's payloadLen so it's over-cap, leaving its
	// old payload bytes still on disk after the header (so replay's
	// lookahead sees "more bytes follow"). That's mid-log over-cap.
	path := filepath.Join(dir, walFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Bump payloadLen to MaxPayloadBytes+1.
	binary.BigEndian.PutUint32(raw[0:4], MaxPayloadBytes+1)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = firstRecordEnd // keep variable for clarity

	l2, err := openLog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l2.close() })
	if err := l2.replay(func(Record) error { return nil }); err == nil {
		t.Errorf("mid-log over-cap should refuse to start, got nil error")
	}
}

// Two openLog calls on the same directory conflict; the second returns
// ErrLocked. This prevents a second storage process from double-appending.
func TestFlockExclusive(t *testing.T) {
	dir := t.TempDir()
	l, err := openLog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.close() })
	_, err = openLog(dir, true)
	if !errors.Is(err, ErrLocked) {
		t.Errorf("second open: got %v, want ErrLocked", err)
	}
}
