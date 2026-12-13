# EC2 runs: what real network latency costs (issue #12, part E)

Two sweeps, the same 12 configurations, run one after the other on one pair of
`m5.large` instances in `us-east-1a` on 2026-12-13, about 9 minutes each,
12/12 complete with 0 failed and 0 timed out in both.

| Leg | Storage nodes | Shard map | Transport |
|---|---|---|---|
| `ec2loop` | on the workload instance | `shards.local.json` | `127.0.0.1` |
| `ec2net` | on a second instance | `shards.ec2.runtime.json` | VPC, same AZ |

Comparing the two legs against each other, rather than against a laptop,
isolates the transport: same instance type, same hour, same binaries, same
seed. `COMMITS_OVERRIDE=50`, 20 agents, 10 keys, `hotKeyP` 0.5, lease TTL 5 s,
seed 1.

## 1. Same-availability-zone networking costs about 2.1x loopback per request

Raw socket, one persistent connection, `TCP_NODELAY`, 2000 samples after 50
warm-ups, against the same idle node, three repeats each
(`deploy/ec2/measure_rtt.py`):

| Path | p50 | mean |
|---|---|---|
| loopback, store host to `127.0.0.1:8081` | 0.073 / 0.073 / 0.076 ms | ~0.077 ms |
| VPC, workload host to storage host | 0.157 / 0.161 / 0.165 ms | ~0.162 ms |

About **+0.085 ms per request, a 2.1x ratio**, repeatable to within 0.01 ms.

This refutes the assumption the deployment was specified under, that loopback
understates network cost by roughly 20x. Loopback is not free: it is ~0.073 ms
of syscall, HTTP parse and handler time. A 20x gap would need loopback near
0.008 ms, which no HTTP round trip achieves.

The method matters more than it looks. The same measurement through Python's
`http.client` gave 0.235 ms loopback against 0.240 ms over the VPC — a 2% gap —
because the client's own ~0.16 ms per-request overhead is larger than the
effect. **A measurement whose own overhead exceeds the effect will report no
effect.** Both methods are kept in the tool for that reason.

## 2. The agent workload is insensitive to that latency above think = 0

Throughput, transactions per second, negative meaning slower over the network:

| think | baseline | locking | occ |
|---|---|---|---|
| 0 ms | -80.4% | -58.5% | -46.4% |
| 100 ms | -6.0% | -1.2% | -5.0% |
| 1000 ms | -0.9% | -6.0% | -3.6% |
| 5000 ms | -0.2% | **+16.5%** | **+5.9%** |

Above think = 0 the effect is gone. At 1 s and 5 s the deltas are inside the
±16% seed-to-seed band the local sweep measured, and two of them are
*positive* — the network leg apparently faster, which no network effect can
cause. Those are noise, and their size is the honest measure of how much
resolution a single seed buys.

The mechanism is arithmetic: +0.085 ms across roughly three requests per
transaction is ~0.25 ms, against a transaction that spends 1,000-5,000 ms
thinking. The think step dominates by three to four orders of magnitude.

**For the report:** an agent workload whose transactions contain a long
reasoning step is essentially indifferent to same-AZ network latency. This is
a positive result about the workload class, not a null result.

### Caveat on the think = 0 row, which is the only large effect here

Those numbers rest on very short measurement windows:

| | loopback window | network window | transactions |
|---|---|---|---|
| baseline think 0 | 0.020 s | 0.093 s | 69 |
| locking think 0 | 0.088 s | 0.198 s | 69 |
| occ think 0 | 0.151 s | 0.309 s | 69 |

History timestamps are whole milliseconds, so baseline's loopback rate rests
on a **24-tick window**: roughly 2,900 commits/s is not a noisy measurement but
one below the harness's resolution, and the window edges are themselves coarse.
`tools/plots` excludes these points rather than reporting them, which is the
better choice; `docs/experiments.md` states the exclusion instead of a ratio. This is exactly the limitation `docs/plan-12-experiments.md` raises in
critique point 1, whose fix — take latency from the nodes' own histogram —
this harness does not implement, as it saves no `metrics-node-N.txt`.

What survives: both legs committed the identical 69 transactions, and the
network leg took 4.6x, 2.3x and 2.0x as long to do it. The *direction* and
rough size are real — with no think time, transport is the only cost, so it
sets the rate — but the precise percentages should not be quoted.

