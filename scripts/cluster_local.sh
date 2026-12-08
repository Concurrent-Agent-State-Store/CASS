#!/usr/bin/env bash
# Starts three storage nodes on 127.0.0.1:8081-8083 using config/shards.local.json.
# Useful for host-side testing without Docker. Logs land in /tmp/cass-local-*.log.
# Usage: scripts/cluster_local.sh [baseline|occ]      start the cluster
#        scripts/cluster_local.sh --stop              stop any running cluster
set -euo pipefail

cd "$(dirname "$0")/.."
PIDFILE=/tmp/cass-local.pids
MAP=config/shards.local.json

stop_cluster() {
  if [[ -f "$PIDFILE" ]]; then
    while read -r pid; do kill "$pid" 2>/dev/null || true; done <"$PIDFILE"
    rm -f "$PIDFILE"
  fi
  # Belt and braces: kill anything on the three ports.
  for port in 8081 8082 8083; do
    pid=$(lsof -nP -iTCP:$port -sTCP:LISTEN -t 2>/dev/null || true)
    [[ -n "$pid" ]] && kill "$pid" 2>/dev/null || true
  done
}

if [[ "${1:-}" == "--stop" ]]; then
  stop_cluster
  echo "stopped"
  exit 0
fi

STRATEGY="${1:-occ}"
case "$STRATEGY" in baseline|occ) ;; *) echo "strategy must be baseline or occ" >&2; exit 2 ;; esac

trap stop_cluster EXIT INT TERM
stop_cluster

mkdir -p /tmp/cass-local-data
WORK=$(mktemp -d)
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

# Wait for all three nodes to answer /healthz.
for i in 1 2 3; do
  for _ in $(seq 50); do
    curl -sf --max-time 1 "http://127.0.0.1:$((8080 + i))/healthz" >/dev/null && break
    sleep 0.1
  done
done

echo "cluster up: node-1 http://127.0.0.1:8081, node-2 :8082, node-3 :8083 (strategy $STRATEGY)"
echo "logs: /tmp/cass-local-node-{1,2,3}.log"
echo "Ctrl-C to stop, or run '$0 --stop' from another shell."

# Block on the node processes; Ctrl-C triggers the EXIT trap which stops them.
wait
