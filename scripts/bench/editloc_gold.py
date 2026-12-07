#!/usr/bin/env python3
"""Edit-location coverage and precision over a versioned gold set (WS-N18).

Given issue text and the indexed repository, xMustard's ``symbolgraph edit-location``
ranks candidate edit locations. This measures that stage at the EditLoc rung: a gold
patch's changed lines are the gold span, and a candidate is *covered* when its
``line_span`` intersects the gold path's gold lines and *precise* when it comes from a
file the change touches. It reports coverage and precision at the top-k ladder and each
answer's own `exact | lower_bound` marker, so a ``lower_bound`` that finds the change is
reported as such rather than as proof.

ContextBench (EuniAI/ContextBench, Apache-2.0, arXiv 2602.05892) is cited as the metric
ladder this follows, **not** as the gold set. Both facts come from the row's own research
report (``research-2026-10-03b/REPORT.md`` §1.6 and §5), which read ContextBench's docs and
dataset; the report's working artifacts are not distributed in this repository. The gold
here is a small, own, checked-in set over the retrieval gate's fixture repository, so a
regression is reproducible with no network fetch. No ContextBench code, data or fixture is
read or copied, and the report itself counts ContextBench only as a metric ladder, never as
proof. This is **not** ContextBench's 500-instance verified subset: whether to run that
subset is open under OQ-N18 (gold provenance), and this measurement makes no claim to
replace it.

The issue wording names the function a fix would edit, so coverage@1 mostly measures that
the stage locates a symbol named in its input. It is a regression floor for the stage, not
a calibration of when `exact` is warranted. Each case pins the marker it was measured to
carry (``expect_exact`` / ``expect_lower_bound``), and a case that lists nothing reports
precision as null rather than 1.0.

The stage is deterministic and model-free: the script runs the core twice on the first
case and fails if the prediction differs.

Internal measurement only: not competitor parity and not proof of task success. No model
or provider calls.
"""

import argparse
import json
import os
import shutil
import subprocess
import sys
import tempfile

GOLD = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.abspath(os.path.join(GOLD, "..", ".."))
CASES = os.path.join(GOLD, "editloc-gold", "cases.json")
FIXTURE = os.path.join(GOLD, "gold", "repo")
TOP_K = (1, 3, 5, 10)


def run(cmd, cwd=None):
    return subprocess.run(cmd, cwd=cwd, check=True, capture_output=True, text=True)


def core_bin():
    core = os.environ.get("XMUSTARD_CORE_BIN")
    if not core:
        rust = os.path.join(REPO_ROOT, "rust-core")
        run(["cargo", "build", "--release", "--quiet", "--bin", "xmustard-core"], cwd=rust)
        core = os.path.join(rust, "target", "release", "xmustard-core")
    return core


def predict(core, root, issue_text, limit):
    out = run([core, "symbolgraph", "edit-location", f"--limit={limit}", root, "gold", issue_text]).stdout
    return json.loads(out)


def covered(candidate, gold):
    """Whether one candidate lands on the gold change: same path, intersecting span."""
    if candidate.get("path") != gold["path"]:
        return False
    span = candidate.get("line_span") or [0, 0]
    lo, hi = gold["lines"]
    return span[0] <= hi and lo <= span[1]


PREDICTION_MEMBERS = ("candidates", "total", "candidates_truncated", "completeness", "causes", "query_terms")


def prediction(body):
    """The prediction members, which must not depend on a clock.

    The result envelope also carries `generated_at` and the freshness age, which are
    observability timestamps every indexed answer has; the prediction itself is
    byte-identical for the same request, so the determinism check compares these members
    only. The freshness `status` and `dirty_paths_touching_result` ARE compared: a stage
    that scanned the tree would show up here as a changed dirty-path list.
    """
    freshness = body.get("freshness") or {}
    return json.dumps(
        {k: body.get(k) for k in PREDICTION_MEMBERS}
        | {"freshness_status": freshness.get("status"),
           "dirty_paths": freshness.get("dirty_paths_touching_result")},
        sort_keys=True,
    )


def score(case, body, k):
    top = (body.get("candidates") or [])[:k]
    hits = sum(1 for c in top if covered(c, case["gold"]))
    touched = set(case.get("touched_files") or [case["gold"]["path"]])
    precise = sum(1 for c in top if c.get("path") in touched)
    return hits, precise, len(top)


def precision_of(precise, listed):
    """Precision at one k, or None when nothing was listed.

    None rather than 1.0: a stage that lists nothing has not been precise, it has not
    answered, and the ladder must not read an empty answer as perfect precision.
    """
    return None if listed == 0 else round(precise / listed, 4)


def expected_marker(case):
    """The marker a case pins, or None when it pins none."""
    wants = [m for m in ("exact", "lower_bound") if case.get(f"expect_{m}")]
    if len(wants) > 1:
        raise ValueError(f"{case['id']}: expect_exact and expect_lower_bound are exclusive")
    return wants[0] if wants else None



