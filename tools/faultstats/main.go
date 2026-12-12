// Command faultstats reads the history files of one fault-injection run
// (issue #9) and reports what the fault cost: how long a crashed agent's lease
// took to free, how long a rogue renewer kept a key, how many requestIds were
// retried, and how much time agents spent on unreachable nodes.
//
// Correctness is the checker's job (tools/checker). This tool only measures.
// With --expect it also checks the numbers against what the scenario should
// show and exits 1 if they are off.
//
// Times are compared only within one history file. One file is one workload
// process, so every timestamp in it comes from the same clock.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/workload"
)

const usage = `faultstats [flags] <history file or dir>...

Measures one fault-injection run (#9). With --expect, exits 1 if the numbers
are not what the scenario should show. Exit 2 means the input could not be used.

  faultstats --expect crash --lease-ttl 2s results/run1/

`

// crash is one agent stopped by --crash-agent-after.
type crash struct {
	File  string `json:"file"`
	Agent string `json:"agent"`
	Key   string `json:"key"`
	At    int64  `json:"at"`
	// LeaseFreeMs is the time from the crash to the next lease_acquired on
	// the key by another agent, or -1 if there was none (always -1 under OCC).
	LeaseFreeMs int64 `json:"leaseFreeMs"`
	// CommitsAfter counts commit_ok events by other agents after the crash.
	CommitsAfter int `json:"commitsAfter"`
}

// cutoff is one rogue renewer lease ended by the server's max lifetime.
type cutoff struct {
	File       string `json:"file"`
	Agent      string `json:"agent"`
	Key        string `json:"key"`
	AcquiredAt int64  `json:"acquiredAt"`
	ExpiredAt  int64  `json:"expiredAt"`
	HeldMs     int64  `json:"heldMs"`
	// BlockedMs is the time from the rogue's acquire to the next acquire of
	// the key by another agent, or -1 if there was none.
	BlockedMs int64 `json:"blockedMs"`
}

type stats struct {
	Strategy string   `json:"strategy"`
	Files    int      `json:"files"`
	Events   int      `json:"events"`
	Commits  int      `json:"commits"`
	Crashes  []crash  `json:"crashes"`
	Cutoffs  []cutoff `json:"cutoffs"`
	// RetriedRequests is the number of requestIds with a commit_unknown, and
	// RetriedAnswered how many of those got an answer later.
	RetriedRequests int `json:"retriedRequests"`
	RetriedAnswered int `json:"retriedAnswered"`
	// UnknownEvents counts commit_unknown events. One retried requestId can
	// have several when its retries are lost too.
	UnknownEvents int   `json:"unknownEvents"`
	UnavailableMs int64 `json:"unavailableMs"`
	// CommitsAfter counts commit_ok events after --after-ms, only on keys
	// --node owns when --node is set. -1 when --after-ms is not set.
	CommitsAfter int      `json:"commitsAfter"`
	Failures     []string `json:"failures"`
}

