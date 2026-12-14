# CASS Experiments

Concurrent Agent State Store. What concurrency control costs when the client
is an agent that reasons between read and write.

**Status.** Collection is complete. Every number below comes from collected runs and is labelled with how many seeds back it. Section 5 lists what remains unmeasured. Nothing here is projected.

## 1. What is being measured and why

A conventional OLTP client reads and writes in microseconds. An agent reads
state, spends a long time reasoning, then writes. If another agent commits to
the same key during that reasoning step, an optimistic store rejects the write
and the reasoning is thrown away.

The quantity that matters is therefore not throughput or conflict rate but
**wasted reasoning time**, the wall-clock time spent on reasoning whose result
was discarded. A conflict that costs 200 microseconds is an implementation detail.
A conflict that discards 30 seconds of inference is the system's dominant cost.

Three strategies are compared, holding everything else fixed.

- `baseline`. No concurrency control. Last writer wins and lost updates are allowed.
- `occ`. Optimistic. Read returns a version and commit fails if it moved.
- `locking`. Pessimistic. A lease is held across the reasoning step.

### The experiments

Three measurements, each in its own section below.

- **E1, the think-time sweep (section 3).** How much reasoning does each
  strategy throw away as the think step grows?
- **The network leg (section 6).** Is that result an artefact of running
  everything on one machine?
- **E2, the contention grid (section 7).** Does locking's lead depend on how
  contended the keys are?

Two things run underneath all three and are not experiments in their own
right. A linearizability checker runs against every collected run, and a fault
harness covers 7 scenarios under `scripts/faults/` with its results in
`results/faults/`.

## 2. Setup

| Parameter | Value |
|---|---|
| Storage nodes | 3, consistent hashing over 128 vnodes |
| Agents | 20 (E1), 5/20/50 (E2) |
| Keys | 10 (E1), 1/10/1000 (E2) |
| Hot-key probability | 0.5 (E1), 0.0/0.5/0.9 (E2) |
| Think time | 0, 100ms, 1s, 5s, 30s, and an LLM trace |
| Lease TTL | 5s, max lifetime 20s (4 x TTL) |
| Commits per run | 50, reduced from 200, see `docs/methods.md` 7.1 |
| Seeds | 3 per configuration |

Per the fairness rule in `README.md`, `--agents`, `--keys`, `--hot-key-p`, the
think distribution, `--duration` and `--txn-timeout` are held constant across
strategies within a comparison. Only `--strategy` varies.

A linearizability checker runs against every run's history, and a
`final_state` event per key is emitted for cross-checking.

### 2.1 The LLM trace

Think times labelled `llm` are sampled from 101 real OCC-agent reasoning
steps in `results/llm/occ/think-times.json`. Min 118ms, **median 175ms**,
mean 179ms, p95 227ms, max 303ms. Figures label the trace by its mean.

This is worth stating plainly because it contradicts the project's own
framing. The README motivates CASS with agents that spend "seconds of model
inference" between read and write. The measured median is **175 milliseconds**,
one to two orders of magnitude below that. The fixed think times of 1s, 5s
and 30s are therefore not characteristic of the traced workload. They are a
parameter sweep exploring what *would* happen if reasoning were that slow.
Conclusions drawn at think=5s or 30s describe a regime this trace does not
reach, and are labelled as such throughout.

## 3. E1, the think-time sweep

**Purpose.** Measure how much reasoning each strategy throws away as the think
step grows, from no reasoning at all to 30s, and find where the strategies
separate.

**Tradeoff explored.** Optimism against pessimism. OCC holds no lease and so
blocks nobody, but it re-runs every reasoning step a conflict discards.
Locking discards no reasoning, but it makes the other agents wait and it
cannot hold a key for longer than its lease.

**Limitations of this experiment.** One laptop, 50 commits per run and 3 seeds per cell, so
margins below roughly 16% for OCC are unresolved (section 4). `locking` at
think=30s rests on a single seed, and the six cells without a `DONE` marker are
listed in section 5.

**Results.** Mean over 3 seeds unless noted. `wasted_s` is summed `wastedMs` over all
attempt-level events. `w/commit` is wasted seconds per successful commit.

