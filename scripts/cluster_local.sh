#!/usr/bin/env bash
# Starts three storage nodes on 127.0.0.1:8081-8083 using config/shards.local.json.
# Useful for host-side testing without Docker. Logs land in /tmp/cass-local-*.log.
# Usage: scripts/cluster_local.sh [baseline|occ|locking]  start the cluster (default occ)
#        scripts/cluster_local.sh --stop              stop any running cluster
set -euo pipefail

cd "$(dirname "$0")/.."
PIDFILE=/tmp/cass-local.pids
LOCKDIR=/tmp/cass-local.lock
MAP=config/shards.local.json
PORTS=(8081 8082 8083)
WORK=""

# stop_cluster only touches pids this script started (recorded in $PIDFILE).
# It will NOT kill some unrelated process that happens to be listening on
# 8081-8083 — an earlier version did and silently killed whatever was there.
stop_cluster() {
  if [[ -f "$PIDFILE" ]]; then
    while read -r pid; do kill "$pid" 2>/dev/null || true; done <"$PIDFILE"
    rm -f "$PIDFILE"
  fi
  if [[ -n "$WORK" ]]; then
    rm -rf "$WORK"
    WORK=""
  fi
  rmdir "$LOCKDIR" 2>/dev/null || true
}

# refuse_if_busy exits 2 if any of our ports is already listening (some other
# process holds it). Caller decides whether to --stop first.
refuse_if_busy() {
  local busy=()
  for port in "${PORTS[@]}"; do
    if lsof -nP -iTCP:$port -sTCP:LISTEN -t >/dev/null 2>&1; then
      busy+=("$port")
    fi
  done
  if ((${#busy[@]} > 0)); then
    echo "port(s) in use by another process: ${busy[*]}" >&2
    echo "stop them yourself, or run '$0 --stop' first if they are leftover cass nodes." >&2
    exit 2
  fi
}

if [[ "${1:-}" == "--stop" ]]; then
  stop_cluster
  echo "stopped"
  exit 0
fi

STRATEGY="${1:-occ}"
case "$STRATEGY" in baseline|occ|locking) ;; *) echo "strategy must be baseline, occ or locking" >&2; exit 2 ;; esac

command -v go >/dev/null || { echo "go not found on PATH" >&2; exit 1; }

# A second invocation would share $PIDFILE and silently kill the first run's
# nodes. mkdir is atomic on POSIX, so it works as a portable lock without
# needing flock (not installed on macOS by default).
if ! mkdir "$LOCKDIR" 2>/dev/null; then
  echo "another cluster_local.sh is already running (lock $LOCKDIR). Use --stop or wait for it." >&2
  exit 2
fi

trap stop_cluster EXIT INT TERM
stop_cluster

# After stop_cluster kills our pids the listen socket may linger briefly
# while the kernel reclaims it from the dying process, so refuse_if_busy
# could spuriously fire on a fast re-run. Poll each port for up to 2s.
for port in "${PORTS[@]}"; do
  for _ in $(seq 20); do
    lsof -nP -iTCP:$port -sTCP:LISTEN -t >/dev/null 2>&1 || break
    sleep 0.1
  done
done
refuse_if_busy

mkdir -p /tmp/cass-local-data
WORK=$(mktemp -d)  # trap cleans this up on exit, so no stray tmpdirs
go build -o "$WORK/storage" ./cmd/storage

: >"$PIDFILE"
for i in 1 2 3; do
  port=$((8080 + i))
  data=/tmp/cass-local-data/node-$i
  mkdir -p "$data"
  "$WORK/storage" --strategy "$STRATEGY" --port "$port" --node-id "node-$i" \
    --shards "$MAP" --data-dir "$data" >"/tmp/cass-local-node-$i.log" 2>&1 &
  echo $! >>"$PIDFILE"
done

# Wait for all three nodes to answer /healthz. If one never does, print its
# log tail and bail; the EXIT trap stops the rest.
for i in 1 2 3; do
  ok=0
  for _ in $(seq 50); do
    if curl -sf --max-time 1 "http://127.0.0.1:$((8080 + i))/healthz" >/dev/null; then
      ok=1; break
    fi
    sleep 0.1
  done
  if ((ok == 0)); then
    echo "node-$i never answered /healthz after 5s. Last lines of its log:" >&2
    tail -n 20 "/tmp/cass-local-node-$i.log" >&2
    exit 1
  fi
done

echo "cluster up: node-1 http://127.0.0.1:8081, node-2 :8082, node-3 :8083 (strategy $STRATEGY)"
echo "logs: /tmp/cass-local-node-{1,2,3}.log"
echo "Ctrl-C to stop, or run '$0 --stop' from another shell."

# Block on the node processes; Ctrl-C triggers the EXIT trap which stops them.
wait
