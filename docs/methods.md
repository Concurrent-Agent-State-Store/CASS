# CASS method notes

Companion to `docs/experiments.md`. The Experiments report is capped at five
pages, so the material that documents *how* the numbers were produced -- and
the mistakes corrected along the way -- lives here instead of being cut. Every
entry below is a correction to something that was wrong earlier in the
project, not a description of a design.

A single theme runs through all of it, and it is the most useful thing the
project taught: **every one of these failures produced a plausible number
rather than an error.** None crashed, none raised an exception, none printed
anything that looked wrong. Three were found only because two independent
implementations disagreed; one was found because a prediction was recorded
before the data that refuted it; one was found by testing a glob instead of
reading it. A wrong number invites checking only if something about it looks
wrong, and none of these did.

## Entries

### 7.1 Reduced commit count

Runs use 50 commits rather than the planned 200. Seed-to-seed spread is 0.1%
to 16% while the effects being measured are 2.6x to 16.7x, so the reduction
does not threaten any conclusion drawn here. It is recorded because the
committed results directory must not be read as the full-scale run;
`results/experiments/e1/PROVENANCE.md` carries the same note beside the data.

The 50 was originally passed as a `COMMITS_OVERRIDE` environment variable
while the config files still declared 200, so **the committed configs did not
reproduce the collected data** -- re-running `sweep.sh` from them gave four
times the commits of every figure in this report. The per-run `run-*.json`
recorded the real value, so provenance survived per run, but the config file
contradicted it. The generator now sets `MAX_COMMITS = 50` and the configs
declare it, so no override is needed and the committed configs reproduce the
data. Found by auditing the configs against the runs rather than by anything
failing.

### 7.2 The lease ceiling at think=30s

`run_experiment.sh:80-81` sets max lifetime to 4 x TTL, and `e1.json` sets
`lease_ttl_ms: 5000`, so the ceiling is 20s against a 30s reasoning step. A
`locking` agent therefore cannot hold its lease to commit.

**Confirmed at scale.** Full 2500s run of `think30000ms-locking-s1`
(preserved as `-invalid-20261213T222137Z` when the harness retried it):

    lease_acquired  295   lease_expired  289
    lease_held   540912   commit_invoke   0   commit_ok 0

Two details matter more than the abandonment percentage. **No commit is ever
attempted** -- zero `commit_invoke` -- which distinguishes "cannot hold a lease
long enough to finish" from "contended and losing the race"; an abandonment
rate alone does not separate those, and the second is what a reader will
assume. And the **540,912** `lease_held` events show renewal at TTL/3 succeeding over
half a million times while every lease still expires, because `lease.go:67`
caps lifetime from acquisition. Renewal cadence is irrelevant against a ceiling
measured from acquisition -- the likeliest wrong guess about why this fails.

**The linearizability checker passes on this run.** Its counts are
`committed: 0, done: 0, abandoned: 20` and `pass: true`. The store is provably
correct while completing no work whatsoever -- as clean a separation of safety
from liveness as the project produced. Nothing in the correctness argument
notices that the system is useless in this configuration, which is the reason
a checker is necessary but not sufficient, and why abandonment had to be
tracked separately. The same run accumulated 5,782s of wasted reasoning and
13,949s of lease waiting across 20 agents in a 16.7-minute wall time.

So the result is a property of the configuration, not a defect: locking at a
30s think does not merely lose, it cannot function. Only seed 1 was collected,
which is sufficient because the mechanism is deterministic rather than
statistical.

**Cost model, corrected twice.** Estimating this run's cost from the commit
target was 3x low -- a configuration that never commits does not finish early.
Estimating it from the 2500s config cap was about 2x high. Neither bound is
right: **a run that cannot commit is bounded by `--duration` plus drain**,
because duration stops new transactions regardless of how many committed. The
first attempt took 16.7 minutes against a 900s duration. The cap binds only
the retry, which gets 2x duration and 10x transaction timeout -- so the
guaranteed-useless retry is the expensive half, at up to 42 minutes.