## 3. Network latency does not change conflict behaviour

OCC, same configs, both shapes:

| think | loopback conflicts/txn | network conflicts/txn | loopback commit success | network commit success |
|---|---|---|---|---|
| 0 ms | 0.48 | 0.77 | 67.6% | 56.6% |
| 100 ms | 2.38 | 2.33 | 29.6% | 30.0% |
| 1000 ms | 5.04 | 5.39 | 16.5% | 15.6% |
| 5000 ms | 7.87 | 7.09 | 11.3% | 12.4% |

Above think = 0 the pairs agree to within a few percent, in both directions.
The conflict window is set by how long a transaction holds a stale read, which
is the think time; 0.085 ms neither lengthens nor shortens it meaningfully.

The OCC story itself is clear and shape-independent: conflicts per transaction
climb 0.48 → 7.87 as think goes 0 → 5000 ms, and commit success falls 67.6% →
11.3%. Longer reasoning means a longer vulnerability window.

## 4. Locking beats OCC at every think time, in both shapes

| think | loopback locking/occ | network locking/occ |
|---|---|---|
| 0 ms | 2.51x | 1.94x |
| 100 ms | 1.52x | 1.58x |
| 1000 ms | 1.29x | 1.26x |
| 5000 ms | 1.14x | 1.26x |

### Two tools, one dataset: the ratios above depend on the warm-up trim

`docs/experiments.md` reports this comparison from `tools/plots` and gets
different magnitudes: 1.40x / 1.27x / 1.17x on loopback and 1.49x / 1.23x /
1.21x on the network, at think 100 / 1000 / 5000 ms. Both tools are right.
The difference is entirely the measurement window:

| think | loopback, 10% trim | loopback, no trim | network, 10% trim | network, no trim |
|---|---|---|---|---|
| 0 ms | 2.51x | 1.72x | 1.94x | 1.56x |
| 100 ms | 1.52x | **1.40x** | 1.58x | **1.49x** |
| 1000 ms | 1.29x | **1.27x** | 1.26x | **1.23x** |
| 5000 ms | 1.14x | **1.17x** | 1.26x | **1.21x** |

Recomputing with the trim removed reproduces `tools/plots` **exactly** at all
six measurable points.

That exact agreement turned out to be misleading, and the reason is the most
transferable thing this comparison produced. `tools/plots` was applying the
trim to the numerator but not to the window: it counted 0.9n commits and
divided by the span from the run's first event to its last commit, so every
absolute rate it reported was low by about the trim fraction (fixed in
`b720cb1`). A constant factor like that **cancels in a ratio and survives in a
rate**. So two independent tools agreed to the digit on every comparative
claim while disagreeing about the numbers underneath, and the agreement read
as evidence of correctness when it was nothing of the kind.

`compare.py` does not share that fault — its numerator and window both start
at the same boundary, so there is no constant factor to cancel — and this was
checked rather than assumed. Recomputing the ratios three ways (window from
the trim point, from the first counted commit, and as commits-minus-one over
the span between first and last counted commit) changes them by at most 0.01x
at every measurable point, because the lead-in gap between the trim point and
the first counted commit is 12-2502 ms against windows of 4-175 s. The
absolute rates in this file are therefore sound to within about 2%. The table at the top of this section uses
`compare.py`'s 10% warm-up trim, which `docs/plan-12-experiments.md` specifies;
`tools/plots` measures first event to last commit. Two independent
implementations agreeing to the digit once the window is matched is good
evidence that neither has a bug.

Which to prefer: **the no-trim figures are the more conservative ones.**
Dropping the first 10% removes the warm-up, where completions are sparse, so
it raises measured throughput — and it raises it most where the window is
shortest, which is exactly where the data deserves least trust (2.51x against
1.72x at think = 0). The trim is doing most of its work where it can be least
justified. The direction claim is unaffected: locking leads under both
definitions at every think value in both shapes.

Optimism does not win anywhere measured. Eight independent config pairs all
point the same way, which is worth more than any single ratio: individual
margins at 1 s and 5 s sit inside the single-seed noise band, but a consistent
direction across eight pairs and two transports is not noise.

