// plots aggregates CASS experiment results into one CSV per experiment and one
// SVG per metric. Reads history-*.jsonl and run-*.json from a results tree.
//
// Thin version (issue #12 step 1): throughput only. Grows to cover latency,
// conflicts, waits, fairness and lost updates in step 6.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type event struct {
	TS    int64  `json:"ts"`
	Event string `json:"event"`
}

// runCfg mirrors the fields of internal/workload.Cfg we need. Note that
// fields named "thinkMs" / "leaseTtlMs" in the serialized run config are
// time.Duration values in nanoseconds (Go's default JSON encoding), not
// milliseconds despite the name. Convert on read.
type runCfg struct {
	Strategy      string  `json:"strategy"`
	Agents        int     `json:"agents"`
	Keys          int     `json:"keys"`
	HotKeyP       float64 `json:"hotKeyP"`
	ThinkNs       int64   `json:"thinkMs"`
	// A trace-driven run carries thinkMs=0 and names a file instead, so the
	// file is what distinguishes it from a genuine zero-think run.
	ThinkFile     string  `json:"thinkFile"`
	LeaseTTLNs    int64   `json:"leaseTtlMs"`
	MaxCommits    int     `json:"maxCommits"`
	Seed          uint64  `json:"seed"`
	Run           string  `json:"runId"`
	InstanceType  string  `json:"instanceType"`
}

func (c runCfg) ThinkMs() int    { return int(c.ThinkNs / 1_000_000) }
func (c runCfg) LeaseTTLMs() int { return int(c.LeaseTTLNs / 1_000_000) }

// clientResult is one client's post-trim throughput contribution.
type clientResult struct {
	committed int
	windowMs  int64
}

func main() {
	results := flag.String("results", "", "root of a results tree (e.g. results/experiments/e1)")
	outDir := flag.String("out", "", "directory to write CSV and SVG into (default: <results>)")
	flag.Parse()
	if *results == "" {
		fmt.Fprintln(os.Stderr, "usage: plots --results <dir> [--out <dir>]")
		os.Exit(2)
	}
	out := *outDir
	if out == "" {
		out = *results
	}
	if err := run(*results, out); err != nil {
		fmt.Fprintln(os.Stderr, "plots:", err)
		os.Exit(1)
	}
}

func run(resultsDir, outDir string) error {
	// Each immediate subdirectory is one config's run dir. The thin version
	// walks them, aggregates per (strategy, params), and writes CSV + SVG.
	entries, err := os.ReadDir(resultsDir)
	if err != nil {
		return fmt.Errorf("read results dir: %w", err)
	}

	buckets := map[key]*agg{}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// Runs the sweep set aside as invalid (superseded by a retry) keep
		// their history and run-*.json, so they must be excluded by name or
		// they are folded back into the averages they were moved out of.
		if strings.Contains(e.Name(), "-invalid-") {
			continue
		}
		dir := filepath.Join(resultsDir, e.Name())
		// Only completed runs count: a dir without DONE was interrupted.
		if _, err := os.Stat(filepath.Join(dir, "DONE")); err != nil {
			continue
		}
		cfg, tput, ok, err := aggregateRun(dir)
		if err != nil {
			return fmt.Errorf("%s: %w", e.Name(), err)
		}
		if !ok {
			continue // incomplete run
		}
		k := key{cfg.Strategy, cfg.Agents, cfg.Keys, cfg.HotKeyP, cfg.ThinkMs(), cfg.ThinkFile}
		a := buckets[k]
		if a == nil {
			a = &agg{}
			buckets[k] = a
		}
		a.cfgs = append(a.cfgs, cfg)
		a.throughputs = append(a.throughputs, tput)
	}

	if err := writeCSV(filepath.Join(outDir, "aggregates.csv"), buckets); err != nil {
		return err
	}
	if err := writeThroughputSVG(filepath.Join(outDir, "throughput.svg"), buckets); err != nil {
		return err
	}
	return nil
}

// aggregateRun reads one run directory and returns the config and that run's
// committed-throughput (sum across clients, per-client window). Reports ok=false
// if the directory has no history files.
func aggregateRun(dir string) (runCfg, float64, bool, error) {
	cfg, err := readRunCfg(dir)
	if err != nil {
		return runCfg{}, 0, false, err
	}
	histories, err := filepath.Glob(filepath.Join(dir, "history-*.jsonl"))
	if err != nil {
		return runCfg{}, 0, false, err
	}
	if len(histories) == 0 {
		return cfg, 0, false, nil
	}
	var total float64
	for _, h := range histories {
		cr, err := clientThroughput(h)
		if err != nil {
			return runCfg{}, 0, false, fmt.Errorf("%s: %w", filepath.Base(h), err)
		}
		if cr.windowMs < 1000 || cr.committed == 0 {
			continue // zero-floor rule from the plan
		}
		total += float64(cr.committed) / (float64(cr.windowMs) / 1000.0)
	}
	return cfg, total, true, nil
}

func readRunCfg(dir string) (runCfg, error) {
	matches, err := filepath.Glob(filepath.Join(dir, "run-*.json"))
	if err != nil || len(matches) == 0 {
		return runCfg{}, errors.New("no run-*.json")
	}
	b, err := os.ReadFile(matches[0])
	if err != nil {
		return runCfg{}, err
	}
	var cfg runCfg
	if err := json.Unmarshal(b, &cfg); err != nil {
		return runCfg{}, err
	}
	return cfg, nil
}

