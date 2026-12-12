// Command storage runs one CASS storage node.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/node"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/store"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/wal"
)

func main() {
	cfg, opts, port, err := parseFlags(os.Args[1:], os.Stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		os.Exit(0)
	case errors.Is(err, errReported):
		os.Exit(2) // the flag package already printed the error and usage
	case err != nil:
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	cfg.Logger = slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("nodeId", cfg.NodeID)

	if opts.dataDir != "" {
		st, m, err := openDurable(opts, cfg.Logger)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		cfg.WAL = m
		cfg.Store = st
	}

	srv := node.New(cfg)
	addr := fmt.Sprintf(":%d", port)
	hs := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		// Agents think for seconds between calls; keep their connections open
		// so a run does not churn through ephemeral ports.
		IdleTimeout: 5 * time.Minute,
	}
	// cfg.Epoch is overridden inside node.New from WAL.Epoch() when a WAL
	// is attached, so log the post-override value rather than the initial 1.
	logEpoch := cfg.Epoch
	if cfg.WAL != nil {
		logEpoch = cfg.WAL.Epoch()
	}
	cfg.Logger.Info("starting", "strategy", cfg.Strategy, "addr", addr, "epoch", logEpoch)

	errCh := make(chan error, 1)
	go func() { errCh <- hs.ListenAndServe() }()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	shutdownWAL := func() {
		if cfg.WAL != nil {
			if err := cfg.WAL.Shutdown(); err != nil {
				cfg.Logger.Error("wal shutdown error", "error", err)
			}
		}
	}
	select {
	case err := <-errCh:
		shutdownWAL()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			cfg.Logger.Error("server stopped", "error", err)
			os.Exit(1)
		}
	case sig := <-sigCh:
		cfg.Logger.Info("shutting down", "signal", sig.String())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := hs.Shutdown(ctx); err != nil {
			cfg.Logger.Error("shutdown error", "error", err)
			shutdownWAL()
			os.Exit(1)
		}
		shutdownWAL()
	}
}

