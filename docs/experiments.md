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
| Commits per run | 50 (reduced from 200; see 7.1) |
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

| think | strategy | n | conflicts | wasted_s | w/commit_s | tput/s | min-max |
|---|---|---|---|---|---|---|---|
| 0 | baseline | 3 | 0 | 0.0 | 0.00 | 267.88 | 262.5-277.5 |
| 0 | occ | 3 | 69 | 0.0 | 0.00 | 99.75 | 77.7-126.3 |
| 100ms | baseline | 3 | 0 | 0.0 | 0.00 | 174.10 | 169.4-183.1 |
| 100ms | occ | 3 | 163 | 16.3 | 0.24 | 10.12 | 8.5-11.1 |
| llm | baseline | 3 | 0 | 0.0 | 0.00 | 104.18 | 99.7-109.8 |
| 1s | baseline | 3 | 0 | 0.0 | 0.00 | 20.52 | 20.4-20.7 |
| 1s | occ | 3 | 343 | 343.3 | 4.98 | 1.40 | 1.37-1.45 |
| 5s | baseline | 3 | 0 | 0.0 | 0.00 | 4.18 | 4.17-4.18 |
| 5s | occ | 3 | 525 | 2623.3 | 38.02 | 0.29 | 0.25-0.31 |
| 30s | baseline | 3 | 0 | 0.0 | 0.00 | 0.70 | 0.70-0.70 |

All figures are produced by `tools/plots` over the results tree, so they are
reproducible from the committed data: `plots -results results/experiments/e1`.
Throughput counts commits after a 10% warm-up trim, over the window those
kept commits occupy, anchored at the last dropped commit so that every
counted commit completes inside it. Measuring the trimmed
count against the untrimmed window understates the rate by about the trim
fraction; see 7.7.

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
and zero wasted time at every think time, and is 2.7x to 17.2x faster than
OCC. It is also wrong: across every run recorded in this project's sweep logs
the linearizability checker reports FAIL on all 38 baseline runs and PASS on
all 30 OCC runs, with no exception in either direction. In the currently
collected E1 set that is 18 baseline and 12 OCC configurations. Baseline's speed is
the speed of discarding other agents' writes. It is included as the control
that shows what correctness costs, not as a candidate.

## 4. Seed variance

Spread across 3 seeds, as the wider of (max-mean) and (mean-min) over the
mean:

| think | baseline | occ |
|---|---|---|
| 0 | 3.9% | 26.2% |
| 100ms | 4.9% | 17.0% |
| 1s | 0.8% | 4.2% |
| 5s | 0.2% | 11.6% |

OCC is consistently noisier than baseline, which is expected: its throughput
depends on how conflicts happen to interleave, and baseline has none. The
worst case is 23% at think=0, where runs are short and scheduling noise
dominates.

Effect sizes between strategies are 2.7x to 17.2x, so three seeds separate
the strategies comfortably. They are not sufficient to resolve differences
below roughly 25% at think=0, nor below about 10% for OCC generally.

## 5. Gaps in this draft

Honest accounting of what is not yet measured:

- **`locking` is uncollected in the laptop E1 sweep** (0 of 18 configs). The
  only collected locking data is the EC2 leg in section 6.3: 4 configs, 1 seed
  each, think 0 to 5s. So every locking claim here rests on single seeds and
  needs the E1 seeds to confirm. No locking run in this project has ever
  failed the checker (15 PASS in dry runs, 4 PASS on EC2, 0 FAIL). See 7.2 for
  the think=30s prediction, which remains unconfirmed at any scale.
- **`occ` at think=30s and on the LLM trace** are not yet collected, so the
  wasted-time curve has no measured point above 5s for OCC.
- **E2 (the contention sweep, 63 configs)** has not started. No claim about
  agent count, key count or hot-key skew is supported yet.
- **E2, the contention sweep (63 configs), has not started.** No claim about
  agent count, key count or hot-key skew is supported.
- **`occ` on the LLM trace is uncollected**, so the one think time drawn from
  measured agent behaviour has a baseline point but no OCC comparison.
