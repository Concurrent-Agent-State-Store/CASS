# CASS Experiments

Concurrent Agent State Store. What concurrency control costs when the client
is an agent that reasons between read and write.

**Status.** Collection is complete. Every number below comes from collected runs and is labelled with how many seeds back it. Section 6 lists what remains unmeasured. Nothing here is projected.

## 1. What is being measured and why


An OLTP client reads and writes in microseconds. An agent reads, reasons for
a long time, then writes, and an optimistic store rejects that write if
another agent committed to the key meanwhile. The reasoning is thrown away.

So the quantity that matters is not throughput or conflict rate but **wasted
reasoning time**, the wall-clock time spent on reasoning whose result was
discarded. A conflict costing 200 microseconds is an implementation detail. A
conflict discarding 30 seconds of inference is the system's dominant cost.

Three strategies, everything else held fixed.

- `baseline`. No concurrency control. Last writer wins and lost updates are allowed.
- `occ`. Optimistic. Read returns a version and commit fails if it moved.
- `locking`. Pessimistic. A lease is held across the reasoning step.

### The experiments

Three measurements, each in its own section below.

- **E1, the think-time sweep (section 3).** How much reasoning does each
  strategy throw away as the think step grows?
- **E2, the contention grid (section 4).** Does locking's lead depend on how
  contended the keys are?
- **The network leg (section 5).** Is either result an artefact of running
  everything on one machine?

Two things run underneath all three and are **not** experiments in their own
right.

- A linearizability checker, against every collected run.
- A fault harness, 7 scenarios under `scripts/faults/`, results in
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
strategies within a comparison. Only `--strategy` varies. A `final_state`
event per key is emitted for cross-checking.

### 2.1 The LLM trace

Think times labelled `llm` are sampled from 101 real OCC-agent reasoning
steps in `results/llm/occ/think-times.json`. Min 118ms, **median 175ms**,
mean 179ms, p95 227ms, max 303ms. Figures label the trace by its mean.

Worth stating plainly, because it contradicts the project's own framing.

- The README motivates CASS with agents spending "seconds of model inference"
  between read and write. The measured median is **175 ms**, one to two orders
  of magnitude below that.
- So think=1s, 5s and 30s are not characteristic of the traced workload. They
  are a sweep asking what *would* happen if reasoning were that slow.
- Conclusions at think=5s or 30s describe a regime this trace never reaches,
  and are labelled as such throughout.

## 3. E1, the think-time sweep {.exp}


**Purpose.** Measure how much reasoning each strategy throws away as the think
step grows, from no reasoning at all to 30s, and find where the strategies
separate.

**Tradeoff explored.** Optimism against pessimism.

- OCC holds no lease and blocks nobody, but re-runs every reasoning step a
  conflict discards.
- Locking discards no reasoning, but makes other agents wait and cannot hold a
  key longer than its lease.

**Limitations of this experiment.** One laptop, 50 commits per run, 3 seeds
per cell, so OCC margins below roughly 16% are unresolved (section 3.2).
`locking` at think=30s rests on a single seed. The six cells without a `DONE`
marker are listed in section 6.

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

Throughput counts commits after a 10% warm-up trim, over the window those
kept commits occupy, anchored at the last dropped commit. Every figure is
reproducible from the committed data, by `plots -results results/experiments/e1`
into `aggregates.csv` and by `scripts/docs/plot_report.py`. See `docs/methods.md` 7.7.

**The headline finding.** Wasted reasoning grows far faster than the conflict
count causing it.

- From think=100ms to 5s, conflicts rise **3.2x** (163 to 525) while wasted
  time rises **161x** (16.3s to 2623.3s). Each conflict discards a longer
  step, and longer reasoning widens the window a competing commit can land in.
- At think=5s **each committed write costs 38.0 s of discarded reasoning**,
  7.6x the think time itself.
- At think=0 OCC still registers 69 conflicts but wastes **zero** time,
  because there is no reasoning to discard.

