#!/usr/bin/env python3
"""Natural-language and commit-derived localization bench (EVAL-NL).

The retrieval gate (retrieval_gate.py) has every floor at its maximum on identifier
queries, so a change that helps or hurts prose queries is invisible to it. This bench
measures search on two gold sets:

- commit-derived cases (scripts/bench/gold-nl/cases.json, derive.py): this
  repository's own commit subjects as queries over its tree at the pinned commit, the
  gold being the declarations each commit changed, split into `ident` (the subject
  names code) and `nl` (it does not), with `long` queries (past the core's 12 searched
  terms) reported apart;
- hand-written cases (scripts/bench/gold-nl/hand.json): 40 concept queries and 10
  two-hop queries over the retrieval gate's fixture with near-synonym distractor files
  laid over it (scripts/bench/gold-nl/distractors).

Metrics per subset: file recall@5 and @10, symbol hit@10, MRR@10 and nDCG@10 (a hit is
relevant when it lies inside a gold declaration's span), and context cost: the
characters an agent reads up to and including the first gold hit, with the page
rendered at the search tool's default max_chars by the real Go page shape and budget
ladder (`xmustard-eval budget-render`). Rank metrics run against the resident core
worker (`xmustard-core serve`), once with every lane and once per lane turned off with
the hidden `XMUSTARD_SEARCH_LANES=-<lane>` switch (the ablation).

The bench also regenerates cases.json from the pinned commit and requires the bytes to
match (the derivation is deterministic for one pin and one core). It sets no floors
yet: it is report-only until three stable runs are recorded, and then floors are set at
the measured value minus the measured noise. The run fails on a harness error, an index
that does not answer the text lanes, a page that does not render through the budget
ladder, or a regeneration mismatch. Without the pinned commit in history (a shallow
clone) the commit set and its regeneration check are reported as skipped and the run
as incomplete; `--require-commit-set` makes that a failure.

The default configuration runs alone first, so its latency is a single worker's; the
ablation configurations then run side by side and their latency, taken under
contention, is reported apart and is not a baseline.

`--task` also measures `search mode=task` (C-FRAMES.2) on the same cases: the real API is
built and started over the same fixtures, each case's query is sent as a task with the
task page's widest limit (10 ranges), and each range is read as a hit (a symbol range at
its first line, a range with lines as a chunk, a bare file range as a file hit), so the
same metrics apply. It is reported apart (`task`), never mixed into the hybrid configs,
and its latency is the whole task answer's (every lane, through the API).

Design references, ideas only (NOTICE): claude-context's evaluation scripts (the
localization protocol, edited-file recall plus context cost), ai-memory's retrieval
tuning (gating a ranking change on a measured golden set), and code-review-graph's
practice of measuring long, prose-shaped questions apart (the `long` subset). No code,
text or data are copied from them.

Internal measurement only: not competitor parity and not proof of task success. No
model or provider calls.
"""

import argparse
import json
import math
import os
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
from concurrent.futures import ThreadPoolExecutor

HERE = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.abspath(os.path.join(HERE, "..", ".."))
GOLD_NL = os.path.join(HERE, "gold-nl")
sys.path.insert(0, GOLD_NL)

import derive  # noqa: E402

CASES = os.path.join(GOLD_NL, "cases.json")
HAND = os.path.join(GOLD_NL, "hand.json")
GOLD_REPO = os.path.join(HERE, "gold", "repo")
DISTRACTORS = os.path.join(GOLD_NL, "distractors")
LIMIT = 10  # the search tool's default page (workspaceops.DefaultSearchLimit)
WORKSPACE = "ws"
# the lanes the default search runs; intent is opt-in and never runs by default
ABLATED_LANES = ("bm25", "name", "fuzzy", "structural", "proximity", "docs")
LANES_ENV = "XMUSTARD_SEARCH_LANES"
TASK_LIMIT = 10  # mode=task's widest page (workspaceops.TaskMaxRanges)


