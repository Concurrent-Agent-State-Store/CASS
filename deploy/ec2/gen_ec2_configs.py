#!/usr/bin/env python3
"""Generate the reduced config list used for the EC2 runs (issue #12, part E).

The committed scripts/experiments/e1.json is 54 configs and its think-30s
entries carry a 50-minute drain each (drain = txn_timeout = 5 * think *
agents), which is hours of instance time on its own. The EC2 runs answer one
narrower question -- what does real network latency cost, against loopback on
identical hardware -- so they use a subset: fewer think values, one seed, no
think-30s.

Config shape comes from scripts/experiments/gen_configs.py, imported rather
than copied, so an EC2 config and a local one differ only in which points are
covered and never in how a point is defined.

Usage:
  gen_ec2_configs.py --experiment ec2net  --out /path/ec2net.json
  gen_ec2_configs.py --experiment ec2loop --out /path/ec2loop.json --think 0,100,1000,5000
"""
import argparse
import importlib.util
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
GEN = os.path.join(ROOT, "scripts", "experiments", "gen_configs.py")


def load_gen():
    spec = importlib.util.spec_from_file_location("cass_gen_configs", GEN)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--experiment", required=True,
                    help="experiment name; also the results/experiments/<name> folder")
    ap.add_argument("--out", required=True)
    ap.add_argument("--think", default="0,100,1000,5000",
                    help="comma-separated think times in ms")
    ap.add_argument("--seeds", default="1", help="comma-separated seeds")
    ap.add_argument("--strategies", default="baseline,occ,locking")
    args = ap.parse_args()

    gen = load_gen()
    thinks = [int(x) for x in args.think.split(",") if x != ""]
    seeds = [int(x) for x in args.seeds.split(",") if x != ""]
    strategies = [s for s in args.strategies.split(",") if s != ""]

    cfgs = []
    for strategy in strategies:
        for think_ms in thinks:
            for seed in seeds:
                cid = f"{args.experiment}-think{think_ms}ms-{strategy}-s{seed}"
                cfgs.append(gen.mk_config(
                    experiment=args.experiment,
                    config_id=cid,
                    strategy=strategy,
                    think_ms=think_ms,
                    seed=seed,
                    repeat=seed,
                    **gen.E1_DEFAULTS,
                ))
    with open(args.out, "w") as f:
        json.dump(cfgs, f, indent=2)
        f.write("\n")
    print(f"wrote {len(cfgs)} configs to {args.out}")
    for c in cfgs:
        print(f"  {c['id']}  think={c['think_ms']}ms drain={c['drain_ms']}ms")


if __name__ == "__main__":
    sys.exit(main())
