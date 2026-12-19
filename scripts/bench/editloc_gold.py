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

Traceback cases (C-FRAMES.1) carry ``"stage": "task"``: their issue text is a pasted
panic, traceback or compiler location, and they are measured through ``search mode=task``
on the real API (whose ``frame`` lane resolves stack frames to indexed symbols), not
through ``symbolgraph edit-location``. A range's ``lines`` is its candidate line span. They
have their own ladder and floor (``task_coverage_min``) and never enter the
edit-location ladder, so the edit-location cases' coverage@1 is measured exactly as
before. The API is built (and started) only when the gold holds a task case. A task
case's ``"input"`` is ``"traceback"`` (default) or ``"compiler"`` (a compiler
diagnostic's bare location); the traceback-only coverage is reported on its own
(``traceback_ladder``), so a compiler location never inflates the traceback number.
The traceback floor (``traceback_coverage_min``) is held on ``frame_ladder``: the
traceback cases scored with only the ranges the ``frame`` lane produced counting as
covering, at their own positions in the answer, so another lane (a concept hit on the
gold file, say) cannot meet the frame lane's target while the frame lane is broken.

Issue cases (C-FRAMES.2) are task-stage cases whose ``"input"`` is ``"issue"``: the
edit-location cases' own wording sent through ``search mode=task``, so the task answer's
fused lanes (identifier, concept and, since C-FRAMES.2, edit-location and neighbour) are
measured on prose as well as on pasted traces. A case with ``"via_lane"`` counts only the
ranges that lane produced (as the frame ladder does for the frame lane), so cases graded
through the identifier and concept lanes measure the fusion rather than only the
edit-location stage it contains. They have their own ladder (``issue_ladder``) and floor
(``issue_coverage_min``) and never enter ``task_ladder``, so the traceback and compiler
numbers are measured exactly as before.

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
import urllib.parse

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


STAGE_EDITLOC = "edit-location"
STAGE_TASK = "task"


def stage_of(case):
    """The stage a case measures: the core's edit-location (default) or mode=task."""
    stage = case.get("stage", STAGE_EDITLOC)
    if stage not in (STAGE_EDITLOC, STAGE_TASK):
        raise ValueError(f"{case['id']}: unknown stage {stage!r}")
    return stage


INPUT_TRACEBACK = "traceback"
INPUT_COMPILER = "compiler"
INPUT_ISSUE = "issue"


def input_of(case):
    """What a task case pastes: a stack trace (default), a compiler location, or an
    issue's own wording."""
    kind = case.get("input", INPUT_TRACEBACK)
    if kind not in (INPUT_TRACEBACK, INPUT_COMPILER, INPUT_ISSUE):
        raise ValueError(f"{case['id']}: unknown input {kind!r}")
    return kind


def task_body(answer):
    """A mode=task answer as an edit-location body: each range is a candidate whose
    line span is the range's lines (a range without lines spans nothing)."""
    candidates = []
    for r in (answer or {}).get("ranges") or []:
        lines = r.get("lines") or [0, 0]
        candidates.append({"path": r.get("path"), "line_span": [lines[0], lines[-1]],
                           "symbol": r.get("name"), "lanes": r.get("lanes")})
    return {"candidates": candidates, "total": len(candidates)}


def lane_body(body, lane):
    """A task body in which only ``lane``'s candidates can cover: every other candidate
    keeps its position (so @k still counts the whole answer's top k) but names no path
    and spans nothing."""
    candidates = []
    for c in body.get("candidates") or []:
        if lane in (c.get("lanes") or []):
            candidates.append(c)
        else:
            candidates.append({"path": None, "line_span": [0, 0], "symbol": None, "lanes": c.get("lanes")})
    return {"candidates": candidates, "total": len(candidates)}


def frame_lane_body(body):
    """A task body in which only the frame lane's candidates can cover."""
    return lane_body(body, "frame")


TASK_LANES = ("frame", "identifier", "path", "concept", "editloc", "neighbour")