The mechanism: **OCC pays for conflict in units of think time, locking pays in
units of lease wait.** An OCC retry re-runs the whole reasoning step, so a
conflict at think 5 s costs another 5 s; a locking agent waits for a lease and
then reasons once. Under this contention (10 keys, `hotKeyP` 0.5, 20 agents)
locking records zero conflicts at every think time while OCC reaches 7.87 per
transaction. This inverts the usual argument for optimism, and the reason is
specific to the workload: optimistic retry is cheap only when the work being
retried is cheap, and agent reasoning is not.

## 5. Lease renewal is robust across a real network

`ec2net-think5000ms-locking-s1` sits on the renewal boundary — TTL 5 s against
a 5 s think — and shows no stress at all: **86,547 lease renewals, zero
failures**, every one crossing the 0.16 ms VPC round trip. No `lease_expired`,
no lease lost, no abandonment, in any of the four locking configs. All 86,974
node-log lines are routine.

That run committed 68 transactions rather than 69, which is **not** a lease
ceiling. The workload stops issuing new transactions at 50 commits and the
in-flight ones drain: 68 = 50 + 18 agents mid-transaction at the cutoff, where
think 1000 gave 50 + 19. All 20 agents committed at least once. The gap between
the 50th and 51st commit is exactly 5.00 s at think 5000 and exactly 1.00 s at
think 1000 — one think period, the signature of serialized lock handoff — and
the drain tail spans 85.1 s and 19.1 s, about 17 and 19 think periods.

0.085 ms of added wire time against a 5,000 ms TTL is four orders of magnitude
below the point where it could matter, so this is positive evidence rather than
an absence of evidence.

## 6. The contention grid: locking never wastes work, and `keys` is not a contention knob

E2 varies one contention factor at a time around a default point of 20 agents,
10 keys, `hotKeyP` 0.5, think 1 s. Seed 1 is the `ec2e2` tree (21 configs,
12 min); seeds 2 and 3 are `ec2e2r` (42 configs, 25 min). All 63 completed on
the network shape with no retries, no timeouts and no cap hits.

**This is the only part of the project measured at three seeds**, which is why
the claims here are stated more strongly than those in sections 1-5.

### The seed-independent result

**Locking records exactly 0.000 conflicts per transaction and exactly 1.000
commit success at all seven points. OCC completes between 0.099 and 0.429 of
the commits it starts.**

| point | OCC conflicts/txn | OCC commit success |
|---|---|---|
| `a20-k1-h50` | 9.058 | 0.099 |
| `a20-k10-h90` | 8.725 | 0.103 |
| `a50-k10-h50` | 7.424 | 0.119 |
| `a20-k10-h50` (default) | 5.043 | 0.165 |
| `a20-k1000-h50` | 4.217 | 0.192 |
| `a5-k10-h50` | 1.333 | 0.429 |
| `a20-k10-h0` | 1.348 | 0.426 |

This needs no error bar. `max_commits` fixes the numerator, so commit success
is a ratio of counted events rather than a rate measured against a window, and
it does not depend on the seed, the think time or the transport. It is the
clearest single separation between the two strategies in the whole project:
under the agent workload OCC discards five to ten times the work it keeps,
while locking discards none and pays in waiting instead.

### `keys` cannot relieve contention at the default `hot_p`

The hot set is not a set. `internal/workload/workload.go:307`:

    // pickKey returns key k0 with probability HotKeyP, else a uniform key.

It returns the single key `k0` with probability `HotKeyP`, otherwise a uniform
draw over `Keys`. With `hot_p` held at its default of 0.5, half of all key
picks land on `k0` whatever `Keys` is, so raising `keys` from 10 to 1000
dilutes only the uniform half -- and that half was never the bottleneck.

The commit-success column measures exactly how little it did. If `keys=1000`
were a genuinely low-contention configuration, OCC's success there would
approach the 0.426 of `hot_p=0`. It is 0.192, nearer the default point's 0.165
than either genuinely low-contention case, after a hundredfold increase in the
key space. OCC's conflict rate does fall, 5.043 to 4.217 per transaction,
which is the non-`k0` collisions disappearing; its throughput does not improve
at all, because `k0` was always what set the rate.

**Because E2 varies one factor at a time, `keys` and `hot_p` never move
together, so no point on this grid is genuinely low-contention except
`agents=5` and `hot_p=0`.** Any hypothesis of the form "OCC wins when
contention is low" is therefore not testable on this grid as specified: the
point that looks like its low-contention case is the same `k0` bottleneck with
less noise around it. Testing it needs a point with `hot_p=0` *and* a large key
space, which the one-factor-at-a-time design does not contain.

