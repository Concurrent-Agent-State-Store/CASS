package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/node"
)

func TestParseFlagsAccepts(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		wantCfg  node.Config
		wantPort int
	}{
		{[]string{"--strategy", "baseline"}, node.Config{Strategy: api.Baseline, NodeID: "node-1", Epoch: 1, LeaseTTL: 5 * time.Second, LeaseMaxLifetime: 120 * time.Second}, 8080},
		{[]string{"--strategy=occ", "--port=9001", "--node-id=n2"}, node.Config{Strategy: api.OCC, NodeID: "n2", Epoch: 1, LeaseTTL: 5 * time.Second, LeaseMaxLifetime: 120 * time.Second}, 9001},
		{[]string{"--strategy", "occ", "--port", "65535"}, node.Config{Strategy: api.OCC, NodeID: "node-1", Epoch: 1, LeaseTTL: 5 * time.Second, LeaseMaxLifetime: 120 * time.Second}, 65535},
		{[]string{"--strategy", "locking", "--lease-ttl", "2s", "--lease-max-lifetime=30s"}, node.Config{Strategy: api.Locking, NodeID: "node-1", Epoch: 1, LeaseTTL: 2 * time.Second, LeaseMaxLifetime: 30 * time.Second}, 8080},
	} {
		cfg, _, port, err := parseFlags(tc.args, io.Discard)
		if err != nil {
			t.Errorf("%v: %v", tc.args, err)
			continue
		}
		got := cfg
		got.Logger = nil
		got.Shards = nil
		// A struct holding a func cannot use !=. DeepEqual treats two nil funcs as equal.
		if !reflect.DeepEqual(got, tc.wantCfg) || port != tc.wantPort {
			t.Errorf("%v: got %+v port %d, want %+v port %d", tc.args, got, port, tc.wantCfg, tc.wantPort)
		}
		if cfg.Shards != nil {
			t.Errorf("%v: expected nil Shards when --shards omitted", tc.args)
		}
	}
}

// --shards loads the map and requires --node-id to appear in it.
func TestParseFlagsWithShards(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.json")
	os.WriteFile(good, []byte(`{"nodes":[{"id":"node-1","addr":"127.0.0.1:8081"},{"id":"node-2","addr":"127.0.0.1:8082"}]}`), 0o644)
	cfg, _, _, err := parseFlags([]string{"--strategy", "occ", "--shards", good, "--node-id", "node-2"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Shards == nil || len(cfg.Shards.Nodes) != 2 {
		t.Fatalf("Shards not loaded: %+v", cfg.Shards)
	}

	_, _, _, err = parseFlags([]string{"--strategy", "occ", "--shards", good, "--node-id", "missing"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "not in --shards") {
		t.Fatalf("missing node-id in map: err %v", err)
	}

	_, _, _, err = parseFlags([]string{"--strategy", "occ", "--shards", "/nonexistent.json"}, io.Discard)
	if err == nil {
		t.Fatal("missing shard file accepted")
	}
}

// --data-dir is created if it doesn't exist.
func TestParseFlagsCreatesDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub", "data")
	_, _, _, err := parseFlags([]string{"--strategy", "occ", "--data-dir", dir}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		t.Fatalf("data dir not created: %v", err)
	}
}

// --drop-response-prob sets DropResponse only when it is above 0.
func TestParseFlagsDropResponse(t *testing.T) {
	dir := t.TempDir()
	cfg, _, _, err := parseFlags([]string{"--strategy", "occ", "--data-dir", dir}, io.Discard)
	if err != nil || cfg.DropResponse != nil {
		t.Fatalf("default: err %v, DropResponse set %v", err, cfg.DropResponse != nil)
	}
	cfg, _, _, err = parseFlags([]string{"--strategy", "occ", "--data-dir", dir, "--drop-response-prob", "0"}, io.Discard)
	if err != nil || cfg.DropResponse != nil {
		t.Fatalf("0: err %v, DropResponse set %v", err, cfg.DropResponse != nil)
	}
	cfg, _, _, err = parseFlags([]string{"--strategy", "occ", "--data-dir", dir, "--drop-response-prob", "0.5"}, io.Discard)
	if err != nil || cfg.DropResponse == nil {
		t.Fatalf("0.5: err %v, DropResponse set %v", err, cfg.DropResponse != nil)
	}
	// At 0.5, 1000 draws are all true or all false with odds of about 1 in 2^999.
	drops := 0
	for range 1000 {
		if cfg.DropResponse() {
			drops++
		}
	}
	if drops == 0 || drops == 1000 {
		t.Fatalf("0.5: %d of 1000 draws dropped", drops)
	}
}

func TestParseFlagsRejects(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		wantErr string
	}{
		{nil, "--strategy must be baseline, occ or locking"},
		{[]string{"--strategy", "bogus"}, "--strategy must be baseline, occ or locking"},
		{[]string{"--strategy", "locking", "--lease-ttl", "0s"}, "must be at least 1ms"},
		{[]string{"--strategy", "locking", "--lease-ttl", "500us"}, "must be at least 1ms"},
		{[]string{"--strategy", "locking", "--lease-max-lifetime", "-1s"}, "must be at least 1ms"},
		{[]string{"--strategy", "occ", "--port", "0"}, "--port must be between 1 and 65535"},
		{[]string{"--strategy", "occ", "--port", "65536"}, "--port must be between 1 and 65535"},
		{[]string{"--strategy", "occ", "--port", "-1"}, "--port must be between 1 and 65535"},
		{[]string{"--strategy", "occ", "--node-id", ""}, "--node-id must not be empty"},
		{[]string{"--strategy", "occ", "extra"}, "unexpected arguments"},
		{[]string{"--strategy", "occ", "--data-dir", "d", "--drop-response-prob", "1"}, "at least 0 and below 1"},
		{[]string{"--strategy", "occ", "--data-dir", "d", "--drop-response-prob", "-0.1"}, "at least 0 and below 1"},
		{[]string{"--strategy", "occ", "--data-dir", "d", "--drop-response-prob", "NaN"}, "at least 0 and below 1"},
		{[]string{"--strategy", "occ", "--drop-response-prob", "0.1"}, "needs --data-dir"},
		{[]string{"--nope"}, "flag provided but not defined"},
	} {
		_, _, _, err := parseFlags(tc.args, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%v: err %v, want one containing %q", tc.args, err, tc.wantErr)
		}
	}
}

// main prints an error only when parseFlags has not already printed it.
func TestParseFlagsPrintsEachErrorOnce(t *testing.T) {
	for _, tc := range []struct {
		args        []string
		wantPrinted bool // printed by the flag package, so main must stay quiet
	}{
		{[]string{"--nope"}, true},
		{[]string{"--port", "abc"}, true},
		{[]string{"--strategy", "locking", "--lease-ttl", "0s"}, false},
		{[]string{"--strategy", "occ", "--port", "0"}, false},
	} {
		var out strings.Builder
		_, _, _, err := parseFlags(tc.args, &out)
		printed := out.Len() > 0
		if printed != tc.wantPrinted || errors.Is(err, errReported) != tc.wantPrinted {
			t.Errorf("%v: printed=%v errReported=%v, want both %v", tc.args, printed, errors.Is(err, errReported), tc.wantPrinted)
		}
	}
	var out strings.Builder
	if _, _, _, err := parseFlags([]string{"-h"}, &out); !errors.Is(err, flag.ErrHelp) || out.Len() == 0 {
		t.Errorf("-h: err %v, printed %d bytes; want flag.ErrHelp and usage", err, out.Len())
	}
}