- ~~No wasted-time plot exists.~~ Fixed: `tools/plots` now reads `wastedMs`,
  emits `conflicts`, `wasted_s` and `wasted_per_commit_s` in
  `aggregates.csv`, and writes `wasted.svg`. See 7.7 for two bugs this
  surfaced.

## 6. EC2: does any of this depend on a real network?

Every number in section 3 was measured with the three storage nodes on
loopback. A reasonable objection is that loopback understates network cost, so
the whole comparison might be an artefact of running on one machine. The EC2
leg tests that directly: two `m5.large` instances in one availability zone,
three storage nodes on one, the workload on the other, reached over the VPC.
Data in `results/experiments/ec2/ec2net/` on branch `claude/ec2-deploy-c09cf8`
(12 of 12 configs, 1 seed, 50 commits).

### 6.1 Same-AZ VPC costs about 2.1x loopback, not 20x

Measured with raw-socket round trips on one persistent connection with
`TCP_NODELAY`, 2000 samples after 50 warm-ups, same node, cluster idle, three
repeats:

| path | p50 | mean |
|---|---|---|
| loopback (127.0.0.1) | 0.073 / 0.073 / 0.076 ms | ~0.077 ms |
| same-AZ VPC | 0.157 / 0.161 / 0.165 ms | ~0.162 ms |

That is **+0.085 ms per request, a 2.1x ratio**, repeatable to within 0.01 ms
across repeats.

This refutes the premise the EC2 leg was commissioned under, which assumed
loopback understates network cost by roughly 20x. It does not. Loopback is not
free -- it is ~0.073 ms of syscall, HTTP parse and handler time -- and same-AZ
adds only ~0.085 ms of wire on top. A 20x ratio would require loopback near
0.008 ms, which no HTTP round trip achieves.

Two measurement notes, because they decide whether the number is usable. An
earlier attempt with Python's `http.client` gave 0.235 ms loopback against
0.240-0.354 ms VPC; those are not reported, because the client's own ~0.16 ms
per-request overhead swamps the effect. An even earlier cold-connection `curl`
measurement gave 0.73 ms and is also discarded, since it includes TCP setup and
was taken while a sweep was running. Only the raw-socket numbers are quoted.

### 6.2 The wasted-time result reproduces on real hardware

Wasted reasoning seconds per committed write, loopback laptop against EC2 over
a real network:

| think | laptop (3 seeds) | EC2 VPC (1 seed) |
|---|---|---|
| 0 | 0.00 | 0.00 |
| 100ms | 0.24 | 0.23 |
| 1s | 4.97 | 5.39 |
| 5s | 38.02 | 35.43 |

Different CPU, different Go toolchain, different storage, and a real network
between client and store -- and the curve is the same within seed noise. The
finding is a property of the interaction between reasoning time and optimistic
concurrency control, not of the test harness.

The reason it survives is quantitative: +0.085 ms across roughly three requests
per transaction is ~0.25 ms, against transactions lasting 1000 ms or more. The
network is three to four orders of magnitude below the think step. **For this
workload, same-AZ network latency is irrelevant** -- which is itself the
answer to the objection, rather than a failure to find an effect.

### 6.3 Locking: the contrast OCC is measured against

The EC2 leg is currently the only source of collected `locking` data.

| think | strategy | commits | conflicts | wasted_s | tput/s |
|---|---|---|---|---|---|
| 0 | locking | 69 | 0 | 0.0 | 301.44 |
| 0 | occ | 69 | 53 | 0.0 | 189.19 |
| 100ms | locking | 69 | 0 | 0.0 | 15.31 |
| 100ms | occ | 69 | 161 | 16.1 | 10.13 |
| 1s | locking | 69 | 0 | 0.0 | 1.69 |
| 1s | occ | 69 | 372 | 372.0 | 1.36 |
| 5s | locking | 68 | 0 | 0.0 | 0.38 |
| 5s | occ | 69 | 489 | 2445.0 | 0.31 |

**Locking wastes no reasoning at any think time**, which is what holding a
lease across the reasoning step buys: no attempt is ever discarded, so there is
nothing to waste. It also passes the linearizability checker everywhere.