### Locking leads at every point, and there is no crossover

The locking/OCC throughput ratio is formed **within each seed** and then
summarised. A ratio of per-strategy means would fold between-seed drift into
the comparison; pairing first cancels whatever the seed did to both strategies
alike.

| point | s1 | s2 | s3 | mean | verdict |
|---|---|---|---|---|---|
| `a5-k10-h50` | 0.963 | 1.295 | 1.234 | 1.164 | **unresolved**, straddles parity |
| `a20-k1-h50` | 1.141 | 1.079 | 1.070 | 1.097 | locking, all seeds |
| `a20-k10-h0` | 1.096 | 1.293 | 1.936 | 1.442 | locking, all seeds |
| `a20-k10-h50` | 1.071 | 1.161 | 1.290 | 1.174 | locking, all seeds |
| `a20-k10-h90` | 1.169 | 1.109 | 1.059 | 1.112 | locking, all seeds |
| `a20-k1000-h50` | 1.311 | 1.175 | 1.100 | 1.195 | locking, all seeds |
| `a50-k10-h50` | 1.016 | 1.073 | 1.110 | 1.066 | locking, all seeds |

Six of seven points put locking ahead in **every** seed, including the two that
one seed could not resolve: `hot_p=0` and `agents=50`. Three seeds agreeing on
a side of parity is a direction check and not a confidence interval, but it is
what the single-seed design could not supply at all.

**The one unresolved point is the one that looked like OCC's win.** At seed 1,
`agents=5` was the sole point where OCC led, at 0.963. Seeds 2 and 3 give 1.295
and 1.234, so the point straddles parity and its mean favours locking. The
apparent crossover at low agent counts was a single seed, and adding two more
removed it rather than confirming it. **No point in this grid shows OCC
ahead once it is measured three times.**

### Locking's throughput variance falls as contention rises

Throughput spread (max-min over the mean) across the three seeds:

| point | baseline | OCC | locking |
|---|---|---|---|
| `a20-k1-h50` | 0.1% | 6.2% | **0.1%** |
| `a20-k10-h90` | 0.6% | 8.3% | 4.9% |
| `a20-k1000-h50` | 0.1% | 12.8% | 5.1% |
| `a50-k10-h50` | 1.1% | 18.8% | 22.2% |
| `a20-k10-h50` | 0.5% | 14.9% | 22.8% |
| `a5-k10-h50` | 0.1% | 15.4% | 23.1% |
| `a20-k10-h0` | 0.2% | 8.4% | **50.7%** |

The table is ordered by locking's spread, and that order is very nearly the
contention order reversed. At `keys=1` -- where every transaction wants the
same key and locking serialises completely -- locking reproduces to 0.1%, the
most repeatable figure in the grid. At `hot_p=0`, its least contended point, it
spreads 50.7%.

The three `hot_p=0` locking runs each committed exactly 69 of 69 attempts with
zero conflicts and zero abandonments, in windows of 11.81, 10.01 and 8.23
seconds. **The work done is identical and only the elapsed time differs**, so
this is not a measurement artifact: it is lock-acquisition order. When waiting
is total the schedule is forced and the duration is deterministic; when there
is slack, which agent gets which key when is luck, and convoying either happens
or does not.

That gives the two strategies opposite variance profiles. OCC's throughput is
moderately variable everywhere (6-19%) because it tracks a conflict rate, which
is a statistical quantity and therefore stable. Locking's is near-perfect under
heavy contention and worst under light contention, because it tracks a
queueing order. Serialisation is a variance reducer, which is a real
operational property and not only a throughput cost.

### OCC's commit success is the seed-robust metric

| point | s1 | s2 | s3 | spread |
|---|---|---|---|---|
| `a20-k1-h50` | 0.099 | 0.099 | 0.101 | 1.5% |
| `a20-k1000-h50` | 0.192 | 0.194 | 0.197 | 2.5% |
| `a20-k10-h0` | 0.426 | 0.411 | 0.426 | 3.6% |
| `a20-k10-h90` | 0.103 | 0.111 | 0.112 | 8.6% |
| `a5-k10-h50` | 0.429 | 0.419 | 0.383 | 11.1% |
| `a20-k10-h50` | 0.165 | 0.146 | 0.169 | 14.7% |
| `a50-k10-h50` | 0.119 | 0.097 | 0.110 | 19.7% |