# ---------------------------------------------------------------------------
# metrics (pure; pinned by test_retrieval_nl.py)
# ---------------------------------------------------------------------------

def gold_index(hit, gold):
    """Index of the gold declaration a hit lies in, or None. A hit lies in a
    declaration when it is on the same path and its line is inside the span; file and
    doc hits name no line of code."""
    if hit.get("kind") in ("file", "doc") or not hit.get("line"):
        return None
    span = hit.get("span")
    for i, g in enumerate(gold):
        lo, hi = g["lines"]
        if hit.get("path") != g["path"]:
            continue
        # a task range (task_hits) is a span: a declaration's own lines open on its doc
        # comment, above the name line a gold span starts at, so it lies in the gold
        # declaration when the two intersect
        if (span[0] <= hi and lo <= span[1]) if span else lo <= hit["line"] <= hi:
            return i
    return None


def file_recall(hits, gold, k):
    """Share of the gold files that a top-k hit names."""
    files = {g["path"] for g in gold}
    found = {h.get("path") for h in hits[:k]} & files
    return len(found) / len(files)


def first_gold_rank(hits, gold, k):
    """0-based rank of the first top-k hit inside a gold declaration, or None."""
    for i, h in enumerate(hits[:k]):
        if gold_index(h, gold) is not None:
            return i
    return None


def symbol_hit(hits, gold, k):
    return 1.0 if first_gold_rank(hits, gold, k) is not None else 0.0


def reciprocal_rank(hits, gold, k):
    r = first_gold_rank(hits, gold, k)
    return 0.0 if r is None else 1.0 / (r + 1)


def ndcg(hits, gold, k):
    """Binary-relevance nDCG@k: each gold declaration counts once, at the first hit
    inside it; the ideal ranks every gold declaration first."""
    seen, dcg = set(), 0.0
    for i, h in enumerate(hits[:k]):
        g = gold_index(h, gold)
        if g is not None and g not in seen:
            seen.add(g)
            dcg += 1.0 / math.log2(i + 2)
    ideal = sum(1.0 / math.log2(i + 2) for i in range(min(len(gold), k)))
    return dcg / ideal if ideal else 0.0


def case_metrics(hits, gold):
    return {
        "file_recall@5": file_recall(hits, gold, 5),
        "file_recall@10": file_recall(hits, gold, 10),
        "symbol_hit@10": symbol_hit(hits, gold, 10),
        "mrr@10": reciprocal_rank(hits, gold, 10),
        "ndcg@10": ndcg(hits, gold, 10),
    }


METRICS = ("file_recall@5", "file_recall@10", "symbol_hit@10", "mrr@10", "ndcg@10")


def mean_metrics(rows):
    """Mean of each metric over rows (None when there are no rows)."""
    if not rows:
        return {m: None for m in METRICS} | {"n": 0}
    return {m: round(sum(r[m] for r in rows) / len(rows), 4) for m in METRICS} | {"n": len(rows)}


def _skip_ws(text, i):
    while i < len(text) and text[i] in " \t\r\n":
        i += 1
    return i


def top_members(text):
    """[(key, start, end, value)] of a JSON object's top-level members, by character
    offset in `text`, in document order."""
    dec = json.JSONDecoder()
    i = _skip_ws(text, 0)
    if text[i] != "{":
        raise ValueError("not a JSON object")
    i = _skip_ws(text, i + 1)
    out = []
    while text[i] != "}":
        key, i = dec.raw_decode(text, i)
        i = _skip_ws(text, i)
        if text[i] != ":":
            raise ValueError(f"expected ':' at {i}")
        i = _skip_ws(text, i + 1)
        value, end = dec.raw_decode(text, i)
        out.append((key, i, end, value))
        i = _skip_ws(text, end)
        if text[i] == ",":
            i = _skip_ws(text, i + 1)
    return out