def via_lane_of(case):
    """The lane an issue case is graded through (``"via_lane"``), or None for the whole
    page. A case graded through the identifier or concept lane counts only a range that
    lane produced, so the issue ladder measures the fusion and not only the
    edit-location stage it contains."""
    lane = case.get("via_lane")
    if lane is not None and lane not in TASK_LANES:
        raise ValueError(f"{case['id']}: unknown via_lane {lane!r}")
    if lane is not None and input_of(case) != INPUT_ISSUE:
        raise ValueError(f"{case['id']}: via_lane grades issue cases only")
    return lane


def task_prediction(answer):
    """The members of a task answer that must not depend on a clock."""
    return json.dumps({k: (answer or {}).get(k) for k in ("decomposition", "ranges", "total", "omitted")},
                      sort_keys=True)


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



def start_api(tmp, root, core):
    """Build and start the real API over the indexed fixture; its workspace id. The
    core path goes to the API child's environment only: this process's environment is
    left as it was."""
    sys.path.insert(0, os.path.join(REPO_ROOT, "scripts", "e2e"))
    from harness import Api  # noqa: E402 - only the task stage needs it

    bin_dir = os.path.join(tmp, "bin")
    os.makedirs(bin_dir, exist_ok=True)
    api_bin = os.path.join(bin_dir, "xmustard-api")
    run(["go", "build", "-o", api_bin, "./cmd/xmustard-api"], cwd=os.path.join(REPO_ROOT, "api-go"))
    data = os.path.join(tmp, "data")
    os.makedirs(data, exist_ok=True)
    api = Api(api_bin, data, {"XMUSTARD_CORE_BIN": core}).start()
    status, snap, _ = api.request("POST", "/api/workspaces/load", {"root_path": root, "auto_scan": True})
    if status != 200:
        api.stop()
        raise RuntimeError(f"the fixture workspace did not load: {status} {snap}")
    return api, snap["workspace"]["workspace_id"]


