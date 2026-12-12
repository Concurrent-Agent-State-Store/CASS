# CASS API contract

Status: **proposed for freeze** (issue #1). Once issue #1 merges, any change to this file needs agreement from all three members, and the change lands in the same PR as the code that depends on it.

Every component (storage node, mock server, client library, workload generator, LLM agents, checker, dashboards) builds against this document.

## 1. Locked decisions

1. **One strategy per run.** A server starts with `--strategy baseline|occ|locking`. Endpoints that belong to another strategy return `{"result": "rejected"}`. OCC and locking never run on the same keys at the same time.
2. **Values are strings.** The counter workload stores integers as decimal strings.
3. **Keys** match `^[A-Za-z0-9_.:-]{1,128}$` and are not `.` or `..`. Any other key gets HTTP 400. Clients validate keys before sending, because URL path cleaning rewrites `.` and `..` before the server sees them. This keeps Go and Python clients from disagreeing on URL encoding.
4. **`expectedVersion: 0`** means the key must not exist yet. A missing key has version 0.
5. **Single-key transactions only.** A logical transaction reads and writes one key. Multi-key anomalies such as write skew are out of scope.
6. **Lease acquire fails fast.** If the key is held, the server answers `held` immediately. Clients retry with backoff. The server never blocks or queues.
7. **The shard's clock is the only authority on lease expiry.** Clients never decide expiry from their own clock.
8. **Lease limits.** Default TTL 5 s (`--lease-ttl`). Maximum lease lifetime 120 s from acquisition (`--lease-max-lifetime`); renewal can never extend a lease past it. `ttlMs` in a request is optional: missing or 0 means the server default; a larger value is capped at `--lease-ttl`; a negative value is a 400. The max lifetime is server-only.
9. **Every lease call carries the key in its path,** so a client can route it to the owning shard.
10. **Idempotency.** A commit whose `requestId` already committed on this node returns the original recorded result and does not apply the write again. The deduplication lookup runs **before** any version or lease check. Otherwise a retry of a write that already committed would come back as `conflict` (OCC) or `rejected` (lease expired since), and the agent would wrongly believe its write failed. A client that loses a commit response resolves the outcome by retrying with the same `requestId`.
11. **Agents never talk to each other.** They coordinate only through this HTTP API, so any runtime with network access can take part.
12. **Ordering always uses versions, never timestamps.**
13. **Sharding is static consistent-hash.** The shard map is a file on disk; every node and every client reads the same file. A node's membership never changes at runtime. The hash of a point on the ring is the first 8 bytes of SHA-1 (big-endian) over `<node-id>#<vnode-index>`; a key's hash is the first 8 bytes of SHA-1 (big-endian) over the key; the owner is the node whose next ring point is clockwise of the key's hash. Virtual nodes per real node default to 128. These numbers and the construction must match exactly across Go and any other-language client, or the two will disagree about ownership.
14. **Owner mismatch is HTTP 421 Misdirected Request.** A node that receives a key it does not own answers 421 with headers `X-Owner-Id` (the owner's node id, authoritative) and `X-Owner` (the owner's address from this node's own map, a fallback). The body is `{"error": "key owned by <id>"}`. A client follows at most one 421 per request; a second 421 is a shard-map disagreement and is surfaced as a bug.

### 1.1 Clarifications (settled while writing this contract)

- **`version` in every commit response** is the key's version at the moment the server answered. On `committed` it is the new version. On `conflict` or `rejected` it is the current stored version, so the client can see how far behind it is.
- **Only `committed` outcomes are recorded for deduplication.** Retrying a `requestId` whose earlier attempt got `conflict` or `rejected` is evaluated again; it cannot newly succeed, because versions only increase and a dead lease never comes back.
- **A reused `requestId` with a different key or value** is a client bug and gets HTTP 400 with `{"error": "requestId reused with a different request"}`. A legitimate retry always resends the same key and value.
- **Lease expiry.** A lease is expired when `now >= expiresAt`. Acquire sets `expiresAt = now + ttl`. Renew sets `expiresAt = min(now + ttl, acquiredAt + maxLifetime)`. A renewal at or after `acquiredAt + maxLifetime` answers `expired` and the lease is dead.
- **Renewing an expired lease** answers `expired`, even if nobody else has acquired the key since.
- **Release with a wrong, stale or expired `leaseId`** answers `expired` and never touches the current holder's lease.
- **Reads never need a lease.** `GET` works the same under every strategy.
- **Request bodies are strict.** A body must be exactly one JSON object. Field names are case-sensitive and must match exactly (`Value` is an unknown field, not `value`). Unknown fields, a field that appears twice, a missing or `null` required field, or extra data after the object get HTTP 400. Required fields: `value` and `requestId` on every commit, plus `expectedVersion` on `commit-occ`, plus `leaseId` and `fencingGeneration` on `commit-locked`. `requestId` must not be empty. Lease calls may send an empty body; `ttlMs` is their only field. This turns client bugs (a typo in a field name, a forgotten `expectedVersion`) into loud failures instead of silent writes.
- **`leaseId`** is an opaque string that uses only key-safe characters, so it can sit in a URL path unencoded.
- **`fencingGeneration`** is a JSON number holding a `uint64`. Go and Python handle it exactly. JavaScript loses precision above 2^53, which only happens after 2^21 node restarts.

## 2. HTTP API

| Method and path | Request body | Response (HTTP 200) |
|---|---|---|
| `GET /kv/{key}` | | `{"value", "version"}`; a missing key returns `{"value": "", "version": 0}` |
| `POST /kv/{key}/put` (baseline) | `{"value", "requestId"}` | `{"result": "committed", "version"}` |
| `POST /kv/{key}/commit-occ` | `{"expectedVersion", "value", "requestId"}` | `{"result": "committed" or "conflict" or "rejected", "version"}` |
| `POST /kv/{key}/lease` | `{"ttlMs"}` (optional) | `{"result": "acquired", "leaseId", "fencingGeneration"}` or `{"result": "held"}` |
| `POST /kv/{key}/lease/{leaseId}/renew` | `{"ttlMs"}` (optional) | `{"result": "renewed" or "expired"}` (`expired` also when the max lifetime is reached) |
| `POST /kv/{key}/commit-locked` | `{"leaseId", "fencingGeneration", "value", "requestId"}` | `{"result": "committed" or "rejected", "version"}` |
| `DELETE /kv/{key}/lease/{leaseId}` | | `{"result": "released" or "expired"}` |
| `GET /healthz` | | `{"nodeId", "strategy", "epoch"}` |
| `GET /metrics` | | Prometheus text format, names in section 4 |

`commit-locked` commits only if `leaseId` is the key's current, unexpired lease on this shard and `fencingGeneration` matches it. Validation and write are atomic.

Under a strategy that does not own an endpoint (for example `put` under `occ`, or any lease call under `baseline`), the endpoint answers HTTP 200 with `{"result": "rejected"}`; commit endpoints also include the current `version`.

### 2.1 HTTP status mapping

All clients must follow this table.

| Status | Meaning | Client treats it as |
|---|---|---|
| 200 | Any business outcome; read `result` | That result |
| 400 | Malformed request, invalid key, non-canonical path (`//`, `.` or `..` segments, a trailing `/`; servers answer 400 instead of redirecting to another key), or reused `requestId` with a different request. Body: `{"error": "..."}` | Bug, fail loudly |
| 421 | Key owned by another node. `X-Owner-Id` holds the owner's node ID (same string as in the shard map); `X-Owner` holds the owner's address from this node's own shard map, which is only reachable from the same environment. Body: `{"error": "key owned by <node-id>"}` | Resend to that node: look up `X-Owner-Id` in the client's own map, falling back to `X-Owner` when the ID is unknown |
| Other 4xx (404, 405) | Wrong path or method | Bug, fail loudly |
| 5xx, or no response after the request was sent | Server error or connection lost | `unknown` for a commit (resolve by retrying the same `requestId`); retryable for reads and lease calls |

A failure **before** the request was sent (connection refused, node down) is always retryable, because the write cannot have happened.

### 2.2 Startup check

Every client calls `GET /healthz` on every node at startup and refuses to run if a node's `strategy` differs from its own. A sweep can never run against a misconfigured cluster.

## 3. Identifiers

Each workload or LLM process generates a random `clientId` at startup (at least 4 hex characters). IDs nest:

| ID | Format | Example |
|---|---|---|
| `agentId` | `<clientId>-agent-<n>` | `c7f3-agent-7` |
| `txnId` | `<clientId>-t<n>` | `c7f3-t42` |
| `attemptId` | `<txnId>-a<n>` | `c7f3-t42-a2` |
| `requestId` | `<attemptId>-<op>` | `c7f3-t42-a2-c` |

`<op>` is `c` for the single commit of an attempt (`put`, `commit-occ` or `commit-locked`). Other suffixes are reserved. Retrying an unknown commit reuses the same `requestId`; a new attempt gets a new `attemptId` and therefore a new `requestId`.

Without the `clientId` prefix, two machines would both produce `t42-a2-c`, and the server's deduplication would answer one agent with the other agent's result.

## 4. Metric names

Server metrics, exposed by every storage node and the mock server on `GET /metrics`:

| Metric | Type | Labels |
|---|---|---|
| `cass_requests_total` | counter | `op`, `result`, `strategy` |
| `cass_request_duration_seconds` | histogram | `op`, `strategy` |
| `cass_commits_total` | counter | `result`, `strategy` |
| `cass_leases_total` | counter | `result` (`acquired`, `held`, `renewed`, `expired`, `released`) |
| `cass_wal_fsync_duration_seconds` | histogram | none |

Label values:

- `op`: `get`, `put`, `commit_occ`, `lease_acquire`, `lease_renew`, `commit_locked`, `lease_release`, `healthz`
- `result` on `cass_requests_total`: the business `result` string, `ok` for reads and `/healthz`, `bad_request` for 400s, `misrouted` for 421s. A request that matches no endpoint (a non-canonical path, 404 or 405) has no `op`, so it is not counted; the storage node logs it with `"op":"unmatched"`
- `result` on `cass_commits_total`: `committed`, `conflict`, `rejected`. A retried `requestId` answered from the deduplication table is counted in `cass_requests_total` but not again in `cass_commits_total`, so `committed` equals the number of writes applied
- `strategy`: `baseline`, `occ`, `locking`

Agent-side metrics, exposed by the workload generator on its own `/metrics` (default port 9100):

| Metric | Type | Labels |
|---|---|---|
| `cass_agent_wasted_seconds_total` | counter | `strategy`, `reason` (`conflict`, `renew_failed`, `max_lifetime`, `rejected`) |
| `cass_agent_wait_seconds_total` | counter | `strategy` |
| `cass_agent_unavailable_seconds_total` | counter | `strategy` |
| `cass_agent_txns_total` | counter | `strategy`, `outcome` (`done`, `abandoned`) |
| `cass_agent_txn_duration_seconds` | histogram | `strategy` |

## 5. History event format

JSON lines, one event per line, written by agents (workload generator and LLM client) to `history-<run>-<clientId>.jsonl`. Every event carries every field; fields that do not apply are `null` (strings and numbers) or `0` (the four duration fields).

```json
{"ts":1733200000123,"event":"commit_invoke","txnId":"c7f3-t42","attemptId":"c7f3-t42-a2","agentId":"c7f3-agent-7",
 "requestId":"c7f3-t42-a2-c","strategy":"occ","key":"k0","readValue":"4","readVersion":8,
 "proposedValue":"5","committedVersion":null,"leaseId":null,"fencingGeneration":null,"result":null,
 "thinkMs":5000,"wastedMs":0,"waitMs":0,"unavailableMs":0}
```

### 5.1 Fields

| Field | Type | Meaning |
|---|---|---|
| `ts` | int, ms since Unix epoch | Agent-local wall clock. Only used for durations measured by one agent, never for ordering |
| `event` | string | One of the events in 5.2 |
| `txnId`, `attemptId`, `agentId`, `requestId` | string or null | Section 3 |
| `strategy` | string | `baseline`, `occ`, `locking` |
| `key` | string | The single key of the transaction |
| `readValue`, `readVersion` | string, int, or null | What this attempt read |
| `proposedValue` | string or null | The value this attempt tries to commit |
| `committedVersion` | int or null | Version returned by a successful commit; set on `commit_ok` |
| `leaseId`, `fencingGeneration` | string, uint64, or null | Locking only |
| `result` | string or null | The server's `result` string for `*_ok`, `commit_*` and lease events |
| `thinkMs` | int | Think time of this attempt |
| `wastedMs` | int | Think time thrown away; set on any attempt that ends without committing (OCC conflict, failed renewal, max-lifetime expiry, rejected locked commit). OCC and locking are measured the same way |
| `waitMs` | int | On `txn_done` and `txn_abandoned`: total time the transaction spent waiting on held leases and retry backoff |
| `unavailableMs` | int | On `txn_done` and `txn_abandoned`: total time spent retrying because a node was unreachable. Kept apart from `waitMs` so a node crash does not inflate lock wait |

### 5.2 Events

| Event | When |
|---|---|
| `read_invoke` | Before `GET` |
| `read_ok` | After `GET` returns |
| `commit_invoke` | Before a commit is sent |
| `commit_ok` | Commit answered `committed` |
| `commit_conflict` | OCC commit answered `conflict` |
| `commit_rejected` | Commit answered `rejected` |
| `commit_unknown` | Commit sent but the outcome is unknown (timeout, connection lost, 5xx). Followed later by the resolved outcome from retrying the same `requestId` |
| `lease_acquired` | Acquire answered `acquired` |
| `lease_held` | Acquire answered `held` |
| `lease_expired` | Renew or release answered `expired` |
| `txn_done` | Transaction committed |
| `txn_abandoned` | Transaction gave up after `--txn-timeout` (or, for LLM agents, the model answered something other than `readValue + 1`) |
| `final_state` | Written once per key at the end of a run, after every in-flight transaction finished, with the value and version from a final `GET` in `readValue` and `readVersion` |

## 6. Frozen Go interfaces

Package `internal/lease` (implemented in issue #6):

```go
type Clock interface {
    Now() time.Time // must carry a monotonic reading, as time.Now() does
}

type Manager interface {
    Acquire(key string, ttl time.Duration) (leaseID string, gen uint64, ok bool)
    Renew(key, leaseID string, ttl time.Duration) bool
    Validate(key, leaseID string, gen uint64) bool // used inside the commit critical section
    Release(key, leaseID string) bool
}

// NewManager(epoch uint32, clock Clock, maxLifetime time.Duration) Manager
```

**Fencing generation** is `uint64(epoch) << 32 | counter`. `epoch` is the node epoch from issue #4 (bumped and fsynced once per restart); `counter` is a per-node counter starting at 1 for each epoch. Each acquisition gets a higher generation than any previous one on that node, including every generation issued before a crash.

Shared request, response and event types live in `internal/api`. Every Go component imports them instead of redefining JSON field names.

Package `pkg/client` (the Go client library added in issue #3) is deliberately **not** frozen. Its public surface (`Client`, `Error`, `FailureClass`, `IDs`, `Txn`) is a convenience over the HTTP API and may change as issues #4 and later land. A Python or other-language client reimplements the HTTP contract directly from this document; it should not expect `pkg/client` names or types to be stable.

## 7. Storage node flags

| Flag | Default | Meaning |
|---|---|---|
| `--strategy` | required | `baseline`, `occ`, `locking` |
| `--port` | `8080` | HTTP port |
| `--node-id` | `node-1` | Reported by `/healthz` and in logs |
| `--data-dir` | required on storage nodes | Write-ahead log and node epoch file (issue #4) |
| `--shards` | required on storage nodes | Shard map file (issue #3) |
| `--lease-ttl` | `5s` | Default and maximum lease TTL |
| `--lease-max-lifetime` | `120s` | Maximum lease lifetime from acquisition |
| `--fsync` | `true` | fsync the WAL before acknowledging a commit (issue #4) |
| `--drop-response-prob` | `0` | Fault injection (issue #9): chance that a commit is applied and then its reply is dropped |

The mock server takes `--strategy`, `--port`, `--node-id`, `--lease-ttl` and `--lease-max-lifetime`. It has no sharding, persistence or WAL, and reports `epoch: 1`.

`cmd/storage` is the real storage node (sharding #3, WAL and dedup #4, locking #7 have all landed). Notes on its behaviour:

- `--strategy` takes `baseline`, `occ` or `locking` (issue #7). A locking node reads its epoch from the WAL and bumps it on each start, so with `--data-dir` the fencing generation is durable across a restart. `--lease-ttl` and `--lease-max-lifetime` (both in the flag table above) configure it and must each be at least 1ms.
- `--port` must be 1 to 65535 and `--node-id` must be non-empty.
- With `--shards <file>`: the node loads that shard map, requires `--node-id` to be a node in it, and answers 421 for any key it does not own (the cluster behaviour the Go client and `cmd/clusterdemo` rely on).
- Without `--shards`: the node owns every key and never answers 421. This is the single-node default used by `scripts/demo_lost_update.sh` and the frozen tests, not production behaviour.
- `--data-dir` holds the write-ahead log (`WAL`) and the node epoch (`EPOCH`), both added in issue #4. With it, a commit is appended to the log, and fsynced when `--fsync` is set, before the node acknowledges it; on start the node replays the log, rebuilds values, versions and the deduplication table, and bumps the epoch once. Without it the node runs in memory only: no durability, no deduplication, and `epoch: 1` on every start.
- Deduplication is therefore active only with `--data-dir`. A retried `requestId` that already committed returns the original recorded result and does not apply the write again, and the table survives a restart because it is rebuilt from the log. Without `--data-dir` a retried baseline `put` is applied a second time and the version bumps again; a retried `commit-occ` is re-evaluated against the current version and typically comes back as `conflict` once the first attempt landed.
- Lease endpoints are served on a `locking` node (acquire, renew, release, and `commit-locked` validated under the key's stripe lock). On a `baseline` or `occ` node they still answer `rejected`, and `commit-locked` validates its body and then answers `rejected`.
- `--drop-response-prob p` (issue #9) applies to commit endpoints only (`put`, `commit-occ`, `commit-locked`). After one answers 200, so the write or the dedup answer has already happened, the node closes the connection without replying with probability `p`, and logs the request with `"dropped": true`. The client sees the connection drop after its request went out, so it is an unknown outcome and the agent retries the same `requestId` (section 2.1). Reads, lease calls and error answers are never dropped. `p` must be at least 0 and below 1, and above 0 it needs `--data-dir`, since without the dedup table a retry would apply the write twice. The metrics still count a dropped commit.

### 7.1 Shard map file format

The `--shards` file is a single JSON object. The canonical variants shipped in `config/` are `shards.local.json` (host-side 127.0.0.1:8081-8083), `shards.docker.json` (Docker service names), and `shards.ec2.json` (EC2 internal DNS). A key must route to the same node id from every variant: the config package cross-validates this on each run of the test suite.

```json
{
  "vnodes": 128,
  "nodes": [
    {"id": "node-1", "addr": "127.0.0.1:8081"},
    {"id": "node-2", "addr": "127.0.0.1:8082"},
    {"id": "node-3", "addr": "127.0.0.1:8083"}
  ]
}
```

- `vnodes` is the number of virtual ring points per node; must be 1 to 4096.
- `nodes` has at least one entry. Each `id` matches `^[A-Za-z0-9_.:-]{1,64}$` and is unique. Each `addr` is `host:port` with port 1 to 65535 and is unique by string match (two addresses that resolve to the same host but spell it differently, like `localhost:8080` vs `127.0.0.1:8080`, are not caught).
- Unknown top-level or per-node fields are a parse error.
- The file is parsed with strict JSON (no BOM, no trailing commas, no duplicate keys).

## 8. WAL dump format

`tools/waldump` (issue #4) prints one JSON line per committed write, in log order:

```json
{"key":"k0","value":"5","version":9,"requestId":"c7f3-t42-a2-c","result":"committed","fencingGeneration":null}
```

`fencingGeneration` is set for writes made under `locking` and `null` otherwise. This is the server's authoritative commit list and the checker's ground truth (issue #8).

## 9. Recovery boundary

CASS recovers from a storage **process crash with its local disk intact**: the node replays its WAL, rebuilds values, versions and the deduplication table, bumps its epoch, and holds no leases. Disk loss and network partitions are out of scope. Every experiment run starts from empty data directories.