| think | strategy | n | conflicts | wasted_s | w/commit_s | tput/s | min-max |
|---|---|---|---|---|---|---|---|
| 0 | baseline | 3 | 0 | 0.0 | 0.00 | 267.88 | 262.5-277.5 |
| 0 | occ | 3 | 69 | 0.0 | 0.00 | 99.75 | 77.7-126.3 |
| 0 | locking | 3 | 0 | 0.0 | 0.00 | 186.34 | 171.7-214.3 |
| 100ms | baseline | 3 | 0 | 0.0 | 0.00 | 174.10 | 169.4-183.1 |
| 100ms | occ | 3 | 163 | 16.3 | 0.24 | 10.12 | 8.5-11.1 |
| 100ms | locking | 3 | 0 | 0.0 | 0.00 | 14.88 | 14.3-15.4 |
| llm | baseline | 3 | 0 | 0.0 | 0.00 | 104.18 | 99.7-109.8 |
| llm | occ | 3 | 189 | 35.1 | 0.51 | 6.36 | 5.6-7.1 |
| llm | locking | 3 | 0 | 0.0 | 0.00 | 8.11 | 8.1-8.2 |
| 1s | baseline | 3 | 0 | 0.0 | 0.00 | 20.52 | 20.4-20.7 |
| 1s | occ | 3 | 343 | 343.3 | 4.98 | 1.40 | 1.37-1.45 |
| 1s | locking | 3 | 0 | 0.0 | 0.00 | 1.63 | 1.56-1.73 |
| 5s | baseline | 3 | 0 | 0.0 | 0.00 | 4.18 | 4.17-4.18 |
| 5s | occ | 3 | 525 | 2623.3 | 38.02 | 0.29 | 0.25-0.31 |
| 5s | locking | 3 | 0 | 0.0 | 0.00 | 0.33 | 0.32-0.33 |
| 30s | baseline | 3 | 0 | 0.0 | 0.00 | 0.70 | 0.70-0.70 |

Every figure here is reproducible from the committed data. The per-strategy
sweep figures under `results/plots/` come from `tools/plots`
(`plots -results results/experiments/e1`). Figures 1 and 2 are drawn by
`scripts/docs/plot_report.py`, which reads the same aggregates and, for the
think=30s point, the run histories directly.
Throughput counts commits after a 10% warm-up trim, over the window those
kept commits occupy, anchored at the last dropped commit so that every
counted commit completes inside it. Measuring the trimmed
count against the untrimmed window understates the rate by about the trim
fraction. See `docs/methods.md` 7.7.

**The headline finding.** Wasted reasoning time grows far faster than the
conflict count that causes it. From think=100ms to think=5s, conflicts rise
3.2x (163 to 525) while wasted time rises **161x** (16.3s to 2623.3s). The
amplification has two compounding sources. Each conflict discards a longer
reasoning step, and longer reasoning widens the window in which a competing
commit can land, so conflicts also become more frequent.

Per successful commit the cost is stark. At think=5s, **each committed write
costs 38.0 seconds of discarded reasoning**, 7.6x the think time itself.
An agent doing useful work spends most of its reasoning budget on attempts
that never commit.

At think=0 the pattern inverts instructively. OCC still registers 69
conflicts, but wasted time is **zero**, because there is no reasoning to
discard. This is the control that isolates the mechanism. The cost is not conflict
itself. It is conflict multiplied by the value of what was in flight.

**What baseline buys and what it costs.** `baseline` records zero conflicts
and zero wasted time at every think time, and is 2.7x to 17.2x faster than
OCC. It is also wrong. Across every run recorded in this project's sweep logs
the linearizability checker reports FAIL on every `baseline` run and PASS on
every `occ` and `locking` run, with no exception in either direction. In the
collected E1 set that is 18 `baseline` runs failing, and 15 `occ` plus 15
`locking` runs passing. Baseline's speed is
the speed of discarding other agents' writes. It is included as the control
that shows what correctness costs, not as a candidate.