def array_elements(text, start):
    """[(start, end, value)] of the elements of the JSON array at `start`."""
    dec = json.JSONDecoder()
    if text[start] != "[":
        raise ValueError("not a JSON array")
    i = _skip_ws(text, start + 1)
    out = []
    while text[i] != "]":
        value, end = dec.raw_decode(text, i)
        out.append((i, end, value))
        i = _skip_ws(text, end)
        if text[i] == ",":
            i = _skip_ws(text, i + 1)
    return out


def context_cost(text, gold):
    """Characters of a rendered search answer up to and including its first gold hit,
    or None when the rendered page holds none (a budget that cut the hits to counts
    holds none)."""
    for key, start, _, value in top_members(text):
        if key != "hits" or not isinstance(value, list):
            continue
        for _, end, hit in array_elements(text, start):
            if isinstance(hit, dict) and gold_index(hit, gold) is not None:
                return end
    return None


def task_hits(answer):
    """A `search mode=task` answer as hits the rank metrics read, in page order: a symbol
    range is a symbol hit over its lines, a range carrying lines (a chunk the concept lane
    ranked, a frame's file line) is a chunk hit over them, and a bare file range names a
    path and no line, so it counts toward file recall only. A range lies in a gold
    declaration when its lines intersect the gold span (gold_index)."""
    hits = []
    for r in (answer or {}).get("ranges") or []:
        lines = r.get("lines") or []
        kind = "symbol" if r.get("kind") == "symbol" else ("chunk" if lines else "file")
        hits.append({"kind": kind, "path": r.get("path"), "line": lines[0] if lines else None,
                     "span": [lines[0], lines[-1]] if lines else None, "lanes": r.get("lanes") or []})
    return hits


def cost_summary(costs):
    found = [c for c in costs if c is not None]
    return {
        "n": len(costs),
        "gold_in_page": len(found),
        "mean_chars": round(sum(found) / len(found), 1) if found else None,
        "median_chars": statistics.median(found) if found else None,
        "max_chars": max(found) if found else None,
    }


# ---------------------------------------------------------------------------
# the resident worker
# ---------------------------------------------------------------------------

def bench_env(lanes):
    """The core environment of every bench command (derive.core_env): the index build,
    its stats and the resident worker read one index the same way."""
    return derive.core_env(lanes)


class Serve:
    """`xmustard-core serve`, answering framed JSON-RPC calls one at a time."""

    def __init__(self, core, env):
        self.p = subprocess.Popen([core, "serve", "--max-inflight=1", "--trim-idle-ms=0"],
                                  stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env)
        self.next = 0
        self.call("initialize", [])

    def call(self, method, args):
        self.next += 1
        body = json.dumps({"jsonrpc": "2.0", "id": self.next, "method": method,
                           "params": {"args": args}}).encode()
        self.p.stdin.write(b"Content-Length: %d\r\nXmustard-Id: %d\r\n\r\n" % (len(body), self.next) + body)
        self.p.stdin.flush()
        while True:
            msg = self._read()
            if msg.get("id") == self.next:
                break
        if "error" in msg:
            raise RuntimeError(f"serve {method}: {msg['error']}")
        return msg["result"]

    def _read(self):
        length = None
        while True:
            line = self.p.stdout.readline()
            if not line:
                raise EOFError("serve closed its output")
            line = line.strip()
            if not line:
                if length is not None:
                    break
                continue
            k, _, v = line.decode().partition(":")
            if k.lower() == "content-length":
                length = int(v)
        return json.loads(self.p.stdout.read(length))

    def close(self):
        self.p.kill()
        self.p.wait()


# ---------------------------------------------------------------------------
# fixtures and binaries
# ---------------------------------------------------------------------------

def run(cmd, cwd=None, **kw):
    return subprocess.run(cmd, cwd=cwd, check=True, capture_output=True, **kw)


