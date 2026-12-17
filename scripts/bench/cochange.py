#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 Tirth Kanani
# Copyright 2026 xMustard contributors
#
# Translated from code-review-graph@6b12d11
# code_review_graph/eval/benchmarks/impact_accuracy.py (lines 9-30 and 125-184: the two
# ground-truth modes, the single-file skip, the seed rule, the error rows kept out of
# every aggregate, and the precision/recall/F1 arithmetic). Changes by xMustard
# contributors:
#   - the predictor is xMustard's own impact: the seed file's referrers (`impact path=`,
#     depth 2) and the walk from only the seed file's changed symbols, which
#     `impact scope=commit head=<sha>` names and the snapshot's index maps;
#   - predictions are ranked (first visit: hop count, then path) and scored at
#     precision@10, recall@10, recall@20 and F1@10 per language, not as one set;
#   - commits are selected from history (the last N non-merge commits before a pinned
#     snapshot that change 2-20 source files, all present at the snapshot) with every
#     skip counted by reason, instead of a configured commit list;
#   - the circular mode grades against the co-changed files plus the seed's own
#     depth-1 referrers, and it is reported apart and never gated;
#   - a companions mode (hold one file out, predict it from earlier co-change history:
#     the harness's own reference predictor, and xMustard's `changetrack companions`
#     read at the commit's parent) and a per-language ratchet against
#     cochange_baseline.json are new.
# The bounded, read-once history walk follows code_review_graph/changes.py:307-535 as
# an idea only; no code is copied from it.
"""Co-change harness: impact ranking and companions measured against Git history.

EVAL-COCHANGE. One harness, two modes, both graded by what authors actually changed
together, never by the graph that makes the prediction:

impact
    For each target at a pinned snapshot P, build the index once. Take the last N
    (300) non-merge commits before P that change 2-20 source files, all present at P.
    The seed is the first changed source file in sorted order; the truth is the other
    changed source files. The prediction is `impact path=<seed>` (its referrers to
    depth 2) united with the depth-2 walk from only the seed file's changed symbols,
    which `impact scope=commit head=<sha>` names (`symbolgraph changes`) and P's index
    maps. A predictor error is an error row, kept in the report and out of every
    aggregate. Variants: `first_visit` ranks by hop count, then path; `weighted`
    ranks by the walk's score once the core has `order=score` (C-WEIGHTED), and is
    reported unavailable until then.

    The circular upper bound grades the same ranking against the co-changed files
    plus the seed's own depth-1 referrers. That truth comes partly from the graph the
    predictor walks, so it is inflated by construction: reported, never gated.

companions
    For the same commits, hold out the seed file and predict it from the other
    changed files using only earlier history: association rules over co-change
    counts (Zimmermann et al. 2004, "Mining version histories to guide software
    changes"), confidence n(r, c) / n(r), best rule per candidate. Recall@5 and
    precision@5. Two variants: `holdout` is the reference predictor (unfloored rules
    over the source files of commits of at most 20 of them), which reads only Git;
    `core` is the product's own answer (C-COMPANIONS): `xmustard-core changetrack
    companions` over the other files, at the commit's parent, graded on its top 5 as
    served (every path it lists, a non-source file included, with its support and
    confidence floors and its recency weight). A core without the subcommand reports
    `core` unavailable.

Targets: xMustard itself at a pinned commit (local history, fetched from the remote
only when the checkout lacks the commit) and the parity fixtures in
parity_fixtures.json, fetched with their `history_depth` (networked). This is a local
or nightly gate (`make bench-impact`), never a per-PR one: co-change truth is noisy, so
the gate is a ratchet against cochange_baseline.json, never an absolute threshold.

Internal measurement only: not competitor parity and not proof of task success. No
model or provider calls.
"""

import argparse
import concurrent.futures
import hashlib
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time

HERE = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.abspath(os.path.join(HERE, "..", ".."))
BASELINE_PATH = os.path.join(HERE, "cochange_baseline.json")
FIXTURES_PATH = os.path.join(HERE, "parity_fixtures.json")

# Bump when the truth, the selection or the predictor's definition changes: a baseline
# recorded under another protocol is not comparable and must be reset, not ratcheted.
PROTOCOL = 1

N_COMMITS = 300
MIN_FILES = 2
MAX_FILES = 20
IMPACT_DEPTH = 2
# Per depth tier, per seed symbol: enough that recall@20 is never cut by the page.
IMPACT_LIMIT = 200
# Seed symbols walked per row; a seed with more is walked from the first ones in
# (path, line) order and the row says so.
MAX_SEED_SYMBOLS = 50
IMPACT_TIMEOUT_MS = 60_000
COMPANIONS_K = 5
# One core companions read (a resolve, a shallow check, one bounded git log and one
# cat-file); the core kills its own git log at 60 s.
CORE_COMPANIONS_TIMEOUT_S = 120
IMPACT_KS = (10, 20)
# The history read is bounded (code-review-graph changes.py's lesson): a commit cap,
# one read per target shared by both modes, and a time budget.
MAX_HISTORY = 20_000
HISTORY_TIMEOUT_S = 300
WORKSPACE = "cochange"

SKIP_REASONS = (
    "snapshot",          # P itself: the commits are taken before it
    "no_parent",         # a root commit or the shallow boundary: no diff to read
    "no_source_files",   # changes no source file
    "single_file",       # one source file: nothing co-changed to grade against
    "too_many_files",    # more than MAX_FILES source files
    "not_at_snapshot",   # a changed source file is absent at P
)

# The indexed languages' extensions (rust-core/src/index/lang). Used only for paths
# that are absent at P, which P's index cannot classify; test_cochange checks this
# table against the packs so it cannot drift.
EXTENSIONS = {
    "rs": "rust", "go": "go", "ts": "typescript", "mts": "typescript", "cts": "typescript",
    "tsx": "tsx", "js": "javascript", "jsx": "javascript", "mjs": "javascript",
    "cjs": "javascript", "java": "java", "cpp": "cpp", "hpp": "cpp", "cc": "cpp",
    "cxx": "cpp", "hh": "cpp", "hxx": "cpp", "rb": "ruby", "rake": "ruby", "sh": "bash",
    "bash": "bash", "py": "python", "pyi": "python", "swift": "swift", "php": "php",
    "cs": "csharp", "c": "c", "h": "c", "kt": "kotlin", "kts": "kotlin",
}

