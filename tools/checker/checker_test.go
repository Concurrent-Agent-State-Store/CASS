package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
)

// runChecker runs the command and returns its exit code, the JSON report
// (nil if it printed none) and stderr.
func runChecker(t *testing.T, args ...string) (int, *report, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(append([]string{"--json"}, args...), &out, &errOut)
	if out.Len() == 0 {
		return code, nil, errOut.String()
	}
	var r report
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatalf("report is not JSON: %v\n%s", err, out.String())
	}
	return code, &r, errOut.String()
}

func statusOf(r *report, name string) string {
	for _, c := range r.Checks {
		if c.Name == name {
			return c.Status
		}
	}
	return "missing"
}

func noteOf(r *report, name string) int {
	for _, n := range r.Notes {
		if n.Name == name {
			return n.Count
		}
	}
	return -1
}

const (
	cFormat  = "input format"
	cWhole   = "chain is whole"
	cDup     = "no duplicate application"
	cSerial  = "serial order exists"
	cLost    = "no lost updates"
	cPlusOne = "each write is +1"
	cFencing = "fencing never goes back"
	cTruth   = "agents saw the truth"
	cFinal   = "final state agrees"
	cOwner   = "writes belong to their node"
)

// Every testdata case and its expected verdict. Checks not listed may have
// any status; a FAIL in an unlisted check still shows up through the exit code.
func TestCases(t *testing.T) {
	td := func(p string) string { return filepath.Join("testdata", p) }
	pass := map[string]string{cFormat: statusPass, cWhole: statusPass, cDup: statusPass, cSerial: statusPass,
		cLost: statusPass, cPlusOne: statusPass, cTruth: statusPass}
	with := func(over map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range pass {
			m[k] = v
		}
		for k, v := range over {
			m[k] = v
		}
		return m
	}
	for _, tc := range []struct {
		name     string
		args     []string
		wantExit int
		want     map[string]string
		notes    map[string]int
		wantText map[string]string // a phrase each named check's failures must include
	}{
		{"correct with dump", []string{"--run", "r1", "--wal", td("correct/wal-node-1.jsonl"), td("correct")}, 0,
			with(map[string]string{cFinal: statusPass, cFencing: statusSkip, cOwner: statusSkip}), nil, nil},
		{"correct without dump", []string{"--run", "r1", td("correct")}, 0,
			with(map[string]string{cFinal: statusPass}), nil, nil},
		{"lost update", []string{"--run", "r1", "--wal", td("lost-update/wal-node-1.jsonl"), td("lost-update")}, 1,
			with(map[string]string{cSerial: statusFail, cLost: statusFail}), nil, map[string]string{cLost: "final value 1 after 2 commits (1 lost)"}},
		{"duplicate apply", []string{"--run", "r1", "--wal", td("duplicate-apply/wal-node-1.jsonl"), td("duplicate-apply")}, 1,
			map[string]string{cDup: statusFail}, nil, nil},
		{"stale generation in dump", []string{"--run", "r1", "--wal", td("stale-generation/wal-gen.jsonl"), td("stale-generation")}, 1,
			with(map[string]string{cFencing: statusFail}), nil, nil},
		{"stale generation from histories", []string{"--run", "r1", "--wal", td("stale-generation/wal-no-gen.jsonl"), td("stale-generation")}, 1,
			with(map[string]string{cFencing: statusFail}), nil, nil},
		{"locking ok near 2^64", []string{"--run", "r1", "--wal", td("locking-ok/wal-node-1.jsonl"), td("locking-ok")}, 0,
			with(map[string]string{cFencing: statusPass, cFinal: statusPass}), nil, nil},
		{"unknown resolved committed", []string{"--run", "r1", "--wal", td("unknown/wal-committed.jsonl"), td("unknown")}, 0,
			pass, map[string]int{"unknown resolved as committed": 1, "unknown resolved as not committed": 0}, nil},
		{"unknown resolved not committed", []string{"--run", "r1", "--wal", td("unknown/wal-not-committed.jsonl"), td("unknown")}, 0,
			map[string]string{cWhole: statusPass, cTruth: statusPass, cSerial: statusSkip, cPlusOne: statusSkip},
			map[string]int{"unknown resolved as committed": 0, "unknown resolved as not committed": 1}, nil},
		{"retry answered wrong", []string{"--run", "r1", "--wal", td("unknown-retry-wrong/wal-node-1.jsonl"), td("unknown-retry-wrong")}, 1,
			map[string]string{cTruth: statusFail}, nil, map[string]string{cTruth: "was told conflict, but it was applied"}},
		{"truncated last line", []string{"--run", "r1", "--wal", td("truncated/wal-node-1.jsonl"), td("truncated")}, 0,
			pass, map[string]int{"truncated lines skipped": 1}, nil},
		{"unlogged commit", []string{"--run", "r1", "--wal", td("unlogged-commit/wal-node-1.jsonl"), td("unlogged-commit")}, 0,
			pass, map[string]int{"unlogged commits": 1}, nil},
		{"acknowledged write missing", []string{"--run", "r1", "--wal", td("ack-missing/wal-node-1.jsonl"), td("ack-missing")}, 1,
			map[string]string{cTruth: statusFail}, nil, map[string]string{cTruth: "that write is missing"}},
		{"wrong increment", []string{"--run", "r1", "--wal", td("wrong-increment/wal-node-1.jsonl"), td("wrong-increment")}, 1,
			with(map[string]string{cPlusOne: statusFail, cLost: statusFail, cFencing: statusPass}), nil, nil},
		{"final state disagrees", []string{"--run", "r1", "--wal", td("final-disagrees/wal-node-1.jsonl"), td("final-disagrees")}, 1,
			with(map[string]string{cFinal: statusFail}), nil, map[string]string{cFinal: `says "2" at version 1`}},
		{"fallback fills a gap", []string{"--run", "r1", td("fallback-gap")}, 0,
			with(map[string]string{cFinal: statusPass}), map[string]int{"unknown resolved as committed": 1}, nil},
		{"fallback gap unexplained", []string{"--run", "r1", td("fallback-unexplained")}, 1,
			map[string]string{cWhole: statusFail}, nil, nil},
		{"shards with one dump", []string{"--run", "r1", "--shards", td("shards/shards.json"), "--wal", "node-1=" + td("shards/wal-node-1.jsonl"), td("shards")}, 0,
			with(map[string]string{cOwner: statusPass}), map[string]int{"keys checked without a dump": 1}, nil},
		{"shards misrouted write", []string{"--run", "r1", "--shards", td("shards/shards.json"), "--wal", "node-1=" + td("shards/wal-node-1-misrouted.jsonl"), td("shards")}, 1,
			map[string]string{cOwner: statusFail}, nil, nil},
		{"run name prefix not mixed in", []string{"--run", "r1", td("run-names")}, 0, pass, nil, nil},
		{"real LLM baseline run fails", []string{"--run", "llm-baseline", td("llm")}, 1,
			with(map[string]string{cSerial: statusFail, cLost: statusFail}), nil, nil},
		{"real LLM OCC run passes", []string{"--run", "llm-occ", td("llm")}, 0, with(map[string]string{cFinal: statusPass}), nil, nil},
		{"two answers for one requestId", []string{"--run", "r1", "--wal", td("two-answers/wal-node-1.jsonl"), td("two-answers")}, 1,
			map[string]string{cTruth: statusFail}, nil, map[string]string{cTruth: "got different answers"}},
		{"final state above the dump", []string{"--run", "r1", "--wal", td("final-above-dump/wal-node-1.jsonl"), td("final-above-dump")}, 1,
			with(map[string]string{cFinal: statusFail}), nil, map[string]string{cFinal: "but only 1 writes are known"}},
		{"dump out of order", []string{"--run", "r1", "--wal", td("wal-out-of-order/wal-node-1.jsonl"), td("wal-out-of-order")}, 1,
			map[string]string{cWhole: statusFail}, nil, map[string]string{cWhole: "has version 2, expected 1"}},
		{"final state before the last commit", []string{"--run", "r1", td("final-before-last-commit")}, 0,
			map[string]string{cLost: statusSkip, cSerial: statusPass, cFinal: statusPass}, nil, nil},
		{"each serial rule on its own key", []string{"--run", "r1", "--wal", td("serial-broken/wal-node-1.jsonl"), td("serial-broken")}, 1,
			map[string]string{cSerial: statusFail}, nil, map[string]string{cSerial: "key k0 v3: aaaa-t3-a1-c read version 1, not 2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, r, stderr := runChecker(t, tc.args...)
			if r == nil {
				t.Fatalf("no report, exit %d: %s", code, stderr)
			}
			if code != tc.wantExit {
				t.Errorf("exit %d, want %d", code, tc.wantExit)
			}
			for name, want := range tc.want {
				if got := statusOf(r, name); got != want {
					t.Errorf("%s: %s, want %s", name, got, want)
				}
			}
			for name, want := range tc.notes {
				if got := noteOf(r, name); got != want {
					t.Errorf("note %q: %d, want %d", name, got, want)
				}
			}
			for name, want := range tc.wantText {
				if !hasExample(r, name, want) {
					t.Errorf("%s: no failure mentioning %q", name, want)
				}
			}
			if t.Failed() {
				var buf bytes.Buffer
				r.writeText(&buf)
				t.Log("\n" + buf.String())
			}
		})
	}
}

