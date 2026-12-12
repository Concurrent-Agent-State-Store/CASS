// Command workload runs the synthetic read-think-write agent workload (#5).
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/workload"
	"github.com/Concurrent-Agent-State-Store/CASS/pkg/client"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func main() {
	cfg, outDir, err := parseFlags(os.Args[1:], os.Stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		os.Exit(0)
	case errors.Is(err, errReported):
		os.Exit(2)
	case err != nil:
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	// Build the client: pkg/client reads the shard map and verifies every
	// node answers /healthz with the right strategy.
	cl, err := client.New(cfg.ShardsPath, cfg.Strategy, cfg.Timeout,
		client.WithIDs(client.NewIDsWith(cfg.ClientID)),
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, "client:", err)
		os.Exit(1)
	}
	cfg.CaptureEnv()

	runName := fmt.Sprintf("%s-%s", cfg.RunID, cfg.ClientID)
	if err := cfg.WriteRunConfig(filepath.Join(outDir, "run-"+runName+".json")); err != nil {
		fmt.Fprintln(os.Stderr, "run config:", err)
		os.Exit(1)
	}
	hist, err := workload.NewHistory(filepath.Join(outDir, "history-"+runName+".jsonl"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "history:", err)
		os.Exit(1)
	}

	// Load the think file BEFORE starting the metrics server so a load
	// error does not leak the listener. parseFlags already validated the
	// path; a second failure here is only reachable if the file was
	// deleted in between.
	var thinkSamples []time.Duration
	if cfg.ThinkFile != "" {
		thinkSamples, err = workload.LoadThinkFile(cfg.ThinkFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "think file:", err)
			_ = hist.Close()
			os.Exit(1)
		}
	}

	// Metrics on --metrics-port; one Prometheus registry per workload
	// process, exposed on /metrics. Failing to bind the port is a hard
	// error: #12's dashboards depend on these numbers.
	reg := prometheus.NewRegistry()
	metrics := workload.NewAgentMetrics(reg)
	mhs := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.MetricsPort),
		Handler:           promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg}),
		ReadHeaderTimeout: 2 * time.Second,
	}
	go func() {
		if err := mhs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, "metrics server:", err)
		}
	}()

	w := &workload.Workload{Cfg: cfg, Client: cl, Hist: hist, Metrics: metrics, ThinkSamples: thinkSamples}

	// Ctrl-C and SIGTERM trigger an orderly stop: the run cancels, agents
	// drain, final_state writes.
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Centralized cleanup: whichever path we exit through, close the
	// history file and shut down the metrics server so file descriptors
	// and the listener do not leak.
	exit := func(code int) {
		if err := hist.Close(); err != nil {
			fmt.Fprintln(os.Stderr, "history close:", err)
			if code == 0 {
				code = 1
			}
		}
		sctx, scancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer scancel()
		_ = mhs.Shutdown(sctx)
		os.Exit(code)
	}

	if err := w.Run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		exit(1)
	}
	// Surface any latched history-write error from the run: a single I/O
	// failure makes every subsequent bufio.Writer write a no-op, so the
	// file would look truncated to the checker in #8.
	if err := w.HistErr(); err != nil {
		fmt.Fprintln(os.Stderr, "history write failed during run:", err)
		exit(1)
	}
	exit(0)
}

var errReported = errors.New("already reported")

