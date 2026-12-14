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
	// wastedMs is carried on the ATTEMPT-level events (commit_conflict,
	// commit_rejected, ...), not rolled up onto txn_done. Summing only
	// terminal events reports zero wasted time for every run, which is how
	// this metric went unplotted: the headline number looks absent rather
	// than wrong. Sum it across every event instead.
	WastedMs int64 `json:"wastedMs"`
	WaitMs   int64 `json:"waitMs"`
}

// runCfg mirrors the fields of internal/workload.Cfg we need. Note that
// fields named "thinkMs" / "leaseTtlMs" in the serialized run config are
// time.Duration values in nanoseconds (Go's default JSON encoding), not
// milliseconds despite the name. Convert on read.
type runCfg struct {
	Strategy string  `json:"strategy"`
	Agents   int     `json:"agents"`
	Keys     int     `json:"keys"`
	HotKeyP  float64 `json:"hotKeyP"`
	ThinkNs  int64   `json:"thinkMs"`
	// A trace-driven run carries thinkMs=0 and names a file instead, so the
	// file is what distinguishes it from a genuine zero-think run.
	ThinkFile    string `json:"thinkFile"`
	LeaseTTLNs   int64  `json:"leaseTtlMs"`
	MaxCommits   int    `json:"maxCommits"`
	Seed         uint64 `json:"seed"`
	Run          string `json:"runId"`
	InstanceType string `json:"instanceType"`
	Hostname     string `json:"hostname"`
}

// provenance names the machine a run came from, for the mixed-hardware check
// below. instanceType is empty off EC2, so hostname is the fallback.
func (c runCfg) provenance() string {
	if c.InstanceType != "" {
		return c.InstanceType
	}
	if c.Hostname != "" {
		return c.Hostname
	}
	return "unknown"
}

func (c runCfg) ThinkMs() int    { return int(c.ThinkNs / 1_000_000) }
func (c runCfg) LeaseTTLMs() int { return int(c.LeaseTTLNs / 1_000_000) }

