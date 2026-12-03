// Command mockserver is an in-memory, single-node implementation of docs/api.md
// for building and testing clients before the real storage node exists.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
)

func main() {
	strategy := flag.String("strategy", "", "baseline, occ or locking (required)")
	port := flag.Int("port", 8080, "HTTP port")
	nodeID := flag.String("node-id", "node-1", "node ID reported by /healthz")
	leaseTTL := flag.Duration("lease-ttl", 5*time.Second, "default and maximum lease TTL")
	maxLife := flag.Duration("lease-max-lifetime", 120*time.Second, "maximum lease lifetime from acquisition")
	flag.Parse()

	st, valid := api.ParseStrategy(*strategy)
	if !valid {
		fmt.Fprintln(os.Stderr, "--strategy must be baseline, occ or locking")
		os.Exit(2)
	}
	if *leaseTTL <= 0 || *maxLife <= 0 {
		fmt.Fprintln(os.Stderr, "--lease-ttl and --lease-max-lifetime must be positive")
		os.Exit(2)
	}

	srv := NewServer(Config{Strategy: st, NodeID: *nodeID, LeaseTTL: *leaseTTL, LeaseMaxLifetime: *maxLife})
	addr := fmt.Sprintf(":%d", *port)
	log.Printf("mockserver node=%s strategy=%s addr=%s lease-ttl=%s lease-max-lifetime=%s",
		*nodeID, st, addr, *leaseTTL, *maxLife)
	hs := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Fatal(hs.ListenAndServe())
}
