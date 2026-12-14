#!/usr/bin/env python3
"""Cross-check declared experiments against collected data and built artifacts.

Every problem this catches was found by hand on 2026-12-13, hours after it was
introduced, and each had already reached a graded artifact. The common shape was
not a crash: it was a component reporting success while being wrong. The configs
declared max_commits=200 while every run used 50; aggregates.csv carried no
locking rows while the report's figure caption described locking's curve; a
third of E1 was uncollected while the summary counted 30/54 and looked healthy.

Design rules, each earned from a checking script that lied today:

1. Print evidence, not verdicts. "PASS" is unverifiable; "locking: 0 of 18
   declared configs collected" can be checked by eye in one look.
2. Cross-foot every partition. A per-strategy breakdown must sum to the declared
   total, or the breakdown itself is suspect -- a mis-classification silently
   dropped rows today and the printed table still looked plausible.
3. "Found nothing" must never read as "found zero". A lookup that finds no data
   raises; it does not return a count that reads as good news.
4. Compare independent sources. The declared side comes from the config files,
   the actual side from the run records the binary itself wrote. Comparing a
   config against a config proves nothing.
5. Prefer set differences on ids over predicates on fields. Today's worst
   mis-report came from testing think_file against '_' when the value was ''.

Usage:
  python3 scripts/validate_results.py [--experiment e1] [--quiet]

Exits non-zero if any check finds a problem.
"""

import argparse
import csv
import json
import os
import shutil
import subprocess
import sys
import tempfile
from collections import Counter, defaultdict

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

# Archived attempts keep their DONE marker, so a bare glob over */DONE
# overcounts. sweep.sh writes -invalid- on the retry path and run_experiment.sh
# writes -superseded- when it archives a previous attempt.
ARCHIVED = ("-invalid-", "-superseded-")

# config field -> (run field, multiplier from config units to run units).
# The run records write Go durations in nanoseconds; lease_ttl_ms is already ms.
FIELD_MAP = {
    "agents": ("agents", 1),
    "keys": ("keys", 1),
    "hot_p": ("hotKeyP", 1),
    "max_commits": ("maxCommits", 1),
    # leaseTtlMs is named in ms but recorded as a Go duration in ns, like the
    # others. Assuming the name told the truth produced 48 false findings on
    # this script's first run -- caught in one look only because the check
    # prints both values rather than a verdict.
    "lease_ttl_ms": ("leaseTtlMs", 1_000_000),
    "think_ms": ("thinkMs", 1_000_000),
    "duration_ms": ("duration", 1_000_000),
    "txn_timeout_ms": ("txnTimeout", 1_000_000),
    "drain_ms": ("drain", 1_000_000),
    "seed": ("seed", 1),
}


class Findings:
    def __init__(self):
        self.items = []

    def add(self, check, detail):
        self.items.append((check, detail))

    def __len__(self):
        return len(self.items)


def die(msg):
    """Rule 3: a missing input is an error, never an empty result."""
    print(f"validate: cannot run: {msg}", file=sys.stderr)
    sys.exit(2)


def load_declared(experiment):
    path = os.path.join(ROOT, "scripts", "experiments", f"{experiment}.json")
    if not os.path.exists(path):
        die(f"no config file at {path}")
    data = json.load(open(path))
    configs = data if isinstance(data, list) else data.get("configs")
    if not configs:
        die(f"{path} declares no configs")
    return {c["id"]: c for c in configs}


def load_collected(experiment):
    """Returns (completed, orphans). Raises if the results tree is absent."""
    base = os.path.join(ROOT, "results", "experiments", experiment)
    if not os.path.isdir(base):
        die(f"no results tree at {base} (run the sweep first)")
    completed, orphans = {}, {}
    for name in sorted(os.listdir(base)):
        d = os.path.join(base, name)
        if not os.path.isdir(d) or any(a in name for a in ARCHIVED):
            continue
        runs = [f for f in os.listdir(d) if f.startswith("run-") and f.endswith(".json")]
        if not runs:
            continue
        rec = json.load(open(os.path.join(d, runs[0])))
        if os.path.exists(os.path.join(d, "DONE")):
            completed[name] = rec
        else:
            orphans[name] = rec
    return completed, orphans