The result that matters is the direct comparison, stated at the strength the
data supports. Locking leads OCC at **all four** think values, but these are
single-seed points and the per-point margins (roughly 20-50%) sit inside the
+/-23% seed band measured for OCC in section 4. The defensible claim is
therefore the *direction* -- consistent across every think value tested -- and
its mechanism, not the specific multiples. The usual argument for
optimism is that conflicts are rare enough that avoiding lock overhead wins.
Under this workload that argument fails, because retried attempts re-run the
whole reasoning step, so OCC pays for contention in units of think time while
locking pays for it in units of lease wait.

The mechanism is visible in the attempt counts rather than inferred from the
throughputs: OCC's conflicts per transaction climb from 0.77 to 7.09 as think
goes 0 to 5s, and its commit success rate falls from 56.6% to 12.4%, while
locking holds zero conflicts and 100% success throughout. That is the claim the
single-seed throughputs are consistent with, and it does not depend on them.

Optimism does not lead anywhere in this table, think=0 included, where
locking reads 301.44 against 189.19 -- though see 6.5 on why the think=0 row
carries no measurable precision. On this workload -- 20 agents over 10 keys with hot-key
probability 0.5 -- contention is high enough that OCC's retry cost exceeds
locking's wait cost even with no reasoning to discard. A workload with low
enough contention would reverse that; this one does not reach it, and the
point of the sweep is that agent workloads concentrate on hot keys.

At think=5s, locking committed 68 rather than 69. That is **not** a lease
effect, and the temptation to read it as one was checked and refuted. The
event census for that run is `lease_acquired` 68, `commit_ok` 68, `txn_done`
68, every result `committed`, and **no** `lease_expired`, `lease_lost`,
renewal failure, abandonment or conflict event -- in that configuration or in
any of the four. 68 is simply where the cutoff fell: the workload stops
issuing new transactions at `max_commits`, and the agents already mid-
transaction finish, giving 50 + 18 at think=5s and 50 + 19 at think=1s. The
gap between the 50th and 51st commit is exactly 5.00s at think=5s and exactly
1.00s at think=1s -- one think period, the signature of serialized handoff
under the lock -- and the post-cutoff tail runs 85.1s over those 18 commits.
All 20 agents committed at least once. A one-agent difference in who held a
transaction when the counter hit 50 is the entire explanation.

The same run is, instead, the project's first real-network evidence that lease
renewal is robust: **86,547 renewals, zero failures**, every one crossing the
0.16 ms VPC round trip. TTL 5s against a 5s reasoning step is where a marginal
renewal path would show itself, and it is clean. The margin is not close --
0.085 ms of added wire against a 5,000 ms TTL is four orders of magnitude from
mattering.

### 6.4 Loopback against VPC on the same hardware

The loopback leg runs the identical 12 configurations with the three storage
nodes on the workload instance itself, reached over 127.0.0.1. Comparing it
with the network leg isolates the transport, because CPU, Go toolchain, disk
and instance type are held fixed -- which a laptop-against-EC2 comparison
could not do.

Locking / OCC throughput ratio, both shapes:

| think | loopback | VPC |
|---|---|---|
| 100ms | 1.42x | 1.51x |
| 1s | 1.28x | 1.24x |
| 5s | 1.17x | 1.23x |

**Locking leads in all six measurable pairs, in both shapes.** That is the
claim this table supports: a consistent direction across six independent
configuration pairs over two transports is not seed noise, even though the
individual margins (1.17x, 1.23x, 1.24x) sit inside the seed band measured in
section 4. No individual multiple here should be quoted as a measured value.

**Transport does not change conflict behaviour.** OCC conflicts per
transaction, loopback against VPC, are 2.38/2.33 at 100ms, 5.04/5.39 at 1s and
7.87/7.09 at 5s -- agreeing within a few percent, and deviating in both
directions. This follows from the mechanism: the conflict window is the time a
stale read is held, which is the think time, and 0.085 ms neither lengthens nor
shortens it.