COMMIT_MARK = "\x01cochange-commit\x02"


class HarnessError(Exception):
    """A target could not be prepared or read: the whole target fails, loudly."""


# --------------------------------------------------------------------------------------
# Git and the core
# --------------------------------------------------------------------------------------

GIT_FIXED = ["-c", "core.quotePath=false", "-c", "log.showSignature=false",
             "-c", "diff.renames=false", "-c", "core.autocrlf=false"]


def git(args, cwd, check=True, timeout=None):
    env = dict(os.environ)
    env.update({"GIT_CONFIG_NOSYSTEM": "1", "GIT_TERMINAL_PROMPT": "0", "LC_ALL": "C"})
    p = subprocess.run(["git", *GIT_FIXED, *args], cwd=cwd, env=env, capture_output=True,
                       text=True, errors="surrogateescape", timeout=timeout)
    if check and p.returncode != 0:
        raise HarnessError(f"git {' '.join(args[:3])} failed in {cwd}: {p.stderr.strip()[:300]}")
    return p


def core_bin(given=None):
    core = given or os.environ.get("XMUSTARD_CORE_BIN")
    if not core:
        rust = os.path.join(REPO_ROOT, "rust-core")
        subprocess.run(["cargo", "build", "--release", "--quiet", "--bin", "xmustard-core"],
                       cwd=rust, check=True)
        core = os.path.join(rust, "target", "release", "xmustard-core")
    return os.path.abspath(core)


class CoreError(Exception):
    """One predictor call failed: its row becomes an error row."""


def core_caller(core):
    """A function running one `symbolgraph` subcommand and returning its JSON."""

    def call(sub, root, *rest, flags=()):
        cmd = [core, "symbolgraph", sub, *flags, root, WORKSPACE, *rest]
        p = subprocess.run(cmd, capture_output=True, text=True, timeout=IMPACT_TIMEOUT_MS / 1000 + 60)
        if p.returncode != 0:
            raise CoreError(f"{sub} exited {p.returncode}: {p.stderr.strip()[:200]}")
        try:
            return json.loads(p.stdout)
        except ValueError as e:
            raise CoreError(f"{sub}: not JSON ({e})") from e

    return call


# --------------------------------------------------------------------------------------
# History: one bounded read per target, shared by selection and companions
# --------------------------------------------------------------------------------------

def parse_log(text):
    """Commits of `git log -z --name-only --format=<COMMIT_MARK>%H %P`, newest first.

    Each is (sha, parents, files). NUL-separated names keep unusual paths intact.
    """
    commits = []
    for token in text.split("\0"):
        token = token.lstrip("\n")
        if not token:
            continue
        if token.startswith(COMMIT_MARK):
            head = token[len(COMMIT_MARK):].split()
            commits.append((head[0], head[1:], []))
        elif commits:
            commits[-1][2].append(token)
    return commits


def read_history(root, snapshot, limit=MAX_HISTORY):
    p = git(["log", "--no-merges", "--no-renames", "-z", "--name-only",
             f"--max-count={limit}", f"--format={COMMIT_MARK}%H %P", snapshot],
            root, timeout=HISTORY_TIMEOUT_S)
    return parse_log(p.stdout)


def make_classifier(index_files, present, excludes=()):
    """`source(path)` -> language or None.

    A path present at P is a source file exactly when P's index has it (so ignored and
    oversized files are not); a path absent at P (history only) is classified by its
    extension. Excluded prefixes (a fixture's separately licensed tree) never count.
    """

    def source(path):
        if any(path.startswith(e) for e in excludes):
            return None
        if path in present:
            return index_files.get(path)
        return EXTENSIONS.get(path.rsplit(".", 1)[-1].lower()) if "." in path else None

    return source


def select_commits(history, snapshot, source, present, n=N_COMMITS):
    """The last `n` eligible commits before the snapshot, newest first, and the skips.

    Returns (selected, skipped, scanned): each selected entry is (sha, sorted source
    files); skipped counts every passed-over commit by reason; scanned is how many
    commits were looked at before `n` were found (or history ran out).
    """
    skipped = dict.fromkeys(SKIP_REASONS, 0)
    selected = []
    scanned = 0
    for sha, parents, files in history:
        if len(selected) >= n:
            break
        scanned += 1
        if sha == snapshot:
            skipped["snapshot"] += 1
            continue
        if not parents:
            skipped["no_parent"] += 1
            continue
        src = sorted({f for f in files if source(f)})
        if not src:
            skipped["no_source_files"] += 1
        elif len(src) < MIN_FILES:
            skipped["single_file"] += 1
        elif len(src) > MAX_FILES:
            skipped["too_many_files"] += 1
        elif any(f not in present for f in src):
            skipped["not_at_snapshot"] += 1
        else:
            selected.append((sha, src))
    return selected, skipped, scanned


def selection_fingerprint(selected):
    """SHA-256 over the selected commits and their source files, in order.

    The floors are means over exactly these commits. A core change that alters what
    the index counts as a source file selects other commits at the same snapshot, N
    and protocol; the fingerprint makes that run incomparable instead of ratcheted.
    """
    h = hashlib.sha256()
    for sha, files in selected:
        h.update("\0".join([sha, *files]).encode("utf-8", "surrogateescape"))
        h.update(b"\n")
    return h.hexdigest()


# --------------------------------------------------------------------------------------
# Metrics (translated from impact_accuracy.py's _scored_row, ranked at k)
# --------------------------------------------------------------------------------------

def precision_at(ranked, actual, k):
    """Hits in the top k over what was listed there (0 when nothing was listed)."""
    top = ranked[:k]
    return sum(1 for p in top if p in actual) / max(len(top), 1)


def recall_at(ranked, actual, k):
    return sum(1 for p in ranked[:k] if p in actual) / max(len(actual), 1)


def f1(precision, recall):
    return 2 * precision * recall / max(precision + recall, 0.001)


def scores(ranked, actual):
    p10 = precision_at(ranked, actual, 10)
    r10 = recall_at(ranked, actual, 10)
    return {
        "precision@10": round(p10, 4),
        "recall@10": round(r10, 4),
        "recall@20": round(recall_at(ranked, actual, 20), 4),
        "f1@10": round(f1(p10, r10), 4),
    }


