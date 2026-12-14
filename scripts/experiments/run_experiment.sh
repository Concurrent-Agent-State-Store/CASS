#!/bin/bash
# Runs one experiment configuration end to end: fresh cluster, workload,
# stop, dump WALs, checker, and the DONE/SKIP/NEEDS_RETRY sentinel.
#
# Usage: run_experiment.sh CONFIG_FILE CONFIG_ID
#
# CONFIG_FILE is a JSON array of config objects, each with:
#   {
#     "id": "e1-think-1000-occ",
#     "experiment": "e1",
#     "strategy": "occ",
#     "agents": 20, "keys": 10, "hot_p": 0.5,
#     "think_ms": 1000, "think_file": "",   (either think_ms or think_file)
#     "lease_ttl_ms": 2000,
#     "max_commits": 200, "duration_ms": 900000,
#     "txn_timeout_ms": 60000, "drain_ms": 60000,
#     "metrics_port": 9200,
#     "seed": 1,
#     "repeat": 1
#   }
#
# This is #12's "one command reruns any single experiment" criterion.

set -u

if [[ $# -ne 2 ]]; then
  echo "usage: $0 CONFIG_FILE CONFIG_ID" >&2
  exit 2
fi

CONFIG_FILE=$1
CONFIG_ID=$2

# Pull all fields with one python call so we don't fork a dozen times.
read -r EXPERIMENT STRATEGY AGENTS KEYS HOT_P THINK_MS THINK_FILE LEASE_TTL_MS MAX_COMMITS DURATION_MS TXN_TIMEOUT_MS DRAIN_MS METRICS_PORT SEED REPEAT < <(python3 -I -c '
import json, sys
cfgs = json.load(open(sys.argv[1]))
match = [c for c in cfgs if c.get("id") == sys.argv[2]]
if not match:
    sys.stderr.write("config id not found: " + sys.argv[2] + "\n")
    sys.exit(2)
c = match[0]
def g(k, d=""):
    v = c.get(k, d)
    return "_" if v == "" or v is None else v
fields = ["experiment","strategy","agents","keys","hot_p","think_ms","think_file","lease_ttl_ms","max_commits","duration_ms","txn_timeout_ms","drain_ms","metrics_port","seed","repeat"]
print(" ".join(str(g(f)) for f in fields))
' "$CONFIG_FILE" "$CONFIG_ID")

LIB_DIR=$(cd "$(dirname "$0")" && pwd)

# Sweep overrides for validity retry and dry runs.
: "${RETRY_MULT:=1}"
: "${DURATION_MULT:=1}"
: "${DRY_OVERRIDE:=0}"
TXN_TIMEOUT_MS=$((TXN_TIMEOUT_MS * RETRY_MULT))
DRAIN_MS=$((DRAIN_MS * RETRY_MULT))
DURATION_MS=$((DURATION_MS * DURATION_MULT))
# A reduced-scale real run: fewer commits per config than the config asks for,
# but a real duration and drain. Lets a sweep trade statistical precision for
# wall clock without editing the config files, so the configs stay the
# canonical spec of the experiment.
if [[ -n "${COMMITS_OVERRIDE:-}" ]]; then
  MAX_COMMITS=$COMMITS_OVERRIDE
fi
if [[ "$DRY_OVERRIDE" == "1" ]]; then
  MAX_COMMITS=20
  DURATION_MS=60000
  # Cap drain and txn_timeout so a dry-run config cannot wall-clock past a
  # couple of minutes even when agents hold long leases (locking + large
  # think). The full-run values can be minutes to hours.
  if [[ $DRAIN_MS -gt 30000 ]]; then DRAIN_MS=30000; fi
  if [[ $TXN_TIMEOUT_MS -gt 15000 ]]; then TXN_TIMEOUT_MS=15000; fi
fi

# Pass these through to the lib via exported vars, where lib.sh's inherited
# defaults pick them up ($AGENTS, $THINK, $TTL, $METRICS_PORT).
export AGENTS KEYS HOT_P
export THINK="${THINK_MS}ms"
export TTL="${LEASE_TTL_MS}ms"
export MAX_LIFE="$((LEASE_TTL_MS * 4))ms"
export METRICS_PORT

source "$LIB_DIR/lib.sh"

# Skip if DONE already exists.
if [[ -f "results/experiments/$EXPERIMENT/$CONFIG_ID/DONE" ]]; then
  echo "already DONE: $CONFIG_ID" >&2
  exit 0
fi
if [[ -f "results/experiments/$EXPERIMENT/$CONFIG_ID/SKIP" ]]; then
  echo "SKIP marker present: $CONFIG_ID" >&2
  exit 0
fi

# Clean slate, but never a destructive one. The checker must not see leftover
# history-* from an earlier attempt (Decisions / "Resumability"), so the path
# has to be empty -- but deleting it loses the only copy of that attempt.
# sweep.sh:217 preserves a run on its retry path; nothing preserved a run
# re-executed by any other route, and an abandonment figure is only
# interpretable against the drain and timeout the attempt actually used.
# So archive instead of delete: every attempt keeps its own directory.
OUT_DIR="results/experiments/$EXPERIMENT/$CONFIG_ID"
if [[ -d "$OUT_DIR" ]]; then
  if [[ -z "$(ls -A "$OUT_DIR" 2>/dev/null)" ]]; then
    rmdir "$OUT_DIR" 2>/dev/null || true
  else
    # Stamp carries the PID so two attempts in the same second cannot collide.
    ARCHIVE="${OUT_DIR}-superseded-$(date -u +%Y%m%dT%H%M%SZ)-$$"
    mv "$OUT_DIR" "$ARCHIVE"
    echo "  archived previous attempt to $(basename "$ARCHIVE")" >&2
  fi
fi

setup_run "$EXPERIMENT" "$CONFIG_ID" "$STRATEGY"

start_cluster

# Build the workload flag list. Hot-p / keys are optional per-config.
WORKLOAD_ARGS=(
  --agents "$AGENTS"
  --keys "$KEYS"
  --hot-key-p "$HOT_P"
  --duration "${DURATION_MS}ms"
  --max-commits "$MAX_COMMITS"
  --txn-timeout "${TXN_TIMEOUT_MS}ms"
  --drain "${DRAIN_MS}ms"
  --seed "$SEED"
)
if [[ "$THINK_FILE" != "_" ]]; then
  WORKLOAD_ARGS+=(--think-file "$THINK_FILE")
else
  WORKLOAD_ARGS+=(--think "${THINK_MS}ms")
fi

run_workload "${WORKLOAD_ARGS[@]}"
wait_workload

stop_cluster
dump_wals
run_checker
finish "seed=$SEED repeat=$REPEAT"