The *ordering* of the points is identical in all three seeds even where the
magnitudes move, and the locking invariant -- conflicts/txn exactly 0.000 and
commit success exactly 1.000 -- held in all 21 locking runs across all three
seeds. The conclusion of the previous subsection is reinforced here: the
figures that do not depend on the seed are the ones computed from counted
events, and the ones that do are the ones computed against a wall-clock
window.

## Reading these trees: gate every analysis on DONE

The E2 tree was collected incrementally, every five minutes while the sweep
ran, so that a reclaimed lab session could never cost more than five minutes
of work. The cost of that choice is that a collect taken mid-run copies
directories the workload is still writing. One arrived with 26 commits instead
of ~69, no `final_state`, and line 538 of its history truncated mid-write.

**A partial history does not announce itself. It yields a smaller, entirely
plausible number.** Read as complete, that run reported 96 conflicts instead
of 372 and a throughput of 3.93 against the true 1.33 — which looks exactly
like a run-to-run stability problem rather than a truncated file. It was very
nearly reported as one.

The `DONE` marker is the gate, and it held: `tools/plots` saw 12 directories,
accepted the 10 with `DONE`, and excluded both partials. `compare.py` and
`collect.sh` do the same. But the natural way to write a quick analysis script
is to glob the directories and read them, which does **not** gate, so:

- require `DONE` in any script that reads these trees;
- skip `-invalid-` and `-superseded-` directories, which are archived attempts
  that keep their `DONE` marker;
- if a run must be read without `DONE`, check that the history's last line
  parses and that a `final_state` event is present.

`collect.sh` now reports directories without `DONE` as in flight rather than
copying them silently, and checks the last line and `final_state` of every
history it does accept, since truncation is what a copy-during-write produces.

## Run-to-run stability, as distinct from seed sensitivity

The E2 grid's default point (20 agents, 10 keys, `hotKeyP` 0.5, think 1 s) is
the same parameter set as `ec2net-think1000ms`, measured an hour earlier on the
same instances under a different config id, so it is a genuine second
measurement rather than an archived attempt.

Baseline reproduces to **0.1%**: 20.72 against 20.70 transactions per second.

That is a stability figure the single-seed design could not otherwise provide,
and it matters because the ±16% band quoted throughout this file is measured
*seed-to-seed*, which conflates two things: genuine sensitivity to the seed,
and plain run-to-run variation on identical inputs. A point reproducing to
0.1% an hour apart says the second component is small, at least for baseline —
which has no conflicts and is therefore the least sensitive case. OCC's
stability is the figure that matters, since it is the strategy whose outcome
depends on contention races.

## Limitations

- **One seed per point, except E2.** Sections 1-5 are single-seed: deltas
  smaller than about ±16% cannot be separated from seed noise, going by the
  local sweep's spread, so those claims rest on direction across many points
  rather than on individual magnitudes. Section 6 is measured at three seeds
  and says per point whether the direction is resolved. Three seeds still give
  a direction check, not a confidence interval.
- **CPU confound.** In `ec2loop` the workload and three nodes share 2 vCPUs; in
  `ec2net` each side has its own. This inflates the apparent network cost at
  think = 0, where CPU is contended, and is negligible at 1 s and above, where
  the agents are asleep almost all the time. It cannot be separated with two
  instances, and it points the same way as the network effect, so the think = 0
  figures are an upper bound on transport cost, not an estimate of it.
- **Same AZ only.** Cross-AZ or cross-region would be larger. This is the
  optimistic end of "real network".
- **No think = 30000.** Those configs carry a 50-minute drain each, and the
  locking variants cannot complete by construction (lease max lifetime is
  `4 * TTL` = 20 s against a 30 s think).
- **Drain.** Both legs use `max(60s, 5 * think * agents)`, the formula in force
  when the first leg ran, not the later `max(60s, 2 * think + 10s)`. Identical
  in both legs, so it cancels in the comparison; a local sweep generated after
  `16d6137` has a different drain from these runs.
- **Server-side latency** is not recorded: this harness saves no
  `metrics-node-N.txt`, so the per-request histogram the plan calls for is
  unavailable and the node logs are the only server-side source.