def task_search(api, ws, text):
    """One `search mode=task` answer at the ladder's widest k."""
    q = urllib.parse.urlencode({"mode": "task", "q": text, "limit": max(t for t in TOP_K if t <= 10)})
    status, body, _ = api.get(f"/api/workspaces/{ws}/search?{q}")
    if status != 200:
        raise RuntimeError(f"search mode=task answered {status}: {body}")
    return body


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--report")
    ap.add_argument("--keep", action="store_true")
    args = ap.parse_args()
    spec = json.load(open(CASES))
    all_cases = spec["cases"]
    cases = [c for c in all_cases if stage_of(c) == STAGE_EDITLOC]
    task_cases = [c for c in all_cases if stage_of(c) == STAGE_TASK]
    coverage_min = spec["coverage_min"]
    task_coverage_min = spec.get("task_coverage_min", 0.0)
    # the Wave 1 target is on the traceback cases alone: a compiler location must not
    # carry a failing traceback lane past the combined floor
    traceback_coverage_min = spec.get("traceback_coverage_min", 0.0)
    issue_coverage_min = spec.get("issue_coverage_min", 0.0)
    checks = []
    results = {"ladder": {}, "cases": [], "task_ladder": {}, "traceback_ladder": {}, "frame_ladder": {},
               "issue_ladder": {}, "task_cases": []}
    api = None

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

        if task_cases:
            api, ws = start_api(tmp, root, core)
            for case in task_cases:
                answer = task_search(api, ws, case["issue_text"])
                body = task_body(answer)
                row = {"id": case["id"], "input": input_of(case),
                       "frames": len((answer.get("decomposition") or {}).get("frames") or []),
                       "external_frames": (answer.get("decomposition") or {}).get("external_frames", 0),
                       "degradations": answer.get("degradations") or []}
                frame_body = frame_lane_body(body)
                via = via_lane_of(case)
                graded = lane_body(body, via) if via else body
                if via:
                    row["via_lane"] = via
                for k in TOP_K:
                    hits, precise, listed = score(case, graded, k)
                    frame_hits, frame_precise, _ = score(case, frame_body, k)
                    row[f"coverage@{k}"] = hits > 0
                    row[f"frame_coverage@{k}"] = frame_hits > 0
                    row[f"precision@{k}"] = precision_of(precise, listed)
                    if input_of(case) == INPUT_ISSUE:
                        ladders = [(results["issue_ladder"], hits, precise)]
                    else:
                        ladders = [(results["task_ladder"], hits, precise)]
                    if input_of(case) == INPUT_TRACEBACK:
                        ladders.append((results["traceback_ladder"], hits, precise))
                        ladders.append((results["frame_ladder"], frame_hits, frame_precise))
                    for ladder_set, h, pr in ladders:
                        ladder = ladder_set.setdefault(str(k), {"cases": 0, "covered": 0, "precise": 0, "listed": 0})
                        ladder["cases"] += 1
                        ladder["covered"] += 1 if h > 0 else 0
                        ladder["precise"] += pr
                        ladder["listed"] += listed
                first = (body.get("candidates") or [{}])[0]
                row["first_candidate"] = first.get("path")
                row["first_symbol"] = first.get("symbol")
                row["first_lanes"] = first.get("lanes")
                row["first_candidate_hit"] = covered(first, case["gold"])
                results["task_cases"].append(row)
            for ladder_set in (results["task_ladder"], results["traceback_ladder"], results["frame_ladder"],
                               results["issue_ladder"]):
                for ladder in ladder_set.values():
                    ladder["coverage"] = round(ladder["covered"] / max(ladder["cases"], 1), 4)
                    ladder["precision"] = precision_of(ladder["precise"], ladder["listed"])
            t1 = results["task_ladder"]["1"]
            tb = results["traceback_ladder"]
            tb_detail = (f"; traceback-only {tb['1']['covered']}/{tb['1']['cases']} coverage@1 = {tb['1']['coverage']:.3f},"
                         f" coverage@5 = {tb['5']['coverage']:.3f}") if tb else ""
            check(f"task cases: coverage@1 >= {task_coverage_min}", t1["coverage"] >= task_coverage_min,
                  f"{t1['covered']}/{t1['cases']} = {t1['coverage']:.3f}; coverage@5 = "
                  f"{results['task_ladder']['5']['coverage']:.3f}{tb_detail}")
            # the Wave 1 target is the frame lane's: a traceback case counts only when a
            # range the frame lane produced covers its gold
            fl = results["frame_ladder"]
            fl1 = fl.get("1", {"covered": 0, "cases": 0, "coverage": 0.0})
            fl5 = fl.get("5", {"coverage": 0.0})
            check(f"traceback cases through the frame lane: coverage@1 >= {traceback_coverage_min}",
                  fl1["cases"] > 0 and fl1["coverage"] >= traceback_coverage_min,
                  f"{fl1['covered']}/{fl1['cases']} = {fl1['coverage']:.3f}; coverage@5 = {fl5['coverage']:.3f}")
            il = results["issue_ladder"]
            if il:
                check(f"issue cases through mode=task: coverage@1 >= {issue_coverage_min}",
                      il["1"]["coverage"] >= issue_coverage_min,
                      f"{il['1']['covered']}/{il['1']['cases']} = {il['1']['coverage']:.3f}; coverage@5 = "
                      f"{il['5']['coverage']:.3f}")
                results["summary"]["issue_coverage_min"] = issue_coverage_min
                results["summary"]["issue_coverage@1"] = il["1"]["coverage"]
                results["summary"]["issue_coverage@5"] = il["5"]["coverage"]
            once = task_search(api, ws, task_cases[0]["issue_text"])
            twice = task_search(api, ws, task_cases[0]["issue_text"])
            same = task_prediction(once) == task_prediction(twice)
            check("the same traceback task is byte-identical without a model", same, f"equal={same}")
            results["summary"]["task_coverage_min"] = task_coverage_min
            results["summary"]["traceback_coverage_min"] = traceback_coverage_min
            results["summary"]["task_coverage@1"] = t1["coverage"]
            results["summary"]["task_coverage@5"] = results["task_ladder"]["5"]["coverage"]
            if tb:
                results["summary"]["traceback_cases"] = tb["1"]["cases"]
                results["summary"]["traceback_coverage@1"] = tb["1"]["coverage"]
                results["summary"]["traceback_coverage@5"] = tb["5"]["coverage"]
                results["summary"]["traceback_frame_lane_coverage@1"] = fl["1"]["coverage"]
                results["summary"]["traceback_frame_lane_coverage@5"] = fl["5"]["coverage"]
    except Exception as e:  # noqa: BLE001 - the report records the harness failure
        check("harness completed without exception", False, repr(e))
    finally:
        if api is not None:
            api.stop()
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