![Wasted reasoning per committed write under OCC, log scale. Laptop, 3 seeds
at every point. Baseline and locking record zero at every point and are not
drawn.](assets/wasted-deck.svg)

*Figure 1. The headline result, OCC on a log scale across five think steps.
Baseline and locking record zero at every point and are not drawn. Neither
discards a reasoning step at think times up to 5s or on the LLM trace. The 30s
point is OCC's 251.67 s per commit over three seeds. Locking is not plotted at think=30s,
and there it is emphatically not zero. A single run discards 96 minutes of
reasoning and commits nothing, because the lease ceiling is shorter than the
think step. That is the sharpest result here, and it is an argument about lease
lifetime rather than about pessimistic locking as such. A lease that cannot
outlive the critical section makes the strategy useless while leaving it
perfectly safe. See section 5.*

### 3.1 At think=30s the ranking inverts

Below the lease ceiling locking dominates, with zero wasted reasoning at every think
time measured, and 1.14x to 1.87x OCC's throughput. At think=30s, above the
ceiling, the three strategies fail in three different ways.

| strategy | checker | commits | wasted |
|---|---|---|---|
| `baseline` | FAIL | 69 | 0 s |
| `occ` | PASS | 65-68 | 15,090-17,700 s |
| `locking` | PASS | 0 | 5,782 s |

Three seeds for baseline and OCC, one for locking. OCC's cost is 251.67 s of
discarded reasoning per committed write (221.91, 264.92 and 268.18 across
seeds, an 18.4% spread).

Each strategy misses a different requirement. Baseline makes full progress and
wastes nothing, and is wrong. The checker fails it on lost updates, by design.
Locking is correct and makes no progress at all, because `MAX_LIFE` is 4 x TTL,
so 20s, and no agent can hold a lease across a 30s reasoning step. OCC is
correct and does make progress, and pays about 4.2 hours of inference per run
for it.

**Analysis.** The result is not "locking wins". Locking wins while a lease can
outlive the critical section and is useless once it cannot, and that crossover
is set by lease lifetime against think time, not by contention, where the
crossover predicted in section 7 was refuted. The design implication is specific.
Size lease lifetime to the think-time distribution, or do not hold a lease
across inference. The limit case is instructive on its own, since a store that
is perfectly safe and commits nothing has satisfied its safety property and
failed its purpose.

**Limitations of this analysis.** The 30s row rests on one seed for `locking`
and on three `NEEDS_RETRY` seeds for `occ` (section 5), so the inversion is a
single observation of a mechanism rather than a measured distribution. The
think steps at which it happens are also far above the 175ms median of the
traced workload (section 2.1), so this describes a regime the trace never
reaches.

## 4. Seed variance

Spread across 3 seeds, as the wider of (max-mean) and (mean-min) over the
mean.

| think | baseline | occ | locking |
|---|---|---|---|
| 0 | 3.6% | 26.6% | 15.0% |
| 100ms | 5.2% | 16.0% | 4.0% |
| 1s | 0.9% | 3.4% | 6.2% |
| 5s | 0.2% | 11.8% | 1.8% |

OCC is consistently noisier than baseline, which is expected. Its throughput
depends on how conflicts happen to interleave, and baseline has none. The
worst case is 26.6% at think=0, where runs are short and scheduling
noise dominates.

Effect sizes between strategies are 2.7x to 17.2x, so three seeds separate
the strategies comfortably. They are not sufficient to resolve differences
below roughly 27% at think=0, nor below about 16% for OCC generally.

## 5. What is and is not measured

**E1 is 48 of 54 cells by `DONE` marker, 51 of 54 by data.** All three
strategies are measured at think 0, 100ms, 1s, 5s and on the LLM trace, three
seeds each. `baseline` is also measured at 30s. `occ` at think=30s has three
seeds and section 3.1 uses them, but they carry `NEEDS_RETRY`, having abandoned
5.8%, 4.3% and 1.4% against a 1% rule written for ordinary think times. Above
the lease ceiling that abandonment is the result, not a fault. Only `locking`
at 30s is genuinely thin, at one seed. E2 is complete at 63 of 63 (section 7),
and the checker ran on every collected run.