func hasExample(r *report, check, text string) bool {
	for _, c := range r.Checks {
		if c.Name != check {
			continue
		}
		for _, ex := range c.Examples {
			if strings.Contains(ex, text) {
				return true
			}
		}
	}
	return false
}

// Each serial-order rule fails its own key, so disabling any one rule
// changes the failure list.
func TestSerialRulesEachFire(t *testing.T) {
	_, r, _ := runChecker(t, "--run", "r1", "--wal", "testdata/serial-broken/wal-node-1.jsonl", "testdata/serial-broken")
	for _, want := range []string{
		`key k0 v3: aaaa-t3-a1-c read version 1, not 2`,
		`key k1 v2: aaaa-t5-a1-c read "7", but version 1 holds "1"`,
		`key k2 v1: aaaa-t6-a1-c proposed "1", but "9" was written`,
	} {
		if !hasExample(r, cSerial, want) {
			t.Errorf("missing serial failure %q", want)
		}
	}
	for _, c := range r.Checks {
		if c.Name == cSerial && c.Failures != 3 {
			t.Errorf("serial failures %d, want 3: %q", c.Failures, c.Examples)
		}
	}
}

// The counts come out of the correct run exactly.
func TestCounts(t *testing.T) {
	_, r, _ := runChecker(t, "--run", "r1", "--wal", "testdata/correct/wal-node-1.jsonl", "testdata/correct")
	want := counts{Committed: 3, Conflicts: 1, Done: 4, WastedMs: 10, WaitMs: 5, UnavailableMs: 7}
	if r.Counts == nil || *r.Counts != want {
		t.Fatalf("counts %+v, want %+v", r.Counts, want)
	}
	if r.Files != 2 || r.Dumps != 1 || r.Keys != 2 || r.Strategy != "occ" {
		t.Fatalf("report header %+v", r)
	}
}

