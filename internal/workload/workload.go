package workload

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/pkg/client"
)

// Config is every tunable a workload run takes. One instance is written to
// run-<run>-<clientId>.json so a result in docs/plan can be reproduced
// without rummaging through shell history.
type Config struct {
	// Cluster target.
	ShardsPath string        `json:"shards"`
	Strategy   api.Strategy  `json:"strategy"`
	Timeout    time.Duration `json:"startupTimeout"`

	// Agents + workload shape.
	Agents    int           `json:"agents"`
	Keys      int           `json:"keys"`
	HotKeyP   float64       `json:"hotKeyP"`
	Think     time.Duration `json:"thinkMs"` // 0 means --think-file sampled
	ThinkFile string        `json:"thinkFile"`

	// Lifetime bounds.
	Duration   time.Duration `json:"duration"`
	MaxCommits int           `json:"maxCommits"`
	TxnTimeout time.Duration `json:"txnTimeout"`
	Drain      time.Duration `json:"drain"`

	// Reproducibility.
	Seed     uint64 `json:"seed"`
	RunID    string `json:"runId"`
	ClientID string `json:"clientId"` // set at startup, written here

	// Locking knobs.
	LeaseTTL time.Duration `json:"leaseTtlMs"`

	// Fault flags (#9).
	CrashAgentAfter time.Duration `json:"crashAgentAfter"`
	RogueRenewer    bool          `json:"rogueRenewer"`

	// Observability.
	MetricsPort int `json:"metricsPort"`

	// Captured at startup for the run-config file.
	GitCommit    string `json:"gitCommit"`
	Hostname     string `json:"hostname"`
	InstanceType string `json:"instanceType"`
	GoVersion    string `json:"goVersion"`
}

// Workload is a configured but not-yet-running generator. Fields are set by
// cmd/workload; Run blocks until the generator finishes.
type Workload struct {
	Cfg     Config
	Client  *client.Client
	Hist    *History
	Metrics *AgentMetrics
	// ThinkSamples is the pre-loaded think-time file (Config.ThinkFile).
	// Loaded once at startup so every agent samples from the same slice
	// with its own PRNG; avoids re-reading the file N times and a silent
	// fallback-to-fixed if the file was deleted between validation and
	// agent start.
	ThinkSamples []time.Duration
	// Shared commit counter: every committed transaction Add(1)s this, and
	// the run supervisor stops starting new transactions when it reaches
	// Cfg.MaxCommits. Atomic so no stripe is needed for the common path.
	commits atomic.Int64
	// stopNewTxns fires when either the duration or max-commits limit hits.
	// Agents check it in their outer loop so in-flight transactions still
	// get to finish or abandon per the drain policy.
	stopNewTxns atomic.Bool
	// histErr latches the first history-write error so a failing disk does
	// not produce a run whose history silently stops partway through.
	// Run surfaces it after agents drain. Guarded by histMu because
	// atomic.Value can panic on inconsistent concrete error types.
	histMu  sync.Mutex
	histErr error
	// rogueHolds is closed once the rogue renewer holds its first lease, so
	// Run can start the other agents after it (#9). Nil when there is no
	// rogue.
	rogueHolds chan struct{}
	rogueOnce  sync.Once
}

// rogueHeadStart is the longest Run waits for the rogue renewer's first lease
// before it starts the other agents anyway.
const rogueHeadStart = 5 * time.Second

// SetHistErr latches err if nothing has been latched yet.
func (w *Workload) SetHistErr(err error) {
	if err == nil {
		return
	}
	w.histMu.Lock()
	defer w.histMu.Unlock()
	if w.histErr == nil {
		w.histErr = err
	}
}

// HistErr returns the latched history-write error, or nil.
func (w *Workload) HistErr() error {
	w.histMu.Lock()
	defer w.histMu.Unlock()
	return w.histErr
}

// WriteRunConfig writes the config and some captured environment to
// run-<run>-<clientId>.json. Called once at the start of the run.
func (c *Config) WriteRunConfig(path string) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// CaptureEnv fills GitCommit, Hostname, and InstanceType in place. Failures
// leave the field empty: a workload run should not abort because the host's
// git commit is unreadable.
func (c *Config) CaptureEnv() {
	if out, err := exec.Command("git", "rev-parse", "HEAD").Output(); err == nil {
		c.GitCommit = strings.TrimSpace(string(out))
	}
	if h, err := os.Hostname(); err == nil {
		c.Hostname = h
	}
	// EC2 metadata is best-effort; a failure here is fine, the sweeps in
	// #12 may re-record it from outside the workload process.
	c.InstanceType = os.Getenv("CASS_INSTANCE_TYPE")
	c.GoVersion = goVersion()
}

