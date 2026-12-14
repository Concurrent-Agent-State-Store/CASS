"""Tries to fool scripts/validate_results.py.

A checker nobody has tried to deceive is worth nothing: it reports clean and you
cannot tell whether that means healthy or blind. So each case below builds a
minimal tree, injects one defect that actually happened in this project on
2026-12-13, and asserts the validator exits non-zero.

The control case is the important one. A validator that flags a clean tree gets
ignored within a day, and then it may as well not exist.

Run: python3 scripts/validate_results_test.py
"""

import json, os, shutil, subprocess, sys, tempfile

REAL = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

def build(tmp):
    """Minimal clean tree: 2 configs, 2 matching runs, aggregates+svg covering both."""
    os.makedirs(f"{tmp}/scripts/experiments"); os.makedirs(f"{tmp}/results/plots/e1")
    shutil.copy(f"{REAL}/scripts/validate_results.py", f"{tmp}/scripts/")
    cfgs=[]
    for strat in ("occ","locking"):
        cfgs.append(dict(id=f"e1-think1000ms-{strat}-s1", experiment="e1", strategy=strat,
            agents=20, keys=10, hot_p=0.5, think_ms=1000, think_file="", lease_ttl_ms=5000,
            max_commits=50, duration_ms=900000, txn_timeout_ms=100000, drain_ms=100000,
            metrics_port=9200, seed=1, repeat=1))
    json.dump(cfgs, open(f"{tmp}/scripts/experiments/e1.json","w"))
    for c in cfgs:
        d=f"{tmp}/results/experiments/e1/{c['id']}"; os.makedirs(d)
        json.dump(dict(strategy=c["strategy"], agents=20, keys=10, hotKeyP=0.5,
            thinkMs=1000*10**6, thinkFile="", leaseTtlMs=5000*10**6, maxCommits=50,
            duration=900000*10**6, txnTimeout=100000*10**6, drain=100000*10**6,
            seed=1, hostname="test"), open(f"{d}/run-x.json","w"))
        open(f"{d}/DONE","w").write("checker=PASS\n")
    rows="strategy,agents,keys,hot_p,think_ms,think_src,repeats,throughput_mean,wasted_per_commit_s\n"
    for s in ("occ","locking"): rows+=f"{s},20,10,0.5,1000,fixed,1,1.5,0.0\n"
    open(f"{tmp}/results/plots/e1/aggregates.csv","w").write(rows)
    open(f"{tmp}/results/plots/e1/wasted.svg","w").write("<svg><text>occ</text><text>locking</text></svg>")

def run(tmp):
    r=subprocess.run([sys.executable, f"{tmp}/scripts/validate_results.py",
                      "--experiment","e1","--skip-generator"], capture_output=True, text=True)
    return r.returncode, r.stdout

CASES = {}
def case(name):
    def deco(fn): CASES[name]=fn; return fn
    return deco

@case("control (no defect) -> must report CLEAN")
def _(t): pass

@case("maxCommits config 200 vs run 50")
def _(t):
    p=f"{t}/scripts/experiments/e1.json"; c=json.load(open(p))
    for x in c: x["max_commits"]=200
    json.dump(c, open(p,"w"))

@case("entire locking arm uncollected")
def _(t):
    shutil.rmtree(f"{t}/results/experiments/e1/e1-think1000ms-locking-s1")

@case("aggregates missing the locking rows")
def _(t):
    p=f"{t}/results/plots/e1/aggregates.csv"
    keep=[l for l in open(p) if not l.startswith("locking")]
    open(p,"w").writelines(keep)

@case("figure drops a series the aggregates contain")
def _(t):
    open(f"{t}/results/plots/e1/wasted.svg","w").write("<svg><text>occ</text></svg>")

@case("run killed: output but no DONE")
def _(t):
    os.remove(f"{t}/results/experiments/e1/e1-think1000ms-occ-s1/DONE")

@case("drain decoupled from txn_timeout")
def _(t):
    d=f"{t}/results/experiments/e1/e1-think1000ms-occ-s1/run-x.json"
    r=json.load(open(d)); r["drain"]=70*10**9; json.dump(r, open(d,"w"))

print(f"  {'defect injected':<46} {'exit':<5} verdict")
print(f"  {'-'*46} {'-'*5} {'-'*7}")
failed = 0
for name, mutate in CASES.items():
    with tempfile.TemporaryDirectory() as t:
        build(t); mutate(t)
        rc, out = run(t)
        caught = rc != 0
        want_clean = name.startswith("control")
        ok = (not caught) if want_clean else caught
        if not ok: failed += 1
        print(f"  {name:<46} {rc:<5} {'OK' if ok else 'WRONG'}  {'clean' if not caught else str(out.count('[')) + ' findings'}")
print()
if failed:
    print(f"FAIL: {failed} case(s) behaved wrongly; do not trust the validator until fixed")
    sys.exit(1)
print(f"All {len(CASES)} cases behaved correctly, including the clean control.")
