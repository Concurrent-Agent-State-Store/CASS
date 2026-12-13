#!/usr/bin/env python3
"""Compare two results trees config by config (issue #12, part E).

Built for loopback against network on one EC2 instance pair, but it will
compare any two trees that share config ids apart from the experiment prefix.

  compare.py results/experiments/ec2loop results/experiments/ec2net

Metrics come from the history files, following the definitions in
docs/plan-12-experiments.md:

  throughput      txn_done events per second inside the measured window
  window          from 10% of the run's length after the first event (warm-up
                  dropped) to the last txn_done
  conflict rate   (commit_conflict + commit_rejected + lease_expired) per
                  txn_done
  commit success  commit_ok per commit_invoke

Only configs present and DONE in both trees are compared; anything else is
listed separately rather than quietly dropped.
"""
import argparse
import collections
import glob
import json
import os
import sys

RETRY_EVENTS = ("commit_conflict", "commit_rejected", "lease_expired")

# Archived attempts keep their DONE marker, so a bare */DONE glob counts them
# as completions. sweep.sh moves a retried run to <config>-invalid-<UTC> and
# run_experiment.sh (since 3ee8ff5) moves a superseded one to
# <config>-superseded-<UTC>-<pid>. Both are history, not results: counting
# them inflates the seed count silently rather than raising an error.
ARCHIVED = ("-invalid-", "-superseded-")


def is_archived(name):
    return any(marker in name for marker in ARCHIVED)


def load_run(d):
    """Metrics for one run folder, or None if it has no usable history."""
    hist = glob.glob(os.path.join(d, "history-*.jsonl"))
    if not hist:
        return None
    counts = collections.Counter()
    ts = []
    done_ts = []
    for path in hist:
        with open(path) as f:
            for line in f:
                line = line.strip()
                if not line:
                    continue
                try:
                    e = json.loads(line)
                except json.JSONDecodeError:
                    continue
                ev = e.get("event")
                counts[ev] += 1
                t = e.get("ts")
                if t is None or ev == "final_state":
                    continue
                ts.append(t)
                if ev == "txn_done":
                    done_ts.append(t)
    if not ts or not done_ts:
        return None
    first, last_done = min(ts), max(done_ts)
    # Drop the first 10% of the run as warm-up, as the plan specifies.
    warm = first + int((last_done - first) * 0.10)
    in_window = [t for t in done_ts if t >= warm]
    secs = (last_done - warm) / 1000.0
    thr = len(in_window) / secs if secs > 0 else float("nan")
    done = counts["txn_done"] or 1
    retries = sum(counts[e] for e in RETRY_EVENTS)
    cfgs = glob.glob(os.path.join(d, "run-*.json"))
    cfg = json.load(open(cfgs[0])) if cfgs else {}
    return dict(
        throughput=thr,
        window_s=secs,
        txn_done=counts["txn_done"],
        conflicts=retries,
        conflict_rate=retries / done,
        commit_ok=counts["commit_ok"],
        commit_invoke=counts["commit_invoke"],
        commit_success=counts["commit_ok"] / (counts["commit_invoke"] or 1),
        abandoned=counts["txn_abandoned"],
        instance=cfg.get("instanceType", "?"),
        shards=os.path.basename(cfg.get("shards", "?")),
        think_ms=cfg.get("thinkMs", 0) // 1_000_000,
        strategy=cfg.get("strategy", "?"),
    )


def collect(tree):
    """config-id-without-prefix -> metrics, for every DONE run under tree."""
    out = {}
    for d in sorted(glob.glob(os.path.join(tree, "*"))):
        if not os.path.isdir(d) or not os.path.exists(os.path.join(d, "DONE")):
            continue
        name = os.path.basename(d)
        if is_archived(name):
            continue
        key = name.split("-", 1)[1] if "-" in name else name
        m = load_run(d)
        if m:
            m["dir"] = name
            out[key] = m
    return out


def pct(a, b):
    return float("nan") if not b else (a - b) / b * 100.0


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("baseline_tree", help="the reference tree, e.g. the loopback one")
    ap.add_argument("other_tree", help="the tree to compare against it, e.g. the network one")
    ap.add_argument("--csv", help="also write a CSV here")
    args = ap.parse_args()

    a = collect(args.baseline_tree)
    b = collect(args.other_tree)
    shared = sorted(set(a) & set(b), key=lambda k: (a[k]["strategy"], a[k]["think_ms"]))

    la, lb = os.path.basename(args.baseline_tree.rstrip("/")), os.path.basename(args.other_tree.rstrip("/"))
    print(f"{la} ({len(a)} runs) against {lb} ({len(b)} runs); {len(shared)} shared\n")
    hdr = (f"{'config':28} {'strat':9} {'think':>7} "
           f"{la[:9]+' tps':>14} {lb[:9]+' tps':>14} {'delta':>9} "
           f"{'conf/txn A':>11} {'conf/txn B':>11}")
    print(hdr)
    print("-" * len(hdr))
    rows = []
    for k in shared:
        x, y = a[k], b[k]
        d = pct(y["throughput"], x["throughput"])
        print(f"{k:28} {x['strategy']:9} {x['think_ms']:>6}ms "
              f"{x['throughput']:>14.2f} {y['throughput']:>14.2f} {d:>8.1f}% "
              f"{x['conflict_rate']:>11.2f} {y['conflict_rate']:>11.2f}")
        rows.append([k, x["strategy"], x["think_ms"], x["throughput"], y["throughput"], d,
                     x["conflict_rate"], y["conflict_rate"], x["txn_done"], y["txn_done"],
                     x["commit_success"], y["commit_success"], x["shards"], y["shards"]])

    only_a, only_b = sorted(set(a) - set(b)), sorted(set(b) - set(a))
    if only_a:
        print(f"\nonly in {la}: {', '.join(only_a)}")
    if only_b:
        print(f"only in {lb}: {', '.join(only_b)}")

    if shared:
        print("\nthroughput delta by strategy (negative means slower over the network):")
        by = collections.defaultdict(list)
        for k in shared:
            by[a[k]["strategy"]].append(pct(b[k]["throughput"], a[k]["throughput"]))
        for s, v in sorted(by.items()):
            print(f"  {s:9} mean {sum(v)/len(v):+7.1f}%   per config " +
                  " ".join(f"{x:+.1f}%" for x in v))

    if args.csv:
        import csv
        with open(args.csv, "w", newline="") as f:
            w = csv.writer(f)
            w.writerow(["config", "strategy", "think_ms", f"{la}_tps", f"{lb}_tps",
                        "delta_pct", f"{la}_conflict_per_txn", f"{lb}_conflict_per_txn",
                        f"{la}_txn_done", f"{lb}_txn_done",
                        f"{la}_commit_success", f"{lb}_commit_success",
                        f"{la}_shards", f"{lb}_shards"])
            w.writerows(rows)
        print(f"\nwrote {args.csv}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
