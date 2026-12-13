#!/usr/bin/env bash
# Watchdog for a sweep running on the workload instance (issue #12, part E).
#
#   deploy/ec2/watch.sh [stall-seconds]    default 480 (8 minutes)
#
# Polls the remote log every 60 s and prints new lines. Shouts STALL if the
# log has not grown for stall-seconds while the sweep is still alive, which is
# the shape of the failure that costs money: a wedged run billing quietly.
#
# It also re-checks instance state every poll. Learner Lab credentials expire
# mid-run; a running instance you can no longer see is still billing, so
# losing sight of it is reported as loudly as a stall.
set -uo pipefail
source "$(cd "$(dirname "$0")" && pwd)/common.sh"

STALL=${1:-480}
load_hosts
LOG=$(ssh_to "$WORK_IP" "ls -t /home/ec2-user/sweep-*.log 2>/dev/null | head -1" || true)
[[ -n "$LOG" ]] || die "no sweep log on $WORK_IP yet"
say "watching $LOG (stall threshold ${STALL}s)"

LAST_SIZE=-1
LAST_CHANGE=$(date +%s)
SEEN=0
while :; do
  STATE=$(aws ec2 describe-instances --instance-ids "$WORK_ID" \
    --query 'Reservations[0].Instances[0].State.Name' --output text 2>/dev/null || echo UNKNOWN)
  if [[ "$STATE" == "UNKNOWN" ]]; then
    echo "!! cannot read instance state (credentials may have expired)."
    echo "!! $WORK_ID may still be RUNNING AND BILLING. Refresh credentials and run deploy/ec2/down.sh."
  elif [[ "$STATE" == "terminated" || "$STATE" == "shutting-down" ]]; then
    say "instance is $STATE; the sweep finished and terminated itself"
    exit 0
  fi

  SIZE=$(ssh_to "$WORK_IP" "wc -c <'$LOG' 2>/dev/null || echo 0" 2>/dev/null || echo "$LAST_SIZE")
  if [[ "$SIZE" != "$LAST_SIZE" ]]; then
    ssh_to "$WORK_IP" "tail -c +$((SEEN + 1)) '$LOG'" 2>/dev/null | sed 's/^/  | /'
    SEEN=$SIZE
    LAST_SIZE=$SIZE
    LAST_CHANGE=$(date +%s)
  else
    QUIET=$(( $(date +%s) - LAST_CHANGE ))
    ALIVE=$(ssh_to "$WORK_IP" "pgrep -f 'sweep.sh scripts/experiments' >/dev/null && echo yes || echo no" 2>/dev/null || echo unknown)
    if [[ "$ALIVE" == "no" ]]; then
      say "no sweep process left; final log tail:"
      ssh_to "$WORK_IP" "tail -20 '$LOG'" 2>/dev/null | sed 's/^/  | /'
      exit 0
    fi
    if [[ $QUIET -ge $STALL ]]; then
      echo "!! STALL: $LOG has not grown for ${QUIET}s while the sweep is still running."
      echo "!! Check it: deploy/ec2/ssh.sh then tmux attach -t cass"
      echo "!! If it is wedged, kill it; the per-config cap should have fired already."
    else
      say "quiet ${QUIET}s (state $STATE, sweep alive)"
    fi
  fi
  sleep 60
done
