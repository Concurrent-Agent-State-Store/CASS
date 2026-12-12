# Shared functions for the fault-injection scripts (issue #9). Sourced, not run.
#
# Each scenario script starts 3 local storage nodes from config/shards.local.json
# with fresh data directories, runs a short workload, injects its fault, stops
# the nodes, dumps their WALs, and runs the checker and faultstats. Everything
# lands in $OUT (results/faults/<time>/<scenario>-<strategy>/).
#
# Works with the bash 3.2 that ships with macOS: no associative arrays.

set -u

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
# Work from the repo root with relative paths, so the saved run configs and
# reports do not contain anyone's home directory.
cd "$ROOT" || exit 2
MAP=config/shards.local.json
PORTS=(8081 8082 8083)

# Small limits so a scenario takes seconds. The workload and the nodes get the
# same TTL, since the node caps every ttlMs at its own --lease-ttl.
TTL=${TTL:-2s}
MAX_LIFE=${MAX_LIFE:-8s}
AGENTS=${AGENTS:-5}
THINK=${THINK:-300ms}
METRICS_PORT=${METRICS_PORT:-9201} # not 9100, which Prometheus scrapes
RETRY_GAP=${RETRY_GAP:-2s}         # the workload's max backoff

NODE_PIDS=("" "" "")
WORK=""

now_ms() { python3 -c 'import time; print(int(time.time() * 1000))'; }

log() { echo "[$(date +%H:%M:%S)] $*"; }

# setup_run SCENARIO STRATEGY: makes $OUT and a temp dir for the data dirs, and
# builds the binaries once per batch (run_all.sh sets BIN so they are shared).
setup_run() {
  SCENARIO=$1
  STRATEGY=$2
  case "$STRATEGY" in occ|locking|baseline) ;; *) echo "strategy must be occ, locking or baseline" >&2; exit 2 ;; esac
  STAMP=${STAMP:-$(date -u +%Y%m%dT%H%M%SZ)}
  OUT="results/faults/$STAMP/$SCENARIO-$STRATEGY"
  RUN="$SCENARIO-$STRATEGY"
  mkdir -p "$OUT"
  WORK=$(mktemp -d)
  # Ctrl-C or kill must stop the script, not just run cleanup: a trap that
  # returns lets bash carry on with the next line. exit runs the EXIT trap.
  trap cleanup EXIT
  trap 'exit 130' INT TERM
  refuse_busy_ports
  if [[ -z "${BIN:-}" ]]; then
    BIN="$WORK/bin"
    build_binaries "$BIN"
  fi
  log "$RUN: results in $OUT"
}

build_binaries() {
  mkdir -p "$1"
  (cd "$ROOT" &&
    go build -o "$1/storage" ./cmd/storage &&
    go build -o "$1/workload" ./cmd/workload &&
    go build -o "$1/waldump" ./tools/waldump &&
    go build -o "$1/checker" ./tools/checker &&
    go build -o "$1/faultstats" ./tools/faultstats) || { echo "build failed" >&2; exit 2; }
}

# A port is busy if something accepts a connection on it. Uses bash's
# /dev/tcp, so it needs neither lsof nor nc. Never kills anything.
port_busy() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }

refuse_busy_ports() {
  local p
  for p in "${PORTS[@]}" "$METRICS_PORT"; do
    if port_busy "$p"; then
      echo "port $p is in use; stop whatever holds it (scripts/cluster_local.sh --stop if it is a cass node, or set METRICS_PORT)" >&2
      exit 2
    fi
  done
}

# start_node I [EXTRA FLAGS...]: node I (1 to 3) on port 808I with data dir
# $WORK/data-I. A restart reuses the same data dir.
start_node() {
  local i=$1
  shift
  "$BIN/storage" --strategy "$STRATEGY" --node-id "node-$i" --port "808$i" --shards "$MAP" \
    --data-dir "$WORK/data-$i" --lease-ttl "$TTL" --lease-max-lifetime "$MAX_LIFE" "$@" \
    >>"$OUT/node-$i.log" 2>&1 &
  NODE_PIDS[$((i - 1))]=$!
}

# wait_healthy PORT: up to 10 s for /healthz to answer 200.
wait_healthy() {
  local n
  for n in $(seq 200); do
    curl -sf "http://127.0.0.1:$1/healthz" >/dev/null 2>&1 && return 0
    sleep 0.05
  done
  echo "node on port $1 never became healthy" >&2
  return 1
}

start_cluster() {
  local i
  for i in 1 2 3; do start_node "$i" "$@"; done
  for i in 1 2 3; do wait_healthy "808$i" || exit 2; done
}

# kill_node I: SIGKILL, so the node gets no chance to clean up.
kill_node() {
  local pid=${NODE_PIDS[$(($1 - 1))]}
  kill -9 "$pid" 2>/dev/null
  wait "$pid" 2>/dev/null
  NODE_PIDS[$(($1 - 1))]=""
}