def eval_bin(tmp):
    binp = os.environ.get("XMUSTARD_EVAL_BIN")
    if not binp:
        binp = os.path.join(tmp, "xmustard-eval")
        run(["go", "build", "-o", binp, "./cmd/xmustard-eval"], cwd=os.path.join(REPO_ROOT, "api-go"))
    return binp


def index_tree(core, root):
    derive.commit_tree(root)
    run([core, "index", "build", root], env=bench_env(None))
    return json.loads(run([core, "index", "stats", root], text=True, env=bench_env(None)).stdout)


def pinned_tree(repo, pin, dest):
    os.makedirs(dest)
    archive = run(["git", "-C", repo, "archive", "--format=tar", pin]).stdout
    run(["tar", "-x", "-C", dest], input=archive)


def hand_tree(dest):
    shutil.copytree(GOLD_REPO, dest)
    shutil.copytree(DISTRACTORS, dest, dirs_exist_ok=True)


def pin_reachable(repo, pin):
    return subprocess.run(["git", "-C", repo, "cat-file", "-e", pin + "^{commit}"],
                          capture_output=True).returncode == 0


# ---------------------------------------------------------------------------
# the bench
# ---------------------------------------------------------------------------

def subsets_of(case):
    """The report subsets a case belongs to."""
    if "commit" in case:
        out = ["commit", f"commit:{case['tag']}"]
        if case.get("long"):
            out.append("commit:long")
        return out
    return ["hand", f"hand:{case['kind']}"]


def gold_of(case):
    return case["gold"] if isinstance(case["gold"], list) else [case["gold"]]


def run_config(core, lanes, fixtures):
    """Every case of every fixture through one resident worker with `lanes` set:
    (metric rows by subset, latencies, text-lane degradations, answers)."""
    serve = Serve(core, bench_env(lanes))
    rows, latencies, degraded, answers = {}, [], set(), []
    try:
        for kind, root, cases in fixtures:
            for case in cases:
                t0 = time.perf_counter()
                res = serve.call("search", [root, WORKSPACE, case["query"], str(LIMIT)])
                latencies.append(time.perf_counter() - t0)
                degraded.update(d for d in res.get("degradations") or []
                                if "need the code index" in d or "need index schema" in d)
                m = case_metrics(res.get("hits") or [], gold_of(case))
                for subset in subsets_of(case):
                    rows.setdefault(subset, []).append(m)
                answers.append((case, kind, res, m))
    finally:
        serve.close()
    return rows, latencies, degraded, answers


def start_api(tmp, core, worker=False):
    """Build and start the real API (only `--task` needs it); the core path (and, with
    ``worker``, XMUSTARD_CORE_WORKER=1, the resident worker the API keeps opt-in) goes to
    the API child's environment only."""
    sys.path.insert(0, os.path.join(REPO_ROOT, "scripts", "e2e"))
    from harness import Api  # noqa: E402 - only the task measurement needs it

    api_bin = os.environ.get("XMUSTARD_API_BIN")
    if not api_bin:
        api_bin = os.path.join(tmp, "xmustard-api")
        run(["go", "build", "-o", api_bin, "./cmd/xmustard-api"], cwd=os.path.join(REPO_ROOT, "api-go"))
    data = os.path.join(tmp, "api-data")
    os.makedirs(data, exist_ok=True)
    env = {"XMUSTARD_CORE_BIN": core}
    if worker:
        env["XMUSTARD_CORE_WORKER"] = "1"
    return Api(api_bin, data, env).start()


def task_seeded(answer):
    """Whether a task answer has neighbour seeds: a symbol range the frame or identifier
    lane produced, whose callers and callees the neighbour lane reads (C-FRAMES.2)."""
    return any(r.get("kind") == "symbol" and ({"frame", "identifier"} & set(r.get("lanes") or []))
               for r in (answer or {}).get("ranges") or [])


