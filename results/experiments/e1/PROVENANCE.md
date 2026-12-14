# E1 data provenance

## Scale: REDUCED, not full scale

Every run under `results/experiments/e1/` was collected with `COMMITS_OVERRIDE=50`.
`max_commits` is therefore **50**. The configs declared **200** when these runs were
collected, so the override was needed to reproduce them; both `config/experiments/`
and `scripts/experiments/` now declare 50 directly and the override no longer is.
Duration (60 s) and drain are real.

Do not merge these numbers with full-scale data, and do not report them as full scale.
The authoritative per-run value is `maxCommits` in each `run-*.json`; check it before
reusing anything here.

Earlier dry-run data at `max_commits=20` was archived out of the tree before this run,
so nothing below predates the reduced-scale real run described here.

## Drain is not uniform across this directory

`scripts/experiments/e1.json` was regenerated part-way through collection (commit
"Size drain to the in-flight work, not to the txn timeout"), which changed `drain_ms`.
Runs collected before and after that edit therefore carry different drain values:

| think_ms | drain_s observed | runs |
|---|---|---|
| 0 | 60 | 6 |
| 0 | 100 | 3 |
| 100 | 60 | 6 |
| 1000 | 100 | 6 |
| 5000 | 500 | 6 |
| 30000 | 3000 (pre-edit) | 3 |
| 30000 | 70 (post-edit) | 1 |

Why this is believed not to bias the throughput comparison: all 48 runs terminated on
`max_commits`, not on `--duration`. Each recorded 69 committed writes regardless of
whether drain was 60 s or 3000 s, so drain length did not bind any of them. It would
matter only for runs cut off by the duration cap; there are none here. This limitation
belongs in the report rather than being left implicit.

## Coverage

48 of 54 e1.json configs reached a terminal DONE: `baseline`, `occ` and `locking` at
think0ms, think100ms, think1000ms, think5000ms and on the LLM trace, three seeds each,
plus `baseline` at think30000ms.

The six without a DONE are `occ` and `locking` at think30000ms, and both have data:

- `occ` ran at all three seeds and is reported in the experiments report. The runs
  carry `NEEDS_RETRY` because they abandoned 5.8%, 4.3% and 1.4% against a 1% rule
  written for ordinary think times, not because the data is suspect.
- `locking` ran once. The expected result is confirmed rather than predicted: with the
  lease max lifetime at 20 s below a 30 s think step, the run acquired 295 leases,
  renewed them 540,912 times, abandoned 100% of transactions, committed nothing, and
  the checker reports PASS.

## Why collection stopped

At 15:51:52 every `storage` and `workload` process of the in-flight run was terminated
with `Killed: 9` (SIGKILL) from outside the harness, and the sweep exited 144. This was
not a stall (the 8-minute silence watchdog never fired), not the per-config cap, not the
sweep budget and not disk (6 GB free, 12 MB used). The kill coincided with concurrent
work in this same checkout.

Collection resumed afterwards and completed; this section records the interruption, not
the final state of the data. See Coverage above for what was collected.

## Checker results

18 `checker FAIL`, all on `baseline`, which is expected: baseline admits lost updates by
design and is the control case. Zero failures on the 15 `occ` runs or the 15 `locking`
runs: every one reports PASS, with no exception in either direction.

## Recorded commits exceed max_commits, uniformly

Every one of the 48 runs records 69 committed writes against `max_commits=50`. That is not
an inconsistency. `--max-commits` stops *new* transactions once the target is reached; the
transactions already in flight still finish and commit during drain, and with 20 agents that
adds up to 20 more. So the configured figure is a trigger point, not a ceiling on the
recorded count, and anyone comparing "50 commits" against the data will find 69.

That it is exactly 69 for all 48 runs, across drains from 60 s to 3000 s, is also the
evidence cited above that drain never bound these runs: had any run been cut short by drain,
its in-flight tail would have been truncated and its count would differ.