IMPACT_METRICS = ("precision@10", "recall@10", "recall@20", "f1@10")
COMPANION_METRICS = ("recall@5", "precision@5")


def aggregate(rows, metrics, key=None):
    """Means per language and over all, from ok rows only.

    Error and skipped rows stay in the report but never contribute to a number
    (impact_accuracy.py's rule: a failed prediction must not read as a fake score).
    """
    key = key or (lambda r: r)
    groups = {}
    for r in rows:
        if r["status"] != "ok":
            continue
        for g in ("all", r["language"]):
            groups.setdefault(g, []).append(key(r))
    out = {}
    for g, vals in sorted(groups.items()):
        out[g] = {"rows": len(vals)}
        for m in metrics:
            out[g][m] = round(sum(v[m] for v in vals) / len(vals), 4)
    out.setdefault("all", {"rows": 0})
    return out


def row_counts(rows):
    out = {"ok": 0, "error": 0, "skipped": 0}
    for r in rows:
        out[r["status"]] = out.get(r["status"], 0) + 1
    return out


# --------------------------------------------------------------------------------------
# impact mode
# --------------------------------------------------------------------------------------

def seed_uids(changes, seed, limit=MAX_SEED_SYMBOLS):
    """UIDs of the seed file's changed symbols that P's graph has, in (line, name)
    order, deduplicated; and whether `limit` cut them.

    `Kind:path:Qualified` is a UID the index's lookup accepts without the arity or
    collision suffix (overloads of one name in one file are walked together). Symbols
    of other files are left out: the walk must see only the seed, never the commit.
    """
    rows = [s for s in changes.get("changed_symbols") or []
            if s.get("path") == seed and s.get("graph_match") not in (None, "none", "file")]
    rows.sort(key=lambda s: (s.get("line") or 0, s.get("name") or ""))
    uids = []
    for s in rows:
        uid = f"{s['kind']}:{seed}:{s['name']}"
        if uid not in uids:
            uids.append(uid)
    return uids[:limit], len(uids) > limit


def rank(file_refs, walks, seed, variant="first_visit"):
    """The ranked prediction: every path once, the seed left out.

    file_refs: [(path, distance)] from `impact path=`; walks: impact results, each with
    by_depth tiers of items. first_visit ranks by the smallest hop count that reached a
    path, then by path. weighted ranks walk items by their best `score` (highest
    first), then the remaining file referrers in first-visit order.
    """
    depth = {}
    best = {}
    for path, d in file_refs:
        depth[path] = min(depth.get(path, d), d)
    for w in walks:
        for tier in w.get("by_depth") or []:
            for item in tier.get("items") or []:
                p = item["path"]
                depth[p] = min(depth.get(p, tier["depth"]), tier["depth"])
                if "score" in item:
                    best[p] = max(best.get(p, 0.0), float(item["score"]))
    depth.pop(seed, None)
    best.pop(seed, None)
    first = sorted(depth, key=lambda p: (depth[p], p))
    if variant == "first_visit":
        return first
    scored = sorted(best, key=lambda p: (-best[p], depth[p], p))
    return scored + [p for p in first if p not in best]


def variant_flags(variant):
    return ["--order=score"] if variant == "weighted" else []


def predict_impact(call, root, sha, seed, variant="first_visit"):
    """One impact-mode prediction; raises CoreError when a core call fails."""
    fi = call("impact-file", root, seed, str(IMPACT_DEPTH))
    if not fi.get("found"):
        raise CoreError("the seed file is not in the snapshot's graph")
    file_refs = [(i["path"], i["distance"]) for i in fi.get("impacted") or []]
    changes = call("changes", root, flags=[
        "--scope=commit", f"--head={sha}", "--symbols=500", "--max-depth=1",
        "--summary-only=true", f"--timeout-ms={IMPACT_TIMEOUT_MS}"])
    uids, cut = seed_uids(changes, seed)
    walks = []
    for uid in uids:
        # Tests are walked: the truth counts a co-changed test file like any other
        # source file, so a predictor that never lists tests could not reach it.
        w = call("impact", root, uid, flags=[
            f"--max-depth={IMPACT_DEPTH}", f"--limit={IMPACT_LIMIT}", "--include-tests=true",
            f"--timeout-ms={IMPACT_TIMEOUT_MS}", *variant_flags(variant)])
        if w.get("partial"):
            raise CoreError(f"the walk from {uid} hit its time budget")
        walks.append(w)
    return {
        "ranked": rank(file_refs, walks, seed, variant),
        "depth1": sorted(p for p, d in file_refs if d == 1 and p != seed),
        "seed_symbols": len(uids),
        "seed_symbols_truncated": cut,
        # A walk whose UID the index's lookup did not match names no target and walks
        # nothing; it lowers the prediction without an error, so it is counted.
        "seed_walks_unmatched": sum(1 for w in walks if not w.get("targets")),
        # `changes` cut short: a seed file it could not parse, or its symbol cap.
        "changes_partial": bool(changes.get("partial")),
        "changes_truncated": bool(changes.get("truncated")),
    }


def impact_row(predict, sha, files, source, variant):
    """Grade one commit. `predict(sha, seed, variant)` returns predict_impact's dict."""
    seed = files[0]
    actual = set(files) - {seed}
    row = {"commit": sha, "seed": seed, "language": source(seed), "actual": sorted(actual)}
    if not actual:  # selection never passes these; kept for the protocol's sake
        return {**row, "status": "skipped", "error": "single-file commit: nothing co-changed"}
    try:
        got = predict(sha, seed, variant)
    except (CoreError, subprocess.TimeoutExpired, OSError) as e:
        return {**row, "status": "error", "error": f"{type(e).__name__}: {e}"[:300]}
    ranked = got["ranked"]
    circular_truth = actual | set(got["depth1"])
    return {
        **row,
        "status": "ok",
        "predicted": len(ranked),
        "top": ranked[:20],
        "hits@20": sorted(p for p in ranked[:20] if p in actual),
        **scores(ranked, actual),
        "circular": scores(ranked, circular_truth),
        "seed_symbols": got["seed_symbols"],
        "seed_symbols_truncated": got["seed_symbols_truncated"],
        "seed_walks_unmatched": got.get("seed_walks_unmatched", 0),
        "changes_partial": got.get("changes_partial", False),
        "changes_truncated": got.get("changes_truncated", False),
    }


