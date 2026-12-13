#!/usr/bin/env bash
# Local target for tools/sweep (issue #12): three storage nodes on
# 127.0.0.1:8081-8083 from config/shards.local.json, data under
# /tmp/cass-sweep-local. The EC2 target (deploy/ec2/target_ec2.sh) has the
# same commands; see docs/plan-12-experiments.md.
#
# Usage: BIN=<dir with storage and waldump> target_local.sh <command>
#   describe          print the instance type ("local")
#   reset STRATEGY    stop, empty the data dirs, start 3 nodes, wait for epoch 1
#   metrics DIR       save each node's /metrics as DIR/metrics-<node>.txt
#   dump-wals DIR     stop the nodes, write DIR/wal-<node>.jsonl, move DIR/<node>.log there
#   stop              stop the nodes
#
# Only ever stops processes it started (their pids are in $STATE/pids).
# Works with the bash 3.2 that ships with macOS.
set -u
cd "$(dirname "$0")/../.." || exit 2

STATE=/tmp/cass-sweep-local
PIDS="$STATE/pids"
MAP=config/shards.local.json
NODES="node-1 node-2 node-3"

port_of() { echo $((8080 + ${1#node-})); }

# A port is busy if something accepts a connection on it.
port_busy() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }

need_bin() {
  if [[ -z "${BIN:-}" || ! -x "$BIN/$1" ]]; then
    echo "target_local: BIN must point at a folder with $1" >&2
    exit 2
  fi
}

# stop_nodes: SIGTERM the nodes we started and wait up to 10 s each. A pid
# whose process is no longer our storage binary is skipped, so a reused pid
# is never killed.
stop_nodes() {
  [[ -f "$PIDS" ]] || return 0
  local pid n
  while read -r pid; do
    if ps -p "$pid" -o command= 2>/dev/null | grep -q '/storage '; then
      kill "$pid" 2>/dev/null
      for n in $(seq 100); do
        kill -0 "$pid" 2>/dev/null || break
        sleep 0.1
      done
      kill -9 "$pid" 2>/dev/null
    fi
  done <"$PIDS"
  rm -f "$PIDS"
}

reset() {
  local strategy=${1:-}
  case "$strategy" in baseline|occ|locking) ;; *) echo "target_local: reset needs baseline, occ or locking" >&2; exit 2 ;; esac
  need_bin storage
  stop_nodes
  local id port n health
  for id in $NODES; do
    port=$(port_of "$id")
    if port_busy "$port"; then
      echo "target_local: port $port is in use by something this script did not start" >&2
      exit 1
    fi
  done
  rm -rf "${STATE:?}/data"
  mkdir -p "$STATE/data"
  for id in $NODES; do
    "$BIN/storage" --strategy "$strategy" --node-id "$id" --port "$(port_of "$id")" \
      --shards "$MAP" --data-dir "$STATE/data/$id" >"$STATE/$id.log" 2>&1 &
    echo $! >>"$PIDS"
  done
  for id in $NODES; do
    port=$(port_of "$id")
    health=""
    for n in $(seq 100); do
      health=$(curl -sf "http://127.0.0.1:$port/healthz" 2>/dev/null) && break
      sleep 0.1
    done
    # Fresh data dirs, so every node must come up with epoch 1 and the
    # strategy asked for. Anything else means old state leaked in.
    if [[ "$health" != *"\"strategy\":\"$strategy\""* || "$health" != *'"epoch":1}'* ]]; then
      echo "target_local: $id is not a fresh $strategy node: '$health'" >&2
      tail -n 5 "$STATE/$id.log" >&2
      exit 1
    fi
  done
  echo "reset: 3 fresh $strategy nodes"
}

metrics() {
  local dir=${1:?metrics needs a folder} id
  for id in $NODES; do
    curl -sf "http://127.0.0.1:$(port_of "$id")/metrics" >"$dir/metrics-$id.txt" ||
      { echo "target_local: no /metrics from $id" >&2; exit 1; }
  done
}

dump_wals() {
  local dir=${1:?dump-wals needs a folder} id
  need_bin waldump
  stop_nodes
  for id in $NODES; do
    "$BIN/waldump" "$STATE/data/$id/WAL" >"$dir/wal-$id.jsonl" ||
      { echo "target_local: waldump $id failed" >&2; exit 1; }
    [[ -f "$STATE/$id.log" ]] && mv "$STATE/$id.log" "$dir/$id.log"
  done
}

case "${1:-}" in
  describe) echo local ;;
  reset) reset "${2:-}" ;;
  metrics) metrics "${2:-}" ;;
  dump-wals) dump_wals "${2:-}" ;;
  stop) stop_nodes ;;
  *) echo "usage: target_local.sh describe|reset STRATEGY|metrics DIR|dump-wals DIR|stop" >&2; exit 2 ;;
esac
