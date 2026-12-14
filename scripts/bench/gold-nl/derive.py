#!/usr/bin/env python3
"""Commit-derived localization cases for the retrieval NL bench (EVAL-NL).

Walks the non-merge commits reachable from a pinned commit of this repository (every
parent line, not --first-parent, which would yield mostly merges) and turns each commit
that touches 1-4 non-test source files under rust-core/src or api-go into one search
case:

- query: the commit subject with one leading ``tag:`` stripped (and a trailing
  parenthetical of workstream references such as ``(WS-N7, N8)``), kept when at least
  four words remain. Meta subjects (review rounds, minors, merges, fixups, reverts and
  formatting) are dropped and counted.
- gold: for every old-side changed line of a touched file, the innermost declaration
  whose parent-side span contains it (a struct for a changed field), and for every
  insertion-only hunk, the innermost declaration the lines were inserted into (both of
  the lines around the insertion point lie in its span: code added to an existing body
  names that body; code added between declarations names none). Each is resolved by
  name path at the pinned commit: the same name path in the same file, else the only
  declaration with that name path in a file of the same language. A symbol that no longer resolves has vanished; it is
  dropped and counted, and a case whose every symbol vanished is dropped. Gold spans
  are the pinned commit's, so they may have moved since the commit was made.
- tag: ``ident`` when the query names code (an identifier-shaped token, or a
  capitalised gold symbol name), else ``nl``.

At most 300 cases are kept, newest first in ``git rev-list`` order. The output is
deterministic for one pin and one core: ``--check`` regenerates it and compares bytes
with the checked-in ``cases.json``.

Declarations come from the core's own index (``xmustard-core index build`` over a
scratch repository holding the files), so gold spans and name paths are the ones the
search under test reports. The symbol provider is a parameter so the walking, mapping
and filtering logic is unit-tested without a core (scripts/bench/test_retrieval_nl.py).

Internal measurement only: no model or provider calls, no network.
"""

import argparse
import json
import os
import re
import shutil
import sqlite3
import subprocess
import sys
import tempfile
from collections import Counter

HERE = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.abspath(os.path.join(HERE, "..", "..", ".."))
CASES = os.path.join(HERE, "cases.json")
sys.path.insert(0, os.path.dirname(HERE))

import editloc_gold  # noqa: E402  (the benches' shared release-core lookup)

MAX_CASES = 300
MIN_WORDS = 4
MAX_SOURCE_FILES = 4
# (prefix, extension) of the source trees cases are drawn from
SOURCE_ROOTS = (("rust-core/src/", ".rs"), ("api-go/", ".go"))
# a query longer than this many words is in the `long` subset: the core searches at
# most fts::MAX_TERMS (12) terms, so the tail of a longer query is not searched
LONG_WORDS = 12

GIT_CONFIG = ["-c", "core.quotepath=false", "-c", "color.ui=false", "-c", "diff.noprefix=false",
              "-c", "diff.mnemonicPrefix=false", "-c", "diff.srcPrefix=a/", "-c", "diff.dstPrefix=b/",
              "-c", "log.showSignature=false"]
# the diff that maps a commit to lines: every option a user's config could change is
# given, so the hunks (and so cases.json) are the same on every machine
DIFF_ARGS = ["diff", "-U0", "--no-renames", "--no-ext-diff", "--no-color", "--no-textconv",
             "--src-prefix=a/", "--dst-prefix=b/", "--diff-algorithm=myers", "--indent-heuristic"]