// The workload generator repeats a transaction's total wastedMs on txn_done.
// That time was already counted on the failed attempt, so it is not added again.
func TestWastedNotCountedTwice(t *testing.T) {
	l := goodLines()
	conflict := line("occ", 1, api.EventCommitConflict, plus(attemptFields(1, "", 0, "1"),
		"attemptId", "abcd-t1-a0", "requestId", "abcd-t1-a0-c", "result", "conflict", "wastedMs", 40))
	invoke := plus(conflict, "event", api.EventCommitInvoke, "result", nil, "wastedMs", 0)
	l[3]["wastedMs"] = 40
	lines := append([]map[string]any{l[0], invoke, conflict}, l[1:]...)
	p := writeFile(t, t.TempDir(), "history-r1-abcd.jsonl", marshal(lines))
	code, r, stderr := runChecker(t, p)
	if code != 0 || r == nil {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if r.Counts.WastedMs != 40 {
		t.Fatalf("wastedMs %d, want 40", r.Counts.WastedMs)
	}
}

func TestInputErrorsExit2(t *testing.T) {
	dir := t.TempDir()
	copy1 := writeFile(t, t.TempDir(), "history-r1-abcd.jsonl", marshal(goodLines()))
	copy2 := writeFile(t, t.TempDir(), "history-r1-abcd.jsonl", marshal(goodLines()))
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"no arguments", nil},
		{"dir without --run", []string{"testdata/correct"}},
		{"run matches nothing", []string{"--run", "nope", "testdata/correct"}},
		{"missing file", []string{filepath.Join(dir, "history-r1-abcd.jsonl")}},
		{"file name not a history name", []string{"testdata/correct/wal-node-1.jsonl"}},
		{"--wal without node under --shards", []string{"--run", "r1", "--shards", "testdata/shards/shards.json", "--wal", "testdata/shards/wal-node-1.jsonl", "testdata/shards"}},
		{"--wal node not in map", []string{"--run", "r1", "--shards", "testdata/shards/shards.json", "--wal", "node-9=testdata/shards/wal-node-1.jsonl", "testdata/shards"}},
		{"same node twice", []string{"--run", "r1", "--wal", "n=testdata/correct/wal-node-1.jsonl", "--wal", "n=testdata/correct/wal-node-1.jsonl", "testdata/correct"}},
		{"--validate-only with --wal", []string{"--validate-only", "--run", "r1", "--wal", "testdata/correct/wal-node-1.jsonl", "testdata/correct"}},
		{"missing dump", []string{"--run", "r1", "--wal", filepath.Join(dir, "nope.jsonl"), "testdata/correct"}},
		{"unknown flag", []string{"--nope"}},
		{"same clientId in two files", []string{copy1, copy2}},
		{"flag after the files", []string{"testdata/correct", "--run", "r1"}},
	} {
		code, r, stderr := runChecker(t, tc.args...)
		if code != 2 {
			t.Errorf("%s: exit %d, want 2", tc.name, code)
		}
		if tc.name == "flag after the files" && !strings.Contains(stderr, "flags must come before the files") {
			t.Errorf("flag after the files: stderr %q", stderr)
		}
		// Flag parse errors happen before there is anything to report.
		if tc.name != "unknown flag" && (r == nil || r.Error == "" || r.Pass) {
			t.Errorf("%s: --json printed no error object", tc.name)
		}
	}
}

// goodLines is a valid OCC history for clientId abcd: one committed attempt.
func goodLines() []map[string]any {
	ev := func(name string, over map[string]any) map[string]any {
		m := map[string]any{"ts": 1, "event": name, "txnId": "abcd-t1", "attemptId": "abcd-t1-a1", "agentId": "abcd-agent-1",
			"requestId": nil, "strategy": "occ", "key": "k0", "readValue": nil, "readVersion": nil, "proposedValue": nil,
			"committedVersion": nil, "leaseId": nil, "fencingGeneration": nil, "result": nil,
			"thinkMs": 0, "wastedMs": 0, "waitMs": 0, "unavailableMs": 0}
		for k, v := range over {
			m[k] = v
		}
		return m
	}
	commit := map[string]any{"requestId": "abcd-t1-a1-c", "readValue": "", "readVersion": 0, "proposedValue": "1"}
	ok := map[string]any{"committedVersion": 1, "result": "committed"}
	for k, v := range commit {
		ok[k] = v
	}
	return []map[string]any{
		ev("read_ok", map[string]any{"readValue": "", "readVersion": 0}),
		ev("commit_invoke", commit),
		ev("commit_ok", ok),
		ev("txn_done", map[string]any{"waitMs": 3}),
		ev("final_state", map[string]any{"txnId": nil, "attemptId": nil, "agentId": nil, "readValue": "1", "readVersion": 1}),
	}
}

