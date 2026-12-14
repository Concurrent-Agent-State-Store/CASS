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
write. `baseline` has no concurrency control. `occ` is optimistic: it reads a
version, thinks, then refuses the commit if the version moved. `locking` takes
a lease on the key before it thinks, and renews that lease while it thinks.

### All results

20 agents, 50 keys, `hot_p=0.5`, target of 50 commits per run. "Wasted" is
reasoning time spent on attempts that never committed, divided by the commits
that did land. "Checker" is our linearizability checker.

| think step | strategy | wasted s/commit | throughput /s | checker | seeds |
|---|---|---|---|---|---|
| 0 | `baseline` | 0.00 | 267.9 | FAIL | 3 |
| 0 | `occ` | 0.00 | 99.7 | PASS | 3 |
| 0 | `locking` | 0.00 | 186.3 | PASS | 3 |
| 100 ms | `baseline` | 0.00 | 174.1 | FAIL | 3 |
| 100 ms | `occ` | 0.24 | 10.12 | PASS | 3 |
| 100 ms | `locking` | 0.00 | 14.88 | PASS | 3 |
| LLM trace | `baseline` | 0.00 | 104.2 | FAIL | 3 |
| LLM trace | `occ` | 0.51 | 6.36 | PASS | 3 |
| LLM trace | `locking` | 0.00 | 8.11 | PASS | 3 |
| 1 s | `baseline` | 0.00 | 20.52 | FAIL | 3 |
| 1 s | `occ` | 4.98 | 1.40 | PASS | 3 |
| 1 s | `locking` | 0.00 | 1.63 | PASS | 3 |
| 5 s | `baseline` | 0.00 | 4.18 | FAIL | 3 |
| 5 s | `occ` | 38.02 | 0.287 | PASS | 3 |
| 5 s | `locking` | 0.00 | 0.328 | PASS | 3 |
| 30 s | `baseline` | 0.00 | 0.699 | FAIL | 3 |
| 30 s | `occ` | 251.67 | not aggregated | PASS | 3 |
| 30 s | `locking` | no commits at all | 0 | PASS | 1 |

The LLM trace row replays measured agent latencies instead of sleeping for a
fixed time. Its mean is 179 ms, so it belongs between the 100 ms and 1 s rows.
The two 30 s rows hit our 900 s run cap rather than the commit target, so the
pipeline did not produce a throughput figure for them.

Two more experiments sit behind this table. We swept contention at 7 points,
with agents from 5 to 50 and keys from 10 to 1000, at three seeds each. We also
ran 7 fault scenarios: agent crash, lost response, rogue renewer, and storage
restart, against both OCC and locking. All 7 pass. The checker ran on all 139
runs, not only at the end.

### What the table says

**1. The cost of a retry is the whole story.** People usually defend optimism
like this: conflicts are rare, so skipping lock overhead wins. That does not
hold here. When OCC refuses a commit, the agent has to think again from
scratch. The retry does not cost a few microseconds. It costs the whole
reasoning step. So OCC pays for contention in think time, and locking pays in
lease wait. Read down the wasted column: 0.00, 0.24, 4.98, 38.02, 251.67. That
curve is not a fact about the protocol. It is a fact about how expensive one
retry is, and that is a property of the work you are protecting.

**2. Locking wins on throughput too, not just on waste.** We expected locking
to waste less and pay for it in speed. It did not. Locking is faster than OCC at
every think step we measured: 1.87x at 0, 1.47x at 100 ms, 1.28x on the trace,
1.17x at 1 s, 1.14x at 5 s. There is no tradeoff to report. Below the lease
ceiling, locking is better on both axes at once.

**3. Real agent latency costs more than its average suggests.** The trace row
wastes 0.51 s per commit. The fixed 100 ms row wastes 0.24 s. The trace mean is
179 ms, so slightly under twice the think time produced slightly over twice the
waste. The trace spreads out to 303 ms. OCC is hurt by that tail, not by the
average. If you model agent latency as a constant you will underestimate what
OCC costs you.