def degraded(rows):
    """How often an ok row's prediction was quietly thinner than the protocol asks."""
    ok = [r for r in rows if r["status"] == "ok"]
    return {
        "seed_symbols_truncated": sum(1 for r in ok if r.get("seed_symbols_truncated")),
        "seed_walks": sum(r.get("seed_symbols", 0) for r in ok),
        "seed_walks_unmatched": sum(r.get("seed_walks_unmatched", 0) for r in ok),
        "rows_with_unmatched_walks": sum(1 for r in ok if r.get("seed_walks_unmatched")),
        "changes_partial": sum(1 for r in ok if r.get("changes_partial")),
        "changes_truncated": sum(1 for r in ok if r.get("changes_truncated")),
    }


def weighted_unavailable(call, root, seed):
    """None when the core ranks by score, else why the weighted variant cannot run."""
    try:
        call("impact", root, seed, flags=["--max-depth=1", "--limit=1", "--order=score"])
    except (CoreError, subprocess.TimeoutExpired, OSError) as e:
        # the core's own text for a flag it does not know (impact.rs apply_flags); any
        # other failure, a rejected --order value included, is a probe failure
        if "unknown impact flag --order" in str(e):
            return "the core has no impact order=score (C-WEIGHTED has not landed)"
        return f"probe failed: {e}"
    return None


def run_impact(call, root, selected, source, variants, jobs):
    out = {"variants": {}}
    for variant in variants:
        if variant == "weighted":
            why = weighted_unavailable(call, root, selected[0][1][0]) if selected else "no rows"
            if why:
                out["variants"][variant] = {"unavailable": why}
                continue

        def predict(sha, seed, v):
            return predict_impact(call, root, sha, seed, v)

        with concurrent.futures.ThreadPoolExecutor(max_workers=max(1, jobs)) as pool:
            rows = list(pool.map(lambda c: impact_row(predict, c[0], c[1], source, variant), selected))
        out["variants"][variant] = {
            "rows": row_counts(rows),
            "aggregates": aggregate(rows, IMPACT_METRICS),
            "circular_upper_bound": aggregate(rows, IMPACT_METRICS, key=lambda r: r["circular"]),
            **degraded(rows),
            "details": rows,
        }
    return out


# --------------------------------------------------------------------------------------
# companions mode
# --------------------------------------------------------------------------------------

def predict_companions(rest, single, pairs, k=COMPANIONS_K):
    """Top-k candidates for the files co-changing with `rest`, from earlier counts.

    single[r] = commits touching r; pairs[r][c] = commits touching both. A candidate's
    score is its best rule's confidence n(r, c) / n(r), ties broken by summed support,
    then path.
    """
    conf, support = {}, {}
    for r in rest:
        n = single.get(r, 0)
        for c, both in (pairs.get(r) or {}).items():
            if c in rest:
                continue
            conf[c] = max(conf.get(c, 0.0), both / n)
            support[c] = support.get(c, 0) + both
    return sorted(conf, key=lambda c: (-conf[c], -support[c], c))[:k]


def run_companions(history, selected, source, k=COMPANIONS_K):
    """Hold out each selected commit's seed and predict it from the rest, using only
    commits older than it (history is read oldest first and counted after grading)."""
    wanted = dict(selected)
    single, pairs = {}, {}
    rows = []
    for sha, parents, files in reversed(history):
        src = sorted({f for f in files if source(f)})
        if sha in wanted:
            files_sel = wanted[sha]
            held, rest = files_sel[0], set(files_sel[1:])
            top = predict_companions(rest, single, pairs, k)
            hit = held in top
            rows.append({
                "commit": sha, "held_out": held, "language": source(held), "status": "ok",
                "top": top, "hit": hit,
                "recall@5": 1.0 if hit else 0.0,
                "precision@5": round((1 if hit else 0) / max(len(top), 1), 4),
            })
        if not parents or not src or len(src) > MAX_FILES:
            continue
        for f in src:
            single[f] = single.get(f, 0) + 1
        if len(src) >= MIN_FILES:
            for a in src:
                row = pairs.setdefault(a, {})
                for b in src:
                    if a != b:
                        row[b] = row.get(b, 0) + 1
    order = {sha: i for i, (sha, _) in enumerate(selected)}
    rows.sort(key=lambda r: order[r["commit"]])
    return {
        "rows": row_counts(rows),
        "empty_predictions": sum(1 for r in rows if not r["top"]),
        "aggregates": aggregate(rows, COMPANION_METRICS),
        "details": rows,
    }


def core_companions_caller(core):
    """A function asking the core for the companions of `rest` at `sha`'s parent.

    The fixtures are fetched at a pinned depth (shallow clones) far past the commits
    graded, so the read opts in with --allow-shallow, which no API path sets.
    """

    def call(root, sha, rest):
        cmd = [core, "changetrack", "companions", f"--head={sha}^", "--allow-shallow", "--", root, *rest]
        p = subprocess.run(cmd, capture_output=True, text=True, timeout=CORE_COMPANIONS_TIMEOUT_S)
        if p.returncode != 0:
            raise CoreError(f"companions exited {p.returncode}: {p.stderr.strip()[:200]}")
        try:
            return json.loads(p.stdout)
        except ValueError as e:
            raise CoreError(f"companions: not JSON ({e})") from e

    return call


def core_companion_row(call, root, sha, files, source, k=COMPANIONS_K):
    """Grade the core's top k for one commit, its first source file held out."""
    held, rest = files[0], files[1:]
    row = {"commit": sha, "held_out": held, "language": source(held)}
    try:
        ans = call(root, sha, rest)
    except (CoreError, subprocess.TimeoutExpired, OSError) as e:
        return {**row, "status": "error", "error": f"{type(e).__name__}: {e}"[:300]}
    if ans.get("status") != "ok":
        # no usable history at that commit: an error row, never a zero score
        return {**row, "status": "error",
                "error": f"companions {ans.get('status')}: {ans.get('reason')}"[:300]}
    top = [c["path"] for c in ans.get("companions") or []][:k]
    hit = held in top
    return {**row, "status": "ok", "top": top, "hit": hit,
            "recall@5": 1.0 if hit else 0.0,
            "precision@5": round((1 if hit else 0) / max(len(top), 1), 4),
            "candidates": ans.get("candidates", 0), "commits_read": ans.get("commits_read", 0)}


