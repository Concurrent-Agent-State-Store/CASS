# Issue #9: fault injection

Four faults from our failure model, each run against a local 3-node cluster for OCC and locking, then checked with the history checker from #8 and measured with `tools/faultstats`.

## Run it

```
scripts/faults/run_all.sh                     # all 7 runs, about 2 minutes
scripts/faults/agent_crash.sh occ|locking
scripts/faults/storage_restart.sh occ|locking
scripts/faults/lost_response.sh occ|locking [PROB]
scripts/faults/rogue_renewer.sh locking
```

Each run starts 3 nodes from `config/shards.local.json` with fresh data directories, runs `cmd/workload`, injects the fault, stops the nodes with SIGTERM, dumps every WAL with `tools/waldump`, and runs the checker and faultstats. Everything goes to `results/faults/<time>/<scenario>-<strategy>/`: histories, run config, node logs, WAL dumps, `checker.txt`/`.json`, `faultstats.txt`/`.json`, and for the restart `times.txt`. `run_all.sh` also writes `summary.md` and exits 1 if any run failed.

A run passes when faultstats passes and, for OCC and locking, the checker passes. Baseline is allowed to fail the checker (lost updates), so it can be run for comparison but is not part of `run_all.sh`.

The scripts refuse to start if ports 8081 to 8083 are taken, and only ever kill processes they started. They need `go`, `curl` and `python3`, and work with the bash 3.2 that ships with macOS.

Settings (environment variables in `lib.sh`): lease TTL 2s, max lifetime 8s, 5 agents, think 300ms, workload metrics on port 9201 so a running Prometheus on 9100 is not disturbed.

## Scenarios

| Scenario | Fault | What must happen | faultstats check |
|---|---|---|---|
| agent crash | `--crash-agent-after 4s` stops agent 0, one key | Locking: the lease frees on its own. OCC: the others carry on | Locking: another agent acquires the key within TTL + retry gap. Both: others commit after the crash |
| storage restart | SIGKILL node-2 at 5s, restart it 2s later on the same data dir, 10 keys | WAL replay, epoch 2, old leases rejected, no lost or duplicated commits | Commits on node-2's keys after it is healthy again; epoch is 2 |
| lost response | every node runs `--drop-response-prob 0.1`, 3 keys | The agent retries the same `requestId` and gets the recorded answer | Some requestIds retried, all answered, and dropped replies in the node logs = `commit_unknown` events |
| rogue renewer | `--rogue-renewer` on agent 0, one key, 20s run | The node cuts the lease off at the max lifetime, then others get the key | The rogue holds about the max lifetime; nobody else gets the key before that, and someone does within max lifetime + TTL + retry gap |

The checker covers the correctness side in every run: no lost or duplicated commits, every write +1, fencing generations never go back, every agent was told the truth, and the final state matches the WAL.

## Measurements

| Measured | How |
|---|---|
| Time for a dead agent's lease to free | faultstats: from agent 0's `txn_abandoned` "agent crashed" to the next `lease_acquired` on that key by another agent |
| Node recovery time | `storage_restart.sh`: from starting node-2 again to its first `/healthz` 200 (`recovery_ms`), and from the kill to that point (`down_ms`), in `times.txt` |
| Retried requestIds | faultstats: requestIds with a `commit_unknown`, and how many got an answer later |
| Time agents spent on an unreachable node | faultstats: sum of `unavailableMs` |
| How long a rogue keeps a key | faultstats: from the rogue's acquire to its `lease_expired` (held) and to the next acquire by another agent (blocked) |

Timestamps are compared only within one history file, which is one workload process, so they all come from one clock. The restart times come from the script on the same machine.

## Code changes

