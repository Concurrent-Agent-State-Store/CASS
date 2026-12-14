# E1 data provenance

## Scale: REDUCED, not full scale

Every run under `results/experiments/e1/` was collected with `COMMITS_OVERRIDE=50`.
`max_commits` is therefore **50**, against `scripts/experiments/e1.json` configs that
specify **200**. Duration (60 s) and drain are real.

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

Why this is believed not to bias the throughput comparison: all 30 runs terminated on
`max_commits`, not on `--duration`. Each recorded 69 committed writes regardless of
whether drain was 60 s or 3000 s, so drain length did not bind any of them. It would
matter only for runs cut off by the duration cap; there are none here. This limitation
belongs in the report rather than being left implicit.

## Coverage

30 of 54 e1.json configs reached a terminal DONE. All are `baseline` or `occ`:
think0ms, think100ms, think1000ms, think5000ms and think30000ms, three seeds each,
plus `think0ms-occ`. **No `locking` config has been collected yet**, so the expected
`e1-think30000ms-locking-*` result (lease max lifetime 20 s below a 30 s think, giving
100% abandoned) is as yet unverified at this scale.

`e1-think30000ms-occ-s1` has no DONE marker and is not committed; it was in flight when
collection stopped and a resume re-runs it.

## Why collection stopped

At 15:51:52 every `storage` and `workload` process of the in-flight run was terminated
with `Killed: 9` (SIGKILL) from outside the harness, and the sweep exited 144. This was
not a stall (the 8-minute silence watchdog never fired), not the per-config cap, not the
sweep budget and not disk (6 GB free, 12 MB used). The kill coincided with concurrent
work in this same checkout.

## Checker results

18 `checker FAIL`, all on `baseline`, which is expected: baseline admits lost updates by
design and is the control case. Zero failures on `occ`. No `locking` runs yet.

## Recorded commits exceed max_commits, uniformly

Every one of the 30 runs records 69 committed writes against `max_commits=50`. That is not
an inconsistency. `--max-commits` stops *new* transactions once the target is reached; the
transactions already in flight still finish and commit during drain, and with 20 agents that
adds up to 20 more. So the configured figure is a trigger point, not a ceiling on the
recorded count, and anyone comparing "50 commits" against the data will find 69.

That it is exactly 69 for all 30 runs, across drains from 60 s to 3000 s, is also the
evidence cited above that drain never bound these runs: had any run been cut short by drain,
its in-flight tail would have been truncated and its count would differ.
