# CASS Experiments

Concurrent Agent State Store: what concurrency control costs when the client
is an agent that reasons between read and write.

**Status of this draft.** Collection is still running. Every number below
comes from collected runs and is labelled with how many seeds back it; the
Gaps section lists what is not yet measured. Nothing here is projected.

## 1. What is being measured and why

A conventional OLTP client reads and writes in microseconds. An agent reads
state, spends a long time reasoning, then writes. If another agent commits to
the same key during that reasoning step, an optimistic store rejects the write
and the reasoning is thrown away.

The quantity that matters is therefore not throughput or conflict rate but
**wasted reasoning time**: wall-clock time spent on reasoning whose result was
discarded. A conflict that costs 200 microseconds is an implementation detail.
A conflict that discards 30 seconds of inference is the system's dominant cost.

Three strategies are compared, holding everything else fixed:

- `baseline` -- no concurrency control. Last writer wins; lost updates allowed.
- `occ` -- optimistic. Read returns a version; commit fails if it moved.
- `locking` -- pessimistic. A lease is held across the reasoning step.

## 2. Setup

| Parameter | Value |
|---|---|
| Storage nodes | 3, consistent hashing over 128 vnodes |
| Agents | 20 (E1); 5/20/50 (E2) |
| Keys | 10 (E1); 1/10/1000 (E2) |
| Hot-key probability | 0.5 (E1); 0.0/0.5/0.9 (E2) |
| Think time | 0, 100ms, 1s, 5s, 30s, and an LLM trace |
| Lease TTL | 5s, max lifetime 20s (4 x TTL) |
| Commits per run | 50 (reduced from 200; see 6.1) |
| Seeds | 3 per configuration |

Per the fairness rule in `README.md`, `--agents`, `--keys`, `--hot-key-p`, the
think distribution, `--duration` and `--txn-timeout` are held constant across
strategies within a comparison. Only `--strategy` varies.

A linearizability checker runs against every run's history, and a
`final_state` event per key is emitted for cross-checking.

### 2.1 The LLM trace

Think times labelled `llm` are sampled from 101 real OCC-agent reasoning
steps (`results/llm/occ/think-times.json`): min 118ms, **median 175ms**, p95
227ms, max 303ms.

This is worth stating plainly because it contradicts the project's own
framing. The README motivates CASS with agents that spend "seconds of model
inference" between read and write. The measured median is **175 milliseconds**
-- one to two orders of magnitude below that. The fixed think times of 1s, 5s
and 30s are therefore not characteristic of the traced workload; they are a
parameter sweep exploring what *would* happen if reasoning were that slow.
Conclusions drawn at think=5s or 30s describe a regime this trace does not
reach, and are labelled as such throughout.

## 3. Result: wasted reasoning time

Mean over 3 seeds unless noted. `wasted_s` is summed `wastedMs` over all
attempt-level events; `w/commit` is wasted seconds per successful commit.

| think | strategy | n | conflicts | wasted_s | w/commit_s | tput/s | sd |
|---|---|---|---|---|---|---|---|
| 0 | baseline | 3 | 0 | 0.0 | 0.00 | 274.39 | 9.32 |
| 0 | occ | 3 | 69 | 0.0 | 0.00 | 105.44 | 24.25 |
| 100ms | baseline | 3 | 0 | 0.0 | 0.00 | 184.24 | 8.30 |
| 100ms | occ | 3 | 163 | 16.3 | 0.24 | 11.01 | 1.61 |
| llm | baseline | 3 | 0 | 0.0 | 0.00 | 106.65 | 5.16 |
| 1s | baseline | 3 | 0 | 0.0 | 0.00 | 22.36 | 0.15 |
| 1s | occ | 3 | 343 | 343.3 | 4.97 | 1.52 | 0.06 |
| 5s | baseline | 3 | 0 | 0.0 | 0.00 | 4.57 | 0.01 |
| 5s | occ | 3 | 525 | 2623.3 | 38.02 | 0.31 | 0.03 |
| 30s | baseline | 2 | 0 | 0.0 | 0.00 | 0.77 | 0.00 |

**The headline finding.** Wasted reasoning time grows far faster than the
conflict count that causes it. From think=100ms to think=5s, conflicts rise
3.2x (163 to 525) while wasted time rises **161x** (16.3s to 2623.3s). The
amplification has two compounding sources: each conflict discards a longer
reasoning step, and longer reasoning widens the window in which a competing
commit can land, so conflicts also become more frequent.

Per successful commit the cost is stark. At think=5s, **each committed write
costs 38.0 seconds of discarded reasoning** -- 7.6x the think time itself.
An agent doing useful work spends most of its reasoning budget on attempts
that never commit.

