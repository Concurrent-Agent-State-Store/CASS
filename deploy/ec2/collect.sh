#!/usr/bin/env bash
# Copy results off the workload instance (issue #12, part E).
#
#   deploy/ec2/collect.sh [destination]    default results/experiments/ec2/
#
# Run it as soon as a sweep finishes, and ALWAYS before terminating anything:
# the root volume has DeleteOnTermination=true, so terminating an instance
# destroys the only copy of its results.
#
# It is deliberately loud. A silent partial copy is worse than a failure here,
# so it compares the DONE count on the instance with the DONE count that
# landed locally and exits non-zero if they disagree or if nothing arrived.
set -uo pipefail
source "$(cd "$(dirname "$0")" && pwd)/common.sh"
load_hosts

# Default under results/experiments/ec2/ so it cannot collide with the local
# sweep's results/experiments/e1 and e2.
DEST=${1:-$REPO_ROOT/results/experiments/ec2}
mkdir -p "$DEST"

REMOTE_RESULTS=/home/ec2-user/cass/results/experiments
# Archived attempts keep their DONE marker (-invalid- from sweep.sh's retry
# path, -superseded- from run_experiment.sh), so they are excluded from both
# counts. Counting them would inflate the total and, worse, could make a short
# copy look complete.
REMOTE_DONE=$(ssh_to "$WORK_IP" "find $REMOTE_RESULTS -name DONE 2>/dev/null | grep -v -e '\-invalid\-' -e '\-superseded\-' | wc -l" | tr -d '[:space:]')
say "instance has ${REMOTE_DONE:-0} DONE markers; copying to $DEST"

# No --info=stats1: macOS ships rsync 2.6.9, which does not have it, and the
# flag turned every collect into an immediate usage error.
rsync -az \
  -e "ssh -i $KEY_FILE -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR" \
  ec2-user@"$WORK_IP":"$REMOTE_RESULTS"/ "$DEST"/
RSYNC_RC=$?

for f in $(ssh_to "$WORK_IP" "ls /home/ec2-user/sweep-*.log 2>/dev/null" || true); do
  scp_to ec2-user@"$WORK_IP":"$f" "$DEST"/ >/dev/null 2>&1 ||
    say "WARNING: could not copy $f"
done
ssh_to "$WORK_IP" "cat /home/ec2-user/cass/SOURCE_COMMIT" >"$DEST/SOURCE_COMMIT" 2>/dev/null || true

LOCAL_DONE=$(find "$DEST" -name DONE 2>/dev/null | grep -v -e '\-invalid\-' -e '\-superseded\-' | wc -l | tr -d '[:space:]')
echo
say "rsync exit $RSYNC_RC; $LOCAL_DONE DONE markers locally, $REMOTE_DONE on the instance"
find "$DEST" -name DONE | grep -v -e '\-invalid\-' -e '\-superseded\-' | sed 's/^/    /' | head -60

fail=0
if [[ $RSYNC_RC -ne 0 ]]; then
  echo "COLLECT FAILED: rsync exited $RSYNC_RC" >&2
  fail=1
fi
if [[ "${LOCAL_DONE:-0}" -eq 0 ]]; then
  echo "COLLECT FAILED: nothing with a DONE marker arrived in $DEST" >&2
  echo "  Do NOT terminate the instance; the results are still only on it." >&2
  fail=1
elif [[ "${LOCAL_DONE:-0}" -lt "${REMOTE_DONE:-0}" ]]; then
  echo "COLLECT INCOMPLETE: $LOCAL_DONE local against $REMOTE_DONE on the instance" >&2
  echo "  Do NOT terminate the instance; run collect.sh again." >&2
  fail=1
fi
# Empty or unparseable run files mean the copy arrived but is useless.
BAD=0
while IFS= read -r f; do
  [[ -s "$f" ]] || { echo "  empty: $f" >&2; BAD=$((BAD + 1)); continue; }
  python3 -I -c 'import json,sys; json.load(open(sys.argv[1]))' "$f" 2>/dev/null ||
    { echo "  does not parse: $f" >&2; BAD=$((BAD + 1)); }
done < <(find "$DEST" -name 'run-*.json' 2>/dev/null)
EMPTY_HIST=$(find "$DEST" -name 'history-*.jsonl' -empty 2>/dev/null | tee /dev/stderr | wc -l | tr -d '[:space:]')
if [[ $BAD -gt 0 || "${EMPTY_HIST:-0}" -gt 0 ]]; then
  echo "COLLECT SUSPECT: $BAD bad run-*.json, $EMPTY_HIST empty history files" >&2
  fail=1
fi

if [[ $fail -eq 0 ]]; then
  say "collect OK: $LOCAL_DONE runs, $(du -sh "$DEST" | cut -f1) on disk, run files parse"
else
  exit 1
fi