### 7.3 Drain must equal the transaction timeout

`--drain` bounds how long in-flight transactions may finish after new ones
stop. It was briefly set below `--txn-timeout` on the reasoning that drain
need only outlast work already in flight. That reasoning is wrong:
`stopNewTxns` is checked only between transactions, never inside a
transaction, and there is no retry cap -- so `--txn-timeout` is the only
bound on an in-flight transaction's remaining life. A shorter drain lets the
drain timer hard-cancel transactions that were still progressing, and those
are emitted as `txn_abandoned` with no reason, indistinguishable from genuine
timeouts. One configuration reported 21.7% abandonment purely from this
before it was reverted; see below for the measurement that confirms it. The invariant `drain == txn_timeout` is asserted in
`cmd/workload/main_test.go`.

Turnaround was instead reduced by capping `--txn-timeout` itself at 1000s,
which leaves the invariant intact.

**The invariant was then verified empirically, by accident.** `sweep.sh:217`
moves a run aside as `<config>-invalid-<timestamp>` before retrying it rather
than deleting it, so both attempts survived: one under the broken 70s drain
and one under the restored `drain = txn_timeout`. Abandonment reason does not
separate them -- a drain cancel and a genuine timeout both arrive through the
same `ctx.Err() != nil` path and both record a nil reason, which is precisely
why the bug was invisible. Transaction *lifetime* does separate them:

| run | drain | txn_timeout | abandoned | lifetimes |
|---|---|---|---|---|
| occ-s1 | 1000s | 1000s | 5 (7.25%) | 1000, 1000, 1000, 1000, 1000 |
| occ-s3 | 70s | 3000s | 15 (21.74%) | 680 x10, 650, 620, 200, 140, 107 |

Under the correct drain, every abandoned transaction lived **exactly** its
1000s timeout: these expired naturally, having lost roughly 33 consecutive
conflict races at a 30s think. Under the broken drain, none came close to its
3000s timeout and ten were cut at exactly 680s together -- the signature of a
single `agentCancel()` felling everything in flight at once.

So the 21.74% was an artefact of the short drain and the 7.25% is a real
result: **at think=30s under OCC, about 7% of transactions never commit inside
a 1000s budget.** That is retry amplification at its limit, and it is the
natural quantitative companion to the lease-ceiling prediction in 7.2 -- OCC
degrades steeply at long think, where locking is predicted to stop entirely.

### 7.4 Transaction timeouts release their resources

A timeout that left a lease held would distort every subsequent measurement.
It does not: `--txn-timeout` is a real context deadline; the reasoning step
selects on cancellation, so a timed-out transaction stops mid-think rather
than sleeping out a think it cannot use; and lease release is issued on a
fresh context, so a cancelled transaction context cannot short-circuit the
release and strand a lease for its full TTL. Server-side TTL expiry is the
backstop.

### 7.5 A missing build directory reports itself as a WAL error

`scripts/faults/lib.sh:63` builds `storage`, `workload`, `checker` and
`waldump` once into a single temp directory and reuses it for every
configuration in the sweep. `:160` runs `waldump` after each run to dump each
node's WAL. If anything removes that directory mid-sweep, every configuration
from that point on fails, not only the run in flight, and the failure appears
at the checker stage as

    .../tmp.XXXXXXXX/waldump: No such file or directory
    waldump node-1 failed

That message points at the WAL. The WAL is fine; the binary that reads it is
gone. One E1 sweep lost a configuration this way, and the symptom is about the
most misleading place the cause could surface -- the next person to hit it
will be reading a WAL error and looking for data corruption.

The sweep builds once and then trusts the directory for its whole run, which
can be an hour or more. Verifying the binaries exist before each
configuration, and rebuilding if not, would turn a silent cascade into one
recoverable step.

### 7.6 Progress watchdogs must watch work, not reporting