What that leaves genuinely open.

- **`locking` has only one seed at think=30s**, the most extreme point in the
  sweep. That single run abandons
  100% of transactions with zero commits while the checker reports PASS,
  because the lease ceiling (`MAX_LIFE = 4 x TTL`, so 20s) is shorter than the
  30s think step and no agent can hold a lease across its own reasoning. That
  run is cited from a directory the retry path named `-invalid-`, which every
  aggregate filters by name, so the figure has no locking point at 30s. The
  naming records that the run tripped the >1% abandonment rule, not that its
  data is wrong.
- **Hardware is not uniform across experiments.** Every E1 run is on one
  laptop. E2 is on `m5.large`. Throughput is hardware-sensitive and the
  aggregation key does not include the host, so the two legs must not be
  pooled into one cell. `tools/plots` warns when a bucket mixes hosts.
- **Runs use 50 commits rather than the planned 200** (see `docs/methods.md` 7.1).
- **Two plot types exist**, wasted time and throughput, of the nine the
  project plan lists. `tools/plots` reads `wastedMs` and emits `conflicts`,
  `wasted_s` and `wasted_per_commit_s` into `aggregates.csv`. See `docs/methods.md` 7.7 for
  two bugs that writing it surfaced.

## 6. The network leg, does any of this depend on a real network

**Purpose.** Every number above was measured with the three storage nodes on
loopback, so the comparison might be an artefact of one machine. **Tradeoff
explored.** Whether transport latency changes the OCC/locking balance.
**Setup.** Two `m5.large` in one AZ, three storage nodes on one, workload on
the other, over the VPC, plus a loopback leg on the same instance, which
isolates transport with CPU, toolchain and disk held fixed. Data on branch
`claude/ec2-deploy-c09cf8`.

**Limitations of this experiment.** One seed per cell, two instances in a
single availability zone, so this tests same-AZ transport and says nothing
about a cross-region or congested network.

### 6.1 Same-AZ VPC costs 2.1x loopback, not 20x

**Results.** Raw-socket round trips, one persistent connection, `TCP_NODELAY`, 2000 samples
after 50 warm-ups, three repeats.

| path | p50 | mean |
|---|---|---|
| loopback | 0.073 / 0.073 / 0.076 ms | ~0.077 ms |
| same-AZ VPC | 0.157 / 0.161 / 0.165 ms | ~0.162 ms |

**+0.085 ms per request, a 2.1x ratio**, repeatable to 0.01 ms. This refutes
the premise the EC2 leg was commissioned under, which assumed ~20x. Loopback
is not free. It is ~0.073 ms of syscall, HTTP parse and handler, so a 20x
ratio would need loopback near 0.008 ms, which no HTTP round trip achieves.

### 6.2 The wasted-time result reproduces on real hardware

Wasted reasoning seconds per committed write.

![Wasted reasoning per commit under OCC, laptop against same-AZ EC2, at 100ms,
1s and 5s. The two bars track each other at every point.](assets/network-leg.svg)

*Figure 3. The same curve on different hardware and a real network. think=0 is
0.00 on both and is not plotted. Laptop 3 seeds, EC2 1 seed.*

Different CPU, toolchain, storage and a real network, and the curve holds
within seed noise. **Analysis.** It survives for a quantitative reason.
0.085 ms across ~3 requests is ~0.25 ms against transactions of 1000 ms or
more, three to four orders of magnitude below the think step. For this
workload same-AZ latency is irrelevant, which is the answer to the objection
rather than a failure to find an effect.

### 6.3 Locking, the contrast OCC is measured against

Section 3 measures locking on the laptop at three seeds, so this leg's value is
corroboration rather than evidence. It supplies it. Single-seed OCC on
`m5.large` reproduces the three-seed laptop figure within 8%, on different
hardware with different seeds.

| think | EC2, 1 seed | laptop, 3 seeds |
|---|---|---|
| 100ms | 0.23 s/commit | 0.24 s/commit |
| 1s | 5.39 s/commit | 4.98 s/commit |
| 5s | 35.43 s/commit | 38.02 s/commit |

