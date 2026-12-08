#!/usr/bin/env bash
# Lost-update demo against the 3-node cluster from docker-compose.yml.
# Starts the cluster under each strategy, runs cmd/clusterdemo against it,
# then shuts it down. Agents use pkg/client, so 421 handling is covered.
#
# Usage: scripts/demo_cluster.sh                    (defaults: N=50)
#        N=100 scripts/demo_cluster.sh
set -euo pipefail

N=${N:-50}
[[ "$N" =~ ^[1-9][0-9]{0,3}$ ]] || { echo "N must be a whole number from 1 to 9999" >&2; exit 2; }

cd "$(dirname "$0")/.."
LOCAL_MAP=config/shards.local.json

command -v docker >/dev/null || { echo "docker not found on PATH" >&2; exit 1; }
docker compose version >/dev/null 2>&1 || { echo "docker compose plugin missing" >&2; exit 1; }

cleanup() { local rc=$?; STRATEGY="${STRATEGY:-occ}" docker compose down -v --remove-orphans >/dev/null 2>&1 || true; exit "$rc"; }
trap cleanup EXIT INT TERM

WORK=$(mktemp -d)
go build -o "$WORK/clusterdemo" ./cmd/clusterdemo

run() {
  local strategy=$1
  echo "== $strategy cluster"
  STRATEGY="$strategy" docker compose up -d --wait --build >/dev/null
  "$WORK/clusterdemo" --shards "$LOCAL_MAP" --n "$N" --strategy "$strategy"
  STRATEGY="$strategy" docker compose down -v --remove-orphans >/dev/null
}

run baseline
run occ
echo "Expected: baseline below $N (lost updates), occ exactly $N."
