#!/usr/bin/env python3
"""E2 contention curve for one results tree (issue #12, part E2).

Reuses compare.py's load_run/collect so the window, conflict-rate and
commit-success definitions cannot drift between the two tools. E2 varies one
knob at a time around a default point, so the interesting quantity is the
locking/OCC throughput ratio at each point, not an absolute rate.

  e2_curve.py results/experiments/ec2/ec2e2
"""
import argparse
import os
import re
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from compare import collect  # noqa: E402

KEY = re.compile(r"^a(\d+)-k(\d+)-h(\d+)-t(\d+)-(\w+)-s(\d+)$")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("tree")
    ap.add_argument("--replicate", help="tree holding the E1 default point")
    a = ap.parse_args()

    runs = collect(a.tree)
    points = {}
    for key, m in runs.items():
        g = KEY.match(key)
        if not g:
            print(f"  unparsed config id, skipped: {key}", file=sys.stderr)
            continue
        agents, keys, hot, think, strat, _seed = g.groups()
        points.setdefault((int(agents), int(keys), int(hot), int(think)), {})[strat] = m

    print(f"{'point':<22} {'strategy':<9} {'thr/s':>8} {'win_s':>7} "
          f"{'done':>6} {'cf/txn':>7} {'commit_ok':>9} {'aband':>6}")
    print("-" * 78)
    for p in sorted(points):
        label = f"a{p[0]}-k{p[1]}-h{p[2]}-t{p[3]}"
        for strat in ("baseline", "occ", "locking"):
            m = points[p].get(strat)
            if not m:
                print(f"{label:<22} {strat:<9} {'MISSING':>8}")
                continue
            print(f"{label:<22} {strat:<9} {m['throughput']:>8.2f} "
                  f"{m['window_s']:>7.1f} {m['txn_done']:>6} "
                  f"{m['conflict_rate']:>7.3f} {m['commit_success']:>9.3f} "
                  f"{m['abandoned']:>6}")
            label = ""
        print()

    print("\nlocking / OCC throughput ratio (>1 means locking is faster)")
    print(f"{'point':<22} {'occ':>8} {'locking':>8} {'ratio':>7}")
    print("-" * 48)
    for p in sorted(points):
        o, l = points[p].get("occ"), points[p].get("locking")
        if not (o and l):
            continue
        label = f"a{p[0]}-k{p[1]}-h{p[2]}-t{p[3]}"
        print(f"{label:<22} {o['throughput']:>8.2f} {l['throughput']:>8.2f} "
              f"{l['throughput'] / o['throughput']:>7.3f}")

    if a.replicate:
        rep = collect(a.replicate)
        # The E2 default point and E1's think=1000ms point are the same
        # configuration reached by two different generators, run hours apart.
        # Agreement between them bounds run-to-run noise; it is not a check of
        # either generator, since both read the same defaults.
        print("\nreplicate: E2 default point vs the E1 think=1000ms point")
        print(f"{'strategy':<9} {'E2':>8} {'E1':>8} {'diff %':>8}")
        print("-" * 36)
        for strat in ("baseline", "occ", "locking"):
            e2 = next((m for k, m in runs.items()
                       if k.startswith("a20-k10-h50-t1000-" + strat)), None)
            e1 = next((m for k, m in rep.items()
                       if k.startswith("think1000ms-" + strat)), None)
            if not (e2 and e1):
                print(f"{strat:<9} {'MISSING':>8}")
                continue
            d = (e2["throughput"] - e1["throughput"]) / e1["throughput"] * 100
            print(f"{strat:<9} {e2['throughput']:>8.2f} "
                  f"{e1['throughput']:>8.2f} {d:>+8.2f}")


if __name__ == "__main__":
    main()
