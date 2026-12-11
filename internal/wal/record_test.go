package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"strings"
	"testing"
)

// Encoding then decoding a record returns the same fields, including the
// fencingGeneration null case that baseline/OCC use.
func TestEncodeDecodeRoundTrip(t *testing.T) {
	cases := []Record{
		{Key: "k", Value: "v", Version: 1, RequestID: "abcd-t1-a1-c", Result: "committed", FencingGeneration: nil},
		{Key: "", Value: "", Version: 0, RequestID: "x", Result: "committed", FencingGeneration: ptr(uint64(0x10000_0001))},
		{Key: "demo-counter", Value: strings.Repeat("5", 1000), Version: 123456789, RequestID: "a-t42-a7-c", Result: "committed", FencingGeneration: nil},
	}
	for _, want := range cases {
		var buf bytes.Buffer
		if _, err := Encode(&buf, want); err != nil {
			t.Fatalf("encode %+v: %v", want, err)
		}
		got, n, err := Decode(&buf, 0)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if n <= 0 {
			t.Fatalf("decoded zero bytes")
		}
		if got.Key != want.Key || got.Value != want.Value || got.Version != want.Version ||
			got.RequestID != want.RequestID || got.Result != want.Result {
			t.Errorf("scalar fields differ: got %+v want %+v", got, want)
		}
		switch {
		case want.FencingGeneration == nil && got.FencingGeneration != nil:
			t.Errorf("fencingGeneration: got %v, want nil", *got.FencingGeneration)
		case want.FencingGeneration != nil && got.FencingGeneration == nil:
			t.Errorf("fencingGeneration: got nil, want %v", *want.FencingGeneration)
		case want.FencingGeneration != nil && *got.FencingGeneration != *want.FencingGeneration:
			t.Errorf("fencingGeneration: got %v, want %v", *got.FencingGeneration, *want.FencingGeneration)
		}
	}
}

// Clean EOF before the header is io.EOF; the caller knows it reached the end
// of the log without a torn record.
func TestDecodeCleanEOF(t *testing.T) {
	_, _, err := Decode(bytes.NewReader(nil), 0)
	if err != io.EOF {
		t.Errorf("got %v, want io.EOF", err)
	}
}

// A header truncated to under 8 bytes is a torn-trailing record. Replay
// truncates the file at this offset and keeps going.
func TestDecodeTornHeader(t *testing.T) {
	_, _, err := Decode(bytes.NewReader([]byte{0, 0, 0}), 0)
	if !IsTornTrailing(err) {
		t.Errorf("got %v, want torn-trailing", err)
	}
}

// A full header but truncated payload is also torn-trailing.
func TestDecodeTornPayload(t *testing.T) {
	var buf bytes.Buffer
	if _, err := Encode(&buf, Record{Key: "k", Value: "v", Version: 1, RequestID: "r", Result: "committed"}); err != nil {
		t.Fatal(err)
	}
	full := buf.Bytes()
	// Keep the 8-byte header and half of the payload.
	truncated := full[:len(full)-4]
	_, _, err := Decode(bytes.NewReader(truncated), 42)
	if !IsTornTrailing(err) {
		t.Errorf("got %v, want torn-trailing", err)
	}
	var de *DecodeError
	if errors.As(err, &de) && de.Offset != 42 {
		t.Errorf("offset %d, want 42", de.Offset)
	}
}

// A length field that decodes above MaxPayloadBytes is treated as over-cap.
// The appender treats this as torn-trailing (the replay loop will surface a
// mid-log case loudly through the version/requestId checks).
func TestDecodeOverCapLength(t *testing.T) {
	var buf bytes.Buffer
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], MaxPayloadBytes+1)
	binary.BigEndian.PutUint32(hdr[4:8], 0)
	buf.Write(hdr[:])
	_, _, err := Decode(&buf, 0)
	var de *DecodeError
	if !errors.As(err, &de) || de.Kind != "over-cap" {
		t.Errorf("got %v, want over-cap", err)
	}
	if IsTornTrailing(err) {
		t.Error("over-cap must NOT classify as torn-trailing; replay decides tail vs middle with a lookahead")
	}
	if !IsOverCap(err) {
		t.Error("over-cap must classify through IsOverCap")
	}
}

// A payload whose bytes were corrupted after the write fails the CRC check
// and surfaces as bad-crc, NOT torn-trailing. Replay refuses to start on this.
func TestDecodeBadCRC(t *testing.T) {
	var buf bytes.Buffer
	if _, err := Encode(&buf, Record{Key: "k", Value: "v", Version: 1, RequestID: "r", Result: "committed"}); err != nil {
		t.Fatal(err)
	}
	framed := buf.Bytes()
	// Flip one bit of the payload (after the 8-byte header).
	framed[10] ^= 0x01
	_, _, err := Decode(bytes.NewReader(framed), 0)
	var de *DecodeError
	if !errors.As(err, &de) || de.Kind != "bad-crc" {
		t.Errorf("got %v, want bad-crc", err)
	}
	if IsTornTrailing(err) {
		t.Errorf("bad-crc must NOT be treated as torn-trailing")
	}
}

// A payload with an unknown JSON field (future node writing an older schema)
// fails strict decode. We surface it the same way as a CRC error so the
// caller refuses to start on it.
func TestDecodeUnknownField(t *testing.T) {
	// Hand-build a frame with an unknown field.
	payload := []byte(`{"key":"k","value":"v","version":1,"requestId":"r","result":"committed","fencingGeneration":null,"newField":42}`)
	var buf bytes.Buffer
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(len(payload)))
	binary.BigEndian.PutUint32(hdr[4:8], crc32.Checksum(payload, crc32.MakeTable(crc32.Castagnoli)))
	buf.Write(hdr[:])
	buf.Write(payload)
	_, _, err := Decode(&buf, 0)
	var de *DecodeError
	if !errors.As(err, &de) || de.Kind != "bad-crc" {
		t.Errorf("got %v, want bad-crc for unknown field", err)
	}
}

// Encode refuses a payload above the cap so an attacker cannot push a
// pathological record into the log by a buggy caller.
func TestEncodeTooLargePayload(t *testing.T) {
	huge := Record{Key: strings.Repeat("k", MaxPayloadBytes), Value: "v", Version: 1, RequestID: "r", Result: "committed"}
	_, err := Encode(&bytes.Buffer{}, huge)
	if err == nil {
		t.Errorf("want encode to reject over-cap payload, got nil")
	}
}

// Two records written one after the other are decoded in order with no
// framing bleed between them.
func TestEncodeDecodeTwoInARow(t *testing.T) {
	var buf bytes.Buffer
	a := Record{Key: "k1", Value: "v1", Version: 1, RequestID: "r1", Result: "committed"}
	b := Record{Key: "k2", Value: "v2", Version: 1, RequestID: "r2", Result: "committed"}
	if _, err := Encode(&buf, a); err != nil {
		t.Fatal(err)
	}
	if _, err := Encode(&buf, b); err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader(buf.Bytes())
	g1, _, err := Decode(r, 0)
	if err != nil || g1.Key != "k1" {
		t.Fatalf("first record: %+v err=%v", g1, err)
	}
	g2, _, err := Decode(r, 0)
	if err != nil || g2.Key != "k2" {
		t.Fatalf("second record: %+v err=%v", g2, err)
	}
	if _, _, err := Decode(r, 0); err != io.EOF {
		t.Errorf("third read: got %v, want EOF", err)
	}
}

func ptr[T any](v T) *T { return &v }
