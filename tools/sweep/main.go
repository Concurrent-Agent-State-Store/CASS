// Command sweep runs one experiment file from config/experiments/ (issue #12):
// every configuration, strategy and repeat, each from empty data dirs, each
// checked with tools/checker. A run's folder gets DONE last, so a sweep that
// was cut off (Learner Lab sessions end after about 4 hours) can be started
// again and only does the runs still missing.
//
// The cluster is driven through a target script (describe, reset, metrics,
// dump-wals, stop), so the same sweep runs on the laptop or on EC2. See
// docs/plan-12-experiments.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
)

const usage = `sweep [flags] <experiment file>

Runs every run of the experiment that is not done yet. Exit 0 when all runs
finished, 1 when some failed (they are listed), 2 on bad input.

  sweep --bin /tmp/cass-bin config/experiments/smoke.json

`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runMain(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func runMain(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sweep", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	target := fs.String("target", "scripts/experiments/target_local.sh", "target script that drives the cluster")
	bin := fs.String("bin", "", "folder with the workload, checker, storage and waldump binaries (required unless --dry-run)")
	shardsPath := fs.String("shards", "config/shards.local.json", "shard map for the workload and the checker")
	results := fs.String("results", "results", "results root; runs go to <results>/<experiment>/<config>/<strategy>/r<n>")
	only := fs.String("only", "", "comma-separated config ids to run; the rest are skipped")
	dryRun := fs.Bool("dry-run", false, "list the runs and the longest the sweep can take, then stop")
	metricsPort := fs.Int("metrics-port", 9201, "workload metrics port (not 9100, which Prometheus scrapes)")
	commit := fs.String("commit", "", "git commit to record in meta.json (the workload machine may have no git checkout)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}

	e, err := loadExperiment(fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, "sweep:", err)
		return 2
	}
	runs, err := expand(e)
	if err != nil {
		fmt.Fprintf(stderr, "sweep: %s: %v\n", fs.Arg(0), err)
		return 2
	}
	if *only != "" {
		runs, err = filterRuns(runs, strings.Split(*only, ","))
		if err != nil {
			fmt.Fprintln(stderr, "sweep:", err)
			return 2
		}
	}
	m, err := shard.Load(*shardsPath)
	if err != nil {
		fmt.Fprintln(stderr, "sweep:", err)
		return 2
	}
	r := &runner{target: *target, bin: *bin, shards: *shardsPath, results: *results,
		commit: *commit, metricsPort: *metricsPort, out: stdout}
	for _, n := range m.Nodes {
		r.nodeIDs = append(r.nodeIDs, n.ID)
	}

	if *dryRun {
		return dryRunReport(stdout, r, runs)
	}
	if *bin == "" {
		fmt.Fprintln(stderr, "sweep: --bin is required")
		return 2
	}
	for _, b := range []string{"workload", "checker"} {
		if _, err := os.Stat(filepath.Join(*bin, b)); err != nil {
			fmt.Fprintf(stderr, "sweep: %v\n", err)
			return 2
		}
	}
	unlock, err := lockResults(*results)
	if err != nil {
		fmt.Fprintln(stderr, "sweep:", err)
		return 2
	}
	defer unlock()
	out, err := exec.CommandContext(ctx, *target, "describe").Output()
	if err != nil {
		fmt.Fprintf(stderr, "sweep: %s describe: %v\n", *target, err)
		return 2
	}
	r.instance = strings.TrimSpace(string(out))

	var failed []string
	doneBefore := 0
	for i, ru := range runs {
		if r.isDone(ru) {
			doneBefore++
			continue
		}
		start := time.Now()
		fmt.Fprintf(stdout, "[%d/%d] %s ... ", i+1, len(runs), ru.Name())
		err := r.do(ctx, ru)
		if ctx.Err() != nil {
			fmt.Fprintln(stdout, "interrupted")
			break
		}
		if err != nil {
			fmt.Fprintf(stdout, "FAILED after %s: %v\n", time.Since(start).Round(time.Second), err)
			failed = append(failed, ru.Name())
			continue
		}
		fmt.Fprintf(stdout, "done in %s (%s)\n", time.Since(start).Round(time.Second), checkerVerdict(r, ru))
	}
	// Stop the nodes even after an interrupt, so the next sweep starts clean.
	_ = r.targetCmd(context.Background(), "", "stop")

	if ctx.Err() != nil {
		fmt.Fprintln(stdout, "sweep interrupted; run it again to do the rest")
		return 130
	}
	fmt.Fprintf(stdout, "%d runs: %d done before, %d done now, %d failed\n",
		len(runs), doneBefore, len(runs)-doneBefore-len(failed), len(failed))
	for _, f := range failed {
		fmt.Fprintln(stdout, "  failed:", f)
	}
	if len(failed) > 0 {
		return 1
	}
	return 0
}

// lockResults stops two sweeps from sharing one results folder (and so one
// cluster): the second one's reset would stop the first one's nodes. The
// lock is a file created only if it does not exist yet. A sweep killed with
// SIGKILL leaves it behind; the error says how to clear it.
func lockResults(results string) (func(), error) {
	if err := os.MkdirAll(results, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(results, ".sweep.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		held, _ := os.ReadFile(path)
		return nil, fmt.Errorf("another sweep holds %s (%s); if none is running, delete the file",
			path, strings.TrimSpace(string(held)))
	}
	fmt.Fprintf(f, "pid %d since %s\n", os.Getpid(), time.Now().Format(time.RFC3339))
	f.Close()
	return func() { os.Remove(path) }, nil
}

// filterRuns keeps the runs of the named configurations.
func filterRuns(runs []run, ids []string) ([]run, error) {
	want := map[string]bool{}
	for _, id := range ids {
		want[strings.TrimSpace(id)] = true
	}
	var out []run
	found := map[string]bool{}
	for _, ru := range runs {
		if want[ru.Params.ID] {
			out = append(out, ru)
			found[ru.Params.ID] = true
		}
	}
	for id := range want {
		if !found[id] {
			return nil, fmt.Errorf("--only: no config %q in this experiment", id)
		}
	}
	return out, nil
}

// dryRunReport lists the runs and the longest the remaining ones can take:
// duration plus drain each. Real runs usually stop earlier at maxCommits.
func dryRunReport(w io.Writer, r *runner, runs []run) int {
	var worst time.Duration
	left := 0
	for _, ru := range runs {
		state := "todo"
		if r.isDone(ru) {
			state = "done"
		} else {
			left++
			dur, _ := time.ParseDuration(ru.Params.Duration)
			drain, err := drainFor(ru.Params)
			if err != nil {
				fmt.Fprintln(w, "sweep:", err)
				return 2
			}
			worst += dur + drain
		}
		fmt.Fprintf(w, "%s  %s\n", state, ru.Name())
	}
	fmt.Fprintf(w, "%d runs, %d left; at most %s if every run hits its time limit\n",
		len(runs), left, worst.Round(time.Minute))
	return 0
}

// checkerVerdict is "checker PASS" or "checker FAIL" from the run's meta.json.
func checkerVerdict(r *runner, ru run) string {
	b, err := os.ReadFile(filepath.Join(r.results, ru.Dir(), "checker.txt"))
	if err != nil {
		return "no checker output"
	}
	if strings.HasPrefix(string(b), "PASS") {
		return "checker PASS"
	}
	return "checker FAIL"
}
