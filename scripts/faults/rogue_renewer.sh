#!/usr/bin/env bash
# Fault: an agent that hangs but keeps renewing its lease (issue #9).
# Usage: scripts/faults/rogue_renewer.sh locking
#
# Agent 0 renews forever and never commits. The node must cut the lease off
# at --lease-max-lifetime, and then the other agents get the key. Locking
# only: under OCC there is no lease to hold. The workload starts the rogue
# first, so it holds the key before anyone else; the run is longer than one
# max lifetime so it is cut off at least once. One key.
source "$(dirname "$0")/lib.sh"
if [[ "${1:-}" != locking ]]; then
  echo "rogue_renewer.sh only makes sense for locking" >&2
  exit 2
fi
setup_run rogue-renewer locking

start_cluster
run_workload --keys 1 --duration 20s --rogue-renewer
wait_workload
stop_cluster
dump_wals
run_checker
run_faultstats --expect rogue

cuts=$(json_field "$OUT/faultstats.json" '",".join("%d/%d" % (c["heldMs"], c["blockedMs"]) for c in d["cutoffs"]) or "none"')
finish "held/blocked ms per cut-off: ${cuts} (max lifetime ${MAX_LIFE})"