def latency_summary(seconds):
    """Mean and max of latencies in seconds, in milliseconds (None when there are none)."""
    if not seconds:
        return None
    return {"n": len(seconds), "mean": round(1000 * sum(seconds) / len(seconds), 2),
            "max": round(1000 * max(seconds), 2)}


def run_task(api, fixtures):
    """Every case of every fixture through `search mode=task` on the API: (metric rows by
    subset, latencies, answers)."""
    import urllib.parse

    rows, latencies, answers = {}, [], []
    for kind, root, cases in fixtures:
        status, snap, _ = api.request("POST", "/api/workspaces/load", {"root_path": root, "auto_scan": True},
                                      timeout=600)
        if status != 200:
            raise RuntimeError(f"the {kind} fixture did not load: {status} {snap}")
        ws = snap["workspace"]["workspace_id"]
        for case in cases:
            q = urllib.parse.urlencode({"mode": "task", "q": case["query"], "limit": TASK_LIMIT})
            t0 = time.perf_counter()
            status, body, _ = api.request("GET", f"/api/workspaces/{ws}/search?{q}", timeout=300)
            took = time.perf_counter() - t0
            latencies.append(took)
            if status != 200:
                raise RuntimeError(f"{case['id']}: search mode=task answered {status}: {body}")
            hits = task_hits(body)
            m = case_metrics(hits, gold_of(case))
            for subset in subsets_of(case):
                rows.setdefault(subset, []).append(m)
            answers.append((case, hits, body, m | {"latency_ms": round(1000 * took, 2)}))
    return rows, latencies, answers


