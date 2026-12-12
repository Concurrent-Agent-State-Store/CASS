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
# `docker info` fails fast if the daemon is not running (installed but not
# started). Without this, the first `docker compose` call surfaces a
# cryptic "Cannot connect to the Docker daemon" error.
docker info >/dev/null 2>&1 || { echo "docker daemon not running; start Docker Desktop (or systemctl start docker) first" >&2; exit 1; }
# Fail fast if 8081-8083 are in use on the host; compose would otherwise
# error out mid-build with the port binding failure.
for port in 8081 8082 8083; do
  if lsof -nP -iTCP:$port -sTCP:LISTEN -t >/dev/null 2>&1; then
    echo "host port $port is in use; free it before running the demo" >&2
    exit 2
  fi
done

cleanup() { local rc=$?; STRATEGY="${STRATEGY:-occ}" docker compose down -v --remove-orphans >/dev/null 2>&1 || true; exit "$rc"; }
trap cleanup EXIT INT TERM

WORK=$(mktemp -d)
go build -o "$WORK/clusterdemo" ./cmd/clusterdemo

# Clear stale containers from a prior interrupted run. Container identity
# and volume names come from the compose project, not from $STRATEGY (which
# only interpolates into `command:`), so this tears down whatever the project
# has regardless of strategy. The `STRATEGY=` just silences the warning
# compose prints when the variable is unset.
STRATEGY= docker compose down -v --remove-orphans >/dev/null 2>&1 || true

run() {
  local strategy=$1
  echo "== $strategy cluster"
  STRATEGY="$strategy" docker compose up -d --wait --build >/dev/null
  "$WORK/clusterdemo" --shards "$LOCAL_MAP" --n "$N" --strategy "$strategy"
  STRATEGY="$strategy" docker compose down -v --remove-orphans >/dev/null
}

run baseline
run occ
run locking
echo "Expected: baseline below $N (lost updates), occ and locking exactly $N."