// clientResult is one client's post-trim throughput contribution.
type clientResult struct {
	committed int
	windowMs  int64
	wastedMs  int64
	waitMs    int64
	conflicts int
	abandoned int
	// allCommits is the untrimmed commit_ok count. wastedMs is summed over
	// every event, warm-up included, so the per-commit ratio must use the
	// untrimmed count or it is inflated by the trim fraction.
	allCommits int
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
		// Archived attempts keep their history, run-*.json and (if they got
		// one) their DONE marker, so they must be excluded by name or they
		// are folded back into the averages they were moved out of -- and a
		// re-run of an already-complete config would be counted twice.
		// "-invalid-" is written by sweep.sh's retry path, "-superseded-" by
		// run_experiment.sh when it archives a previous attempt.
		if strings.Contains(e.Name(), "-invalid-") || strings.Contains(e.Name(), "-superseded-") {
			continue
		}
		dir := filepath.Join(resultsDir, e.Name())
		// Only completed runs count: a dir without DONE was interrupted.
		if _, err := os.Stat(filepath.Join(dir, "DONE")); err != nil {
			continue
		}
		cfg, tput, totals, ok, err := aggregateRun(dir)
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
		a.totals = append(a.totals, totals)
	}

	// A bucket keyed only on workload parameters will silently merge runs from
	// different machines, and throughput is directly hardware-sensitive. That
	// is not hypothetical: the EC2 and laptop legs of this project share
	// parameter values, so pointing the tool at a combined tree would average
	// across hardware with nothing in the output saying so. Warn rather than
	// refuse, because a mixed bucket is legitimate for hardware-independent
	// metrics such as wasted-time-per-commit, where the numerator is a fixed
	// think interval.
	for k, a := range buckets {
		seen := map[string]int{}
		for _, c := range a.cfgs {
			seen[c.provenance()]++
		}
		if len(seen) > 1 {
			parts := make([]string, 0, len(seen))
			for host, n := range seen {
				parts = append(parts, fmt.Sprintf("%s x%d", host, n))
			}
			sort.Strings(parts)
			fmt.Fprintf(os.Stderr,
				"WARNING: bucket %s/agents=%d/keys=%d/hotP=%g/think=%dms mixes %d machines (%s); "+
					"throughput is not comparable across hardware\n",
				k.strategy, k.agents, k.keys, k.hotP, k.thinkMs, len(seen), strings.Join(parts, ", "))
		}
	}

	if err := writeCSV(filepath.Join(outDir, "aggregates.csv"), buckets); err != nil {
		return err
	}
	if err := writeWastedSVG(filepath.Join(outDir, "wasted.svg"), buckets); err != nil {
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
// minWindowMs is the shortest commit window that yields a meaningful rate.
// Runs at think=0 finish in a few hundred milliseconds, so the original 1000ms
// floor excluded genuine fast runs.
const minWindowMs = 100

// runTotals is one run's cost side, summed over its clients.
type runTotals struct {
	wastedMs   int64
	waitMs     int64
	conflicts  int
	abandoned  int
	committed  int
	allCommits int
}

func aggregateRun(dir string) (runCfg, float64, runTotals, bool, error) {
	cfg, err := readRunCfg(dir)
	if err != nil {
		return runCfg{}, 0, runTotals{}, false, err
	}
	histories, err := filepath.Glob(filepath.Join(dir, "history-*.jsonl"))
	if err != nil {
		return runCfg{}, 0, runTotals{}, false, err
	}
	if len(histories) == 0 {
		return cfg, 0, runTotals{}, false, nil
	}
	var total float64
	var t runTotals
	contributed := 0
	for _, h := range histories {
		cr, err := clientThroughput(h)
		if err != nil {
			return runCfg{}, 0, runTotals{}, false, fmt.Errorf("%s: %w", filepath.Base(h), err)
		}
		// The cost side is independent of the throughput window: wasted
		// reasoning is wasted whether or not the run lasted a second. Sum it
		// before the floor, or short runs silently report zero wasted time.
		t.wastedMs += cr.wastedMs
		t.waitMs += cr.waitMs
		t.conflicts += cr.conflicts
		t.abandoned += cr.abandoned
		t.committed += cr.committed
		t.allCommits += cr.allCommits
		// Floor guards against dividing by a window too short to mean
		// anything. It must not score the client zero: with one history per
		// run that turned a legitimate 269ms run into "0.000 commits/s"
		// rather than leaving it out of the average.
		if cr.windowMs < minWindowMs || cr.committed == 0 {
			continue
		}
		contributed++
		total += float64(cr.committed) / (float64(cr.windowMs) / 1000.0)
	}
	// No client cleared the floor: report the cost side, but no throughput.
	return cfg, total, t, contributed > 0, nil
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
	var wastedMs, waitMs int64
	var conflicts, abandoned int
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
		wastedMs += e.WastedMs
		waitMs += e.WaitMs
		switch e.Event {
		case "commit_conflict":
			conflicts++
		case "txn_abandoned":
			abandoned++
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
	// The window must cover the commits actually counted. Trimming the first
	// 10% from the numerator while measuring from the run's first event left
	// 0.9n commits divided by the whole window, understating throughput by
	// about the trim fraction. Measure from the first KEPT commit instead.
	// (The trim cancels in a locking/OCC ratio, which is why two tools agreed
	// on ratios while disagreeing on absolute rates.)
	// Start the window at the last DROPPED commit, not the first kept one.
	// Counting N commits over the span between the first and last of them
	// measures N completions across N-1 intervals, overstating the rate by
	// N/(N-1) -- about 1.6% at 62 kept commits. Anchoring one commit earlier
	// means every counted commit completes inside the window.
	windowStart := firstTS
	if drop > 0 && drop <= len(commitTS) {
		windowStart = commitTS[drop-1]
	}
	return clientResult{
		committed: keptCommits, windowMs: lastCommitTS - windowStart,
		wastedMs: wastedMs, waitMs: waitMs,
		conflicts: conflicts, abandoned: abandoned,
		allCommits: n,
	}, nil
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
	totals      []runTotals
}

// wastedPerCommit is the headline metric: seconds of reasoning discarded per
// successful commit, averaged over the bucket's runs.
func (a *agg) wastedPerCommit() float64 {
	var w, c float64
	for _, t := range a.totals {
		w += float64(t.wastedMs)
		c += float64(t.allCommits)
	}
	if c == 0 {
		return 0
	}
	return w / 1000.0 / c
}

func (a *agg) meanWastedSec() float64 {
	if len(a.totals) == 0 {
		return 0
	}
	var w float64
	for _, t := range a.totals {
		w += float64(t.wastedMs)
	}
	return w / 1000.0 / float64(len(a.totals))
}

func (a *agg) meanConflicts() float64 {
	if len(a.totals) == 0 {
		return 0
	}
	var n float64
	for _, t := range a.totals {
		n += float64(t.conflicts)
	}
	return n / float64(len(a.totals))
}

func writeCSV(path string, buckets map[key]*agg) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	defer w.Flush()
	fmt.Fprintln(w, "strategy,agents,keys,hot_p,think_ms,think_src,repeats,throughput_mean,throughput_min,throughput_max,conflicts,wasted_s,wasted_per_commit_s")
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
		fmt.Fprintf(w, "%s,%d,%d,%g,%d,%s,%d,%.3f,%.3f,%.3f,%.1f,%.1f,%.2f\n",
			r.k.strategy, r.k.agents, r.k.keys, r.k.hotP, r.k.thinkMs, thinkSrc,
			len(r.a.throughputs), mean, min, max,
			r.a.meanConflicts(), r.a.meanWastedSec(), r.a.wastedPerCommit())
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
		w, h       = 800, 400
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

// writeWastedSVG plots the project's headline metric: seconds of reasoning
// discarded per successful commit, by strategy and think time. A log-ish
// scale is avoided deliberately -- the point of the chart is that the bars
// for long think times dwarf the short ones, and flattening them would hide
// the finding.
func writeWastedSVG(path string, buckets map[key]*agg) error {
	type row struct {
		k    key
		perC float64
	}
	var rows []row
	for k, a := range buckets {
		rows = append(rows, row{k, a.wastedPerCommit()})
	}
	if len(rows) == 0 {
		return nil
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].k.thinkMs != rows[j].k.thinkMs {
			return rows[i].k.thinkMs < rows[j].k.thinkMs
		}
		return rows[i].k.strategy < rows[j].k.strategy
	})
	maxV := 0.0
	for _, r := range rows {
		if r.perC > maxV {
			maxV = r.perC
		}
	}
	if maxV <= 0 {
		maxV = 1
	}
	const w, h, padL, padT, padB = 900, 420, 70, 40, 70
	plotW, plotH := w-padL-40, h-padT-padB
	var sb strings.Builder
	fmt.Fprintf(&sb, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" font-family="sans-serif" font-size="12">`, w, h)
	fmt.Fprintf(&sb, `<text x="%d" y="18" font-weight="bold">Wasted reasoning per committed write (s), by strategy and think time</text>`, padL)
	fmt.Fprintf(&sb, `<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="black"/>`, padL, padT, padL, padT+plotH)
	fmt.Fprintf(&sb, `<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="black"/>`, padL, padT+plotH, padL+plotW, padT+plotH)
	fmt.Fprintf(&sb, `<text x="4" y="%d" transform="rotate(-90 4 %d)">wasted s / commit</text>`, padT+plotH/2, padT+plotH/2)
	barW := float64(plotW) / float64(len(rows))
	for i, r := range rows {
		bh := r.perC / maxV * float64(plotH)
		x := float64(padL) + float64(i)*barW
		y := float64(padT+plotH) - bh
		color := map[string]string{"baseline": "#888", "occ": "#c44", "locking": "#48c"}[r.k.strategy]
		if color == "" {
			color = "#666"
		}
		fmt.Fprintf(&sb, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s"/>`, x, y, barW*0.8, bh, color)
		label := fmt.Sprintf("%d", r.k.thinkMs)
		if r.k.thinkFile != "" {
			label = "llm"
		}
		fmt.Fprintf(&sb, `<text x="%.1f" y="%d" text-anchor="middle">%s</text>`, x+barW*0.4, padT+plotH+16, label)
		fmt.Fprintf(&sb, `<text x="%.1f" y="%d" text-anchor="middle" font-size="10">%s</text>`, x+barW*0.4, padT+plotH+30, r.k.strategy)
		if r.perC > 0 {
			fmt.Fprintf(&sb, `<text x="%.1f" y="%.1f" text-anchor="middle">%.2f</text>`, x+barW*0.4, y-4, r.perC)
		}
	}
	fmt.Fprintf(&sb, `<text x="%d" y="%d" font-size="10">think time (ms); zero bars mean no reasoning was discarded</text>`, padL, h-8)
	sb.WriteString(`</svg>`)
	return os.WriteFile(path, []byte(sb.String()), 0o644)
}
