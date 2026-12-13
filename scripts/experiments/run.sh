#!/usr/bin/env bash
# Runs one experiment file end to end (issue #12): every run that is not done
# yet, then the plots once tools/plots exists. Safe to run again after an
# interruption; finished runs are skipped.
#
# Usage: scripts/experiments/run.sh <experiment file> [sweep flags...]
#   scripts/experiments/run.sh config/experiments/smoke.json
#   scripts/experiments/run.sh config/experiments/e1.json --only think-1s
#   scripts/experiments/run.sh config/experiments/e1.json --dry-run
#
# Environment:
#   TARGET   target script (default scripts/experiments/target_local.sh)
#   SHARDS   shard map (default config/shards.local.json)
#   BIN      folder with prebuilt binaries; when unset they are built here
#   COMMIT   git commit to record; set it where there is no git checkout (EC2)
set -u
cd "$(dirname "$0")/../.." || exit 2

if [[ $# -lt 1 ]]; then
  sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'
  exit 2
fi
EXP=$1
shift

if [[ -z "${BIN:-}" ]]; then
  BIN=$(mktemp -d)
  trap 'rm -rf "$BIN"' EXIT
  for cmd in storage workload; do
    go build -o "$BIN/$cmd" "./cmd/$cmd" || exit 2
  done
  for tool in waldump checker sweep; do
    go build -o "$BIN/$tool" "./tools/$tool" || exit 2
  done
  if [[ -d tools/plots ]]; then
    go build -o "$BIN/plots" ./tools/plots || exit 2
  fi
fi
export BIN
COMMIT=${COMMIT:-$(git rev-parse HEAD 2>/dev/null || echo unknown)}

"$BIN/sweep" --bin "$BIN" --commit "$COMMIT" \
  --target "${TARGET:-scripts/experiments/target_local.sh}" \
  --shards "${SHARDS:-config/shards.local.json}" "$@" "$EXP"
code=$?
# 130 is an interrupt: stop without plotting half a sweep.
if [[ $code -eq 130 ]]; then
  exit 130
fi

case " $* " in *" --dry-run "*) exit $code ;; esac
if [[ -x "$BIN/plots" ]]; then
  "$BIN/plots" "$EXP" || code=1
else
  echo "tools/plots is not built yet (issue #12 part P); run folders are under results/"
fi
exit $code
