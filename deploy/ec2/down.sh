#!/usr/bin/env bash
# Tear down everything this deployment created, then prove nothing is left.
#
#   deploy/ec2/down.sh              terminate instances, keep group and key
#   deploy/ec2/down.sh --all        also delete the security group and key pair
#
# Safe to run at any time, including when up.sh failed halfway. It works from
# the Project=CASS tag rather than from hosts.env, so it still finds instances
# after hosts.env is gone or the lab session rotated credentials.
#
# The last thing it prints is the surviving-instance list. Read it. An
# instance left running is the only truly expensive mistake here.
set -uo pipefail
source "$(cd "$(dirname "$0")" && pwd)/common.sh"

need_aws

ALL=0
[[ "${1:-}" == "--all" ]] && ALL=1

IDS=$(project_instances)
if [[ -n "$IDS" ]]; then
  say "terminating: $IDS"
  # shellcheck disable=SC2086
  aws ec2 terminate-instances --instance-ids $IDS \
    --query 'TerminatingInstances[].[InstanceId,CurrentState.Name]' --output text
  say "waiting for them to reach terminated"
  # shellcheck disable=SC2086
  aws ec2 wait instance-terminated --instance-ids $IDS ||
    say "WARNING: the wait did not finish cleanly; check the list below by hand"
else
  say "no instances tagged Project=$PROJECT_TAG"
fi

if [[ $ALL -eq 1 ]]; then
  aws ec2 delete-security-group --group-id \
    "$(aws ec2 describe-security-groups --filters "Name=group-name,Values=$SG_NAME" \
       "Name=vpc-id,Values=$VPC_ID" --query 'SecurityGroups[0].GroupId' --output text)" \
    2>/dev/null && say "deleted security group $SG_NAME" || say "security group not deleted (may be in use or already gone)"
  aws ec2 delete-key-pair --key-name "$KEY_NAME" >/dev/null 2>&1 &&
    say "deleted key pair $KEY_NAME" || true
  rm -f "$KEY_FILE" "$HOSTS_ENV"
fi

# An EBS volume outlives its instance if DeleteOnTermination was ever false.
# up.sh sets it true, so this should always be empty; it is checked anyway
# because an orphan volume bills quietly at about $1.60/month for 20 GB.
VOLS=$(aws ec2 describe-volumes --filters "Name=tag:Project,Values=$PROJECT_TAG" \
  "Name=status,Values=available" --query 'Volumes[].VolumeId' --output text 2>/dev/null)
if [[ -n "$VOLS" ]]; then
  say "deleting orphaned volumes: $VOLS"
  for v in $VOLS; do aws ec2 delete-volume --volume-id "$v" && say "deleted $v"; done
fi

echo
echo "=============== ACCOUNTING ==============="
echo "Instances tagged Project=$PROJECT_TAG not yet terminated:"
LEFT=$(project_instances)
if [[ -z "$LEFT" ]]; then
  echo "  (none)"
else
  aws ec2 describe-instances --instance-ids $LEFT \
    --query 'Reservations[].Instances[].[InstanceId,State.Name,InstanceType]' --output text |
    sed 's/^/  /'
  echo "  ^^ STILL BILLING. Terminate these by hand."
fi
echo
echo "Every instance in this account, any state, any tag:"
aws ec2 describe-instances \
  --query 'Reservations[].Instances[].[InstanceId,State.Name,InstanceType,Tags[?Key==`Name`].Value|[0]]' \
  --output text | sed 's/^/  /'
echo "(an empty list above means the account holds no instances at all)"
echo "=========================================="
[[ -z "$LEFT" ]] || exit 1