func marshal(lines []map[string]any) string {
	var b strings.Builder
	for _, l := range lines {
		j, _ := json.Marshal(l)
		b.Write(j)
		b.WriteByte('\n')
	}
	return b.String()
}

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// Each rule in the plan's validation list, on a small file. The good file
// passes; each broken one fails --validate-only with a message naming the problem.
func TestValidateOnly(t *testing.T) {
	good := marshal(goodLines())
	edit := func(i int, f func(m map[string]any)) string {
		l := goodLines()
		f(l[i])
		return marshal(l)
	}
	set := func(i int, k string, v any) string { return edit(i, func(m map[string]any) { m[k] = v }) }
	for _, tc := range []struct {
		name, body, wantErr string
	}{
		{"good", good, ""},
		{"crlf line endings", strings.ReplaceAll(good, "\n", "\r\n"), ""},
		{"last line without newline is kept", strings.TrimSuffix(good, "\n"), ""},
		{"empty file", "", "no events in any history file"},
		{"field in wrong case", strings.Replace(good, `"txnId"`, `"TxnId"`, 1), `unknown field "TxnId"`},
		{"duplicate field", strings.Replace(good, `"key":"k0"`, `"key":"k0","key":"k1"`, 1), `appears twice`},
		{"missing field", edit(0, func(m map[string]any) { delete(m, "leaseId") }), `missing field "leaseId"`},
		{"unknown field", set(0, "extra", 1), `unknown field "extra"`},
		{"data after object", strings.Replace(good, "}\n", "} x\n", 1), "after top-level value"},
		{"byte order mark", "\xef\xbb\xbf" + good, "not a JSON object"},
		{"blank line in the middle", strings.Replace(good, "\n", "\n\n", 1), "not a JSON object"},
		{"negative version", set(0, "readVersion", -1), "cannot unmarshal"},
		{"unknown event", set(0, "event", "commit_maybe"), "unknown event"},
		{"unknown strategy", set(0, "strategy", "mvcc"), "unknown strategy"},
		{"mixed strategies", set(4, "strategy", "baseline"), "but the run uses"},
		{"invalid key", set(0, "key", "a/b"), "invalid key"},
		{"negative duration", set(0, "thinkMs", -5), "is negative or too large"},
		{"waitMs outside txn end", set(0, "waitMs", 4), "only set on txn_done"},
		{"txnId from another client", set(0, "txnId", "ffff-t1"), "does not start with the file's clientId"},
		{"bad agentId", set(0, "agentId", "abcd-a1"), "is not <clientId>-agent-<n>"},
		{"attemptId not under txn", set(0, "attemptId", "abcd-t2-a1"), "is not <txnId>-a<n>"},
		{"requestId not attempt-c", set(1, "requestId", "abcd-t1-a1-x"), "is not <attemptId>-c"},
		{"read_ok without version", set(0, "readVersion", nil), "read_ok needs readVersion"},
		{"commit_ok without version", set(2, "committedVersion", nil), "needs committedVersion"},
		{"commit_ok at version 0", set(2, "committedVersion", 0), "needs committedVersion"},
		{"commit_ok wrong result", set(2, "result", "conflict"), `needs result "committed"`},
		{"txn event without ids", set(3, "agentId", nil), "needs txnId and agentId"},
		{"value at version 0", set(0, "readValue", "3"), "at version 0"},
		{"outcome before invoke", marshal(append(goodLines()[2:3], goodLines()...)), "comes before its commit_invoke"},
		{"requestId changes value", set(2, "proposedValue", "9"), `has proposedValue "9"`},
		{"conflict under baseline", func() string {
			l := goodLines()
			for _, m := range l {
				m["strategy"] = "baseline"
			}
			l[2]["event"], l[2]["result"], l[2]["committedVersion"] = "commit_conflict", "conflict", nil
			return marshal(l)
		}(), "only happens under occ"},
		{"lease event under occ", set(0, "event", "lease_held"), "only happens under locking"},
		{"null duration", set(0, "thinkMs", nil), `field "thinkMs" is null`},
		{"duration past the cap", set(0, "thinkMs", int64(1)<<50), "is negative or too large"},
		{"null ts", set(0, "ts", nil), `field "ts" is null`},
		{"result on txn_done", set(3, "result", "committed"), ""},
		{"wrong result on txn_done", set(3, "result", "conflict"), `txn_done needs result "committed"`},
		{"committedVersion on txn_done", set(3, "committedVersion", 1), ""},
		{"txn_done committedVersion differs", set(3, "committedVersion", 2), "but the commit_ok said 1"},
		{"txn_done committedVersion with no commit_ok", func() string {
			l := goodLines()
			l[3]["committedVersion"] = 1
			return marshal(append(l[:2], l[3:]...))
		}(), "has no commit_ok before it"},
		{"reason on txn_abandoned", edit(3, func(m map[string]any) {
			m["event"], m["result"] = "txn_abandoned", "agent crashed"
		}), ""},
		{"result on read_invoke", edit(0, func(m map[string]any) {
			m["event"], m["result"] = "read_invoke", "ok"
		}), "read_invoke never carries a result"},
		{"commit_invoke without readVersion", set(1, "readVersion", nil), "commit_invoke needs readVersion"},
		{"commit_ok without read fields", edit(2, func(m map[string]any) {
			m["readValue"], m["readVersion"] = nil, nil
		}), ""},
		{"commit_unknown without read fields", func() string {
			l := goodLines()
			unknown := map[string]any{}
			for k, v := range l[1] {
				unknown[k] = v
			}
			unknown["event"], unknown["readValue"], unknown["readVersion"] = "commit_unknown", nil, nil
			return marshal(append(l[:2], append([]map[string]any{unknown}, l[2:]...)...))
		}(), ""},
		{"locking commit_ok without its lease", func() string {
			l := goodLines()
			for _, m := range l {
				m["strategy"] = "locking"
			}
			l[1]["leaseId"], l[1]["fencingGeneration"] = "L1", 4294967297
			l[2]["readValue"], l[2]["readVersion"] = nil, nil
			return marshal(l)
		}(), ""},
		{"locking commit_ok with a different lease", func() string {
			l := goodLines()
			for _, m := range l {
				m["strategy"] = "locking"
			}
			l[1]["leaseId"], l[1]["fencingGeneration"] = "L1", 4294967297
			l[2]["leaseId"] = "L2"
			return marshal(l)
		}(), `has leaseId "L2"`},
		{"committedVersion on commit_invoke", set(1, "committedVersion", 1), "committedVersion is only set on commit_ok and txn_done"},
		{"lease fields under occ", set(1, "leaseId", "L1"), "only set under locking"},
		{"locking commit without its lease", func() string {
			l := goodLines()
			for _, m := range l {
				m["strategy"] = "locking"
			}
			return marshal(l)
		}(), "commit_invoke needs fencingGeneration"},
		{"requestId field first set on a later event", func() string {
			l := goodLines()
			l[0]["requestId"] = "abcd-t1-a1-c"
			l[2]["proposedValue"] = "2"
			return marshal(l)
		}(), `has proposedValue "2"`},
		{"complete last line with a bad field", strings.TrimSuffix(strings.Replace(good, `"event":"final_state"`, `"event":"final_state","note":1`, 1), "\n"), `unknown field "note"`},
		{"lines ending in carriage returns only", strings.ReplaceAll(good, "\n", "\r"), "after top-level value"},
		{"escaped quotes in a value", set(0, "proposedValue", `a":"b\\`), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeFile(t, t.TempDir(), "history-r1-abcd.jsonl", tc.body)
			code, r, stderr := runChecker(t, "--validate-only", p)
			if r == nil {
				t.Fatalf("no report, exit %d: %s", code, stderr)
			}
			if r.Counts != nil {
				t.Errorf("--validate-only printed counts it never computed")
			}
			if tc.wantErr == "" {
				if code != 0 {
					t.Fatalf("exit %d, want 0: %+v", code, r.Checks[0].Examples)
				}
				return
			}
			if code != 1 {
				t.Fatalf("exit %d, want 1", code)
			}
			found := false
			for _, ex := range r.Checks[0].Examples {
				found = found || strings.Contains(ex, tc.wantErr)
			}
			if !found {
				t.Fatalf("no error containing %q in %q", tc.wantErr, r.Checks[0].Examples)
			}
		})
	}
}

