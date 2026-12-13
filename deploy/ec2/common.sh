# Shared settings and helpers for the CASS EC2 scripts (issue #12).
# Sourced, not run. Every script here uses these names, so one edit changes
# the whole deployment.
#
# Learner Lab notes: the lab session expires (about 4 h) and rotates
# credentials, so nothing here keeps state in AWS. Everything is rediscovered
# from the Project=CASS tag, which is why every create call tags its resource.

export AWS_DEFAULT_REGION="${AWS_DEFAULT_REGION:-us-east-1}"

PROJECT_TAG=CASS
SG_NAME=cass-sweep-sg
KEY_NAME=cass-sweep-key
# Both instances go in one subnet, so the workload-to-storage hop is the
# same-availability-zone hop a real deployment would have. Cross-AZ would
# measure a different (and more pessimistic) thing; see README.md.
SUBNET_ID="${CASS_SUBNET_ID:-subnet-0f553588cd9a4e7ae}"
VPC_ID="${CASS_VPC_ID:-vpc-087e6bdc88812c87c}"
INSTANCE_TYPE="${CASS_INSTANCE_TYPE_EC2:-m5.large}"
# AL2023, x86_64. Resolved from SSM at run time so it never goes stale.
AMI_SSM=/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64
GO_VERSION="${CASS_GO_VERSION:-go1.26.12}"
# Fail-safe: the instance powers itself off this many minutes after boot even
# if every other guard fails. With shutdown-behavior=terminate that is a
# self-delete, so a forgotten instance cannot bill past this.
HARD_SHUTDOWN_MIN="${CASS_HARD_SHUTDOWN_MIN:-240}"

HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "$HERE/../.." && pwd)
HOSTS_ENV="$HERE/hosts.env"
KEY_FILE="$HERE/$KEY_NAME.pem"

say() { echo "[$(date -u +%H:%M:%SZ)] $*"; }
die() { echo "ERROR: $*" >&2; exit 1; }

need_aws() {
  command -v aws >/dev/null || die "aws CLI not on PATH"
  aws sts get-caller-identity >/dev/null 2>&1 ||
    die "AWS credentials are not valid. In Learner Lab, press Start Lab and copy the new credentials."
}

# ssh_to HOST CMD...: ssh with the deployment key. StrictHostKeyChecking=no
# because every lab session hands out fresh host keys for fresh instances;
# UserKnownHostsFile=/dev/null keeps those throwaway keys out of ~/.ssh.
ssh_to() {
  local host=$1
  shift
  ssh -i "$KEY_FILE" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    -o LogLevel=ERROR -o ConnectTimeout=10 -o ServerAliveInterval=20 \
    ec2-user@"$host" "$@"
}

scp_to() {
  scp -i "$KEY_FILE" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    -o LogLevel=ERROR -o ConnectTimeout=10 "$@"
}

load_hosts() {
  [[ -f "$HOSTS_ENV" ]] || die "no $HOSTS_ENV; run deploy/ec2/up.sh first"
  # shellcheck disable=SC1090
  source "$HOSTS_ENV"
}

# project_instances [STATE...]: instance ids tagged Project=CASS. With no
# argument it lists every state except terminated, which is what you want
# when answering "is anything still costing money".
project_instances() {
  local states="pending running shutting-down stopping stopped"
  [[ $# -gt 0 ]] && states="$*"
  aws ec2 describe-instances \
    --filters "Name=tag:Project,Values=$PROJECT_TAG" \
      "Name=instance-state-name,Values=$(echo "$states" | tr ' ' ',')" \
    --query 'Reservations[].Instances[].InstanceId' --output text 2>/dev/null
}