def run_core_companions(call, root, selected, source, jobs, k=COMPANIONS_K):
    """The `core` companions variant over the selected commits."""
    if not selected:
        return {"unavailable": "no rows"}
    try:
        call(root, selected[0][0], selected[0][1][1:])
    except (CoreError, subprocess.TimeoutExpired, OSError) as e:
        # the subcommand answers JSON (exit 0) for any history; a failure is the core
        return {"unavailable": f"the core has no usable changetrack companions: {e}"[:300]}
    with concurrent.futures.ThreadPoolExecutor(max_workers=max(1, jobs)) as pool:
        rows = list(pool.map(lambda c: core_companion_row(call, root, c[0], c[1], source, k), selected))
    ok = [r for r in rows if r["status"] == "ok"]
    return {
        "rows": row_counts(rows),
        "empty_predictions": sum(1 for r in ok if not r["top"]),
        "aggregates": aggregate(rows, COMPANION_METRICS),
        "mean_candidates": round(sum(r["candidates"] for r in ok) / max(len(ok), 1), 2),
        "details": rows,
    }


# --------------------------------------------------------------------------------------
# Targets
# --------------------------------------------------------------------------------------

def read_text(path):
    if not os.path.exists(path):
        return ""
    with open(path) as f:
        return f.read()


def load_json(path):
    with open(path) as f:
        return json.load(f)


def target_specs(baseline, fixtures, names=None):
    """Each target's pinned snapshot and where to fetch it from."""
    specs = {}
    for name, t in baseline["targets"].items():
        if "fixture" in t:
            fx = fixtures["fixtures"][t["fixture"]]
            spec = {"commit": fx["commit"], "tree": fx["tree"], "url": fx.get("url"),
                    "mirrors": fx.get("mirrors", []), "exclude": fx.get("exclude", []),
                    "history_depth": fx.get("history_depth"), "licence": fx.get("license")}
        else:
            spec = {"commit": t["commit"], "tree": t["tree"], "url": t.get("url"),
                    "mirrors": t.get("mirrors", []), "exclude": t.get("exclude", []),
                    "history_depth": t.get("history_depth"), "licence": t.get("license")}
        specs[name] = spec
    if names:
        unknown = [n for n in names if n not in specs]
        if unknown:
            raise HarnessError(f"unknown target(s) {unknown}; known: {sorted(specs)}")
        specs = {n: specs[n] for n in names}
    return specs


def sources_for(spec):
    """Local repositories first (no network), the upstream URL last."""
    out = []
    for rel in spec["mirrors"]:
        cands = [rel] if os.path.isabs(rel) else [os.path.join(REPO_ROOT, rel)]
        p = git(["rev-parse", "--path-format=absolute", "--git-common-dir"], REPO_ROOT, check=False)
        if p.returncode == 0 and p.stdout.strip() and not os.path.isabs(rel):
            cands.append(os.path.join(os.path.dirname(p.stdout.strip()), rel))
        for c in cands:
            c = os.path.normpath(c)
            if os.path.isdir(c) and c not in out:
                out.append(c)
    if spec.get("url"):
        out.append(spec["url"])
    return out


HARNESS_IGNORE = ".xmustardignore"


def worktree_changes(root):
    """`git status` entries of a checkout (tracked edits and untracked files), leaving
    out the untracked root `.xmustardignore` the harness writes itself (`prepare`
    rewrites or removes it on every run)."""
    p = git(["status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=none"], root, check=False)
    if p.returncode != 0:
        return [f"git status failed: {p.stderr.strip()[:160]}"]
    return [e for e in p.stdout.split("\0") if e and e != f"?? {HARNESS_IGNORE}"]


def tracked(root, path):
    return git(["ls-files", "--error-unmatch", "--", path], root, check=False).returncode == 0


def prepare(name, spec, cache):
    """A checkout of the pinned snapshot with its history, HEAD and tree verified."""
    dest = os.path.join(cache, f"{name}-{spec['commit'][:12]}")
    depth = spec.get("history_depth")
    marker = os.path.join(dest, ".git", "cochange-depth")
    want = "full" if depth is None else str(depth)
    fresh = True
    if os.path.isdir(os.path.join(dest, ".git")):
        head = git(["rev-parse", "HEAD"], dest, check=False).stdout.strip()
        have = read_text(marker).strip()
        # the index reads the working tree, so a cached checkout with local edits or
        # stray files would be measured instead of the pinned tree: refetch it
        fresh = not (head == spec["commit"] and have == want and not worktree_changes(dest))
    used = "cache"
    if fresh:
        shutil.rmtree(dest, ignore_errors=True)
        os.makedirs(dest)
        git(["init", "-q"], dest)
        tried = []
        used = None
        for src in sources_for(spec):
            args = ["fetch", "-q", "--no-tags"] + ([f"--depth={depth}"] if depth else []) + [src, spec["commit"]]
            p = git(args, dest, check=False, timeout=1800)
            if p.returncode == 0:
                used = src
                break
            tried.append(f"{src}: {p.stderr.strip()[:160]}")
        if used is None:
            raise HarnessError(f"{name}: commit {spec['commit']} not available: {tried}")
        git(["checkout", "-q", "--detach", spec["commit"]], dest)
        with open(marker, "w") as f:
            f.write(want)
    head = git(["rev-parse", "HEAD"], dest).stdout.strip()
    tree = git(["rev-parse", "HEAD^{tree}"], dest).stdout.strip()
    if head != spec["commit"] or tree != spec["tree"]:
        raise HarnessError(f"{name}: checked out {head} tree {tree}; pinned {spec['commit']} tree {spec['tree']}")
    # A separately licensed tree stays out of the index (an untracked root
    # .xmustardignore, hidden from Git status) and out of both truths. The file is
    # written from the fixture's current exclude list on every run, and removed when the
    # list is empty, so a cached checkout never keeps an exclusion the config dropped.
    ignore = os.path.join(dest, HARNESS_IGNORE)
    if tracked(dest, HARNESS_IGNORE):
        if spec["exclude"]:
            raise HarnessError(f"{name}: the snapshot tracks its own {HARNESS_IGNORE}; "
                               "the harness cannot add its excludes to it")
    elif not spec["exclude"] and os.path.lexists(ignore):
        os.remove(ignore)
    if spec["exclude"]:
        with open(ignore, "w") as f:
            f.write("".join(f"/{e}\n" for e in spec["exclude"]))
        info = os.path.join(dest, ".git", "info", "exclude")
        os.makedirs(os.path.dirname(info), exist_ok=True)
        if "/.xmustardignore\n" not in read_text(info):
            with open(info, "a") as f:
                f.write("/.xmustardignore\n")
    shallow = git(["rev-parse", "--is-shallow-repository"], dest).stdout.strip() == "true"
    return {"root": dest, "commit": head, "tree": tree, "fetched_from": used, "shallow": shallow,
            "history_depth": depth}