func parseFlags(args []string, out io.Writer) (workload.Config, string, error) {
	fs := flag.NewFlagSet("workload", flag.ContinueOnError)
	fs.SetOutput(out)
	shards := fs.String("shards", "", "path to shard map JSON (required)")
	strategy := fs.String("strategy", "", "baseline, occ, or locking (required)")
	agents := fs.Int("agents", 10, "number of simulated agents")
	keys := fs.Int("keys", 1, "number of keys to spread writes across")
	hotP := fs.Float64("hot-key-p", 0, "probability each transaction picks k0 (0 disables hot-key skew)")
	think := fs.Duration("think", 100*time.Millisecond, "fixed think time per attempt (ignored when --think-file is set)")
	thinkFile := fs.String("think-file", "", "JSON list of think times in ms, sampled with the run seed")
	duration := fs.Duration("duration", 30*time.Second, "how long to accept new transactions")
	maxCommits := fs.Int("max-commits", 0, "stop starting new transactions after this many commits (0 disables)")
	txnTimeout := fs.Duration("txn-timeout", 10*time.Minute, "give up on a transaction after this long")
	drain := fs.Duration("drain", -1, "max extra time to let in-flight transactions finish (default --txn-timeout; set --drain=0 to disable the cap entirely)")
	seed := fs.Uint64("seed", 1, "run seed for reproducible think samples and key picks")
	runID := fs.String("run", "", "human-readable run name (defaults to a timestamp)")
	leaseTTL := fs.Duration("lease-ttl", 5*time.Second, "lease TTL for the locking strategy")
	metricsPort := fs.Int("metrics-port", 9100, "agent-side metrics port")
	outDir := fs.String("out-dir", ".", "directory to write history-*.jsonl and run-*.json into")
	crashAgentAfter := fs.Duration("crash-agent-after", 0, "stop agent 0 abruptly after this duration (#9 fault)")
	rogueRenewer := fs.Bool("rogue-renewer", false, "make agent 0 renew its lease forever without committing (#9 fault)")
	startupTimeout := fs.Duration("startup-timeout", 10*time.Second, "how long to wait for every node to answer /healthz")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return workload.Config{}, "", err
		}
		return workload.Config{}, "", fmt.Errorf("%w: %w", errReported, err)
	}
	if *shards == "" {
		return workload.Config{}, "", errors.New("--shards is required")
	}
	st, ok := api.ParseStrategy(*strategy)
	if !ok {
		return workload.Config{}, "", errors.New("--strategy must be baseline, occ, or locking")
	}
	if *agents < 1 {
		return workload.Config{}, "", errors.New("--agents must be >= 1")
	}
	if *keys < 1 {
		return workload.Config{}, "", errors.New("--keys must be >= 1")
	}
	if *hotP < 0 || *hotP > 1 {
		return workload.Config{}, "", errors.New("--hot-key-p must be in [0, 1]")
	}
	if *duration <= 0 {
		// The duration timer gates every transaction, so a non-positive
		// duration yields a run with no transactions at all (not even with
		// --max-commits, which the timer pre-empts). Reject it rather than
		// hand #12's sweeps a silently empty history.
		return workload.Config{}, "", errors.New("--duration must be > 0")
	}
	if *txnTimeout <= 0 {
		return workload.Config{}, "", errors.New("--txn-timeout must be > 0")
	}
	if *leaseTTL <= 0 && st == api.Locking {
		return workload.Config{}, "", errors.New("--lease-ttl must be > 0 for the locking strategy")
	}
	if *crashAgentAfter > 0 && *rogueRenewer {
		// Both target agent 0; combining them is ambiguous (crash cancels
		// renewal while rogue requires it). Reject up front rather than
		// silently picking one.
		return workload.Config{}, "", errors.New("--crash-agent-after and --rogue-renewer are mutually exclusive")
	}
	if *rogueRenewer && st != api.Locking {
		// Only the locking path has a lease to hold. Under occ or baseline
		// the flag would do nothing, and a run would look like a passed
		// rogue test when no fault was injected.
		return workload.Config{}, "", errors.New("--rogue-renewer needs --strategy locking: there is no lease to hold otherwise")
	}
	if *thinkFile != "" {
		// Validate the file at startup so a bad path is caught before any
		// agent spins up.
		if _, err := workload.LoadThinkFile(*thinkFile); err != nil {
			return workload.Config{}, "", err
		}
	}
	if *drain < 0 {
		*drain = *txnTimeout
	}
	if *runID == "" {
		*runID = time.Now().UTC().Format("20060102T150405Z")
	}
	// Short random clientId per process: 8 hex chars matches pkg/client's
	// default and fits the dedup requestId grammar in docs/api.md section 3.
	var b [4]byte
	_, _ = rand.Read(b[:])
	clientID := hex.EncodeToString(b[:])

	cfg := workload.Config{
		ShardsPath:      *shards,
		Strategy:        st,
		Timeout:         *startupTimeout,
		Agents:          *agents,
		Keys:            *keys,
		HotKeyP:         *hotP,
		Think:           *think,
		ThinkFile:       *thinkFile,
		Duration:        *duration,
		MaxCommits:      *maxCommits,
		TxnTimeout:      *txnTimeout,
		Drain:           *drain,
		Seed:            *seed,
		RunID:           *runID,
		ClientID:        clientID,
		LeaseTTL:        *leaseTTL,
		CrashAgentAfter: *crashAgentAfter,
		RogueRenewer:    *rogueRenewer,
		MetricsPort:     *metricsPort,
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return workload.Config{}, "", fmt.Errorf("--out-dir: %w", err)
	}
	return cfg, *outDir, nil
}