// clientThroughput returns the committed count after warm-up trim and the
// window from first event to last commit_ok on that client's clock.
func clientThroughput(path string) (clientResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return clientResult{}, err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 1<<20), 1<<24)
	var firstTS, lastCommitTS int64 = -1, -1
	var commitTS []int64
	for s.Scan() {
		var e event
		if err := json.Unmarshal(s.Bytes(), &e); err != nil {
			return clientResult{}, err
		}
		if firstTS < 0 {
			firstTS = e.TS
		}
		if e.Event == "commit_ok" {
			commitTS = append(commitTS, e.TS)
			lastCommitTS = e.TS
		}
	}
	if err := s.Err(); err != nil {
		return clientResult{}, err
	}
	// Warm-up trim: drop first floor(0.1 * n) committed transactions.
	n := len(commitTS)
	if n == 0 || firstTS < 0 {
		return clientResult{}, nil
	}
	drop := n / 10
	keptCommits := n - drop
	if keptCommits <= 0 {
		return clientResult{}, nil
	}
	return clientResult{committed: keptCommits, windowMs: lastCommitTS - firstTS}, nil
}

type key struct {
	strategy  string
	agents    int
	keys      int
	hotP      float64
	thinkMs   int
	thinkFile string
}

type agg struct {
	cfgs        []runCfg
	throughputs []float64
}

func writeCSV(path string, buckets map[key]*agg) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	defer w.Flush()
	fmt.Fprintln(w, "strategy,agents,keys,hot_p,think_ms,think_src,repeats,throughput_mean,throughput_min,throughput_max")
	type row struct {
		k key
		a *agg
	}
	var rows []row
	for k, a := range buckets {
		rows = append(rows, row{k, a})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].k.thinkMs != rows[j].k.thinkMs {
			return rows[i].k.thinkMs < rows[j].k.thinkMs
		}
		if rows[i].k.agents != rows[j].k.agents {
			return rows[i].k.agents < rows[j].k.agents
		}
		return rows[i].k.strategy < rows[j].k.strategy
	})
	for _, r := range rows {
		mean, min, max := summarize(r.a.throughputs)
		// A trace-driven run reports think_ms=0, so without this the row is
		// indistinguishable from a genuine zero-think one.
		thinkSrc := "fixed"
		if r.k.thinkFile != "" {
			thinkSrc = "trace"
		}
		fmt.Fprintf(w, "%s,%d,%d,%g,%d,%s,%d,%.3f,%.3f,%.3f\n",
			r.k.strategy, r.k.agents, r.k.keys, r.k.hotP, r.k.thinkMs, thinkSrc,
			len(r.a.throughputs), mean, min, max)
	}
	return nil
}

func summarize(xs []float64) (mean, min, max float64) {
	if len(xs) == 0 {
		return 0, 0, 0
	}
	min, max = xs[0], xs[0]
	var sum float64
	for _, x := range xs {
		sum += x
		if x < min {
			min = x
		}
		if x > max {
			max = x
		}
	}
	return sum / float64(len(xs)), min, max
}

// writeThroughputSVG renders one bar per (strategy, think_ms) group.
// Hand-rolled, no dependencies.
func writeThroughputSVG(path string, buckets map[key]*agg) error {
	var rows []struct {
		strategy string
		think    int
		mean     float64
	}
	var maxV float64
	for k, a := range buckets {
		mean, _, _ := summarize(a.throughputs)
		rows = append(rows, struct {
			strategy string
			think    int
			mean     float64
		}{k.strategy, k.thinkMs, mean})
		if mean > maxV {
			maxV = mean
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].think != rows[j].think {
			return rows[i].think < rows[j].think
		}
		return rows[i].strategy < rows[j].strategy
	})
	if maxV == 0 {
		maxV = 1
	}

	const (
		w, h     = 800, 400
		padL, padR = 60, 20
		padT, padB = 30, 60
	)
	plotW, plotH := w-padL-padR, h-padT-padB

	var sb strings.Builder
	fmt.Fprintf(&sb, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" font-family="sans-serif" font-size="12">`, w, h)
	fmt.Fprintf(&sb, `<text x="%d" y="18" font-weight="bold">Throughput (commits/s) by strategy and think time</text>`, padL)
	// Axes.
	fmt.Fprintf(&sb, `<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="black"/>`, padL, padT, padL, padT+plotH)
	fmt.Fprintf(&sb, `<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="black"/>`, padL, padT+plotH, padL+plotW, padT+plotH)
	// Y-axis label.
	fmt.Fprintf(&sb, `<text x="4" y="%d" transform="rotate(-90 4 %d)">commits/s</text>`, padT+plotH/2, padT+plotH/2)
	// Bars.
	if len(rows) > 0 {
		barW := float64(plotW) / float64(len(rows)+1)
		for i, r := range rows {
			x := float64(padL) + float64(i+1)*barW - barW*0.4
			bh := float64(plotH) * (r.mean / maxV)
			y := float64(padT+plotH) - bh
			color := strategyColor(r.strategy)
			fmt.Fprintf(&sb, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s"/>`, x, y, barW*0.8, bh, color)
			label := r.strategy + "\n" + strconv.Itoa(r.think) + "ms"
			parts := strings.Split(label, "\n")
			for li, p := range parts {
				fmt.Fprintf(&sb, `<text x="%.1f" y="%d" text-anchor="middle">%s</text>`, x+barW*0.4, padT+plotH+16+li*14, p)
			}
			fmt.Fprintf(&sb, `<text x="%.1f" y="%.1f" text-anchor="middle">%.1f</text>`, x+barW*0.4, y-4, r.mean)
		}
	}
	sb.WriteString(`</svg>`)
	return os.WriteFile(path, []byte(sb.String()), 0644)
}

func strategyColor(s string) string {
	switch s {
	case "baseline":
		return "#888888"
	case "occ":
		return "#1f77b4"
	case "locking":
		return "#ff7f0e"
	default:
		return "#555555"
	}
}
