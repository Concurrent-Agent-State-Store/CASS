#!/usr/bin/env bash
# Lost-update demo: N agents each read a counter, think briefly, and write
# value+1. Runs once under baseline (blind put) and once under OCC (retry on
# conflict) against a live storage node, then prints both final values.
#
# Usage: scripts/demo_lost_update.sh            (defaults: N=50 PORT=18090)
#        N=100 PORT=9000 scripts/demo_lost_update.sh
set -euo pipefail

N=${N:-50}
PORT=${PORT:-18090}
# A plain regex match: [[ $N -gt 0 ]] would evaluate N as arithmetic (1+1, 0x10).
[[ "$N" =~ ^[1-9][0-9]{0,3}$ ]] || { echo "N must be a whole number from 1 to 9999" >&2; exit 2; }
[[ "$PORT" =~ ^[1-9][0-9]{0,4}$ ]] && ((PORT <= 65535)) || { echo "PORT must be a number from 1 to 65535" >&2; exit 2; }
URL="http://localhost:${PORT}"
KEY=demo-counter

cd "$(dirname "$0")/.."
WORK=$(mktemp -d)
NODE_PID=""
# Background jobs in a script ignore Ctrl-C, so stop them here.
cleanup() {
  # bash 3.2 (macOS /bin/bash) exits with the trap's last status, so a failure
  # would exit 0; keep the status the script was exiting with.
  local rc=$? pid
  for pid in $(jobs -p); do
    [[ "$pid" == "$NODE_PID" ]] || kill "$pid" 2>/dev/null || true
  done
  if [[ -n "$NODE_PID" ]]; then kill "$NODE_PID" 2>/dev/null || true; fi
  wait 2>/dev/null || true
  rm -rf "$WORK"
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

go build -o "$WORK/storage" ./cmd/storage

# Each prints the field, or nothing if it is missing (-n with /p: no match, no output).
json_value()   { sed -nE 's/.*"value":"([^"]*)".*/\1/p'; }
json_version() { sed -nE 's/.*"version":([0-9]+).*/\1/p'; }
json_result()  { sed -nE 's/.*"result":"([^"]*)".*/\1/p'; }

CURL=(curl -sSf --max-time 10)
# Each OCC agent may retry roughly N times under heavy contention (worst case:
# every other agent commits first). 20 * N gives wide slack so a legit run
# never gives up while still stopping an infinite retry loop.
MAX_ATTEMPTS=$((N * 20))

# read_counter prints "value version", or fails if the node does not answer.
read_counter() {
  local body value
  body=$("${CURL[@]}" "$URL/kv/$KEY") || return 1
  value=$(json_value <<<"$body")
  echo "${value:-0} $(json_version <<<"$body")"
}

# read_or_die sets the caller's value and version; process substitution would
# hide a failed read from set -e, so check the result explicitly.
read_or_die() {
  local line
  line=$(read_counter) || { echo "agent $1: cannot read $KEY from $URL" >&2; exit 1; }
  read -r value version <<<"$line"
  [[ -n "$version" ]] || { echo "agent $1: bad read response" >&2; exit 1; }
}

baseline_agent() {
  local id=$1 value version
  read_or_die "$id"
  sleep 0.05
  local result
  result=$("${CURL[@]}" -XPOST "$URL/kv/$KEY/put" \
    -d "{\"value\":\"$((value + 1))\",\"requestId\":\"demo-$$-t$id-a1-c\"}" | json_result)
  [[ "$result" == committed ]] || { echo "agent $id: put answered '$result'" >&2; return 1; }
}

occ_agent() {
  local id=$1 attempt=0 value version result
  while ((attempt < MAX_ATTEMPTS)); do
    attempt=$((attempt + 1))
    read_or_die "$id"
    sleep 0.05
    result=$("${CURL[@]}" -XPOST "$URL/kv/$KEY/commit-occ" \
      -d "{\"expectedVersion\":$version,\"value\":\"$((value + 1))\",\"requestId\":\"demo-$$-t$id-a$attempt-c\"}" | json_result)
    [[ "$result" == committed ]] && return
    [[ "$result" == conflict ]] || { echo "agent $id: unexpected result '$result'" >&2; return 1; }
  done
  echo "agent $id: no commit after $MAX_ATTEMPTS attempts" >&2
  return 1
}

# node_died prints the node's log and exits if it is no longer running.
node_died() {
  local mode=$1 when=$2
  kill -0 "$NODE_PID" 2>/dev/null && return 0
  echo "$mode: storage node exited $when. Last lines of its log:" >&2
  tail -n 20 "$WORK/$mode.log" >&2
  exit 1
}

run_mode() {
  local mode=$1 agent=$2 i
  local node_id="demo-$$-$mode" health=""
  "$WORK/storage" --strategy "$mode" --port "$PORT" --node-id "$node_id" >"$WORK/$mode.log" 2>&1 &
  NODE_PID=$!
  for i in $(seq 50); do
    health=$(curl -sf --max-time 1 "$URL/healthz" 2>/dev/null) && break
    sleep 0.1
  done
  # The node we just started must still be running (a taken port makes it
  # exit) and must be the one answering (not another server on the port).
  node_died "$mode" "on startup (is port $PORT already in use?)"
  if [[ -z "$health" ]]; then
    echo "$mode: storage node never answered $URL/healthz. Last lines of its log:" >&2
    tail -n 20 "$WORK/$mode.log" >&2
    exit 1
  fi
  if [[ "$health" != *"\"nodeId\":\"$node_id\""* || "$health" != *"\"strategy\":\"$mode\""* ]]; then
    echo "$mode: port $PORT is answered by another server, not the node just started: $health" >&2
    exit 1
  fi

  # Agent errors go to a file, shown only if an agent fails, so an interrupted
  # run does not print errors from agents caught mid-request.
  local pids=() pid failed=0 agent_log="$WORK/$mode.agents.log"
  for i in $(seq "$N"); do
    "$agent" "$i" 2>>"$agent_log" &
    pids+=($!)
  done
  for pid in "${pids[@]}"; do wait "$pid" || failed=$((failed + 1)); done
  node_died "$mode" "during the run"
  if ((failed > 0)); then
    echo "$mode: $failed of $N agents failed. First errors:" >&2
    head -n 20 "$agent_log" >&2
    exit 1
  fi

  local line value version
  line=$(read_counter) || { echo "$mode: cannot read the final counter from $URL" >&2; exit 1; }
  read -r value version <<<"$line"
  printf '%-8s final counter = %3s   (%s agents, %s commits)\n' "$mode" "$value" "$N" "$version"

  kill "$NODE_PID" 2>/dev/null || node_died "$mode" "before shutdown"
  wait "$NODE_PID" 2>/dev/null || true
  NODE_PID=""
}

run_mode baseline baseline_agent
run_mode occ occ_agent
echo "Expected: baseline below $N (lost updates), occ exactly $N."
echo
echo "For the 3-node cluster version of the same demo:"
echo "  scripts/demo_cluster.sh"

