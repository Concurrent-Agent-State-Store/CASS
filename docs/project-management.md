# CASS: project management

Concurrent Agent State Store. CS6650, final project. Twelve days of work, from
2026-12-02 to 2026-12-13, across 119 commits by three contributors. Commit
counts here and in section 3 exclude merge commits and cover every branch, as
of 2026-12-13.

## 1. What we set out to build, and what we ended up with

The starting question was narrow and did not change: when several AI agents
read, think, and write the same shared state, how do optimistic and pessimistic
concurrency control compare -- not in throughput alone, but in *wasted
reasoning time*? An agent's transaction holds a long model-inference step
between its read and its write, so a conflict does not cost a retry, it
destroys inference that has already been paid for. That framing survived
intact; it is still the first paragraph of the README and the thing the
experiments measure.

What changed was scope, in both directions.

**What grew.** The original plan had one correctness check at the end. It
became `tools/checker`, a history-based linearizability checker that runs after
every single experiment run, because once the
first lost update appeared in baseline it was obvious that a strategy's
*correctness* and its *performance* had to be measured in the same run or the
comparison meant nothing. It is not a separate experiment, it is a gate every
run passes through, and every collected run carries a `checker.json`. The
fault-injection work likewise grew from an afterthought into seven scenarios
with their own harness under `scripts/faults/`, reported in
`results/faults/`, which is a test harness rather than one of the measured
experiments.

**What shrank.** Runs use 50 commits rather than the planned 200. At a 30-second
think step a 200-commit run cannot finish inside any workable budget, and the
effects we are measuring are 2.7x to 17.2x while seed-to-seed spread runs from
0.1% to 26.6% in E1, and reaches 50.7% for locking at hot_p=0 in E2, so the
reduction costs no conclusion even at the widest spread measured. It is
recorded in the report rather than hidden, and the configs now declare 50 so
they reproduce the data.

**What we got that we did not plan.** The sharpest result in the project was
not predicted by anyone. At a 30-second think step, all three strategies fail,
each in a different way: baseline commits everything and is wrong, locking is
correct and commits nothing, OCC is correct and burns between 4.2 and 4.9 hours of
inference per run. Locking's collapse is not a property of pessimistic locking
but of lease lifetime -- `MAX_LIFE` is four times the TTL, so 20 seconds,
shorter than the reasoning step it has to span. A store that is perfectly safe
and commits nothing has satisfied its safety property and failed its purpose.
That is now section 3.1 of the experiments report, and it reframes the headline
from "locking wins" to "locking wins while a lease can outlive the critical
section."

## 2. How the work was divided

Work was split by GitHub issue, one branch per issue, each merged to `main`
through a pull request. Issues were sized so that two people rarely needed the
same file at the same time, which is why the branch list reads as a clean
partition: `1-contract-mock-server`, `2-storage-occ`, `3-sharding`,
`4-wal-dedup`, `5-workload`, `6-lease-module`, `7-locking-node`,
`7-locking-demo`, `7-restart-test`, `8-history-checker`, `9-fault-injection`,
`10-llm-agent`, `11-dashboards`, `12-experiments`, `1-mock-ttl-overflow`, plus
an EC2 deployment branch.

