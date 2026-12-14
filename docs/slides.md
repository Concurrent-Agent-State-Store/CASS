---
title: "CASS: concurrency control when the client thinks for 30 seconds"
subtitle: "A sharded key-value store for multi-agent workloads"
author: "Vaibhav Desai, Amulya Penikalapati, Boru Chen  ·  CS6650, Fall 2026"
---

## The problem

A normal client holds state for **microseconds**. An LLM agent holds it for
**seconds**, because it is waiting on inference.

Two agents read the same key, both reason about it, and both write back. The
second write silently destroys the first. This is the classic lost update, but
the window is now thousands of times wider.

Our question: **does that change which concurrency control you should pick?**

The textbook rule says use optimistic concurrency control when conflicts are
rare. That rule quietly assumes something we set out to test.

## What we built

A sharded key-value store in Go. Three nodes, consistent hashing, a
write-ahead log per node, and a concurrency strategy chosen at run time.

| strategy | how it behaves |
|---|---|
| `baseline` | no concurrency control at all |
| `occ` | read a version, think, refuse the commit if the version moved |
| `locking` | take a lease on the key before thinking, renew it while thinking |

The workload is agents that **read, think, then write**. The think step is
either a fixed sleep or a replay of measured LLM latencies.

Every run is checked by a linearizability checker.

## How we measured it

Two experiments and a network leg, run locally and on EC2.

- **E1** think-time sweep: 6 think values x 3 strategies x 3 seeds
- **E2** contention grid: 7 points, agents 5 to 50, keys 10 to 1000, 3 seeds
- **Network leg** same-AZ VPC against loopback, to test whether the result is
  an artefact of one machine

Under all three: a linearizability checker on **every run**, and a fault
harness of 7 scenarios (agent crash, lost response, rogue renewer, storage
restart) against both OCC and locking.

Our headline metric is not throughput. It is **wasted reasoning time per
committed write**: inference spent on attempts that never commit.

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

## The same result as a curve

![](docs/assets/wasted-deck.svg)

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

## At 30 seconds, all three fail

Our lease ceiling is 20 s, four times `LEASE_TTL_MS`. A 30-second think step
does not fit inside it.

| strategy | checker | commits | verdict |
|---|---|---|---|
| `baseline` | **FAIL** | 69 | fast, cheap, wrong |
| `occ` | PASS | 66 | correct, and ruinous |
| `locking` | PASS | **0** | correct, and does nothing |

`occ` burns 4.2 to 4.9 hours of inference per run. `locking` took 295 leases
and renewed them **540,912 times** successfully, then attempted no commits at
all, because every lease died before the thinking finished.

The ranking inverts, and the cause is the think step crossing the lease
lifetime, not contention.

## Correct, and useless

That locking run reports:

<div class="big">committed: 0 &nbsp; abandoned: 20 &nbsp; pass: true</div>

Nothing was written, so nothing could be written wrongly. The store is
provably correct while completing no work at all.

This is why we track abandonment as its own number. **A passing checker does
not mean the system works.** It only means the system did not corrupt the work
it did.

## What we trust most

Across the 7-point contention grid at three seeds:

- `locking` recorded **exactly zero conflicts** and **exactly 1.000 commit
  success** at every point. It never discards work, it waits.
- `occ` completed between **9.9% and 42.9%** of the attempts it started.

These need no error bar, because the commit target is fixed. Most of our
throughput margins, by contrast, sat inside single-seed noise.

**Serialising also reduced variance.** Locking's throughput spread runs
*inverse* to contention: 0.1% at the most contended point, 50.7% at the least.
OCC stays at 6% to 19% everywhere, because it tracks a conflict rate, and
rates are statistical.

## What went wrong

Our recurring failure was components reporting success while being wrong.
Nothing crashed.

- Four bugs in our own plotting tool each produced a **plausible number**
  instead of an error. The worst grouped runs by a key that omitted the
  hostname, so laptop and EC2 runs were silently averaged together.
- A retry path was structurally unable to succeed: it capped the retry using
  the unmultiplied timeout while running with a 10x multiplier.
- We predicted a contention crossover, wrote down what would falsify it, and
  the test falsified it. Our key picker returns one hot key with probability
  `hot_p`, so raising the key count diluted only the half that was never the
  bottleneck.

We now cross-check the plots against the raw run records automatically.

## Conclusion

<div class="big">Choose your concurrency control by the cost of a retry, not by the expected conflict rate.</div>

For an LLM agent a retry throws away the inference, so optimism stops paying
long before conflicts become common.

But locking only works while an agent can finish thinking inside one lease
lifetime. Cross that line and it stops dead, correctly and silently.

**The design rule has two parts.** Use leases, and size the lease for your
slowest expected inference, not your median one.