META_PATTERNS = (
    re.compile(r"\breview round\b", re.I),
    re.compile(r"\bround[- ]?\d+\b", re.I),
    re.compile(r"\bminors?\b", re.I),
    re.compile(r"^merge\b", re.I),
    re.compile(r"^(fixup|squash|amend)!", re.I),
    re.compile(r"^revert\b", re.I),
    re.compile(r"\b(cargo fmt|gofmt|rustfmt)\b", re.I),
    re.compile(r"\breview (fixes|findings|feedback)\b", re.I),
    re.compile(r"\baddress(es|ed)? (the )?review\b", re.I),
)
# `ws52:`, `rust-core:`, and a conventional `fix(search):` or `feat!:`
TAG_RE = re.compile(r"^\s*[A-Za-z0-9][\w.+/-]*(?:\([^()]*\))?!?:\s+")
# byte units read as words, not as PascalCase names
UNITS_RE = re.compile(r"\b\d*[KMGTP]i?B\b")
# declarations that are members of another (struct fields, enum variants): a line inside
# one maps to its container, which is what a search names
MEMBER_KINDS = frozenset({"Property", "EnumMember", "Field"})
# a trailing "(WS-N7, N8, N9)" or "(OQ-N10 default)": workstream references, not prose
REFS_RE = re.compile(r"\s*\((?:WS|OQ|PAR|N|R|D|W)[-\w]*\d[^()]*\)\s*$")
IDENT_RE = re.compile(
    r"`[^`]+`"                                   # backticked code
    r"|\b\w+::\w+"                               # a Rust path
    r"|\b[A-Za-z0-9]+_[A-Za-z0-9_]+\b"           # snake_case or SCREAMING_CASE
    r"|\b[a-z]+[A-Z]\w*"                         # camelCase
    r"|\b[A-Z][a-z0-9]+[A-Z]\w*"                 # PascalCase with an inner capital
    r"|\b\w+\(\)"                                # a call
    r"|\b[\w-]+\.(?:rs|go|py|ts|json|toml|md)\b"  # a file name
    r"|\b[a-z]\w*\.[A-Z]\w*"                     # pkg.Func
)
WORD_RE = re.compile(r"[A-Za-z0-9_][\w-]*")


def git(repo, *args, text=True):
    return subprocess.run(["git", "-C", repo, *GIT_CONFIG, *args], check=True,
                          capture_output=True, text=text).stdout


def isolated_git_env():
    """The environment for git in a scratch repository: no global or system config, so a
    user's hooks, templates, excludes or signing settings never touch a fixture commit."""
    env = dict(os.environ)
    env.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")
    return env


def core_env(lanes=None):
    """The core's environment for a bench: no operator XMUSTARD_* setting (index scope,
    storage, timeouts), so the index build, its stats and the resident worker all read
    one index the same way; the allocator settings the Go supervisor gives the resident
    worker; and the ablation switch when `lanes` is set."""
    env = {k: v for k, v in os.environ.items() if not k.startswith("XMUSTARD_")}
    env.update(MALLOC_ARENA_MAX="1", MALLOC_MMAP_THRESHOLD_="131072")
    if lanes:
        env["XMUSTARD_SEARCH_LANES"] = lanes
    return env


# ---------------------------------------------------------------------------
# subjects
# ---------------------------------------------------------------------------

def is_meta(subject):
    """Whether a subject describes process rather than a change (dropped, counted)."""
    return any(p.search(subject) for p in META_PATTERNS)


def query_of(subject):
    """The query a subject gives: one leading `tag:` and a trailing reference list
    stripped, whitespace collapsed."""
    q = TAG_RE.sub("", subject, count=1)
    q = REFS_RE.sub("", q)
    return " ".join(q.split())


def words(query):
    return query.split()


def tag_of(query, gold_names):
    """`ident` when the query names code, else `nl`.

    Code is an identifier-shaped token, or a gold symbol name written as it is declared
    when that name is not an ordinary lowercase word (a `run` or `build` in prose is a
    word, a `Lexer` is a name).
    """
    if IDENT_RE.search(UNITS_RE.sub("", query)):
        return "ident"
    named = {n for n in gold_names if n and not n.islower()}
    if any(w in named for w in WORD_RE.findall(query)):
        return "ident"
    return "nl"