Locking held zero conflicts and 100% commit success at every think value on both
machines. It wastes no reasoning at any think time it can hold a lease through, because
an attempt is never discarded for conflict. That qualifier is load-bearing.
Locking does not remove wasted reasoning, it trades conflict-driven waste for
expiry-driven waste, free below the lease ceiling and total above it (3.1).

**Analysis.** The usual argument for optimism is that conflicts are rare
enough that avoiding lock overhead wins. Under this workload it fails, because
a retried attempt re-runs the whole reasoning step. OCC pays for contention in
units of think time, locking in units of lease wait. The mechanism is in the
attempt counts rather than inferred from throughput. OCC's conflicts per
transaction climb 0.77 to 7.09 as think goes 0 to 5s and commit success falls
56.6% to 12.4%, while locking holds zero conflicts and 100% success.

**Limitations of this analysis.** These are single-seed points, so the multiples should not be
quoted as measured values. The three-seed laptop figures in section 3 are the
ones to cite.

### 6.4 Transport does not change conflict behaviour

Locking/OCC throughput ratio, both shapes, runs 1.42x/1.51x at 100ms, 1.28x/1.24x
at 1s, 1.17x/1.23x at 5s. **Locking leads in all six measurable pairs across
two transports**, a consistent direction over six independent pairs, though
again no individual multiple is a measured value.

OCC conflicts per transaction, loopback against VPC, agree within a few
percent and deviate in both directions, at 2.38/2.33, 5.04/5.39, 7.87/7.09. This
follows from the mechanism, since the conflict window is the time a stale read
is held, the think time, and 0.085 ms neither lengthens nor shortens it.
Throughput deltas scatter around zero (two of the 5s values are *positive*,
which no network effect can produce), confirming the transport effect is below
detection above think=0.

### 6.5 Limitation, think=0 is below harness resolution

At think=0 these runs commit all 69 transactions in 24 ms (baseline), 100 ms
(locking) and 169 ms (OCC). History timestamps are whole milliseconds, so
baseline's rate rests on a 24-tick window and carries no meaningful precision.
A CPU confound pushes the same way and cannot be removed with two instances.
On loopback the workload and all three nodes share 2 vCPUs. What survives is
that both legs committed identical work and the network leg took 4.6x, 2.3x
and 2.0x as long in elapsed time, an upper bound on transport cost, not an
estimate of it.

## 7. E2, the contention grid

A predicted crossover, recorded before the data, and refuted.

**Purpose.** E1 held agents at 20, so it could not detect whether locking's
lead is contention-dependent. E2 varies contention one factor at a time at
think=1000ms. 21 configurations at one seed cover the complete 7-point grid.

**Tradeoff explored.** Whether the cost of serialising rises with contention
fast enough to hand the advantage back to OCC, by moving agents, keys and
hot-key probability across the grid.

Having seen OCC lead at agents=5 (1.55 against 1.52) with 8 of 21
configurations collected, a crossover was predicted **and its falsifier
recorded before the deciding data**. OCC should also lead at keys=1000, the
other apparently low-contention extreme. **It did not.** Locking led there by
25.8%, the largest margin in the grid. Two further predictions failed.
Locking's margin at agents=50 is the *smallest*, not the largest, and
keys=1000 recorded 291 conflicts rather than the fewest.

**The error was in the premise.** `pickKey`
(`internal/workload/workload.go:307`) returns the single key `k0` with
probability `hot_p`. At `hot_p=0.5` half of all accesses land on one key
whatever `keys` is, so raising keys 100-fold dilutes only the uniform half,
which was never the bottleneck. Because the grid varies one factor at a time,
keys and hot_p never move together, and **keys=1000 is not a low-contention
configuration**. So the crossover is withdrawn, since agents=5 is a 2.0% margin at
one seed, inside the seed band, with 5 agents barely contending for 2 vCPUs.

**Results.** **Resolved at three seeds, with no point showing OCC ahead.** The grid was re-run at
seeds 2 and 3. Pairing locking against OCC *within* each seed, so between-seed
drift cannot leak into the ratio.

