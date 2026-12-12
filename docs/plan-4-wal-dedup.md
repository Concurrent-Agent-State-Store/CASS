# Issue #4 working plan — Request deduplication and WAL with crash recovery

Draft, not committed. Revised after review by three agents (contract / implementation / edge cases).

Goal: once this lands, a storage node can lose power mid-request and come back with the same committed state, and a client that lost a commit response can retry safely with the same `requestId` and get the original result.

## File-level plan

### New package `internal/wal`

Sole owner of the WAL file, dedup table, and node-epoch file. Store never touches disk directly.

```
internal/wal/
  record.go   // on-disk format + encode/decode (reused by tools/waldump)
  log.go      // appender + replayer
  epoch.go    // epoch file read/bump
  wal.go      // Manager: WAL + dedup table rolled into one, used by cmd/storage
  metrics.go  // cass_wal_fsync_duration_seconds (per docs/api.md section 4)
  record_test.go
  log_test.go
  epoch_test.go
  wal_test.go
```

**Record (one committed write, length-framed and checksummed):**

```
u32 be  payloadLen  (CAPPED at 16 MiB; see "Torn length field" below)
u32 be  crc32c      (Castagnoli, hardware-accelerated on amd64/arm64)
bytes   payload (JSON of the Record struct)
```

Why length + checksum: length lets replay skip past intact records fast; checksum catches a payload that was fully written but corrupted. CRC32C (not IEEE) because it's in stdlib (`hash/crc32.MakeTable(crc32.Castagnoli)`) and has HW acceleration; still only used for torn-record detection, not security.

**Torn length field.** If the first 4 bytes of `payloadLen` are themselves torn, the reader may see e.g. `0xFFFFFFFF` and try to read 4 GiB. Replay caps `payloadLen` at 16 MiB. Over-cap at the file tail is treated as a torn trailing record and truncated; over-cap in the middle is a hard start failure.

**Payload schema (JSON, so `tools/waldump` can print it straight):**

```json
{
  "key": "demo-counter",
  "value": "5",
  "version": 5,
  "requestId": "abcd1234-t42-a3-c",
  "result": "committed",
  "fencingGeneration": null
}
```