def check_coverage(experiment, declared, completed, f):
    """Declared grid vs collected runs, broken down per strategy.

    This is the check that would have found locking at 0 of 18 on day one. The
    summary line said 30/54 for hours, which looked like scattered gaps; nobody
    grouped by strategy, so an entire missing arm of the project's central
    experiment read as ordinary progress.
    """
    missing = sorted(set(declared) - set(completed))
    extra = sorted(set(completed) - set(declared))

    by_strategy = defaultdict(lambda: [0, 0])
    for cid, c in declared.items():
        by_strategy[c["strategy"]][1] += 1
        if cid in completed:
            by_strategy[c["strategy"]][0] += 1

    print(f"  coverage ({experiment}): {len(completed)}/{len(declared)} declared configs collected")
    for s in sorted(by_strategy):
        got, want = by_strategy[s]
        flag = "" if got == want else f"   <-- {want - got} missing"
        print(f"    {s:<10} {got:>3}/{want:<3}{flag}")
        if got == 0 and want > 0:
            f.add("coverage", f"{experiment}: strategy '{s}' has 0 of {want} declared configs collected")
        elif got < want:
            f.add("coverage", f"{experiment}: strategy '{s}' missing {want - got} of {want} configs")

    # Rule 2: the per-strategy parts must sum to the declared whole, or the
    # breakdown above is itself untrustworthy.
    part_sum = sum(w for _, w in by_strategy.values())
    if part_sum != len(declared):
        f.add("internal", f"{experiment}: per-strategy totals sum to {part_sum} but {len(declared)} configs are declared -- this script's own grouping is wrong")
    got_sum = sum(g for g, _ in by_strategy.values())
    if got_sum != len(completed):
        f.add("internal", f"{experiment}: per-strategy collected sum to {got_sum} but {len(completed)} runs were found -- this script's own grouping is wrong")

    if extra:
        f.add("coverage", f"{experiment}: {len(extra)} collected run(s) match no declared config: {', '.join(extra[:5])}")
    return missing


def check_parameters(experiment, declared, completed, f):
    """Each run's recorded values must match the config that claims to describe it.

    This is the maxCommits check: the configs said 200, all 121 runs recorded 50,
    and nothing compared them, so re-running from the committed configs would
    have produced four times the commits behind every figure in the report.
    """
    checked = 0
    for cid, rec in sorted(completed.items()):
        c = declared.get(cid)
        if c is None:
            continue
        for cfield, (rfield, mult) in FIELD_MAP.items():
            want, got = c[cfield] * mult, rec.get(rfield)
            if got is None:
                f.add("parameters", f"{cid}: run record has no field '{rfield}'")
                continue
            if abs(float(want) - float(got)) > 1e-6:
                f.add("parameters", f"{cid}: config declares {cfield}={c[cfield]} (= {want} as {rfield}) but the run recorded {rfield}={got}")
        tf_want = c["think_file"] or ""
        tf_got = rec.get("thinkFile") or ""
        if (tf_want == "") != (tf_got == ""):
            f.add("parameters", f"{cid}: config think_file={c['think_file']!r} but run recorded thinkFile={rec.get('thinkFile')!r}")
        checked += 1
    print(f"  parameters: {checked} run(s) compared field-by-field against their declared config")
    if checked == 0 and completed:
        f.add("internal", "parameter check compared nothing despite runs being present")

    # drain == txn_timeout is enforced by the harness and by tests; a run that
    # violates it did not come from these configs.
    for cid, rec in completed.items():
        if rec.get("drain") != rec.get("txnTimeout"):
            f.add("invariant", f"{cid}: drain={rec.get('drain')} != txnTimeout={rec.get('txnTimeout')} (the harness couples these)")


def check_orphans(experiment, orphans, f):
    """Directories holding run output but no DONE.

    tools/plots excludes these, so they do not corrupt aggregates -- but they are
    how a killed run looks, and a sweep resuming on a missing DONE will pick each
    one up again. Four of these had been re-run repeatedly today.
    """
    print(f"  orphans: {len(orphans)} directory(ies) with run output but no DONE")
    for name, rec in sorted(orphans.items()):
        dur = rec.get("duration")
        print(f"    {name} (duration={dur}, host={rec.get('hostname')})")
        f.add("orphan", f"{experiment}/{name}: has run output but no DONE; excluded from aggregates and will be retried by any resume")


