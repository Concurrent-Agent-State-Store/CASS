# LLM agent client

Real-LLM agents for CASS (issue #10). Each agent loops: read a shared counter, ask a model for the next value with a short reasoning step, commit through the chosen strategy, repeat. The client shows that the lost update happens with real agents, measures real think times to feed the synthetic sweeps (`--think-file` in the workload generator), and gives a live demo.

It uses only the HTTP API in [`docs/api.md`](../../docs/api.md), so it runs against the mock server or a real cluster. It supports `baseline` and `occ`. Locking and MCP are out of scope: `--strategy locking` exits with an error.

Standard library only. Python 3.9 or newer, no `pip install`.

## Quick start

You need two things running: a CASS node (the mock server is enough) and an OpenAI-compatible model endpoint.

```bash
# 1. Model endpoint. Local Ollama is the default (http://localhost:11434/v1).
ollama pull qwen2.5:1.5b
OLLAMA_NUM_PARALLEL=5 ollama serve      # let all agents call the model at once

# 2. Mock server, in another terminal, from the repo root. Start a fresh one for each run.
go run ./cmd/mockserver --strategy occ --port 18080

# 3. Agents, one command.
python3 agents/llm/run.py --strategy occ --nodes http://localhost:18080 --agents 3 --out-dir llm-out
```

Use `--strategy baseline` with a mock started as `--strategy baseline` to see lost updates. A node whose strategy differs from `--strategy` makes the client refuse to run (`GET /healthz` startup check, docs/api.md 2.2).

Example output of a baseline run (3 agents, 1 key, 15 transactions each):

```
committed txns: 45, conflicts: 0, abandoned: 0, model calls: 45 of 200
  k0: final value 15 (version 45), committed txns 45
think time over 45 model calls:
  min    123 ms
  p50    189 ms
  p95    218 ms
  max    219 ms
```

The counter should read 45 after 45 committed increments. It reads 15 because the other 30 updates were overwritten. Under `occ` the same run ends with `final value 45 (version 45)` and reports the conflicts it caught.

### Other models and API keys

Any OpenAI-compatible `POST {llm-url}/chat/completions` works. The API key is read from the `LLM_API_KEY` environment variable and sent as `Authorization: Bearer ...` only when it is set. It is never a command-line flag and never written to the history, the think-time file, the output or an error message. Redirects from the model endpoint are not followed, so the key only ever goes to the `--llm-url` host. Do not commit it.

```bash
LLM_API_KEY=... python3 agents/llm/run.py --strategy occ --nodes http://localhost:18080 \
    --llm-url https://api.example.com/v1 --model some-cheap-model
```

`--max-calls` (default 200) is a hard cap on model calls for the whole run, shared by all agents. When it is reached, agents stop; a transaction that still needs a model call is logged as `txn_abandoned`.

## Options

| Flag | Default | Meaning |
|---|---|---|
| `--strategy` | required | `baseline` or `occ` |
| `--nodes` | `http://localhost:8080` | Comma-separated node addresses. Any node works; a 421 is followed to the address in its `X-Owner` header. |
| `--agents` | 3 | 1 to 5 agents, one thread each |
| `--keys` | `k0` | Comma-separated keys. Each transaction picks one at random. Use one key to force contention. |
| `--txns-per-agent` | 20 | Transactions each agent runs before stopping |
| `--max-calls` | 200 | Hard cap on model calls for the run |
| `--llm-url` | `http://localhost:11434/v1` | OpenAI-compatible base URL |
| `--model` | `qwen2.5:1.5b` | Model name sent to the endpoint |
| `--run` | `llm-<strategy>` | Run name, the `<run>` in the history file name (letters, digits, `.`, `_`, `-`) |
| `--out-dir` | `llm-out` | Where the output files go |
| `--retry-timeout` | 60 | Seconds to keep retrying an unreachable node or an unknown commit before giving up the transaction |
| `--llm-timeout` | 120 | Seconds to wait for one model call |

Ctrl-C asks the agents to stop after their current transaction; in-flight transactions finish and `final_state` is still written.

## Output

`--out-dir` receives:

- `history-<run>-<clientId>.jsonl` (docs/api.md section 5): one JSON event per line. Every line carries every field. `thinkMs` is the measured latency of the model call. All agents of one process write to this one file; `<run>` is `--run` and `<clientId>` is the random 8-hex-character prefix of every ID in it.
- `think-times.json`: a JSON list of milliseconds, one per completed model call, in the order they finished. This is the `--think-file` format.

At the end the client prints the number of committed transactions, conflicts, abandoned transactions and model calls, then each key's final value and version next to the number of transactions that committed on it, then min, p50, p95 and max think time (nearest-rank percentiles).

The runs used as evidence are in [`results/llm/baseline`](../../results/llm/baseline) (`--run llm-baseline`) and [`results/llm/occ`](../../results/llm/occ) (`--run llm-occ`).

## How a transaction works

1. `GET /kv/{key}` gives `readValue` and `readVersion`. A missing key reads as `""`, which counts as 0.
2. The model gets the current value and is asked for a one or two sentence reasoning step and a last line `ANSWER: <integer>`. The wall-clock time of this call is the think time.
3. The model output is untrusted. The text after the last `ANSWER:` (or the last line if there is none) must be exactly the decimal string of `readValue + 1`. Anything else, such as `7`, `six`, `6.0`, `06` or no answer, is **not committed**: the client logs `txn_abandoned` with the bad answer in `proposedValue` (cut to 200 characters) and moves on, so histories stay checkable.
4. The commit goes out: `put` under `baseline`, `commit-occ` with `expectedVersion = readVersion` under `occ`. The `requestId` is `<clientId>-t<n>-a<n>-c`.
5. On `committed` the client logs `commit_ok` then `txn_done`. On an OCC `conflict` it logs `commit_conflict` (with `wastedMs` equal to the think time) and starts a new attempt: re-read, ask the model again.

How failures are handled (docs/api.md 2.1):

| What happened | What the agent does |
|---|---|
| 200 | Reads `result` |
| 400, other 4xx, or an unexpected `result` | Bug. The transaction is logged `txn_abandoned`, the agent stops, and the run exits with status 1 |
| 421 | Resends to the node in `X-Owner` (at most 3 hops) |
| Connection refused before the request was sent | Retry with backoff, moving to the next node. The write cannot have happened |
| 5xx, timeout or dropped connection on a commit | Logs `commit_unknown` once, then retries the **same `requestId`** until the node answers. The server's deduplication returns the original result. The resolved outcome is logged as `commit_ok`, `commit_conflict` or `commit_rejected` |
| 5xx, timeout or dropped connection on a read | Retry with backoff |
| Retries last longer than `--retry-timeout` | `txn_abandoned`. `commit_unknown` stays the last commit event if a commit was in flight |
| Model endpoint error (HTTP error, timeout, malformed reply) | Fatal for that agent: `txn_abandoned`, agent stops, exit status 1. These calls are not added to `think-times.json` |

`unavailableMs` on `txn_done` and `txn_abandoned` is the time spent in those retries. `waitMs` is always 0 because baseline and OCC have no lease waits and no backoff between OCC attempts.

At the end, after every agent has finished its in-flight transaction, the client reads each key once and writes one `final_state` event per key.

## Tests

```bash
python3 -m unittest discover -s agents/llm
```

The tests use stub servers for the model and for CASS (status mapping, 421, unknown-commit retries, dropped connections), plus the real Go mock server for end-to-end runs. The Go-backed tests are skipped when `go` is not installed. They need no model, no network and no API key.
