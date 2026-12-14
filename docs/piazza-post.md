# Piazza post, `project` folder

Draft for the Community Engagement component (5 marks). Written to match the
format the rest of the class used: description, team, links, main results as
bullets, then three comparisons.

**Attach:** `docs/experiments.pdf` (5 pages)

---

## Title

Final Project: CASS, concurrency control when the client thinks for 30 seconds

## Body

Hi everyone! Our team (Vaibhav Desai, Amulya Penikalapati, Boru Chen) built
CASS, a sharded key-value store for agent workloads. We wanted to answer one
question. Normal clients hold state for microseconds. An LLM agent holds it for
seconds, because it is waiting on inference. Does that change which concurrency
control you should pick?

The store is three Go nodes with a WAL, consistent hashing, and a pluggable
strategy. `baseline` has no concurrency control. `occ` reads a version, thinks,
and refuses the commit if the version moved. `locking` takes a lease on the key
before thinking, and renews it while thinking. Our workload is agents that
read, think, then write, where the think step is either a fixed sleep or a
replay of measured LLM latencies. Every run is checked by a linearizability
checker. We ran locally and on EC2 with Terraform.

Team Members: Vaibhav Desai, Amulya Penikalapati, Boru Chen
Proposal: @1006 (Project Proposal: Concurrent Agent State Store)
Experiments Report: `experiments.pdf` (attached, 5 pages)
Code: https://github.com/Concurrent-Agent-State-Store/CASS

Main results:

- **The headline.** Wasted reasoning time per committed write, as the think
  step grows: 0.00 s at no think, 0.24 s at 100 ms, 0.51 s on a replayed LLM
  trace, 4.98 s at 1 s, 38.02 s at 5 s, and 251.67 s at 30 s. The usual
  argument for optimism is that conflicts are rare, so skipping lock overhead
  wins. That assumes a retry is cheap. For an agent it is not, because a
  rejected commit throws away the whole reasoning step.
- **Locking won on throughput too, which we did not expect.** It beat OCC at
  every think step we measured: 1.87x at no think, 1.47x at 100 ms, 1.28x on
  the trace, 1.17x at 1 s, 1.14x at 5 s. Below the lease ceiling there is no
  tradeoff to report. Locking is better on both axes at once.
- **Real agent latency costs more than its average suggests.** The replayed
  trace wastes 0.51 s per commit against 0.24 s for a fixed 100 ms sleep, even
  though the trace mean is only 179 ms. It spreads out to 303 ms, and OCC is
  hurt by that tail, not by the average. Modelling agent latency as a constant
  will understate what OCC costs you.
- **At a 30 s think step all three strategies fail, each differently.** Our
  lease ceiling is 20 s (four times `LEASE_TTL_MS`), so a 30 s think step does
  not fit inside it. `baseline` commits 69 times, wastes nothing, and fails the
  checker. `occ` commits 66 and passes the checker, but burns 251.67 s of
  reasoning per commit, which is 4.2 to 4.9 hours of inference per run.
  `locking` commits zero and passes the checker. Its agents took 295 leases and
  renewed them 540,912 times successfully, then attempted no commits at all,
  because every lease died before the thinking finished. So the ranking
  inverts, and the cause is the think step growing past the lease lifetime, not
  contention.
- **A store can pass its correctness check and be useless.** That locking run
  reports `committed: 0, abandoned: 20, pass: true`. Nothing was written, so
  nothing could be written wrongly. This is why we track abandonment as its own
  number.
- **Our most reliable result is not a throughput number.** Across a 7-point
  contention grid at three seeds, locking had exactly zero conflicts and
  exactly 1.000 commit success at every point, while OCC finished between 9.9%
  and 42.9% of the attempts it started. Those need no error bar because the
  commit target is fixed. Most of our throughput margins sat inside
  single-seed noise.
- **Serialising requests made runs more predictable.** Locking's throughput
  spread is 0.1% at the most contended point and 50.7% at the least, which is
  backwards from what you would expect. When everyone waits, the order is
  forced. OCC stays at 6% to 19% everywhere because it tracks a conflict rate,
  and rates are noisy.
- **Faults.** 7 scenarios pass: agent crash, lost response, rogue renewer and
  storage restart, against both OCC and locking. The checker ran on all 139
  runs, not only at the end.

We also predicted a contention crossover and had to withdraw it. OCC led
locking at 5 agents, so we wrote down what would falsify the claim: OCC should
lead at 1000 keys too. It did not. Our key picker returns one hot key with
probability `hot_p`, so at `hot_p=0.5` half of all accesses hit that key no
matter how many keys exist. At three seeds the 5-agent point turned out to be
sign-unstable rather than a real win.

Three projects most like ours:

**1. Course Registration System** (Suyash Muley, Santosh Sunkara, Sameep
Sawant) https://piazza.com/class/mtjky38bxxi60o/post/1198

Similarities: Both compare concurrency-control strategies on a contended
resource and check an invariant after every run. Their naive strategy
over-enrolled in all 13 runs; our `baseline` fails the linearizability checker
at every think step.

Differences: Their transactions are short, so a seat claim fits in one atomic
SQL statement. Ours cannot, because our critical section contains the
inference.

What we learned: Their strategy ranking reversed between laptop and AWS and
they could not say why, since the strategies ran in a fixed order. Ours
reversed too, but we could name the cause. Our 30 s runs were laptop-only, so
we should check whether the inversion point moves on EC2.

**2. PixelCanvas** (Xiang Li, Alexandra Descoteaux, William Beeker)
https://piazza.com/class/mtjky38bxxi60o/post/1192

Similarities: Both implement several concurrency strategies behind one API and
compare them under load. Theirs are a global sequencer and last-writer-wins
with Lamport clocks; ours are `baseline`, `occ` and lease-based locking.

Differences: A lost pixel costs a user almost nothing, so last-writer-wins is a
real option for them. A lost write costs us 251.67 s of reasoning at a 30 s
think step, so we can never drop one and call the conflict resolved.

What we learned: They say how much a lost write costs should decide how much
conflict machinery a system needs, and conclude a simple sequencer is enough.
We reached the same rule from the expensive end. That reframed our claim. It is
not that locking beats OCC, it is that the price of a discarded attempt decides
the design.

**3. AI F1 Pit Wall** (Dhruv, Karthik, Rohil)
https://piazza.com/class/mtjky38bxxi60o/post/1195

Similarities: Both measure work that is worthless unless it finishes inside a
window. Their replan must publish before the next lap; our agent must commit
before its lease expires. Both report waste directly instead of throughput
alone.

Differences: Their deadline is fixed by the race, so they can only shed work to
fit it. Ours is a parameter we chose, four times `LEASE_TTL_MS`, so we can also
resize the lease.

What we learned: Their fix is to skip a replan whose window is shorter than one
round of jobs, which is admission control on exactly the thing that defeated
us. Our agents take a lease, renew it 540,912 times, and abandon anyway.
Refusing to start when the expected think time exceeds the remaining lease
would turn our silent zero-commit run into an explicit refusal.

One tip for anyone measuring a system like this. Four separate bugs in our
own plotting tool each produced a believable number instead of an error. The
worst grouped runs by a key that did not include the hostname, so laptop and
EC2 runs were silently averaged together. If a number looks plausible, that is
not evidence it is right. We now cross-check the plots against the raw run
records automatically.

Happy to answer questions. We would especially like to hear from teams whose
clients are fast rather than slow. We expect our result to flip for short
transactions, because then a retry is cheap again and the textbook rule
applies.