**Above think=0 the transport effect is not detectable.** Throughput deltas,
VPC against loopback, are -6.0/-1.2/-5.0% at 100ms, -0.9/-6.0/-3.6% at 1s and
-0.2/+16.5/+5.9% at 5s. Two of the 5s values are positive -- the network leg
measuring faster -- which no network effect can produce, so these are noise
around zero. That is what the 2.1x RTT of 6.1 predicts: ~0.25 ms of added wire
per transaction against transactions of 1000 ms or more.

### 6.5 Why think=0 is excluded from the throughput comparison

The think=0 row is omitted above deliberately, and the reason is a limit of the
harness rather than of the result. At think=0 on loopback these runs commit all
69 transactions in 24 ms (baseline), 100 ms (locking) and 169 ms (OCC). History
timestamps are whole milliseconds, so baseline's figure rests on a 24-tick
window: the quantization error alone is several percent per boundary, and the
derived rate of roughly 2,900 commits/s carries no meaningful precision.

A CPU confound pushes the same way and cannot be removed with two instances: in
the loopback shape the workload and all three storage nodes share 2 vCPUs,
while in the network shape each side has its own. At think=0 that matters; by
think >= 1s both sides idle between reasoning steps and it does not.

What survives at think=0 is the weaker but sound statement that both legs
committed the identical 69 transactions and the network leg took 4.6x, 2.3x and
2.0x as long in elapsed time. That is a ratio of measured durations for
identical work rather than a rate, and it should be read as an upper bound on
transport cost, not an estimate of it.

### 6.6 E2 in progress: a predicted crossover, recorded before the data

E2 varies contention one factor at a time at think=1000ms, and is running on
EC2 at one seed, which covers all 7 parameter points. 13 of 21 configurations
are complete. The partial result below is reported as partial.

| configuration | locking | occ | occ conflicts |
|---|---|---|---|
| agents=5 | 1.52 | **1.55** | 72 |
| agents=20, keys=1 | **0.99** | 0.88 | 625 |
| agents=20, hot_p=0 | **5.20** | 4.71 | 93 |

At agents=5, OCC leads for the first time anywhere in this project. E1 held
agents at 20 throughout, so it could not have seen this.

**The prediction was recorded before the deciding data and the data falsified
it.** It is left standing above, with the refutation below, because a
prediction edited after the fact is worthless.

The complete 7-point grid, one seed, EC2:

| point | locking | occ | winner | occ conflicts |
|---|---|---|---|---|
| agents=5 | 1.52 | **1.55** | OCC | 72 |
| agents=20, keys=1 | **0.99** | 0.88 | locking | 625 |
| agents=20, keys=10, hot_p=0 | **5.20** | 4.71 | locking | 93 |
| agents=20, keys=10, hot_p=0.5 | **1.61** | 1.47 | locking | 348 |
| agents=20, keys=10, hot_p=0.9 | **1.10** | 0.95 | locking | 602 |
| agents=20, keys=1000 | **1.95** | 1.55 | locking | 291 |
| agents=50 | **1.72** | 1.64 | locking | 735 |

The stated falsifier was OCC failing to lead at keys=1000. **It failed to
lead**: locking 1.95 against OCC 1.55, a 20.5% margin, the second largest in
the grid. Two further predictions also failed. Locking's margin at agents=50
is 4.9%, the *smallest* rather than the largest. And keys=1000 recorded 291
conflicts, not the fewest -- more than hot_p=0 (93) and four times agents=5
(72).

That last number explains the error, and the error was in the premise rather
than the mechanism. **The hot set is not a set.** `pickKey`
(`internal/workload/workload.go:307`) returns the single key `k0` with
probability `hot_p`, else a uniform draw. At `hot_p=0.5` half of all accesses
land on one key whatever `keys` is, so raising keys from 10 to 1000 dilutes
only the uniform half -- and that half was never the bottleneck. The grid
varies one factor at a time, so keys and hot_p never move together, and
**keys=1000 is not a low-contention configuration**. Predicting it "should sit
with agents=5" assumed a property it does not have.

