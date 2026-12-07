package main

import (
	"errors"
	"flag"
	"io"
	"strings"
	"testing"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/node"
)

func TestParseFlagsAccepts(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		wantCfg  node.Config
		wantPort int
	}{
		{[]string{"--strategy", "baseline"}, node.Config{Strategy: api.Baseline, NodeID: "node-1", Epoch: 1}, 8080},
		{[]string{"--strategy=occ", "--port=9001", "--node-id=n2"}, node.Config{Strategy: api.OCC, NodeID: "n2", Epoch: 1}, 9001},
		{[]string{"--strategy", "occ", "--port", "65535"}, node.Config{Strategy: api.OCC, NodeID: "node-1", Epoch: 1}, 65535},
	} {
		cfg, port, err := parseFlags(tc.args, io.Discard)
		if err != nil {
			t.Errorf("%v: %v", tc.args, err)
			continue
		}
		if cfg != tc.wantCfg || port != tc.wantPort {
			t.Errorf("%v: got %+v port %d, want %+v port %d", tc.args, cfg, port, tc.wantCfg, tc.wantPort)
		}
	}
}

func TestParseFlagsRejects(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		wantErr string
	}{
		{nil, "--strategy must be baseline or occ"},
		{[]string{"--strategy", "bogus"}, "--strategy must be baseline or occ"},
		{[]string{"--strategy", "locking"}, "locking is not supported"},
		{[]string{"--strategy", "occ", "--port", "0"}, "--port must be between 1 and 65535"},
		{[]string{"--strategy", "occ", "--port", "65536"}, "--port must be between 1 and 65535"},
		{[]string{"--strategy", "occ", "--port", "-1"}, "--port must be between 1 and 65535"},
		{[]string{"--strategy", "occ", "--node-id", ""}, "--node-id must not be empty"},
		{[]string{"--strategy", "occ", "extra"}, "unexpected arguments"},
		{[]string{"--nope"}, "flag provided but not defined"},
	} {
		_, _, err := parseFlags(tc.args, io.Discard)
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
		{[]string{"--strategy", "locking"}, false},
		{[]string{"--strategy", "occ", "--port", "0"}, false},
	} {
		var out strings.Builder
		_, _, err := parseFlags(tc.args, &out)
		printed := out.Len() > 0
		if printed != tc.wantPrinted || errors.Is(err, errReported) != tc.wantPrinted {
			t.Errorf("%v: printed=%v errReported=%v, want both %v", tc.args, printed, errors.Is(err, errReported), tc.wantPrinted)
		}
	}
	var out strings.Builder
	if _, _, err := parseFlags([]string{"-h"}, &out); !errors.Is(err, flag.ErrHelp) || out.Len() == 0 {
		t.Errorf("-h: err %v, printed %d bytes; want flag.ErrHelp and usage", err, out.Len())
	}
}
