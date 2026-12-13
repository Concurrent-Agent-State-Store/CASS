#!/usr/bin/env bash
# Bring up the CASS sweep instances (issue #12, part E).
#
#   deploy/ec2/up.sh            two instances: cass-work and cass-store
#   deploy/ec2/up.sh --one      one instance: cass-work only (loopback shape)
#
# Idempotent: an instance that already exists and is running is reused, a
# stopped one is started again (Learner Lab stops instances when a session
# ends). Writes deploy/ec2/hosts.env with the addresses.
#
# Cost guards, all applied here because an instance nobody terminates is the
# expensive failure, not the sweep itself:
#   - instance-initiated shutdown terminates, so `shutdown -h now` deletes it
#   - DeleteOnTermination=true on the root volume, so no orphan EBS
#   - a `shutdown -h +N` timer armed at boot as a backstop
#   - Project=CASS on every instance and volume, so down.sh can find strays
set -euo pipefail
source "$(cd "$(dirname "$0")" && pwd)/common.sh"

WANT_STORE=1
[[ "${1:-}" == "--one" ]] && WANT_STORE=0

need_aws

MY_IP=$(curl -s --max-time 10 https://checkip.amazonaws.com | tr -d '[:space:]')
[[ -n "$MY_IP" ]] || die "could not work out this machine's public IP"
say "ssh will be opened to $MY_IP/32 only"

AMI=$(aws ssm get-parameter --name "$AMI_SSM" --query Parameter.Value --output text)
say "AMI $AMI, type $INSTANCE_TYPE, subnet $SUBNET_ID"

# --- key pair -------------------------------------------------------------
# The lab's own key pairs have no private half on this machine, so make our
# own and keep it next to these scripts (git-ignored).
if [[ ! -f "$KEY_FILE" ]]; then
  aws ec2 delete-key-pair --key-name "$KEY_NAME" >/dev/null 2>&1 || true
  aws ec2 create-key-pair --key-name "$KEY_NAME" \
    --tag-specifications "ResourceType=key-pair,Tags=[{Key=Project,Value=$PROJECT_TAG}]" \
    --query KeyMaterial --output text >"$KEY_FILE"
  chmod 600 "$KEY_FILE"
  say "created key pair $KEY_NAME -> $KEY_FILE"
else
  say "reusing key $KEY_FILE"
fi

# --- security group -------------------------------------------------------
SG_ID=$(aws ec2 describe-security-groups \
  --filters "Name=group-name,Values=$SG_NAME" "Name=vpc-id,Values=$VPC_ID" \
  --query 'SecurityGroups[0].GroupId' --output text 2>/dev/null || echo None)
if [[ "$SG_ID" == "None" || -z "$SG_ID" ]]; then
  SG_ID=$(aws ec2 create-security-group --group-name "$SG_NAME" --vpc-id "$VPC_ID" \
    --description "CASS experiment sweep (issue 12)" \
    --tag-specifications "ResourceType=security-group,Tags=[{Key=Project,Value=$PROJECT_TAG}]" \
    --query GroupId --output text)
  say "created security group $SG_ID"
fi
# ssh from this machine only.
aws ec2 authorize-security-group-ingress --group-id "$SG_ID" \
  --protocol tcp --port 22 --cidr "$MY_IP/32" >/dev/null 2>&1 || true
# Storage API 8081-8083 and the workload's metrics port, reachable only from
# inside the group: the workload instance talks to the storage instance, and
# nothing from outside needs either.
aws ec2 authorize-security-group-ingress --group-id "$SG_ID" \
  --protocol tcp --port 8081-8083 --source-group "$SG_ID" >/dev/null 2>&1 || true
aws ec2 authorize-security-group-ingress --group-id "$SG_ID" \
  --protocol tcp --port 9200 --source-group "$SG_ID" >/dev/null 2>&1 || true
say "security group $SG_ID ready"

# --- user data ------------------------------------------------------------
# Installs Go (AL2023's packaged Go is older than go.mod needs) and arms the
# shutdown backstop. Everything else is done by provision.sh over ssh, so a
# mistake there does not mean rebuilding the instance.
USER_DATA=$(cat <<EOF
#!/bin/bash
set -x
# Backstop first, before anything that could fail: if this script dies the
# instance still powers off, and shutdown-behavior=terminate deletes it.
shutdown -h +$HARD_SHUTDOWN_MIN "CASS cost backstop: $HARD_SHUTDOWN_MIN min after boot"
dnf install -y git tmux rsync tar gzip >/dev/null 2>&1
curl -fsSLo /tmp/go.tgz https://go.dev/dl/$GO_VERSION.linux-amd64.tar.gz
rm -rf /usr/local/go && tar -C /usr/local -xzf /tmp/go.tgz && rm -f /tmp/go.tgz
echo 'export PATH=\$PATH:/usr/local/go/bin:\$HOME/go/bin' >/etc/profile.d/go.sh
install -d -o ec2-user -g ec2-user /home/ec2-user/cass
touch /home/ec2-user/.cass-bootstrap-done
chown ec2-user:ec2-user /home/ec2-user/.cass-bootstrap-done
EOF
)

# --- launch ---------------------------------------------------------------
# launch_one NAME: prints the instance id, reusing or restarting an existing
# instance with that Name tag.
launch_one() {
  local name=$1 id state
  id=$(aws ec2 describe-instances \
    --filters "Name=tag:Name,Values=$name" "Name=tag:Project,Values=$PROJECT_TAG" \
      "Name=instance-state-name,Values=pending,running,stopping,stopped" \
    --query 'Reservations[].Instances[0].InstanceId' --output text 2>/dev/null)
  if [[ -n "$id" && "$id" != "None" ]]; then
    state=$(aws ec2 describe-instances --instance-ids "$id" \
      --query 'Reservations[0].Instances[0].State.Name' --output text)
    if [[ "$state" == "stopped" ]]; then
      say "$name ($id) was stopped; starting it again" >&2
      aws ec2 start-instances --instance-ids "$id" >/dev/null
    else
      say "$name ($id) already $state; reusing" >&2
    fi
    echo "$id"
    return
  fi
  id=$(aws ec2 run-instances \
    --image-id "$AMI" --instance-type "$INSTANCE_TYPE" \
    --key-name "$KEY_NAME" --security-group-ids "$SG_ID" --subnet-id "$SUBNET_ID" \
    --associate-public-ip-address \
    --instance-initiated-shutdown-behavior terminate \
    --block-device-mappings "[{\"DeviceName\":\"/dev/xvda\",\"Ebs\":{\"VolumeSize\":20,\"VolumeType\":\"gp3\",\"DeleteOnTermination\":true}}]" \
    --user-data "$USER_DATA" \
    --tag-specifications \
      "ResourceType=instance,Tags=[{Key=Project,Value=$PROJECT_TAG},{Key=Name,Value=$name}]" \
      "ResourceType=volume,Tags=[{Key=Project,Value=$PROJECT_TAG},{Key=Name,Value=$name}]" \
    --query 'Instances[0].InstanceId' --output text)
  say "launched $name as $id" >&2
  echo "$id"
}

WORK_ID=$(launch_one cass-work)
STORE_ID=""
[[ $WANT_STORE -eq 1 ]] && STORE_ID=$(launch_one cass-store)

IDS="$WORK_ID"
[[ -n "$STORE_ID" ]] && IDS="$IDS $STORE_ID"

say "waiting for $IDS to report running"
# shellcheck disable=SC2086
aws ec2 wait instance-running --instance-ids $IDS

addr() { # addr ID FIELD
  aws ec2 describe-instances --instance-ids "$1" \
    --query "Reservations[0].Instances[0].$2" --output text
}

WORK_IP=$(addr "$WORK_ID" PublicIpAddress)
WORK_PRIV=$(addr "$WORK_ID" PrivateIpAddress)
{
  echo "# written by deploy/ec2/up.sh at $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "WORK_ID=$WORK_ID"
  echo "WORK_IP=$WORK_IP"
  echo "WORK_PRIV=$WORK_PRIV"
  echo "INSTANCE_TYPE=$INSTANCE_TYPE"
  echo "SG_ID=$SG_ID"
  if [[ -n "$STORE_ID" ]]; then
    echo "STORE_ID=$STORE_ID"
    echo "STORE_IP=$(addr "$STORE_ID" PublicIpAddress)"
    echo "STORE_PRIV=$(addr "$STORE_ID" PrivateIpAddress)"
  fi
} >"$HOSTS_ENV"

say "wrote $HOSTS_ENV:"
sed 's/^/    /' "$HOSTS_ENV"

# Wait for the bootstrap marker rather than just for ssh: Go has to be in
# place before provision.sh tries to build anything.
for host_id in $IDS; do
  ip=$(addr "$host_id" PublicIpAddress)
  say "waiting for bootstrap on $host_id ($ip)"
  ok=0
  for _ in $(seq 60); do
    if ssh_to "$ip" "test -f ~/.cass-bootstrap-done && /usr/local/go/bin/go version" 2>/dev/null; then
      ok=1; break
    fi
    sleep 10
  done
  [[ $ok -eq 1 ]] || die "$host_id ($ip) never finished bootstrap; ssh in and read /var/log/cloud-init-output.log"
  say "$host_id ready"
done

say "up: $(echo "$IDS" | wc -w | tr -d ' ') instance(s). Remember deploy/ec2/down.sh when finished."
