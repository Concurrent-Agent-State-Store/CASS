# Remote-cluster primitives for the CASS sweeps (issue #12, part E).
# Sourced by scripts/experiments/run_experiment.sh when CASS_CLUSTER_LIB
# points here, AFTER scripts/experiments/lib.sh. Every function below shadows
# one from scripts/faults/lib.sh so the sweep drives three storage nodes on a
# separate instance instead of on this host. Bash resolves the later
# definition, which is the same trick scripts/experiments/lib.sh already uses.
#
# Why only the storage nodes move: CASS routes client-side. pkg/client picks
# the owning node with ring.OwnerNode(key) and talks to it directly; storage
# nodes never contact one another. So workload-to-storage is the only network
# path a transaction ever takes, and putting the three nodes on one remote
# instance exercises all of it. See deploy/ec2/README.md.
#
# Needs, from the environment:
#   STORE_PRIV   private IP of the storage instance
#   CASS_KEY     ssh private key on this machine
#   REMOTE_BIN   folder on the storage instance holding `storage` and `waldump`
#   MAP          shard map naming STORE_PRIV:8081-8083 (set below)

: "${STORE_PRIV:?lib_ec2.sh needs STORE_PRIV}"
: "${CASS_KEY:=$HOME/.ssh/cass-sweep-key.pem}"
: "${REMOTE_BIN:=/home/ec2-user/bin}"
: "${REMOTE_DATA:=/home/ec2-user/cass-data}"
: "${REMOTE_CTL:=/home/ec2-user/node-ctl.sh}"

MAP=${CASS_SHARD_MAP:-config/shards.ec2.runtime.json}

# rsh: -n matters. Without it ssh keeps the session open once the remote
# command has backgrounded a long-lived process, and start_node never
# returns. None of the commands here read stdin.
rsh() {
  ssh -n -i "$CASS_KEY" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    -o LogLevel=ERROR -o ConnectTimeout=10 -o ServerAliveInterval=20 \
    ec2-user@"$STORE_PRIV" "$@"
}

# Processes are matched by executable name (pkill -x storage), never by
# command line (pkill -f). A -f pattern naming the storage path also matches
# the remote shell that carries the pattern itself, so `pkill -f` killed its
# own ssh session and `pgrep -f` always found one "node" running. -x matches
# comm, which is "storage" for a node and "bash" for the shell.

# start_node I [FLAGS...]: start node I on the storage instance through
# node-ctl.sh, which daemonizes it and confirms it is serving before
# returning. Anything wrong with the node is an error here, not a timeout
# later in wait_healthy.
start_node() {
  local i=$1
  shift
  rsh "REMOTE_BIN='$REMOTE_BIN' REMOTE_DATA='$REMOTE_DATA' bash '$REMOTE_CTL' start '$i' '$STRATEGY' '$TTL' '$MAX_LIFE' $*" ||
    { echo "lib_ec2: could not start node-$i on $STORE_PRIV" >&2; exit 2; }
  # NODE_PIDS is what the stock cleanup() iterates. Keep it empty: these pids
  # live on another machine, and killing that number here would hit whatever
  # local process happens to own it. stop_cluster works by name instead.
  NODE_PIDS[$((i - 1))]=""
}

# wait_healthy PORT: same contract as the local one, but over the network.
wait_healthy() {
  local n
  for n in $(seq 200); do
    curl -sf --max-time 2 "http://$STORE_PRIV:$1/healthz" >/dev/null 2>&1 && return 0
    sleep 0.1
  done
  echo "node on $STORE_PRIV:$1 never became healthy" >&2
  rsh "tail -n 20 '$REMOTE_DATA'/node-*.log" >&2 2>/dev/null || true
  return 1
}

# A port on the storage instance is busy if it answers from here.
port_busy() { curl -sf --max-time 2 -o /dev/null "http://$STORE_PRIV:$1/healthz" 2>/dev/null; }

# refuse_busy_ports: the storage ports live on the remote host, the workload's
# metrics port on this one, so each is checked where it actually is.
refuse_busy_ports() {
  local p
  for p in "${PORTS[@]}"; do
    if port_busy "$p"; then
      echo "port $p on $STORE_PRIV is already serving; run deploy/ec2/lib_ec2 stop or check the instance" >&2
      exit 2
    fi
  done
  if (exec 3<>"/dev/tcp/127.0.0.1/${METRICS_PORT:-9200}") 2>/dev/null; then
    echo "metrics port ${METRICS_PORT:-9200} is in use on this host" >&2
    exit 2
  fi
}

# kill_stale_cass: clear orphan nodes left by an interrupted config, remotely.
kill_stale_cass() {
  rsh "REMOTE_DATA='$REMOTE_DATA' bash '$REMOTE_CTL' stop" >/dev/null 2>&1 || true
  local tries p busy
  for tries in 1 2 3 4 5 6; do
    busy=0
    for p in "${PORTS[@]}"; do port_busy "$p" && busy=1 && break; done
    [[ $busy -eq 0 ]] && return 0
    sleep 0.5
  done
}

# stop_cluster: SIGTERM remotely and wait, so every WAL is closed and fsynced
# before dump_wals reads it. SIGKILL only as a fallback after 10 s.
stop_cluster() {
  rsh "REMOTE_DATA='$REMOTE_DATA' bash '$REMOTE_CTL' stop" >/dev/null 2>&1 || true
  local i
  for i in 0 1 2; do NODE_PIDS[$i]=""; done
}

# dump_wals: run waldump on the storage instance and stream each dump back,
# then bring the node logs over too so a failed run can be read here.
dump_wals() {
  local i
  for i in 1 2 3; do
    rsh "'$REMOTE_BIN/waldump' '$REMOTE_DATA/data-$i/WAL'" >"$OUT/wal-node-$i.jsonl" ||
      { echo "waldump node-$i on $STORE_PRIV failed" >&2; exit 2; }
    rsh "cat '$REMOTE_DATA/node-$i.log' 2>/dev/null" >"$OUT/node-$i.log" 2>/dev/null || true
  done
  # Fresh data dirs for the next config: run_experiment.sh expects every run
  # to start from empty state, and these live on the other machine.
  rsh "REMOTE_DATA='$REMOTE_DATA' bash '$REMOTE_CTL' clean" >/dev/null 2>&1 || true
}

# cleanup: the stock one kills local pids and removes $WORK. The nodes are
# remote, so stop them there as well.
cleanup() {
  stop_cluster
  [[ -n "${WORKLOAD_PID:-}" ]] && kill -9 "$WORKLOAD_PID" 2>/dev/null
  [[ -n "${WORK:-}" ]] && rm -rf "$WORK"
  WORK=""
}