**4. At 30 seconds all three strategies fail, each in a different way.** Our
lease ceiling is 20 seconds, which is four times `LEASE_TTL_MS`. A 30-second
think step does not fit inside it. Each strategy then breaks differently:

- `baseline` commits 69 times and wastes nothing, and the checker fails it.
  Fast, cheap, wrong.
- `occ` commits 66 and the checker passes, but it burns 251.67 s of reasoning
  per commit. That is 4.2 to 4.9 hours of inference per run. Correct, and
  ruinous.
- `locking` commits **zero** and the checker passes. The agents took 295
  leases. They renewed them 540,912 times, successfully. They attempted no
  commits at all, because every lease expired before the thinking finished.

So the ranking inverts. Locking is the best strategy at every think step up to
5 s, and the only one that does no work whatsoever at 30 s. This crossover is
not caused by contention. It is caused by the think step growing past the lease
lifetime.

**5. A store can pass its correctness check and still be useless.** That
locking run reports `committed: 0, abandoned: 20, pass: true`. Nothing was
written, so nothing could be written wrongly. This is why we track abandonment
as its own number. A passing checker does not mean the system works. It only
means the system did not corrupt the work it did.

**6. Our most reliable number is not throughput.** On the contention grid,
locking had exactly zero conflicts and exactly 1.000 commit success at all 7
points. It never discards work. It waits instead. OCC finished between 9.9% and
42.9% of the attempts it started. Those figures need no error bar, because the
commit target is fixed. Our throughput margins are much weaker. Most of them
were smaller than the run-to-run noise at a single seed.

**7. We made a prediction and had to withdraw it.** OCC led locking at 5
agents. We thought this was a contention crossover. We wrote down in advance
what would prove us wrong: OCC should lead at 1000 keys too. It did not.
Locking led there by the biggest margin on the curve. Our premise was the
problem. Our key picker returns one hot key with probability `hot_p`. At
`hot_p=0.5`, half of all accesses hit that single key, and the key count cannot
change that. Going from 10 keys to 1000 only spread out the other half, and
that half was never the bottleneck. We then ran all three seeds. The 5-agent
point turned out to be sign-unstable, not a real win.

**8. Serialising requests makes runs more predictable.** Locking's throughput
spread is 0.1% at the most contended point and 50.7% at the least. That is
backwards from what you might expect. When every agent has to wait, the order
is forced, so every run takes about the same time. When there is slack,
convoying sometimes happens and sometimes does not. OCC stays between 6% and
19% everywhere, because it depends on a conflict rate, and rates are noisy.

### Conclusion

For agent workloads, choose your concurrency control by the cost of a retry,
not by the expected conflict rate.

The textbook rule says use OCC when conflicts are rare. That rule quietly
assumes a retry is cheap. For an LLM agent it is not, because a retry throws
away the inference. By a 5-second think step, OCC wastes 38 seconds of
reasoning for every write it lands, while locking wastes none and runs 1.14x
faster. We found no point in our data where OCC beat locking once we measured
three seeds.

But locking only works while an agent can finish thinking inside one lease
lifetime. Cross that line and it stops dead, correctly and silently. So the
design rule has two parts. Use leases, and size the lease for your slowest
expected inference, not your median one. If you cannot bound your think time at
all, neither strategy is safe: OCC will burn hours of inference per commit, and
locking will starve itself against its own ceiling while reporting that
everything is fine.

The result we would most like another team to check is the variance finding in
point 8. We did not predict it, and we suspect predictable run times matter
more to a system designer than a 1.14x throughput ratio does.

The full report is attached (5 pages). Method notes are in `docs/methods.md` in
the repo. They include four bugs in our own plotting tool. Each one printed a
believable number instead of an error.

Happy to answer questions. We would also like to hear from teams who ran
throughput-oriented workloads. How did OCC and locking compare for you? We
expect our result to flip when transactions are short, because a retry is cheap
again and the textbook rule applies.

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
