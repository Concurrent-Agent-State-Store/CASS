# CASS — Concurrent Agent State Store

A sharded key-value store that compares three concurrency strategies (baseline, OCC, lease locking) under the same workload. CS6650 Northeastern Fall 2026 group project.

The frozen cross-component contract is [docs/api.md](docs/api.md). Every node, every client, and every language implementation builds against it.

## Run the lost-update demo (3-node cluster)

Prereqs: Docker (29.x), Go 1.26, bash. On macOS install `coreutils` only if you want GNU `lsof`; the shipped scripts use BSD `lsof` by default.

```bash
scripts/demo_cluster.sh            # N=50 agents, both strategies
N=100 scripts/demo_cluster.sh      # heavier contention
```

The demo brings up a 3-node Docker cluster, runs `cmd/clusterdemo` under `baseline` and then `occ`, and tears the cluster down. Expected output: `baseline final counter < N` (lost updates), `occ final counter = N`.

## Host-side single-process cluster (no Docker)

```bash
scripts/cluster_local.sh occ       # or `baseline`
scripts/cluster_local.sh --stop    # from another shell
```

Starts three storage nodes on `127.0.0.1:8081-8083` using `config/shards.local.json`. A `mkdir`-based lock on `/tmp/cass-local.lock` prevents two concurrent starts.

## Single-node bash demo

```bash
scripts/demo_lost_update.sh        # from issue #2, no cluster, no sharding
```

## Layout

- `cmd/storage/` — the storage node (baseline + OCC today; locking in #7; WAL/dedup/epoch in #4).
- `cmd/clusterdemo/` — Go port of the lost-update demo against a running cluster.
- `cmd/mockserver/` — the frozen-contract mock (issue #1).
- `pkg/client/` — Go client library (routes keys, follows one 421, classifies failures).
- `internal/shard/` — consistent-hash ring and shard-map loader.
- `internal/node/`, `internal/store/`, `internal/metrics/` — server internals.
- `internal/api/` — shared request/response types (frozen per docs/api.md §6).
- `config/shards.{local,docker,ec2}.json` — shipped shard maps for the three environments; the test suite cross-validates that all three agree on key ownership.

## Tests

```bash
go test -race ./...
```