# stop_cluster: SIGTERM and wait, so every WAL is closed before it is dumped.
stop_cluster() {
  local i pid
  for i in 0 1 2; do
    pid=${NODE_PIDS[$i]}
    [[ -n "$pid" ]] || continue
    kill "$pid" 2>/dev/null
    wait "$pid" 2>/dev/null
    NODE_PIDS[$i]=""
  done
}

cleanup() {
  local pid
  for pid in "${NODE_PIDS[@]}" "${WORKLOAD_PID:-}"; do
    [[ -n "$pid" ]] && kill -9 "$pid" 2>/dev/null
  done
  [[ -n "$WORK" ]] && rm -rf "$WORK"
  WORK=""
}

# run_workload [EXTRA FLAGS...]: runs in the background; WORKLOAD_PID is set.
run_workload() {
  "$BIN/workload" --shards "$MAP" --strategy "$STRATEGY" --agents "$AGENTS" --think "$THINK" \
    --lease-ttl "$TTL" --run "$RUN" --out-dir "$OUT" --metrics-port "$METRICS_PORT" "$@" \
    >"$OUT/workload.log" 2>&1 &
  WORKLOAD_PID=$!
}

wait_workload() {
  wait "$WORKLOAD_PID"
  local code=$?
  WORKLOAD_PID=""
  if [[ $code -ne 0 ]]; then
    echo "workload exited $code, see $OUT/workload.log" >&2
    exit 2
  fi
}

dump_wals() {
  local i
  for i in 1 2 3; do
    "$BIN/waldump" "$WORK/data-$i/WAL" >"$OUT/wal-node-$i.jsonl" || { echo "waldump node-$i failed" >&2; exit 2; }
  done
}

# run_checker: the #8 checker against the histories and the 3 dumps.
# Sets CHECKER_CODE (0 pass, 1 a check failed, 2 bad input).
run_checker() {
  local wals=(--wal "node-1=$OUT/wal-node-1.jsonl" --wal "node-2=$OUT/wal-node-2.jsonl" --wal "node-3=$OUT/wal-node-3.jsonl")
  "$BIN/checker" --run "$RUN" --shards "$MAP" "${wals[@]}" "$OUT" >"$OUT/checker.txt" 2>&1
  CHECKER_CODE=$?
  "$BIN/checker" --json --run "$RUN" --shards "$MAP" "${wals[@]}" "$OUT" >"$OUT/checker.json" 2>/dev/null
}

# run_faultstats [FLAGS...]: sets FAULTSTATS_CODE.
run_faultstats() {
  "$BIN/faultstats" --run "$RUN" --lease-ttl "$TTL" --lease-max-lifetime "$MAX_LIFE" --retry-gap "$RETRY_GAP" "$@" "$OUT" \
    >"$OUT/faultstats.txt" 2>&1
  FAULTSTATS_CODE=$?
  "$BIN/faultstats" --json --run "$RUN" --lease-ttl "$TTL" --lease-max-lifetime "$MAX_LIFE" --retry-gap "$RETRY_GAP" "$@" "$OUT" \
    >"$OUT/faultstats.json" 2>/dev/null
}

# finish NOTE: prints the result, appends a row to summary.md, and exits.
# Baseline is expected to fail the checker (lost updates), so only OCC and
# locking need a checker pass. A checker that could not read its input (exit
# 2) fails every strategy, baseline too.
finish() {
  local note=$1 checker verdict code=0
  case $CHECKER_CODE in 0) checker=PASS ;; 1) checker=FAIL ;; *) checker=ERROR ;; esac
  if [[ $FAULTSTATS_CODE -ne 0 ]]; then
    code=1
  elif [[ $CHECKER_CODE -ge 2 ]] || [[ $CHECKER_CODE -ne 0 && "$STRATEGY" != baseline ]]; then
    code=1
  fi
  [[ $code -eq 0 ]] && verdict=PASS || verdict=FAIL
  local summary="$ROOT/results/faults/$STAMP/summary.md"
  if [[ ! -f "$summary" ]]; then
    printf '| scenario | strategy | checker | faultstats | result | measured |\n|---|---|---|---|---|---|\n' >"$summary"
  fi
  local fs
  [[ $FAULTSTATS_CODE -eq 0 ]] && fs=PASS || fs=FAIL
  printf '| %s | %s | %s | %s | %s | %s |\n' "$SCENARIO" "$STRATEGY" "$checker" "$fs" "$verdict" "$note" >>"$summary"
  log "$RUN: $verdict (checker $checker, faultstats $fs) $note"
  if [[ $code -ne 0 ]]; then
    sed 's/^/    /' "$OUT/faultstats.txt"
    grep -E '^(FAIL|PASS)' "$OUT/checker.txt" | sed 's/^/    /'
  fi
  exit $code
}

# json_field FILE EXPR: read one value from a JSON file with python3.
json_field() { python3 -I -c "import json,sys; d=json.load(open(sys.argv[1])); print($2)" "$1"; }