def index_snapshot(core, root):
    """Build P's index once; its files table names P's source files and languages."""
    t0 = time.monotonic()
    p = subprocess.run([core, "index", "build", root], capture_output=True, text=True)
    if p.returncode != 0:
        raise HarnessError(f"index build failed: {p.stderr.strip()[:300]}")
    build_s = round(time.monotonic() - t0, 2)
    stats = json.loads(subprocess.run([core, "index", "stats", root], capture_output=True,
                                      text=True, check=True).stdout)
    path = stats.get("index_path")
    if not path or not os.path.exists(path):
        raise HarnessError(f"index stats names no index.db: {stats.get('index_path')!r}")
    db = sqlite3.connect(f"file:{path}?mode=ro", uri=True)
    try:
        files = dict(db.execute("SELECT path, lang FROM files"))
    finally:
        db.close()
    return files, {"files": len(files), "build_seconds": build_s, "index_path": path}


def measure_target(core, name, spec, cache, modes, variants, n, jobs, log):
    t0 = time.monotonic()
    snap = prepare(name, spec, cache)
    root = snap["root"]
    log(f"[{name}] snapshot {snap['commit'][:12]} from {snap['fetched_from']}")
    index_files, index_info = index_snapshot(core, root)
    log(f"[{name}] indexed {index_info['files']} files in {index_info['build_seconds']}s")
    present = set(git(["ls-tree", "-r", "-z", "--name-only", "HEAD"], root).stdout.split("\0")) - {""}
    source = make_classifier(index_files, present, tuple(spec["exclude"]))
    history = read_history(root, snap["commit"])
    selected, skipped, scanned = select_commits(history, snap["commit"], source, present, n)
    log(f"[{name}] {len(selected)} commits selected of {scanned} scanned; skipped {skipped}")
    out = {
        "snapshot": snap,
        "licence": spec.get("licence"),
        "index": index_info,
        "selection": {"n": n, "selected": len(selected), "scanned": scanned,
                      "history_commits": len(history), "reached_n": len(selected) >= n,
                      "skipped": skipped, "fingerprint": selection_fingerprint(selected)},
    }
    if "impact" in modes:
        t1 = time.monotonic()
        out["impact"] = run_impact(core_caller(core), root, selected, source, variants, jobs)
        out["impact"]["seconds"] = round(time.monotonic() - t1, 1)
        for v, body in out["impact"]["variants"].items():
            if "unavailable" in body:
                log(f"[{name}] impact {v}: unavailable: {body['unavailable']}")
                continue
            log(f"[{name}] impact {v} all: {body['aggregates']['all']} rows {body['rows']}; "
                f"{body['seed_walks_unmatched']} of {body['seed_walks']} seed walks matched no "
                f"symbol; changes partial {body['changes_partial']}, truncated {body['changes_truncated']}")
    if "companions" in modes:
        out["companions"] = run_companions(history, selected, source)
        log(f"[{name}] companions holdout all: {out['companions']['aggregates']['all']}")
        t1 = time.monotonic()
        core_out = run_core_companions(core_companions_caller(core), root, selected, source, jobs)
        core_out["seconds"] = round(time.monotonic() - t1, 1)
        out["companions"]["core"] = core_out
        if "unavailable" in core_out:
            log(f"[{name}] companions core: unavailable: {core_out['unavailable']}")
        else:
            log(f"[{name}] companions core all: {core_out['aggregates']['all']} rows {core_out['rows']}")
    out["seconds"] = round(time.monotonic() - t0, 1)
    return out


# --------------------------------------------------------------------------------------
# The ratchet
# --------------------------------------------------------------------------------------

def gated_metrics(target_report):
    """{(mode, variant, language): {metric: value, "rows": n}} of the honest numbers.

    The circular upper bound is never here: it is reported, never gated.
    """
    out = {}
    for variant, v in ((target_report.get("impact") or {}).get("variants") or {}).items():
        for lang, agg in (v.get("aggregates") or {}).items():
            out[("impact", variant, lang)] = agg
    comp = target_report.get("companions")
    if comp:
        for lang, agg in comp["aggregates"].items():
            out[("companions", "holdout", lang)] = agg
        for lang, agg in ((comp.get("core") or {}).get("aggregates") or {}).items():
            out[("companions", "core", lang)] = agg
    return out


def row_status(target_report, mode, variant):
    """row_counts of one gated (mode, variant), or {} when it did not run."""
    if mode == "companions":
        comp = target_report.get("companions") or {}
        if variant == "core":
            return (comp.get("core") or {}).get("rows") or {}
        return comp.get("rows") or {}
    v = ((target_report.get("impact") or {}).get("variants") or {}).get(variant) or {}
    return v.get("rows") or {}


def unavailable_reason(target_report, mode, variant):
    if mode == "impact":
        v = ((target_report.get("impact") or {}).get("variants") or {}).get(variant) or {}
        if v.get("unavailable"):
            return v["unavailable"]
    if mode == "companions" and variant == "core":
        v = (target_report.get("companions") or {}).get("core") or {}
        if v.get("unavailable"):
            return v["unavailable"]
    return "it produced no aggregates"


def asked_for(report):
    """`asked(mode, variant)`: whether this run was asked to measure it. A report without
    its protocol block (an older or hand-built one) is taken to have asked for all."""
    proto = report.get("protocol") or {}
    modes, variants = proto.get("modes"), proto.get("variants")

    def asked(mode, variant):
        if modes is not None and mode not in modes:
            return False
        return mode != "impact" or variants is None or variant in variants

    return asked


