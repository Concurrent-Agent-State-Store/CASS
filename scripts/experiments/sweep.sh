#!/bin/bash
# Iterate a config file and run each experiment configuration.
# Resumable: skips a dir only if DONE or SKIP exists; retries anything else.
# NEEDS_RETRY triggers exactly one retry, running the configuration as
# declared and bounded by its own duration plus drain. If that retry does not
# produce a DONE, the config is terminal: a DONE is written recording the
# abandonment and why, so no later resume picks it up again.
#
# Usage:
#   scripts/experiments/sweep.sh CONFIG_FILE          # run everything that is not DONE/SKIP
#   scripts/experiments/sweep.sh CONFIG_FILE --skip CONFIG_ID  # mark one config SKIP
#   scripts/experiments/sweep.sh CONFIG_FILE --dry-run         # reduced scale for local orchestration check
#
# Exits non-zero if any run ended up in SKIP state, so the operator notices.

set -u

if [[ $# -lt 1 ]]; then
  echo "usage: $0 CONFIG_FILE [--skip CONFIG_ID | --dry-run]" >&2
  exit 2
fi

CONFIG_FILE=$1
shift

DRY_RUN=false
SKIP_ID=""
# Cost guards. A stalled run on metered infrastructure bills until someone
# notices, so every run is bounded twice: per config and for the sweep.
# 0 disables a guard.
BUDGET_MIN=0          # whole-sweep wall-clock budget, minutes
CONFIG_CAP_MIN=0      # per-config cap, minutes; 0 derives it from the config
MIN_FREE_GB=2         # refuse to start a config below this much free disk
while [[ $# -gt 0 ]]; do
  case "$1" in
    --skip)
      SKIP_ID=$2
      shift 2
      ;;
    --dry-run)
      DRY_RUN=true
      shift
      ;;
    --budget-min)
      BUDGET_MIN=$2
      shift 2
      ;;
    --config-cap-min)
      CONFIG_CAP_MIN=$2
      shift 2
      ;;
    --min-free-gb)
      MIN_FREE_GB=$2
      shift 2
      ;;
    *)
      echo "unknown flag: $1" >&2
      exit 2
      ;;
  esac
done

LIB_DIR=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$LIB_DIR/../.." && pwd)
cd "$ROOT" || exit 2

SWEEP_START=$(date +%s)

# run_capped SECONDS CMD...: run CMD under a hard wall-clock cap, then make
# sure nothing it started outlives it. macOS ships no timeout(1), so this is
# a poll loop rather than a wrapper binary -- it has to behave the same on a
# laptop and on the instance, or the guard is untested where it matters.
# Returns 124 on expiry, else the command's own status.
run_capped() {
  local limit=$1 waited=0 child
  shift
  "$@" &
  child=$!
  while kill -0 "$child" 2>/dev/null; do
    if [[ $limit -gt 0 && $waited -ge $limit ]]; then
      echo "  TIMEOUT: exceeded ${limit}s cap; terminating" >&2
      kill -TERM "$child" 2>/dev/null
      sleep 5
      kill -9 "$child" 2>/dev/null
      # The run script's own children do not die with it, so clear them by
      # name; leaving one behind holds a port and fails every later config.
      pkill -9 -f 'tmp[^/]*/storage ' 2>/dev/null || true
      pkill -9 -f 'tmp[^/]*/workload ' 2>/dev/null || true
      return 124
    fi
    sleep 1
    waited=$((waited + 1))
  done
  wait "$child"
}

# config_cap_seconds CONFIG_ID: the per-config cap, in seconds. An explicit
# --config-cap-min wins; otherwise derive it from the config's own duration
# and drain plus slack for build, cluster start, WAL dump and checker.
config_cap_seconds() {
  if [[ $CONFIG_CAP_MIN -gt 0 ]]; then
    echo $((CONFIG_CAP_MIN * 60))
    return
  fi
  if $DRY_RUN; then
    echo 300
    return
  fi
  python3 -I -c '
import json,sys
cs=json.load(open(sys.argv[1]))
c=next((x for x in cs if x["id"]==sys.argv[2]),None)
if c is None: print(1800); sys.exit()
print(int((c["duration_ms"]+c["drain_ms"])/1000)+600)
' "$CONFIG_FILE" "$1"
}

free_gb() { df -g . | tail -1 | awk '{print $4}'; }

if [[ ! -f "$CONFIG_FILE" ]]; then
  echo "no such config file: $CONFIG_FILE" >&2
  exit 2
fi

EXPERIMENT=$(python3 -I -c 'import json,sys; cs=json.load(open(sys.argv[1])); print(cs[0]["experiment"])' "$CONFIG_FILE")

