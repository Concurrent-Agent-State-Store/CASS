# CASS: Concurrent Agent State Store

A sharded key-value store that compares three concurrency strategies (baseline, OCC, and lease locking) under the same agent workload. CS6650 Northeastern Fall 2026 group project.

The frozen cross-component contract is [docs/api.md](docs/api.md). Every node, every client, and every language implementation builds against it. Where this README and that document disagree, the contract wins.

## Graded components

Every graded component of the CS6650 final project, and where to find it.

| component | marks | where |
|---|---|---|
| **Code** | 5 | This repository. Architecture and design below, [CONTRIBUTING.md](CONTRIBUTING.md) for the workflow, and the history across 15 issues and over 30 merged pull requests from three contributors. The experiment code is `scripts/experiments/`, `config/experiments/`, `tools/plots/`, `tools/checker/` and `internal/workload/`. |
| **Project Management** | 5 | [docs/project-management.pdf](docs/project-management.pdf), 3 pages. Design to final state, how the work was broken down, who did what, and the problems hit. Source: [docs/project-management.md](docs/project-management.md). |
| **Experiments** | 10 | [docs/experiments.pdf](docs/experiments.pdf), 5 pages. Purpose, tradeoff, results, analysis and limitations for each experiment. Source: [docs/experiments.md](docs/experiments.md), method notes in [docs/methods.md](docs/methods.md). Collected data under `results/experiments/` and `results/plots/`. The EC2 leg's raw runs are on branch `claude/ec2-deploy-c09cf8`. |
| **Community Engagement** | 5 | Piazza post [1202](https://piazza.com/class/mtjky38bxxi60o/post/1202), which carries the experiments report and links three related final projects. Draft source: [docs/piazza-post.md](docs/piazza-post.md). |
| **Presentation Slides** | - | [docs/slides.pdf](docs/slides.pdf), 18 pages. Source: [docs/slides.md](docs/slides.md). |

Also submitted: [docs/lessons-learned.pdf](docs/lessons-learned.pdf), 3 pages.
[docs/submission-checklist.md](docs/submission-checklist.md) tracks these
against the Canvas requirements.

## What this is

AI agents increasingly share state: several agents editing the same record, the same counter, the same document. Unlike ordinary clients, an agent's "transaction" contains a think step, model inference, between reading a value and writing it back. That changes the economics of concurrency control, because a conflict does not just cost a retry, it throws away inference time that was already paid for. How long that step actually runs is an empirical question, and our own trace answers it more modestly than this framing first assumed: a median of 175 ms over 101 real reasoning steps. The sweeps in `docs/experiments.md` therefore treat 1 s, 5 s and 30 s as a parameter sweep into slower reasoning, not as typical, and label conclusions drawn there accordingly.

**Research question:** when concurrent agents read, think, and write shared state, how do optimistic and pessimistic concurrency control compare, not only in throughput and latency but in *wasted reasoning time*?

Three strategies, one per run:

| Strategy | How a write happens | What goes wrong |
|---|---|---|
| `baseline` | read, think, blind `put` | lost updates: a write silently overwrites a concurrent one |
| `occ` | read at version `v`, think, `commit-occ` with `expectedVersion: v` | conflict: the commit is refused and the think time is wasted |
| `locking` | acquire lease, read, think while renewing, `commit-locked`, release | waiting, and lease expiry while thinking |

The headline metric is **wasted reasoning time**: think time spent on an attempt that never commits. It is recorded per attempt as `wastedMs` in the history and exported as `cass_agent_wasted_seconds_total`, labelled by reason (`conflict`, `renew_failed`, `max_lifetime`, `rejected`). OCC and locking are measured the same way, so the comparison is fair: both are charged for the think time they throw away, and neither is charged for a fixed retry budget the other does not have.

Time an agent spends blocked is kept in two separate counters, because mixing them would make a crashed node look like lock contention:

- `waitMs`, time spent waiting on a held lease or in retry backoff.
- `unavailableMs`, time spent retrying because a node was unreachable.

## How agents communicate

**Agents never talk to each other.** There is no agent-to-agent messaging, no gossip, no leader election among agents. They coordinate only by reading and writing the shared store over HTTP.

This is deliberate, and it is the reason the design generalizes: any runtime with network access can take part. An agent can be a Go goroutine, a Python process, a LangChain chain, or a shell script with `curl`. It does not need to be co-located with other agents, know how many others exist, or share a language or address space with them. The store is the only rendezvous point.

**Nodes do not talk to each other either.** Each key has exactly one owning shard, decided by static consistent hashing from a file on disk that every node and every client reads. There is no replication, no consensus, and no cross-node coordination. A node that receives a key it does not own does not forward the request; it answers HTTP 421 and names the owner, and the client resends. Cross-shard coordination is explicitly out of scope and is the stretch goal in issue #15.

## Correctness scope

**Guarantees cover single-key transactions on state the store manages.** A logical transaction reads and writes exactly one key. Within that scope:

- `occ` and `locking` admit no lost updates. Every committed transaction is reflected in the final value, so for the counter workload the final value equals the number of commits equals the final version.
- `baseline` admits lost updates by design. It is the control case.

**What is out of scope:**

- **Multi-key anomalies, including write skew.** OCC validates only the version of the key being written. Two transactions that each read key A and write key B, or that read each other's keys and write their own, can both commit and leave the pair inconsistent. Nothing in CASS prevents this, and nothing detects it. A multi-key transaction would need either a lease over all the keys it touches or a protocol spanning shards, neither of which exists here.
- **Ordering by wall clock.** Ordering always uses versions, never timestamps. Agent clocks appear in the history only as `ts`, used for durations measured by a single agent, never to order events across agents.
- **Anything the store does not hold.** See below.

## State outside the store

CASS protects the values it stores. It does not protect side effects an agent performs elsewhere.

If an agent holds a lease, reads a value, and then pushes a commit to a git repository, updates a CRM record, or sends an email, **that side effect is not covered by anything in this system.** The lease can expire mid-think and the commit be rejected, but the email has already gone out. Nothing here can roll it back, and the store has no way to know it happened.

Coordinating external state needs one of two things CASS does not provide: an application-specific protocol (the external system itself participating in the lease or version check), or compensation (an explicit undo action the agent runs when its transaction fails). Both are properly the application's concern. We state the boundary rather than blur it, because an agent framework that silently implied transactional guarantees over sent emails would be worse than one that does not try.

## Failure and recovery boundary

**Recovered:**

- **Agent crash.** A crashed agent stops renewing its lease; the lease expires on the shard's clock and the key becomes available. No operator action, and no other agent is blocked longer than the TTL.
- **Storage process crash with its local disk intact.** On restart the node replays its write-ahead log, rebuilds values, versions, and the deduplication table, bumps its epoch, and holds no leases. Leases do not survive a restart by design, and the epoch in every fencing generation makes pre-crash leases permanently unusable.
- **Lost response.** A commit whose response is lost is resolved by retrying with the same `requestId`. The deduplication lookup runs before any version or lease check, so a retry of a write that already committed returns the original result instead of a misleading `conflict` or `rejected`.

**Not recovered:**

- **Disk loss.** There is no replication. A node whose data directory is gone has lost its keys.
- **Network partitions.** A client that cannot reach a key's owner cannot use that key. There is no failover, because there is no second copy to fail over to.

Every experiment run starts from empty data directories.

## Lease rules

Leases exist only under `--strategy locking`. Full detail is in [docs/api.md](docs/api.md) sections 1 and 2; the rules that shape the design:

- **Acquire fails fast.** If the key is held, the server answers `held` immediately. It never blocks and never queues. Clients retry with exponential backoff and full jitter.
- **The shard's clock is the only authority on expiry.** A lease is expired when `now >= expiresAt` on the owning node. Clients never decide expiry from their own clock, so clock skew cannot produce two holders.
- **TTL** defaults to 5s (`--lease-ttl`). A requested `ttlMs` above the server's TTL is capped, not refused.
- **Maximum lifetime** is 120s from acquisition (`--lease-max-lifetime`). Renewal can never extend a lease past it. This bounds the damage a hung agent can do: it cannot hold a key forever by renewing on schedule.
- **Fencing generation** is `uint64(epoch) << 32 | counter`, where `epoch` is bumped and fsynced once per node restart. Every acquisition gets a strictly higher generation than any previous one on that node, including every generation issued before a crash. `commit-locked` validates the lease and the generation inside the same critical section as the write.
- **Reads never need a lease.** `GET` behaves identically under all three strategies.

## Design decisions and why

**Fail-fast leases instead of a queue.** A queue would give FIFO fairness and avoid starvation, but it moves scheduling into the server and makes the client's waiting invisible. Fail-fast keeps the server simple and stateless about waiters, and makes every wait measurable on the agent side as `waitMs`. The cost is real: an unlucky agent can starve under heavy contention. We measure that rather than design it away, as a fairness distribution in issue #12.

**Fencing generation from a restart epoch, not a disk write per lease.** A monotonic counter persisted on every acquisition would be the obvious way to guarantee increasing generations, but it would add an fsync to the lease path and make `locking` look slow for a reason that has nothing to do with locking. Deriving the high 32 bits from an epoch that is fsynced once per restart gives the same guarantee across crashes at zero per-lease disk cost, so the strategy comparison is not contaminated by an implementation choice.

**One strategy per run.** A server starts with one strategy and rejects endpoints belonging to the others. Mixing them would let an OCC write slip past a held lease, which would make any "no lost updates" claim about `locking` meaningless.

**Synthetic think times calibrated from real LLM runs.** Real model calls are slow, costly, and non-deterministic, which makes sweeps unrepeatable. The workload generator samples think times from a distribution (`--think-file`) measured from real agent runs in issue #10, so experiments stay reproducible under a fixed seed while keeping a realistic think-time shape.

**The WAL is ground truth, not the agent history.** Agent records can be incomplete in exactly the cases that matter: a crashed agent writes no closing event, and an agent whose commit response is lost does not know whether its write landed. The server's WAL records every applied write in log order, so `tools/waldump` is what the checker (`tools/checker`, issue #8) validates against.

**No node-to-node traffic.** Each key has one owner, so a correct client never needs a node to forward anything. Keeping nodes mutually unaware removes replication, consensus, and the failure modes that come with them, at the cost of ruling out multi-key transactions across shards.

## Quickstart

Prereqs: Go 1.26, bash, and Docker (29.x) for the containerized demo only. The commands below were run on a clean checkout of `main`.

**1. Lost-update demo, single node, no Docker.** The fastest way to see the problem CASS is about:

```bash
scripts/demo_lost_update.sh
```

Prints `baseline final counter = 1` and `occ final counter = 50` for 50 agents and 50 commits. Baseline loses updates; OCC does not.

**2. Same demo on a 3-node Docker cluster:**

```bash
scripts/demo_cluster.sh
```

Builds the image, brings up three nodes, runs `cmd/clusterdemo` under `baseline`, then `occ`, then `locking`, and tears the cluster down. Baseline loses updates; OCC and locking end at exactly N. `N=100 scripts/demo_cluster.sh` raises contention.

**3. Host-side 3-node cluster, no Docker.** Takes `baseline`, `occ` or `locking`. This one stays in the foreground, so stop it from another shell:

```bash
scripts/cluster_local.sh occ
```

```bash
scripts/cluster_local.sh --stop
```

Three storage nodes on `127.0.0.1:8081-8083` using `config/shards.local.json`, each with its own data directory under `/tmp/cass-local-data/`. Confirm with `curl -s 127.0.0.1:8081/healthz`, which reports the node id, strategy, and epoch.

Those data directories are **not cleared between runs.** That is what makes recovery testable: stop the cluster, start it again, and the keys come back from the WAL with their versions intact while the epoch increments. It also means a second run inherits the first run's counters, which will quietly spoil an experiment. Clear them when you want a clean slate:

```bash
scripts/cluster_local.sh --stop && rm -rf /tmp/cass-local-data
```

**4. Run an agent workload against that cluster:**

```bash
go run ./cmd/workload --shards config/shards.local.json --strategy occ --agents 8 --keys 4 --think 20ms --duration 12s --run demo --out-dir .
```

Writes `history-demo-<clientId>.jsonl` (one JSON event per step, per [docs/api.md](docs/api.md) section 5) and `run-demo-<clientId>.json` (flags, seed, git commit, hostname, Go version). The run above produced 1034 commits with 622 OCC conflicts across 4 keys, and every key's final value equalled its final version, so no update was lost.

**5. Read the server's authoritative commit list.** Note this takes the WAL *file*, not the data directory:

```bash
go run ./tools/waldump /tmp/cass-local-data/node-1/WAL
```

One JSON line per committed write in log order, in the format of [docs/api.md](docs/api.md) section 8. Summing the three nodes' output for the run above gives 1034 lines, matching the agent history exactly. This is the checker's ground truth, not the agent records.

**6. Check the run for correctness** with `tools/checker` (issue #8). Dump each node's WAL to a file, then give the checker the histories and the dumps:

```bash
for i in 1 2 3; do go run ./tools/waldump /tmp/cass-local-data/node-$i/WAL > wal-node-$i.jsonl; done
```

```bash
go run ./tools/checker --run demo --wal node-1=wal-node-1.jsonl --wal node-2=wal-node-2.jsonl --wal node-3=wal-node-3.jsonl --shards config/shards.local.json .
```

It prints PASS, FAIL or SKIP for each check (chain whole, no duplicate application, serial order, no lost updates, fencing never goes back, agents saw the truth, and more) and exits 0 when none failed, 1 when one did, 2 when the input could not be read. On an `occ` or `locking` run every check passes; a `baseline` run fails "no lost updates".

**7. Bring up the metrics dashboards** (issue #11), Prometheus and Grafana, alongside the Docker cluster. They live behind a Compose profile, so a plain `docker compose up` does not start them:

```bash
docker compose --profile obs up -d --wait
```

Grafana is at `http://127.0.0.1:3000` (anonymous viewer access on) and Prometheus at `http://127.0.0.1:9090`. See [docs/observability.md](docs/observability.md). Stop them with `docker compose --profile obs down -v`.

**8. Tests:**

```bash
go test -race ./...
```

### Current limitations

Three things to know before you rely on the quickstart:

- **Deduplication requires `--data-dir`.** Without it a node runs in memory with no WAL and no dedup. `scripts/cluster_local.sh` always passes one.
- **`scripts/demo_lost_update.sh` shows only baseline and occ.** It is the single-node demo. For locking, use `scripts/cluster_local.sh locking`, `cmd/clusterdemo` or `scripts/demo_cluster.sh`.
- **The commands above are local only.** They start a cluster on loopback. The sweeps that produced the report are a separate harness; see below.

### Where the rest lives

- **Locking and fencing** (issue #7, PR #25). With `--data-dir` the fencing generation is durable across a restart: the epoch is read from the WAL and bumped on every start, so a lease handed out after a crash always outranks one from before it.
- **The history-based checker is `tools/checker`** (issue #8, PR #26). It reads a run's history files and, when given, each node's WAL dump, and reports PASS, FAIL or SKIP for each correctness check. The fault-injection scripts in `scripts/faults/` (issue #9) run it after every scenario; for an ordinary run, use it by hand as in step 6 above.
- **The experiment sweeps** (issue #12) are collected and committed: 48 completed E1 runs under `results/experiments/e1`, plus an EC2 leg on two `m5.large` whose raw runs sit on branch `claude/ec2-deploy-c09cf8`. `docs/experiments.md` reports both. The local harness is `scripts/experiments/`; the EC2 harness (`deploy/ec2/`) is on that same branch, not here.

## Use CASS from your own agents

CASS is plain HTTP and JSON with no client library requirement, so agents in any language can use it. Other teams are welcome to point their agents at our store; it helps us test under workloads we did not write. A worked example using a real model is in [`agents/llm/`](agents/llm/README.md) (issue #10): standard-library Python, runs against the mock or a real cluster, and measures the think times that feed the synthetic sweeps.

Two rules you must implement:

1. **Route by consistent hash.** Read the same shard map file the nodes use. A key's owner is the node whose next ring point is clockwise of the key's hash, where a ring point hashes `<node-id>#<vnode-index>` and a key hashes itself, both as the first 8 bytes of SHA-1 big-endian. The construction must match exactly or you will disagree with the server about ownership.
2. **Follow one HTTP 421.** A node that does not own a key answers 421 with `X-Owner-Id` (authoritative) and `X-Owner` (that node's address for the owner, a fallback). Resend to that owner, once. A second 421 means the shard maps disagree, which is a bug, not something to retry.

If you would rather not implement hashing, send every request to any node and follow its 421; correctness does not depend on guessing the owner, only on honouring the redirect.

A full read-think-write transaction under OCC:

```python
import requests, uuid
base, key = "http://127.0.0.1:8081", "k0"

while True:
    r = requests.get(f"{base}/kv/{key}").json()          # {"value", "version"}
    new = str(int(r["value"] or 0) + 1)                   # your agent thinks here
    body = {"expectedVersion": r["version"], "value": new,
            "requestId": f"myagent-{uuid.uuid4().hex[:8]}-c"}
    out = requests.post(f"{base}/kv/{key}/commit-occ", json=body).json()
    if out["result"] == "committed":
        break                                            # conflict: re-read and think again
```

Three things that will bite you:

- **Keep the same `requestId` when retrying a commit whose response you lost** (timeout, connection drop, 5xx). That is how the server tells a retry from a new write. A *new* attempt after a `conflict` gets a *new* `requestId`.
- **Request bodies are strict.** Unknown fields, duplicates, wrong case (`Value` for `value`), or a missing required field are HTTP 400, not silent writes.
- **`expectedVersion: 0` means the key must not exist yet.** A missing key reads as `{"value": "", "version": 0}`.

Status mapping, identifier formats, and the full endpoint list are in [docs/api.md](docs/api.md) sections 2 and 3.

## Repo map

| Path | What it is |
|---|---|
| `docs/api.md` | The frozen contract. Changes need all three members' agreement |
| `cmd/storage/` | The storage node. `baseline`, `occ` and `locking` (issue #7) |
| `cmd/workload/` | Synthetic read-think-write agent workload generator (issue #5) |
| `cmd/mockserver/` | The frozen-contract mock (issue #1). All three strategies, no sharding or persistence |
| `cmd/clusterdemo/` | Lost-update demo against a running cluster |
| `agents/llm/` | Real-LLM agent client and think-time measurement, Python (issue #10) |
| `internal/wal/` | Write-ahead log, records, and node epoch (issue #4) |
| `internal/lease/` | Lease manager: acquire, renew, validate, release, fencing (issue #6) |
| `internal/workload/` | Agent loop, backoff, think-time sampling, history writer |
| `internal/shard/` | Consistent-hash ring and shard-map loader |
| `internal/store/`, `internal/node/` | Versioned KV store and the HTTP layer |
| `internal/api/` | Shared request, response, and event types (frozen, api.md section 6) |
| `internal/metrics/` | Prometheus collectors (names in api.md section 4) |
| `pkg/client/` | Go client library. Routes keys, follows one 421, classifies failures. Deliberately not frozen |
| `tools/waldump/` | Prints a WAL as JSON lines (api.md section 8) |
| `tools/checker/` | History-based correctness checker (issue #8) |
| `tools/faultstats/` | Measures a fault-injection run: lease free time, rogue hold time, retried requestIds (issue #9) |
| `deploy/prometheus/`, `deploy/grafana/` | Prometheus and Grafana config for the observability stack (issue #11) |
| `config/shards.{local,docker,ec2}.json` | Shard maps. The test suite cross-validates that all three agree on key ownership |
| `scripts/` | Demo and cluster scripts |
| `scripts/faults/` | Fault-injection scenarios and `run_all.sh` (issue #9, docs/plan-9-faults.md) |

## Rerunning experiments

A run is reproducible from the `run-<run>-<clientId>.json` file written beside every history: it records every flag, the seed, the git commit, the hostname, and the Go version. Passing the same flags and seed against the same commit reproduces each agent's think-time and key sequence. Agents will differ in how far they got, which is inherent to a timed concurrent run, not a seeding bug.

For the comparison to be fair, hold these constant across strategies: `--agents`, `--keys`, `--hot-key-p`, the think-time distribution, `--duration`, and `--txn-timeout`. Change only `--strategy`.

Fault injection for issue #9 is built in: `--crash-agent-after` stops agent 0 inside a transaction, holding its lease under locking and between read and commit under OCC (if the time passes between transactions, the agent starts one more and stops at its first check). `--rogue-renewer` (locking only) makes agent 0 renew its lease forever without committing, to exercise the max-lifetime cap; it starts before the other agents so it holds the key first, and when the node answers `expired` it logs `lease_expired`, abandons, and starts again. They are mutually exclusive. The storage node's `--drop-response-prob` loses commit replies. `scripts/faults/run_all.sh` runs every scenario and `tools/faultstats` measures them; see docs/plan-9-faults.md.

The sweeps are issue #12. `scripts/experiments/run.sh config/experiments/smoke.json` runs a small sweep on a local cluster: every run starts from empty data dirs, is checked with `tools/checker`, and gets its own folder under `results/`. Rerunning it skips runs already done, so a sweep cut off halfway picks up where it stopped. `config/experiments/e1.json` and `e2.json` define E1 and E2; see docs/plan-12-experiments.md. Both have been run: the collected results are under `results/experiments/`, the aggregates and figures `tools/plots` produced from them are under `results/plots/`, and `docs/experiments.md` reports the analysis. The EC2 leg ran on two `m5.large`; its raw runs and harness are on branch `claude/ec2-deploy-c09cf8`.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Every PR references its issue, gets one review, and passes `go test -race ./...`.