// line builds one history event for clientId abcd under strategy, txn n,
// attempt 1, on key k0. over sets the event's own fields.
func line(strategy string, n int, name string, over map[string]any) map[string]any {
	txn := fmt.Sprintf("abcd-t%d", n)
	m := map[string]any{"ts": 1, "event": name, "txnId": txn, "attemptId": txn + "-a1", "agentId": "abcd-agent-1",
		"requestId": nil, "strategy": strategy, "key": "k0", "readValue": nil, "readVersion": nil, "proposedValue": nil,
		"committedVersion": nil, "leaseId": nil, "fencingGeneration": nil, "result": nil,
		"thinkMs": 0, "wastedMs": 0, "waitMs": 0, "unavailableMs": 0}
	if name == api.EventFinalState {
		m["txnId"], m["attemptId"], m["agentId"] = nil, nil, nil
	}
	for k, v := range over {
		m[k] = v
	}
	return m
}

// attemptFields are the fields every event of txn n's commit carries.
func attemptFields(n int, readValue string, readVersion int, proposed string) map[string]any {
	return map[string]any{"requestId": fmt.Sprintf("abcd-t%d-a1-c", n), "readValue": readValue,
		"readVersion": readVersion, "proposedValue": proposed}
}

func plus(m map[string]any, kv ...any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

func walLineJSON(version int, value, req string) string {
	return fmt.Sprintf(`{"key":"k0","value":%q,"version":%d,"requestId":%q,"result":"committed","fencingGeneration":null}`+"\n", value, version, req)
}

// Cases found by the reviews. Each broke an earlier version of the checker.
func TestReviewFindings(t *testing.T) {
	a1 := attemptFields(1, "", 0, "1")
	for _, tc := range []struct {
		name     string
		lines    []map[string]any
		wal      string // dump contents, or "" for no dump
		wantExit int
		check    string // a check that must FAIL, or a note when wantNote is set
		text     string // phrase in that check's failures, or "" for a PASS case
	}{
		{"final_state lower than a version the file saw", []map[string]any{
			line("occ", 1, "commit_invoke", a1),
			line("occ", 1, "commit_ok", plus(a1, "committedVersion", 1, "result", "committed")),
			line("occ", 0, "final_state", map[string]any{"readValue": "", "readVersion": 0}),
		}, "", 1, cFinal, "the same file saw version 1 earlier"},
		{"commit_ok without a version does not crash", []map[string]any{
			line("occ", 1, "commit_invoke", a1),
			line("occ", 1, "commit_ok", plus(a1, "result", "committed")),
		}, "", 1, cFormat, "needs committedVersion"},
		{"commit_ok at version 0 does not crash", []map[string]any{
			line("occ", 1, "commit_invoke", a1),
			line("occ", 1, "commit_ok", plus(a1, "committedVersion", 0, "result", "committed")),
		}, walLineJSON(1, "1", "abcd-t1-a1-c"), 1, cFormat, "needs committedVersion"},
		{"two different no answers", []map[string]any{
			line("occ", 1, "commit_invoke", a1),
			line("occ", 1, "commit_unknown", a1),
			line("occ", 1, "commit_invoke", a1),
			line("occ", 1, "commit_conflict", plus(a1, "result", "conflict")),
			line("occ", 1, "commit_invoke", a1),
			line("occ", 1, "commit_rejected", plus(a1, "result", "rejected")),
		}, "", 1, cTruth, "got different answers"},
		{"write applied after the agent gave up without unknown", []map[string]any{
			line("occ", 1, "commit_invoke", a1),
			line("occ", 1, "txn_abandoned", a1),
			line("occ", 0, "final_state", map[string]any{"readValue": "1", "readVersion": 1}),
		}, walLineJSON(1, "1", "abcd-t1-a1-c"), 1, cTruth, "went on without an answer"},
		{"same, without a dump the attempt cannot fill the gap", []map[string]any{
			line("occ", 1, "commit_invoke", a1),
			line("occ", 1, "txn_abandoned", a1),
			line("occ", 0, "final_state", map[string]any{"readValue": "1", "readVersion": 1}),
		}, "", 1, cWhole, "version 1 is missing"},
		{"final value above the number of commits", []map[string]any{
			line("occ", 0, "final_state", map[string]any{"readValue": "3", "readVersion": 1}),
		}, walLineJSON(1, "3", "ffff-t1-a1-c"), 1, cLost, "above the 1 commits"},
		{"told a version the dump does not have", []map[string]any{
			line("occ", 1, "commit_invoke", a1),
			line("occ", 1, "commit_ok", plus(a1, "committedVersion", 2, "result", "committed")),
		}, walLineJSON(1, "1", "abcd-t1-a1-c"), 1, cTruth, `was told committed "1" at version 2`},
		{"same answer twice is one answer", []map[string]any{
			line("occ", 1, "commit_invoke", a1),
			line("occ", 1, "commit_unknown", a1),
			line("occ", 1, "commit_invoke", a1),
			line("occ", 1, "commit_ok", plus(a1, "committedVersion", 1, "result", "committed")),
			line("occ", 1, "commit_invoke", a1),
			line("occ", 1, "commit_ok", plus(a1, "committedVersion", 1, "result", "committed")),
		}, walLineJSON(1, "1", "abcd-t1-a1-c"), 0, "", ""},
		{"empty requestId in the dump", []map[string]any{
			line("occ", 0, "final_state", map[string]any{"readValue": "", "readVersion": 0}),
		}, walLineJSON(1, "1", ""), 1, cFormat, "empty requestId"},
		{"null value in the dump", []map[string]any{
			line("occ", 0, "final_state", map[string]any{"readValue": "", "readVersion": 0}),
		}, `{"key":"k0","value":null,"version":1,"requestId":"r","result":"committed","fencingGeneration":null}` + "\n", 1, cFormat, `field "value" is null`},
		// Program order, not requestId order: t10 sorts before t2 as a string.
		{"baseline gaps filled in program order", []map[string]any{
			line("baseline", 1, "commit_invoke", a1),
			line("baseline", 1, "commit_ok", plus(a1, "committedVersion", 1, "result", "committed")),
			line("baseline", 2, "commit_invoke", attemptFields(2, "1", 1, "2")),
			line("baseline", 2, "commit_unknown", attemptFields(2, "1", 1, "2")),
			line("baseline", 10, "commit_invoke", attemptFields(10, "2", 2, "3")),
			line("baseline", 10, "commit_unknown", attemptFields(10, "2", 2, "3")),
			line("baseline", 0, "final_state", map[string]any{"readValue": "3", "readVersion": 3}),
		}, "", 0, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			args := []string{writeFile(t, dir, "history-r1-abcd.jsonl", marshal(tc.lines))}
			if tc.wal != "" {
				args = append([]string{"--wal", writeFile(t, dir, "wal.jsonl", tc.wal)}, args...)
			}
			code, r, stderr := runChecker(t, args...)
			if r == nil || code != tc.wantExit {
				t.Fatalf("exit %d, want %d: %s", code, tc.wantExit, stderr)
			}
			if tc.check != "" && !hasExample(r, tc.check, tc.text) {
				var buf bytes.Buffer
				r.writeText(&buf)
				t.Fatalf("%s has no failure mentioning %q\n%s", tc.check, tc.text, buf.String())
			}
		})
	}
}

