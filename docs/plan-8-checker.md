# Issue #8: history-based correctness checker

Goal: given the history files of one run and the WAL dump of every node, say PASS, FAIL or SKIP for each correctness check, with counts. Baseline must fail "no lost updates". OCC and locking must pass every check.

The checker claims single-key correctness only. Write skew and other multi-key anomalies are out of scope (docs/api.md 1.5). Timestamps are never used: order comes from versions and from the order of lines in one file.

## Inputs

| Input | Format | Source |
|---|---|---|
| History files | JSON lines, `history-<run>-<clientId>.jsonl`, docs/api.md section 5, Go type `api.Event` | Workload generator (#5), LLM client (#10) |
| WAL dumps (optional) | JSON lines, docs/api.md section 8, Go type `api.WALEntry` | `tools/waldump` (#4), one file per node |
| Shard map (optional) | docs/api.md 7.1 | `config/shards.*.json` |

Ground truth: when dumps are given, committed writes and final values come from the dumps. Histories supply what each agent read and was told. `final_state` events are a cross-check. Without dumps, committed writes come from `commit_ok` events and the final value from `final_state`.

## Command line

```
checker [flags] <history file or dir>...
  --run NAME        in a dir, read only history-NAME-<hex clientId>.jsonl
  --wal [NODE=]FILE WAL dump, repeatable
  --shards FILE     shard map; with it, each --wal must be NODE=FILE
  --validate-only   check the history format only, no correctness checks
  --json            print the report as JSON instead of text
```

Flags go before the files. Exit codes:

- 0: no check failed. Some checks may be SKIP; the header says how many.
- 1: a check failed. A line that is not valid fails the "input format" check, and the other checks still run on the valid lines.
- 2: the input could not be used at all: bad flag, no history files, a file that cannot be read, two files with the same clientId. With `--json`, stdout gets `{"pass": false, "error": "..."}`.

## Input format rules (check "input format"; `--validate-only` runs only this)

Each line:

- Exactly the field names of section 5 (19 for events, 6 for dump lines), exact case, each once, nothing after the object.
- Not null: `ts`, `event`, `strategy`, `key` and the four durations in events; everything but `fencingGeneration` in dump lines. A dump line's `result` is `committed`, its `requestId` is not empty and its key passes `api.ValidKey`.
- A last line with no newline that stops in the middle of an object was cut off by a crash: it is skipped and reported, not failed. Any other bad line (BOM, blank line, two objects on a line, a complete object with a bad field) fails the check.

Each event, in file order:

- `event` is one of the 13 names in 5.2. `strategy` is `baseline`, `occ` or `locking`, and the same in every event of the run.
- `key` passes `api.ValidKey`.
- The four durations are 0 to 2^40 ms. `waitMs` and `unavailableMs` are 0 except on `txn_done` and `txn_abandoned`.
- IDs (section 3): `txnId` is `<clientId>-t<n>`, `agentId` is `<clientId>-agent-<n>`, `attemptId` is `<txnId>-a<n>`, `requestId` is `<attemptId>-c`. The `clientId` matches the file name. Every event except `final_state` has `txnId` and `agentId`.
- Fields that must be set:
  - `read_ok`, `final_state`: `readValue`, `readVersion`
  - `commit_invoke`: `attemptId`, `requestId`, `readValue`, `readVersion`, `proposedValue`, and under locking `leaseId` and `fencingGeneration` (the commit request needs both, so the agent has them)
  - `commit_unknown`: `attemptId`, `requestId`, `proposedValue`
  - `commit_ok`: as `commit_unknown`, plus `committedVersion` above 0 and `result` `committed`
  - `commit_conflict`: `requestId`, `result` `conflict`, OCC only
  - `commit_rejected`: `requestId`, `result` `rejected`
  - `lease_acquired`: locking only, `leaseId`, `fencingGeneration`, `result` `acquired`
  - `lease_held`: locking only, `result` `held`. `lease_expired`: locking only, `result` `expired`
- The read and lease fields are required on `commit_invoke` only. The outcomes may leave them out, since the outcome must come after its `commit_invoke` and the checker takes them from there. The workload generator leaves them out of `commit_ok` and `commit_unknown`; the Python agent repeats them. Either is accepted.
- On any event, a `readValue` other than `""` at `readVersion` 0 is invalid.
- `txn_done` may carry `result` and `committedVersion`, as the workload generator does. If set, `result` must be `committed` and `committedVersion` must equal the `committedVersion` of that transaction's `commit_ok`.
- `txn_abandoned` may carry a reason in `result` (the workload generator writes things like `agent crashed`). It is not a server answer and the checker ignores it.
- Fields that must be null where they do not apply: `committedVersion` except on `commit_ok` and `txn_done`; `result` on `read_invoke` and `final_state`; `leaseId` and `fencingGeneration` outside locking.
- A commit outcome comes after a `commit_invoke` with the same `requestId` in the same file.
- Every event with one `requestId` describes the same attempt: once a field (txn, attempt, agent, key, `readValue`, `readVersion`, `proposedValue`, `leaseId`, `fencingGeneration`) is set, later events keep that value.
- The run has at least one event.

## Correctness checks

The chain of a key is its committed writes ordered by version, `w1 .. wN`. A check that could judge nothing is SKIP, never PASS.

1. **Chain is whole.** Versions are exactly 1..N with no gap or repeat. Dump lines for a key are in version order and, without `--shards`, in one dump. A version above the number of lines (or attempts, without a dump) fails at once, so a bad version cannot grow the chain to 2^64 entries.
2. **No duplicate application.** No `requestId` appears twice in the chains of all keys.
3. **Serial order exists.** For every write `wv` whose attempt is in the histories: its `readVersion` is `v-1`, its `readValue` equals the value of `w(v-1)` (`""` for v = 1), and its `proposedValue` equals the written value.
4. **No lost updates (counter).** The final value equals N. Values are canonical decimal strings, `""` counts as 0. Skipped for a key whose last version is unknown (no dump, and no `final_state` at or after the last commit).
5. **Each write is +1 (counter).** For each write with history, `proposedValue = readValue + 1`.
6. **Fencing never goes back (locking only).** Along the chain the generation never decreases. It comes from the dump if set, else from the attempt's commit events. Writes with no generation anywhere are reported as a note.
7. **Agents saw the truth.** For every `requestId` that reached a commit:
   - Told `committed`: the chain has it with the same key, version and value.
   - Told `conflict` or `rejected`: the chain does not have it.
   - Never told two different things (the same answer twice is fine).
   - No answer, no `commit_unknown`, and the transaction logged more events afterwards: the agent gave up before sending (an agent logs `commit_unknown` as soon as a send may have reached the node), so the chain must not have it.
8. **Final state agrees.** Every `final_state` equals the chain at its own version, since machines may write it at different times. It fails if its version is above N, or below a version the same file saw committed or read earlier on that key (an acknowledged write was lost).
9. **Writes belong to their node** (only with `--shards`). Every dump line's key is owned by that dump's node.

### Reported, not failures

- **Unlogged commit:** a chain write whose attempt has a `commit_invoke` and nothing after it (the agent died, or its file was cut off).
- **Unknown resolved:** a `commit_unknown` with no later answer, resolved as committed if it is in the chain, else as not committed.
- **Write with no history:** a chain write whose `requestId` is in no history (a file is missing, or the agent died before writing). The checker cannot tell a missing file from a crash, so this stays a note.
- **Truncated lines** skipped, with file and line.
- **Keys checked without a dump:** with `--shards`, keys whose node's dump was not given.
- **Locking writes with no fencing generation.**

## Fallback when a key has no dump

Used for every key when no `--wal` is given, and with `--shards` for keys whose node has no dump.

- Known writes: `commit_ok` events. Two `requestId`s claiming one version fail check 1.
- N is the highest `final_state` version if it is at or after the highest known version; otherwise N is the highest known version and check 4 is skipped.
- Each missing version v must be filled by a different attempt that has a `commit_invoke`, no answer, and either a `commit_unknown` or no later events. Under OCC and locking only an attempt that read `v-1` can fill v. Under baseline one that read `v-1` is tried first, then any. Among those, one whose `proposedValue` matches what the histories say v holds is preferred, then the earliest in the files. Filled writes are marked as assumed in the notes.
- A version no attempt can fill fails check 1.

## Report

Text by default, JSON with `--json`. Each check has a stable `id` for scripts, a name, a status, a failure count, up to 10 examples, and the reasons it skipped keys. Counts: committed, conflicts, rejected, unknown (requestIds that did not get an answer on the first try, so were retried), unknownAnswered (of those, answered by a retry), done, abandoned, and total `wastedMs`, `waitMs`, `unavailableMs`. `wastedMs` is summed over all events except `txn_done`: docs/api.md sets it on attempts that end without committing, and the workload generator repeats the transaction's total on `txn_done`, which would count it twice. `waitMs` and `unavailableMs` are summed over `txn_done` and `txn_abandoned`. `--validate-only` prints no counts.

## Edge cases and where they are tested

Each case below is in `tools/checker/testdata` (see its README) or built inside `checker_test.go`.

Input files: no files or `--run` matching nothing (exit 2); same clientId in two files (exit 2); an empty file next to others (fine) or alone (fails); a cut-off last line (note); CRLF (fine); wrong case, duplicate, unknown, missing or null field (fails); uint64 values near 2^64 read exactly; run name that is a prefix of another (not mixed in); same file passed twice (read once).

WAL dumps: same key in two dumps without `--shards` (check 1); same `requestId` twice (check 2); `result` other than committed, null value, empty `requestId` (input format); versions out of order or with a gap (check 1).

Histories: unknown then committed or not committed; retry answered wrong; two different answers; the same `commit_ok` twice; gave up without unknown but applied; `final_state` before the last commit (check 4 skipped); `final_state` below a version the file saw (check 8); `commit_ok` with a null or zero version (input format, no crash); baseline gaps with `requestId`s that sort differently from program order (`t10` before `t2`).

## Testdata

The two real LLM runs from PR #18 (baseline fails, OCC passes) are end-to-end cases. A generated 100,000-event OCC history (17,000 transactions, each losing one race) must pass in under a minute; it takes about a second without `-race`.

## Not in this PR

- Running against a real #5 workload with dumps: needs #4 and #5 on main. The flags already take everything that run will produce.
- General serializability for arbitrary operations (out of scope in #8).
