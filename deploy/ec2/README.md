# CASS on EC2 (issue #12, part E)

Scripts that put the experiment sweep on real EC2 instances, and the reason the
deployment has the shape it does.

Everything here drives the committed harness in `scripts/experiments/`
unchanged apart from one opt-in hook (see
[Changes to the harness](#changes-to-the-harness)). There is no Terraform and
no state file: a Learner Lab session expires after about four hours and rotates
credentials, so every script rediscovers what it needs from the `Project=CASS`
tag.

## The shape, and why

CASS routes **client-side**. `pkg/client/client.go` picks the owning node with
`ring.OwnerNode(key)` and sends the request straight to it, and storage nodes
never contact one another — there is no replication, no gossip and no
coordinator hop anywhere in the codebase.

That single fact decides the deployment. The obvious "three storage instances
plus one workload instance" layout is built on the assumption that spreading
the nodes adds inter-node network latency to a transaction. It does not,
because there is no inter-node path to lengthen. Splitting the three nodes
across three instances changes only how much CPU each node gets; every
transaction still makes exactly the same number of network hops.

The one network path a CASS transaction has is **workload to storage node**.
So the deployment is two instances:

| Instance | Tag `Name` | Runs |
|---|---|---|
| workload | `cass-work` | the sweep harness and `cmd/workload` |
| storage | `cass-store` | three storage nodes, ports 8081-8083 |

and the sweep is run twice on that same hardware, in two shapes:

| Shape | Shard map | Transport | What it is |
|---|---|---|---|
| `loopback` | `config/shards.local.json` | `127.0.0.1` | nodes on the workload instance; the laptop's shape, on EC2 hardware |
| `network`  | `config/shards.ec2.runtime.json` | VPC, same AZ | nodes on the storage instance; every request crosses a real NIC |

Running both on the same instance type in the same hour is what makes the
comparison mean something. Comparing EC2 against a laptop would confound the
network with a different CPU, a different Go toolchain and a different disk;
comparing `network` against `loopback` isolates the transport and leaves one
known confound, stated below.

### Known confounds

- **CPU.** In `loopback` the workload and three nodes share two vCPUs; in
  `network` each side has its own two. At think times of 1 s and above the
  agents are asleep for nearly all of the run and this hardly matters, but at
  think 0 ms it does, and the two effects cannot be separated with two
  instances. `cpu.txt` is recorded per run so the size of it is visible.
- **Same availability zone.** Both instances sit in one subnet, so this is the
  same-AZ hop a sane production deployment would have, not a cross-region one.
  Cross-AZ or cross-region latency would be larger; this is the optimistic end
  of "real network".
- **Drain.** Both EC2 legs carry the pre-`16d6137` drain
  (`max(60s, 5 * think * agents)`: 100 s at think 1 s, 500 s at think 5 s)
  rather than the later `max(60s, 2 * think + 10s)`. The two legs are
  compared against each other, so the drain must be identical in both; it was
  not changed mid-experiment. It costs wall clock rather than accuracy, since
  the metrics window ends at the last `txn_done`. A local sweep generated
  after `16d6137` has a different drain from these runs.
- **One seed per point** on EC2 (`--seeds 1` by default). The local sweep
  carries three seeds for the spread; the EC2 runs exist to size the transport
  effect, not to re-establish the statistics.

## Instance type

`m5.large` (2 vCPU, 8 GiB, $0.096/h on-demand in us-east-1).

The Learner Lab allows `t3.medium`, `t3.large` and `m5.large`, and refuses
`m5.xlarge`, `c5.xlarge` and `c5.2xlarge` with `UnauthorizedOperation`. The
t3 family is burstable: a t3 that runs out of CPU credits slows down partway
through a sweep, which would read as a difference between strategies rather
than as throttling. `m5.large` is not burstable, so it is the right choice for
anything being measured, at a small premium over `t3.medium`.

## Cost guards

An instance nobody terminates is the expensive failure here, not the sweep.
The whole sweep is a couple of dollars of instance time; a forgotten
`m5.large` is about $70 a month, plus about $1.60 a month for an abandoned
20 GB volume. So the guards are aimed at the forgotten instance:

| Guard | Where | Does |
|---|---|---|
| `--instance-initiated-shutdown-behavior terminate` | `up.sh` | `shutdown -h now` on the instance deletes it, rather than stopping it |
| `shutdown -h +240` armed in user-data | `up.sh` | the instance powers off (and so deletes itself) four hours after boot even if every script here fails. It is the first thing user-data does, before anything that could fail |
| `DeleteOnTermination=true` | `up.sh` | no orphan EBS volume |
| `Project=CASS` on instances and volumes | `up.sh` | `down.sh` can find strays without `hosts.env` |
| `SHUTDOWN_AFTER=1` | `run_sweep.sh` | **opt-in, default 0.** The instance terminates itself the moment the sweep returns, whatever the hour -- and `DeleteOnTermination` then destroys the results with the root volume. Only set it once the results are already off the box; a human intending to collect in time is not a guard |
| `--budget-min` | `sweep.sh` | whole-sweep wall-clock budget, checked before each config |
| `--config-cap-min` | `sweep.sh` | per-config cap; `run_capped` kills an overrunning run and its children |
| `--min-free-gb` | `sweep.sh` | refuses to start a config with too little disk |
| stall detection | `watch.sh` | shouts if the remote log goes quiet for 8 minutes while the sweep is alive, and if instance state becomes unreadable |

`down.sh` ends by printing every instance in the account, in any state, with
the ones still tagged `Project=CASS` called out separately. Read that list.

**Verifying the shutdown behaviour: do not use `describe-instances`.** It
accepts `InstanceInitiatedShutdownBehavior` as a query field and returns
`None` for it on a running instance, which reads as "not set" and is not. The
authoritative call is per instance:

```bash
aws ec2 describe-instance-attribute --instance-id i-... \
  --attribute instanceInitiatedShutdownBehavior \
  --query 'InstanceInitiatedShutdownBehavior.Value' --output text
```

A guard that reports `None` when it is in fact armed is the same failure shape
as every other one in this project: the check returns a plausible value rather
than an error. Here it errs safe, but the inverse spelling of the same mistake
would read as armed when nothing was.

The four-hour user-data backstop is likewise not visible to `shutdown --show`
on this systemd; read `/run/systemd/shutdown/scheduled`, whose `USEC` field is
epoch microseconds:

```bash
cat /run/systemd/shutdown/scheduled
```

## Running it

```bash
deploy/ec2/up.sh                    # two instances (--one for workload only)
deploy/ec2/provision.sh             # copy the tree, build natively, write the shard map

# loopback shape first: it needs no remote cluster, so it is the safe result
SHUTDOWN_AFTER=0 deploy/ec2/run_sweep.sh loopback ec2loop \
  --budget-min 180 --config-cap-min 12 --min-free-gb 3
deploy/ec2/watch.sh                 # follow it, with stall detection
deploy/ec2/collect.sh               # results land in results/ec2/

# then the network shape on the same instances
SHUTDOWN_AFTER=0 deploy/ec2/run_sweep.sh network ec2net \
  --budget-min 180 --config-cap-min 12 --min-free-gb 3
deploy/ec2/watch.sh
deploy/ec2/collect.sh

deploy/ec2/down.sh --all            # terminate, then read the accounting block
```

`COMMITS_OVERRIDE` defaults to 50, matching the local sweep so the two are
comparable. `CASS_THINK` and `CASS_SEEDS` choose the points.

A sweep is resumable: a config folder with `DONE` is skipped, so if the lab
session expires mid-sweep, run `up.sh`, `provision.sh` and the same
`run_sweep.sh` again and it finishes the rest. `up.sh` restarts a stopped
instance rather than making a new one, which is what Learner Lab leaves behind
when a session ends. Public IPs change after a restart and `hosts.env` is
rewritten; private IPs usually survive.

## The files

| File | Does |
|---|---|
| `common.sh` | shared settings, `ssh_to`, `project_instances`. Sourced by the rest |
| `up.sh` | key pair, security group, instances, `hosts.env`. Idempotent |
| `provision.sh` | copy the tree, build natively, generate the runtime shard map |
| `lib_ec2.sh` | the remote-cluster primitives; shadows `scripts/faults/lib.sh` |
| `node-ctl.sh` | start/stop/status for the nodes, run on the storage host |
| `gen_ec2_configs.py` | the reduced EC2 config list, from `gen_configs.py` |
| `run_sweep.sh` | start a sweep in tmux on the workload instance |
| `watch.sh` | follow the remote log; stall and lost-credentials detection |
| `collect.sh` | copy results back to `results/ec2/` |
| `ssh.sh` | `deploy/ec2/ssh.sh [work\|store]` |
| `down.sh` | terminate everything, then account for it |
| `compare.py` | two results trees side by side: throughput, conflict rate, delta |

`hosts.env` and `cass-sweep-key.pem` are generated and git-ignored.

### How `lib_ec2.sh` works

`scripts/experiments/lib.sh` already shadows `scripts/faults/lib.sh` to move
where results are written; `lib_ec2.sh` uses the same trick one level further
out to move *where the cluster is*. Sourced last, it redefines `start_node`,
`wait_healthy`, `stop_cluster`, `dump_wals`, `port_busy`, `refuse_busy_ports`,
`kill_stale_cass` and `cleanup` to act on the storage instance over ssh, and
points `MAP` at the runtime shard map. `start_cluster`, `run_workload` and
`run_checker` are untouched and keep working, because they only ever call the
functions above or read `$MAP`.

Two things in there are not obvious and were both found the hard way:

- **`ssh -n`.** Without it, ssh keeps the session open after the remote
  command backgrounds a long-lived process, and `start_node` never returns.
- **`pkill -x storage`, never `pkill -f <path>`.** A `-f` pattern naming the
  storage binary also matches the remote shell carrying that pattern, so
  `pkill -f` killed its own ssh session and `pgrep -f` always reported a node
  running. `-x` matches the executable name, which is `storage` for a node and
  `bash` for the shell. It would kill an unrelated process called `storage` on
  that host, which is acceptable on an instance dedicated to being one.

  This one is worth stating as a rule rather than a bug, because it bit this
  project three times in one afternoon, in three different scripts, for one
  reason: **a `-f` pattern matches the command line of any shell that carries
  the pattern, including the one running the `pkill`/`pgrep` itself.** It
  appeared as a `pkill` that killed its own ssh session (here), a `pkill`
  cleanup that killed the next config's cluster as collateral
  (`scripts/experiments`, locally), and a `pgrep -f 'experiments/sweep\.sh'`
  that counted three sweeps where one was running, because ssh command lines
  carried the path. Match on the executable name with `-x` where you can. Where
  you cannot — waiting for a sweep to end, for instance — do not match
  processes at all: `watch.sh` and the chained sweeps wait for `sweep.sh`'s own
  `sweep complete:` line in the log, which no pattern can forge.

### The runtime shard map

`config/shards.ec2.json` ships placeholder hostnames
(`cass-node-1.internal:8080`) that resolve to nothing, and the lab hands out
different private IPs every session, so `provision.sh` generates
`config/shards.ec2.runtime.json` with the real addresses instead of editing the
committed map. Node ids and `vnodes` match the other maps exactly — which is
all `config/shards_test.go` compares — so key ownership is identical and the
test keeps passing.

## Findings that came out of running it

Recorded here because they are properties of the system rather than of the
deployment, and the report wants them.

- **Retry amplification dominates wall clock and abandonment at high think
  times, not the concurrency control.** Under OCC every retry re-runs the
  whole think step, so a conflict at think 5 s costs another 5 s before the
  next commit attempt. `ec2net-think5000ms-occ-s1` was by a wide margin the
  slowest config in the sweep for this reason, and locally
  `e1-think30000ms-occ-s3` abandoned 21.7% of its transactions because the
  drain at the cutoff was shorter than one think-conflict-rethink-commit
  cycle. The practical consequence: when a long-think OCC config shows
  unexpected abandonment, suspect the drain before suspecting the store.
- **A drain of `2 * think + 10s` is not enough for OCC at long think times.**
  It covers one think plus a commit, but the in-flight tail at the cutoff is a
  think, a conflict, a re-think and a commit. This is why the EC2 legs keep
  the longer `max(60s, 5 * think * agents)` drain (see Known confounds).

## Changes to the harness

Two, both small, both needed before the harness runs anywhere but a Mac:

1. `scripts/experiments/sweep.sh`, `free_gb`: `df -g` is a BSD spelling. GNU
   `df` on the instances rejects it, the empty result reads as 0 GB free, and
   the `--min-free-gb` guard then stops the sweep before its first config.
   Replaced with `df -P -k`, which is POSIX and returns the same number on both.
2. `scripts/experiments/run_experiment.sh`: after it sources `lib.sh` it now
   also sources `$CASS_CLUSTER_LIB` when that variable is set. Unset, which is
   every local run, nothing changes.
