# Issue #12: EC2 deployment, experiment sweeps E1 to E4, and plots

Status (2026-12-12): part R is built: steps A1 to A7 and `run.sh`, tested locally. P (plots) and E (EC2) are not started. Plan written after #2 to #11 merged.

## What #12 asks for

- 3 storage nodes and 1 to 2 workload machines on Learner Lab EC2, scripts in `deploy/ec2/`.
- Sweeps in `scripts/experiments/`: E1 think time, E2 contention (one factor at a time), E3 checker on every run, E4 the #9 faults.
- Each run stops at 200 commits or 15 minutes, starts from empty data dirs, repeats 3 times with recorded seeds.
- Resumable: a Learner Lab session ends after about 4 hours, so a sweep skips runs already done.
- `tools/plots` reads history files only and plots, per strategy: throughput, p99 request latency, conflict and retry rate, wasted time, wait time, task completion time, fairness, lost updates (baseline), and recovery times and `unavailableMs` (E4).
- Acceptance: a local smoke run (workload, checker, plot) first; one command reruns any experiment from a config file; E1 and E2 plots in `results/`; checker passes for OCC and locking on every run; a findings note per experiment.

## What already exists

| Need | Already there |
|---|---|
| Workload with every knob | `cmd/workload`: `--agents --keys --hot-key-p --think --think-file --max-commits --duration --drain --seed --run --out-dir`; writes `run-*.json` with flags, seed, commit, hostname |
| Real think times | `results/llm/occ/think-times.json`: 101 measured LLM think times (about 120 to 300 ms), the format `--think-file` reads |
| Correctness | `tools/checker` and `tools/waldump` |
| E4 | `scripts/faults/` and `tools/faultstats` (local cluster only) |
| EC2 shard map | `config/shards.ec2.json` uses hostnames `cass-node-N.internal:8080`, so every machine needs those names in `/etc/hosts` |
| Server-side latency | `cass_request_duration_seconds` histogram on every node's `/metrics` |

Nothing for #12 exists yet: no branch, no `deploy/ec2/`, no `scripts/experiments/`, no `tools/plots`. Nothing in the frozen code needs to change.

## Design

Three layers, so the same runner works locally and on EC2:

1. **Targets.** A small script per place a cluster runs, each with three commands: `reset` (stop the nodes, empty the data dirs, start them, wait for `/healthz`), `dump-wals DIR`, and `metrics DIR` (save each node's `/metrics`). One for the local cluster (`scripts/experiments/target_local.sh`), one for EC2 (`deploy/ec2/target_ec2.sh`, the same commands over ssh).
2. **Runner** (`tools/sweep`, Go). Reads an experiment file, expands it into runs (config x strategy x repeat), and for each run that is not done yet: target `reset`, run `cmd/workload`, target `dump-wals` and `metrics`, run the checker, write `meta.json`, then write `DONE` last. A folder without `DONE` is a run that was cut off: it is deleted and run again. `--dry-run` prints the run list and a time estimate.
3. **Plots** (`tools/plots`, Go). Per run: compute the metrics from the history into `metrics.json`. Per experiment: mean, min and max over repeats into a CSV and a markdown table, then the charts.

`scripts/experiments/run.sh <experiment file> [--only <config id>]` is the "one command" from the acceptance criteria. It wraps the runner and the plots.

### Experiment file

```json
{
  "name": "e1-think",
  "repeats": 3,
  "strategies": ["baseline", "occ", "locking"],
  "base": {"agents": 20, "keys": 10, "hotKeyP": 0.5, "maxCommits": 200, "duration": "15m"},
  "vary": [
    {"id": "think-0", "think": "0s"},
    {"id": "think-100ms", "think": "100ms"},
    {"id": "think-1s", "think": "1s"},
    {"id": "think-5s", "think": "5s"},
    {"id": "think-30s", "think": "30s"},
    {"id": "think-llm", "thinkFile": "results/llm/occ/think-times.json"}
  ]
}
```

E2 is the same shape with think fixed at 1 s and 6 entries: agents 5 and 50, keys 1 and 1000, hot-key probability 0 and 0.9. The default point (20 agents, 10 keys, 0.5) is E1's `think-1s`, so E2 reuses those runs instead of repeating them.

### One run on disk

`results/<experiment>/<config id>/<strategy>/r<repeat>/`: history and run config from the workload, WAL dumps, `checker.txt` and `checker.json`, `metrics-node-N.txt` (each node's `/metrics` at the end), `cpu.txt` (workload machine CPU every 5 s), `meta.json` (instance type, git commit, start and end time, target), and `DONE`.

Seed for repeat k is k, the same for all three strategies, so they see the same think-time and key sequences.

### Metric definitions (from the history)

| Metric | Definition |
|---|---|
| Measured window | From 10% of the run's length after the first event (warm-up dropped) to the last `txn_done` |
| Throughput | `txn_done` events in the window per second (logical transactions, not requests) |
| Conflict and retry rate | (`commit_conflict` + `commit_rejected` + `lease_expired`) per `txn_done` |
| Wasted time | Sum of `wastedMs` the way the checker sums it, per committed transaction |
| Wait time | Sum of `waitMs` on `txn_done` and `txn_abandoned` |
| Task completion time | `txn_done` time minus the transaction's first event; p50 and p99 |
| Fairness | The longest `waitMs` of any one transaction, and the spread of commits per agent |
| Lost updates (baseline) | Commits minus the final counter value, per key, from `final_state` |
| Request latency | p99 from the nodes' `cass_request_duration_seconds` buckets (see critique point 1) |
| E4 | From `faultstats.json` and `times.txt` |

### EC2

AWS CLI scripts, not Terraform: EC2 does not hit the S3 problem we had with Terraform, but plain scripts are fewer moving parts and need no state file across lab sessions.

- `up.sh`: key pair, a security group (ssh from the team's IPs; 8080, which serves the API and each node's `/metrics`, and 9100, the workload's metrics, from inside the group and the team's IPs; Grafana 3000 from the team's IPs), 4 instances of one type (3 nodes, 1 workload), tagged `cass`. Writes the IPs to `deploy/ec2/hosts.env` (git-ignored).
- `provision.sh`: cross-compile linux/amd64 binaries, copy them with the configs, write `/etc/hosts` entries for `cass-node-N.internal`, put the workload machine's ssh key on it so it can reach the nodes, start the nodes.
- `target_ec2.sh`: the target commands over ssh.
- `collect.sh`: copy `results/` from the workload machine to the laptop. Run after every sweep and before `down.sh`.
- `down.sh`: terminate the instances, delete the group and key pair, then list anything still tagged `cass`.

The runner runs **on the workload machine** inside `tmux`, not on the laptop, so a sleeping laptop or a dropped connection does not stop a sweep.

### Budget (estimates)

| Experiment | Runs | Estimated wall time |
|---|---|---|
| E1 (6 think settings x 3 strategies x 3 repeats) | 54 | about 3 h; the 30 s runs are about 2 h of it |
| E2 (6 new configs x 3 x 3) | 54 | about 1.8 h; 1-key locking and OCC take about 200 s each |
| E4 (7 fault runs x 3 repeats) | 21 | about 7 min locally |
| Deploy, smoke run, collect, teardown | | about 1 h |

About 6 hours on EC2 in total, so at least two lab sessions. 4 instances for about 7 hours is about 28 instance-hours, roughly $1 to $2 on t3.medium. These are estimates; the runner's `--dry-run` and the EC2 smoke run will replace them with measured run times before the big sweeps start.

## Steps (first draft)

1. Experiment file format and expander, with tests.
2. Local target script.
3. Runner: one run end to end locally, then the resumable skip.
4. Per-run metrics in `tools/plots`, tested on hand-written histories.
5. Aggregate over repeats into CSV and a markdown table.
6. Charts. Integration checkpoint: local smoke run, workload then checker then a plot.
7. EC2 `up.sh` and `down.sh`.
8. EC2 `provision.sh` and `target_ec2.sh`.
9. EC2 smoke run.
10. E1, E2, E4 sweeps.
11. Plots, results table and findings notes committed.

## Critique of the first draft

1. **p99 latency from the history is meaningless on EC2.** History timestamps are whole milliseconds, and a request inside one availability zone takes well under 1 ms, so every request would read 0 or 1 ms. Fix: take request latency from the nodes' own histogram, which the runner saves at the end of each run. Each run restarts the nodes, so the counters cover exactly that run. The issue says plots read history files only; this is one deliberate exception, and the doc and the plot will say so. Task completion time, which is seconds, still comes from the history.
2. **Learner Lab stops the instances when a session ends.** A sweep running at that moment dies mid-run, and the public IPs change after Start Lab (private IPs stay). The `DONE` marker covers the half-finished run. `up.sh` must also work as "start the stopped instances and print the new public IPs", and `/etc/hosts` uses private IPs so it stays valid. Each long sweep should start only if the lab timer shows more time left than the dry-run estimate for that sweep.
3. **Burstable instances can throttle mid-sweep.** A t3 instance that runs out of CPU credits slows down partway through, which would show up as a strategy difference. Fix: launch t3 with unlimited credits (or a non-burstable type if the lab allows one), record CPU steal in `cpu.txt`, and check which instance types the lab allows before writing `up.sh`.
4. **"200 commits or 15 minutes" plus drain.** After the stop, in-flight transactions keep running until `--drain`. The workload's default drain is `--txn-timeout` (10 minutes), which would add up to 10 minutes to every 30 s run. Fix: the runner sets `--drain` to three times the think time, with a 30 s minimum, and the metrics window ends at the last `txn_done`, so drain time does not dilute throughput.
5. **Steps 7 to 9 are too big to be "smallest buildable".** `up.sh` mixes the key pair, the security group and the instances, and "provision" mixes building, copying, hosts files and starting the nodes. Split them so each step ends in something you can check by hand (see revised steps).
6. **The E2 default point is counted twice.** Reusing E1's `think-1s` saves 9 runs, but only if E1 and E2 run on the same instances and code. The runner records the git commit and instance type in `meta.json`, and plots refuse to combine runs whose commit or instance type differ.
7. **E4 on EC2 is not built.** The #9 scripts start their own local nodes. Porting them to ssh-driven nodes means rewriting most of `lib.sh`. The issue's E4 bullet only says "scenarios from #9", and recovery is a property of the code, not the hardware. Proposal: run E4 locally with 3 repeats (already scripted), and on EC2 only the storage restart, through the EC2 target. This is a team decision.
8. **Workload CPU check.** The issue asks that the workload machine stay under about 70% CPU at 0 s think time. The plan records CPU but nothing acts on it. Fix: plots mark any run above 70% in the table, and the EC2 smoke run includes the 0 s, 50-agent case so we see it before the sweeps.
9. **Plotting library.** matplotlib is not installed here, and `tools/plots` in Go has no chart library. Options: (a) Go writes simple SVG line charts by hand, with no new dependencies, rendered by GitHub, but about 150 lines of chart code to own; (b) Go writes CSV and a short Python script draws it with matplotlib, which everyone would need to install; (c) Go uses `gonum/plot`, a new module dependency. Recommendation: (a), since every other tool here is Go with no new dependencies.
10. **Three people, one issue.** #12 is assigned to all three of us and nobody has started. Without a split, two people could build the same runner. The design splits cleanly at the layer boundaries: EC2 scripts, runner and local target, plots. This needs agreeing before code. A natural split is in the revised steps.
11. **Overlap with `scripts/faults/lib.sh`.** The local target repeats some of it (start nodes, wait for health, dump WALs). Reusing `lib.sh` directly is risky because it changes directory, sets traps and is built around one scenario. Accept a small amount of repetition and keep the target script short.
12. **Seeds.** "Seed = repeat index" gives every strategy the same think-time and key sequence, which is fair. Repeats with different seeds are what show the spread.

## Steps (revised after the critique)

Each step ends in something that runs or a test that passes. Letters mark the proposed split: **R** runner and local target, **P** plots, **E** EC2.

Phase A, local, ends at the integration checkpoint:

| # | Step | Done when |
|---|---|---|
| A1 (R) | Experiment file type and expander in `tools/sweep`: parse JSON, check fields, expand to run IDs | Unit tests: E1 and E2 files expand to 54 runs each, a bad field is an error |
| A2 (R) | `config/experiments/e1.json`, `e2.json`, `smoke.json` (2 configs, 1 repeat, `--max-commits 20`) | `tools/sweep --dry-run` lists the runs |
| A3 (R) | `target_local.sh reset` | Running it twice gives a healthy cluster with empty data dirs and epoch 1 |
| A4 (R) | `target_local.sh dump-wals` and `metrics` | Files appear for all 3 nodes |
| A5 (R) | Runner does one run: reset, workload with the right flags and drain, dump, metrics, checker, `meta.json`, `DONE` | `smoke.json` produces 6 complete run folders locally |
| A6 (R) | Resume: skip folders with `DONE`, delete and redo folders without | Kill the runner mid-run, start it again, it finishes only the missing runs |
| A7 (R) | `cpu.txt` sampling during the run | File has one line every 5 s |
| A8 (P) | `tools/plots` per-run metrics into `metrics.json` | Unit tests on hand-written histories for every metric in the table, including warm-up and lost updates |
| A9 (P) | Server-side p99 from saved `/metrics` buckets | Unit test on a saved metrics file |
| A10 (P) | Aggregate repeats: mean, min, max into CSV and a markdown table; refuse mixed commits or instance types | Unit tests |
| A11 (P) | SVG line chart with min to max bars, log x axis for think time | One chart from the smoke results opens in a browser |
| A12 (R+P) | `scripts/experiments/run.sh` (R part built: it runs the sweep and calls `plots` once it exists) | **Integration checkpoint:** `run.sh config/experiments/smoke.json` gives checker results and a chart from nothing |

Phase B, EC2, each step checked by hand:

| # | Step | Done when |
|---|---|---|
| B1 (E) | Check allowed instance types and the lab timer; pick one type | Written in this doc |
| B2 (E) | `down.sh` first, then `up.sh` part 1: key pair and security group | Both appear in the console, and `down.sh` removes them |
| B3 (E) | `up.sh` part 2: 4 instances (or start stopped ones), wait, write `hosts.env` | ssh works to all 4; `down.sh` removes everything |
| B4 (E) | `provision.sh` part 1: build and copy the binaries and configs | Binaries run on each machine |
| B5 (E) | `provision.sh` part 2: `/etc/hosts`, the workload machine's ssh key, start the nodes | From the workload machine, `curl cass-node-N.internal:8080/healthz` answers for all 3 |
| B6 (E) | `target_ec2.sh` with the same three commands | `reset` twice gives epoch 1 and empty data on all 3 nodes |
| B7 (E) | `collect.sh` | Results on the laptop |
| B8 (all) | EC2 smoke: `smoke.json` plus a 0 s, 50-agent CPU check, then collect and plot | Checker passes, CPU under 70%, measured run times replace the budget estimates |

Phase C, sweeps (check the lab timer against `--dry-run` before each):

| # | Step | Done when |
|---|---|---|
| C1 | E1 on EC2, collect | 54 `DONE` folders; checker passes for OCC and locking |
| C2 | E2 on EC2, collect, then `down.sh` | 54 more; nothing left tagged `cass` |
| C3 | E4: local fault scripts 3 times, and the EC2 storage restart if we agree on that (critique point 7) | Results in `results/e4/` |
| C4 | Plots, results table and a short findings note per experiment committed | E1 and E2 charts in `results/` |

## Interfaces between the parts

Amulya builds R (the runner, experiment files, local target and `run.sh`). P and E build against the two interfaces below, so all three parts can be built at the same time.

### Target script (R calls it, E implements the EC2 one)

`TARGET <command>`, run from the repo root (or the copied tree on the workload machine), with `BIN` set to a folder holding `storage` and `waldump`. Exit 0 on success, anything else is a failure and the runner stops that run.

| Command | Does |
|---|---|
| `describe` | Prints one line: the instance type (`local` for the laptop). The runner passes it to the workload as `CASS_INSTANCE_TYPE` and into `meta.json` |
| `reset STRATEGY` | Stops this target's nodes, empties their data dirs, starts 3 nodes with that strategy, and returns once every `/healthz` answers with epoch 1 |
| `metrics DIR` | Saves each node's `/metrics` as `DIR/metrics-<nodeId>.txt`. Called while the nodes still run |
| `dump-wals DIR` | Stops the nodes with SIGTERM, then writes `DIR/wal-<nodeId>.jsonl` with `waldump` |
| `stop` | Stops the nodes. Called once at the end of a sweep |

Node ids are the ones in the shard map the runner is given (`node-1` to `node-3`).

### Run folder (R writes it, P reads it)

`results/<experiment>/<configId>/<strategy>/r<repeat>/` holds:

| File | Contents |
|---|---|
| `history-<run>-<clientId>.jsonl`, `run-<run>-<clientId>.json` | From the workload. `<run>` is `<experiment>-<configId>-<strategy>-r<repeat>` |
| `wal-<nodeId>.jsonl` | WAL dumps |
| `metrics-<nodeId>.txt` | Each node's Prometheus text at the end of the run (server-side latency) |
| `checker.txt`, `checker.json` | The #8 checker on the histories and WAL dumps |
| `cpu.txt` | Workload machine CPU every 5 s: `<unix ms> <busy %> <steal %>` (Linux only) |
| `workload.log` | The workload's stderr and stdout |
| `target.log`, `<nodeId>.log` | Output of the target commands, and each node's log (the local target moves them here; EC2 may too) |
| `meta.json` | Run id, experiment, config id, strategy, repeat, seed, the workload flags used, instance type, git commit, start and end times, exit codes |
| `DONE` | Written last. A folder without it is incomplete and is rerun |

The results root also holds `.sweep.lock` while a sweep runs, so two sweeps never share one cluster.

### Plots command (R calls it, P implements it)

`run.sh` calls `plots <experiment file>` from the repo root after the sweep, with the same binaries folder. It reads `results/<experiment name>/`, plus `results/<reuse>/` when the experiment file has `reuse`, and writes its CSV, table and charts under `results/<experiment name>/`. Exit 0 on success. Until `tools/plots` exists, `run.sh` skips this step and says so.

## Decisions needed

1. Who takes P and E. R is Amulya's.
2. Charts: hand-made SVG in Go (recommended), matplotlib, or `gonum/plot`.
3. E4 on EC2: storage restart only (recommended), all four scenarios, or local only.