That last row is the control that isolates the mechanism. The cost is not
conflict, it is conflict multiplied by the value of what was in flight.

**What baseline buys and what it costs.** `baseline` records zero conflicts
and zero wasted time at every think time and is **2.7x to 17.2x faster** than
OCC. It is also wrong. The checker fails every `baseline` run and passes every
`occ` and `locking` run, with no exception either way, which in the collected
E1 set is 18 failing against 15 plus 15 passing. Baseline's speed is the speed
of discarding other agents' writes, so it is the control for what correctness
costs, not a candidate.

![Wasted reasoning per committed write under OCC, log scale. Laptop, 3 seeds
at every point. Baseline and locking record zero at every point and are not
drawn.](assets/wasted-deck.svg)

*Figure 1. OCC on a log scale across five think steps, the 30s point being
251.67 s per commit over three seeds. Baseline and locking record zero up to
5s and on the trace, so they are not drawn. Locking at 30s is not zero and not
plotted, and section 3.1 covers it.*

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

That `locking` run discards **96 minutes** of reasoning and commits nothing at
all, the 5,782 s in the table above. The cell was run twice and the repeat
agrees, at zero commits and 105 minutes. The scored attempt is quoted
throughout. Each strategy misses a different requirement.

- `baseline` makes full progress, wastes nothing, and is wrong. The checker
  fails it on lost updates, by design.
- `locking` is correct and makes no progress, because `MAX_LIFE` is 4 x TTL,
  so 20s, and no agent can hold a lease across a 30s reasoning step.
- `occ` is correct, makes progress, and pays about 4.2 hours of inference per
  run for it.

**Analysis.** OCC pays for contention in units of think time, locking in
units of lease wait. That is the whole result in one line. But it is not
"locking wins". Locking wins while a lease
outlives the critical section and is useless once it cannot, and that
crossover is set by lease lifetime against think time, not by contention,
where the crossover predicted in section 4 was refuted. So the design rule is
specific. **Size lease lifetime to the think-time distribution, or do not hold
a lease across inference.** A store that is perfectly safe and commits nothing
has satisfied its safety property and failed its purpose.

**Limitations of this analysis.** The 30s row rests on one seed for `locking`
and on three `NEEDS_RETRY` seeds for `occ` (section 6), so the inversion is a
single observation of a mechanism rather than a measured distribution. The
think steps at which it happens are also far above the 175ms median of the
traced workload (section 2.1), so this describes a regime the trace never
reaches.

### 3.2 Seed variance


Spread across 3 seeds, as the wider of (max-mean) and (mean-min) over the
mean.

| think | baseline | occ | locking |
|---|---|---|---|
| 0 | 3.6% | 26.6% | 15.0% |
| 100ms | 5.2% | 16.0% | 4.0% |
| 1s | 0.9% | 3.4% | 6.2% |
| 5s | 0.2% | 11.8% | 1.8% |

- OCC is consistently noisier than baseline, as expected, since its
  throughput depends on how conflicts interleave and baseline has none.
- Worst case is **26.6%** at think=0, where runs are short and scheduling
  noise dominates.
- Effect sizes between strategies are 2.7x to 17.2x, so three seeds separate
  the strategies comfortably, but cannot resolve differences below roughly
  27% at think=0, nor below about 16% for OCC generally.

## 4. E2, the contention grid {.exp}


A predicted crossover, recorded before the data, and refuted.

**Purpose.** E1 held agents at 20, so it could not detect whether locking's
lead is contention-dependent. E2 varies contention one factor at a time at
think=1000ms. 21 configurations at one seed cover the complete 7-point grid.

**Tradeoff explored.** Whether the cost of serialising rises with contention
fast enough to hand the advantage back to OCC, by moving agents, keys and
hot-key probability across the grid.

With 8 of 21 configurations collected, OCC led at agents=5 (1.55 against
1.52), so a crossover was predicted **and its falsifier recorded before the
deciding data**. OCC should also lead at keys=1000, the other apparently
low-contention extreme. **It did not.** Three predictions failed together.

