# Piazza post, `project` folder

Draft for the Community Engagement component (5 marks). Written to match the
format the rest of the class used: description, team, links, main results as
bullets, then three comparisons.

**Attach:** `docs/experiments.pdf` (5 pages)
**Still to fill in:** our proposal post number (the `@NNN` on the Proposal line).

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
Proposal: @NNN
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
at every think step. Both of us also hit a strategy ranking that reversed
between conditions.

Differences: Their transactions are short, so they can make a seat claim one
atomic SQL statement. We cannot, because our critical section contains the
inference. Their locking holds a row for the length of a request; ours has to
renew a lease while an agent thinks, which is what eventually breaks it.

What we learned: Their ranking reversed between laptop and AWS, and they could
not pin down the cause because the strategies ran in a fixed order. Ours
reversed too, but we could name the mechanism (the lease ceiling). Their result
is a useful warning for us, because our 30 s cells were run on a laptop only.
We should check whether the inversion point moves on EC2.

**2. TokenGate** (Nisha Murthy Dinesh, Nikhil Kundalli Harish, Nikhil
Shreeshail Hugar) https://piazza.com/class/mtjky38bxxi60o/post/1193

Similarities: Both projects are about LLM work where the expensive thing is the
model call, not the coordination. Both found that read-check-write is wrong
under concurrency. Their non-atomic budget check let apps overshoot by up to
4,700%; our `baseline` loses updates at every think step.

Differences: They limit and route requests before the model runs. We protect
state while the model runs. Their reservation problem is that the cost is only
known when the reply ends, so they reserve a guess and settle afterwards. Ours
is that the duration is only known when the reasoning ends, which is the same
uncertainty applied to a lease instead of a budget.

What we learned: Their fix was to make check-and-spend one atomic Lua script.
We cannot use that fix, because our critical section is seconds of inference.
That contrast sharpens our own conclusion. When the protected work is short,
make it atomic. When it is long, you have to lease it, and then the lease
length becomes the thing that decides whether the system works.

**3. AI F1 Pit Wall** (Dhruv, Karthik, Rohil)
https://piazza.com/class/mtjky38bxxi60o/post/1195

Similarities: Both projects measure work that is worthless unless it finishes
inside a window. Their Monte Carlo replan has to publish before the next lap
starts; our agent has to commit before its lease expires. Both of us therefore
report waste directly instead of reporting throughput alone. They count the
replans that missed the lap, and we count reasoning time spent on attempts that
never commit. Both also put an LLM on a path with a timeout and a fallback.

Differences: Their deadline is external and set by the race. Ours is a
parameter we chose, four times `LEASE_TTL_MS`. So they can only shed work to
fit the deadline, while we can also resize the lease. Their coordinator is a
single task holding state in memory, and replacing it on Fargate lost 38 of 95
decisions. Our state sits on three nodes with a write-ahead log, so the
equivalent failure is covered by our storage-restart scenario instead.

What we learned: Their fix is to skip a replan whose window is shorter than one
round of jobs. That is admission control on exactly the quantity that defeated
us, which is work that cannot finish in time. We have no such check. Our
locking agents take a lease, renew it 540,912 times, and abandon anyway. A test
at acquire time, refusing to start when the expected think time exceeds the
remaining lease, would turn our silent zero-commit run into an explicit
refusal. That is the clearest single improvement any other team's post has
given us. Their autoscaling reacting in about 5 minutes to a spike lasting 1 to
2 minutes is also the same failure shape as our 20-second lease against a
30-second think step: a timing constant chosen without reference to the real
timescale of the work.

One tip, in the spirit of TokenGate's Locust warning. Four separate bugs in our
own plotting tool each produced a believable number instead of an error. The
worst grouped runs by a key that did not include the hostname, so laptop and
EC2 runs were silently averaged together. If a number looks plausible, that is
not evidence it is right. We now cross-check the plots against the raw run
records automatically.

Happy to answer questions. We would especially like to hear from teams whose
clients are fast rather than slow. We expect our result to flip for short
transactions, because then a retry is cheap again and the textbook rule
applies.
