package workload

import (
	"context"
	"errors"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/pkg/client"
)

// agent is one worker goroutine. It owns its PRNGs and its think source so
// a fixed run seed makes its sequence deterministic even when other agents
// race.
type agent struct {
	w       *Workload
	id      string
	rng     *rand.Rand // key picker + locking jitter
	backoff *Backoff
	think   ThinkSource
	// crashAt is set when --crash-agent-after names this agent (idx 0 only).
	crashAt time.Time
	// rogue is true when --rogue-renewer names this agent (idx 0 only).
	rogue bool
	// crashed is set once the crash has been logged inside a transaction.
	crashed bool
}

// newAgent wires per-agent state. Only agent 0 can be the crash or rogue
// target: #9's fault-injection is a single-agent probe, not a population
// event.
func (w *Workload) newAgent(idx int) *agent {
	seed := agentSeed(w.Cfg.Seed, idx)
	a := &agent{
		w:       w,
		id:      w.Client.IDs().AgentID(idx),
		rng:     rand.New(rand.NewPCG(seed, seed^0xC6BC279692B5C323)),
		backoff: NewBackoff(seed^0x12345, 50*time.Millisecond, 2*time.Second),
	}
	if len(w.ThinkSamples) > 0 {
		a.think = NewSampledThink(w.ThinkSamples, seed^0xBEEFCAFE)
	} else {
		a.think = FixedThink{D: w.Cfg.Think}
	}
	if idx == 0 && w.Cfg.CrashAgentAfter > 0 {
		a.crashAt = time.Now().Add(w.Cfg.CrashAgentAfter)
	}
	if idx == 0 && w.Cfg.RogueRenewer {
		a.rogue = true
	}
	return a
}

// loop runs one transaction after another until either the supervisor says
// to stop or ctx fires. A transaction in flight is not interrupted: the
// agent either commits it or abandons it on its own txn-timeout.
//
// If --crash-agent-after has fired for this agent, the loop stops cold —
// no further GETs, no further commits — so the checker in #8 sees a
// genuinely stuck agent instead of a GET+abandon cycle every txn-timeout.
func (a *agent) loop(ctx context.Context) {
	for {
		if a.w.stopNewTxns.Load() {
			return
		}
		// Park only once the crash has been logged inside a transaction. If
		// the crash time passed between transactions, run one more: it stops
		// at its first crash check, which under locking is right after the
		// acquire (so the agent dies holding a lease) and under OCC is after
		// the read (so it dies between read and commit), as #9 asks.
		if a.crashed {
			a.waitStopped(ctx)
			return
		}
		select {
		case <-ctx.Done():
			return
		default:
		}
		a.runTxn(ctx)
	}
}

// waitStopped parks a faulted agent until the run is winding down: either
// the agent context is cancelled or the supervisor has stopped starting new
// transactions. A crashed or rogue agent must NOT park on ctx.Done alone —
// ctx is only cancelled when Run's drain timer fires, which defaults to
// --txn-timeout (10m), so a parked agent would hold the drain phase open
// for ten minutes after a 30s run.
func (a *agent) waitStopped(ctx context.Context) {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		if a.w.stopNewTxns.Load() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sleepUntilRenew waits d before the rogue agent's next renewal, but wakes
// early if the run winds down. Returns false when the agent should stop.
// The 100ms granularity bounds how much a long --lease-ttl can stretch the
// drain phase.
func (a *agent) sleepUntilRenew(ctx context.Context, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if a.w.stopNewTxns.Load() {
			return false
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return true
		}
		if remaining > 100*time.Millisecond {
			remaining = 100 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(remaining):
		}
	}
}

// txnState accumulates the waiting/unavailable time we report on txn_done /
// txn_abandoned, and the think time thrown away by rejected attempts.
type txnState struct {
	txn     *client.Txn
	key     string
	start   time.Time
	wait    time.Duration
	unavail time.Duration
	// lastFailWasUnavailable marks the previous attempt as having failed
	// because a node was unreachable (rather than lost on contention). The
	// outer loop uses it to account the next backoff sleep as unavailableMs
	// instead of waitMs; the attempt code resets it to false on every new
	// attempt entry.
	lastFailWasUnavailable bool
}

