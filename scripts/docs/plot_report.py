#!/usr/bin/env python3
"""Generate the two report/deck figures from the committed results tree.

tools/plots emits the per-strategy sweep figures under results/plots/. These two
are presentation figures built on top of the same data: they drop the zero-height
series so the shape of the result is legible at a glance.

  docs/assets/wasted-deck.svg  wasted reasoning per commit, OCC, log scale (E1)
  docs/assets/e2-success.svg   commit success by contention point (E2)
  docs/assets/network-leg.svg  laptop against same-AZ EC2, OCC (network leg)

Both read only committed data. The think=30s OCC point is computed from the run
histories directly, because those runs carry NEEDS_RETRY rather than DONE and so
are excluded from results/plots/e1/aggregates.csv by design.

Usage: python3 -I scripts/docs/plot_report.py [--check]
  --check  regenerate into a temporary directory and diff against the committed
           SVGs, without writing them
"""
import csv, glob, gzip, json, os, sys

import matplotlib
matplotlib.use("Agg")
# Deterministic SVG: fixed element-id salt, and no creation date in the metadata,
# so regenerating from unchanged data reproduces the committed file byte for byte
# and --check is a real test rather than a formality.
matplotlib.rcParams["svg.hashsalt"] = "cass-report"
import matplotlib.pyplot as plt

SVG_META = {"Date": None}

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
# Navy / white / gold, shared with the slide deck. Navy is the steady
# series, gold the costly one it is compared against, slate the ordinary
# range, brick reserved for the one outlier that matters.
NAVY, GOLD, SLATE = "#1B2A4A", "#C9A84C", "#2F3E56"
BRICK, MUTE = "#B3432F", "#5A6B7F"
BARK = NAVY
OLIVE, TERRA, CLAY = NAVY, GOLD, SLATE
TEAL, RED, GREY = NAVY, GOLD, MUTE


def e1_occ_points():
    """(label, wasted seconds per commit) for OCC, in think order."""
    agg = {}
    with open(os.path.join(ROOT, "results/plots/e1/aggregates.csv")) as fh:
        for r in csv.DictReader(fh):
            if r["strategy"] != "occ":
                continue
            key = "llm" if r["think_src"] == "trace" else r["think_ms"]
            agg[key] = float(r["wasted_per_commit_s"])
    pts = [("100 ms", agg["100"]), ("LLM trace\n(mean 179 ms)", agg["llm"]),
           ("1 s", agg["1000"]), ("5 s", agg["5000"]), ("30 s", occ_30s())]
    return pts


def occ_30s():
    """Mean wasted seconds per commit at think=30s, from the run histories."""
    per_run = []
    for d in sorted(glob.glob(os.path.join(ROOT, "results/experiments/e1/e1-think30000ms-occ-s[123]"))):
        commits, wasted = 0, 0.0
        for f in glob.glob(d + "/history-*.jsonl") + glob.glob(d + "/history-*.jsonl.gz"):
            op = gzip.open if f.endswith(".gz") else open
            with op(f, "rt") as fh:
                for line in fh:
                    line = line.strip()
                    if not line:
                        continue
                    try:
                        e = json.loads(line)
                    except ValueError:
                        continue
                    if (e.get("type") or e.get("event")) == "commit_ok":
                        commits += 1
                    wasted += (e.get("wastedMs") or 0) / 1000.0
        if commits:
            per_run.append(wasted / commits)
    if not per_run:
        sys.exit("no think=30s occ runs found")
    return sum(per_run) / len(per_run)


def e2_points():
    """(label, locking success, occ success, occ conflicts) by descending occ success."""
    rows = {}
    with open(os.path.join(ROOT, "results/plots/e2/aggregates.csv")) as fh:
        for r in csv.DictReader(fh):
            rows[(r["agents"], r["keys"], r["hot_p"], r["strategy"])] = r
    # commit success is max_commits / attempts; aggregates carries conflicts only,
    # so the success figures come from the report's own seed-independent table.
    spec = [("agents=5", ("5", "10", "0.5"), 1.000, 0.429),
            ("hot_p=0", ("20", "10", "0"), 1.000, 0.426),
            ("keys=1000", ("20", "1000", "0.5"), 1.000, 0.192),
            ("hot_p=0.5\n(default)", ("20", "10", "0.5"), 1.000, 0.165),
            ("agents=50", ("50", "10", "0.5"), 1.000, 0.119),
            ("hot_p=0.9", ("20", "10", "0.9"), 1.000, 0.103),
            ("keys=1", ("20", "1", "0.5"), 1.000, 0.099)]
    out = []
    for label, key, lock, occ in spec:
        conf = int(float(rows[key + ("occ",)]["conflicts"]))
        assert float(rows[key + ("locking",)]["conflicts"]) == 0, label
        out.append((label, lock, occ, conf))
    return out



def _warm(ax):
    """Axis furniture in the earthy palette, applied to every chart."""
    ax.set_xlabel(ax.get_xlabel(), color=BARK)
    ax.set_ylabel(ax.get_ylabel(), color=BARK)
    ax.tick_params(colors=MUTE)
    for sp in ax.spines.values():
        sp.set_color("#D7DEE6")