# ---------------------------------------------------------------------------
# paths and hunks
# ---------------------------------------------------------------------------

def is_test_path(path):
    parts = path.split("/")
    base = parts[-1]
    return (base.endswith("_test.go") or base.endswith("_test.rs") or base.endswith("_tests.rs")
            or base in ("tests.rs", "test.rs") or base.startswith("test_")
            or any(p in ("tests", "testdata", "fixtures", "testutil") for p in parts[:-1]))


def is_source_path(path):
    return (any(path.startswith(prefix) and path.endswith(ext) for prefix, ext in SOURCE_ROOTS)
            and not is_test_path(path))


def parse_hunks(diff_text):
    """{path: [(start, count), ...]} old-side hunk ranges from `git diff -U0` output
    (1-based). A hunk that removes or changes lines covers lines start..start+count-1;
    an insertion-only hunk has count 0 and inserts after old line `start`."""
    out, path, header = {}, None, False
    for line in diff_text.splitlines():
        if line.startswith("diff --git "):
            path, header = None, True
            continue
        if header and line.startswith("--- "):
            path = None if line[4:] == "/dev/null" else line[4:].removeprefix("a/")
            continue
        m = re.match(r"^@@ -(\d+)(?:,(\d+))? \+\d+(?:,\d+)? @@", line)
        if m:
            header = False
        if m and path is not None:
            start, count = int(m.group(1)), 1 if m.group(2) is None else int(m.group(2))
            out.setdefault(path, []).append((start, count))
    return out


# ---------------------------------------------------------------------------
# symbols
# ---------------------------------------------------------------------------

def is_test_symbol(path, sym):
    segments = sym["namepath"].split("/")
    return (any(s in ("tests", "test") for s in segments)
            or (path.endswith(".rs") and sym["name"].startswith("test_")))


def innermost(symbols, line, after=False):
    """The smallest declaration whose span contains `line`, or None. Members (fields,
    enum variants) are skipped, so a changed field maps to its struct.

    With `after`, `line` is an insertion point (lines inserted after old line `line`):
    a declaration contains it when both `line` and `line + 1` are in its span, so code
    inserted into a body names that body and code inserted before a declaration's first
    line or after its last names none."""
    best = None
    for s in symbols:
        if s.get("kind") in MEMBER_KINDS:
            continue
        if s["start"] <= line <= s["end"] - (1 if after else 0):
            if best is None or (s["end"] - s["start"], -s["start"]) < (best["end"] - best["start"], -best["start"]):
                best = s
    return best


def ordinal(symbols, sym):
    """Position of `sym` among the file's declarations with its name path."""
    same = [s for s in symbols if s["namepath"] == sym["namepath"]]
    return same.index(sym)


def resolve(head, path, namepath, nth):
    """The pinned commit's declaration for a parent-side name path, or None."""
    same = [s for s in head.get(path, []) if s["namepath"] == namepath]
    if same:
        return path, same[nth] if nth < len(same) else same[0]
    ext = os.path.splitext(path)[1]
    elsewhere = [(p, s) for p, syms in head.items() if p != path and p.endswith(ext)
                 for s in syms if s["namepath"] == namepath]
    return elsewhere[0] if len(elsewhere) == 1 else None


class CoreSymbols:
    """Declarations of files as the core's index reads them.

    The files are written into a scratch repository under `<key>/<path>`, indexed once
    with `xmustard-core index build`, and read back from index.db: name, kind, span and
    the in-file container chain (the name path). Extraction is per file, so the key
    prefix changes no declaration.
    """

    def __init__(self, core, scratch):
        self.core, self.scratch = core, scratch

    def __call__(self, files):
        root = tempfile.mkdtemp(prefix="nl-syms-", dir=self.scratch)
        for key, (path, data) in files.items():
            dest = os.path.join(root, key, path)
            os.makedirs(os.path.dirname(dest), exist_ok=True)
            with open(dest, "wb") as f:
                f.write(data)
        symbols = index_symbols(self.core, root)
        out = {}
        for key, (path, _) in files.items():
            out[key] = symbols.get(f"{key}/{path}", [])
        return out


