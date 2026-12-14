---
title: "CASS: concurrency control when the client thinks for 30 seconds"
subtitle: "A sharded key-value store for multi-agent workloads"
author: "Vaibhav Desai, Amulya Penikalapati, Boru Chen  ·  CS6650, Fall 2026"
---

## 1. The problem {.divider}

Why an agent holding state is not an ordinary client.

## The problem

A normal client holds state for **microseconds**. An LLM agent holds it for
as long as inference takes. We measured our own agent at a **175 ms median**,
and a larger model or a longer prompt pushes that into seconds.

Two agents read the same key, both reason about it, and both write back. The
second write silently destroys the first. This is the classic lost update, but
the window is now thousands of times wider.

Our question: **does that change which concurrency control you should pick?**

The textbook rule says use optimistic concurrency control when conflicts are
rare. That rule quietly assumes one thing, that a retry is cheap, and for an
agent it is not.

## 2. What we built {.divider}

A store with three concurrency strategies, and a way to measure what each one wastes.

## What we built

A sharded key-value store in Go. Three nodes, consistent hashing, a
write-ahead log per node, and a concurrency strategy chosen at run time.

| strategy | how it behaves |
|---|---|
| `baseline` | no concurrency control at all |
| `occ` | read a version, think, refuse the commit if the version moved |
| `locking` | take a lease on the key before thinking, renew it while thinking |

The workload is agents that **read, think, then write**. The think step is
either a fixed sleep or a replay of 101 measured LLM calls, median 175 ms.

## How we measured it

Two experiments and a network leg, run locally and on EC2.

- **E1** think-time sweep: 6 think values x 3 strategies x 3 seeds
- **E2** contention grid: 7 points, agents 5 to 50, keys 10 to 1000, 3 seeds
- **Network leg** same-AZ VPC against loopback, to test whether the result is
  an artefact of one machine

Under all three: a linearizability checker on **every completed run**, and a
fault harness of 7 scenarios (agent crash, lost response, rogue renewer,
storage restart) against both OCC and locking.

Our headline metric is not throughput. It is **wasted reasoning time per
committed write**: inference spent on attempts that never commit.

## 3. What we found {.divider}

Wasted reasoning grows far faster than the conflicts that cause it.

## The headline result

Wasted reasoning per commit, as the think step grows:

| think step | wasted per commit |
|---|---|
| 0 | 0.00 s |
| 100 ms | 0.24 s |
| LLM trace | 0.51 s |
| 1 s | 4.98 s |
| 5 s | 38.02 s |
| 30 s | **251.67 s** |

At a 30-second think step, OCC burns over four minutes of inference for every
write it successfully lands.

The 1 s, 5 s and 30 s steps sit above our measured trace. They are a parameter
sweep asking what happens when reasoning gets slower, not a claim about today.

## The same result as a curve

![Wasted reasoning seconds per committed write under OCC, rising across three orders of magnitude as the think step grows](docs/assets/wasted-deck.svg)

Three seeds per point, log scale. The climb spans three orders of magnitude.

## Why it happens

The usual defence of optimism is that conflicts are rare, so skipping lock
overhead wins.

> When OCC refuses a commit, the agent has to think again from scratch. The
> retry does not cost a few microseconds. It costs the whole reasoning step.

OCC pays for contention in units of **think time**. Locking pays in units of
**lease wait**.

So the curve is not a fact about the protocol. It is a fact about how
expensive one retry is, and that is a property of the work being protected.

## Locking also won on throughput

We expected locking to waste less and pay for it in speed. It did not.

| think step | locking vs OCC |
|---|---|
| 0 | 1.87x faster |
| 100 ms | 1.47x |
| LLM trace | 1.28x |
| 1 s | 1.17x |
| 5 s | 1.14x |

Below the lease ceiling there is **no tradeoff to report**. Locking is better
on both axes at once, and no point in our data shows OCC ahead once measured
at three seeds.

## 4. Where it breaks {.divider}

Past the lease ceiling every strategy fails, each in its own way.

## At 30 seconds, all three fail

Our lease ceiling is 20 s, four times `LEASE_TTL_MS`. A 30-second think step
does not fit inside it.

| strategy | checker | commits | verdict |
|---|---|---|---|
| `baseline` | **FAIL** | 69 | fast, cheap, wrong |
| `occ` | PASS | 65 to 68 | correct, and ruinous |
| `locking` | PASS | **0** | correct, and does nothing |

`occ` burns 4.2 to 4.9 hours of inference per run. `locking` took 321 leases
and renewed them **584,417 times** successfully, then attempted no commits at
all, because every lease died before the thinking finished.

This cell was run twice and both attempts agree. The checked attempt records
295 leases, 540,912 renewals, zero commits and a checker pass.

The ranking inverts, and the cause is the think step crossing the lease
lifetime, not contention.

## Correct, and useless

The checked attempt of that run reports:

<div class="big">committed: 0 &nbsp; abandoned: 20 &nbsp; pass: true</div>

Nothing was written, so nothing could be written wrongly. The store is
provably correct while completing no work at all.

This is why we track abandonment as its own number. **A passing checker does
not mean the system works.** It only means the system did not corrupt the work
it did.

## 5. What to trust {.divider}

Which numbers carry weight, and what we got wrong on the way.

## What we trust most

Across the 7-point contention grid at three seeds:

- `locking` recorded **exactly zero conflicts** and **exactly 1.000 commit
  success** at every point. It never discards work. It waits.
- `occ` completed between **9.9% and 42.9%** of the attempts it started.

These need no error bar, because the commit target is fixed. Our throughput
margins are the weaker half of the data, because three seeds show direction
rather than size.

**Serialising also reduced variance.** Locking's throughput spread runs
*inverse* to contention: 0.1% at the most contended point, 50.7% at the least.
OCC stays at 6% to 19% everywhere, because it tracks a conflict rate, and
rates are statistical.

## What went wrong

Our recurring failure was components reporting success while being wrong.
Nothing crashed.

- Adding wasted time to our plotting tool exposed **three defects in the
  aggregation**, each producing a plausible number instead of an error. The
  worst scored a legitimate run as **0.000 commits/s** and averaged that zero
  in, because a short-window guard fell through to a running sum.
- We costed the 30-second locking run twice and were wrong both times, once 3x
  low and once 2x high. A run that cannot commit is bounded by its duration,
  not by its commit target, and its retry was guaranteed useless before it
  started.
- We predicted a contention crossover, wrote down what would falsify it, and
  the test falsified it. Our key picker returns one hot key with probability
  `hot_p`, so raising the key count diluted only the half that was never the
  bottleneck.

None of these crashed anything. We now cross-check the plots against the raw
run records automatically, and every experiment carries its own provenance
file.

## Conclusion

<div class="big">A retry does not cost microseconds. It costs a whole inference.</div>

At a 5-second think step OCC throws away **38 seconds of reasoning for every
write it lands**, while locking throws away none and commits **1.14x** faster.
The textbook rule says optimism wins while conflicts stay rare. Here it stops
paying long before they are common.

**Locking is not a free win either.** Our lease ceiling is 20 s, so at a
30-second think step no agent finishes inside one lease. Locking commits
**nothing for 105 minutes**, and the checker still reports PASS.

**Two things we would tell the next team.** Size the lease for your slowest
inference, not your median one. And measure discarded reasoning directly,
because throughput and conflict rate both look healthy right up to the point
the store stops committing.
