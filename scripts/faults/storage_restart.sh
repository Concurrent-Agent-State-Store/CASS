#!/usr/bin/env bash
# Fault: a storage process crashes and restarts (issue #9).
# Usage: scripts/faults/storage_restart.sh occ|locking
#
# node-2 is killed with SIGKILL in the middle of the run and restarted on the
# same data dir. It must replay its WAL, come back with a higher epoch, keep
# every commit it acknowledged, and answer retried requestIds from its dedup
# table. Under locking, leases it handed out before the crash stop working.
# Ten keys, so node-2 owns some of them.
source "$(dirname "$0")/lib.sh"
setup_run storage-restart "${1:-}"

start_cluster
run_workload --keys 10 --duration 15s
sleep 5

kill_ms=$(now_ms)
kill_node 2
log "killed node-2"
sleep 2
restart_ms=$(now_ms)
start_node 2
wait_healthy 8082 || exit 2
healthy_ms=$(now_ms)
epoch=$(curl -s http://127.0.0.1:8082/healthz | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["epoch"])')
log "node-2 back, epoch $epoch"

wait_workload
stop_cluster
dump_wals
run_checker
run_faultstats --expect restart --after-ms "$healthy_ms" --node node-2 --shards "$MAP"

recovery=$((healthy_ms - restart_ms))
down=$((healthy_ms - kill_ms))
printf 'kill_ms %s\nrestart_ms %s\nhealthy_ms %s\nrecovery_ms %s\ndown_ms %s\nepoch_after %s\n' \
  "$kill_ms" "$restart_ms" "$healthy_ms" "$recovery" "$down" "$epoch" >"$OUT/times.txt"
if [[ "$epoch" != 2 ]]; then
  echo "node-2 epoch after restart is $epoch, want 2" >>"$OUT/faultstats.txt"
  FAULTSTATS_CODE=1
fi
unavail=$(json_field "$OUT/faultstats.json" 'd["unavailableMs"]')
finish "recovery ${recovery} ms, down ${down} ms, epoch ${epoch}, unavailableMs ${unavail}"
