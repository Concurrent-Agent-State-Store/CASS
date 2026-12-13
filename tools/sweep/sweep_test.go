package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The repo's experiment files must expand, and to the sizes the plan's
// budget is based on.
func TestRealExperimentFiles(t *testing.T) {
	t.Chdir("../..") // thinkFile paths are relative to the repo root
	for file, want := range map[string]int{
		"config/experiments/e1.json":    54,
		"config/experiments/e2.json":    54,
		"config/experiments/smoke.json": 6,
	} {
		e, err := loadExperiment(file)
		if err != nil {
			t.Fatal(err)
		}
		runs, err := expand(e)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if len(runs) != want {
			t.Errorf("%s: %d runs, want %d", file, len(runs), want)
		}
	}
}

func expandText(t *testing.T, text string) ([]run, error) {
	t.Helper()
	e, err := decodeExperiment([]byte(text))
	if err != nil {
		return nil, err
	}
	return expand(e)
}

func TestExpandOrderNamesAndOverrides(t *testing.T) {
	runs, err := expandText(t, `{"name": "x", "repeats": 2, "strategies": ["occ", "locking"],
		"base": {"agents": 4, "keys": 3, "hotKeyP": 0.5, "think": "1s", "maxCommits": 10, "duration": "1m"},
		"vary": [{"id": "a"}, {"id": "b", "hotKeyP": 0, "agents": 9}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range runs {
		names = append(names, r.Name())
	}
	want := []string{"x-a-occ-r1", "x-a-locking-r1", "x-a-occ-r2", "x-a-locking-r2",
		"x-b-occ-r1", "x-b-locking-r1", "x-b-occ-r2", "x-b-locking-r2"}
	if !slices.Equal(names, want) {
		t.Fatalf("runs %v, want %v", names, want)
	}
	if runs[0].Dir() != "x/a/occ/r1" {
		t.Errorf("dir %q", runs[0].Dir())
	}
	// A vary entry that sets a field to 0 must win over the base.
	b := runs[4].Params
	if b.HotKeyP != 0 || b.Agents != 9 || b.Keys != 3 || b.Think != "1s" {
		t.Errorf("b params %+v: want hotKeyP 0 and agents 9 over the base", b)
	}
}

func TestExpandRejects(t *testing.T) {
	good := `"base": {"agents": 1, "keys": 1, "hotKeyP": 0, "think": "1s", "maxCommits": 1, "duration": "1m"}`
	for _, tc := range []struct{ name, text, want string }{
		{"unknown field in base", `{"name":"x","repeats":1,"strategies":["occ"],"base":{"hotkeyP":1},"vary":[{"id":"a"}]}`, "unknown field"},
		{"unknown field in vary", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a","agent":3}]}`, "unknown field"},
		{"unknown top field", `{"name":"x","repeat":1}`, "unknown field"},
		{"wrong case at top", `{"Name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a"}]}`, "case-sensitive"},
		{"wrong case in vary", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a","hotkeyp":0.9}]}`, "case-sensitive"},
		{"bad name", `{"name":"X Y","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a"}]}`, "name"},
		{"no repeats", `{"name":"x","repeats":0,"strategies":["occ"],` + good + `,"vary":[{"id":"a"}]}`, "repeats"},
		{"bad strategy", `{"name":"x","repeats":1,"strategies":["mvcc"],` + good + `,"vary":[{"id":"a"}]}`, "strategy"},
		{"strategy twice", `{"name":"x","repeats":1,"strategies":["occ","occ"],` + good + `,"vary":[{"id":"a"}]}`, "twice"},
		{"no vary", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[]}`, "vary"},
		{"id twice", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a"},{"id":"a"}]}`, "twice"},
		{"bad id", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"A/b"}]}`, "id"},
		{"think and file", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a","thinkFile":"f"}]}`, "exactly one"},
		{"neither think", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a","think":""}]}`, "exactly one"},
		{"missing think file", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a","think":"","thinkFile":"nope.json"}]}`, "thinkFile"},
		{"negative think", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a","think":"-1s"}]}`, "think"},
		{"hotKeyP above 1", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a","hotKeyP":2}]}`, "hotKeyP"},
		{"no agents", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a","agents":0}]}`, "agents"},
		{"no commits", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a","maxCommits":0}]}`, "maxCommits"},
		{"bad duration", `{"name":"x","repeats":1,"strategies":["occ"],` + good + `,"vary":[{"id":"a","duration":"soon"}]}`, "duration"},
		{"bad reuse", `{"name":"x","repeats":1,"strategies":["occ"],"reuse":"e1-think",` + good + `,"vary":[{"id":"a"}]}`, "reuse"},
	} {
		_, err := expandText(t, tc.text)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err %v, want it to mention %q", tc.name, err, tc.want)
		}
	}
}

func TestDrainFor(t *testing.T) {
	file := filepath.Join(t.TempDir(), "think.json")
	os.WriteFile(file, []byte("[100, 25000, 300]"), 0o644)
	for _, tc := range []struct {
		p    params
		want time.Duration
	}{
		{params{Think: "0s"}, 30 * time.Second},
		{params{Think: "5s"}, 30 * time.Second},
		{params{Think: "30s"}, 90 * time.Second},
		{params{ThinkFile: file}, 75 * time.Second}, // 3 x the longest sample
	} {
		got, err := drainFor(tc.p)
		if err != nil || got != tc.want {
			t.Errorf("%+v: %v %v, want %v", tc.p, got, err, tc.want)
		}
	}
}

func TestWorkloadArgs(t *testing.T) {
	r := &runner{shards: "m.json", metricsPort: 9201}
	ru := run{Experiment: "e", Strategy: "occ", Repeat: 3,
		Params: params{ID: "c", Agents: 2, Keys: 1, HotKeyP: 0.5, ThinkFile: "t.json", MaxCommits: 9, Duration: "1m"}}
	args := strings.Join(r.workloadArgs(ru, "out", 30*time.Second), " ")
	for _, want := range []string{"--seed 3", "--run e-c-occ-r3", "--think-file t.json", "--drain 30s",
		"--hot-key-p 0.5", "--max-commits 9", "--out-dir out", "--metrics-port 9201"} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q lack %q", args, want)
		}
	}
	if strings.Contains(args, "--think ") {
		t.Errorf("args %q set both --think and --think-file", args)
	}
}

func TestFilterRuns(t *testing.T) {
	runs := []run{{Params: params{ID: "a"}}, {Params: params{ID: "b"}}, {Params: params{ID: "a"}}}
	got, err := filterRuns(runs, []string{"a"})
	if err != nil || len(got) != 2 {
		t.Fatalf("got %d runs, %v", len(got), err)
	}
	if _, err := filterRuns(runs, []string{"a", "zzz"}); err == nil {
		t.Error("an unknown id was accepted")
	}
}

func TestParseProcStatAndCPULine(t *testing.T) {
	a, err := parseProcStat("cpu  100 0 100 700 100 0 0 0 0 0\ncpu0 1 2 3 4 5 6 7 8 9 10\n")
	if err != nil {
		t.Fatal(err)
	}
	// 1000 ticks later: 300 busy (100 of them steal), 700 idle or iowait.
	b, err := parseProcStat("cpu  250 0 150 1300 200 0 0 100 0 0\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cpuLine(time.UnixMilli(5000), a, b); got != "5000 30.0 10.0" {
		t.Errorf("cpu line %q, want 30%% busy and 10%% steal", got)
	}
	if _, err := parseProcStat("intr 1 2 3\n"); err == nil {
		t.Error("no cpu line was accepted")
	}
}

// fakes writes stand-in workload, checker and target scripts. The workload
// fails for config "bad", the checker cannot read config "broken" (exit 2)
// and fails baseline runs (exit 1), like the real ones would.
func fakes(t *testing.T) (bin, target, log string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	log = filepath.Join(dir, "target.log")
	write := func(path, body string) {
		if err := os.WriteFile(path, []byte("#!/bin/bash\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(bin, "workload"), `
while [ $# -gt 0 ]; do case $1 in --out-dir) out=$2; shift;; --run) run=$2; shift;; esac; shift; done
echo '{}' > "$out/history-$run-abcd1234.jsonl"
echo "$CASS_INSTANCE_TYPE" > "$out/instance.txt"
case $run in *-bad-*) exit 3;; esac
exit 0
`)
	write(filepath.Join(bin, "checker"), `
while [ $# -gt 0 ]; do case $1 in --run) run=$2; shift;; esac; shift; done
case $run in *-broken-*) echo "checker: cannot read"; exit 2;; *-baseline-*) echo "FAIL: lost updates"; exit 1;; esac
echo "PASS: all good"
`)
	target = filepath.Join(dir, "target.sh")
	write(target, `echo "$*" >> "`+log+`"
case $1 in describe) echo fake.large;; esac
`)
	return bin, target, log
}

func TestSweepRunsResumesAndReportsFailures(t *testing.T) {
	bin, target, log := fakes(t)
	dir := t.TempDir()
	results := filepath.Join(dir, "results")
	exp := filepath.Join(dir, "exp.json")
	os.WriteFile(exp, []byte(`{"name": "t", "repeats": 1, "strategies": ["baseline", "occ"],
		"base": {"agents": 1, "keys": 1, "hotKeyP": 0, "think": "0s", "maxCommits": 1, "duration": "1m"},
		"vary": [{"id": "good"}, {"id": "bad"}, {"id": "broken"}]}`), 0o644)
	shards := "../../config/shards.local.json"
	args := []string{"--bin", bin, "--target", target, "--results", results, "--shards", shards, exp}

	// A folder left by a cut-off sweep, with no DONE: it must be redone.
	stale := filepath.Join(results, "t/good/occ/r1")
	os.MkdirAll(stale, 0o755)
	os.WriteFile(filepath.Join(stale, "leftover.txt"), []byte("x"), 0o644)

	var out bytes.Buffer
	if code := runMain(context.Background(), args, &out, &out); code != 1 {
		t.Fatalf("exit %d, want 1 (some runs fail)\n%s", code, out.String())
	}
	done := func(name string) bool {
		_, err := os.Stat(filepath.Join(results, name, "DONE"))
		return err == nil
	}
	// A baseline run the checker fails is still a finished run.
	for _, name := range []string{"t/good/baseline/r1", "t/good/occ/r1"} {
		if !done(name) {
			t.Errorf("%s has no DONE\n%s", name, out.String())
		}
	}
	for _, name := range []string{"t/bad/baseline/r1", "t/bad/occ/r1", "t/broken/occ/r1"} {
		if done(name) {
			t.Errorf("%s has DONE but should have failed", name)
		}
	}
	if _, err := os.Stat(filepath.Join(stale, "leftover.txt")); err == nil {
		t.Error("the stale run folder was not cleared before the rerun")
	}
	if b, _ := os.ReadFile(filepath.Join(results, "t/good/occ/r1/instance.txt")); strings.TrimSpace(string(b)) != "fake.large" {
		t.Errorf("workload got instance type %q, want the target's describe", b)
	}
	if !strings.Contains(out.String(), "failed: t-bad-occ-r1") || !strings.Contains(out.String(), "failed: t-broken-occ-r1") {
		t.Errorf("failures not listed:\n%s", out.String())
	}
	// Every run resets first, and dump-wals comes after metrics.
	steps, _ := os.ReadFile(log)
	if n := strings.Count(string(steps), "reset "); n != 6 {
		t.Errorf("%d resets, want 6", n)
	}
	if i, j := strings.Index(string(steps), "metrics"), strings.Index(string(steps), "dump-wals"); i < 0 || j < i {
		t.Errorf("metrics must come before dump-wals:\n%s", steps)
	}
	if !strings.HasSuffix(strings.TrimSpace(string(steps)), "stop") {
		t.Errorf("the sweep did not stop the target at the end:\n%s", steps)
	}

	// Second sweep: only the 4 unfinished runs are tried again.
	os.WriteFile(log, nil, 0o644)
	out.Reset()
	runMain(context.Background(), args, &out, &out)
	steps, _ = os.ReadFile(log)
	if n := strings.Count(string(steps), "reset "); n != 4 {
		t.Errorf("second sweep did %d resets, want 4 (the failed runs only)\n%s", n, out.String())
	}
	if !strings.Contains(out.String(), "2 done before") {
		t.Errorf("second sweep summary:\n%s", out.String())
	}
}

func TestSecondSweepIsLockedOut(t *testing.T) {
	bin, target, _ := fakes(t)
	dir := t.TempDir()
	results := filepath.Join(dir, "results")
	exp := filepath.Join(dir, "exp.json")
	os.WriteFile(exp, []byte(`{"name": "t", "repeats": 1, "strategies": ["occ"],
		"base": {"agents": 1, "keys": 1, "hotKeyP": 0, "think": "0s", "maxCommits": 1, "duration": "1m"},
		"vary": [{"id": "a"}]}`), 0o644)
	args := []string{"--bin", bin, "--target", target, "--results", results, "--shards", "../../config/shards.local.json", exp}

	unlock, err := lockResults(results)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := runMain(context.Background(), args, &out, &out); code != 2 || !strings.Contains(out.String(), "another sweep") {
		t.Fatalf("exit %d with the lock held, want 2 and a message\n%s", code, out.String())
	}
	unlock()
	out.Reset()
	if code := runMain(context.Background(), args, &out, &out); code != 0 {
		t.Fatalf("exit %d after unlock\n%s", code, out.String())
	}
	if _, err := os.Stat(filepath.Join(results, ".sweep.lock")); err == nil {
		t.Error("the sweep left its lock behind")
	}
}

func TestDryRunTouchesNothing(t *testing.T) {
	_, target, log := fakes(t)
	dir := t.TempDir()
	exp := filepath.Join(dir, "exp.json")
	os.WriteFile(exp, []byte(`{"name": "t", "repeats": 2, "strategies": ["occ"],
		"base": {"agents": 1, "keys": 1, "hotKeyP": 0, "think": "30s", "maxCommits": 1, "duration": "15m"},
		"vary": [{"id": "a"}]}`), 0o644)
	var out bytes.Buffer
	code := runMain(context.Background(), []string{"--dry-run", "--target", target, "--results", filepath.Join(dir, "r"),
		"--shards", "../../config/shards.local.json", exp}, &out, &out)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
	// 2 runs x (15m + 90s drain).
	if !strings.Contains(out.String(), "2 runs, 2 left; at most 33m0s") {
		t.Errorf("dry run output:\n%s", out.String())
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("dry run called the target")
	}
	if _, err := os.Stat(filepath.Join(dir, "r")); err == nil {
		t.Error("dry run created the results folder")
	}
}