A watchdog that flagged the sweep log going quiet for 8 minutes produced only
false alarms. `sweep.sh` prints one line when a configuration starts and one
when it finishes, and nothing in between, so a legitimate quiet period is as
long as the configuration itself -- 26 minutes at the `think=30000ms` cap, more
than three times the threshold. The rule held for the short-think
configurations that run first, which is why it appeared sound before reaching
the expensive ones, and it would have fired through every `locking`
configuration had it been left in place.

Liveness has to be keyed to something that advances with work rather than with
reporting. The in-flight run's `history-*.jsonl` grows on every commit, so
requiring both the log and that file to be frozen distinguishes a wedged run
from a slow one at any configuration length.

A second failure of the same kind is worth naming because it is easy to write
and hard to see. Matching a process by a substring of its command line also
matches any process that merely *mentions* it -- a monitoring loop that runs
`pgrep -f 'sweep.sh scripts/experiments'` carries that string in its own
command line, so a second watcher grepping the same pattern finds the watcher
rather than the sweep. One watchdog here reported a sweep alive on the strength
of a peer's monitoring shell while missing the real sweep, whose configuration
argument was a path the pattern did not cover. The converse also occurred: a
heartbeat keyed to `run_experiment.sh scripts/...` reported `cur=none` for a
demonstrably running configuration, because that run's configuration lived
under a scratchpad path.

Both readings are dangerous in the same direction, since "stopped" and "alive"
are each the premise for an intervention. Anchoring the match to interpreter
followed by script path, rather than to any substring, distinguishes a script
being executed from a string describing it.


### 7.7 Two bugs the wasted-time plot surfaced

Adding `wastedMs` to `tools/plots` exposed two defects in the existing
aggregation, both of which silently produced plausible-looking numbers.

**The window floor scored short runs as zero rather than excluding them.**
`aggregateRun` skipped any client whose commit window was under 1000ms, but
the skip fell through to a running sum over clients. With one history file
per run, skipping the only client left the total at 0, so a legitimate run
at think=0 -- 69 commits in a 269ms window -- was reported as **0.000
commits/s** and averaged in as a zero. Four configurations were affected,
including every think=0 and think=100ms baseline row. The floor is now 100ms
and a run that fails it is excluded from the average instead of counted as
zero.

**Wasted time per commit was inflated by the warm-up trim.** `wastedMs` is
summed over every event in the history, warm-up included, but the commit
count it was divided by had the first 10% of commits trimmed. The mismatched
denominator inflated the ratio by about 10% (38.02 became 41.64 at
think=5s). The ratio now divides by the untrimmed commit count.

**The warm-up trim was applied to the numerator but not the window.** Dropping
the first 10% of commits while measuring from the run's first event divides
0.9n commits by the whole window, understating every absolute throughput
figure by roughly the trim fraction. The window now starts at the first kept
commit.

This one was found by disagreement rather than inspection. A second tool on
the EC2 side computed the same locking/OCC ratios to the digit while
disagreeing on absolute rates -- possible precisely because a constant trim
factor **cancels in a ratio** and survives in a rate. Two independent
implementations can therefore agree perfectly on every comparative claim and
still both be wrong about the underlying numbers. Worth noting that removing
the trim altogether makes the ratios *more* conservative and misbehaves worst
where the window is shortest: at think=0 the trim moves the loopback ratio
from 1.72x to 2.51x, and at think=5s it moves it by nothing. The trim does
most of its work exactly where the data cannot support it.

A related trap, from the same root as 6.5: the 100ms window floor introduced
above excluded a run whose window was exactly 100ms. On data quantized to
whole milliseconds, a threshold expressed in the quantum's own units will
eventually land on the boundary.

**N commits span N-1 intervals.** Anchoring the window at the first kept
commit counts N completions across N-1 gaps, overstating the rate by N/(N-1)
-- about 1.6% at 62 kept commits. The window now anchors one commit earlier,
at the last dropped commit, so every counted commit completes inside it.

