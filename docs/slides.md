---
title: "Concurrency control when the client thinks for 30 seconds"
subtitle: "CASS, a sharded key-value store for multi-agent workloads"
author: "Vaibhav Desai, Amulya Penikalapati, Boru Chen  ·  CS6650, Fall 2026"
---

## 1. The problem {.divider}

Why an agent holding state is not an ordinary client.

## An agent holds state orders of magnitude longer

<div class="stats">
<div class="stat"><span class="n">microseconds</span><span class="l">a conventional OLTP client holds a record between read and write</span></div>
<div class="stat accent"><span class="n">175 ms</span><span class="l">median for our own agent, measured over 101 real reasoning steps</span></div>
</div>

Two agents read the same key, both reason about it, and both write back. The
second write silently destroys the first. That is the classic lost update, but
the window is now orders of magnitude wider.

**The textbook rule says use optimistic concurrency control while conflicts
are rare.** That rule quietly assumes a retry is cheap. For an agent it is not.

## 2. What we built {.divider}

A store with three strategies, and a way to measure what each one throws away.

## Three strategies, one store

A sharded key-value store in Go. Three nodes, consistent hashing, a
write-ahead log per node, strategy chosen at run time.

| strategy | how it behaves | what it risks |
|---|---|---|
| `baseline` | no concurrency control | lost updates |
| `occ` | read a version, think, refuse the commit if it moved | discarded reasoning |
| `locking` | take a lease on the key, renew it while thinking | waiting, and lease expiry |

Agents **read, think, then write**. The think step is a fixed sleep or a
replay of 101 measured LLM calls.

## What we measured, and how

<div class="cols">
<div>

- **E1** think-time sweep. 6 think values x 3 strategies x 3 seeds
- **E2** contention grid. 7 points, 5 to 50 agents, 10 to 1000 keys, 3 seeds
- **Network leg.** Same-AZ VPC against loopback, on EC2

Underneath all three, a linearizability checker on every completed run and a
fault harness of 7 scenarios.

</div>
<div class="card accent">
<h4>The metric</h4>
<p><strong>Wasted reasoning time per committed write.</strong> Inference spent
on attempts that never commit. Not throughput, not conflict rate, because a
conflict that discards 30 seconds of thinking is not the same event as one
that discards microseconds.</p>
</div>
</div>

## 3. What we found {.divider}

Wasted reasoning grows far faster than the conflicts that cause it.

## The cost per committed write explodes

<div class="stats">
<div class="stat"><span class="n">3.2x</span><span class="l">more conflicts from think=100 ms to 5 s</span></div>
<div class="stat accent"><span class="n">161x</span><span class="l">more reasoning discarded over the same range</span></div>
</div>

| think step | 0 | 100 ms | LLM trace | 1 s | 5 s | 30 s |
|---|---|---|---|---|---|---|
| wasted per commit | 0.00 s | 0.24 s | 0.51 s | 4.98 s | 38.02 s | **251.67 s** |

At a 5-second think step every committed write costs **38 seconds** of thrown-away
reasoning, 7.6x the think time itself.

## The same result as a curve

![Wasted reasoning per committed write under OCC, log scale, rising across three orders of magnitude](docs/assets/wasted-deck.svg)

<p class="note">OCC, three seeds per point, log scale. Baseline and locking record 0.00 s at every point drawn here.</p>

## Why it happens

> When OCC refuses a commit, the agent has to think again from scratch. The
> retry does not cost a few microseconds. It costs the whole reasoning step.

<div class="cols">
<div class="card"><h4>OCC pays in think time</h4><p>Every conflict discards an
entire inference. Longer reasoning also widens the window a competing commit
can land in, so conflicts get more frequent as they get more expensive.</p></div>
<div class="card"><h4>Locking pays in lease wait</h4><p>Nothing is discarded.
Agents queue instead. The cost is bounded by how long others hold the key, not
by how long thinking takes.</p></div>
</div>

At think=0 OCC still records 69 conflicts but wastes **zero** time, because
there is nothing to discard. The cost is not conflict. It is conflict
multiplied by the value of what was in flight.

## Locking also won on throughput

We expected locking to waste less and pay for it in speed. It did not.

