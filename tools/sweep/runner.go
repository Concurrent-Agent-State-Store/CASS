package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/workload"
)

// runner does the runs of one sweep against one target.
type runner struct {
	target      string // target script: describe, reset, metrics, dump-wals, stop
	bin         string // folder with workload, checker, storage, waldump
	shards      string // shard map the workload and checker use
	results     string // results root
	commit      string // git commit recorded in meta.json
	metricsPort int    // workload metrics port
	nodeIDs     []string
	instance    string // from the target's describe
	out         io.Writer
}

// meta is meta.json in every run folder.
type meta struct {
	Run          string    `json:"run"`
	Experiment   string    `json:"experiment"`
	ConfigID     string    `json:"configId"`
	Strategy     string    `json:"strategy"`
	Repeat       int       `json:"repeat"`
	Seed         int       `json:"seed"`
	Params       params    `json:"params"`
	WorkloadArgs []string  `json:"workloadArgs"`
	InstanceType string    `json:"instanceType"`
	GitCommit    string    `json:"gitCommit"`
	Target       string    `json:"target"`
	Start        time.Time `json:"start"`
	End          time.Time `json:"end"`
	WorkloadExit int       `json:"workloadExit"`
	CheckerExit  int       `json:"checkerExit"`
}

// isDone reports whether a run already finished in an earlier sweep.
func (r *runner) isDone(ru run) bool {
	_, err := os.Stat(filepath.Join(r.results, ru.Dir(), "DONE"))
	return err == nil
}

// drainFor is how long in-flight transactions get after the run stops: three
// think times, at least 30 s. The workload's own default is --txn-timeout
// (10 minutes), which would add up to 10 idle minutes to every run.
func drainFor(p params) (time.Duration, error) {
	think := time.Duration(0)
	if p.Think != "" {
		d, err := time.ParseDuration(p.Think)
		if err != nil {
			return 0, err
		}
		think = d
	} else {
		samples, err := workload.LoadThinkFile(p.ThinkFile)
		if err != nil {
			return 0, err
		}
		for _, s := range samples {
			think = max(think, s)
		}
	}
	return max(3*think, 30*time.Second), nil
}

// workloadArgs are the cmd/workload flags for one run.
func (r *runner) workloadArgs(ru run, dir string, drain time.Duration) []string {
	p := ru.Params
	args := []string{
		"--shards", r.shards,
		"--strategy", ru.Strategy,
		"--agents", strconv.Itoa(p.Agents),
		"--keys", strconv.Itoa(p.Keys),
		"--hot-key-p", strconv.FormatFloat(p.HotKeyP, 'g', -1, 64),
		"--max-commits", strconv.Itoa(p.MaxCommits),
		"--duration", p.Duration,
		"--drain", drain.String(),
		"--seed", strconv.Itoa(ru.Repeat),
		"--run", ru.Name(),
		"--out-dir", dir,
		"--metrics-port", strconv.Itoa(r.metricsPort),
	}
	if p.ThinkFile != "" {
		args = append(args, "--think-file", p.ThinkFile)
	} else {
		args = append(args, "--think", p.Think)
	}
	return args
}