// An empty file next to a good one is fine (an agent that died at once);
// a run with no events at all is not.
func TestEmptyFiles(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "history-r1-abcd.jsonl", marshal(goodLines()))
	writeFile(t, dir, "history-r1-beef.jsonl", "")
	if code, _, _ := runChecker(t, "--run", "r1", dir); code != 0 {
		t.Errorf("good file plus empty file: exit %d, want 0", code)
	}
	if code, _, _ := runChecker(t, filepath.Join(dir, "history-r1-beef.jsonl")); code != 1 {
		t.Errorf("only an empty file: exit %d, want 1", code)
	}
}

// A locking write with no generation anywhere is reported, and a key with
// no final_state says why the final check was skipped.
func TestSkipReasonsAndNoGeneration(t *testing.T) {
	dir := t.TempDir()
	h := writeFile(t, dir, "history-r1-abcd.jsonl", marshal([]map[string]any{
		line("locking", 0, "final_state", map[string]any{"key": "k1", "readValue": "", "readVersion": 0}),
	}))
	w := writeFile(t, dir, "wal.jsonl", walLineJSON(1, "1", "ffff-t1-a1-c"))
	code, r, _ := runChecker(t, "--wal", w, h)
	if code != 0 || noteOf(r, "locking writes with no fencing generation") != 1 || noteOf(r, "writes with no history") != 1 {
		t.Fatalf("exit %d, notes %+v", code, r.Notes)
	}
	for _, c := range r.Checks {
		if c.Name == cFinal && !strings.Contains(c.Note, "no final_state for the key (1 key(s))") {
			t.Fatalf("final check note %q", c.Note)
		}
	}
}