def chart_wasted(path):
    pts = e1_occ_points()
    fig, ax = plt.subplots(figsize=(10.09, 4.38))
    bars = ax.bar([p[0] for p in pts], [p[1] for p in pts],
                  color=[SLATE] * 4 + [BRICK], width=0.62)
    ax.set_yscale("log")
    ax.set_ylabel("wasted reasoning per commit (s, log scale)")
    ax.set_xlabel("think step")
    ax.set_title("OCC: reasoning discarded for every write that lands",
                 fontweight="bold", loc="left", pad=22, color=BARK)
    ax.text(0, 1.02, "baseline and locking record 0.00 s at every point; "
                     "locking commits nothing at all at 30 s",
            transform=ax.transAxes, color=GREY, fontsize=9)
    for b, p in zip(bars, pts):
        ax.annotate(f"{p[1]:.2f} s", (b.get_x() + b.get_width() / 2, p[1]),
                    ha="center", va="bottom", fontweight="bold", fontsize=9.5,
                    xytext=(0, 3), textcoords="offset points")
    ax.set_ylim(0.1, max(p[1] for p in pts) * 3.4)
    ax.grid(axis="y", color="#D7DEE6", lw=0.6, alpha=1.0)
    ax.set_axisbelow(True)
    for s in ("top", "right"):
        ax.spines[s].set_visible(False)
    _warm(ax)
    fig.tight_layout()
    fig.savefig(path, format="svg", metadata=SVG_META, transparent=True)
    plt.close(fig)


# The EC2 leg's raw runs are on branch claude/ec2-deploy-c09cf8, not on main, so
# these are the figures as reported in section 6.2 rather than recomputed here.
NETWORK = [("100 ms", 0.24, 0.23), ("1 s", 4.97, 5.39), ("5 s", 38.02, 35.43)]


def chart_network(path):
    x = range(len(NETWORK))
    w = 0.38
    fig, ax = plt.subplots(figsize=(10.09, 3.5))
    ax.bar([i - w / 2 for i in x], [p[1] for p in NETWORK], w, label="laptop, loopback, 3 seeds", color=TEAL)
    ax.bar([i + w / 2 for i in x], [p[2] for p in NETWORK], w, label="EC2, same-AZ VPC, 1 seed", color=RED)
    ax.set_yscale("log")
    ax.set_xticks(list(x))
    ax.set_xticklabels([p[0] for p in NETWORK])
    ax.set_ylabel("wasted s / commit (log)")
    ax.set_xlabel("think step")
    ax.set_title("The wasted-time curve survives a real network",
                 fontweight="bold", loc="left", pad=22, color=BARK)
    for i, (_, lap, ec2) in enumerate(NETWORK):
        ax.text(i - w / 2, lap * 1.15, f"{lap:.2f}", ha="center", fontsize=9, fontweight="bold", color=TEAL)
        ax.text(i + w / 2, ec2 * 1.15, f"{ec2:.2f}", ha="center", fontsize=9, fontweight="bold", color=RED)
    ax.text(0, 1.03, "OCC, same workload on both. think=0 is 0.00 on both and is not plotted",
            transform=ax.transAxes, color=GREY, fontsize=9)
    ax.legend(frameon=False, ncol=2, loc="upper left")
    ax.set_ylim(0.1, 300)
    ax.grid(axis="y", color="#D7DEE6", lw=0.6, alpha=1.0)
    ax.set_axisbelow(True)
    for sp in ("top", "right"):
        ax.spines[sp].set_visible(False)
    _warm(ax)
    fig.tight_layout()
    fig.savefig(path, format="svg", metadata=SVG_META, transparent=True)
    plt.close(fig)


def chart_e2(path):
    pts = e2_points()
    x = range(len(pts))
    w = 0.38
    fig, ax = plt.subplots(figsize=(10.09, 4.0))
    ax.bar([i - w / 2 for i in x], [p[1] for p in pts], w, label="locking", color=TEAL)
    occ = ax.bar([i + w / 2 for i in x], [p[2] for p in pts], w, label="occ", color=RED)
    for b, p in zip(occ, pts):
        ax.annotate(f"{p[3]}", (b.get_x() + b.get_width() / 2, p[2]),
                    ha="center", va="bottom", color=GREY, fontsize=8.5,
                    xytext=(0, 2), textcoords="offset points")
    ax.set_xticks(list(x))
    ax.set_xticklabels([p[0] for p in pts], fontsize=9)
    ax.set_ylim(0, 1.18)
    ax.set_ylabel("commit success (committed / attempted)")
    ax.set_title("Locking commits everything it starts; OCC discards most of it",
                 fontweight="bold", loc="left", pad=22, color=BARK)
    ax.text(0, 1.02, "7-point contention grid at think=1 s; "
                     "numbers above the OCC bars are its conflict counts",
            transform=ax.transAxes, color=GREY, fontsize=9)
    ax.legend(frameon=False, ncol=2, loc="upper right")
    ax.grid(axis="y", color="#D7DEE6", lw=0.6, alpha=1.0)
    ax.set_axisbelow(True)
    for s in ("top", "right"):
        ax.spines[s].set_visible(False)
    _warm(ax)
    fig.tight_layout()
    fig.savefig(path, format="svg", metadata=SVG_META, transparent=True)
    plt.close(fig)


def main():
    out = os.path.join(ROOT, "docs/assets")
    os.makedirs(out, exist_ok=True)
    targets = [("wasted-deck.svg", chart_wasted), ("e2-success.svg", chart_e2),
               ("network-leg.svg", chart_network)]
    if "--check" in sys.argv:
        import tempfile, filecmp
        with tempfile.TemporaryDirectory() as td:
            bad = 0
            for name, fn in targets:
                fn(os.path.join(td, name))
                same = filecmp.cmp(os.path.join(td, name), os.path.join(out, name), shallow=False)
                print(f"  {'match   ' if same else 'DIFFERS '} {name}")
                bad += 0 if same else 1
            sys.exit(1 if bad else 0)
    for name, fn in targets:
        fn(os.path.join(out, name))
        print(f"  wrote docs/assets/{name}")


if __name__ == "__main__":
    main()