- Locking led at keys=1000 by **25.8%**, the largest margin in the grid.
- Locking's margin at agents=50 is the *smallest*, not the largest.
- keys=1000 recorded **291** conflicts rather than the fewest.

**The error was in the premise.** `pickKey`
(`internal/workload/workload.go:307`) returns the single key `k0` with
probability `hot_p`, so at `hot_p=0.5` half of all accesses land on one key
whatever `keys` is, and raising keys 100-fold dilutes only the uniform half
that was never the bottleneck. Varying one factor at a time, keys and hot_p
never move together, so **keys=1000 is not a low-contention configuration**.
So the crossover is withdrawn. The agents=5 lead that prompted it was a 2.0%
margin at one seed, inside the seed band, with 5 agents barely contending for
2 vCPUs.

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

**Analysis.** Six of seven points favour locking in **all three** seeds. The
agents=5 point that prompted the prediction is worse than unresolved, it is
**sign-unstable** at 0.98 against 1.28 and 1.23, and its mean favours locking.
The margin is not merely small, it changes sign, and **no configuration shows
OCC ahead once measured three times.**

**Locking's variance runs inverse to contention**, which was not predicted.
Spread as max-min over mean runs keys=1 **0.1%**, hot_p=0.9 4.9%, keys=1000
5.1%, agents=50 22.2%, default 22.8%, agents=5 23.1%, hot_p=0 **50.7%**.

- The three hot_p=0 locking runs each committed 69 of 69 with zero conflicts
  and zero abandonments, in windows of 11.81, 10.01 and 8.23s. Identical work
  in different elapsed time, so this is lock-acquisition order, not
  measurement error.
- When waiting is total the schedule is forced and duration is
  near-deterministic. With slack, convoying either happens or does not.
- OCC sits at 6-19% everywhere because it tracks a conflict *rate*, which is
  statistical and therefore stable.

**Serialisation is a variance reducer, not only a throughput cost.**

**The seed-robust numbers are those counted from events. The fragile ones are
those divided by a wall-clock window.** E2's default point repeats an earlier
run an hour apart on the same instances, measuring run-to-run variation
directly, at baseline +0.10%, locking -2.61%, **OCC +10.05%**. At one seed
only keys=1000 and hot_p=0.9 clear OCC's own spread. The rest are
directionally consistent and individually unresolved.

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

## 5. The network leg {.exp}


**Purpose.** Every number above was measured with the three storage nodes on
loopback, so the comparison might be an artefact of one machine.

**Tradeoff explored.** Whether transport latency changes the OCC/locking
balance.

**Setup.** Two `m5.large` in one AZ, storage nodes on one, workload on the
other, over the VPC, plus a loopback leg on the same instance. That isolates
transport with CPU, toolchain and disk held fixed. Data on branch
`claude/ec2-deploy-c09cf8`.

**Limitations of this experiment.** One seed per cell, two instances in one
availability zone, so this tests same-AZ transport and says nothing about a
cross-region or congested network.

### 5.1 Same-AZ VPC costs 2.1x loopback, not 20x

**Results.** Raw-socket round trips, one persistent connection, `TCP_NODELAY`, 2000 samples
after 50 warm-ups, three repeats.

| path | p50 | mean |
|---|---|---|
| loopback | 0.073 / 0.073 / 0.076 ms | ~0.077 ms |
| same-AZ VPC | 0.157 / 0.161 / 0.165 ms | ~0.162 ms |

**+0.085 ms per request, a 2.1x ratio**, repeatable to 0.01 ms. That refutes
the premise the EC2 leg was commissioned under, which assumed ~20x. Loopback
is not free, it is ~0.073 ms of syscall, HTTP parse and handler, so a 20x
ratio would need loopback near 0.008 ms, which no HTTP round trip achieves.

### 5.2 The wasted-time result reproduces on real hardware

Wasted reasoning seconds per committed write.

![Wasted reasoning per commit under OCC, laptop against same-AZ EC2, at 100ms,
1s and 5s. The two bars track each other at every point.](assets/network-leg.svg)

