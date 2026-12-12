package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/workload"
)

// ev builds one history line for clientId abcd. agent and txn are numbers;
// over sets any other field.
func ev(ts int64, name string, agent, txn int, key string, over map[string]any) map[string]any {
	m := map[string]any{"ts": ts, "event": name, "txnId": fmt.Sprintf("abcd-t%d", txn), "attemptId": nil,
		"agentId": fmt.Sprintf("abcd-agent-%d", agent), "requestId": nil, "strategy": "locking", "key": key,
		"readValue": nil, "readVersion": nil, "proposedValue": nil, "committedVersion": nil, "leaseId": nil,
		"fencingGeneration": nil, "result": nil, "thinkMs": 0, "wastedMs": 0, "waitMs": 0, "unavailableMs": 0}
	for k, v := range over {
		m[k] = v
	}
	return m
}

func ok(ts int64, agent, txn int, key string) map[string]any {
	return ev(ts, "commit_ok", agent, txn, key, map[string]any{"requestId": fmt.Sprintf("abcd-t%d-a1-c", txn),
		"committedVersion": 1, "result": "committed"})
}

func occ(lines []map[string]any) []map[string]any {
	for _, l := range lines {
		l["strategy"] = "occ"
	}
	return lines
}

func writeHistory(t *testing.T, lines []map[string]any) string {
	t.Helper()
	var b strings.Builder
	for _, l := range lines {
		j, _ := json.Marshal(l)
		b.Write(j)
		b.WriteByte('\n')
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "history-r1-abcd.jsonl"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// runJSON runs faultstats with --json and returns the exit code and the stats.
func runJSON(t *testing.T, args ...string) (int, stats, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(append([]string{"--json"}, args...), &out, &errOut)
	var s stats
	if code != 2 {
		if err := json.Unmarshal(out.Bytes(), &s); err != nil {
			t.Fatalf("exit %d, bad JSON %q: %v", code, out.String(), err)
		}
	}
	return code, s, errOut.String()
}

func TestCrash(t *testing.T) {
	crashed := ev(1000, "txn_abandoned", 0, 1, "k0", map[string]any{"result": workload.ReasonAgentCrashed})
	held := ev(500, "lease_acquired", 0, 1, "k0", map[string]any{"leaseId": "L1", "fencingGeneration": 1, "result": "acquired"})
	acquire := func(ts int64) map[string]any {
		return ev(ts, "lease_acquired", 1, 2, "k0", map[string]any{"leaseId": "L2", "fencingGeneration": 2, "result": "acquired"})
	}
	for _, tc := range []struct {
		name     string
		lines    []map[string]any
		wantCode int
		wantFail string
		wantFree int64
	}{
		{"lease frees within TTL", []map[string]any{held, crashed, acquire(2500), ok(2600, 1, 2, "k0")}, 0, "", 1500},
		{"lease frees exactly at TTL plus gap", []map[string]any{held, crashed, acquire(5000), ok(5100, 1, 2, "k0")}, 0, "", 4000},
		{"lease frees too late", []map[string]any{held, crashed, acquire(5001), ok(5100, 1, 2, "k0")}, 1, "more than the TTL plus the retry gap", 4001},
		{"nobody gets the key", []map[string]any{held, crashed, ok(2600, 1, 2, "k1")}, 1, "no other agent got the key", -1},
		{"acquire on another key does not count", []map[string]any{held, crashed,
			ev(1500, "lease_acquired", 1, 2, "k1", map[string]any{"leaseId": "L3", "fencingGeneration": 3, "result": "acquired"}),
			acquire(2000), ok(2100, 1, 2, "k0")}, 0, "", 1000},
		{"no commits after the crash", []map[string]any{held, crashed, acquire(2000)}, 1, "no other agent committed", 1000},
		{"no crash at all", []map[string]any{held, ok(600, 0, 1, "k0")}, 1, "no crashed agent", 0},
		{"occ: others keep committing", occ([]map[string]any{crashed, ok(1200, 1, 2, "k0")}), 0, "", -1},
		{"occ: nothing after the crash", occ([]map[string]any{ok(900, 1, 2, "k0"), crashed}), 1, "no other agent committed", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, s, _ := runJSON(t, "--expect", "crash", "--lease-ttl", "2s", "--retry-gap", "2s", writeHistory(t, tc.lines))
			if code != tc.wantCode {
				t.Fatalf("exit %d, want %d: %q", code, tc.wantCode, s.Failures)
			}
			if tc.wantFail != "" && !strings.Contains(strings.Join(s.Failures, "\n"), tc.wantFail) {
				t.Fatalf("failures %q, want one containing %q", s.Failures, tc.wantFail)
			}
			if len(s.Crashes) > 0 && s.Crashes[0].LeaseFreeMs != tc.wantFree {
				t.Fatalf("leaseFreeMs %d, want %d", s.Crashes[0].LeaseFreeMs, tc.wantFree)
			}
		})
	}
}

func TestRogue(t *testing.T) {
	acq := ev(1000, "lease_acquired", 0, 1, "k0", map[string]any{"leaseId": "L1", "fencingGeneration": 1, "result": "acquired"})
	expired := ev(9050, "lease_expired", 0, 1, "k0", map[string]any{"leaseId": "L1", "result": "expired"})
	cutOff := ev(9051, "txn_abandoned", 0, 1, "k0", map[string]any{"result": workload.ReasonRogueCutOff})
	other := func(ts int64) map[string]any {
		return ev(ts, "lease_acquired", 1, 2, "k0", map[string]any{"leaseId": "L2", "fencingGeneration": 2, "result": "acquired"})
	}
	for _, tc := range []struct {
		name     string
		lines    []map[string]any
		wantCode int
		wantFail string
	}{
		{"cut off at the max lifetime", []map[string]any{acq, expired, cutOff, other(9100)}, 0, ""},
		{"another agent got the key while the rogue held it", []map[string]any{acq, other(3000), expired, cutOff}, 1, "while the rogue still held it"},
		{"held far too long", []map[string]any{acq,
			ev(20000, "lease_expired", 0, 1, "k0", map[string]any{"leaseId": "L1", "result": "expired"}),
			ev(20001, "txn_abandoned", 0, 1, "k0", map[string]any{"result": workload.ReasonRogueCutOff}), other(20100)}, 1, "want about the max lifetime"},
		{"nobody gets the key after", []map[string]any{acq, expired, cutOff}, 1, "no other agent got k0"},
		{"an ordinary failed renewal is not a cut-off", []map[string]any{acq, expired,
			ev(9051, "txn_done", 0, 1, "k0", nil), other(9100)}, 1, "no rogue renewer was cut off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, s, _ := runJSON(t, "--expect", "rogue", "--lease-ttl", "2s", "--lease-max-lifetime", "8s", writeHistory(t, tc.lines))
			if code != tc.wantCode {
				t.Fatalf("exit %d, want %d: %q %+v", code, tc.wantCode, s.Failures, s.Cutoffs)
			}
			if tc.wantFail != "" && !strings.Contains(strings.Join(s.Failures, "\n"), tc.wantFail) {
				t.Fatalf("failures %q, want one containing %q", s.Failures, tc.wantFail)
			}
		})
	}
}