// runTxn drives one logical transaction to completion. The strategy picks
// how attempts are shaped; the retry/abandonment envelope is the same for
// all three per the ticket's "fair to both strategies" rule.
func (a *agent) runTxn(ctx context.Context) {
	ts := &txnState{
		txn:   a.w.Client.IDs().NewTxn(),
		key:   a.w.pickKey(a.rng),
		start: time.Now(),
	}
	// txnCtx bounds a single transaction's total elapsed time. We never give
	// up after a fixed number of attempts — only when this deadline fires —
	// so a locking run with many waiters does not incorrectly mark lock
	// contention as a failure.
	txnCtx, cancel := context.WithTimeout(ctx, a.w.Cfg.TxnTimeout)
	defer cancel()

	var (
		done    bool
		retries int
	)
	for !done {
		switch a.w.Cfg.Strategy {
		case api.Baseline:
			done = a.attemptBaseline(txnCtx, ts)
		case api.OCC:
			done = a.attemptOCC(txnCtx, ts)
		case api.Locking:
			done = a.attemptLocking(txnCtx, ts)
		}
		if done {
			break
		}
		// Not done: sleep with jittered backoff before the next attempt.
		// Account the ACTUAL time slept (not the planned duration) as either
		// waitMs (lock contention / OCC conflict) or unavailableMs (node
		// unreachable). Pre-charging the planned duration would over-count
		// when ctx fires in the middle of the sleep.
		sleep := a.backoff.Duration(retries)
		retries++
		if sleep > 0 {
			wasUnavailable := ts.lastFailWasUnavailable
			ts.lastFailWasUnavailable = false
			sleepStart := time.Now()
			select {
			case <-txnCtx.Done():
			case <-time.After(sleep):
			}
			actual := time.Since(sleepStart)
			if wasUnavailable {
				ts.unavail += actual
				a.w.Metrics.Unavailable.WithLabelValues(string(a.w.Cfg.Strategy)).Add(actual.Seconds())
			} else {
				ts.wait += actual
				a.w.Metrics.Wait.WithLabelValues(string(a.w.Cfg.Strategy)).Add(actual.Seconds())
			}
		}
		if txnCtx.Err() != nil {
			a.emitTxnResult(ts, api.EventTxnAbandoned, nil, nil)
			return
		}
	}
}

// emitTxnResult writes a txn_done or txn_abandoned event with cumulative
// durations and also drives the Prometheus counters. committedVersion is
// nil on abandonment.
func (a *agent) emitTxnResult(ts *txnState, event string, committedVersion *uint64, result *string) {
	a.histWrite(api.Event{
		TS:               NowMs(),
		Event:            event,
		TxnID:            strPtr(ts.txn.ID()),
		AgentID:          strPtr(a.id),
		Strategy:         string(a.w.Cfg.Strategy),
		Key:              ts.key,
		CommittedVersion: committedVersion,
		Result:           result,
		WaitMs:           ts.wait.Milliseconds(),
		UnavailableMs:    ts.unavail.Milliseconds(),
		// No WastedMs here. Every attempt that threw think time away already
		// logged it on its own event (commit_conflict, commit_rejected,
		// lease_expired), and the checker adds those up. Repeating the total
		// here counted the same time twice on txn_abandoned (#9 found this
		// in the rogue run: held 8 s, wastedMs 16 s).
	})
	outcome := "done"
	if event == api.EventTxnAbandoned {
		outcome = "abandoned"
	}
	a.w.Metrics.Txns.WithLabelValues(string(a.w.Cfg.Strategy), outcome).Inc()
	a.w.Metrics.Duration.WithLabelValues(string(a.w.Cfg.Strategy)).Observe(time.Since(ts.start).Seconds())
	if event == api.EventTxnDone {
		// Trip the stop flag here rather than leaving it to watchLimits'
		// 100ms ticker: at a few ms per transaction the polling window let
		// --max-commits overshoot by ~18% on small targets. The ticker
		// stays as a backstop for the --duration path.
		if n := a.w.commits.Add(1); a.w.Cfg.MaxCommits > 0 && n >= int64(a.w.Cfg.MaxCommits) {
			a.w.stopNewTxns.Store(true)
		}
	}
}

