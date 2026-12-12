#!/usr/bin/env bash
# Runs every fault scenario of issue #9 for OCC and locking, one after the
# other, into one results/faults/<time>/ folder with a summary.md.
# Exits 1 if any scenario failed. Takes about 2 minutes.
# Usage: scripts/faults/run_all.sh
set -u
DIR=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$DIR/../.." && pwd)

STAMP=$(date -u +%Y%m%dT%H%M%SZ)
export STAMP
BIN=$(mktemp -d)
export BIN
trap 'rm -rf "$BIN"' EXIT
trap 'exit 130' INT TERM

source "$DIR/lib.sh"
build_binaries "$BIN"

failed=0
for run in "agent_crash occ" "agent_crash locking" \
  "storage_restart occ" "storage_restart locking" \
  "lost_response occ" "lost_response locking" \
  "rogue_renewer locking"; do
  set -- $run
  bash "$DIR/$1.sh" "$2"
  code=$?
  # 128 and up means the scenario was killed (Ctrl-C is 130): stop here.
  if [[ $code -ge 128 ]]; then
    exit $code
  fi
  [[ $code -eq 0 ]] || failed=1
done

echo
cat "$ROOT/results/faults/$STAMP/summary.md"
exit $failed
