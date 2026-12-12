package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A minimal happy-path parse: required flags present, defaults sensible.
func TestParseFlagsAccepts(t *testing.T) {
	dir := t.TempDir()
	shards := filepath.Join(dir, "shards.json")
	os.WriteFile(shards, []byte(`{"nodes":[{"id":"node-1","addr":"127.0.0.1:1"}]}`), 0o644)
	cfg, outDir, err := parseFlags([]string{
		"--shards", shards,
		"--strategy", "occ",
		"--agents", "4",
		"--out-dir", dir,
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agents != 4 || cfg.MetricsPort != 9100 || cfg.ThinkFile != "" {
		t.Fatalf("defaults wrong: %+v", cfg)
	}
	if cfg.ClientID == "" || len(cfg.ClientID) != 8 {
		t.Fatalf("clientId should be 8 hex chars, got %q", cfg.ClientID)
	}
	if cfg.Drain != cfg.TxnTimeout {
		t.Fatalf("drain should default to txn-timeout, got drain=%v txn-timeout=%v", cfg.Drain, cfg.TxnTimeout)
	}
	if outDir != dir {
		t.Errorf("outDir = %q, want %q", outDir, dir)
	}
}

func TestParseFlagsRejects(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		wantErr string
	}{
		{nil, "--shards is required"},
		{[]string{"--shards", "x"}, "--strategy must be"},
		{[]string{"--shards", "x", "--strategy", "nope"}, "--strategy must be"},
		{[]string{"--shards", "x", "--strategy", "occ", "--agents", "0"}, "--agents must be"},
		{[]string{"--shards", "x", "--strategy", "occ", "--keys", "0"}, "--keys must be"},
		{[]string{"--shards", "x", "--strategy", "occ", "--hot-key-p", "2"}, "--hot-key-p"},
		{[]string{"--shards", "x", "--strategy", "locking", "--rogue-renewer", "--crash-agent-after", "1s"}, "mutually exclusive"},
		{[]string{"--shards", "x", "--strategy", "occ", "--rogue-renewer"}, "--rogue-renewer needs --strategy locking"},
		{[]string{"--shards", "x", "--strategy", "baseline", "--rogue-renewer"}, "--rogue-renewer needs --strategy locking"},
	} {
		_, _, err := parseFlags(tc.args, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%v: err %v, want %q", tc.args, err, tc.wantErr)
		}
	}
}

func TestParseFlagsHelp(t *testing.T) {
	var out strings.Builder
	_, _, err := parseFlags([]string{"-h"}, &out)
	if !errors.Is(err, flag.ErrHelp) || out.Len() == 0 {
		t.Errorf("expected ErrHelp and usage output, got %v / %d bytes", err, out.Len())
	}
}

// A think-file that does not exist is caught at startup so an agent never
// gets a nil ThinkSource.
func TestParseFlagsValidatesThinkFile(t *testing.T) {
	dir := t.TempDir()
	shards := filepath.Join(dir, "shards.json")
	os.WriteFile(shards, []byte(`{"nodes":[]}`), 0o644)
	_, _, err := parseFlags([]string{
		"--shards", shards,
		"--strategy", "baseline",
		"--think-file", "/no/such/file.json",
	}, io.Discard)
	if err == nil {
		t.Fatal("expected error for missing --think-file")
	}
}

// Supplying a valid think file makes parseFlags carry it through.
func TestParseFlagsWithThinkFile(t *testing.T) {
	dir := t.TempDir()
	shards := filepath.Join(dir, "shards.json")
	os.WriteFile(shards, []byte(`{"nodes":[{"id":"node-1","addr":"x:1"}]}`), 0o644)
	tf := filepath.Join(dir, "think.json")
	os.WriteFile(tf, []byte("[100, 200]"), 0o644)
	cfg, _, err := parseFlags([]string{
		"--shards", shards, "--strategy", "occ",
		"--think-file", tf,
		"--duration", "250ms",
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ThinkFile != tf || cfg.Duration != 250*time.Millisecond {
		t.Errorf("bad cfg: %+v", cfg)
	}
}