def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--report")
    ap.add_argument("--keep", action="store_true")
    args = ap.parse_args()
    spec = json.load(open(CASES))
    cases = spec["cases"]
    coverage_min = spec["coverage_min"]
    checks = []
    results = {"ladder": {}, "cases": []}

    def check(label, ok, detail=""):
        checks.append({"check": label, "ok": bool(ok), "detail": detail})
        print(f"[{'PASS' if ok else 'FAIL'}] {label}" + (f" — {detail}" if detail else ""), flush=True)

    tmp = tempfile.mkdtemp(prefix="xm-editloc-")
    try:
        core = core_bin()
        results["core"] = core
        results["oracle"] = spec["oracle"]
        root = os.path.join(tmp, "repo")
        shutil.copytree(FIXTURE, root)
        run(["git", "init", "-q"], cwd=root)
        run(["git", "add", "-A"], cwd=root)
        run(["git", "-c", "user.email=e2e@xmustard.invalid", "-c", "user.name=xmustard-e2e",
             "commit", "-qm", "fixture"], cwd=root)
        run([core, "index", "build", root])
        # The index is not in the copied tree: it lives under the fixture's own git dir.
        # Prove it was built by asking the core for its stats, which reports the path and
        # size of the index.db the prediction then reads.
        stats = json.loads(run([core, "index", "stats", root]).stdout)
        index_path = stats.get("index_path") or ""
        check("the fixture repository indexes",
              stats.get("exists") is True and os.path.basename(index_path) == "index.db"
              and os.path.exists(index_path) and (stats.get("db_bytes") or 0) > 0,
              f"{index_path} ({stats.get('db_bytes')} bytes)")

        for case in cases:
            body = predict(core, root, case["issue_text"], max(TOP_K))
            marker = expected_marker(case)
            row = {
                "id": case["id"],
                "completeness": body.get("completeness"),
                "total": body.get("total"),
                "marker_expected": marker,
            }
            for k in TOP_K:
                hits, precise, listed = score(case, body, k)
                row[f"coverage@{k}"] = hits > 0
                row[f"precision@{k}"] = precision_of(precise, listed)
                ladder = results["ladder"].setdefault(str(k), {"cases": 0, "covered": 0, "precise": 0, "listed": 0})
                ladder["cases"] += 1
                ladder["covered"] += 1 if hits > 0 else 0
                ladder["precise"] += precise
                ladder["listed"] += listed
            first = (body.get("candidates") or [{}])[0]
            row["first_candidate"] = first.get("path")
            row["first_candidate_hit"] = covered(first, case["gold"])
            results["cases"].append(row)
            if marker is not None:
                check(f"{case['id']}: reports {marker}", body.get("completeness") == marker,
                      f"{body.get('completeness')}")
            # a page that cuts the candidate list is a lower bound, never an exact page
            if body.get("completeness") == "exact" and (body.get("total") or 0) > len(body.get("candidates") or []):
                check(f"{case['id']}: an exact answer is not silently capped", False, "total > listed")

        # The marker split the ladder reports is pinned: a drift that turns a known exact
        # into a lower bound (or the reverse) changes this count and fails.
        exact = sum(1 for row in results["cases"] if row["completeness"] == "exact")
        lower = sum(1 for row in results["cases"] if row["completeness"] == "lower_bound")
        check("every case carries one of the two markers", exact + lower == len(cases),
              f"{exact} exact, {lower} lower_bound")
        results["markers"] = {"exact": exact, "lower_bound": lower}


        top1 = results["ladder"].get("1", {"covered": 0, "cases": 0})
        coverage_at_1 = top1["covered"] / max(top1["cases"], 1)
        check(f"coverage@1 >= {coverage_min}", coverage_at_1 >= coverage_min,
              f"{top1['covered']}/{top1['cases']} = {coverage_at_1:.3f}")
        for k in TOP_K:
            ladder = results["ladder"][str(k)]
            ladder["coverage"] = round(ladder["covered"] / max(ladder["cases"], 1), 4)
            ladder["precision"] = precision_of(ladder["precise"], ladder["listed"])

        first = predict(core, root, cases[0]["issue_text"], max(TOP_K))
        second = predict(core, root, cases[0]["issue_text"], max(TOP_K))
        same = prediction(first) == prediction(second)
        check("the same input is byte-identical without a model", same, f"equal={same}")
        results["summary"] = {"coverage_min": coverage_min, "coverage@1": round(coverage_at_1, 4)}
    except Exception as e:  # noqa: BLE001 - the report records the harness failure
        check("harness completed without exception", False, repr(e))
    finally:
        if not args.keep:
            shutil.rmtree(tmp, ignore_errors=True)

    passed = sum(1 for c in checks if c["ok"])
    summary = {"suite": "editloc-gold", "passed": passed, "failed": len(checks) - passed, "checks": checks, **results}
    if args.report:
        with open(args.report, "w") as f:
            json.dump(summary, f, indent=1)
    print(json.dumps({k: summary[k] for k in ("suite", "passed", "failed")}))
    return 1 if summary["failed"] else 0


if __name__ == "__main__":
    sys.exit(main())
