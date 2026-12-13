#!/usr/bin/env bash
# Node control on the storage instance (issue #12, part E).
# provision.sh copies this to /home/ec2-user/node-ctl.sh; lib_ec2.sh calls it
# over ssh. It exists so that starting a node is one short, quoted-once
# command: building the same thing inline in an ssh string needs three levels
# of quoting and silently loses the detachment that keeps the node alive once
# the ssh session closes.
#
#   node-ctl.sh start I STRATEGY TTL MAX_LIFE [extra storage flags...]
#   node-ctl.sh stop            SIGTERM every node, wait, then SIGKILL
#   node-ctl.sh status          one line per listening node
#   node-ctl.sh clean           remove data dirs and logs
#
# Processes are matched with `pkill -x storage`, by executable name. A
# `pkill -f <path>` pattern also matches the shell carrying the pattern, so it
# kills its own ssh session.
set -u

BIN=${REMOTE_BIN:-/home/ec2-user/bin}
DATA=${REMOTE_DATA:-/home/ec2-user/cass-data}

case "${1:-}" in
  start)
    i=${2:?node index}; strategy=${3:?strategy}; ttl=${4:?ttl}; maxlife=${5:?max lifetime}
    shift 5
    mkdir -p "$DATA/data-$i"
    # setsid puts the node in its own session so closing ssh cannot SIGHUP it;
    # nohup covers the window before setsid takes effect; the redirections
    # release ssh's stdin, stdout and stderr, without which ssh waits for the
    # channel to close and the caller hangs forever.
    setsid nohup "$BIN/storage" \
      --strategy "$strategy" --node-id "node-$i" --port "808$i" \
      --shards "$BIN/shards.json" --data-dir "$DATA/data-$i" \
      --lease-ttl "$ttl" --lease-max-lifetime "$maxlife" "$@" \
      >"$DATA/node-$i.log" 2>&1 </dev/null &
    pid=$!
    disown "$pid" 2>/dev/null || true
    # Confirm it is actually serving before returning, so a start that failed
    # (a bad flag, a port still held) is an error here rather than a
    # mysterious health-check timeout in the caller.
    for _ in $(seq 100); do
      if curl -sf --max-time 1 "http://127.0.0.1:808$i/healthz" >/dev/null 2>&1; then
        echo "node-$i up (pid $pid)"
        exit 0
      fi
      kill -0 "$pid" 2>/dev/null || { echo "node-$i died on startup:" >&2; tail -5 "$DATA/node-$i.log" >&2; exit 1; }
      sleep 0.1
    done
    echo "node-$i never answered /healthz:" >&2
    tail -5 "$DATA/node-$i.log" >&2
    exit 1
    ;;
  stop)
    pkill -TERM -x storage 2>/dev/null
    for _ in $(seq 100); do pgrep -x storage >/dev/null || break; sleep 0.1; done
    pkill -9 -x storage 2>/dev/null
    echo "stopped"
    ;;
  status)
    for i in 1 2 3; do
      body=$(curl -sf --max-time 1 "http://127.0.0.1:808$i/healthz" 2>/dev/null) &&
        echo "node-$i $body" || echo "node-$i down"
    done
    ;;
  clean)
    rm -rf "${DATA:?}"/data-* "$DATA"/node-*.log
    echo cleaned
    ;;
  *)
    echo "usage: node-ctl.sh start I STRATEGY TTL MAX_LIFE [flags] | stop | status | clean" >&2
    exit 2
    ;;
esac
