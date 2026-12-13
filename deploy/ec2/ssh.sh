#!/usr/bin/env bash
# ssh to an instance: deploy/ec2/ssh.sh [work|store]
set -euo pipefail
source "$(cd "$(dirname "$0")" && pwd)/common.sh"
load_hosts
case "${1:-work}" in
  work) exec ssh -i "$KEY_FILE" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR ec2-user@"$WORK_IP" ;;
  store) exec ssh -i "$KEY_FILE" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR ec2-user@"${STORE_IP:?no storage instance}" ;;
  *) die "usage: $0 [work|store]" ;;
esac