def incomparable(rec, t):
    """Why a target's run cannot be compared to its recorded floors, or None.

    The floors are means over one set of commits: the same snapshot, N, protocol and
    selected commits (the selection fingerprint) or none of them compare.
    """
    sel = t["selection"]
    want = (rec.get("snapshot"), rec.get("n"), rec.get("protocol"), rec.get("selection"))
    got = (t["snapshot"]["commit"], sel["n"], PROTOCOL, sel.get("fingerprint"))
    if want == got:
        return None
    if want[:3] == got[:3]:
        return (f"the selected commits differ from the baseline's (selection {want[3]} recorded, "
                f"{got[3]} measured): the index now counts other files as source, or the "
                "history read changed; reset the baseline (--reset-baseline)")
    return (f"baseline at {want[0]} n={want[1]} protocol={want[2]}; measured at {got[0]} "
            f"n={got[1]} protocol={got[2]}: reset the baseline (--reset-baseline)")


def ratchet(baseline, report):
    """Gate checks of each measured target against its recorded floors.

    Every gated (mode, variant) must grade at least as many rows as its floors were
    measured over, less `row_tolerance`: error rows stay out of the means, so a run
    where most predictions failed would otherwise be judged on the few that did not.
    A metric fails when it drops more than `tolerance` below its floor. A language
    with fewer than `min_rows` rows now or at baseline is reported, not gated (too few
    commits to separate a regression from noise); `all` is always gated. A (mode,
    variant) with floors that this run asked for but could not measure (`weighted`
    reported unavailable) fails. A target measured at another snapshot, N, protocol or
    selection than its baseline is not comparable, and fails until the baseline is
    reset.
    """
    tol = baseline.get("tolerance", 0.01)
    min_rows = baseline.get("min_rows", 20)
    row_tol = baseline.get("row_tolerance", 0)
    asked = asked_for(report)
    checks = []
    for name, t in report["targets"].items():
        rec = (baseline.get("floors") or {}).get(name)
        if "error" in t:
            checks.append({"target": name, "check": "measured", "ok": False, "detail": t["error"]})
            continue
        if not rec:
            checks.append({"target": name, "check": "baseline recorded", "ok": True,
                           "detail": "no floors yet: reported, not gated"})
            continue
        why = incomparable(rec, t)
        if why:
            checks.append({"target": name, "check": "comparable to its baseline", "ok": False,
                           "detail": why})
            continue
        now = gated_metrics(t)
        ran = {(mode, variant) for mode, variant, _ in now}
        for key, floors in sorted(rec_metrics(rec).items()):
            mode, variant, lang = key
            label = f"{mode}/{variant}/{lang}"
            if not asked(mode, variant):
                continue
            if (mode, variant) not in ran:
                if lang == "all":
                    checks.append({"target": name, "check": f"{mode}/{variant} measured", "ok": False,
                                   "detail": f"floors are recorded but this run could not measure it: "
                                             f"{unavailable_reason(t, mode, variant)}"})
                continue
            got = now.get(key) or {}
            if lang == "all":
                counts = row_status(t, mode, variant)
                want = floors.get("rows", 0)
                checks.append({"target": name, "check": f"{label} rows",
                               "ok": got.get("rows", 0) >= want - row_tol,
                               "detail": f"{got.get('rows', 0)} ok rows vs {want} at baseline "
                                         f"(allowance {row_tol}); {counts.get('error', 0)} error rows"})
            if not got.get("rows"):
                continue
            if lang != "all" and min(got.get("rows", 0), floors.get("rows", 0)) < min_rows:
                continue
            for m, floor in floors.items():
                if m == "rows":
                    continue
                ok = got[m] >= floor - tol
                checks.append({"target": name, "check": f"{label} {m}", "ok": ok,
                               "detail": f"{got[m]} vs floor {floor} (tolerance {tol})"})
    return checks


def rec_metrics(rec):
    out = {}
    for mode, variants in (rec.get("metrics") or {}).items():
        for variant, langs in variants.items():
            for lang, vals in langs.items():
                out[(mode, variant, lang)] = vals
    return out


def floored(rec):
    """The (mode, variant) pairs a target has floors for."""
    return {(mode, variant) for mode, variant, _ in rec_metrics(rec or {})}


def reset_refusal(rec, t, asked):
    """Why `--reset-baseline` must not replace this target's floors, or None.

    A reset replaces the whole record, so it must re-measure every (mode, variant) the
    target has floors for (a narrower --modes or --variants, or a variant that has
    become unavailable, would silently drop those floors and stop gating them), and it
    must grade every selected commit (a floor's `rows` from a run with error rows would
    lower the row gate for good).
    """
    now = gated_metrics(t)
    ran = {(mode, variant) for mode, variant, _ in now}
    lost = sorted(f"{m}/{v}" for m, v in floored(rec) if (m, v) not in ran or not asked(m, v))
    if lost:
        return (f"the run did not measure {', '.join(lost)}, which have floors; rerun with "
                "every mode and variant, or edit the baseline by hand to drop them")
    errs = sorted(f"{m}/{v} ({row_status(t, m, v).get('error', 0)})" for m, v in ran
                  if row_status(t, m, v).get("error", 0))
    if errs:
        return f"the run had error rows in {', '.join(errs)}; a reset records only clean runs"
    return None


