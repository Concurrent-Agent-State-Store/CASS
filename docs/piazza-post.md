# Piazza post -- `project` folder

Draft for the Community Engagement component (5 marks). Post the Experiments
report under the `project` folder, then add the three comparison links.

**Attach:** `docs/experiments.pdf` (5 pages)
**Repo:** https://github.com/Concurrent-Agent-State-Store/CASS

---

## Title

CASS: what a 30-second "think" step does to optimistic concurrency control

## Body

We built CASS, a sharded key-value store, to answer one question: what happens
to concurrency control when the client holds state across *seconds* of LLM
inference rather than microseconds of compute? We compared three strategies --
no concurrency control, OCC, and lease-based locking -- under a workload of
agents that read, think, then write.

**The headline.** Wasted reasoning time per committed write, as the think step
grows:

| think step | wasted reasoning per commit |
|---|---|
| 0 | 0.00 s |
| 100 ms | 0.24 s |
| 1 s | 4.98 s |
| 5 s | 38.02 s |

The usual argument for optimism is that conflicts are rare enough that
avoiding lock overhead wins. That argument breaks here, and the reason is
simple once stated: **a retried transaction re-runs the whole reasoning step.**
OCC pays for contention in units of think time; locking pays in units of lease
wait. So the headline result is really a statement about what a retry *costs*,
which is a property of the work being protected, not of the protocol.

**The number we trust most isn't throughput.** Across a 7-point contention grid
at three seeds, locking records *exactly* zero conflicts and *exactly* 1.000
commit success at every point -- it never discards work, it waits -- while OCC
completes between 9.9% and 42.9% of the attempts it starts. Because the commit
target is fixed, that needs no error bar. Most of our throughput margins, by
contrast, sat inside run-to-run noise at a single seed.

**A prediction we wrote down and then had to withdraw.** When OCC led locking
at 5 agents, we predicted a contention crossover and recorded what would
falsify it: OCC should also lead at 1000 keys. It did not -- locking led there
by the largest margin on the curve. The error was in our premise: our key
picker returns a *single* hot key with probability `hot_p`, so at `hot_p=0.5`
half of all accesses hit one key no matter how many keys exist. Raising keys
100-fold diluted only the uniform half, which was never the bottleneck. At
three seeds the 5-agent point turned out to be sign-unstable rather than a real
win, and no point in the grid shows OCC ahead once measured three times.

**Two things that surprised us.**

*Correctness can hold while nothing works.* At a 30-second think step against a
20-second lease ceiling, our locking agents acquired 295 leases, renewed them
successfully **540,912 times**, and attempted **zero** commits. The
linearizability checker passes that run: `committed: 0, abandoned: 20,
pass: true`. The store is provably correct while completing no work at all --
about as clean a safety-versus-liveness split as we could have asked for, and
the concrete reason we track abandonment separately from the checker.

*Serialisation reduces variance.* Locking's throughput spread runs *inverse* to
contention: 0.1% at the most contended point, 50.7% at the least. When waiting
is total the schedule is forced and duration is near-deterministic; with slack,
convoying either happens or doesn't. OCC stays at 6-19% everywhere because it
tracks a conflict *rate*, which is statistical. We did not predict that, and we
think it may matter more to a system designer than the throughput ratio does.

Full report attached (5 pages). Method notes, including four bugs in our own
plotting tool that each produced a plausible number rather than an error, are
in `docs/methods.md` in the repo.

Happy to answer questions, and genuinely interested in how teams who went for
throughput-oriented workloads found the OCC/locking balance -- we suspect our
result inverts for short transactions.

---

## Three comparison links -- TO COMPLETE

The component requires linking 3 other Final Project postings, with
similarities, differences, and what was learned. **This cannot be written until
at least three other teams have posted.** Check the `project` folder and fill
in:

1. [team/project] -- similarity: ... / difference: ... / learned: ...
2. [team/project] -- similarity: ... / difference: ... / learned: ...
3. [team/project] -- similarity: ... / difference: ... / learned: ...

Good candidates to look for: any team that built a store with configurable
concurrency control (direct comparison), any team that measured a
latency/throughput tradeoff under contention (same axis, different workload),
and any team whose clients are fast rather than slow (our result should
invert).
