#!/usr/bin/env bash
# Fault: a commit is applied but its reply is lost (issue #9).
# Usage: scripts/faults/lost_response.sh occ|locking [PROB]
#
# Every node runs with --drop-response-prob (default 0.1): after a commit
# answers 200, the node closes the connection without replying. The agent
# logs commit_unknown, retries the same requestId, and must get the recorded
# answer from the dedup table. The number of dropped replies in the node logs
# must equal the number of commit_unknown events in the histories.
source "$(dirname "$0")/lib.sh"
setup_run lost-response "${1:-}"
PROB=${2:-0.1}

start_cluster --drop-response-prob "$PROB"
run_workload --keys 3 --duration 10s
wait_workload
stop_cluster
dump_wals
run_checker

dropped=0
for i in 1 2 3; do
  n=$(grep -c '"dropped":true' "$OUT/node-$i.log")
  dropped=$((dropped + n))
done
run_faultstats --expect lost-response --dropped "$dropped"

retried=$(json_field "$OUT/faultstats.json" 'd["retriedRequests"]')
finish "p=${PROB}, ${dropped} replies dropped, ${retried} requestIds retried"