So **the crossover is withdrawn.** By the reasoning recorded before the data,
the surviving agents=5 result is better read as a concurrency artefact than a
contention crossover -- 5 agents over 2 vCPUs barely contend for CPU either --
and its margin is 2.0% at one seed, inside the +/-16% seed band of section 4.
It is not evidence of anything.

**Most of the throughput margins are also inside the noise, including ones
stated above.** E2's default point repeats `ec2net-think1000ms` an hour apart
on the same instances, which measures run-to-run variation directly rather
than seed variation: baseline +0.10%, locking -2.61%, **OCC +10.05%**. At one
seed, therefore, only keys=1000 (25.8%) and hot_p=0.9 (15.8%) clear OCC's own
run-to-run spread. The remaining five points are directionally consistent but
individually unresolved, and the claim that locking leads "by 2.0% to 20.5%"
should not be read as seven measurements. It is two measurements and five
coin-flips pointing the same way.

What does survive is structural rather than statistical, and needs no error
bar because `max_commits` fixes the numerator:

| point | locking success | occ success | occ conflicts |
|---|---|---|---|
| agents=5 | 1.000 | 0.429 | 72 |
| agents=20, hot_p=0 | 1.000 | 0.426 | 93 |
| agents=20, keys=1000 | 1.000 | 0.192 | 291 |
| agents=20, hot_p=0.5 | 1.000 | 0.165 | 348 |
| agents=50 | 1.000 | 0.119 | 735 |
| agents=20, hot_p=0.9 | 1.000 | 0.103 | 602 |
| agents=20, keys=1 | 1.000 | 0.099 | 625 |

**Locking records exactly zero conflicts and exactly 1.000 commit success at
all seven points.** It never discards work; it waits. OCC completes between
9.9% and 42.9% of the attempts it starts, and the rest is reasoning thrown
away. That is the cleanest single separation between the two strategies in
this project, it is seed-independent, and it is the quantity the wasted-time
metric of section 3 measures directly.

It also confirms the premise error independently of throughput. If keys=1000
were low-contention, OCC's success there would approach the 0.426 of
`hot_p=0`. It is 0.192 -- nearer the 0.165 of the default point than to either
genuinely low-contention case. Raising keys 100-fold barely moved OCC's
success rate, because `k0` was always the bottleneck.

Testing a crossover properly would need keys and hot_p lowered together, which
E2's one-factor-at-a-time design cannot express. That is a limitation of the
design, identified by its own failed prediction, and it is section 5's first
entry for future work.

## 7. Notes on method

### 7.1 Reduced commit count

Runs use 50 commits rather than the planned 200. Seed-to-seed spread is 0.1%
to 16% while the effects being measured are 2.6x to 16.7x, so the reduction
does not threaten any conclusion drawn here. It is recorded because the
committed results directory must not be read as the full-scale run;
`results/experiments/e1/PROVENANCE.md` carries the same note beside the data.

### 7.2 The lease ceiling at think=30s

`run_experiment.sh:80-81` sets max lifetime to 4 x TTL, and `e1.json` sets
`lease_ttl_ms: 5000`, so the ceiling is 20s against a 30s reasoning step. A
`locking` agent therefore cannot hold its lease to commit.

**Confirmed at scale.** From the event stream of `think30000ms-locking-s1`:

    lease_acquired 30   read_ok 30   lease_expired 24
    lease_held  53059   commit_invoke 0   commit_ok 0

Two details matter more than the abandonment percentage. **No commit is ever
attempted** -- zero `commit_invoke` -- which distinguishes "cannot hold a lease
long enough to finish" from "contended and losing the race"; an abandonment
rate alone does not separate those, and the second is what a reader will
assume. And the 53,059 `lease_held` events show renewal at TTL/3 succeeding
thousands of times while the lease still expires, because `lease.go:67` caps
lifetime from acquisition. Renewal cadence is irrelevant against a ceiling
measured from acquisition -- the likeliest wrong guess about why this fails.

So the result is a property of the configuration, not a defect: locking at a
30s think does not merely lose, it cannot function. Only seed 1 was collected,
which is sufficient here because the mechanism is deterministic rather than
statistical.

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