# Dirty-tree guard: a research artifact that says "reproduce at commit X"
# has to mean it. --dry-run can go from a dirty tree.
if ! $DRY_RUN; then
  if ! git diff --quiet || ! git diff --cached --quiet; then
    echo "working tree is dirty; commit or stash before a real sweep" >&2
    exit 2
  fi
fi

# --skip mode: write a SKIP marker for the named config and exit.
if [[ -n "$SKIP_ID" ]]; then
  SKIP_DIR="results/experiments/$EXPERIMENT/$SKIP_ID"
  mkdir -p "$SKIP_DIR"
  printf 'skipped by sweep.sh --skip at %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"$SKIP_DIR/SKIP"
  echo "SKIP $SKIP_ID"
  exit 0
fi

# Build binaries once for the whole sweep (lib.sh's setup_run honors BIN).
BIN="${BIN:-$(mktemp -d)}"
export BIN
trap 'rm -rf "$BIN"' EXIT
(
  cd "$ROOT"
  go build -o "$BIN/storage" ./cmd/storage &&
  go build -o "$BIN/workload" ./cmd/workload &&
  go build -o "$BIN/waldump" ./tools/waldump &&
  go build -o "$BIN/checker" ./tools/checker &&
  go build -o "$BIN/faultstats" ./tools/faultstats
) || { echo "build failed" >&2; exit 2; }

CONFIG_IDS=$(python3 -I -c 'import json,sys; cs=json.load(open(sys.argv[1])); print("\n".join(c["id"] for c in cs))' "$CONFIG_FILE")

TOTAL=$(echo "$CONFIG_IDS" | wc -l | tr -d ' ')
IDX=0
FAILED=0
SKIPPED=0
TIMED_OUT=0
RETRIES_EXHAUSTED=0
BUDGET_HIT=0
DISK_HIT=0

