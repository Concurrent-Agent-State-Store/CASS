# Checker test cases

Each dir is one case run by `TestCases` in `../checker_test.go`, which holds the expected exit code and check statuses. History files are `history-r1-<clientId>.jsonl`; dumps are `wal-*.jsonl`. Every case uses the counter workload under OCC unless it says otherwise.

| Dir | What it holds | Expected |
|---|---|---|
| `correct` | Two clients, three commits on two keys, one conflict, with a dump | pass, with and without the dump |
| `lost-update` | Baseline: two transactions both read v0 and both commit | fail: serial order, lost updates |
| `duplicate-apply` | One `requestId` applied twice in the dump | fail: duplicate application |
| `stale-generation` | Locking, generation goes down; `wal-gen` has it in the dump, `wal-no-gen` only in the histories | fail: fencing, either way |
| `locking-ok` | Locking with generations near 2^64 | pass |
| `unknown` | One `commit_unknown`; `wal-committed` has the write, `wal-not-committed` does not | pass, with a note for each |
| `unknown-retry-wrong` | Retry told `conflict` but the dump has the write | fail: agents saw the truth |
| `two-answers` | One `requestId` told committed and conflict | fail: agents saw the truth |
| `truncated` | History cut off in the middle of its last line | pass, truncated line noted |
| `unlogged-commit` | `commit_invoke` then nothing (agent died), write in the dump | pass, unlogged commit noted |
| `ack-missing` | `commit_ok` whose write is not in the dump | fail: agents saw the truth |
| `wrong-increment` | Locking: an agent read 1 and proposed 5 | fail: +1, lost updates |
| `final-disagrees` | `final_state` value differs from the dump | fail: final state |
| `final-above-dump` | `final_state` version above the dump's last | fail: final state |
| `final-before-last-commit` | No dump; the last `final_state` comes before the last commit | pass, lost updates skipped |
| `fallback-gap` | No dump; an unknown attempt fills the gap | pass |
| `fallback-unexplained` | No dump; a gap nothing can fill | fail: chain is whole |
| `wal-out-of-order` | Dump lines for a key not in version order | fail: chain is whole |
| `serial-broken` | One key per serial-order rule (stale read version, wrong read value, written value not the proposed one) | fail: serial order, three times |
| `shards` | Two nodes, only node-1's dump; `wal-node-1-misrouted` holds a key owned by node-2 | pass with a fallback note; misrouted fails |
| `run-names` | Runs `r1` and `r1-x` in one dir | `--run r1` reads one file |
| `llm` | The two real runs from PR #18 | baseline fails, OCC passes |

To add a case: copy the closest dir, edit the lines (every line needs all 19 fields, see docs/api.md section 5), and add a row to `TestCases`. Small one-off inputs can instead be built in Go with `line()` and `attemptFields()` in `checker_test.go`, as `TestReviewFindings` does.