`fencingGeneration` is `null` for baseline + OCC commits (locking wires a real uint64 in #7), matching the §8 example. In Go that's `*uint64`, so JSON encodes `nil` as `null`. `result` is always `"committed"` since only committed writes are logged (per §1.1).

**Epoch file (`<data-dir>/EPOCH`):**

```
u32 be  epoch
```

Width is `uint32` end-to-end (disk, Manager API, `HealthResponse.Epoch`), matching frozen §6 `NewManager(epoch uint32, ...)` and `fencingGeneration = uint64(epoch) << 32 | counter`. Replace-via-rename on each bump: write `EPOCH.tmp`, fsync tmp, rename over `EPOCH`, fsync the dir. This is the only reliable atomic-update pattern on POSIX. **Crash recipe:** on startup, if `EPOCH.tmp` exists, delete it before reading `EPOCH` (stale tmp from a crash between tmp-fsync and rename; the last durable epoch is still in `EPOCH`).

**File locking.** Decided: `syscall.Flock(fd, LOCK_EX|LOCK_NB)` on the WAL fd. POSIX releases the lock on process death (SIGKILL included), so the crash-recovery test is reliable. A mkdir-based lock leaks on SIGKILL and would break that test. Windows: build-tag separately with `LockFileEx` if we ever need it — no CI runs on Windows today so skip for this PR.

**Manager interface (what `internal/store` uses):**

```go
// Outcome tells the caller what to put in the HTTP response body. Result is
// always one of the api.Result* strings ("committed", "conflict", "rejected").
// Entry is the authoritative entry at the moment the server decided: the new
// one on commit, the recorded one on dedup hit, the current one on reject.
// Deduped reports whether this call was answered from the dedup table.
type Outcome struct {
    Entry   Entry
    Result  string
    Deduped bool
}

type Manager interface {
    // Commit runs under a per-key lock held by the caller. It performs the
    // atomic sequence:
    //   1. Dedup lookup. If requestID already committed:
    //        - key+value match the recorded ones -> Outcome{recorded, "committed", true}
    //        - key or value differ               -> error ErrReusedRequest
    //      The dedup path never runs `check`; a prior "committed" is final.
    //   2. check(current) decides commit vs reject. Result "committed" means
    //      commit; any other value ("conflict", "rejected") means reject.
    //   3. On commit: append+fsync the WAL record, then update the in-memory
    //      map and dedup table (in that order, so a crash after fsync replays
    //      to the same state). Return Outcome{new, "committed", false}.
    //   4. On reject: return Outcome{current, result, false} without logging.
    // The handler always writes HTTP 200 with the Outcome.Result in the body,
    // regardless of commit vs reject — an HTTP 200 only means "a decision was
    // reached"; the body carries the strategy outcome, per docs/api.md section 2.
    // A non-nil error from Commit is a server failure (fsync EIO/ENOSPC, see
    // below) and the handler returns HTTP 503, NOT 200.
    Commit(key, value, requestID string, check func(cur Entry) (result string)) (Outcome, error)

    // Epoch is the node epoch bumped once at startup, before serving.
    Epoch() uint32
}

// ErrReusedRequest is returned by Commit when requestID was committed
// before with a different (key, value). The handler maps this to HTTP 400
// {"error": "requestId reused with a different request"} per docs/api.md
// section 1.1. Test with errors.Is(err, wal.ErrReusedRequest).
var ErrReusedRequest = errors.New("requestId reused with a different request")
```

`check` is a simple predicate: return `"committed"` to accept, `"conflict"` or `"rejected"` to reject. Baseline closes over nothing and always returns `"committed"`. OCC closes over `expectedVersion` and returns `"committed"` if `cur.Version == expected`, else `"conflict"`. Locking (in #7) closes over `leaseID` and `fencingGeneration` and returns `"committed"` on a valid live lease, else `"rejected"`.

Rationale for the collapse: splitting dedup lookup and commit leaves a race where two goroutines with the same requestId can both miss the lookup and both commit. One `Commit` call under the per-key lock makes the whole sequence atomic without exposing the dedup table to callers.

**fsync error contract.** On any fsync error (ENOSPC, EIO) `Commit` returns the error, DOES NOT update the in-memory map or dedup table, and the handler returns HTTP 503. A Manager-internal `atomic.Uint32` counts consecutive fsync errors (reset to 0 on each successful fsync); after it reaches 2 the server logs and exits non-zero. "Consecutive" is measured in fsync attempts, so 10 concurrent writers that all hit the same failed fsync still only bump the counter once per attempt because the WAL-append mutex serializes them. This avoids the Linux "fsync-gate" trap where the inode is marked clean after a failed fsync — repeated writes to the same page would silently drop data.

### Changes to `internal/store`

- Current store is in-memory. The store owns the per-key stripe locks; it holds the lock across the full `wal.Manager.Commit` call. Baseline/OCC handlers call store methods that wrap `Commit` with the right `check` closure.
- Baseline `check` returns `"committed"` always.
- OCC `check(cur)` returns `"committed"` when `cur.Version == expected`, else `"conflict"`.
- Reads never touch the WAL or dedup table.
- **Import direction: store imports wal.** The wal package is self-contained (no store import) and exposes a replay API that returns a stream of decoded `(key, value, version, requestId)` entries. On startup, `cmd/storage` opens the WAL, iterates replay entries, and rebuilds both the in-memory store and the dedup table by calling store setters. The store never calls wal during steady-state reads.

### Changes to `cmd/storage`

- At startup, before serving:
  1. Create `--data-dir` if missing. Write-check it (create and delete a probe file) before opening the WAL — a permission error here is a clearer failure than one 2 seconds into replay.
  2. **Fresh-data-dir detection.** If both `EPOCH` and WAL are missing → log WARN `empty data-dir, starting fresh` (so an accidental typo in `--data-dir` is visible). If exactly ONE exists → refuse to start with a clear error (half-wiped state is corruption, not a fresh install).
  3. `wal.Open(dataDir, fsyncEnabled)` creates/opens the WAL, takes the flock.
  4. Replay: read every record, rebuild the in-memory store and dedup table. Replay keeps a `map[string]uint64` of the latest version seen per key. Error conditions (ALL hard-fail with a clear byte-offset message):
     - mid-log torn record (bad length, bad crc, or length over 16 MiB).
     - duplicate `requestId` with a different `(key, value)` payload.
     - For some key K and some record whose `key == K`, `record.version != lastSeen[K] + 1` (per-key strict monotone, starting at 1). Records for different keys interleave freely; the monotone check is per key.
     - A torn trailing record is truncated and the WAL is reopened for append (NOT a hard fail).
  5. `wal.BumpEpoch()` reads EPOCH (or writes `1` if missing), adds 1, writes-fsyncs-renames.
  6. Start the HTTP server.
- `--fsync=true|false`, default `true`. Threads through to `wal.Manager`.
- `/healthz` reports the real epoch (uint32). Existing clients only check `strategy` at startup (§2.2), so the wire change from hardcoded 1 to a real value is safe; mock keeps reporting `epoch: 1` per §7.
- On SIGTERM the existing graceful-shutdown path closes the WAL (defer). A clean-restart test asserts zero-record replay after a clean shutdown.

### New tool `tools/waldump`

```
go run ./tools/waldump <path-to-wal>
```

Thin: imports `internal/wal` and loops `wal.DecodeNext`, prints one JSON object per committed record in file order in the §8 format (NOT §5 — §5 is the agent-side event log, §8 is this). Torn final record: skip silently (matches replay). Mid-log corruption: non-zero exit with the byte offset. Safe to run against a live WAL (read-only), but a half-written trailer may show up; the tool's `--help` suggests `cp` first for a consistent view.

### Changes to `docs/api.md`

- Fill §8 (WAL dump format) with the exact field list the plan commits to (key, value, version, requestId, result, fencingGeneration), with `fencingGeneration: null` for baseline/OCC and a uint64 for locking.
- Fill §9 (Recovery boundary): "process crash with surviving local disk only; disk loss and network partitions are out of scope."
- §1.10 already says dedup runs BEFORE version/lease check — no change, we're implementing it.
- §4 `cass_wal_fsync_duration_seconds` is already listed; wire it up in `internal/wal/metrics.go`.

### Changes to `pkg/client`

- Update the `classifyTransportErr` comment at pkg/client/client.go:20 to say Unknown is now resolvable by same-requestId retry (dedup is live). No code change.

## Testing matrix

All race-enabled, `go test -race`. Mapped to issue #4 acceptance plus gaps the review surfaced.

### Issue #4 acceptance

1. **Dedup same requestId** — commit, resend, assert version unchanged and same recorded result.
2. **OCC dedup across competing writer** — commit at v=3, another writer bumps to v=4, resend first requestId → `committed`/v=3, not `conflict`.
3. **Locking dedup** — `t.Skip("locking lands in #7")` placeholder.
4. **Crash recovery, 1000 writes** — spawn storage subprocess via `exec.Command`, hammer 1000 commits, call `cmd.Process.Kill()` (SIGKILL on Unix), wait, restart with the same data-dir. Assert every key/version and that a resent requestId from before the crash still deduplicates. `-count=1` and a unique tmpdir per test. No `os.Exit` in the child (it would run unwanted defers).
5. **Torn trailing record** — hand-append half a record, restart, assert clean start and the torn bytes were truncated.
6. **Benchmark note** — commit latency with `--fsync=true` vs `false`. **Pinned to Linux** (bare EC2 host from #12 or a Linux VM); macOS Docker fsync via VirtioFS is not representative and would mislead the paper. Document the host and kernel in the PR body alongside the p50/p99 numbers. Also report end-to-end wall-clock of the lost-update demo under both settings; the demo prints no timing today, so bracket the two `run` calls in `scripts/demo_cluster.sh` with `time` (or a new `--timing` flag on `cmd/clusterdemo` that prints wall-clock to stderr).
7. **`tools/waldump` output** — commit N known writes, run `waldump` against the file, assert the output matches the acknowledged commits exactly.

### Added by review

8. **Mid-log corruption refuses startup** — hand-corrupt a middle record, assert startup refuses with a byte offset (negative test; proves we don't silently drop writes).
9. **Reused-requestId-different-payload** — commit baseline put with reqId R, key "k", value "1". Then resend with same reqId R, same key "k", but value "2". Assert HTTP 400 and the §1.1 error body `{"error":"requestId reused with a different request"}`. Same key but same value is NOT this error (covered by test 17); same reqId with a different key is.
10. **fsync off** — tests 1, 2, 5, 8 also run with `--fsync=false`. Durability changes; semantics don't.
11. **Epoch bump** — restart N times, assert `/healthz` epoch strictly increases and matches the EPOCH file byte-for-byte.
12. **Stale EPOCH.tmp cleanup** — pre-create `EPOCH.tmp` with garbage, start, assert tmp is removed and EPOCH is unchanged.
13. **Fresh-data-dir detection** — (a) no EPOCH, no WAL → start cleanly with WARN; (b) EPOCH present, WAL missing → refuse; (c) WAL present, EPOCH missing → refuse.
14. **Clean shutdown, zero-replay** — start, commit, send SIGTERM, restart, assert replay sees exactly the committed records and no truncation.
15. **Startup replay time bound** — write 100k records, measure replay time, assert <2s. Catches an accidental O(n²) in the replayer.
16. **Multi-node crash** — against the 3-node cluster from #3: run clusterdemo for a few seconds, then SIGKILL one node. Assert (a) requests for keys owned by the two surviving nodes continue to succeed, (b) requests for keys owned by the dead node return `client.Retryable` (not `Unknown`, not `Bug`), (c) after restarting the dead node, replay rebuilds its store and dedup table, (d) its `/healthz` epoch is exactly 1 greater than before the crash, (e) a client's resent requestId from before the crash still deduplicates. The clusterdemo already has transport-retry budgets; we may need to raise `maxTransport` for the window where the dead node is offline.
17. **Reused requestId with same (key, value)** — same commit retried; gets original result, not re-applied, no double-version-bump.

## Scope boundaries (per issue #4 "out of scope")

- No log compaction / snapshots / segmentation. One file, grows unbounded.
- No dedup-table eviction. Entries live in memory forever.
- **Dedup table sizing (honest numbers).** ~230 B per entry (JSON payload ~150 B + map overhead ~80 B). 3 nodes × ~200 commits/s × 3600 s ≈ 2.16 M records/hour/node → **~500 MiB RAM/hour/node** at demo load. A 1-hour benchmark is survivable on a laptop; longer soak runs will OOM. Flag `eviction needed before N entries` as follow-up.
- **WAL file sizing.** ~200 B per record on disk → **~400 MiB/hour/node** at demo load. Fine for the 1-hour demo; call it out so nobody is surprised at a 2 GiB file after an overnight run.
- No replication, no cross-node consistency.
- No group-commit batching (coalescing fsyncs across concurrent writers). Known throughput ceiling; the global WAL mutex serializes fsync across all keys and 50 concurrent OCC agents will queue. Mention in the benchmark note; add to follow-up list if numbers look bad.

## Resolved design questions

1. **Payload codec: JSON.** Dead simple; `tools/waldump` prints it straight; experiment scale doesn't need CBOR.
2. **Dedup state during replay:** build in memory as we replay; same table serves the running node. No separate persistence.
3. **One WAL file, not segmented.** Issue scope.
4. **Checksum: CRC32C** (Castagnoli), hardware-accelerated, in stdlib.
5. **File lock: `syscall.Flock(LOCK_EX|LOCK_NB)`** on the WAL fd. POSIX; released on process death.
6. **Epoch width: `uint32`** everywhere (disk, API, healthz), matching frozen §6.
7. **`fencingGeneration` encoding: `null`** for baseline/OCC, real `uint64` for locking. Match §8 example.
8. **`tools/waldump` imports `internal/wal`.** No duplicated decoder.
9. **pkg/client:** comment-only update; no API change.

## Open design questions

None left. Group-commit is a known follow-up; measured in the benchmark note. If the first run on Linux shows the single-fsync-per-commit is the bottleneck, we add it in a separate issue, not here.

## Rough order of work

1. `internal/wal/record.go` + `record_test.go` — the format, encode/decode, torn/cap tests.
2. `internal/wal/epoch.go` + `epoch_test.go` — epoch file, tmp-crash recovery, dir-fsync.
3. `internal/wal/log.go` + `log_test.go` — append, fsync, replay, torn-trailing, mid-log-hard-fail, flock.
4. `internal/wal/wal.go` + `wal_test.go` — Manager with dedup table; `Commit(check)` collapsing; `ErrReusedRequest`.
5. `internal/wal/metrics.go` — `cass_wal_fsync_duration_seconds`.
6. Wire into `internal/store` and `cmd/storage` (fresh-dir detection, write-check, flock, BumpEpoch, graceful close).
7. Crash-recovery subprocess test; stale EPOCH.tmp test; fresh-dir-detection tests.
8. Reused-requestId-different-payload test.
9. 3-node crash test against clusterdemo.
10. `tools/waldump`.
11. docs/api.md §8 and §9.
12. Benchmark note (Linux host). Commit, PR.

Branch: `4-wal-dedup`.