// event is one history line and the file it came from.
type event struct {
	api.Event
	file string
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("faultstats", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	runName := fs.String("run", "", "in a directory, read only history-NAME-*.jsonl")
	expect := fs.String("expect", "", "check the numbers for one scenario: crash, rogue, lost-response or restart")
	ttl := fs.Duration("lease-ttl", 5*time.Second, "lease TTL the run used")
	maxLife := fs.Duration("lease-max-lifetime", 120*time.Second, "lease max lifetime the run used")
	gap := fs.Duration("retry-gap", 2*time.Second, "longest an agent waits between tries (the workload's max backoff)")
	dropped := fs.Int("dropped", -1, "with --expect lost-response: replies the nodes dropped, which must equal the commit_unknown events")
	afterMs := fs.Int64("after-ms", -1, "count commits after this time (ms since the Unix epoch)")
	nodeID := fs.String("node", "", "with --after-ms: count only keys this node owns (needs --shards)")
	shardsPath := fs.String("shards", "", "shard map, for --node")
	asJSON := fs.Bool("json", false, "print JSON instead of text")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	switch *expect {
	case "", "crash", "rogue", "lost-response", "restart":
	default:
		fmt.Fprintf(stderr, "faultstats: --expect must be crash, rogue, lost-response or restart\n")
		return 2
	}
	if *expect == "restart" && *afterMs < 0 {
		fmt.Fprintln(stderr, "faultstats: --expect restart needs --after-ms")
		return 2
	}
	var owns func(key string) bool
	if *nodeID != "" {
		if *shardsPath == "" {
			fmt.Fprintln(stderr, "faultstats: --node needs --shards")
			return 2
		}
		m, err := shard.Load(*shardsPath)
		if err != nil {
			fmt.Fprintln(stderr, "faultstats:", err)
			return 2
		}
		if m.ByID(*nodeID) == nil {
			fmt.Fprintf(stderr, "faultstats: node %q is not in %s\n", *nodeID, *shardsPath)
			return 2
		}
		ring := shard.NewRing(m)
		owns = func(key string) bool {
			n := ring.OwnerNode(key)
			return n != nil && n.ID == *nodeID
		}
	}

	files, err := findFiles(fs.Args(), *runName)
	if err != nil {
		fmt.Fprintln(stderr, "faultstats:", err)
		return 2
	}
	var byFile [][]event
	for _, f := range files {
		evs, err := readFile(f)
		if err != nil {
			fmt.Fprintln(stderr, "faultstats:", err)
			return 2
		}
		byFile = append(byFile, evs)
	}

	s := measure(byFile, *afterMs, owns)
	if s.Events == 0 {
		fmt.Fprintln(stderr, "faultstats: no events in any history file")
		return 2
	}
	s.Failures = check(s, *expect, *ttl, *maxLife, *gap, *dropped)

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(s)
	} else {
		printText(stdout, s)
	}
	if len(s.Failures) > 0 {
		return 1
	}
	return 0
}

// findFiles expands directories to their history-*.jsonl files.
func findFiles(args []string, runName string) ([]string, error) {
	if len(args) == 0 {
		return nil, errors.New("no history files given")
	}
	pattern := "history-*.jsonl"
	if runName != "" {
		pattern = "history-" + runName + "-*.jsonl"
	}
	var files []string
	for _, a := range args {
		st, err := os.Stat(a)
		if err != nil {
			return nil, err
		}
		if !st.IsDir() {
			files = append(files, a)
			continue
		}
		m, err := filepath.Glob(filepath.Join(a, pattern))
		if err != nil {
			return nil, err
		}
		if len(m) == 0 {
			return nil, fmt.Errorf("no %s in %s", pattern, a)
		}
		files = append(files, m...)
	}
	sort.Strings(files)
	return files, nil
}

