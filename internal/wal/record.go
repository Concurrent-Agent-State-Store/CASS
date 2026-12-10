// Package wal is the write-ahead log and request-deduplication table for a
// storage node (issue #4). The exported Manager is the only type cmd/storage
// and internal/store talk to; it owns the WAL file, the dedup table and the
// node-epoch file. A commit becomes durable the moment Manager.Commit returns
// with no error; a client that lost the 200 can retry with the same requestId
// and get the recorded result back, per docs/api.md section 1.10.
package wal

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

// MaxPayloadBytes caps the length field decoded from a WAL record. If the
// first four bytes of payloadLen are themselves torn, the reader could see
// 0xFFFFFFFF and allocate 4 GiB; the cap keeps that pathology bounded.
// 16 MiB is many orders of magnitude above any realistic record and leaves
// generous headroom for value payloads.
const MaxPayloadBytes = 16 * 1024 * 1024

// Record is one committed write, as it appears on disk inside a WAL frame
// and as tools/waldump prints it. Only committed outcomes are logged
// (docs/api.md section 1.1), so Result is always "committed" today; the
// field stays in the on-disk schema so the format does not change when #7
// adds locking.
type Record struct {
	Key               string  `json:"key"`
	Value             string  `json:"value"`
	Version           uint64  `json:"version"`
	RequestID         string  `json:"requestId"`
	Result            string  `json:"result"`
	FencingGeneration *uint64 `json:"fencingGeneration"`
}

// crcTable is CRC32 with the Castagnoli polynomial. It is in the standard
// library, deterministic, and has hardware acceleration on amd64 and arm64.
// Not used for security; only to catch a fully-written payload whose bytes
// got corrupted after the write.
var crcTable = crc32.MakeTable(crc32.Castagnoli)

// Encode writes one framed record to w. The frame is:
//
//	u32 be  payloadLen
//	u32 be  crc32c(payload)
//	bytes   payload (JSON of r)
//
// Encode returns the total number of bytes it wrote so a caller tracking the
// file offset (the appender) can advance its own counter without a stat call.
func Encode(w io.Writer, r Record) (int, error) {
	payload, err := json.Marshal(r)
	if err != nil {
		return 0, fmt.Errorf("marshal record: %w", err)
	}
	if len(payload) > MaxPayloadBytes {
		return 0, fmt.Errorf("record too large: %d bytes (max %d)", len(payload), MaxPayloadBytes)
	}
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(len(payload)))
	binary.BigEndian.PutUint32(hdr[4:8], crc32.Checksum(payload, crcTable))
	n1, err := w.Write(hdr[:])
	if err != nil {
		return n1, err
	}
	n2, err := w.Write(payload)
	return n1 + n2, err
}

// DecodeError says what kind of failure stopped a Decode call. A caller that
// got a TornTrailing can truncate the file to the start of the bad frame and
// keep going; any other kind is an unrecoverable mid-log corruption and the
// caller must refuse to start.
type DecodeError struct {
	Kind   string // "torn-trailing" | "bad-crc" | "over-cap" | "short-read"
	Offset int64
	Err    error
}

func (e *DecodeError) Error() string {
	return fmt.Sprintf("wal decode at offset %d: %s: %v", e.Offset, e.Kind, e.Err)
}

func (e *DecodeError) Unwrap() error { return e.Err }

// IsTornTrailing reports whether err describes a record whose header or
// payload was only partially written. Replay treats this as the normal
// "process died mid-fsync" case and truncates the torn frame.
//
// This does NOT include "over-cap". A length field above MaxPayloadBytes is
// ambiguous: at the file tail it is almost certainly a torn header, but in
// the middle of a log it is real corruption and silently truncating would
// discard every durable record past it. The replay loop decides tail vs
// middle with IsOverCap + a lookahead; see internal/wal/log.go.
func IsTornTrailing(err error) bool {
	var d *DecodeError
	return errors.As(err, &d) && d.Kind == "torn-trailing"
}

// IsOverCap reports whether err describes a header whose payloadLen exceeds
// MaxPayloadBytes. Replay treats this as torn-trailing ONLY when it is the
// final frame; otherwise it is a hard corruption.
func IsOverCap(err error) bool {
	var d *DecodeError
	return errors.As(err, &d) && d.Kind == "over-cap"
}

// Decode reads one framed record from r starting at offset `at` (used only
// for the error's Offset field) and returns the decoded Record and the total
// bytes consumed. A clean EOF before the header is io.EOF: the caller knows
// it finished the log. A short read inside a frame is a DecodeError with
// Kind="torn-trailing".
func Decode(r io.Reader, at int64) (Record, int, error) {
	var hdr [8]byte
	n, err := io.ReadFull(r, hdr[:])
	if err == io.EOF {
		return Record{}, 0, io.EOF
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return Record{}, n, &DecodeError{Kind: "torn-trailing", Offset: at, Err: fmt.Errorf("header truncated: %d of 8 bytes", n)}
	}
	if err != nil {
		return Record{}, n, &DecodeError{Kind: "short-read", Offset: at, Err: err}
	}
	payloadLen := binary.BigEndian.Uint32(hdr[0:4])
	wantCRC := binary.BigEndian.Uint32(hdr[4:8])
	if payloadLen > MaxPayloadBytes {
		// A torn or random high byte in the length field will land here. We
		// cannot distinguish "corrupt header" from "intentionally huge record
		// we never wrote", so treat as torn-trailing: the appender truncates
		// and moves on, and a genuinely corrupted middle record will be
		// surfaced by the replay loop on the next read.
		return Record{}, n, &DecodeError{Kind: "over-cap", Offset: at, Err: fmt.Errorf("payloadLen %d exceeds cap %d", payloadLen, MaxPayloadBytes)}
	}
	payload := make([]byte, payloadLen)
	m, err := io.ReadFull(r, payload)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return Record{}, n + m, &DecodeError{Kind: "torn-trailing", Offset: at, Err: fmt.Errorf("payload truncated: %d of %d bytes", m, payloadLen)}
	}
	if err != nil {
		return Record{}, n + m, &DecodeError{Kind: "short-read", Offset: at, Err: err}
	}
	if gotCRC := crc32.Checksum(payload, crcTable); gotCRC != wantCRC {
		return Record{}, n + m, &DecodeError{Kind: "bad-crc", Offset: at, Err: fmt.Errorf("crc mismatch: want %x got %x", wantCRC, gotCRC)}
	}
	var rec Record
	// Strict JSON so a replayed WAL does not quietly drop a field a future
	// version adds. DisallowUnknownFields catches the old-node-reads-new-log
	// case loudly. We classify a decode failure as bad-crc because at this
	// point crc has already matched, so the bytes are what we wrote — the
	// only way decode fails is a version mismatch, which is the same kind of
	// corruption from the replayer's perspective.
	if err := jsonDecodeStrict(payload, &rec); err != nil {
		return Record{}, n + m, &DecodeError{Kind: "bad-crc", Offset: at, Err: fmt.Errorf("unmarshal: %w", err)}
	}
	return rec, n + m, nil
}

// jsonDecodeStrict unmarshals exactly one object with no unknown fields and
// nothing after the object.
func jsonDecodeStrict(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing bytes after json object")
	}
	return nil
}