// Reasons written in the result field of txn_abandoned for the #9 faults.
// tools/faultstats looks for them to find when each fault happened.
const (
	ReasonAgentCrashed = "agent crashed"
	ReasonRogueCutOff  = "rogue renewer cut off at max lifetime"
)

// crash ends the transaction as crashed and makes loop() park the agent.
func (a *agent) crash(ts *txnState) {
	a.crashed = true
	a.emitTxnResult(ts, api.EventTxnAbandoned, nil, strPtr(ReasonAgentCrashed))
}

// strPtr is a one-liner so struct literals with optional strings read like
// plain assignments.
func strPtr(s string) *string { return &s }

func u64Ptr(v uint64) *uint64 { return &v }

// histWrite is the only call into the history writer. It latches the first
// error on Workload so a failing disk never leaves a run with a silently
// truncated history (bufio.Writer latches too, which would turn every later
// Write into a no-op from the caller's view).
func (a *agent) histWrite(e api.Event) {
	if err := a.w.Hist.Write(e); err != nil {
		a.w.SetHistErr(err)
	}
}

// think waits for the agent's think time, counting toward wasted on failure.
// If the agent is the crash target and crashAt has passed, think panics the
// agent's goroutine so the run surfaces a stuck agent to the checker (#9).
// think1 returns the think duration and how the think ended. crashed is
// true when --crash-agent-after has fired: the caller must ABANDON the
// transaction, not retry it. Returning "retry" here would send the outer
// loop back for another read, so a crashed agent would keep issuing GETs
// until --txn-timeout instead of going quiet.
func (a *agent) think1(ctx context.Context, ts *txnState) (d time.Duration, ok, crashed bool) {
	d = a.think.Next()
	if !a.crashAt.IsZero() && time.Now().After(a.crashAt) {
		// --crash-agent-after fires mid-think: stop sending any more
		// requests from this agent. No renewal, no release, no commit —
		// exactly what #9's fault names. loop() parks the agent on its
		// next pass so the drain phase is not held open.
		return 0, false, true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	// If the crash falls inside this think, fire it mid-think rather than
	// at the next think boundary. Checking only on entry would let the
	// in-progress think finish and its commit go out, so a "crashed" agent
	// could still write up to one think-time after the fault.
	var crashC <-chan time.Time
	if !a.crashAt.IsZero() {
		if untilCrash := time.Until(a.crashAt); untilCrash < d {
			ct := time.NewTimer(untilCrash)
			defer ct.Stop()
			crashC = ct.C
		}
	}
	select {
	case <-ctx.Done():
		return 0, false, false
	case <-crashC:
		return 0, false, true
	case <-t.C:
		return d, true, false
	}
}

// reasonForError maps a client error to the metric reason label on wasted.
func reasonForError(result string) string {
	switch result {
	case api.ResultConflict:
		return "conflict"
	case api.ResultRejected:
		return "rejected"
	}
	return "conflict"
}

// --- baseline strategy ---------------------------------------------------

func (a *agent) attemptBaseline(ctx context.Context, ts *txnState) bool {
	attemptID, requestID := ts.txn.NextAttempt()
	a.histWrite(api.Event{
		TS: NowMs(), Event: api.EventReadInvoke,
		TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
		Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
	})
	got, err := a.w.Client.Get(ctx, ts.key)
	if err != nil {
		if a.unavailable(ts, err) {
			a.emitTxnResult(ts, api.EventTxnAbandoned, nil, strPtr(err.Error()))
			return true
		}
		return false
	}
	a.histWrite(api.Event{
		TS: NowMs(), Event: api.EventReadOK,
		TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
		Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
		ReadValue: strPtr(got.Value), ReadVersion: u64Ptr(got.Version),
	})
	thinkD, ok, crashed := a.think1(ctx, ts)
	if crashed {
		a.crash(ts)
		return true
	}
	if !ok {
		return false
	}
	nextVal := counterInc(got.Value)
	a.histWrite(api.Event{
		TS: NowMs(), Event: api.EventCommitInvoke,
		TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
		RequestID: strPtr(requestID), Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
		ReadValue: strPtr(got.Value), ReadVersion: u64Ptr(got.Version),
		ProposedValue: strPtr(nextVal), ThinkMs: thinkD.Milliseconds(),
	})
	return a.commitLoop(ctx, ts, attemptID, requestID, nextVal, thinkD, func(ctx context.Context) (api.CommitResponse, error) {
		return a.w.Client.Put(ctx, ts.key, nextVal, requestID)
	})
}

// commitLoop sends the commit, retries on Unknown with the same requestId
// until resolved or txn-timeout, and emits the right event.
func (a *agent) commitLoop(ctx context.Context, ts *txnState, attemptID, requestID, nextVal string, thinkD time.Duration, send func(ctx context.Context) (api.CommitResponse, error)) bool {
	retries := 0
	for {
		resp, err := send(ctx)
		if err == nil {
			ver := resp.Version
			switch resp.Result {
			case api.ResultCommitted:
				a.histWrite(api.Event{
					TS: NowMs(), Event: api.EventCommitOK,
					TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
					RequestID: strPtr(requestID), Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
					ProposedValue: strPtr(nextVal), CommittedVersion: u64Ptr(ver),
					Result: strPtr(resp.Result), ThinkMs: thinkD.Milliseconds(),
				})
				a.emitTxnResult(ts, api.EventTxnDone, u64Ptr(ver), strPtr(resp.Result))
				return true
			case api.ResultConflict, api.ResultRejected:
				ev := api.EventCommitConflict
				if resp.Result == api.ResultRejected {
					ev = api.EventCommitRejected
				}
				a.histWrite(api.Event{
					TS: NowMs(), Event: ev,
					TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
					RequestID: strPtr(requestID), Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
					ProposedValue: strPtr(nextVal), Result: strPtr(resp.Result),
					ThinkMs: thinkD.Milliseconds(), WastedMs: thinkD.Milliseconds(),
				})
				a.w.Metrics.Wasted.WithLabelValues(string(a.w.Cfg.Strategy), reasonForError(resp.Result)).Add(thinkD.Seconds())
				return false
			default:
				// Server returned an unexpected result string with no HTTP
				// error. Looping on commit_unknown would spin until txn
				// timeout for a deterministic server bug. Abandon instead.
				s := "unexpected server result: " + resp.Result
				a.histWrite(api.Event{
					TS: NowMs(), Event: api.EventCommitRejected,
					TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
					RequestID: strPtr(requestID), Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
					ProposedValue: strPtr(nextVal), Result: strPtr(s),
					ThinkMs: thinkD.Milliseconds(), WastedMs: thinkD.Milliseconds(),
				})
				a.w.Metrics.Wasted.WithLabelValues(string(a.w.Cfg.Strategy), "rejected").Add(thinkD.Seconds())
				a.emitTxnResult(ts, api.EventTxnAbandoned, nil, strPtr(s))
				return true
			}
		}
		// Error path: Unknown stays in the same attempt (same requestId);
		// Retryable also loops here but with a new attemptId would be
		// equivalent since the request did not land. For simplicity and
		// safety we always re-send with the same requestId: #4's dedup
		// absorbs the duplicate on the server side if the first write did
		// land.
		var cerr *client.Error
		if errors.As(err, &cerr) && cerr.Class == client.Bug {
			// A 400 is caller-side and deterministically bad: retrying would
			// just reproduce it. Record wasted work and abandon the whole
			// transaction so the outer loop does not spin for --txn-timeout.
			s := cerr.Error()
			a.histWrite(api.Event{
				TS: NowMs(), Event: api.EventCommitRejected,
				TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
				RequestID: strPtr(requestID), Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
				ProposedValue: strPtr(nextVal), Result: strPtr(s),
				ThinkMs: thinkD.Milliseconds(), WastedMs: thinkD.Milliseconds(),
			})
			a.w.Metrics.Wasted.WithLabelValues(string(a.w.Cfg.Strategy), "rejected").Add(thinkD.Seconds())
			a.emitTxnResult(ts, api.EventTxnAbandoned, nil, strPtr(s))
			return true
		}
		a.histWrite(api.Event{
			TS: NowMs(), Event: api.EventCommitUnknown,
			TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
			RequestID: strPtr(requestID), Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
			ProposedValue: strPtr(nextVal), ThinkMs: thinkD.Milliseconds(),
		})
		// Wait before retrying — count the ACTUAL time slept (not the
		// planned duration) as unavailable: the node was unreachable or
		// 5xx'd. Pre-charging would over-count on ctx-done.
		sleep := a.backoff.Duration(retries)
		retries++
		sleepStart := time.Now()
		var ctxDone bool
		select {
		case <-ctx.Done():
			ctxDone = true
		case <-time.After(sleep):
		}
		actual := time.Since(sleepStart)
		ts.unavail += actual
		a.w.Metrics.Unavailable.WithLabelValues(string(a.w.Cfg.Strategy)).Add(actual.Seconds())
		if ctxDone {
			a.emitTxnResult(ts, api.EventTxnAbandoned, nil, nil)
			return true // stop the outer loop; txn is done (abandoned)
		}
	}
}

// unavailable records an unreachable-node sleep and bumps the metric.
// Returns true when the error is a Bug-class (HTTP 400): the server is
// deterministically rejecting us, so the caller must abandon the txn
// rather than retry forever. Callers that get true should emit
// txn_abandoned and return "done" to the outer loop.
func (a *agent) unavailable(ts *txnState, err error) (fatal bool) {
	var cerr *client.Error
	if errors.As(err, &cerr) && cerr.Class == client.Bug {
		return true
	}
	ts.unavail += 10 * time.Millisecond
	ts.lastFailWasUnavailable = true
	a.w.Metrics.Unavailable.WithLabelValues(string(a.w.Cfg.Strategy)).Add(0.01)
	return false
}

// counterInc parses a value as an unsigned integer and returns value+1 as
// a decimal string. An unparseable or empty value starts the counter at 1
// so a fresh key does not stop the workload. ParseUint avoids the signed
// overflow footgun that strconv.Atoi would hit at math.MaxInt64; a 64-bit
// workload would never reach that in practice but the overflow would
// otherwise produce negative values.
func counterInc(v string) string {
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		n = 0
	}
	if n == ^uint64(0) {
		// Saturate rather than wrap; keeps the counter monotone.
		return strconv.FormatUint(n, 10)
	}
	return strconv.FormatUint(n+1, 10)
}

