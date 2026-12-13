#!/usr/bin/env python3
"""Generate e1.json and e2.json config lists for the #12 experiments.

Writes to scripts/experiments/e1.json and scripts/experiments/e2.json.
Usage: python3 scripts/experiments/gen_configs.py
"""
import json
import os
import sys

SEEDS = [1, 2, 3]
STRATEGIES = ["baseline", "occ", "locking"]

# One lease TTL throughout, per the Decisions section. Picked long enough that
# a 30 s-think agent does not lose its lease mid-think under reasonable
# scheduling, short enough that the lease retry gap stays small.
LEASE_TTL_MS = 5000

# E1: think-time sweep. Hold agents=20, keys=10, hot_p=0.5.
E1_THINK = [0, 100, 1000, 5000, 30000]
E1_THINK_FILE = "results/llm/occ/think-times.json"
E1_DEFAULTS = dict(agents=20, keys=10, hot_p=0.5)

# E2: contention sweep. Default (agents=20, keys=10, hot_p=0.5, think=1000)
# then vary one factor at a time. The default itself is deduplicated across
# the three sub-sweeps.
E2_DEFAULT = dict(agents=20, keys=10, hot_p=0.5, think_ms=1000)
E2_AGENTS = [5, 20, 50]
E2_KEYS = [1, 10, 1000]
E2_HOT_P = [0.0, 0.5, 0.9]


def tx_timeout_ms(think_ms, agents):
    """`max(60s, 5 * think * agents)` per the Decisions section."""
    return max(60_000, 5 * think_ms * agents)


def drain_ms(think_ms):
    """How long to let in-flight transactions finish after --duration expires.

    Drain was originally set equal to tx_timeout_ms, which is wrong by orders
    of magnitude: tx_timeout bounds one transaction's whole lifetime including
    retries, while drain only has to outlast the attempts already in flight at
    the cutoff. At think=30s with 20 agents the old value was 3000s per config,
    against a 900s duration -- so the tail of the sweep was mostly spent
    waiting. Two think steps plus slack covers an agent that was mid-think when
    duration expired, and the 60s floor keeps short-think runs comfortable.
    """
    return max(60_000, 2 * think_ms + 10_000)


def mk_config(experiment, config_id, strategy, agents, keys, hot_p, think_ms,
              think_file="", seed=1, repeat=1):
    tt = tx_timeout_ms(think_ms if think_file == "" else 1000, agents)
    return dict(
        id=config_id,
        experiment=experiment,
        strategy=strategy,
        agents=agents,
        keys=keys,
        hot_p=hot_p,
        think_ms=think_ms,
        think_file=think_file,
        lease_ttl_ms=LEASE_TTL_MS,
        max_commits=200,
        duration_ms=15 * 60 * 1000,
        txn_timeout_ms=tt,
        drain_ms=drain_ms(think_ms if think_file == "" else 1000),
        metrics_port=9200,
        seed=seed,
        repeat=repeat,
    )


def gen_e1():
    cfgs = []
    for strategy in STRATEGIES:
        for think_ms in E1_THINK:
            for seed in SEEDS:
                cid = f"e1-think{think_ms}ms-{strategy}-s{seed}"
                cfgs.append(mk_config(
                    experiment="e1",
                    config_id=cid,
                    strategy=strategy,
                    think_ms=think_ms,
                    seed=seed,
                    repeat=seed,
                    **E1_DEFAULTS,
                ))
        for seed in SEEDS:
            cid = f"e1-llm-{strategy}-s{seed}"
            cfgs.append(mk_config(
                experiment="e1",
                config_id=cid,
                strategy=strategy,
                think_ms=0,
                think_file=E1_THINK_FILE,
                seed=seed,
                repeat=seed,
                **E1_DEFAULTS,
            ))
    return cfgs


def gen_e2():
    cfgs = []
    # Build deduped set of (agents, keys, hot_p, think_ms) tuples.
    def_t = (E2_DEFAULT["agents"], E2_DEFAULT["keys"], E2_DEFAULT["hot_p"],
             E2_DEFAULT["think_ms"])
    tuples = set([def_t])
    for a in E2_AGENTS:
        tuples.add((a, E2_DEFAULT["keys"], E2_DEFAULT["hot_p"], E2_DEFAULT["think_ms"]))
    for k in E2_KEYS:
        tuples.add((E2_DEFAULT["agents"], k, E2_DEFAULT["hot_p"], E2_DEFAULT["think_ms"]))
    for p in E2_HOT_P:
        tuples.add((E2_DEFAULT["agents"], E2_DEFAULT["keys"], p, E2_DEFAULT["think_ms"]))

    for (a, k, p, t) in sorted(tuples):
        for strategy in STRATEGIES:
            for seed in SEEDS:
                cid = f"e2-a{a}-k{k}-h{int(p*100)}-t{t}-{strategy}-s{seed}"
                cfgs.append(mk_config(
                    experiment="e2",
                    config_id=cid,
                    strategy=strategy,
                    agents=a,
                    keys=k,
                    hot_p=p,
                    think_ms=t,
                    seed=seed,
                    repeat=seed,
                ))
    return cfgs


def main():
    root = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
    out_dir = os.path.join(root, "scripts", "experiments")
    e1 = gen_e1()
    e2 = gen_e2()
    with open(os.path.join(out_dir, "e1.json"), "w") as f:
        json.dump(e1, f, indent=2)
        f.write("\n")
    with open(os.path.join(out_dir, "e2.json"), "w") as f:
        json.dump(e2, f, indent=2)
        f.write("\n")
    print(f"wrote {len(e1)} E1 configs, {len(e2)} E2 configs")


if __name__ == "__main__":
    main()
