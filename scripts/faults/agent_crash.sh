#!/usr/bin/env bash
# Fault: an agent crashes during reasoning (issue #9).
# Usage: scripts/faults/agent_crash.sh occ|locking
#
# Agent 0 stops cold after --crash-agent-after: no renew, no release, no
# commit. Under locking it holds a lease when it stops, so the other agents
# must get the key back within one TTL. Under OCC it stops between read and
# commit, and the others just carry on. One key, so every agent wants it.
source "$(dirname "$0")/lib.sh"
setup_run agent-crash "${1:-}"

start_cluster
run_workload --keys 1 --duration 12s --crash-agent-after 4s
wait_workload
stop_cluster
dump_wals
run_checker
run_faultstats --expect crash

free=$(json_field "$OUT/faultstats.json" '",".join(str(c["leaseFreeMs"]) for c in d["crashes"]) or "none"')
finish "lease free after ${free} ms (-1 under occ: no lease)"
