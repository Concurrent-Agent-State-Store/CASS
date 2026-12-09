// Command clusterdemo is the lost-update demo (issue #2) run against a
// running cluster (issue #3 acceptance: "the lost-update demo from #2 runs
// against the cluster"). Agents use pkg/client, which follows 421 and routes
// per the shard map. Transport failures that pkg/client classifies as
// Retryable (dial refused, node down before the write) are retried after a
// short sleep against a separate budget; Unknown aborts because the request
// could have landed and dedup is #4. The single-node bash demo is still
// scripts/demo_lost_update.sh.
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

	// A transport blip during the final read would misreport the demo even
	// though every agent committed, so retry Retryable here too.
	g, err := finalRead(c, *key)
	if err != nil {
		die("final read: %v", err)
	}
	fmt.Printf("%-8s final counter = %s   (%d agents, version %d, failed %d)\n",
		st, g.Value, *n, g.Version, failed.Load())
	if failed.Load() > 0 {
		os.Exit(1)
	}
}

func finalRead(c *client.Client, key string) (api.GetResponse, error) {
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		g, err := c.Get(ctx, key)
		if err == nil {
			return g, nil
		}
		if !isRetryable(err) {
			return api.GetResponse{}, err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return api.GetResponse{}, errors.New("final read failed after 20 transport retries")
}

// isRetryable reports whether err is a Retryable transport failure from the
// client (per docs/api.md section 2.1: dial refused, node down before send).
// Unknown and Bug are fatal here: Unknown because the bash demo has no dedup
// yet (#4), Bug because the caller got the request wrong.
func isRetryable(err error) bool {
	var e *client.Error
	return errors.As(err, &e) && e.Class == client.Retryable
}

func agent(c *client.Client, st api.Strategy, key string, id, n int) error {
	ctx := context.Background()
	// Two budgets so a flapping node cannot exhaust the OCC-attempt budget
	// and misreport the cause: maxAttempts covers legit OCC contention
	// (attempt = one read + commit round trip), maxTransport covers
	// Retryable transport churn.
	maxAttempts := n * 20
	maxTransport := 50
	attempts, transport := 0, 0
	// Each agent has its own txn so requestIds follow docs/api.md section 3
	// (clientId-t<N>-a<N>-c). `id` is the agent number; the clientId comes
	// from the shared *client.Client.
	txn := c.IDs().NewTxn()
	// Baseline writes once, so one attempt id is enough for the lifetime of
	// the agent — transport retries resend the same requestId, which is what
	// issue #4's dedup will need. OCC takes a fresh attempt id per conflict.
	_, baselineReq := txn.NextAttempt()
	occAttemptReq := ""
	for {
		if attempts > maxAttempts {
			return fmt.Errorf("no commit after %d attempts", maxAttempts)
		}
		if transport > maxTransport {
			return fmt.Errorf("no commit after %d transport retries", maxTransport)
		}
		g, err := c.Get(ctx, key)
		if err != nil {
			if isRetryable(err) {
				transport++
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return fmt.Errorf("read: %w", err)
		}
		time.Sleep(50 * time.Millisecond)
		next := parseInt(g.Value) + 1
		if st == api.Baseline {
			r, err := c.Put(ctx, key, fmt.Sprintf("%d", next), baselineReq)
			if err != nil {
				if isRetryable(err) {
					transport++
					time.Sleep(50 * time.Millisecond)
					continue
				}
				return fmt.Errorf("put: %w", err)
			}
			if r.Result != api.ResultCommitted {
				return fmt.Errorf("put: %s", r.Result)
			}
			return nil
		}
		// OCC: a conflict ends the attempt (new attemptId on the next round);
		// a Retryable transport error does not (same attemptId when we retry).
		if occAttemptReq == "" {
			_, occAttemptReq = txn.NextAttempt()
			attempts++
		}
		r, err := c.CommitOCC(ctx, key, g.Version, fmt.Sprintf("%d", next), occAttemptReq)
		if err != nil {
			if isRetryable(err) {
				transport++
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return fmt.Errorf("commit: %w", err)
		}
		switch r.Result {
		case api.ResultCommitted:
			return nil
		case api.ResultConflict:
			occAttemptReq = "" // next loop grabs a new attempt
			continue
		default:
			return fmt.Errorf("commit: unexpected %q", r.Result)
		}
	}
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