def commit_tree(root):
    for args in (["init", "-q"], ["add", "-A"],
                 ["-c", "user.email=bench@xmustard.invalid", "-c", "user.name=xmustard-bench",
                  "-c", "commit.gpgsign=false", "commit", "-qm", "fixture"]):
        subprocess.run(["git", "-C", root, *args], check=True, capture_output=True, env=isolated_git_env())


def index_symbols(core, root):
    """{path: [symbol, ...]} of a tree, in source order, from the core's index."""
    commit_tree(root)
    subprocess.run([core, "index", "build", root], check=True, capture_output=True, env=core_env())
    stats = json.loads(subprocess.run([core, "index", "stats", root], check=True,
                                      capture_output=True, text=True, env=core_env()).stdout)
    conn = sqlite3.connect(f"file:{stats['index_path']}?mode=ro", uri=True)
    try:
        rows = conn.execute(
            "SELECT s.id, f.path, n.name, s.kind, s.container_id, s.start_line, s.end_line, s.local "
            "FROM symbols s JOIN files f ON f.id = s.file_id JOIN names n ON n.id = s.name_id "
            "ORDER BY f.path, s.start_line, s.ord").fetchall()
    finally:
        conn.close()
    by_id = {r[0]: r for r in rows}

    def namepath(r):
        parts, seen = [], set()
        while r is not None and r[0] not in seen:
            seen.add(r[0])
            parts.append(r[2])
            r = by_id.get(r[4])
        return "/".join(reversed(parts))

    out = {}
    for r in rows:
        if r[7]:
            continue
        out.setdefault(r[1], []).append({"name": r[2], "kind": r[3], "namepath": namepath(r),
                                         "start": r[5], "end": r[6]})
    return out


def head_symbols(repo, pin, core, scratch):
    """Declarations of the source trees at the pinned commit."""
    root = tempfile.mkdtemp(prefix="nl-head-", dir=scratch)
    prefixes = [p.rstrip("/") for p, _ in SOURCE_ROOTS]
    archive = subprocess.run(["git", "-C", repo, "archive", "--format=tar", pin, *prefixes],
                             check=True, capture_output=True).stdout
    subprocess.run(["tar", "-x", "-C", root], input=archive, check=True, capture_output=True)
    return {p: s for p, s in index_symbols(core, root).items() if is_source_path(p)}


# ---------------------------------------------------------------------------
# the walk
# ---------------------------------------------------------------------------

def commits(repo, pin):
    """[(sha, parents, subject, [(status, path), ...])] for every non-merge commit
    reachable from pin, in `git rev-list` order."""
    out = git(repo, "log", "--no-merges", "--no-renames", "--format=%x1e%H%x1f%P%x1f%s",
              "--name-status", pin)
    result = []
    for record in out.split("\x1e")[1:]:
        head, _, body = record.partition("\n")
        sha, parents, subject = head.split("\x1f", 2)
        changes = []
        for line in body.splitlines():
            if "\t" in line:
                status, _, path = line.partition("\t")
                changes.append((status[:1], path))
        result.append((sha, parents.split(), subject, changes))
    return result


def blobs(repo, specs):
    """{spec: bytes} for `rev:path` specs, read with one `git cat-file --batch`."""
    if not specs:
        return {}
    data = subprocess.run(["git", "-C", repo, "cat-file", "--batch"],
                          input="".join(s + "\n" for s in specs).encode(),
                          check=True, capture_output=True).stdout
    out, pos = {}, 0
    for spec in specs:
        end = data.index(b"\n", pos)
        header = data[pos:end].decode()
        pos = end + 1
        if header.endswith(" missing"):
            continue
        size = int(header.split()[2])
        out[spec] = data[pos:pos + size]
        pos += size + 1
    return out