// do runs one configuration once. A run folder left by an earlier sweep
// without DONE is removed first. DONE is written only when the workload ran
// and the checker could read its input; a checker that finds a problem
// (baseline losing updates) still counts as a finished run.
func (r *runner) do(ctx context.Context, ru run) error {
	dir := filepath.Join(r.results, ru.Dir())
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	drain, err := drainFor(ru.Params)
	if err != nil {
		return err
	}
	m := meta{
		Run: ru.Name(), Experiment: ru.Experiment, ConfigID: ru.Params.ID, Strategy: ru.Strategy,
		Repeat: ru.Repeat, Seed: ru.Repeat, Params: ru.Params, InstanceType: r.instance,
		GitCommit: r.commit, Target: r.target, Start: time.Now().UTC(), WorkloadExit: -1, CheckerExit: -1,
	}
	m.WorkloadArgs = r.workloadArgs(ru, dir, drain)

	if err := r.targetCmd(ctx, dir, "reset", ru.Strategy); err != nil {
		return err
	}

	// The run can never take longer than its duration plus the drain; a
	// minute on top covers startup and the final reads.
	dur, _ := time.ParseDuration(ru.Params.Duration)
	wctx, cancel := context.WithTimeout(ctx, dur+drain+time.Minute)
	cpuDone := make(chan struct{})
	go sampleCPU(wctx, filepath.Join(dir, "cpu.txt"), 5*time.Second, cpuDone)
	m.WorkloadExit = r.runLogged(wctx, filepath.Join(dir, "workload.log"),
		[]string{"CASS_INSTANCE_TYPE=" + r.instance}, filepath.Join(r.bin, "workload"), m.WorkloadArgs...)
	cancel()
	<-cpuDone
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Metrics first: dump-wals stops the nodes.
	if err := r.targetCmd(ctx, dir, "metrics", dir); err != nil {
		return err
	}
	if err := r.targetCmd(ctx, dir, "dump-wals", dir); err != nil {
		return err
	}
	if m.WorkloadExit == 0 {
		m.CheckerExit = r.checker(ctx, dir, ru)
	}
	m.End = time.Now().UTC()
	if err := writeJSON(filepath.Join(dir, "meta.json"), m); err != nil {
		return err
	}
	if m.WorkloadExit != 0 {
		return fmt.Errorf("workload exited %d, see %s", m.WorkloadExit, filepath.Join(dir, "workload.log"))
	}
	if m.CheckerExit != 0 && m.CheckerExit != 1 {
		return fmt.Errorf("checker exited %d, see %s", m.CheckerExit, filepath.Join(dir, "checker.txt"))
	}
	return os.WriteFile(filepath.Join(dir, "DONE"), []byte(m.End.Format(time.RFC3339)+"\n"), 0o644)
}

// checker runs the #8 checker as text and as JSON and returns its exit code
// (0 pass, 1 a check failed, 2 the input could not be used).
func (r *runner) checker(ctx context.Context, dir string, ru run) int {
	args := []string{"--run", ru.Name(), "--shards", r.shards}
	for _, id := range r.nodeIDs {
		args = append(args, "--wal", id+"="+filepath.Join(dir, "wal-"+id+".jsonl"))
	}
	args = append(args, dir)
	code := r.runLogged(ctx, filepath.Join(dir, "checker.txt"), nil, filepath.Join(r.bin, "checker"), args...)
	r.runLogged(ctx, filepath.Join(dir, "checker.json"), nil, filepath.Join(r.bin, "checker"), append([]string{"--json"}, args...)...)
	return code
}

// targetCmd runs one target command, appending its output to target.log in
// the run folder (or to the sweep output when dir is empty).
func (r *runner) targetCmd(ctx context.Context, dir string, args ...string) error {
	var w io.Writer = r.out
	if dir != "" {
		f, err := os.OpenFile(filepath.Join(dir, "target.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		w = f
	}
	cmd := exec.CommandContext(ctx, r.target, args...)
	cmd.Env = append(os.Environ(), "BIN="+r.bin)
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("target %s: %v (see target.log in the run folder)", args[0], err)
	}
	return nil
}

// runLogged runs a program with its output in a file and returns its exit
// code, or -1 if it could not be started or was killed.
func (r *runner) runLogged(ctx context.Context, logPath string, env []string, prog string, args ...string) int {
	f, err := os.Create(logPath)
	if err != nil {
		fmt.Fprintln(r.out, "sweep:", err)
		return -1
	}
	defer f.Close()
	cmd := exec.CommandContext(ctx, prog, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = f, f
	err = cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exitErr) && exitErr.ExitCode() >= 0:
		return exitErr.ExitCode()
	default:
		fmt.Fprintf(f, "\nsweep: %v\n", err)
		return -1
	}
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}
