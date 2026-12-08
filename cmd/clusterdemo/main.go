// Command clusterdemo is the lost-update demo (issue #2) run against a
// running cluster (issue #3 acceptance: "the lost-update demo from #2 runs
// against the cluster"). Agents use pkg/client, which follows 421 and routes
// per the shard map. The single-node bash demo is still scripts/demo_lost_update.sh.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/pkg/client"
)

func main() {
	shards := flag.String("shards", "config/shards.local.json", "path to shard map file")
	n := flag.Int("n", 50, "number of concurrent agents (1..9999)")
	key := flag.String("key", "demo-counter", "counter key")
	strategy := flag.String("strategy", "", "cluster strategy: baseline or occ (required)")
	flag.Parse()

	if *n < 1 || *n > 9999 {
		die("--n must be from 1 to 9999")
	}
	st, ok := api.ParseStrategy(*strategy)
	if !ok || st == api.Locking {
		die("--strategy must be baseline or occ")
	}

	// Wide idle pool so N agents reuse connections (same reason as the node
	// tests: avoids ephemeral port exhaustion under contention).
	hc := &http.Client{
		Transport: &http.Transport{MaxIdleConns: 1024, MaxIdleConnsPerHost: 1024},
		Timeout:   3 * time.Second,
	}
	c, err := client.New(*shards, st, 5*time.Second, client.WithHTTPClient(hc))
	if err != nil {
		die("client: %v", err)
	}
	fmt.Printf("ok: %s cluster, agents=%d, key=%q\n", st, *n, *key)

	var wg sync.WaitGroup
	var failed atomic.Int64
	start := make(chan struct{})
	for i := 1; i <= *n; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			if err := agent(c, st, *key, id, *n); err != nil {
				fmt.Fprintf(os.Stderr, "agent %d: %v\n", id, err)
				failed.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	g, err := c.Get(context.Background(), *key)
	if err != nil {
		die("final read: %v", err)
	}
	fmt.Printf("%-8s final counter = %s   (%d agents, version %d, failed %d)\n",
		st, g.Value, *n, g.Version, failed.Load())
	if failed.Load() > 0 {
		os.Exit(1)
	}
}

func agent(c *client.Client, st api.Strategy, key string, id, n int) error {
	ctx := context.Background()
	maxAttempts := n * 20
	reqID := fmt.Sprintf("cluster-%d-t%d-a1-c", os.Getpid(), id)
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		g, err := c.Get(ctx, key)
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
		time.Sleep(50 * time.Millisecond)
		next := parseInt(g.Value) + 1
		if st == api.Baseline {
			r, err := c.Put(ctx, key, fmt.Sprintf("%d", next), reqID)
			if err != nil {
				return fmt.Errorf("put: %w", err)
			}
			if r.Result != api.ResultCommitted {
				return fmt.Errorf("put: %s", r.Result)
			}
			return nil
		}
		reqID = fmt.Sprintf("cluster-%d-t%d-a%d-c", os.Getpid(), id, attempt)
		r, err := c.CommitOCC(ctx, key, g.Version, fmt.Sprintf("%d", next), reqID)
		if err != nil {
			return fmt.Errorf("commit: %w", err)
		}
		switch r.Result {
		case api.ResultCommitted:
			return nil
		case api.ResultConflict:
			continue
		default:
			return fmt.Errorf("commit: unexpected %q", r.Result)
		}
	}
	return errors.New("no commit after max attempts")
}

func parseInt(s string) int {
	if s == "" {
		return 0
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	os.Exit(2)
}