*Figure 3. The same curve on different hardware and a real network. think=0 is
0.00 on both and is not plotted. Laptop 3 seeds, EC2 1 seed.*

Different CPU, toolchain, storage and a real network, and the curve holds
within seed noise.

**Analysis.** It survives for a quantitative reason. 0.085 ms across ~3
requests is ~0.25 ms against transactions of 1000 ms or more, three to four
orders of magnitude below the think step. For this workload same-AZ latency is
irrelevant, which answers the objection rather than failing to find an
effect.

### 5.3 Locking, the contrast OCC is measured against

Section 3 measures locking on the laptop at three seeds, so this leg
corroborates rather than evidences. Single-seed OCC on `m5.large` reproduces
the three-seed laptop figure within 8%, on different hardware with different
seeds.

Locking held zero conflicts and 100% commit success at every think value on
both machines. That qualifier is load-bearing. Locking does not remove wasted
reasoning, it trades conflict-driven waste for expiry-driven waste, free below
the lease ceiling and total above it (3.1).

**Analysis.** The mechanism is visible in the attempt counts rather than
inferred from throughput. OCC's conflicts per transaction climb 0.77 to 7.09
as think goes 0 to 5s and commit success falls 56.6% to 12.4%, while locking
holds zero conflicts and 100% success.

**Limitations of this analysis.** These are single-seed points, so the multiples should not be
quoted as measured values. The three-seed laptop figures in section 3 are the
ones to cite.

### 5.4 Transport does not change conflict behaviour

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

### 5.5 Limitation, think=0 is below harness resolution

At think=0 these runs commit all 69 transactions in 24 ms (baseline), 100 ms
(locking) and 169 ms (OCC).

- History timestamps are whole milliseconds, so baseline's rate rests on a
  24-tick window and carries no meaningful precision.
- A CPU confound pushes the same way and cannot be removed with two instances,
  since on loopback the workload and all three nodes share 2 vCPUs.
- What survives is that both legs committed identical work and the network leg
  took 4.6x, 2.3x and 2.0x as long. That is an upper bound on transport cost,
  not an estimate of it.

## 6. What is and is not measured


**Coverage.** E1 is **48 of 54** cells by `DONE` marker, **51 of 54** by
data. E2 is complete at **63 of 63** (section 4), and the checker ran on every
collected run.

- All three strategies are measured at think 0, 100ms, 1s, 5s and on the LLM
  trace, three seeds each. `baseline` is also measured at 30s.
- `occ` at think=30s has three seeds and section 3.1 uses them, but they carry
  `NEEDS_RETRY`, having abandoned 5.8%, 4.3% and 1.4% against a 1% rule
  written for ordinary think times. Above the lease ceiling that abandonment
  is the result, not a fault.

What that leaves genuinely open.

- **`locking` has only one seed at think=30s**, the sweep's most extreme
  point. It abandons 100% of transactions with zero commits while the checker
  reports PASS, because the lease ceiling (`MAX_LIFE = 4 x TTL`, so 20s) is
  shorter than the 30s think step. It is cited from a directory the retry path
  named `-invalid-`, which every aggregate filters by name, so the figure has
  no locking point at 30s. That naming records a tripped >1% abandonment rule,
  not wrong data.
- **Hardware is not uniform.** Every E1 run is on one laptop, E2 is on
  `m5.large`. Throughput is hardware-sensitive and the aggregation key omits
  the host, so the legs must not be pooled. `tools/plots` warns when a bucket
  mixes hosts.
- **Runs use 50 commits** rather than the planned 200 (`docs/methods.md` 7.1).
- **Two plot types exist** of the nine the project plan lists, wasted time and
  throughput. See `docs/methods.md` 7.7 for two bugs that writing them
  surfaced.

## 7. Method notes


The corrections, harness bugs and measurement artefacts behind these numbers
are in `docs/methods.md`, eight entries, each a correction rather than a design
note.
