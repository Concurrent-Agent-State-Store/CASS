// Command storage runs one CASS storage node.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/node"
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
	if err := hs.ListenAndServe(); err != nil {
		cfg.Logger.Error("server stopped", "error", err)
		os.Exit(1)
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
	strategy := fs.String("strategy", "", "baseline or occ (required)")
	port := fs.Int("port", 8080, "HTTP port")
	nodeID := fs.String("node-id", "node-1", "node ID reported by /healthz and in logs")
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
		return node.Config{}, 0, errors.New("--strategy must be baseline or occ")
	}
	if st == api.Locking {
		// Refuse rather than start a node whose every locking call would be rejected.
		return node.Config{}, 0, errors.New("--strategy locking is not supported by the storage node yet")
	}
	// Port 0 would bind a random port and leave the node unreachable at its configured address.
	if *port < 1 || *port > 65535 {
		return node.Config{}, 0, errors.New("--port must be between 1 and 65535")
	}
	if *nodeID == "" {
		return node.Config{}, 0, errors.New("--node-id must not be empty")
	}
	// There is no epoch file yet (#4), so every start reports epoch 1, the same as the mock.
	return node.Config{Strategy: st, NodeID: *nodeID, Epoch: 1}, *port, nil
}