These are worth recording because none produced an error or an obviously
wrong figure. The first returned a clean zero, which reads as "no throughput"
rather than "not measured"; the second returned a number roughly 10% too
large, which no sanity check would catch. The wasted-time metric itself had
never been read at all -- `wastedMs` is carried on the attempt-level events
(`commit_conflict` and friends) and is not rolled up onto `txn_done`, so a
reader who aggregated only terminal events would conclude the project's
headline metric was identically zero in every run.

### 7.8 Every attempt keeps its own directory

`run_experiment.sh` began each configuration with an unconditional
`rm -rf` of its output directory, on the sound reasoning that the checker
must not see leftover `history-*` from an earlier attempt. The reasoning was
right and the implementation threw away the only copy of that attempt.

It mattered because an abandonment figure is uninterpretable without the
drain and timeout the attempt actually ran under -- which is exactly the
comparison 7.3 rests on, and that comparison survived only because
`sweep.sh:217` happens to move a run aside on its *retry* path. Any other
route to re-running a configuration destroyed the evidence silently.

Attempts are now archived rather than deleted, as
`<config>-superseded-<UTC>-<pid>`, alongside the `-invalid-<UTC>` directories
the retry path already wrote. The path is still empty when the run starts, so
the checker sees what it should.

The change needed a companion fix that is easy to miss: an archived attempt
keeps its `DONE` marker, so anything counting completions with a bare
`*/DONE` glob now double-counts. Both `sweep.sh`'s own progress line and
`tools/plots`' directory walk filter the archive markers by name. Without
that, re-running one finished configuration would have silently reported four
seeds where three exist -- a plausible wrong number, which is the failure
mode this project kept producing.

### A refuted hypothesis: 68 commits instead of 69

At think=5s the EC2 locking run committed 68 where every other configuration
committed 69. The obvious reading was a lease effect -- a 5s think against a
5s TTL is exactly where a marginal renewal path would show itself. That
reading was checked and **refuted**.

The event census for that run is `lease_acquired` 68, `commit_ok` 68,
`txn_done` 68, every result `committed`, and **no** `lease_expired`,
`lease_lost`, renewal failure, abandonment or conflict event -- in that
configuration or in any of the four. 68 is simply where the cutoff fell: the
workload stops issuing new transactions at `max_commits`, and agents already
mid-transaction finish, giving 50 + 18 at think=5s and 50 + 19 at think=1s.
The gap between the 50th and 51st commit is exactly 5.00s at think=5s and
exactly 1.00s at think=1s -- one think period, the signature of serialized
handoff under the lock -- and the post-cutoff tail runs 85.1s over those 18
commits. All 20 agents committed at least once. A one-agent difference in who
held a transaction when the counter hit 50 is the entire explanation.

The same run is, instead, the project's only real-network evidence that lease
renewal is robust: **86,547 renewals, zero failures**, every one crossing the
0.16 ms VPC round trip. The margin is not close -- 0.085 ms of added wire
against a 5,000 ms TTL is four orders of magnitude from mattering.

Worth recording as a method note rather than a finding, because the lesson is
about the inference: a plausible mechanism and a suggestive number are not
evidence, and the census is what settled it. The hypothesis was stated in the
report before it was checked, and had to be retracted.

### Discarded latency measurements

The 2.1x loopback-to-VPC figure in the report rests only on raw-socket
numbers. Two earlier attempts are excluded. Python's `http.client` gave
0.235 ms loopback against 0.240-0.354 ms VPC, where the client's own ~0.16 ms
per-request overhead swamps the effect being measured. An earlier
cold-connection `curl` measurement gave 0.73 ms and includes TCP setup, and
was taken while a sweep was running on the same instance.

Both would have supported a larger network penalty than the real one, which
is the direction the EC2 leg was commissioned expecting. That is the reason
they are named here rather than quietly dropped.