| think step | 0 | 100 ms | LLM trace | 1 s | 5 s |
|---|---|---|---|---|---|
| locking vs OCC | **1.87x** | 1.47x | 1.28x | 1.17x | 1.14x |

**Below the lease ceiling there is no tradeoff to report.** Locking is better
on both axes at once, and no point in our data shows OCC ahead once measured
at three seeds.

## 4. Where it breaks {.divider}

Past the lease ceiling every strategy fails, each in its own way.

## At 30 seconds, all three fail

<p class="kicker">Our lease ceiling is 20 s, four times <code>LEASE_TTL_MS</code>. A 30-second think step does not fit inside it.</p>

<div class="cols">
<div class="card"><h4><code>baseline</code> &nbsp; 69 commits</h4><p>Full progress,
nothing wasted, and <strong>wrong</strong>. The checker fails it on lost
updates, by design.</p></div>
<div class="card"><h4><code>occ</code> &nbsp; 65 to 68 commits</h4><p>Correct, and
makes progress. Pays <strong>4.2 to 4.9 hours</strong> of inference per run to
do it.</p></div>
<div class="card accent"><h4><code>locking</code> &nbsp; 0 commits</h4><p>Correct,
and does nothing at all. Every lease dies before the thinking finishes.</p></div>
</div>

That locking run took **321 leases** and renewed them **584,417 times**
successfully, then attempted no commits whatever. The ranking inverts, and the
cause is the think step crossing the lease lifetime, not contention.

## Correct, and useless

<div class="stats">
<div class="stat"><span class="n">0</span><span class="l">transactions committed</span></div>
<div class="stat"><span class="n">96 min</span><span class="l">of reasoning discarded</span></div>
<div class="stat accent"><span class="n">PASS</span><span class="l">linearizability checker verdict</span></div>
</div>

<p class="note">All three figures come from the one attempt of this cell that the checker scored. The repeat agrees, at 0 commits and 105 minutes.</p>

Nothing was written, so nothing could be written wrongly. The store is
provably correct while completing no work at all.

**A passing checker does not mean the system works.** It only means the system
did not corrupt the work it did. That is why we track abandonment as its own
number.

## 5. What to trust {.divider}

Which numbers carry weight, and what we got wrong on the way.

## What we trust most

<div class="stats">
<div class="stat"><span class="n">1.000</span><span class="l">locking commit success at all 7 contention points, with exactly zero conflicts</span></div>
<div class="stat accent"><span class="n">9.9–42.9%</span><span class="l">OCC commit success across the same 7 points</span></div>
</div>

<div class="cols">
<div>

**These need no error bar**, because the commit target is fixed. Our
throughput margins are the weaker half of the data, since three seeds show
direction rather than size.

</div>
<div>

**Serialising also reduced variance.** Locking's spread runs *inverse* to
contention, 0.1% at the most contended point and 50.7% at the least. OCC sits
at 6–19% everywhere, because it tracks a rate.

</div>
</div>

## What went wrong

<p class="kicker">Our recurring failure was components reporting success while being wrong. Nothing crashed.</p>

<div class="cols">
<div class="card"><h4>Plots that lied</h4><p>Three defects in the aggregation,
each producing a plausible number. The worst scored a real run as
<strong>0.000 commits/s</strong> and averaged that zero in.</p></div>
<div class="card"><h4>A cost model wrong twice</h4><p>Once 3x low, once 2x
high. A run that cannot commit is bounded by its duration, not its commit
target.</p></div>
<div class="card"><h4>A prediction we killed</h4><p>We predicted a contention
crossover, wrote the falsifier first, and the data refuted it. Raising keys
diluted only the half that was never the bottleneck.</p></div>
</div>

## Conclusion

<div class="big">A retry does not cost microseconds. It costs a whole inference.</div>

<div class="cols">
<div>

At think=5 s, OCC discards **38 seconds** of reasoning per committed write.
Locking discards none and commits **1.14x** faster. Optimism stops paying long
before conflicts become common.

</div>
<div>

But locking only holds while an agent finishes inside one lease. Past our 20 s
ceiling it commits **nothing for 96 minutes**, and the checker still says
PASS.

</div>
</div>

**Two things we would tell the next team.** Size the lease for your slowest
inference, not your median one. And measure discarded reasoning directly,
because throughput and conflict rate both look healthy right up to the point
the store stops committing.