// --- occ strategy --------------------------------------------------------

func (a *agent) attemptOCC(ctx context.Context, ts *txnState) bool {
	attemptID, requestID := ts.txn.NextAttempt()
	a.histWrite(api.Event{
		TS: NowMs(), Event: api.EventReadInvoke,
		TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
		Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
	})
	got, err := a.w.Client.Get(ctx, ts.key)
	if err != nil {
		if a.unavailable(ts, err) {
			a.emitTxnResult(ts, api.EventTxnAbandoned, nil, strPtr(err.Error()))
			return true
		}
		return false
	}
	a.histWrite(api.Event{
		TS: NowMs(), Event: api.EventReadOK,
		TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
		Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
		ReadValue: strPtr(got.Value), ReadVersion: u64Ptr(got.Version),
	})
	thinkD, ok, crashed := a.think1(ctx, ts)
	if crashed {
		a.crash(ts)
		return true
	}
	if !ok {
		return false
	}
	nextVal := counterInc(got.Value)
	a.histWrite(api.Event{
		TS: NowMs(), Event: api.EventCommitInvoke,
		TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
		RequestID: strPtr(requestID), Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
		ReadValue: strPtr(got.Value), ReadVersion: u64Ptr(got.Version),
		ProposedValue: strPtr(nextVal), ThinkMs: thinkD.Milliseconds(),
	})
	return a.commitLoop(ctx, ts, attemptID, requestID, nextVal, thinkD, func(ctx context.Context) (api.CommitResponse, error) {
		return a.w.Client.CommitOCC(ctx, ts.key, got.Version, nextVal, requestID)
	})
}