- `cmd/storage --drop-response-prob p` and `node.Config.DropResponse`: after a commit endpoint answers 200, the node takes over the connection and closes it without replying. Only `put`, `commit-occ` and `commit-locked`, only 200 answers. `p` must be at least 0 and below 1, and above 0 needs `--data-dir` (no dedup table otherwise). Logged as `"dropped": true`; metrics still count the commit.
- Workload, `--crash-agent-after`: the crash now always lands inside a transaction. Before, a crash time that passed between transactions parked agent 0 silently: under locking it held no lease, and the history had no crash to measure. Now the agent starts one more transaction and stops at its first check, which under locking is right after the acquire. The first local run of this scenario found the problem.
- Workload, `--rogue-renewer`: it ignored the renew answer, so after the max lifetime it kept renewing a lease that no longer existed and the history never showed the cut-off. Now on `expired` it logs `lease_expired`, abandons (reason "rogue renewer cut off at max lifetime") and starts again.
- Workload, `--rogue-renewer` is refused unless `--strategy locking`. Under locking agent 0 now starts first, and the other agents start once it holds a lease (at most 5 s later). Started together, the rogue could lose the key for a whole run: an agent that has waited a while backs off up to 2 s between tries, so the agents that just committed keep winning. One local run had the rogue get the key only as the run ended, so nothing was cut off.
- Workload, wasted time: `txn_done` and `txn_abandoned` repeated the transaction's total `wastedMs`, which every attempt had already logged on its own `commit_conflict`, `commit_rejected` or `lease_expired`. The checker adds `wastedMs` over every event except `txn_done`, so an abandoned transaction's waste was counted twice. The rogue run showed it: held 8 s, `wastedMs` 16 s. The end events now carry no `wastedMs`, as docs/api.md section 5 already says (it is set on attempts that end without committing). This also fixes OCC transactions abandoned after a conflict.
- Workload, wasted metric: the rogue's cut-off is now counted under the `max_lifetime` reason of `cass_agent_wasted_seconds_total`, which docs/api.md section 4 lists but nothing used. An ordinary agent's expired renewal stays `renew_failed`, because the renew answer is `expired` either way and does not say which limit ended the lease.
- `tools/faultstats`: reads histories, measures the above, and with `--expect crash|rogue|lost-response|restart` checks the numbers.

## Edge cases

Each row says what covers it: a test, a scenario run, or a startup check.

