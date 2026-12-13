#!/usr/bin/env bash
# Start a sweep on the workload instance, inside tmux, and come back (issue
# #12, part E).
#
#   deploy/ec2/run_sweep.sh loopback <experiment> [sweep flags...]
#   deploy/ec2/run_sweep.sh network  <experiment> [sweep flags...]
#
#   loopback  three storage nodes on the workload instance itself, reached
#             over 127.0.0.1 (config/shards.local.json). The laptop shape,
#             on EC2 hardware.
#   network   three storage nodes on the storage instance, reached over the
#             VPC (config/shards.ec2.runtime.json, via lib_ec2.sh). The only
#             network path a CASS transaction has; see README.md.
#
# The sweep runs in tmux on the instance, not over this ssh connection, so a
# dropped link or a sleeping laptop does not kill it.
#
# Cost guards layered here, on top of up.sh's shutdown-behavior=terminate:
#   --budget-min        a whole-sweep wall-clock budget sweep.sh enforces
#   --config-cap-min    a per-config cap run_capped enforces
#   SHUTDOWN_AFTER=1    opt-in only. The root volume has DeleteOnTermination,
#                       so a self-terminating sweep destroys its own results.
#                       Collect and verify first; default is 0.
set -euo pipefail
source "$(cd "$(dirname "$0")" && pwd)/common.sh"

[[ $# -ge 2 ]] || die "usage: $0 loopback|network <experiment name> [sweep flags...]"
SHAPE=$1; EXPERIMENT=$2; shift 2
case "$SHAPE" in loopback|network) ;; *) die "shape must be loopback or network" ;; esac

need_aws
load_hosts
[[ "$SHAPE" != network || -n "${STORE_PRIV:-}" ]] ||
  die "shape 'network' needs a storage instance; run up.sh without --one"

# Reduced-commit real run, matching the local sweep so the two compare.
COMMITS=${COMMITS_OVERRIDE:-50}
# Terminate the instance when the sweep ends. Off by default: shutdown-behavior
# is terminate, which deletes the root volume, and collect.sh runs from the
# operator's machine rather than on the instance -- so a self-terminating sweep
# destroys its own results unless a human happens to collect them while it is
# still running. Opt in with SHUTDOWN_AFTER=1 only once the results are off the
# box. Idle cost is about $0.19/h for the two-instance shape, which is far
# cheaper than re-running a sweep against a deadline.
SHUTDOWN_AFTER=${SHUTDOWN_AFTER:-0}
THINK=${CASS_THINK:-0,100,1000,5000}
SEEDS=${CASS_SEEDS:-1}
# e1 varies think time; e2 varies contention one factor at a time (21 configs
# at one seed: 7 parameter points x 3 strategies).
KIND=${CASS_KIND:-e1}

say "generating $KIND configs for $EXPERIMENT (think $THINK, seeds $SEEDS)"
CFG=/tmp/$EXPERIMENT.json
python3 -I "$HERE/gen_ec2_configs.py" --kind "$KIND" --experiment "$EXPERIMENT" \
  --out "$CFG" --think "$THINK" --seeds "$SEEDS"
scp_to "$CFG" ec2-user@"$WORK_IP":/home/ec2-user/cass/scripts/experiments/"$EXPERIMENT".json
scp_to "$HERE/lib_ec2.sh" ec2-user@"$WORK_IP":/home/ec2-user/cass/deploy/ec2/lib_ec2.sh

# The config file is a new untracked file in ~/cass, and sweep.sh refuses a
# dirty tree. Commit it there; SOURCE_COMMIT still records the real origin.
ssh_to "$WORK_IP" "cd /home/ec2-user/cass && git add -A && \
  (git diff --cached --quiet || git commit -q -m 'EC2 run configs for $EXPERIMENT')"

if [[ "$SHAPE" == network ]]; then
  ENVS="CASS_CLUSTER_LIB=/home/ec2-user/cass/deploy/ec2/lib_ec2.sh \
        STORE_PRIV=$STORE_PRIV \
        CASS_KEY=/home/ec2-user/.ssh/cass-sweep-key.pem \
        REMOTE_BIN=/home/ec2-user/bin"
else
  ENVS=""
fi

LOG=/home/ec2-user/sweep-$EXPERIMENT.log
RUNNER=/home/ec2-user/run-$EXPERIMENT.sh

# The sweep is launched from a script file, not from a command string passed
# to tmux. `tmux new-session -d -s cass "<long quoted command>"` silently
# started nothing here and left no session: the launching ssh still succeeded,
# so it looked exactly like a sweep in flight that was never running. A script
# file also removes three levels of shell quoting from the environment list.
cat >/tmp/$EXPERIMENT-runner.sh <<RUNNER_EOF
#!/usr/bin/env bash
export PATH=\$PATH:/usr/local/go/bin
cd /home/ec2-user/cass || exit 2
export CASS_INSTANCE_TYPE=$INSTANCE_TYPE
export COMMITS_OVERRIDE=$COMMITS
export BIN=/home/ec2-user/bin
$(for kv in $ENVS; do echo "export $kv"; done)
bash scripts/experiments/sweep.sh scripts/experiments/$EXPERIMENT.json $*
echo "SWEEP_EXIT=\$? at \$(date -u +%FT%TZ)"
RUNNER_EOF
if [[ $SHUTDOWN_AFTER -eq 1 ]]; then
  # Opt-in only, and dangerous: the root volume has DeleteOnTermination, so
  # this deletes the results unless collect.sh has already run and verified.
  echo 'echo "shutting down (instance-initiated terminate)"; sudo shutdown -h now' \
    >>/tmp/$EXPERIMENT-runner.sh
fi
scp_to /tmp/$EXPERIMENT-runner.sh ec2-user@"$WORK_IP":"$RUNNER" >/dev/null

say "starting sweep '$EXPERIMENT' shape=$SHAPE on $WORK_IP"
ssh_to "$WORK_IP" "rm -f '$LOG'; setsid nohup bash '$RUNNER' >'$LOG' 2>&1 </dev/null & echo launched" >/dev/null

# Verify it is genuinely running before returning. A launch that silently did
# nothing is the failure this whole section exists to prevent, so it is an
# error here rather than a sweep someone waits on for an hour.
ok=0
for _ in $(seq 30); do
  sleep 2
  if ssh_to "$WORK_IP" "test -s '$LOG'" 2>/dev/null; then ok=1; break; fi
done
if [[ $ok -eq 0 ]]; then
  echo "ERROR: $LOG never appeared; the sweep did not start." >&2
  ssh_to "$WORK_IP" "ls -la '$RUNNER'; bash -n '$RUNNER' && echo 'runner syntax ok'" >&2 2>&1 || true
  exit 1
fi
say "sweep is running; log $LOG"
ssh_to "$WORK_IP" "head -3 '$LOG'" | sed 's/^/    /'
say "follow it with: deploy/ec2/watch.sh"
[[ $SHUTDOWN_AFTER -eq 1 ]] &&
  say "NOTE: the instance will terminate itself when this sweep ends. Run collect.sh before then."