// A bad line in a full run fails the format check and does not stop the run.
func TestBadLineDoesNotStopRun(t *testing.T) {
	body := strings.Replace(marshal(goodLines()), "\n", "\n{oops\n", 1)
	p := writeFile(t, t.TempDir(), "history-r1-abcd.jsonl", body)
	code, r, _ := runChecker(t, p)
	if code != 1 || statusOf(r, cFormat) != statusFail || statusOf(r, cLost) != statusPass {
		t.Fatalf("exit %d, format %s, lost %s", code, statusOf(r, cFormat), statusOf(r, cLost))
	}
}

func TestDecodeStrictReadsUint64Exactly(t *testing.T) {
	var w api.WALEntry
	line := `{"key":"k","value":"v","version":18446744073709551615,"requestId":"r","result":"committed","fencingGeneration":18446744073709551614}`
	if err := decodeStrict([]byte(line), walFields, walNotNull, &w); err != nil {
		t.Fatal(err)
	}
	if w.Version != 1<<64-1 || *w.FencingGeneration != 1<<64-2 {
		t.Fatalf("got %d and %d", w.Version, *w.FencingGeneration)
	}
}

func TestWALResultMustBeCommitted(t *testing.T) {
	dir := t.TempDir()
	h := writeFile(t, dir, "history-r1-abcd.jsonl", marshal(goodLines()))
	wal := writeFile(t, dir, "wal.jsonl", `{"key":"k0","value":"1","version":1,"requestId":"abcd-t1-a1-c","result":"conflict","fencingGeneration":null}`+"\n")
	code, r, _ := runChecker(t, "--wal", wal, h)
	if code != 1 || statusOf(r, cFormat) != statusFail {
		t.Fatalf("exit %d, format %s", code, statusOf(r, cFormat))
	}
}

// A huge version must fail fast, not grow a chain of 2^64 entries. If it
// did not, go test's own timeout would stop this test.
func TestHugeVersionsFailFast(t *testing.T) {
	dir := t.TempDir()
	big := "18446744073709551615"
	h := writeFile(t, dir, "history-r1-abcd.jsonl", marshal(goodLines()))
	hugeOK := writeFile(t, dir, "history-r2-abcd.jsonl", strings.Replace(marshal(goodLines()), `"committedVersion":1`, `"committedVersion":`+big, 1))
	hugeFinal := writeFile(t, dir, "history-r3-abcd.jsonl", strings.Replace(marshal(goodLines()), `"readValue":"1","readVersion":1`, `"readValue":"1","readVersion":`+big, 1))
	wal := writeFile(t, dir, "wal.jsonl", `{"key":"k0","value":"1","version":`+big+`,"requestId":"abcd-t1-a1-c","result":"committed","fencingGeneration":null}`+"\n")
	for name, args := range map[string][]string{
		"dump version":          {"--wal", wal, h},
		"committedVersion":      {hugeOK},
		"final_state version":   {hugeFinal},
		"final_state with dump": {"--wal", wal, hugeFinal},
	} {
		if code, _, _ := runChecker(t, args...); code != 1 {
			t.Errorf("%s: exit %d, want 1", name, code)
		}
	}
}