def raise_floors(baseline, report, reset=False, notes=None, refused=None):
    """The baseline with every measured floor raised to the new value where higher.

    Floors only move up (a ratchet), and only from a (mode, variant) that graded at
    least as many rows as its floors were measured over: means of the rows that
    survived a wave of errors are not a floor. `reset` replaces a target's floors with
    the measured values: for a moved snapshot, a new N, a new protocol or a new
    selection, and only then, and only from a run that re-measured every floored (mode,
    variant) without error rows (`reset_refusal`). Anything left alone is said in
    `notes`, when given; targets whose reset was refused are also listed in `refused`.
    """
    notes = [] if notes is None else notes
    refused = [] if refused is None else refused
    asked = asked_for(report)
    new = json.loads(json.dumps(baseline))
    floors = new.setdefault("floors", {})
    for name, t in report["targets"].items():
        if "error" in t:
            notes.append(f"{name}: not measured, floors left alone")
            continue
        rec = floors.get(name)
        why = reset_refusal(rec, t, asked) if reset else None
        if why:
            refused.append(name)
            notes.append(f"{name}: reset refused, floors left alone: {why}")
            continue
        if reset or not rec:
            rec = {"snapshot": t["snapshot"]["commit"], "n": t["selection"]["n"],
                   "protocol": PROTOCOL, "selection": t["selection"].get("fingerprint"),
                   "metrics": {}}
            floors[name] = rec
        elif incomparable(rec, t):
            notes.append(f"{name}: not comparable to its floors, left alone (--reset-baseline)")
            continue  # never silently re-baseline an incomparable target
        now = gated_metrics(t)
        short = set()
        for (mode, variant, lang), agg in now.items():
            had = rec["metrics"].get(mode, {}).get(variant, {}).get("all", {}).get("rows", 0)
            if lang == "all" and agg.get("rows", 0) < had:
                short.add((mode, variant))
                notes.append(f"{name}: {mode}/{variant} graded {agg.get('rows', 0)} rows, fewer "
                             f"than the {had} its floors were measured over; left alone")
        for (mode, variant, lang), agg in now.items():
            if (mode, variant) in short or not agg.get("rows"):
                continue
            slot = rec["metrics"].setdefault(mode, {}).setdefault(variant, {}).setdefault(lang, {})
            for m, v in agg.items():
                slot[m] = max(slot.get(m, v), v)
    return new


# --------------------------------------------------------------------------------------
# Main
# --------------------------------------------------------------------------------------

def strip_details(report):
    """The report without per-row details, for the console."""
    out = json.loads(json.dumps(report))
    for t in out["targets"].values():
        for v in ((t.get("impact") or {}).get("variants") or {}).values():
            v.pop("details", None)
        if t.get("companions"):
            t["companions"].pop("details", None)
            (t["companions"].get("core") or {}).pop("details", None)
    return out


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("--targets", help="comma-separated targets (default: all in the baseline file)")
    ap.add_argument("--modes", default="impact,companions")
    ap.add_argument("--variants", default="first_visit,weighted")
    ap.add_argument("--n", type=int, default=N_COMMITS)
    ap.add_argument("--jobs", type=int, default=min(4, os.cpu_count() or 1))
    ap.add_argument("--core-bin")
    ap.add_argument("--cache", help="fetched snapshots (default: $XMUSTARD_FIXTURE_CACHE/xmustard-cochange, "
                                    "else xmustard-cochange in the temp dir)")
    ap.add_argument("--baseline", default=BASELINE_PATH)
    ap.add_argument("--report")
    ap.add_argument("--no-gate", action="store_true", help="report only")
    ap.add_argument("--update-baseline", action="store_true", help="raise floors to the measured values where higher")
    ap.add_argument("--reset-baseline", action="store_true", help="replace the measured targets' floors")
    args = ap.parse_args(argv)

    def log(msg):
        print(msg, file=sys.stderr, flush=True)

    baseline = load_json(args.baseline)
    fixtures = load_json(FIXTURES_PATH)
    specs = target_specs(baseline, fixtures, args.targets.split(",") if args.targets else None)
    modes = [m for m in args.modes.split(",") if m]
    variants = [v for v in args.variants.split(",") if v]
    bad = [m for m in modes if m not in ("impact", "companions")] + \
          [v for v in variants if v not in ("first_visit", "weighted")]
    if bad:
        ap.error(f"unknown mode or variant: {bad}")
    if args.reset_baseline:
        narrow = sorted({f"{name}: {m}/{v}" for name in specs
                         for m, v in floored((baseline.get("floors") or {}).get(name))
                         if m not in modes or (m == "impact" and v not in variants)})
        if narrow:
            ap.error(f"--reset-baseline would drop floors this run does not measure: {narrow}")
    cache = os.path.abspath(args.cache or os.path.join(
        os.environ.get("XMUSTARD_FIXTURE_CACHE") or tempfile.gettempdir(), "xmustard-cochange"))
    os.makedirs(cache, exist_ok=True)
    core = core_bin(args.core_bin)
    report = {
        "suite": "cochange",
        "protocol": {"version": PROTOCOL, "n": args.n, "files": [MIN_FILES, MAX_FILES],
                     "impact_depth": IMPACT_DEPTH, "impact_limit": IMPACT_LIMIT,
                     "include_tests": True, "max_seed_symbols": MAX_SEED_SYMBOLS,
                     "companions_k": COMPANIONS_K, "modes": modes, "variants": variants},
        "core": core,
        "targets": {},
    }
    for name, spec in specs.items():
        try:
            report["targets"][name] = measure_target(core, name, spec, cache, modes, variants,
                                                     args.n, args.jobs, log)
        except (HarnessError, subprocess.SubprocessError, OSError, ValueError) as e:
            log(f"[{name}] FAILED: {e}")
            report["targets"][name] = {"error": str(e)[:500]}
    checks = ratchet(baseline, report)
    report["gate"] = {"baseline": os.path.relpath(args.baseline, REPO_ROOT), "checks": checks,
                      "failed": sum(1 for c in checks if not c["ok"]), "enforced": not args.no_gate}
    for c in checks:
        log(f"[{'PASS' if c['ok'] else 'FAIL'}] {c['target']}: {c['check']} — {c['detail']}")
    if args.update_baseline or args.reset_baseline:
        notes, refused = [], []
        new = raise_floors(baseline, report, reset=args.reset_baseline, notes=notes, refused=refused)
        for note in notes:
            log(f"baseline: {note}")
        with open(args.baseline, "w") as f:
            json.dump(new, f, indent=1)
            f.write("\n")
        log(f"baseline written: {args.baseline}")
    if args.report:
        os.makedirs(os.path.dirname(os.path.abspath(args.report)), exist_ok=True)
        with open(args.report, "w") as f:
            json.dump(report, f, indent=1)
    print(json.dumps(strip_details(report)["targets"] | {"gate_failed": report["gate"]["failed"]}, indent=1))
    if any("error" in t for t in report["targets"].values()):
        return 1
    if args.reset_baseline and refused:
        return 1
    return 1 if report["gate"]["failed"] and not args.no_gate else 0


if __name__ == "__main__":
    sys.exit(main())