| point | s1 | s2 | s3 | mean |
|---|---|---|---|---|
| agents=5 | **0.98** | 1.28 | 1.23 | 1.16 |
| agents=20, keys=1 | 1.13 | 1.07 | 1.06 | 1.09 |
| agents=20, hot_p=0 | 1.11 | 1.32 | 1.77 | 1.40 |
| agents=20, hot_p=0.5 | 1.10 | 1.06 | 1.25 | 1.14 |
| agents=20, hot_p=0.9 | 1.16 | 1.06 | 1.06 | 1.09 |
| agents=20, keys=1000 | 1.26 | 1.16 | 1.08 | 1.17 |
| agents=50 | 1.05 | 1.06 | 1.13 | 1.08 |

**Analysis.** Six of seven points favour locking in **all three** seeds. The agents=5 point
is worse than unresolved. It is **sign-unstable**, 0.98 against 1.28 and
1.23, and its mean favours locking. The crossover was withdrawn above because
a 2.0% margin sat inside the seed band. This is stronger. The margin is not
small, it changes sign, and **no configuration shows OCC ahead once measured
three times.** One caveat. Three seeds agreeing on a side of parity is a direction
check, not a confidence interval.

**Locking's variance runs inverse to contention**, which was not predicted.
Spread, as max-min over mean, runs keys=1 **0.1%**, hot_p=0.9 4.9%, keys=1000 5.1%,
agents=50 22.2%, default 22.8%, agents=5 23.1%, hot_p=0 **50.7%**. The three
hot_p=0 locking runs each committed 69 of 69 with zero conflicts and zero
abandonments, in windows of 11.81, 10.01 and 8.23s. Identical work,
different elapsed time, so this is lock-acquisition order rather than
measurement error. When waiting is total the schedule is forced and duration is
near-deterministic. With slack, convoying either happens or does not. OCC sits
at 6-19% everywhere because it tracks a conflict *rate*, which is statistical
and therefore stable. **Serialisation is a variance reducer, not only a
throughput cost**, arguably worth more to a system designer than the ratio.

One pattern holds across every figure here. **The seed-robust numbers are
those counted from events. The fragile ones are those divided by a wall-clock
window.**

**Most single-seed throughput margins are inside the noise, including ones
above.** E2's
default point repeats an earlier run an hour apart on the same instances,
measuring run-to-run variation directly, at baseline +0.10%, locking -2.61%,
**OCC +10.05%**. At one seed only keys=1000 and hot_p=0.9 clear OCC's own
spread. The rest are directionally consistent and individually unresolved.

What survives needs no error bar, because `max_commits` fixes the numerator.

![Commit success by contention point. Locking is 1.000 at all seven and OCC runs
from 0.429 down to 0.099, with its conflict count above each bar.](assets/e2-success.svg)

*Figure 2. Commit success across the contention grid, the seed-independent
separation between the strategies.*

**Locking records exactly zero conflicts and exactly 1.000 commit success at
all seven points** (Figure 2). It never discards work. It waits. OCC completes 9.9% to
42.9% of the attempts it starts, and the remainder is reasoning thrown away.
That is the cleanest separation between the strategies here, it is
seed-independent, and it is what section 3's metric measures directly.

It also confirms the premise error without reference to throughput. Were
keys=1000 low-contention, OCC's success there would approach hot_p=0's 0.426.
It is 0.192, nearer the default's 0.165. Raising keys 100-fold barely moved it,
because `k0` was always the bottleneck.

**Limitations of this experiment.** Testing a crossover properly needs keys
and hot_p lowered together, which E2's one-factor-at-a-time design cannot
express. That is a limitation of the design, identified by its own failed
prediction.

**Limitations of this analysis.** Three seeds agreeing on a side of parity is
a direction check and not a confidence interval, so the per-point ratios are
evidence of which strategy leads and not measurements of by how much. The
commit-success separation in Figure 2 carries no such caveat, because
`max_commits` fixes the numerator.

## 8. Method notes

The corrections, harness bugs and measurement artefacts behind these numbers
are in `docs/methods.md`, eight entries, each a correction rather than a design
note.
