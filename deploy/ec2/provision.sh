#!/usr/bin/env bash
# Put the repo and freshly built binaries on the instances (issue #12, part E).
#
#   deploy/ec2/provision.sh
#
# Run it after up.sh, and again after any code change. It is idempotent.
#
# What it does:
#   - copies the working tree to ~/cass on the workload instance (and, when
#     there is a storage instance, on that one too)
#   - makes ~/cass a git repo with one commit, because sweep.sh refuses to run
#     from a dirty tree and the instances have no checkout of their own. The
#     real source commit is recorded in ~/cass/SOURCE_COMMIT and in each run's
#     results, so "reproduce at commit X" still means something.
#   - builds storage, workload, waldump, checker and faultstats natively on
#     each instance, so the measured binaries are the instance's own
#   - writes config/shards.ec2.runtime.json naming the storage instance
set -euo pipefail
source "$(cd "$(dirname "$0")" && pwd)/common.sh"

need_aws
load_hosts

SRC_COMMIT=$(cd "$REPO_ROOT" && git rev-parse HEAD)
SRC_DIRTY=$(cd "$REPO_ROOT" && git status --porcelain | head -c 1)
[[ -z "$SRC_DIRTY" ]] || say "NOTE: this working tree is dirty; the instances get the tree as it is now"

# push_tree IP: rsync the working tree over. results/ and plots/ are left
# behind deliberately -- the instance generates its own, and shipping a
# laptop's results would seed stale DONE markers and skip every run.
push_tree() {
  local ip=$1
  say "copying tree to $ip"
  rsync -az --delete \
    -e "ssh -i $KEY_FILE -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR" \
    --exclude '.git' --exclude '.claude' --exclude 'results/experiments' \
    --exclude 'results/faults' --exclude 'plots' --exclude 'deploy/ec2/hosts.env' \
    --exclude '*.pem' \
    "$REPO_ROOT"/ ec2-user@"$ip":/home/ec2-user/cass/
  ssh_to "$ip" "printf '%s\n' '$SRC_COMMIT' >/home/ec2-user/cass/SOURCE_COMMIT"
}

# make_repo IP: a one-commit git repo so sweep.sh's dirty-tree guard passes.
make_repo() {
  local ip=$1
  ssh_to "$ip" "cd /home/ec2-user/cass && \
    if [ ! -d .git ]; then git init -q .; fi && \
    git config user.email cass@example.invalid && git config user.name 'CASS EC2' && \
    git add -A && \
    (git diff --cached --quiet || git commit -q -m 'EC2 snapshot of $SRC_COMMIT') && \
    git status --porcelain | head -5"
}

build_bins() {
  local ip=$1
  say "building binaries on $ip"
  ssh_to "$ip" "export PATH=\$PATH:/usr/local/go/bin && mkdir -p /home/ec2-user/bin && \
    cd /home/ec2-user/cass && \
    for c in cmd/storage cmd/workload; do go build -o /home/ec2-user/bin/\$(basename \$c) ./\$c || exit 1; done && \
    for t in waldump checker faultstats; do go build -o /home/ec2-user/bin/\$t ./tools/\$t || exit 1; done && \
    ls -la /home/ec2-user/bin"
}

for ip in $WORK_IP ${STORE_IP:-}; do
  push_tree "$ip"
  make_repo "$ip"
  build_bins "$ip"
done

# --- runtime shard map ----------------------------------------------------
# config/shards.ec2.json ships placeholder hostnames (cass-node-N.internal)
# that resolve to nothing, and the lab hands out different private IPs every
# session, so the real map is generated here instead of committed. Node ids
# and vnodes match the other maps exactly, which is what config/shards_test.go
# checks; only the addresses differ.
if [[ -n "${STORE_PRIV:-}" ]]; then
  MAP_JSON=$(python3 -I -c '
import json,sys
ip=sys.argv[1]
print(json.dumps({"vnodes":128,"nodes":[{"id":"node-%d"%i,"addr":"%s:808%d"%(ip,i)} for i in (1,2,3)],}, indent=2))
' "$STORE_PRIV")
  ssh_to "$WORK_IP" "cat >/home/ec2-user/cass/config/shards.ec2.runtime.json" <<<"$MAP_JSON"
  # The storage host gets node-ctl.sh, which lib_ec2.sh drives over ssh.
  scp_to "$HERE/node-ctl.sh" ec2-user@"$STORE_IP":/home/ec2-user/node-ctl.sh
  ssh_to "$STORE_IP" "chmod +x /home/ec2-user/node-ctl.sh"
  # The nodes need a map too: each one checks that it owns what it is asked
  # for and sends X-Owner-Id on a 421.
  ssh_to "$STORE_IP" "cat >/home/ec2-user/bin/shards.json" <<<"$MAP_JSON"
  # The workload instance drives the nodes over ssh, so it needs the key.
  scp_to "$KEY_FILE" ec2-user@"$WORK_IP":/home/ec2-user/.ssh/cass-sweep-key.pem
  ssh_to "$WORK_IP" "chmod 600 /home/ec2-user/.ssh/cass-sweep-key.pem"
  say "runtime shard map points at $STORE_PRIV:8081-8083"
  say "checking ssh from cass-work to cass-store"
  ssh_to "$WORK_IP" "ssh -i /home/ec2-user/.ssh/cass-sweep-key.pem -o StrictHostKeyChecking=no \
    -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=10 \
    ec2-user@$STORE_PRIV 'echo reachable: \$(hostname)'"
fi

say "provisioned. Source commit $SRC_COMMIT"