At think=0 the pattern inverts instructively: OCC still registers 69
conflicts, but wasted time is **zero**, because there is no reasoning to
discard. This is the control that isolates the mechanism -- the cost is not
conflict itself, it is conflict multiplied by the value of what was in flight.

**What baseline buys and what it costs.** `baseline` records zero conflicts
and zero wasted time at every think time, and is 2.6x to 16.7x faster than
OCC. It is also wrong: across every run recorded in this project's sweep logs
the linearizability checker reports FAIL on all 38 baseline runs and PASS on
all 30 OCC runs, with no exception in either direction. In the currently
collected E1 set that is 18 baseline and 12 OCC configurations. Baseline's speed is
the speed of discarding other agents' writes. It is included as the control
that shows what correctness costs, not as a candidate.

## 4. Seed variance

Standard deviation across 3 seeds, as a percentage of mean throughput:

| think | baseline | occ |
|---|---|---|
| 0 | 3.4% | 23.0% |
| 100ms | 4.5% | 14.6% |
| 1s | 0.7% | 3.9% |
| 5s | 0.2% | 9.7% |

OCC is consistently noisier than baseline, which is expected: its throughput
depends on how conflicts happen to interleave, and baseline has none. The
worst case is 23% at think=0, where runs are short and scheduling noise
dominates.

Effect sizes between strategies are 2.6x to 16.7x, so three seeds separate
the strategies comfortably. They are not sufficient to resolve differences
below roughly 25% at think=0, nor below about 10% for OCC generally.

## 5. Gaps in this draft

Honest accounting of what is not yet measured:

- **`locking` is entirely uncollected at this scale** (0 of 18 E1 configs),
  so no throughput or wasted-time number for it appears above. Its
  *correctness* is better supported: the sweep logs record 15 `locking` runs
  from reduced-scale dry runs, all PASS, with no FAIL in any run of this
  project. See 6.2 for the structural prediction still awaiting
  confirmation.
- **`occ` at think=30s and on the LLM trace** are not yet collected, so the
  wasted-time curve has no measured point above 5s for OCC.
- **E2 (the contention sweep, 63 configs)** has not started. No claim about
  agent count, key count or hot-key skew is supported yet.
- **EC2 results are collected but not yet transferred** (12 of 12 configs,
  network shape). Numbers are not in this draft.
- **No wasted-time plot exists.** `tools/plots/main.go` does not read
  `wastedMs`; the table in section 3 was produced by a separate aggregation.

## 6. Notes on method

### 6.1 Reduced commit count

Runs use 50 commits rather than the planned 200. Seed-to-seed spread is 0.1%
to 16% while the effects being measured are 2.6x to 16.7x, so the reduction
does not threaten any conclusion drawn here. It is recorded because the
committed results directory must not be read as the full-scale run;
`results/experiments/e1/PROVENANCE.md` carries the same note beside the data.

### 6.2 The lease ceiling at think=30s

Lease max lifetime is 4 x TTL = 20s. A `locking` agent with a 30s reasoning
step therefore cannot hold its lease to commit: the lease is reclaimed mid-
reasoning by construction, and every transaction must abandon. The predicted
result for `think30000ms-locking` is 100% abandonment, which is a property of
the configuration rather than a defect.

This is stated as a prediction, not a result. It has been observed only in a
20-commit dry run and **has not been reproduced at this scale** -- the three
configurations that would confirm it are among the uncollected `locking` runs.

### 6.3 Drain must equal the transaction timeout

`--drain` bounds how long in-flight transactions may finish after new ones
stop. It was briefly set below `--txn-timeout` on the reasoning that drain
need only outlast work already in flight. That reasoning is wrong:
`stopNewTxns` is checked only between transactions, never inside a
transaction, and there is no retry cap -- so `--txn-timeout` is the only
bound on an in-flight transaction's remaining life. A shorter drain lets the
drain timer hard-cancel transactions that were still progressing, and those
are emitted as `txn_abandoned` with no reason, indistinguishable from genuine
timeouts. One configuration reported 21.7% abandonment purely from this
before it was reverted. The invariant `drain == txn_timeout` is asserted in
`cmd/workload/main_test.go`.

Turnaround was instead reduced by capping `--txn-timeout` itself at 1000s,
which leaves the invariant intact.

### 6.4 Transaction timeouts release their resources

A timeout that left a lease held would distort every subsequent measurement.
It does not: `--txn-timeout` is a real context deadline; the reasoning step
selects on cancellation, so a timed-out transaction stops mid-think rather
than sleeping out a think it cannot use; and lease release is issued on a
fresh context, so a cancelled transaction context cannot short-circuit the
release and strand a lease for its full TTL. Server-side TTL expiry is the
backstop.
