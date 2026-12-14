# Piazza post, `project` folder

Draft for the Community Engagement component (5 marks). Post the Experiments
report under the `project` folder, then add the three comparison links.

**Attach:** `docs/experiments.pdf` (5 pages)
**Repo:** https://github.com/Concurrent-Agent-State-Store/CASS

---

## Title

CASS: what a 30-second "think" step does to optimistic concurrency control

## Body

We built CASS, a sharded key-value store. We wanted to answer one question.
Normal clients hold state for microseconds. An LLM agent holds it for seconds,
because it is waiting on inference. Does that change which concurrency control
you should pick?

We tested three strategies on a workload of agents that read, think, then
write: no concurrency control (`baseline`), OCC, and lease-based locking.

**The headline.** Here is the wasted reasoning time per committed write, as the
think step grows:

| think step | wasted reasoning per commit |
|---|---|
| 0 | 0.00 s |
| 100 ms | 0.24 s |
| 1 s | 4.98 s |
| 5 s | 38.02 s |

People usually defend optimism like this: conflicts are rare, so skipping lock
overhead wins. That does not hold here. The reason is simple. When OCC refuses
a commit, the agent has to think again from scratch. The retry does not cost a
few microseconds. It costs the whole reasoning step.

So OCC pays for contention in think time. Locking pays in lease wait. The
result is not really about the protocols. It is about how expensive a retry is,
and that depends on the work you are protecting.

**Our best number is not throughput.** We ran a 7-point contention grid at
three seeds. Locking had exactly zero conflicts at every point. Its commit
success was exactly 1.000 at every point. It never throws work away. It waits
instead. OCC finished between 9.9% and 42.9% of the attempts it started.

Those figures need no error bar, because the commit target is fixed. Our
throughput numbers were weaker. Most of those margins were smaller than the
noise between runs at one seed.

**We made a prediction and had to withdraw it.** OCC led locking at 5 agents.
We thought this was a contention crossover. We wrote down what would prove us
wrong: OCC should lead at 1000 keys too. It did not. Locking led there by the
biggest margin on the curve.

Our premise was wrong. Our key picker returns one hot key with probability
`hot_p`. At `hot_p=0.5`, half of all accesses hit that single key. The number
of keys does not matter. Raising keys from 10 to 1000 only spread out the other
half, and that half was never the bottleneck. We then ran all three seeds. The
5-agent point was sign-unstable, not a real win. No point in the grid shows OCC
ahead once you measure it three times.

**Two things surprised us.**

*A store can be correct and still do nothing.* We ran locking with a 30-second
think step and a 20-second lease ceiling. The agents acquired 295 leases. They
renewed them 540,912 times, successfully. They attempted zero commits. The
linearizability checker passes that run: `committed: 0, abandoned: 20,
pass: true`. The store is provably correct and gets no work done. This is why
we track abandonment separately from the checker result. A passing checker does
not mean the system works.

*Serialising requests makes runs more predictable.* Locking's throughput spread
is 0.1% at the most contended point and 50.7% at the least. That is backwards
from what you might expect. When every agent has to wait, the order is forced,
so every run takes about the same time. When there is slack, convoying
sometimes happens and sometimes does not. OCC stays between 6% and 19%
everywhere. It depends on a conflict rate, and rates are noisy. We did not
predict this. We think it may matter more to a system designer than the
throughput ratio does.

The full report is attached (5 pages). Method notes are in `docs/methods.md` in
the repo. They include four bugs in our own plotting tool. Each one printed a
believable number instead of an error.

Happy to answer questions. We would also like to hear from teams who ran
throughput-oriented workloads. How did OCC and locking compare for you? We
expect our result to flip when transactions are short.

---

## Three comparison links, TO COMPLETE

The component requires linking 3 other Final Project postings, with
similarities, differences, and what was learned. **This cannot be written until
at least three other teams have posted.** Check the `project` folder and fill
in:

1. [team/project] similarity: ... / difference: ... / learned: ...
2. [team/project] similarity: ... / difference: ... / learned: ...
3. [team/project] similarity: ... / difference: ... / learned: ...

Good candidates to look for: a team that built a store with configurable
concurrency control (a direct comparison), a team that measured a latency or
throughput tradeoff under contention (same axis, different workload), and a
team whose clients are fast rather than slow (our result should flip).
