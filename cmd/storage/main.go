// Command storage runs one CASS storage node.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/node"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
)

func main() {
	cfg, port, err := parseFlags(os.Args[1:], os.Stderr)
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
	cfg.Logger.Info("starting", "strategy", cfg.Strategy, "addr", addr)

	// Shut down cleanly on SIGINT/SIGTERM. Without this, Docker waits the full
	// 10s stop-timeout and then SIGKILLs the process. #4 will rely on this to
	// flush the WAL before exit.
	errCh := make(chan error, 1)
	go func() { errCh <- hs.ListenAndServe() }()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errCh:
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
			os.Exit(1)
		}
	}
}

// errReported marks a flag syntax error that the flag package has already
// written, with usage, to out.
var errReported = errors.New("already reported")

// parseFlags turns command-line arguments into a node config and port.
// Usage and flag syntax errors go to out; other errors are returned unprinted.
func parseFlags(args []string, out io.Writer) (node.Config, int, error) {
	fs := flag.NewFlagSet("storage", flag.ContinueOnError)
	fs.SetOutput(out)
	strategy := fs.String("strategy", "", "baseline, occ or locking (required)")
	port := fs.Int("port", 8080, "HTTP port")
	nodeID := fs.String("node-id", "node-1", "node ID reported by /healthz and in logs; must appear in --shards when set")
	shardsPath := fs.String("shards", "", "path to shard map JSON; when empty, the node owns every key and never answers 421 (single-node default used by the bash demo)")
	dataDir := fs.String("data-dir", "", "directory for the WAL and epoch file (issue #4); created if missing")
	leaseTTL := fs.Duration("lease-ttl", 5*time.Second, "default and maximum lease TTL (locking only)")
	leaseMax := fs.Duration("lease-max-lifetime", 120*time.Second, "maximum lease lifetime from acquisition (locking only)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return node.Config{}, 0, err
		}
		return node.Config{}, 0, fmt.Errorf("%w: %w", errReported, err)
	}
	if fs.NArg() > 0 {
		return node.Config{}, 0, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}

	st, valid := api.ParseStrategy(*strategy)
	if !valid {
		return node.Config{}, 0, errors.New("--strategy must be baseline, occ or locking")
	}
	// Under 1ms, every request's ttlMs would be above the cap.
	if *leaseTTL < time.Millisecond || *leaseMax < time.Millisecond {
		return node.Config{}, 0, errors.New("--lease-ttl and --lease-max-lifetime must be at least 1ms")
	}
	if *port < 1 || *port > 65535 {
		return node.Config{}, 0, errors.New("--port must be between 1 and 65535")
	}
	if *nodeID == "" {
		return node.Config{}, 0, errors.New("--node-id must not be empty")
	}

	cfg := node.Config{Strategy: st, NodeID: *nodeID, Epoch: 1, LeaseTTL: *leaseTTL, LeaseMaxLifetime: *leaseMax}
	if *shardsPath != "" {
		m, err := shard.Load(*shardsPath)
		if err != nil {
			return node.Config{}, 0, err
		}
		if m.ByID(*nodeID) == nil {
			return node.Config{}, 0, fmt.Errorf("--node-id %q is not in --shards %s", *nodeID, *shardsPath)
		}
		cfg.Shards = m
	}
	if *dataDir != "" {
		if err := os.MkdirAll(*dataDir, 0o755); err != nil {
			return node.Config{}, 0, fmt.Errorf("--data-dir: %w", err)
		}
	}
	return cfg, *port, nil
}