// Run spawns the agents and returns when every one of them has finished (or
// abandoned) its in-flight transaction. Writes a final_state event per key
// after all agents have stopped, then returns.
func (w *Workload) Run(ctx context.Context) error {
	if w.Cfg.Agents < 1 {
		return errors.New("--agents must be >= 1")
	}
	if w.Cfg.Keys < 1 {
		return errors.New("--keys must be >= 1")
	}
	// Run lifetime: ctx bounds the whole run. --duration is enforced by
	// stopNewTxns (soft stop: in-flight transactions still get to finish or
	// abandon). --drain is enforced on top: after stopNewTxns fires, if
	// in-flight transactions have not finished within --drain, the agent
	// context is cancelled so they abandon promptly.
	//
	// We use a separate agentCtx that cancels on either (ctx, drain-deadline)
	// so a slow txn-timeout does not keep a 30s run alive for ten minutes.
	agentCtx, agentCancel := context.WithCancel(ctx)
	defer agentCancel()

	// Trip the stopNewTxns flag at the earlier of --duration or --max-commits.
	stopDeadline := time.NewTimer(w.Cfg.Duration)
	defer stopDeadline.Stop()
	limitsDone := make(chan struct{})
	go w.watchLimits(agentCtx, stopDeadline, limitsDone)

	var wg sync.WaitGroup
	start := func(i int) {
		wg.Add(1)
		a := w.newAgent(i)
		go func() {
			defer wg.Done()
			a.loop(agentCtx)
		}()
	}
	// With --rogue-renewer under locking, agent 0 starts alone and the others
	// start once it holds a lease. Started together, the rogue can lose every
	// acquire for the whole run: an agent that has waited a while backs off
	// up to 2s between tries, so the agents that just committed keep winning
	// the key, and there is never a lease to cut off (#9 found this).
	first := 0
	if w.Cfg.RogueRenewer && w.Cfg.Strategy == api.Locking {
		w.rogueHolds = make(chan struct{})
		start(0)
		first = 1
		wait := time.NewTimer(rogueHeadStart)
		select {
		case <-w.rogueHolds:
		case <-wait.C:
		case <-limitsDone:
		case <-ctx.Done():
		}
		wait.Stop()
	}
	for i := first; i < w.Cfg.Agents; i++ {
		start(i)
	}

	// Wait for the first of: all agents done, stopNewTxns firing, ctx done.
	// Then give in-flight transactions up to --drain to finish or abandon
	// before hard-cancelling them. --drain of 0 means "no cap, let them
	// run until txn-timeout" — supported but rarely what the user wants.
	agentsDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(agentsDone)
	}()
	select {
	case <-agentsDone:
		// All agents finished before duration fired. No drain needed.
	case <-limitsDone:
		// stopNewTxns is set. Enforce the drain cap.
		if w.Cfg.Drain > 0 {
			drainTimer := time.NewTimer(w.Cfg.Drain)
			defer drainTimer.Stop()
			select {
			case <-agentsDone:
			case <-drainTimer.C:
				agentCancel()
				<-agentsDone
			case <-ctx.Done():
				agentCancel()
				<-agentsDone
			}
		} else {
			select {
			case <-agentsDone:
			case <-ctx.Done():
				agentCancel()
				<-agentsDone
			}
		}
	case <-ctx.Done():
		agentCancel()
		<-agentsDone
	}
	// Make sure watchLimits exited; it may not have if agentsDone fired
	// before stopNewTxns.
	agentCancel()
	<-limitsDone

	// After every agent has stopped, do a final GET per key and emit
	// final_state. One 2s ctx per GET (not shared across keys) so a slow
	// cluster does not deadline-expire the later keys. Runs on
	// context.Background so the final reads still happen if --duration
	// expired a moment ago.
	for i := 0; i < w.Cfg.Keys; i++ {
		key := fmt.Sprintf("k%d", i)
		finalCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		resp, err := w.Client.Get(finalCtx, key)
		cancel()
		e := api.Event{
			TS:       NowMs(),
			Event:    api.EventFinalState,
			Strategy: string(w.Cfg.Strategy),
			Key:      key,
		}
		if err == nil {
			// Only populate read fields on a successful read; a failed GET
			// otherwise lies to the checker with value="" / version=0.
			e.ReadValue = &resp.Value
			e.ReadVersion = &resp.Version
		} else {
			s := err.Error()
			e.Result = &s
		}
		if err := w.Hist.Write(e); err != nil {
			w.SetHistErr(err)
		}
	}
	return nil
}

// watchLimits stops accepting new transactions once --duration elapses or
// --max-commits is reached. ctx cancels the watcher so Run does not leak
// the goroutine. Closes done when the flag has been set and the watcher
// is about to return.
func (w *Workload) watchLimits(ctx context.Context, deadline *time.Timer, done chan<- struct{}) {
	defer close(done)
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			w.stopNewTxns.Store(true)
			return
		case <-deadline.C:
			w.stopNewTxns.Store(true)
			return
		case <-t.C:
			if w.Cfg.MaxCommits > 0 && w.commits.Load() >= int64(w.Cfg.MaxCommits) {
				w.stopNewTxns.Store(true)
				return
			}
		}
	}
}

// pickKey returns key k0 with probability HotKeyP, else a uniform key.
// "k0 included" in the uniform draw matches the ticket so the uniform case
// is a strict superset of the hot-key draw.
func (w *Workload) pickKey(rng *rand.Rand) string {
	if w.Cfg.HotKeyP > 0 && rng.Float64() < w.Cfg.HotKeyP {
		return "k0"
	}
	return fmt.Sprintf("k%d", rng.IntN(w.Cfg.Keys))
}

// agentSeed derives a stable per-agent seed from the run seed and agent
// index. Any mixing function that spreads bits is fine; splitmix64 avoids
// pulling a hash dependency.
func agentSeed(runSeed uint64, idx int) uint64 {
	z := runSeed + uint64(idx)*0x9E3779B97F4A7C15
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB
	return z ^ (z >> 31)
}

// goVersion is captured in the run config so an experiment can be rebuilt
// against the same compiler version if needed.
func goVersion() string { return runtime.Version() }