def check_artifacts(experiment, completed, f):
    """Aggregates must cover the collected runs, and the SVG must show what the
    aggregates contain.

    aggregates.csv had zero locking rows while the report's figure caption
    described locking sitting at zero "at every think time" -- a claim with no
    series in the figure and no row in the data behind it.
    """
    plots = os.path.join(ROOT, "results", "plots", experiment)
    csv_path = os.path.join(plots, "aggregates.csv")
    if not os.path.exists(csv_path):
        f.add("artifacts", f"{experiment}: no aggregates.csv at {csv_path}; regenerate with tools/plots")
        return
    rows = list(csv.DictReader(open(csv_path)))
    if not rows:
        f.add("artifacts", f"{csv_path} has a header but no rows")
        return

    run_strategies = {r["strategy"] for r in completed.values()}
    csv_strategies = {r["strategy"] for r in rows}
    print(f"  artifacts: aggregates.csv has {len(rows)} rows covering strategies {sorted(csv_strategies)}")

    for s in sorted(run_strategies - csv_strategies):
        f.add("artifacts", f"{experiment}: '{s}' has collected runs but no row in aggregates.csv -- the aggregates are stale, regenerate tools/plots")
    for s in sorted(csv_strategies - run_strategies):
        f.add("artifacts", f"{experiment}: aggregates.csv has '{s}' rows but no collected run uses that strategy")

    for svg in sorted(fn for fn in os.listdir(plots) if fn.endswith(".svg")):
        body = open(os.path.join(plots, svg), errors="replace").read()
        shown = {s for s in csv_strategies if f">{s}<" in body}
        absent = sorted(csv_strategies - shown)
        print(f"    {svg}: series shown {sorted(shown)}")
        if absent:
            f.add("artifacts", f"{experiment}/{svg}: aggregates.csv has {absent} but the figure draws no such series -- any caption describing them is unsupported")


def check_generator_drift(f):
    """Regenerate the configs into a scratch tree and diff against the committed
    ones. gen_configs.py hardcodes its output directory and ignores unknown
    arguments, so it reported 'wrote 54 E1 configs' today while writing nowhere
    the caller asked. Copying it under a scratch root makes it write there,
    because it derives the root from its own path.
    """
    src = os.path.join(ROOT, "scripts", "experiments", "gen_configs.py")
    if not os.path.exists(src):
        die(f"no generator at {src}")
    with tempfile.TemporaryDirectory() as tmp:
        dst_dir = os.path.join(tmp, "scripts", "experiments")
        os.makedirs(dst_dir)
        shutil.copy(src, dst_dir)
        r = subprocess.run([sys.executable, os.path.join(dst_dir, "gen_configs.py")],
                           capture_output=True, text=True)
        if r.returncode != 0:
            f.add("generator", f"gen_configs.py failed to run: {r.stderr.strip()[:200]}")
            return
        produced = sorted(fn for fn in os.listdir(dst_dir) if fn.endswith(".json"))
        if not produced:
            f.add("generator", "gen_configs.py reported success but wrote no config files to the scratch root")
            return
        print(f"  generator: regenerated {len(produced)} config file(s), comparing to committed")
        for fn in produced:
            a = os.path.join(dst_dir, fn)
            b = os.path.join(ROOT, "scripts", "experiments", fn)
            if not os.path.exists(b):
                f.add("generator", f"gen_configs.py produces {fn} but the repo has no committed copy")
                continue
            if json.load(open(a)) != json.load(open(b)):
                f.add("generator", f"{fn} differs from what gen_configs.py produces -- the committed configs are stale or were hand-edited")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--experiment", action="append", default=None,
                    help="experiment name (repeatable); default e1 and e2 when present")
    ap.add_argument("--skip-generator", action="store_true")
    args = ap.parse_args()

    experiments = args.experiment
    if not experiments:
        experiments = [e for e in ("e1", "e2")
                       if os.path.isdir(os.path.join(ROOT, "results", "experiments", e))]
        if not experiments:
            die("no results for e1 or e2; pass --experiment NAME")

    f = Findings()
    for e in experiments:
        print(f"== {e}")
        declared = load_declared(e)
        completed, orphans = load_collected(e)
        missing = check_coverage(e, declared, completed, f)
        check_parameters(e, declared, completed, f)
        check_orphans(e, orphans, f)
        check_artifacts(e, completed, f)
        if missing:
            print(f"  missing config ids ({len(missing)}):")
            for m in missing:
                print(f"    {m}")
        print()

    if not args.skip_generator:
        print("== generator")
        check_generator_drift(f)
        print()

    if len(f):
        print(f"FINDINGS: {len(f)}")
        by = Counter(c for c, _ in f.items)
        for check, n in by.most_common():
            print(f"  {check}: {n}")
        print()
        for check, detail in f.items:
            print(f"  [{check}] {detail}")
        return 1
    print("No findings. Every declared config is collected, every run matches the "
          "config that describes it, and every artifact covers the data behind it.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