def lanes_of_first_gold(hits, gold):
    """The lanes of the first top-k task range inside a gold declaration, or None."""
    r = first_gold_rank(hits, gold, TASK_LIMIT)
    return None if r is None else hits[r].get("lanes")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--report")
    ap.add_argument("--keep", action="store_true")
    ap.add_argument("--repo", default=os.environ.get("XMUSTARD_NL_REPO", REPO_ROOT),
                    help="git repository holding the pinned commit (default: this checkout)")
    ap.add_argument("--no-ablation", action="store_true", help="run the default lanes only")
    ap.add_argument("--workers", type=int, default=4, help="ablation workers run side by side")
    ap.add_argument("--require-commit-set", action="store_true",
                    help="fail, rather than skip, when the pinned commit is not in --repo")
    ap.add_argument("--task", action="store_true",
                    help="also measure search mode=task through the API (C-FRAMES.2)")
    ap.add_argument("--task-worker", action="store_true",
                    help="run the --task API with the resident worker (XMUSTARD_CORE_WORKER=1)")
    args = ap.parse_args()
    checks, notes = [], []
    results = {"report_only": True, "floors": None, "limit": LIMIT, "configs": {}, "context_cost": {}}

    def check(label, ok, detail=""):
        checks.append({"check": label, "ok": bool(ok), "detail": detail})
        print(f"[{'PASS' if ok else 'FAIL'}] {label}" + (f" — {detail}" if detail else ""), flush=True)

    def skip(label, detail):
        checks.append({"check": label, "ok": None, "skipped": True, "detail": detail})
        print(f"[SKIP] {label} — {detail}", flush=True)

    tmp = tempfile.mkdtemp(prefix="xm-retrieval-nl-")
    try:
        core = derive.core_bin()
        evalp = eval_bin(tmp)
        commit_doc = json.load(open(CASES))
        hand_doc = json.load(open(HAND))
        pin = commit_doc["pin"]
        results.update(core=core, pin=pin, commit_counts=commit_doc["counts"])
        fixtures = []
        if pin_reachable(args.repo, pin):
            t0 = time.time()
            regenerated = derive.generate(args.repo, pin, core)
            with open(CASES, encoding="utf-8") as f:
                same = f.read() == regenerated
            check("cases.json regenerates byte for byte from the pin", same,
                  f"pin {pin[:12]}, {time.time() - t0:.1f}s")
            root = os.path.join(tmp, "pinned")
            pinned_tree(args.repo, pin, root)
            stats = index_tree(core, root)
            fixtures.append(("commit", root, commit_doc["cases"]))
            results["commit_fixture"] = {k: stats.get(k) for k in ("db_bytes", "analyzer_version", "coverage")}
        else:
            why = (f"pin {pin[:12]} is not in {args.repo} (a shallow clone? pass --repo or "
                   "XMUSTARD_NL_REPO): the commit-derived set was not measured")
            if args.require_commit_set:
                check("cases.json regenerates byte for byte from the pin", False, why)
            else:
                skip("cases.json regenerates byte for byte from the pin", why)
        root = os.path.join(tmp, "hand")
        hand_tree(root)
        stats = index_tree(core, root)
        results["hand_fixture"] = {k: stats.get(k) for k in ("db_bytes", "analyzer_version", "coverage")}
        fixtures.append(("hand", root, hand_doc["cases"]))

        configs = [("default", None)]
        if not args.no_ablation:
            configs += [(f"-{lane}", f"-{lane}") for lane in ABLATED_LANES]
        # each configuration is its own resident worker. The default runs alone, so its
        # latency is one worker's; the ablations then run side by side.
        done = {"default": run_config(core, None, fixtures)}
        with ThreadPoolExecutor(max_workers=max(1, min(args.workers, len(configs) - 1))) as pool:
            done.update(zip([n for n, _ in configs[1:]],
                            pool.map(lambda c: run_config(core, c[1], fixtures), configs[1:])))
        pages = []  # default answers, for the context cost
        for name, lanes in configs:
            rows, latencies, degraded, answers = done[name]
            if lanes is None:
                pages = answers
                check("the index answers the text lanes for every query", not degraded, "; ".join(sorted(degraded)))
            latency = {"mean": round(1000 * sum(latencies) / len(latencies), 2),
                       "max": round(1000 * max(latencies), 2)}
            results["configs"][name] = {
                "lanes": lanes or "all",
                "subsets": {s: mean_metrics(r) for s, r in sorted(rows.items())},
                # an ablation's latency is taken beside the other ablations' workers
                ("latency_ms" if lanes is None else "latency_ms_under_contention"): latency,
            }

        # context cost: each default page as the search tool renders it
        lines = "".join(json.dumps({"workspace_id": WORKSPACE, "query": c["query"], "result": res}) + "\n"
                        for c, _, res, _ in pages)
        out = run([evalp, "budget-render"], input=lines, text=True).stdout.splitlines()
        check("every page renders through the budget ladder", len(out) == len(pages), f"{len(out)}/{len(pages)}")
        costs, per_case = {}, []
        for (case, kind, res, m), line in zip(pages, out):
            rendered = json.loads(line)
            cost = context_cost(rendered["text"], gold_of(case))
            for subset in subsets_of(case):
                costs.setdefault(subset, []).append(cost)
            per_case.append({"id": case["id"], "subset": subsets_of(case)[1], "query": case["query"],
                             "first_gold_rank": first_gold_rank(res.get("hits") or [], gold_of(case), LIMIT),
                             "context_cost": cost, "rendered_chars": rendered["chars"]} | m)
        results["context_cost"] = {s: cost_summary(c) for s, c in sorted(costs.items())}
        results["cases"] = per_case
        default = results["configs"]["default"]["subsets"]
        results["ablation_delta"] = {
            name: {s: {m: (None if v[m] is None or default[s][m] is None else round(v[m] - default[s][m], 4))
                       for m in METRICS}
                   for s, v in cfg["subsets"].items()}
            for name, cfg in results["configs"].items() if name != "default"
        }
        if args.task:
            api = start_api(tmp, core, worker=args.task_worker)
            try:
                rows, latencies, answers = run_task(api, fixtures)
            finally:
                api.stop()
            seeded = [b for (_, _, b, _), lat in zip(answers, latencies) if task_seeded(b)]
            results["task"] = {
                "limit": TASK_LIMIT,
                "resident_worker": args.task_worker,
                "subsets": {s: mean_metrics(r) for s, r in sorted(rows.items())},
                "latency_ms": {"mean": round(1000 * sum(latencies) / len(latencies), 2),
                               "max": round(1000 * max(latencies), 2)},
                # the neighbour lane reads only when the page has a frame or identifier seed
                "latency_ms_seeded": latency_summary(
                    [lat for (_, _, b, _), lat in zip(answers, latencies) if task_seeded(b)]),
                "latency_ms_unseeded": latency_summary(
                    [lat for (_, _, b, _), lat in zip(answers, latencies) if not task_seeded(b)]),
                "neighbour_cases": sum(1 for b in seeded
                                       if any("neighbour" in (r.get("lanes") or []) for r in b.get("ranges") or [])),
            }
            results["task_cases"] = [
                {"id": case["id"], "subset": subsets_of(case)[1], "query": case["query"],
                 "first_gold_rank": first_gold_rank(hits, gold_of(case), TASK_LIMIT),
                 "first_gold_lanes": lanes_of_first_gold(hits, gold_of(case)),
                 "degradations": body.get("degradations") or []} | m
                for case, hits, body, m in answers
            ]
            check("search mode=task answered every case", len(answers) == sum(len(c) for _, _, c in fixtures),
                  f"{len(answers)} answers")
    except Exception as e:  # noqa: BLE001 - the report records the harness failure
        check("harness completed without exception", False, repr(e))
    finally:
        if not args.keep:
            shutil.rmtree(tmp, ignore_errors=True)

    summary = {"suite": "retrieval-nl", **tally(checks), "checks": checks, "notes": notes, **results}
    if args.report:
        with open(args.report, "w") as f:
            json.dump(summary, f, indent=1)
    print_table(summary)
    print(json.dumps({k: summary[k] for k in ("suite", "passed", "failed", "skipped", "complete")}))
    return 1 if summary["failed"] else 0