// Building chains must not scan every line once per key.
func TestManyKeysStaysFast(t *testing.T) {
	dir := t.TempDir()
	var hist, wal strings.Builder
	const keys = 20000
	for i := 1; i <= keys; i++ {
		ids := fmt.Sprintf(`"txnId":"abcd-t%d","attemptId":"abcd-t%d-a1","agentId":"abcd-agent-1","requestId":"abcd-t%d-a1-c"`, i, i, i)
		body := fmt.Sprintf(`"strategy":"occ","key":"k%d","readValue":"","readVersion":0,"proposedValue":"1","leaseId":null,"fencingGeneration":null,"thinkMs":0,"wastedMs":0,"waitMs":0,"unavailableMs":0`, i)
		fmt.Fprintf(&hist, `{"ts":1,"event":"commit_invoke",%s,%s,"committedVersion":null,"result":null}`+"\n", ids, body)
		fmt.Fprintf(&hist, `{"ts":1,"event":"commit_ok",%s,%s,"committedVersion":1,"result":"committed"}`+"\n", ids, body)
		fmt.Fprintf(&wal, `{"key":"k%d","value":"1","version":1,"requestId":"abcd-t%d-a1-c","result":"committed","fencingGeneration":null}`+"\n", i, i)
	}
	h := writeFile(t, dir, "history-r1-abcd.jsonl", hist.String())
	w := writeFile(t, dir, "wal.jsonl", wal.String())
	for _, args := range [][]string{{"--wal", w, h}, {h}} {
		start := time.Now()
		code, r, stderr := runChecker(t, args...)
		if code != 0 || r.Keys != keys {
			t.Fatalf("%v: exit %d keys %d: %s", args, code, r.Keys, stderr)
		}
		if took := time.Since(start); took > time.Minute {
			t.Fatalf("%v: %d keys took %v", args, keys, took)
		}
	}
}

func TestCounter(t *testing.T) {
	for s, want := range map[string]bool{"": true, "0": true, "45": true, "-1": false, "05": false, "+5": false, " 5": false, "x": false, "1.0": false} {
		if _, ok := counter(s); ok != want {
			t.Errorf("counter(%q) ok=%v, want %v", s, ok, want)
		}
	}
}

func TestParseWALFlag(t *testing.T) {
	for in, want := range map[string][2]string{
		"node-1=a.jsonl":  {"node-1", "a.jsonl"},
		"a.jsonl":         {"", "a.jsonl"},
		"./dir/a=b.jsonl": {"", "./dir/a=b.jsonl"},
		"=a.jsonl":        {"", "=a.jsonl"},
		"n=dir/x=y.jsonl": {"n", "dir/x=y.jsonl"},
	} {
		node, path := parseWALFlag(in)
		if node != want[0] || path != want[1] {
			t.Errorf("%q: got %q %q, want %q %q", in, node, path, want[0], want[1])
		}
	}
}

// The same file passed directly and through its dir is read once.
func TestSameFileReadOnce(t *testing.T) {
	_, r, _ := runChecker(t, "--run", "r1", "testdata/unlogged-commit", "testdata/unlogged-commit/history-r1-aaaa.jsonl")
	if r.Files != 1 {
		t.Fatalf("read %d files, want 1", r.Files)
	}
}

// Issue #8: a 100,000-event history in under a minute. Each transaction
// loses one OCC race (attempt a1) and then commits (attempt a2).
func TestHundredThousandEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	dir := t.TempDir()
	var hist, wal strings.Builder
	const keys, txns = 10, 17000 // 6 events per txn
	version := make([]int, keys)
	for i := 1; i <= txns; i++ {
		k := i % keys
		key := fmt.Sprintf("k%d", k)
		read, next := version[k], version[k]+1
		readValue := ""
		if read > 0 {
			readValue = fmt.Sprint(read)
		}
		line := func(event string, attempt int, req, committed, result string) {
			txn := fmt.Sprintf("abcd-t%d", i)
			fmt.Fprintf(&hist, `{"ts":1,"event":"%s","txnId":"%s","attemptId":"%s-a%d","agentId":"abcd-agent-%d","requestId":%s,`+
				`"strategy":"occ","key":"%s","readValue":"%s","readVersion":%d,"proposedValue":"%d","committedVersion":%s,`+
				`"leaseId":null,"fencingGeneration":null,"result":%s,"thinkMs":5,"wastedMs":0,"waitMs":0,"unavailableMs":0}`+"\n",
				event, txn, txn, attempt, i%100, req, key, readValue, read, next, committed, result)
		}
		req1 := fmt.Sprintf(`"abcd-t%d-a1-c"`, i)
		req2 := fmt.Sprintf(`"abcd-t%d-a2-c"`, i)
		line("commit_invoke", 1, req1, "null", "null")
		line("commit_conflict", 1, req1, "null", `"conflict"`)
		line("commit_invoke", 2, req2, "null", "null")
		line("commit_ok", 2, req2, fmt.Sprint(next), `"committed"`)
		line("txn_done", 2, req2, "null", "null")
		line("read_ok", 2, "null", "null", "null")
		fmt.Fprintf(&wal, `{"key":"%s","value":"%d","version":%d,"requestId":%s,"result":"committed","fencingGeneration":null}`+"\n", key, next, next, req2)
		version[k] = next
	}
	h := writeFile(t, dir, "history-big-abcd.jsonl", hist.String())
	w := writeFile(t, dir, "wal.jsonl", wal.String())
	start := time.Now()
	code, r, stderr := runChecker(t, "--wal", w, h)
	took := time.Since(start)
	t.Logf("%d events checked in %v", r.Events, took)
	if r.Events != 6*txns || r.Counts.Committed != txns || r.Counts.Conflicts != txns {
		t.Fatalf("events %d committed %d: %s", r.Events, r.Counts.Committed, stderr)
	}
	if code != 0 || took > time.Minute {
		var buf bytes.Buffer
		r.writeText(&buf)
		t.Fatalf("exit %d after %v\n%s", code, took, buf.String())
	}
}