// openDurable prepares the WAL + store for a storage node that was started
// with --data-dir set. It:
//
//  1. Write-checks the data-dir so a permission problem surfaces immediately
//     rather than after the WAL open or two seconds into replay.
//  2. Detects fresh vs half-wiped state: both EPOCH and WAL missing is a
//     fresh install (WARN); exactly one present is corruption (refuse).
//  3. Builds an empty store, opens the WAL (which replays every record into
//     the store via a callback and bumps the epoch), then attaches the
//     manager to the store so steady-state commits go through dedup.
//
// It enforces the per-key version-monotone replay invariant:
// record.version must equal lastSeen[K] + 1 starting at 1.
func openDurable(opts storageOpts, logger *slog.Logger) (*store.Store, *wal.Manager, error) {
	probe := filepath.Join(opts.dataDir, ".writable")
	if err := os.WriteFile(probe, []byte{}, 0o644); err != nil {
		return nil, nil, fmt.Errorf("data-dir %s not writable: %w", opts.dataDir, err)
	}
	_ = os.Remove(probe)

	hasWALFile, err := fileExists(filepath.Join(opts.dataDir, "WAL"))
	if err != nil {
		return nil, nil, err
	}
	hasEpoch, err := fileExists(filepath.Join(opts.dataDir, "EPOCH"))
	if err != nil {
		return nil, nil, err
	}
	switch {
	case !hasWALFile && !hasEpoch:
		logger.Warn("empty data-dir, starting fresh", "dir", opts.dataDir)
	case hasWALFile != hasEpoch:
		return nil, nil, fmt.Errorf("data-dir %s is half-wiped: wal=%v epoch=%v", opts.dataDir, hasWALFile, hasEpoch)
	}

	st := store.New()
	lastVer := map[string]uint64{}
	m, err := wal.Open(opts.dataDir, opts.fsync, logger, func(r wal.Record) error {
		want := lastVer[r.Key] + 1
		if r.Version != want {
			return fmt.Errorf("replay: key %q version %d, want %d (strict monotone)", r.Key, r.Version, want)
		}
		lastVer[r.Key] = r.Version
		st.ApplyReplay(r.Key, r.Value, r.Version)
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("open wal: %w", err)
	}
	st.AttachWAL(m)
	return st, m, nil
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

// errReported marks a flag syntax error that the flag package has already
// written, with usage, to out.
var errReported = errors.New("already reported")

// storageOpts holds flags that live outside node.Config.
type storageOpts struct {
	dataDir string
	fsync   bool
}

// parseFlags turns command-line arguments into a node config, storage
// options, and port. Usage and flag syntax errors go to out.
func parseFlags(args []string, out io.Writer) (node.Config, storageOpts, int, error) {
	fs := flag.NewFlagSet("storage", flag.ContinueOnError)
	fs.SetOutput(out)
	strategy := fs.String("strategy", "", "baseline, occ or locking (required)")
	port := fs.Int("port", 8080, "HTTP port")
	nodeID := fs.String("node-id", "node-1", "node ID reported by /healthz and in logs; must appear in --shards when set")
	shardsPath := fs.String("shards", "", "path to shard map JSON; when empty, the node owns every key and never answers 421 (single-node default used by the bash demo)")
	dataDir := fs.String("data-dir", "", "directory for the WAL and epoch file; when empty the node runs in-memory only (no durability, no dedup)")
	fsync := fs.Bool("fsync", true, "fsync the WAL before acknowledging a commit (docs/api.md section 7)")
	leaseTTL := fs.Duration("lease-ttl", 5*time.Second, "default and maximum lease TTL (locking only)")
	leaseMax := fs.Duration("lease-max-lifetime", 120*time.Second, "maximum lease lifetime from acquisition (locking only)")
	dropProb := fs.Float64("drop-response-prob", 0, "fault injection (#9): chance that a commit is applied but its reply is dropped; needs --data-dir")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return node.Config{}, storageOpts{}, 0, err
		}
		return node.Config{}, storageOpts{}, 0, fmt.Errorf("%w: %w", errReported, err)
	}
	if fs.NArg() > 0 {
		return node.Config{}, storageOpts{}, 0, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}

	st, valid := api.ParseStrategy(*strategy)
	if !valid {
		return node.Config{}, storageOpts{}, 0, errors.New("--strategy must be baseline, occ or locking")
	}
	// Under 1ms, every request's ttlMs would be above the cap.
	if *leaseTTL < time.Millisecond || *leaseMax < time.Millisecond {
		return node.Config{}, storageOpts{}, 0, errors.New("--lease-ttl and --lease-max-lifetime must be at least 1ms")
	}
	if *port < 1 || *port > 65535 {
		return node.Config{}, storageOpts{}, 0, errors.New("--port must be between 1 and 65535")
	}
	if *nodeID == "" {
		return node.Config{}, storageOpts{}, 0, errors.New("--node-id must not be empty")
	}

	// Below 1, so a retry always has a chance to get through. Written this
	// way so NaN fails too.
	if !(*dropProb >= 0 && *dropProb < 1) {
		return node.Config{}, storageOpts{}, 0, errors.New("--drop-response-prob must be at least 0 and below 1")
	}
	// Without the WAL there is no dedup table, so the client's retry would
	// apply the write a second time.
	if *dropProb > 0 && *dataDir == "" {
		return node.Config{}, storageOpts{}, 0, errors.New("--drop-response-prob needs --data-dir, so retries are deduplicated")
	}

	cfg := node.Config{Strategy: st, NodeID: *nodeID, Epoch: 1, LeaseTTL: *leaseTTL, LeaseMaxLifetime: *leaseMax}
	if *dropProb > 0 {
		p := *dropProb
		cfg.DropResponse = func() bool { return rand.Float64() < p }
	}
	if *shardsPath != "" {
		m, err := shard.Load(*shardsPath)
		if err != nil {
			return node.Config{}, storageOpts{}, 0, err
		}
		if m.ByID(*nodeID) == nil {
			return node.Config{}, storageOpts{}, 0, fmt.Errorf("--node-id %q is not in --shards %s", *nodeID, *shardsPath)
		}
		cfg.Shards = m
	}
	if *dataDir != "" {
		if err := os.MkdirAll(*dataDir, 0o755); err != nil {
			return node.Config{}, storageOpts{}, 0, fmt.Errorf("--data-dir: %w", err)
		}
	}
	return cfg, storageOpts{dataDir: *dataDir, fsync: *fsync}, *port, nil
}
