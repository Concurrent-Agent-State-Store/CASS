# Shared functions for the experiment sweeps (issue #12). Sourced, not run.
#
# Sources scripts/faults/lib.sh first for the cluster primitives (start_cluster,
# stop_cluster, wait_healthy, run_workload, wait_workload, dump_wals, run_checker,
# cleanup), then redefines setup_run and finish so the experiments write under
# results/experiments/ instead of results/faults/. Bash resolves the later
# definition, so experiment code calling setup_run gets this one.
#
# Works with bash 3.2 (macOS). No associative arrays.

# The faults lib does `set -u` and cd's to the repo root; both are fine here.
EXP_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
source "$EXP_DIR/../faults/lib.sh"

# exp_setup_run EXPERIMENT CONFIG_ID STRATEGY: shadow of faults' setup_run.
# Writes to results/experiments/<experiment>/<config_id>/, keeps the same
# WORK/BIN/trap conventions.
setup_run() {
  EXPERIMENT=$1
  CONFIG_ID=$2
  STRATEGY=$3
  case "$STRATEGY" in occ|locking|baseline) ;; *) echo "strategy must be occ, locking or baseline" >&2; exit 2 ;; esac
  STAMP=${STAMP:-$(date -u +%Y%m%dT%H%M%SZ)}
  OUT="results/experiments/$EXPERIMENT/$CONFIG_ID"
  RUN="$CONFIG_ID"
  mkdir -p "$OUT"
  WORK=$(mktemp -d)
  trap cleanup EXIT
  trap 'exit 130' INT TERM
  kill_stale_cass
  refuse_busy_ports
  if [[ -z "${BIN:-}" ]]; then
    BIN="$WORK/bin"
    build_binaries "$BIN"
  fi
  log "$RUN: results in $OUT"
}

# kill_stale_cass: kill any lingering storage/workload binaries from a prior
# failed sweep. The pattern is tight enough to leave unrelated processes
# alone: we only match our own `tmp.*/storage` and `tmp.*/workload` paths,
# which build_binaries always places under $WORK. Runs before the port check
# so the next invocation does not inherit orphans from a disk-full crash.
kill_stale_cass() {
  pkill -9 -f 'tmp[^/]*/storage ' 2>/dev/null || true
  pkill -9 -f 'tmp[^/]*/workload ' 2>/dev/null || true
  # Give the OS a moment to release the listen sockets.
  local tries port
  for tries in 1 2 3 4 5; do
    local any_busy=0
    for port in "${PORTS[@]}" "${METRICS_PORT:-9200}"; do
      if port_busy "$port"; then
        any_busy=1
        break
      fi
    done
    [[ $any_busy -eq 0 ]] && return 0
    sleep 0.5
  done
}

# finish writes the per-experiment summary.md one level up from the config dir,
# and the DONE/SKIP/NEEDS_RETRY sentinel that sweep.sh uses to resume.
#
# Baseline: DONE on checker exit 0 or 1. Only exit 2 blocks it.
# OCC/locking: DONE only on exit 0.
# Any strategy: NEEDS_RETRY instead of DONE when abandoned/(abandoned+done) > 0.01.
finish() {
  local note=${1:-} checker code=0
  case $CHECKER_CODE in 0) checker=PASS ;; 1) checker=FAIL ;; *) checker=ERROR ;; esac

  local abandoned=0 done_count=0 abpct=0
  if [[ -f "$OUT/checker.json" ]]; then
    abandoned=$(json_field "$OUT/checker.json" 'd.get("counts",{}).get("abandoned",0)' 2>/dev/null || echo 0)
    done_count=$(json_field "$OUT/checker.json" 'd.get("counts",{}).get("done",0)' 2>/dev/null || echo 0)
    local total=$((abandoned + done_count))
    if [[ $total -gt 0 ]]; then
      abpct=$(python3 -c "print(round(100*$abandoned/$total, 3))")
    fi
  fi

  local sentinel=DONE
  if [[ $CHECKER_CODE -ge 2 ]]; then
    sentinel=FAIL
    code=1
  elif [[ $CHECKER_CODE -eq 1 && "$STRATEGY" != baseline ]]; then
    sentinel=FAIL
    code=1
  elif python3 -c "import sys; sys.exit(0 if (float('$abpct') > 1.0) else 1)"; then
    sentinel=NEEDS_RETRY
  fi

  if [[ "$sentinel" == DONE ]]; then
    printf 'checker=%s abandoned_pct=%s %s\n' "$checker" "$abpct" "$note" >"$OUT/DONE"
  elif [[ "$sentinel" == NEEDS_RETRY ]]; then
    printf 'abandoned_pct=%s\n' "$abpct" >"$OUT/NEEDS_RETRY"
  fi

  local summary="$ROOT/results/experiments/$EXPERIMENT/summary.md"
  if [[ ! -f "$summary" ]]; then
    printf '| config_id | strategy | checker | abandoned_pct | note |\n|---|---|---|---|---|\n' >"$summary"
  fi
  printf '| %s | %s | %s | %s | %s |\n' "$CONFIG_ID" "$STRATEGY" "$checker" "$abpct" "${note:-$sentinel}" >>"$summary"
  log "$RUN: $sentinel (checker $checker, abandoned $abpct%) ${note:-}"
  return $code
}