func TestLostResponse(t *testing.T) {
	unknown := func(ts int64, txn int) map[string]any {
		return ev(ts, "commit_unknown", 1, txn, "k0", map[string]any{"requestId": fmt.Sprintf("abcd-t%d-a1-c", txn)})
	}
	done := ev(300, "txn_done", 1, 1, "k0", map[string]any{"unavailableMs": 120})
	for _, tc := range []struct {
		name     string
		lines    []map[string]any
		dropped  string
		wantCode int
		wantFail string
	}{
		{"one drop, answered by the retry", []map[string]any{unknown(100, 1), ok(200, 1, 1, "k0"), done}, "1", 0, ""},
		{"the retry was dropped too", []map[string]any{unknown(100, 1), unknown(150, 1), ok(200, 1, 1, "k0"), done}, "2", 0, ""},
		{"drop count does not match", []map[string]any{unknown(100, 1), ok(200, 1, 1, "k0"), done}, "3", 1, "dropped 3 replies but the agents logged 1"},
		{"never answered", []map[string]any{unknown(100, 1), unknown(150, 2), ok(200, 1, 1, "k0"), done}, "-1", 1, "1 of 2 retried requestIds never got an answer"},
		{"nothing retried", []map[string]any{ok(200, 1, 1, "k0"), done}, "-1", 1, "no requestId was retried"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, s, _ := runJSON(t, "--expect", "lost-response", "--dropped", tc.dropped, writeHistory(t, tc.lines))
			if code != tc.wantCode {
				t.Fatalf("exit %d, want %d: %q", code, tc.wantCode, s.Failures)
			}
			if tc.wantFail != "" && !strings.Contains(strings.Join(s.Failures, "\n"), tc.wantFail) {
				t.Fatalf("failures %q, want one containing %q", s.Failures, tc.wantFail)
			}
			if s.UnavailableMs != 120 {
				t.Fatalf("unavailableMs %d, want 120", s.UnavailableMs)
			}
		})
	}
}