The dependency order drove the schedule. The mock server and the HTTP contract
(#1) had to exist before anything could be written against it. The storage node
with OCC (#2) came next, then sharding (#3) and WAL deduplication (#4) to make
it a real store. The workload generator (#5) was the gate for every experiment,
so it blocked the most work and was built early. The lease module (#6) was a
prerequisite for the locking strategy (#7), which was the prerequisite for
having three strategies to compare at all. The checker (#8) and fault injection
(#9) could proceed in parallel once a run produced a history. The experiments
(#12) could only start once all three strategies ran on the real storage node.

## 3. Who did what

Taken from the commit history rather than from recollection.

| contributor | commits | principal areas |
|---|---|---|
| Vaibhav Desai | 100 | storage node and OCC (#2), sharding (#3), WAL dedup (#4), workload generator (#5), the experiment harness and the sweeps that produced the reported results (#12), EC2 deployment, plots, experiments report |
| AmulyaP07-15 | 17 | lease manager (#6), locking strategy and serving it from the storage node (#7), history checker (#8), fault-injection scenarios and `faultstats` (#9), the experiment runner, experiment files and local target (`tools/sweep`, `config/experiments`, `scripts/experiments/run.sh` and `target_local.sh`, PR #34, part of #12, not the path used for the reported results), running the lost-update demo and the local cluster under locking (PR #33), mock server strict-parsing and `ttlMs` overflow fixes (#1) |
| BoruChen | 2 | real-LLM agent client and think-time measurement (#10), Prometheus and Grafana with a preloaded dashboard (#11) |

By files touched the division is nearly as clear: `tools/checker`,
`internal/lease` and `results/faults` are predominantly Amulya's, at 2,534 of
2,534 lines, 377 of 395, and the whole fault harness; `agents/llm`,
`results/llm` and `deploy/grafana` are Boru's; `results/experiments`,
`scripts/experiments`, `deploy/ec2` and `internal/workload` are Vaibhav's.
`internal/node` is the one genuinely shared package, at 832 lines by Vaibhav
against 733 by Amulya, which is what you would expect of the file where the
storage node meets the locking strategy served from it. The two-commit count
for Boru understates the contribution: the LLM think-time trace is the one
input in the entire project drawn from measured agent behaviour rather than
chosen by us, and it
appears in every think sweep as the `llm` point.

## 4. Problems we hit

One theme runs through almost all of them, and it is worth stating before the
list: **the failures were not crashes, they were components reporting success
while being wrong.** Nothing in the project cross-checked a claim against the
evidence behind it, so each piece reported its own status and nothing verified
that status independently. Every item below was found late, by hand, and had
already reached something we were going to submit.

**A third of the central experiment was never run, and the progress count hid
it.** E1, the think sweep, is 54 configs. For days the sweep reported 30/54,
which reads as scattered gaps. Grouped by strategy it was baseline 18/18, OCC
12/18, locking **0/18** -- the entire locking arm of the project's central
experiment was uncollected, while the report's figure caption described
locking's curve and `aggregates.csv` contained no locking rows at all. Locking
had never been broken; it had never been launched. Filling the gap took fourteen
minutes, because runs end on the commit count rather than the duration cap. The
cost was not machine time, it was a week of reasoning from a figure that had no
data behind it.

**A retry that could not succeed.** The sweep retried a flaky run with ten
times the transaction timeout. Because drain is coupled to the timeout by
invariant, that multiplied the drain too, so the retry needed about 197 minutes
and was given 42 -- derived from the *unmultiplied* config. It was killed at the
cap every time, wrote no completion marker, and because the sweep resumes on a
missing marker, every later resume picked it up and burned another 42 minutes.
Unbounded and self-repeating. The generosity was the bug. It now runs the
configuration as declared, bounded by its own duration, and a second failure
writes a terminal marker recording why.

**Configs that did not reproduce their own data.** Every config declared 200
commits while all 121 collected runs used 50, passed as an environment
variable. Re-running the committed configs would have produced four times the
commits behind every figure in the report. The per-run metadata recorded the
real value, so provenance survived, but the config file contradicted it.

**A report that contradicted itself.** The limitations section stated "E2, the
contention sweep, has not started" -- twice, in two near-duplicate bullets --
while section 7 of the same document reported E2's three-seed results in
detail. A grader reading the limitations would have concluded a third of the
work was never done. This came from editing incrementally as data arrived and
never reconciling the section that describes what is missing.

**Two harnesses for one issue.** Issue #12 was worked in parallel by two people
and produced two complete experiment harnesses with incompatible config
schemas -- one declarative, one fully expanded. They describe the *same* grids,
so no result is in question, but the repository now contains two answers to
"how do I run the experiments." The fix was to name one as the harness of
record in the submission checklist rather than to delete a teammate's work.

**Operational self-inflicted wounds.** A background watcher polled an EC2 host
for 1 hour 48 minutes after its work had finished, because the `pgrep` it used
to test for a running sweep matched its own SSH command line. Two history files
exceeded GitHub's 100MB limit and had to be compressed before the branch could
be pushed. A shell script was edited while bash was mid-execution, which
corrupted its parse. None of these cost a result; together they cost hours.

**What we built in response.** `scripts/validate_results.py` cross-checks the
declared configs against the collected runs per strategy, every run's recorded
parameters against the config that claims to describe it, the aggregates
against the runs behind them, and the figures against the aggregates. It prints
evidence rather than verdicts, cross-foots its own totals so a
misclassification cannot silently drop rows, and treats "found nothing" as an
error rather than a zero. It is tested by `scripts/validate_results_test.py`,
which injects each of the real defects above into a scratch tree and asserts
the validator rejects it -- including a clean control case that must *not* fire,
because a checker that always complains gets ignored within a day. On its first
run the validator itself produced 48 false findings from a wrong unit
assumption, which is exactly why it prints both values rather than a verdict.

## 5. What we would do differently

**Count coverage by cell, not by total.** "30/54" concealed a missing strategy
for days. A per-strategy breakdown would have surfaced it on day one, and it is
four lines of code.

**Make the artifact check part of producing the artifact.** Every false claim we
shipped internally was a figure, caption or summary that no longer matched its
data. The validator exists now, but it should have been written with the first
plot, not after the last one.

**Size the first run from measurement, not intuition.** We treated E1 as hours
of work and deferred it repeatedly. Runs end on the commit count, so most cells
take seconds. The estimate was wrong by two orders of magnitude and it changed
what we chose to do.

**Split issues by file, not only by feature.** Issue #12 produced two harnesses
because two people could own the same deliverable without touching the same
files until the end.

**Keep scratch out of the results tree.** Test runs were written into
`results/experiments/`, the graded artifact directory, which then had to be
distinguished from real data by hand.