// readFile reads one history file. A line that does not parse is an error:
// run the checker first, it says exactly what is wrong. A last line cut off
// by a crash (no newline) is skipped.
func readFile(path string) ([]event, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []event
	r := bufio.NewReader(f)
	for n := 1; ; n++ {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var e api.Event
			if jerr := json.Unmarshal(line, &e); jerr != nil {
				if err == io.EOF {
					break // cut off by a crash
				}
				return nil, fmt.Errorf("%s:%d: %v", path, n, jerr)
			}
			out = append(out, event{e, path})
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func str(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// measure walks each file in order.
func measure(byFile [][]event, afterMs int64, owns func(string) bool) stats {
	s := stats{Crashes: []crash{}, Cutoffs: []cutoff{}, CommitsAfter: -1, Failures: []string{}}
	if afterMs >= 0 {
		s.CommitsAfter = 0
	}
	unknown := map[string]bool{}  // requestId -> had commit_unknown
	answered := map[string]bool{} // requestId -> answered after an unknown
	for _, evs := range byFile {
		if len(evs) == 0 {
			continue
		}
		s.Files++
		// Why each transaction was abandoned, to tell a rogue cut-off from
		// an ordinary failed renewal.
		reason := map[string]string{}
		for _, e := range evs {
			if e.Event.Event == api.EventTxnAbandoned {
				reason[str(e.TxnID)] = str(e.Result)
			}
		}
		lastAcquire := map[string]int{} // agent+key -> index of its latest lease_acquired
		for i, e := range evs {
			s.Events++
			if s.Strategy == "" {
				s.Strategy = e.Strategy
			}
			agent, key, req := str(e.AgentID), e.Key, str(e.RequestID)
			switch e.Event.Event {
			case api.EventCommitOK:
				s.Commits++
				if afterMs >= 0 && e.TS > afterMs && (owns == nil || owns(key)) {
					s.CommitsAfter++
				}
				if unknown[req] {
					answered[req] = true
				}
			case api.EventCommitConflict, api.EventCommitRejected:
				if unknown[req] {
					answered[req] = true
				}
			case api.EventCommitUnknown:
				s.UnknownEvents++
				unknown[req] = true
			case api.EventTxnDone:
				s.UnavailableMs += e.UnavailableMs
			case api.EventTxnAbandoned:
				s.UnavailableMs += e.UnavailableMs
				if str(e.Result) == workload.ReasonAgentCrashed {
					s.Crashes = append(s.Crashes, afterCrash(e, evs[i+1:]))
				}
			case api.EventLeaseAcquired:
				lastAcquire[agent+" "+key] = i
			case api.EventLeaseExpired:
				acq, ok := lastAcquire[agent+" "+key]
				if ok && reason[str(e.TxnID)] == workload.ReasonRogueCutOff {
					s.Cutoffs = append(s.Cutoffs, afterCutoff(evs, acq, e))
				}
			}
		}
	}
	s.RetriedRequests = len(unknown)
	s.RetriedAnswered = len(answered)
	return s
}

// afterCrash looks at the events after a crash for the lease freeing up and
// other agents still committing.
func afterCrash(c event, rest []event) crash {
	out := crash{File: c.file, Agent: str(c.AgentID), Key: c.Key, At: c.TS, LeaseFreeMs: -1}
	for _, e := range rest {
		if str(e.AgentID) == out.Agent {
			continue
		}
		if e.Event.Event == api.EventLeaseAcquired && e.Key == out.Key && out.LeaseFreeMs < 0 {
			out.LeaseFreeMs = e.TS - c.TS
		}
		if e.Event.Event == api.EventCommitOK {
			out.CommitsAfter++
		}
	}
	return out
}

// afterCutoff finds the next acquire of the rogue's key by another agent. It
// searches from the rogue's acquire, not from the cut-off, so an acquire that
// happened while the rogue still held the lease is caught by the check.
func afterCutoff(evs []event, acqIdx int, exp event) cutoff {
	acq := evs[acqIdx]
	out := cutoff{File: exp.file, Agent: str(exp.AgentID), Key: exp.Key,
		AcquiredAt: acq.TS, ExpiredAt: exp.TS, HeldMs: exp.TS - acq.TS, BlockedMs: -1}
	for _, e := range evs[acqIdx+1:] {
		if e.Event.Event == api.EventLeaseAcquired && e.Key == out.Key && str(e.AgentID) != out.Agent {
			out.BlockedMs = e.TS - acq.TS
			break
		}
	}
	return out
}

// check compares the numbers with what the scenario should show.
func check(s stats, expect string, ttl, maxLife, gap time.Duration, dropped int) []string {
	fails := []string{}
	fail := func(format string, args ...any) { fails = append(fails, fmt.Sprintf(format, args...)) }
	ms := func(d time.Duration) int64 { return d.Milliseconds() }
	switch expect {
	case "crash":
		if len(s.Crashes) == 0 {
			fail("no crashed agent in the histories (did --crash-agent-after fire before the run ended?)")
		}
		for _, c := range s.Crashes {
			if s.Strategy == string(api.Locking) {
				if c.LeaseFreeMs < 0 {
					fail("%s crashed holding %s and no other agent got the key afterwards", c.Agent, c.Key)
				} else if c.LeaseFreeMs > ms(ttl+gap) {
					fail("%s's lease on %s freed after %d ms, more than the TTL plus the retry gap (%d ms)", c.Agent, c.Key, c.LeaseFreeMs, ms(ttl+gap))
				}
			}
			if c.CommitsAfter == 0 {
				fail("no other agent committed after %s crashed", c.Agent)
			}
		}
	case "rogue":
		if len(s.Cutoffs) == 0 {
			fail("no rogue renewer was cut off (is the run longer than --lease-max-lifetime?)")
		}
		for _, c := range s.Cutoffs {
			// Renewals come every TTL/3, so the cut-off is seen at most one
			// renewal after the max lifetime.
			if c.HeldMs < ms(maxLife)-100 || c.HeldMs > ms(maxLife+ttl) {
				fail("%s held %s for %d ms, want about the max lifetime (%d ms)", c.Agent, c.Key, c.HeldMs, ms(maxLife))
			}
			switch {
			case c.BlockedMs < 0:
				fail("no other agent got %s after %s was cut off", c.Key, c.Agent)
			case c.BlockedMs < ms(maxLife)-100:
				fail("another agent got %s %d ms after %s acquired it, while the rogue still held it", c.Key, c.BlockedMs, c.Agent)
			case c.BlockedMs > ms(maxLife+ttl+gap):
				fail("%s stayed blocked %d ms, more than the max lifetime plus TTL and retry gap (%d ms)", c.Key, c.BlockedMs, ms(maxLife+ttl+gap))
			}
		}
	case "lost-response":
		if s.RetriedRequests == 0 {
			fail("no requestId was retried (is --drop-response-prob set on the nodes?)")
		}
		if s.RetriedAnswered != s.RetriedRequests {
			fail("%d of %d retried requestIds never got an answer", s.RetriedRequests-s.RetriedAnswered, s.RetriedRequests)
		}
		if dropped >= 0 && dropped != s.UnknownEvents {
			fail("the nodes dropped %d replies but the agents logged %d commit_unknown", dropped, s.UnknownEvents)
		}
	case "restart":
		if s.CommitsAfter <= 0 {
			fail("no commits after the restart on the restarted node's keys")
		}
	}
	return fails
}

func printText(w io.Writer, s stats) {
	fmt.Fprintf(w, "strategy %s, %d history file(s), %d events, %d commits\n", s.Strategy, s.Files, s.Events, s.Commits)
	for _, c := range s.Crashes {
		free := "no other agent acquired the key"
		if c.LeaseFreeMs >= 0 {
			free = fmt.Sprintf("lease free after %d ms", c.LeaseFreeMs)
		}
		if s.Strategy != string(api.Locking) {
			free = "no lease (not locking)"
		}
		fmt.Fprintf(w, "crash: %s on %s, %s, %d commits by others after\n", c.Agent, c.Key, free, c.CommitsAfter)
	}
	for _, c := range s.Cutoffs {
		blocked := "no other agent acquired the key"
		if c.BlockedMs >= 0 {
			blocked = fmt.Sprintf("key blocked %d ms", c.BlockedMs)
		}
		fmt.Fprintf(w, "rogue cut off: %s on %s, held %d ms, %s\n", c.Agent, c.Key, c.HeldMs, blocked)
	}
	fmt.Fprintf(w, "retried requestIds %d (answered %d), commit_unknown events %d\n", s.RetriedRequests, s.RetriedAnswered, s.UnknownEvents)
	fmt.Fprintf(w, "unavailableMs %d\n", s.UnavailableMs)
	if s.CommitsAfter >= 0 {
		fmt.Fprintf(w, "commits after the restart %d\n", s.CommitsAfter)
	}
	if len(s.Failures) == 0 {
		fmt.Fprintln(w, "PASS")
		return
	}
	fmt.Fprintln(w, "FAIL")
	for _, f := range s.Failures {
		fmt.Fprintln(w, "  "+f)
	}
}