def derive(repo, pin, symbols, head, max_cases=MAX_CASES):
    """The cases document for `pin`.

    `symbols(files)` maps {key: (path, bytes)} to {key: [symbol]} (parent-side
    declarations); `head` is {path: [symbol]} at the pin. Each symbol is a dict with
    name, kind, namepath, start and end (1-based, inclusive).
    """
    pin = git(repo, "rev-parse", "--verify", pin + "^{commit}").strip()
    drops = Counter()
    candidates = []
    walked = 0
    for sha, parents, subject, changes in commits(repo, pin):
        walked += 1
        if len(parents) != 1:
            drops["root_commit"] += 1
            continue
        sources = sorted({p for _, p in changes if is_source_path(p)})
        if not sources:
            drops["no_source_files"] += 1
            continue
        if len(sources) > MAX_SOURCE_FILES:
            drops["too_many_source_files"] += 1
            continue
        if is_meta(subject):
            drops["meta_subject"] += 1
            continue
        query = query_of(subject)
        if is_meta(query):
            drops["meta_subject"] += 1
            continue
        if len(words(query)) < MIN_WORDS:
            drops["short_subject"] += 1
            continue
        old_side = [p for s, p in changes if p in sources and s != "A"]
        if not old_side:
            drops["only_added_files"] += 1
            continue
        candidates.append((sha, parents[0], subject, query, old_side))

    # parent-side declarations of every candidate file, deduplicated by blob
    specs = sorted({f"{parent}:{p}" for _, parent, _, _, paths in candidates for p in paths})
    contents = blobs(repo, specs)
    files, keyed = {}, {}
    for spec in specs:
        if spec not in contents:
            continue
        both = (spec.partition(":")[2], contents[spec])
        if both not in keyed:
            keyed[both] = f"b{len(files):05d}"
            files[keyed[both]] = both
    parsed = symbols(files)

    cases, gold_total, vanished_total = [], 0, 0
    inserts = Counter()
    for n, (sha, parent, subject, query, paths) in enumerate(candidates):
        if len(cases) >= max_cases:
            # the walk stopped at the last kept case: later candidates are not mapped
            drops_after = len(candidates) - n
            break
        diff = git(repo, *DIFF_ARGS, parent, sha, "--", *paths)
        hunks = parse_hunks(diff)
        wanted, test_only = [], False
        for path in paths:
            spec = f"{parent}:{path}"
            if spec not in contents:
                continue
            syms = parsed.get(keyed[(path, contents[spec])], [])
            for start, count in hunks.get(path, []):
                if count:
                    found = [innermost(syms, line) for line in range(start, start + count)]
                else:
                    found = [innermost(syms, start, after=True)]
                    inserts["hunks"] += 1
                    inserts["inside_a_declaration"] += found[0] is not None
                for sym in found:
                    if sym is None:
                        continue
                    if is_test_symbol(path, sym):
                        test_only = True
                        continue
                    key = (path, sym["namepath"], ordinal(syms, sym))
                    if key not in wanted:
                        wanted.append(key)
        if not wanted:
            drops["test_symbols_only" if test_only else "no_symbol_touched"] += 1
            continue
        gold, seen = [], set()
        for path, namepath, nth in wanted:
            gold_total += 1
            found = resolve(head, path, namepath, nth)
            if found is None:
                vanished_total += 1
                continue
            hpath, sym = found
            ident = (hpath, sym["namepath"], sym["start"])
            if ident in seen:
                continue
            seen.add(ident)
            gold.append({"path": hpath, "namepath": sym["namepath"], "name": sym["name"],
                         "kind": sym["kind"], "lines": [sym["start"], sym["end"]]})
        if not gold:
            drops["gold_vanished"] += 1
            continue
        cases.append({
            "id": "c-" + sha[:12],
            "commit": sha,
            "subject": subject,
            "query": query,
            "tag": tag_of(query, [g["name"] for g in gold]),
            "long": len(words(query)) > LONG_WORDS,
            "gold": gold,
            "gold_files": sorted({g["path"] for g in gold}),
        })
    else:
        drops_after = 0
    tags = Counter(c["tag"] for c in cases)
    return {
        "version": 1,
        "about": (
            "Commit-derived localization cases for the retrieval NL bench (EVAL-NL), generated by "
            "scripts/bench/gold-nl/derive.py from the non-merge commits reachable from `pin` that touch "
            f"1-{MAX_SOURCE_FILES} non-test source files under rust-core/src or api-go. query is the "
            "subject without its leading tag; gold is the innermost declaration around each old-side "
            "changed line and each insertion point inside a declaration's body, resolved by name path at `pin`, so a gold span is where the symbol is at the "
            "pin and may have moved since the commit. tag is `ident` when the query names code and `nl` "
            "otherwise; `long` marks a query past the core's 12 searched terms. Commit subjects are noisy "
            "labels: read the ident and nl subsets apart, and beside the hand-written set. Regenerate "
            "with `python3 scripts/bench/gold-nl/derive.py`; `--check` compares bytes. Internal "
            "measurement only, not a competitor metric."
        ),
        "pin": pin,
        "rules": {"source_roots": [p for p, _ in SOURCE_ROOTS], "max_source_files": MAX_SOURCE_FILES,
                  "min_query_words": MIN_WORDS, "max_cases": max_cases, "long_words": LONG_WORDS},
        "counts": {
            "commits_walked": walked,
            "candidates": len(candidates),
            "candidates_not_reached": drops_after,
            "dropped": dict(sorted(drops.items())),
            "gold_symbols": gold_total,
            "gold_symbols_vanished": vanished_total,
            "insertion_hunks": inserts.get("hunks", 0),
            "insertion_hunks_inside_a_declaration": inserts.get("inside_a_declaration", 0),
            "cases": len(cases),
            "ident": tags.get("ident", 0),
            "nl": tags.get("nl", 0),
            "long": sum(1 for c in cases if c["long"]),
        },
        "cases": cases,
    }