// --- locking strategy ----------------------------------------------------

func (a *agent) attemptLocking(ctx context.Context, ts *txnState) bool {
	// Acquire with a wait-when-held poll loop. Lease polls while held are
	// counted as waitMs, not as failed attempts, per the ticket's "fair"
	// rule.
	var lease api.LeaseResponse
	for {
		if ctx.Err() != nil {
			a.emitTxnResult(ts, api.EventTxnAbandoned, nil, nil)
			return true
		}
		resp, err := a.w.Client.AcquireLease(ctx, ts.key, a.w.Cfg.LeaseTTL.Milliseconds())
		if err != nil {
			if a.unavailable(ts, err) {
				a.emitTxnResult(ts, api.EventTxnAbandoned, nil, strPtr(err.Error()))
				return true
			}
			return false
		}
		switch resp.Result {
		case api.ResultAcquired:
			a.histWrite(api.Event{
				TS: NowMs(), Event: api.EventLeaseAcquired,
				TxnID: strPtr(ts.txn.ID()), AgentID: strPtr(a.id),
				Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
				LeaseID: strPtr(resp.LeaseID), FencingGeneration: u64Ptr(resp.FencingGeneration),
				Result: strPtr(resp.Result),
			})
			lease = resp
			// Let Run start the other agents (see rogueHolds).
			if a.rogue && a.w.rogueHolds != nil {
				a.w.rogueOnce.Do(func() { close(a.w.rogueHolds) })
			}
		case api.ResultHeld:
			a.histWrite(api.Event{
				TS: NowMs(), Event: api.EventLeaseHeld,
				TxnID: strPtr(ts.txn.ID()), AgentID: strPtr(a.id),
				Strategy: string(a.w.Cfg.Strategy), Key: ts.key, Result: strPtr(resp.Result),
			})
			// Poll with a modest jitter; this time counts as waitMs. Charge
			// the ACTUAL time slept so a ctx-done mid-sleep does not inflate
			// wait by the full backoff duration.
			wait := a.backoff.Duration(0)
			waitStart := time.Now()
			var ctxDone bool
			select {
			case <-ctx.Done():
				ctxDone = true
			case <-time.After(wait):
			}
			actual := time.Since(waitStart)
			ts.wait += actual
			a.w.Metrics.Wait.WithLabelValues(string(a.w.Cfg.Strategy)).Add(actual.Seconds())
			if ctxDone {
				a.emitTxnResult(ts, api.EventTxnAbandoned, nil, nil)
				return true
			}
			continue
		default:
			// Server returned something other than acquired/held (should not
			// happen per docs/api.md section 2.1, but a buggy node would
			// otherwise send us into Get+CommitLocked with an empty leaseId).
			// Treat as abandoned.
			a.emitTxnResult(ts, api.EventTxnAbandoned, nil, strPtr(resp.Result))
			return true
		}
		break
	}

	// Crash holding the lease, before sending anything else: no read, no
	// renew, no release. The lease must free on its own within one TTL.
	if !a.crashAt.IsZero() && time.Now().After(a.crashAt) {
		a.crash(ts)
		return true
	}

	attemptID, requestID := ts.txn.NextAttempt()
	a.histWrite(api.Event{
		TS: NowMs(), Event: api.EventReadInvoke,
		TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
		Strategy: string(a.w.Cfg.Strategy), Key: ts.key, LeaseID: strPtr(lease.LeaseID),
	})
	got, err := a.w.Client.Get(ctx, ts.key)
	if err != nil {
		fatal := a.unavailable(ts, err)
		_ = a.release(ts.key, lease.LeaseID)
		if fatal {
			a.emitTxnResult(ts, api.EventTxnAbandoned, nil, strPtr(err.Error()))
			return true
		}
		return false
	}
	a.histWrite(api.Event{
		TS: NowMs(), Event: api.EventReadOK,
		TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
		Strategy: string(a.w.Cfg.Strategy), Key: ts.key, LeaseID: strPtr(lease.LeaseID),
		ReadValue: strPtr(got.Value), ReadVersion: u64Ptr(got.Version),
	})

	// Think in slices and renew between them so a stuck agent stops
	// renewing, per TA feedback. Renewal cadence is TTL/3.
	target := a.think.Next()
	renewEvery := a.w.Cfg.LeaseTTL / 3
	if renewEvery <= 0 {
		renewEvery = 500 * time.Millisecond
	}
	// Rogue renewer: keep the lease forever and never commit, so #9 can
	// test the server's max-lifetime cap. This is a separate loop from the
	// normal think-slice logic because the normal loop exits on
	// time.Since >= target and would otherwise fall through to CommitLocked.
	if a.rogue {
		holdStart := time.Now()
		for {
			rr, err := a.w.Client.RenewLease(ctx, ts.key, lease.LeaseID, a.w.Cfg.LeaseTTL.Milliseconds())
			if err != nil {
				if a.unavailable(ts, err) {
					a.emitTxnResult(ts, api.EventTxnAbandoned, nil, strPtr(err.Error()))
					return true
				}
				return false
			}
			// The server cut the lease off at --lease-max-lifetime. Log it so
			// the history shows when the cap fired (#9 measures this), and end
			// the transaction. The next one acquires and holds again.
			if rr.Result == api.ResultExpired {
				held := time.Since(holdStart)
				a.histWrite(api.Event{
					TS: NowMs(), Event: api.EventLeaseExpired,
					TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
					Strategy: string(a.w.Cfg.Strategy), Key: ts.key, LeaseID: strPtr(lease.LeaseID),
					Result:  strPtr(rr.Result),
					ThinkMs: held.Milliseconds(), WastedMs: held.Milliseconds(),
				})
				// The rogue renews on schedule, so the only way its lease dies
				// is the max-lifetime cap: use that label (docs/api.md section
				// 4). An ordinary agent's expired renewal stays renew_failed,
				// since the renew answer does not say which limit ended it.
				a.w.Metrics.Wasted.WithLabelValues(string(a.w.Cfg.Strategy), "max_lifetime").Add(held.Seconds())
				a.emitTxnResult(ts, api.EventTxnAbandoned, nil, strPtr(ReasonRogueCutOff))
				return true
			}
			// Stop once the supervisor winds the run down, not only on
			// ctx.Done: ctx is cancelled by Run's drain timer, which
			// defaults to --txn-timeout (10m), so parking on it alone
			// would stretch the run by ten minutes. Intentionally do NOT
			// release — the fault is a lease left held until the server's
			// max-lifetime cap fires.
			//
			// Abandon (return true) rather than retry (return false): the
			// outer loop only abandons once txnCtx fires, so returning
			// false here would re-acquire and re-stall in a tight spin
			// until --txn-timeout.
			if !a.sleepUntilRenew(ctx, renewEvery) {
				a.emitTxnResult(ts, api.EventTxnAbandoned, nil, strPtr("rogue renewer stopped"))
				return true
			}
		}
	}

	// Crash check before the loop as well as inside it: with --think=0
	// the loop body never runs, so a crashed agent would otherwise fall
	// straight through to CommitLocked.
	if !a.crashAt.IsZero() && time.Now().After(a.crashAt) {
		a.crash(ts)
		return true
	}
	thinkStart := time.Now()
	for time.Since(thinkStart) < target {
		if !a.crashAt.IsZero() && time.Now().After(a.crashAt) {
			// Abandon rather than retry; and intentionally do NOT release
			// the lease — a crashed holder is the fault being injected.
			a.crash(ts)
			return true
		}
		// Sleep one slice. Shorten it when the crash falls inside this
		// slice so the fault lands promptly instead of at the next
		// renewal boundary (up to TTL/3 later).
		slice := renewEvery
		if remaining := target - time.Since(thinkStart); remaining < slice {
			slice = remaining
		}
		if !a.crashAt.IsZero() {
			if untilCrash := time.Until(a.crashAt); untilCrash > 0 && untilCrash < slice {
				slice = untilCrash
			}
		}
		select {
		case <-ctx.Done():
			_ = a.release(ts.key, lease.LeaseID)
			return false
		case <-time.After(slice):
		}
		if time.Since(thinkStart) >= target {
			break
		}
		// Renew between slices.
		rr, err := a.w.Client.RenewLease(ctx, ts.key, lease.LeaseID, a.w.Cfg.LeaseTTL.Milliseconds())
		if err != nil {
			fatal := a.unavailable(ts, err)
			// Renew failed but the lease may still be held server-side (we
			// only lost the response). Best-effort release so the next
			// attempt isn't blocked for a full TTL.
			_ = a.release(ts.key, lease.LeaseID)
			if fatal {
				a.emitTxnResult(ts, api.EventTxnAbandoned, nil, strPtr(err.Error()))
				return true
			}
			return false
		}
		if rr.Result == api.ResultExpired {
			a.histWrite(api.Event{
				TS: NowMs(), Event: api.EventLeaseExpired,
				TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
				Strategy: string(a.w.Cfg.Strategy), Key: ts.key, LeaseID: strPtr(lease.LeaseID),
				Result:  strPtr(rr.Result),
				ThinkMs: target.Milliseconds(), WastedMs: time.Since(thinkStart).Milliseconds(),
			})
			a.w.Metrics.Wasted.WithLabelValues(string(a.w.Cfg.Strategy), "renew_failed").Add(time.Since(thinkStart).Seconds())
			// Lease is gone — nothing to release.
			return false
		}
	}

	nextVal := counterInc(got.Value)
	a.histWrite(api.Event{
		TS: NowMs(), Event: api.EventCommitInvoke,
		TxnID: strPtr(ts.txn.ID()), AttemptID: strPtr(attemptID), AgentID: strPtr(a.id),
		RequestID: strPtr(requestID), Strategy: string(a.w.Cfg.Strategy), Key: ts.key,
		LeaseID: strPtr(lease.LeaseID), FencingGeneration: u64Ptr(lease.FencingGeneration),
		ReadValue: strPtr(got.Value), ReadVersion: u64Ptr(got.Version),
		ProposedValue: strPtr(nextVal), ThinkMs: target.Milliseconds(),
	})
	done := a.commitLoop(ctx, ts, attemptID, requestID, nextVal, target, func(ctx context.Context) (api.CommitResponse, error) {
		return a.w.Client.CommitLocked(ctx, ts.key, lease.LeaseID, lease.FencingGeneration, nextVal, requestID)
	})
	_ = a.release(ts.key, lease.LeaseID)
	return done
}

// release always uses a fresh short context so a cancelled txnCtx does not
// short-circuit the release RPC and leave a lease held at the server for
// its full TTL. See docs/api.md section 2.1 on terminal-side cleanup.
func (a *agent) release(key, leaseID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := a.w.Client.ReleaseLease(ctx, key, leaseID)
	return err
}