for CONFIG_ID in $CONFIG_IDS; do
  IDX=$((IDX + 1))
  DIR="results/experiments/$EXPERIMENT/$CONFIG_ID"

  if [[ -f "$DIR/DONE" ]]; then
    echo "[$IDX/$TOTAL] DONE already: $CONFIG_ID"
    continue
  fi
  if [[ -f "$DIR/SKIP" ]]; then
    echo "[$IDX/$TOTAL] SKIP marker: $CONFIG_ID"
    SKIPPED=$((SKIPPED + 1))
    continue
  fi

  # Budget and disk are checked before each config, not only at the start:
  # both are what actually ran the bill up or wedged the sweep before.
  if [[ $BUDGET_MIN -gt 0 ]]; then
    ELAPSED_MIN=$(( ($(date +%s) - SWEEP_START) / 60 ))
    if [[ $ELAPSED_MIN -ge $BUDGET_MIN ]]; then
      echo "BUDGET EXHAUSTED: ${ELAPSED_MIN}min of ${BUDGET_MIN}min used; stopping before $CONFIG_ID"
      echo "  remaining configs are untouched and resumable"
      BUDGET_HIT=1
      break
    fi
  fi
  if [[ $MIN_FREE_GB -gt 0 ]] && [[ $(free_gb) -lt $MIN_FREE_GB ]]; then
    echo "DISK LOW: $(free_gb)GB free, need ${MIN_FREE_GB}GB; stopping before $CONFIG_ID"
    DISK_HIT=1
    break
  fi

  CAP=$(config_cap_seconds "$CONFIG_ID")
  echo "[$IDX/$TOTAL] running: $CONFIG_ID (cap ${CAP}s)"

  # Dry-run: override max-commits/duration with small values via env, shaped
  # as the lib expects. Easier than rewriting the config file.
  if $DRY_RUN; then
    DRY_OVERRIDE=1 run_capped "$CAP" bash "$LIB_DIR/run_experiment.sh" "$CONFIG_FILE" "$CONFIG_ID"
  else
    run_capped "$CAP" bash "$LIB_DIR/run_experiment.sh" "$CONFIG_FILE" "$CONFIG_ID"
  fi
  if [[ $? -eq 124 ]]; then
    echo "[$IDX/$TOTAL] TIMED OUT: $CONFIG_ID (no DONE; left for a later resume)"
    TIMED_OUT=$((TIMED_OUT + 1))
    continue
  fi

  if [[ -f "$DIR/NEEDS_RETRY" ]]; then
    # Exactly one retry, hard-bounded at RETRY_CAP_SECONDS (default 300).
    #
    # The previous code gave the retry $CAP, derived from the config file's own
    # duration and drain. But the retry runs with RETRY_MULT=10, and because
    # drain == txn_timeout by invariant (see gen_configs.py), its drain is also
    # 10x. A config with a 1000s timeout therefore needed ~197 minutes and was
    # allowed ~42: the retry could never finish, was killed at the cap every
    # time, and wrote no DONE. It could only burn the cap. Observed on
    # e1-think30000ms-locking-s1, which cost 42 minutes to produce nothing.
    #
    # So: bound the retry at 5 minutes, and if it does not produce a DONE in
    # that window, stop entirely and record the first attempt as terminal. A
    # configuration that abandons deterministically will abandon again, so a
    # longer retry buys nothing; and leaving no DONE means every later resume
    # retries it forever.
    # Bound the retry by the duration the config itself declares, not by a
    # multiplied one: a run that stalls past its own declared duration plus
    # drain is stalling, and gets killed. $CAP is duration + drain + slack for
    # build, cluster start, WAL dump and checker -- the same bound attempt 1
    # got, which attempt 1 met.
    RETRY_CAP=${RETRY_CAP_SECONDS:-$CAP}
    ABANDON_PCT=$(sed 's/^abandoned_pct=//' "$DIR/NEEDS_RETRY")
    echo "[$IDX/$TOTAL] NEEDS_RETRY: $CONFIG_ID (abandoned=${ABANDON_PCT}%); one retry, capped ${RETRY_CAP}s (declared duration + drain + slack)"
    STAMP=$(date -u +%Y%m%dT%H%M%SZ)
    mv "$DIR" "${DIR}-invalid-$STAMP"
    # DRY_OVERRIDE must carry into the retry too, or a dry run's retry escapes
    # the small-value caps and uses the full config times the retry multiplier.
    # No RETRY_MULT and no DURATION_MULT. Multiplying the txn timeout was the
    # root cause: drain == txn_timeout by invariant, so a 10x timeout makes the
    # drain 10x, and the retry then cannot finish inside the duration the
    # config declares -- a "more generous" retry is guaranteed to stall. The
    # retry runs the declared configuration, which is what a retry is for when
    # the first attempt was flaky.
    DRY_OVERRIDE=$($DRY_RUN && echo 1 || echo 0) \
      run_capped "$RETRY_CAP" bash "$LIB_DIR/run_experiment.sh" "$CONFIG_FILE" "$CONFIG_ID"
    RETRY_RC=$?

    if [[ ! -f "$DIR/DONE" ]]; then
      # Killed at the cap, or finished still over the abandonment threshold.
      # Either way this is terminal: stop, and say so in the DONE marker so no
      # later resume picks it up again.
      mkdir -p "$DIR"
      REASON=$([[ $RETRY_RC -eq 124 ]] \
        && echo "retry stalled past ${RETRY_CAP}s (declared duration + drain + slack), killed" \
        || echo "retry completed, still over threshold")
      {
        printf 'checker=UNKNOWN abandoned_pct=%s terminal: %s; first attempt preserved in %s\n' \
          "$ABANDON_PCT" "$REASON" "$(basename "${DIR}-invalid-$STAMP")"
      } >"$DIR/DONE"
      rm -f "$DIR/NEEDS_RETRY"
      echo "[$IDX/$TOTAL] TERMINAL: $CONFIG_ID ($REASON, abandoned=${ABANDON_PCT}%); not retried again"
      RETRIES_EXHAUSTED=$((RETRIES_EXHAUSTED + 1))
    fi
  fi

  if [[ ! -f "$DIR/DONE" ]]; then
    FAILED=$((FAILED + 1))
    echo "[$IDX/$TOTAL] FAILED: $CONFIG_ID (no DONE written; see $DIR)"
  fi
done

# Archived attempts (-invalid- from the retry path, -superseded- from
# run_experiment.sh) keep their DONE marker, so a bare glob over */DONE
# overcounts progress. Exclude them by name.
DONE_NOW=$(ls results/experiments/"$EXPERIMENT"/*/DONE 2>/dev/null \
  | grep -vE -- '-(invalid|superseded)-' | wc -l | tr -d ' ')
echo "sweep complete: $TOTAL total, $DONE_NOW done, $SKIPPED skipped, $FAILED failed, $TIMED_OUT timed out, $RETRIES_EXHAUSTED terminal after retry"
echo "wall clock: $(( ($(date +%s) - SWEEP_START) / 60 ))min"
[[ $BUDGET_HIT -eq 1 ]] && echo "stopped early: budget exhausted; rerun the same command to resume"
[[ $DISK_HIT -eq 1 ]] && echo "stopped early: free disk below ${MIN_FREE_GB}GB; free space then rerun to resume"
if [[ $FAILED -gt 0 || $SKIPPED -gt 0 || $TIMED_OUT -gt 0 || $BUDGET_HIT -eq 1 || $DISK_HIT -eq 1 ]]; then
  exit 1
fi