| Case | Handling | Covered by |
|---|---|---|
| Crash time passes between transactions | The agent runs one more transaction and stops inside it: right after the acquire under locking, after the read under OCC | `TestCrashAlwaysLandsInsideATransaction` |
| Crash time later than the run | faultstats fails with "no crashed agent" | faultstats `TestCrash` |
| Rogue loses every acquire on a hot key | It starts first and the others start once it holds a lease. After a cut-off it waits in line like the others, so a 20 s run is only sure of one cut-off | `TestRogueRenewerHoldsTheKeyFirst`, rogue scenario run 4 times |
| Rogue cannot get the key at all | The head start ends at the rogue's first lease, after 5 s, or when the run ends, whichever is first | `TestRogueHeadStartEndsWithTheRun` |
| `--rogue-renewer` with OCC or baseline | Refused at startup: there is no lease to hold, so the run would inject nothing | `TestParseFlagsRejects`; `rogue_renewer.sh` also refuses |
| `--rogue-renewer` with `--crash-agent-after` | Refused at startup (both target agent 0) | `TestParseFlagsRejects` |
| Wasted time on abandoned transactions | Logged once, on the attempt that threw it away | `TestRogueRenewerLogsMaxLifetimeCutoff` |
| Workload and node TTL differ | The scripts pass the same TTL to both | `lib.sh` |
| Lease seen free a little after one TTL | The node frees it within the TTL; waiting agents only notice on their next poll, up to the 2 s max backoff later. The check allows TTL + retry gap | faultstats `TestCrash` (boundary at exactly TTL + gap) |
| Kill lands in the middle of a WAL append | Recovery truncates a torn last record and fails hard on corruption in the middle. A SIGKILL from the script rarely lands mid-append, so the scenario does not prove this | `internal/wal` `TestTornTrailingTruncated`, `TestMidLogCorruptionHardFails` (#4) |
| Locking leases on node-2 when it dies | The restarted node's lease manager is empty and its epoch is higher, so renew answers `expired`, commit answers `rejected`, and the next generation is higher | `TestLockingLeaseRejectedAfterRestart` (#7), checker fencing check in the restart run |
| A dropped commit reply | The write is done; the retry with the same requestId gets the recorded answer and nothing is written twice | `TestDropResponseWriteLandsAndRetryGetsAnswer` (baseline, OCC, locking) |
| The retry is dropped too | Each send draws again and `p < 1`, so one gets through; the write still happens once. faultstats counts each `commit_unknown` | `TestDropResponseRetryDroppedToo`, lost-response runs (more drops than retried requestIds) |
| Lost reply after an OCC conflict | Conflicts are not in the dedup table, so the retry is checked again. It is always a conflict again: the version only grows, so it never matches the old `expectedVersion` | `TestDropResponseOnConflictRetryConflictsAgain` |
| Reads, lease calls and error answers | Never dropped | `TestDropResponseOnlyCommits` |
| Lost response without a data dir, or `p` of 1, below 0 or NaN | Refused at startup | `TestParseFlagsRejects` in `cmd/storage` |
| WAL dumped while the node runs | Nodes are stopped with SIGTERM first | `lib.sh` |
| Node or metrics ports taken | The script stops before starting anything (exit 2) | tried by hand with 9201 held |
| Ctrl-C or kill during a run | The script stops (exit 130), kills its own nodes and workload, and writes no summary row. `run_all.sh` stops too | tried by hand with SIGTERM |
| Checker cannot read its input | Exit 2 fails the run for every strategy, baseline too | tried by hand on `finish` |

## Out of scope

Network partitions and disk loss (docs/api.md section 9). A lost reply to a lease acquire is not injected; if it happens, the orphaned lease expires after one TTL.

## Results (local run, 2026-12-12)

From `results/faults/20261212T210210Z/summary.md`, on one laptop with the settings above:

| Scenario | Strategy | Checker | faultstats | Measured |
|---|---|---|---|---|
| agent crash | OCC | PASS | PASS | others kept committing |
| agent crash | locking | PASS | PASS | lease free after 2007 ms (TTL 2s) |
| storage restart | OCC | PASS | PASS | recovery 118 ms, down 2180 ms, epoch 2, unavailableMs 12197 |
| storage restart | locking | PASS | PASS | recovery 125 ms, down 2197 ms, epoch 2, unavailableMs 13292; 1 commit with a pre-crash lease rejected |
| lost response | OCC | PASS | PASS | p=0.1: 15 replies dropped, 14 requestIds retried, all answered |
| lost response | locking | PASS | PASS | p=0.1: 13 replies dropped, 11 requestIds retried, all answered |
| rogue renewer | locking | PASS | PASS | held 8015 ms, key blocked 8002 ms (max lifetime 8s), wastedMs 8014 |

Notes:

- Crash under locking: agent 0 crashed right after an acquire, so its lease ran its whole TTL. 2007 ms is the TTL plus the time until the next waiting agent polled.
- Restart: `down_ms` includes the 2 s the script waits before restarting. Recovery (WAL replay to first healthy answer) is about 120 ms with a few hundred records. `unavailableMs` is summed over 5 agents, so about 2.5 s each.
- Restart, locking: one commit was in flight when node-2 died. Its agent logged `commit_unknown` 7 times while the node was down and got its answer after the restart. Whether a commit with a pre-crash lease reaches the restarted node depends on timing: this run had 1, rejected as expected, and some runs have none. `cmd/storage/locking_restart_test.go` (#7) checks that case every time.
- Lost response: more replies dropped than requestIds retried means some retries were dropped too, and the count of dropped replies equals the count of `commit_unknown` events in both runs.
- Rogue: the key is blocked slightly less than the rogue's held time because the node ends the lease at exactly 8 s, and the rogue only notices on its next renewal. Its `wastedMs` equals the time it held the key; before the wasted-time fix it was double.
- The rogue scenario was also run 3 more times on its own after the head-start fix: all passed, with 1 or 2 cut-offs each.