def tally(checks):
    """Passed, failed and skipped checks; a run with a skipped check is incomplete."""
    passed = sum(1 for c in checks if c["ok"] is True)
    failed = sum(1 for c in checks if c["ok"] is False)
    skipped = sum(1 for c in checks if c.get("skipped"))
    return {"passed": passed, "failed": failed, "skipped": skipped, "complete": skipped == 0 and failed == 0}


def print_table(summary):
    configs = summary.get("configs") or {}
    if "default" not in configs:
        return
    print(f"\n{'subset':<16} {'n':>4} " + " ".join(f"{m:>14}" for m in METRICS) + f" {'cost_mean':>10} {'in_page':>8}")
    costs = summary.get("context_cost") or {}
    for s, v in configs["default"]["subsets"].items():
        c = costs.get(s, {})
        print(f"{s:<16} {v['n']:>4} " + " ".join(f"{v[m]:>14}" for m in METRICS)
              + f" {str(c.get('mean_chars')):>10} {str(c.get('gold_in_page')):>8}")
    for name, delta in (summary.get("ablation_delta") or {}).items():
        print(f"\nablation {name} (delta vs default)")
        for s, v in delta.items():
            print(f"  {s:<14} " + " ".join(f"{m}={v[m]:+.4f}" for m in METRICS if v[m] is not None))
    task = summary.get("task")
    if task:
        print(f"\nsearch mode=task (limit {task['limit']}, latency mean {task['latency_ms']['mean']} ms, "
              f"resident worker {task.get('resident_worker')}; seeded {task.get('latency_ms_seeded')}, "
              f"unseeded {task.get('latency_ms_unseeded')}, cases with a neighbour {task.get('neighbour_cases')})")
        for s, v in task["subsets"].items():
            print(f"{s:<16} {v['n']:>4} " + " ".join(f"{v[m]:>14}" for m in METRICS))


if __name__ == "__main__":
    sys.exit(main())