def dumps(doc):
    return json.dumps(doc, indent=1, ensure_ascii=False) + "\n"


def core_bin():
    """XMUSTARD_CORE_BIN, else a fresh release build: the edit-location bench's lookup."""
    return editloc_gold.core_bin()


def generate(repo, pin, core):
    scratch = tempfile.mkdtemp(prefix="xm-gold-nl-")
    try:
        head = head_symbols(repo, pin, core, scratch)
        return dumps(derive(repo, pin, CoreSymbols(core, scratch), head))
    finally:
        shutil.rmtree(scratch, ignore_errors=True)


def checked_in_pin():
    try:
        with open(CASES) as f:
            return json.load(f)["pin"]
    except (OSError, ValueError, KeyError):
        return None


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--repo", default=REPO_ROOT, help="git repository holding the pin (default: this checkout)")
    ap.add_argument("--pin", default=None, help="commit to derive from (default: cases.json's pin)")
    ap.add_argument("--out", default=CASES)
    ap.add_argument("--check", action="store_true", help="regenerate and compare bytes with --out")
    args = ap.parse_args(argv)
    pin = args.pin or checked_in_pin()
    if not pin:
        ap.error("--pin is required when cases.json has none")
    text = generate(args.repo, pin, core_bin())
    if args.check:
        with open(args.out, encoding="utf-8") as f:
            same = f.read() == text
        print(json.dumps({"regenerated_identical": same, "pin": pin}))
        return 0 if same else 1
    with open(args.out, "w", encoding="utf-8") as f:
        f.write(text)
    print(json.dumps(json.loads(text)["counts"]))
    return 0


if __name__ == "__main__":
    sys.exit(main())