// keysOf returns one key node-2 owns and one it does not, from the local map.
func keysOf(t *testing.T, shards string) (mine, other string) {
	t.Helper()
	m, err := shard.Load(shards)
	if err != nil {
		t.Fatal(err)
	}
	ring := shard.NewRing(m)
	for i := 0; i < 100 && (mine == "" || other == ""); i++ {
		k := fmt.Sprintf("k%d", i)
		if ring.OwnerNode(k).ID == "node-2" {
			mine = k
		} else {
			other = k
		}
	}
	return mine, other
}

func TestRestart(t *testing.T) {
	shards := filepath.Join("..", "..", "config", "shards.local.json")
	mine, other := keysOf(t, shards)
	for _, tc := range []struct {
		name     string
		lines    []map[string]any
		wantCode int
		wantN    int
	}{
		{"commits on the node's keys after the restart", []map[string]any{ok(100, 1, 1, mine), ok(2000, 1, 2, mine), ok(2100, 1, 3, other)}, 0, 1},
		{"only other nodes' keys after the restart", []map[string]any{ok(100, 1, 1, mine), ok(2100, 1, 3, other)}, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, s, _ := runJSON(t, "--expect", "restart", "--after-ms", "1000", "--node", "node-2", "--shards", shards, writeHistory(t, occ(tc.lines)))
			if code != tc.wantCode || s.CommitsAfter != tc.wantN {
				t.Fatalf("exit %d commitsAfter %d, want %d and %d: %q", code, s.CommitsAfter, tc.wantCode, tc.wantN, s.Failures)
			}
		})
	}
}

func TestInputErrors(t *testing.T) {
	good := writeHistory(t, []map[string]any{ok(1, 1, 1, "k0")})
	bad := t.TempDir()
	os.WriteFile(filepath.Join(bad, "history-r1-abcd.jsonl"), []byte("{\"ts\":1}\nnot json\n{\"ts\":2}\n"), 0o644)
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"no files", nil, "no history files"},
		{"unknown scenario", []string{"--expect", "flood", good}, "--expect must be"},
		{"restart without a time", []string{"--expect", "restart", good}, "needs --after-ms"},
		{"node without a map", []string{"--node", "node-2", good}, "needs --shards"},
		{"node not in the map", []string{"--node", "node-9", "--shards", filepath.Join("..", "..", "config", "shards.local.json"), good}, "is not in"},
		{"bad line in the middle", []string{bad}, ":2:"},
		{"empty dir", []string{t.TempDir()}, "no history-*.jsonl"},
		{"missing file", []string{"nope.jsonl"}, "no such file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runJSON(t, tc.args...)
			if code != 2 || !strings.Contains(stderr, tc.wantErr) {
				t.Fatalf("exit %d stderr %q, want 2 and %q", code, stderr, tc.wantErr)
			}
		})
	}
}

// A last line cut off by a crash is skipped, as in the checker.
func TestCutOffLastLineIsSkipped(t *testing.T) {
	dir := writeHistory(t, []map[string]any{ok(1, 1, 1, "k0")})
	p := filepath.Join(dir, "history-r1-abcd.jsonl")
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"ts":2,"event":"commit_`)
	f.Close()
	code, s, stderr := runJSON(t, dir)
	if code != 0 || s.Events != 1 || s.Commits != 1 {
		t.Fatalf("exit %d events %d commits %d: %s", code, s.Events, s.Commits, stderr)
	}
}
