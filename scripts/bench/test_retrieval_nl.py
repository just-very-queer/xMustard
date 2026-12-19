"""Contracts of the retrieval NL bench (EVAL-NL).

The bench itself needs a built core, the Go budget harness and the repository's history,
so it runs under `make bench-retrieval-nl`. These tests need none of them: the commit
derivation runs on a temporary git repository with a small stand-in symbol provider
(tag stripping, hunk-to-span mapping, a vanished symbol, the ident/nl split, dropped meta
subjects, a commit reached only through a merge's second parent), the metric arithmetic
is checked against values worked by hand, and the checked-in gold is well formed.
"""

import json
import math
import os
import re
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
sys.path.insert(0, os.path.join(HERE, "gold-nl"))

import derive  # noqa: E402
import retrieval_nl  # noqa: E402


# ---------------------------------------------------------------------------
# a stand-in for the core's declarations
# ---------------------------------------------------------------------------

DECL = re.compile(r"^(\s*)(?:pub )?(?:fn|func|struct|impl|mod|type) (\w+)")


def toy_symbols_of(text):
    """Declarations of a toy brace language: `fn|func|struct|impl|mod|type NAME ... {`
    opens one, the matching `}` at its indent closes it; nesting is the container."""
    out, stack = [], []
    for n, line in enumerate(text.splitlines(), 1):
        m = DECL.match(line)
        if m and line.rstrip().endswith("{"):
            names = [s["name"] for s in stack] + [m.group(2)]
            sym = {"name": m.group(2), "kind": "fn", "namepath": "/".join(names), "start": n, "end": n,
                   "indent": m.group(1)}
            stack.append(sym)
            out.append(sym)
        elif stack and line.rstrip() == stack[-1]["indent"] + "}":
            stack.pop()["end"] = n
    for s in out:
        del s["indent"]
    return out


def toy_provider(files):
    return {key: toy_symbols_of(data.decode()) for key, (path, data) in files.items()}


def toy_head(root):
    head = {}
    for dirpath, _, names in os.walk(root):
        if ".git" in dirpath.split(os.sep):
            continue
        for name in names:
            full = os.path.join(dirpath, name)
            rel = os.path.relpath(full, root).replace(os.sep, "/")
            if derive.is_source_path(rel):
                with open(full) as f:
                    head[rel] = toy_symbols_of(f.read())
    return dict(sorted(head.items()))


LEXER = """pub struct Lexer {
    pos: usize,
}

impl Lexer {
    pub fn next_token(&mut self) -> u8 {
        let c = 1;
        c
    }

    pub fn old_thing(&self) -> bool {
        true
    }
}

pub fn helper() -> u8 {
    7
}
"""

RETRY = """package store

func Retry(n int) error {
	return nil
}
"""


class Repo:
    def __init__(self):
        self.dir = tempfile.TemporaryDirectory()
        self.root = self.dir.name
        self.git("init", "-q", "-b", "main")
        self.git("config", "user.email", "t@t.invalid")
        self.git("config", "user.name", "t")
        self.git("config", "commit.gpgsign", "false")

    def git(self, *args):
        return subprocess.run(["git", "-C", self.root, *args], check=True, capture_output=True, text=True).stdout

    def write(self, rel, text):
        path = os.path.join(self.root, rel)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w") as f:
            f.write(text)

    def edit(self, rel, old, new):
        path = os.path.join(self.root, rel)
        with open(path) as f:
            text = f.read()
        assert old in text, (rel, old)
        self.write(rel, text.replace(old, new, 1))

    def commit(self, subject):
        self.git("add", "-A")
        self.git("commit", "-qm", subject)
        return self.git("rev-parse", "HEAD").strip()


def history():
    """A small history exercising every derivation rule; returns (repo, shas)."""
    r = Repo()
    shas = {}
    r.write("rust-core/src/lexer.rs", LEXER)
    r.write("api-go/store/retry.go", RETRY)
    r.write("docs/notes.md", "notes\n")
    shas["root"] = r.commit("initial import of the lexer and store")
    r.edit("rust-core/src/lexer.rs", "let c = 1;", "let c = 2;")
    shas["nl"] = r.commit("lexer: handle escaped quotes inside string literals (WS-N7, N8)")
    r.edit("rust-core/src/lexer.rs", "let c = 2;", "let c = 3;")
    shas["meta"] = r.commit("ws52: review round 3 fixes for the lexer")
    r.edit("rust-core/src/lexer.rs", "let c = 3;", "let c = 4;")
    shas["short"] = r.commit("n10: fix lexer")
    r.edit("api-go/store/retry.go", "return nil", "return errStop")
    shas["ident"] = r.commit("store: make Retry stop after the configured attempts")
    r.write("api-go/store/retry_test.go", "package store\n")
    shas["test_only"] = r.commit("store: add a test for the retry attempts")
    r.edit("rust-core/src/lexer.rs", "        true\n", "        false\n")
    shas["vanishing"] = r.commit("lexer: tighten the old thing bounds check")
    # a side branch whose commit is reached only through the merge's second parent
    r.git("checkout", "-q", "-b", "side")
    r.edit("rust-core/src/lexer.rs", "    7\n", "    8\n")
    shas["side"] = r.commit("parser: skip blank lines between records")
    r.git("checkout", "-q", "main")
    r.edit("docs/notes.md", "notes\n", "more notes\n")
    shas["docs"] = r.commit("docs: explain the lexer states in more detail")
    r.git("merge", "-q", "--no-ff", "-m", "Merge branch side", "side")
    for i in range(5):
        r.write(f"api-go/many/f{i}.go", f"package many\n\nfunc F{i}() {{\n}}\n")
    shas["many"] = r.commit("many: add five files of helpers at once")
    r.edit("rust-core/src/lexer.rs", "    pub fn old_thing(&self) -> bool {\n        false\n    }\n", "")
    shas["vanished"] = r.commit("lexer: delete the old thing entirely now")
    r.edit("rust-core/src/lexer.rs", "let c = 4;", "let c = 5;")
    shas["merge_subject"] = r.commit("Merge origin/main into the lexer branch")
    return r, shas


class DeriveTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.repo, cls.shas = history()
        cls.doc = derive.derive(cls.repo.root, "HEAD", toy_provider, toy_head(cls.repo.root))
        cls.by_commit = {c["commit"]: c for c in cls.doc["cases"]}

    @classmethod
    def tearDownClass(cls):
        cls.repo.dir.cleanup()

    def test_tag_is_stripped_and_a_prose_subject_is_nl(self):
        case = self.by_commit[self.shas["nl"]]
        self.assertEqual(case["query"], "handle escaped quotes inside string literals")
        self.assertEqual(case["subject"], "lexer: handle escaped quotes inside string literals (WS-N7, N8)")
        self.assertEqual(case["tag"], "nl")

    def test_a_changed_line_maps_to_its_innermost_declaration_at_the_pin(self):
        case = self.by_commit[self.shas["nl"]]
        # the line is inside impl Lexer and inside next_token: the method is the gold
        self.assertEqual([g["namepath"] for g in case["gold"]], ["Lexer/next_token"])
        head = toy_symbols_of(open(os.path.join(self.repo.root, "rust-core/src/lexer.rs")).read())
        want = next(s for s in head if s["namepath"] == "Lexer/next_token")
        self.assertEqual(case["gold"][0]["lines"], [want["start"], want["end"]])
        self.assertEqual(case["gold_files"], ["rust-core/src/lexer.rs"])

    def test_a_subject_naming_a_gold_symbol_is_ident(self):
        case = self.by_commit[self.shas["ident"]]
        self.assertEqual(case["tag"], "ident")
        self.assertEqual([g["namepath"] for g in case["gold"]], ["Retry"])

    def test_a_commit_reached_only_through_a_second_parent_is_included(self):
        first_parent = self.repo.git("rev-list", "--first-parent", "HEAD").split()
        self.assertNotIn(self.shas["side"], first_parent)
        case = self.by_commit[self.shas["side"]]
        self.assertEqual([g["namepath"] for g in case["gold"]], ["helper"])

    def test_meta_short_test_only_and_wide_commits_are_dropped_and_counted(self):
        for key in ("meta", "short", "test_only", "docs", "many", "merge_subject", "root"):
            self.assertNotIn(self.shas[key], self.by_commit, key)
        dropped = self.doc["counts"]["dropped"]
        self.assertEqual(dropped["meta_subject"], 2)
        self.assertEqual(dropped["short_subject"], 1)
        self.assertEqual(dropped["no_source_files"], 2)  # the test file and the docs commit
        self.assertEqual(dropped["too_many_source_files"], 1)
        self.assertEqual(dropped["root_commit"], 1)
        # merges never enter the walk
        self.assertEqual(self.doc["counts"]["commits_walked"], 12)

    def test_a_symbol_gone_at_the_pin_is_dropped_and_counted(self):
        # both commits changed old_thing only, and old_thing no longer exists at the pin
        self.assertNotIn(self.shas["vanishing"], self.by_commit)
        self.assertNotIn(self.shas["vanished"], self.by_commit)
        self.assertEqual(self.doc["counts"]["dropped"]["gold_vanished"], 2)
        self.assertEqual(self.doc["counts"]["gold_symbols_vanished"], 2)

    def test_cases_are_newest_first_and_capped(self):
        order = [c["commit"] for c in self.doc["cases"]]
        self.assertEqual(order, [self.shas["side"], self.shas["ident"], self.shas["nl"]])
        capped = derive.derive(self.repo.root, "HEAD", toy_provider, toy_head(self.repo.root), max_cases=1)
        self.assertEqual([c["commit"] for c in capped["cases"]], [self.shas["side"]])
        self.assertEqual(capped["counts"]["candidates_not_reached"], 3)

    def test_the_output_is_deterministic(self):
        again = derive.derive(self.repo.root, "HEAD", toy_provider, toy_head(self.repo.root))
        self.assertEqual(derive.dumps(again), derive.dumps(self.doc))
        self.assertEqual(self.doc["pin"], self.repo.git("rev-parse", "HEAD").strip())


class SubjectAndHunkTests(unittest.TestCase):
    def test_query_of_strips_one_tag_and_a_trailing_reference_list(self):
        self.assertEqual(derive.query_of("ws52: fix the thing right now (WS-N7, N8, N9)"), "fix the thing right now")
        self.assertEqual(derive.query_of("rust-core: keep  the order"), "keep the order")
        self.assertEqual(derive.query_of("a: b: two tags"), "b: two tags")
        self.assertEqual(derive.query_of("no tag (but a note)"), "no tag (but a note)")
        self.assertEqual(derive.query_of("fix(search): answer literal sets past the limit"),
                         "answer literal sets past the limit")

    def test_meta_subjects(self):
        for s in ("n27: review round 5 minors", "Merge origin/main into fix/w2-verdicts",
                  "ws59: fix review round 1 for impact plans", "fixup! lexer", "Revert \"x\"",
                  "rust-core: restore the order cargo fmt expects", "serve-mmap: review fixes (comments, notes)",
                  "n18: address review — honest acceptance"):
            self.assertTrue(derive.is_meta(s), s)
        self.assertFalse(derive.is_meta("n27: throttle approval_denied in its own bucket"))

    def test_tag_of(self):
        for q in ("throttle approval_denied in its own bucket", "keep the IndexCache warm",
                  "read search.rs once", "call refresh() before reading", "use index::writer for updates"):
            self.assertEqual(derive.tag_of(q, []), "ident", q)
        self.assertEqual(derive.tag_of("hold the resident worker's mmap threshold fixed", ["run"]), "nl")
        self.assertEqual(derive.tag_of("make the Lexer skip comments", ["Lexer"]), "ident")
        self.assertEqual(derive.tag_of("build the lexer once", ["build"]), "nl")
        self.assertEqual(derive.tag_of("read at most 10,000 files and 64 MiB", []), "nl")

    def test_parse_hunks_reads_old_side_ranges(self):
        diff = "\n".join([
            "diff --git a/x.rs b/x.rs", "index 1..2 100644", "--- a/x.rs", "+++ b/x.rs",
            "@@ -3,2 +3 @@ fn a() {", "--- a removed line that looks like a header", "-b", "+c",
            "@@ -10 +9,0 @@", "-d",
            "@@ -20,0 +20,4 @@", "+added only",
            "diff --git a/new.rs b/new.rs", "new file mode 100644", "--- /dev/null", "+++ b/new.rs",
            "@@ -0,0 +1 @@", "+x",
        ])
        # an insertion-only hunk keeps its anchor: lines were inserted after old line 20
        self.assertEqual(derive.parse_hunks(diff), {"x.rs": [(3, 2), (10, 1), (20, 0)]})

    def test_source_and_test_paths(self):
        self.assertTrue(derive.is_source_path("rust-core/src/index/fts.rs"))
        self.assertTrue(derive.is_source_path("api-go/internal/evidence/store.go"))
        for p in ("rust-core/tests/index_query.rs", "api-go/internal/evidence/store_test.go",
                  "api-go/cmd/x/testdata/a.go", "rust-core/src/index/tests.rs", "scripts/bench/x.py",
                  "rust-core/benches/a.rs", "frontend/src/a.ts"):
            self.assertFalse(derive.is_source_path(p), p)

    def test_innermost_prefers_the_smallest_span(self):
        syms = [{"name": "A", "namepath": "A", "start": 1, "end": 20},
                {"name": "b", "namepath": "A/b", "start": 5, "end": 9}]
        self.assertEqual(derive.innermost(syms, 6)["namepath"], "A/b")
        self.assertEqual(derive.innermost(syms, 12)["namepath"], "A")
        self.assertIsNone(derive.innermost(syms, 30))
        # a changed field maps to its struct
        fields = [{"name": "S", "kind": "Struct", "namepath": "S", "start": 1, "end": 4},
                  {"name": "f", "kind": "Property", "namepath": "S/f", "start": 2, "end": 2}]
        self.assertEqual(derive.innermost(fields, 2)["namepath"], "S")

    def test_an_insertion_point_names_the_body_it_is_inside(self):
        syms = [{"name": "A", "namepath": "A", "start": 1, "end": 20},
                {"name": "b", "namepath": "A/b", "start": 5, "end": 9}]
        # after line 5 (b's first line) and after line 8: inside b's body
        self.assertEqual(derive.innermost(syms, 5, after=True)["namepath"], "A/b")
        self.assertEqual(derive.innermost(syms, 8, after=True)["namepath"], "A/b")
        # after b's last line or before its first: between members, inside A only
        self.assertEqual(derive.innermost(syms, 9, after=True)["namepath"], "A")
        self.assertEqual(derive.innermost(syms, 4, after=True)["namepath"], "A")
        # after A's last line, or at the top of the file: inside nothing
        self.assertIsNone(derive.innermost(syms, 20, after=True))
        self.assertIsNone(derive.innermost(syms, 0, after=True))


GO_TWO = """package store

func First() int {
	return 1
}

func Second() int {
	return 2
}
"""


class InsertionTests(unittest.TestCase):
    """Commits that only insert lines: code added to an existing body names that body."""

    @classmethod
    def setUpClass(cls):
        r = cls.repo = Repo()
        r.write("api-go/store/two.go", GO_TWO)
        cls.root_sha = r.commit("initial import of the two store helpers")
        r.edit("api-go/store/two.go", "\treturn 2\n", "\tlog.Print(\"second\")\n\treturn 2\n")
        cls.inside = r.commit("store: log every call of the second helper")
        r.edit("api-go/store/two.go", "func Second", "func Between() int {\n\treturn 0\n}\n\nfunc Second")
        cls.between = r.commit("store: add a helper that returns zero")
        cls.doc = derive.derive(r.root, "HEAD", toy_provider, toy_head(r.root))
        cls.by_commit = {c["commit"]: c for c in cls.doc["cases"]}

    @classmethod
    def tearDownClass(cls):
        cls.repo.dir.cleanup()

    def test_lines_inserted_into_a_body_make_it_gold(self):
        case = self.by_commit[self.inside]
        self.assertEqual([g["namepath"] for g in case["gold"]], ["Second"])

    def test_a_declaration_inserted_between_others_names_none(self):
        self.assertNotIn(self.between, self.by_commit)
        self.assertEqual(self.doc["counts"]["dropped"]["no_symbol_touched"], 1)
        self.assertEqual(self.doc["counts"]["insertion_hunks"], 2)
        self.assertEqual(self.doc["counts"]["insertion_hunks_inside_a_declaration"], 1)


class MachineConfigTests(unittest.TestCase):
    """The derivation and its scratch repositories do not depend on the user's git config."""

    def test_diff_prefix_and_algorithm_settings_change_nothing(self):
        repo, _ = history()
        try:
            plain = derive.dumps(derive.derive(repo.root, "HEAD", toy_provider, toy_head(repo.root)))
            for key, value in (("diff.srcPrefix", "x/"), ("diff.dstPrefix", "y/"),
                               ("diff.algorithm", "patience"), ("diff.indentHeuristic", "false")):
                repo.git("config", key, value)
            configured = derive.dumps(derive.derive(repo.root, "HEAD", toy_provider, toy_head(repo.root)))
            self.assertEqual(configured, plain)
        finally:
            repo.dir.cleanup()

    def test_a_scratch_commit_ignores_global_hooks(self):
        with tempfile.TemporaryDirectory() as tmp:
            hooks = os.path.join(tmp, "hooks")
            os.makedirs(hooks)
            with open(os.path.join(hooks, "pre-commit"), "w") as f:
                f.write("#!/bin/sh\nexit 1\n")
            os.chmod(os.path.join(hooks, "pre-commit"), 0o755)
            config = os.path.join(tmp, "gitconfig")
            with open(config, "w") as f:
                f.write(f"[core]\n\thooksPath = {hooks}\n")
            tree = os.path.join(tmp, "tree")
            os.makedirs(tree)
            with open(os.path.join(tree, "a.go"), "w") as f:
                f.write("package a\n")
            with mock.patch.dict(os.environ, {"GIT_CONFIG_GLOBAL": config}):
                derive.commit_tree(tree)
            head = subprocess.run(["git", "-C", tree, "rev-parse", "HEAD"], capture_output=True, text=True)
            self.assertEqual(head.returncode, 0, head.stderr)

    def test_the_index_build_and_stats_run_in_the_serve_environment(self):
        calls = []

        class Stop(Exception):
            pass

        def fake_run(cmd, **kw):
            calls.append((cmd, kw.get("env")))
            if cmd[:2] == ["git", "-C"]:
                return subprocess.CompletedProcess(cmd, 0, b"", b"")
            if cmd[1:3] == ["index", "stats"]:
                raise Stop  # past the two core calls this test is about
            return subprocess.CompletedProcess(cmd, 0, "", "")

        env = {"XMUSTARD_INDEX_INCLUDE_UNTRACKED": "1", "XMUSTARD_GRAPH_STORAGE": "sqlite", "PATH": os.environ["PATH"]}
        with mock.patch.dict(os.environ, env, clear=True):
            serve_env = retrieval_nl.bench_env(None)
            for index in (lambda: derive.index_symbols("core", "/nonexistent"),
                          lambda: retrieval_nl.index_tree("core", "/nonexistent")):
                calls.clear()
                with mock.patch.object(subprocess, "run", fake_run), self.assertRaises(Stop):
                    index()
                core_calls = [(cmd, e) for cmd, e in calls if cmd[0] == "core"]
                self.assertEqual([cmd[1:3] for cmd, _ in core_calls], [["index", "build"], ["index", "stats"]])
                for _, e in core_calls:
                    self.assertEqual(e, serve_env)
        self.assertFalse(any(k.startswith("XMUSTARD_") for k in serve_env))


# ---------------------------------------------------------------------------
# metrics
# ---------------------------------------------------------------------------

GOLD = [{"path": "a.go", "lines": [10, 20]}, {"path": "b.rs", "lines": [1, 5]}]


def hit(path, line, kind="symbol"):
    return {"kind": kind, "path": path, "line": line}


class MetricTests(unittest.TestCase):
    hits = [hit("c.go", 3), hit("a.go", 12), hit("a.go", 15), hit("a.go", 30), hit("b.rs", 2, "file"),
            hit("b.rs", 4)]

    def test_a_hit_counts_inside_a_gold_span_only(self):
        self.assertEqual(retrieval_nl.gold_index(hit("a.go", 10), GOLD), 0)
        self.assertEqual(retrieval_nl.gold_index(hit("a.go", 20), GOLD), 0)
        self.assertIsNone(retrieval_nl.gold_index(hit("a.go", 21), GOLD))
        self.assertIsNone(retrieval_nl.gold_index(hit("b.rs", 2, "file"), GOLD))
        self.assertIsNone(retrieval_nl.gold_index(hit("b.rs", 2, "doc"), GOLD))
        self.assertIsNone(retrieval_nl.gold_index({"kind": "symbol", "path": "a.go"}, GOLD))

    def test_hand_worked_values(self):
        m = retrieval_nl.case_metrics(self.hits, GOLD)
        # top 5 names a.go and b.rs (the file hit names its path)
        self.assertEqual(m["file_recall@5"], 1.0)
        self.assertEqual(retrieval_nl.file_recall(self.hits, GOLD, 3), 0.5)
        self.assertEqual(m["symbol_hit@10"], 1.0)
        self.assertEqual(m["mrr@10"], 0.5)
        # DCG: a.go at rank 2 and b.rs at rank 6; the second a.go hit counts nothing
        dcg = 1 / math.log2(3) + 1 / math.log2(7)
        idcg = 1 + 1 / math.log2(3)
        self.assertAlmostEqual(m["ndcg@10"], dcg / idcg)
        self.assertAlmostEqual(m["ndcg@10"], 0.6053, places=4)
        self.assertEqual(retrieval_nl.ndcg(self.hits, GOLD, 1), 0.0)
        self.assertEqual(retrieval_nl.reciprocal_rank(self.hits, GOLD, 1), 0.0)
        self.assertEqual(retrieval_nl.case_metrics([], GOLD)["file_recall@10"], 0.0)

    def test_the_ideal_ranking_scores_one(self):
        m = retrieval_nl.case_metrics([hit("a.go", 11), hit("b.rs", 3)], GOLD)
        self.assertEqual((m["mrr@10"], m["ndcg@10"], m["file_recall@5"]), (1.0, 1.0, 1.0))

    def test_mean_metrics(self):
        rows = [retrieval_nl.case_metrics(self.hits, GOLD), retrieval_nl.case_metrics([], GOLD)]
        mean = retrieval_nl.mean_metrics(rows)
        self.assertEqual(mean["n"], 2)
        self.assertEqual(mean["mrr@10"], 0.25)
        self.assertIsNone(retrieval_nl.mean_metrics([])["mrr@10"])

    def test_context_cost_counts_characters_through_the_first_gold_hit(self):
        first = '{"kind":"symbol","name":"é","path":"c.go","line":3}'
        gold_hit = '{"kind":"symbol","name":"ü","path":"b.rs","line":4}'
        text = '{"workspace_id":"ws","query":"q","hits":[' + first + ", " + gold_hit + ',{"kind":"symbol","path":"a.go","line":11}],"output_budget":{"hits":{"kept":3}}}'
        want = text.index(gold_hit) + len(gold_hit)
        self.assertEqual(retrieval_nl.context_cost(text, GOLD), want)
        # a page whose hits were cut to counts holds no gold hit
        counts = '{"workspace_id":"ws","hits_by_path":{"a.go":3},"output_budget":{}}'
        self.assertIsNone(retrieval_nl.context_cost(counts, GOLD))
        self.assertIsNone(retrieval_nl.context_cost('{"hits":[' + first + "]}", GOLD))

    def test_cost_summary(self):
        s = retrieval_nl.cost_summary([100, None, 300, 200])
        self.assertEqual((s["n"], s["gold_in_page"], s["mean_chars"], s["median_chars"], s["max_chars"]),
                         (4, 3, 200.0, 200, 300))
        self.assertIsNone(retrieval_nl.cost_summary([None])["mean_chars"])

    def test_task_ranges_read_as_hits_in_page_order(self):
        answer = {"ranges": [
            {"kind": "file", "path": "b.rs", "lanes": ["path"]},
            {"kind": "symbol", "path": "a.go", "lines": [10, 20], "name": "A", "lanes": ["identifier", "editloc"]},
            {"kind": "file", "path": "b.rs", "lines": [3, 3], "lanes": ["frame"]},
        ]}
        hits = retrieval_nl.task_hits(answer)
        self.assertEqual([h["kind"] for h in hits], ["file", "symbol", "chunk"])
        self.assertEqual([h["line"] for h in hits], [None, 10, 3])
        # a bare file range names its path only; the symbol range is the first gold hit
        self.assertEqual(retrieval_nl.first_gold_rank(hits, GOLD, 10), 1)
        self.assertEqual(retrieval_nl.lanes_of_first_gold(hits, GOLD), ["identifier", "editloc"])
        m = retrieval_nl.case_metrics(hits, GOLD)
        self.assertEqual((m["file_recall@5"], m["mrr@10"]), (1.0, 0.5))
        self.assertEqual(retrieval_nl.task_hits({}), [])
        self.assertEqual(retrieval_nl.task_hits(None), [])

    def test_task_seeded_reads_frame_or_identifier_symbols(self):
        self.assertTrue(retrieval_nl.task_seeded({"ranges": [{"kind": "symbol", "lanes": ["concept", "identifier"]}]}))
        self.assertFalse(retrieval_nl.task_seeded({"ranges": [{"kind": "file", "lanes": ["path"]},
                                                               {"kind": "symbol", "lanes": ["concept"]}]}))
        self.assertFalse(retrieval_nl.task_seeded(None))
        self.assertEqual(retrieval_nl.latency_summary([0.1, 0.3]), {"n": 2, "mean": 200.0, "max": 300.0})
        self.assertIsNone(retrieval_nl.latency_summary([]))
        # a declaration's lines open on its doc comment, above the gold span's name line:
        # the range still lies in the gold declaration, and one past it does not
        doc = retrieval_nl.task_hits({"ranges": [{"kind": "symbol", "path": "a.go", "lines": [8, 12]},
                                                 {"kind": "symbol", "path": "a.go", "lines": [21, 30]}]})
        self.assertEqual(retrieval_nl.gold_index(doc[0], GOLD), 0)
        self.assertIsNone(retrieval_nl.gold_index(doc[1], GOLD))


class TallyTests(unittest.TestCase):
    def test_a_skipped_check_makes_the_run_incomplete_but_not_failed(self):
        t = retrieval_nl.tally([{"ok": True}, {"ok": None, "skipped": True}])
        self.assertEqual(t, {"passed": 1, "failed": 0, "skipped": 1, "complete": False})
        self.assertTrue(retrieval_nl.tally([{"ok": True}])["complete"])
        self.assertEqual(retrieval_nl.tally([{"ok": True}, {"ok": False}])["failed"], 1)


# ---------------------------------------------------------------------------
# the checked-in gold
# ---------------------------------------------------------------------------

def fixture_file(rel):
    for base in (os.path.join(HERE, "gold", "repo"), os.path.join(HERE, "gold-nl", "distractors")):
        if os.path.isfile(os.path.join(base, rel)):
            return os.path.join(base, rel)
    return None


class CheckedInGoldTests(unittest.TestCase):
    def test_hand_cases_are_well_formed(self):
        doc = json.load(open(os.path.join(HERE, "gold-nl", "hand.json")))
        kinds = [c["kind"] for c in doc["cases"]]
        self.assertEqual(kinds.count("concept"), 40)
        self.assertEqual(kinds.count("two_hop"), 10)
        self.assertEqual(len({c["id"] for c in doc["cases"]}), len(doc["cases"]))
        for case in doc["cases"]:
            self.assertGreaterEqual(len(case["query"].split()), 4, case["id"])
            g = case["gold"]
            path = fixture_file(g["path"])
            self.assertIsNotNone(path, f"{case['id']}: {g['path']} is not in the fixture")
            lines = open(path).read().splitlines()
            lo, hi = g["lines"]
            self.assertTrue(1 <= lo <= hi <= len(lines), case["id"])
            self.assertRegex(lines[lo - 1], rf"\b{re.escape(g['name'])}\b", case["id"])
            # a concept query describes the code; it does not name it
            self.assertNotRegex(case["query"].lower(), rf"\b{re.escape(g['name'].lower())}\b", case["id"])
            if case["kind"] == "two_hop":
                self.assertIsNotNone(fixture_file(case["via"]), case["id"])

    def test_distractors_add_files_and_never_replace_the_gate_fixture(self):
        root = os.path.join(HERE, "gold-nl", "distractors")
        added = [os.path.relpath(os.path.join(d, n), root) for d, _, names in os.walk(root) for n in names]
        self.assertGreaterEqual(len(added), 18)
        for rel in added:
            self.assertFalse(os.path.exists(os.path.join(HERE, "gold", "repo", rel)), rel)

    def test_commit_cases_are_well_formed(self):
        doc = json.load(open(os.path.join(HERE, "gold-nl", "cases.json")))
        self.assertRegex(doc["pin"], r"^[0-9a-f]{40}$")
        cases = doc["cases"]
        self.assertGreater(len(cases), 0)
        self.assertLessEqual(len(cases), derive.MAX_CASES)
        self.assertEqual(len({c["id"] for c in cases}), len(cases))
        self.assertEqual(doc["counts"]["cases"], len(cases))
        self.assertEqual(doc["counts"]["ident"] + doc["counts"]["nl"], len(cases))
        for case in cases:
            self.assertIn(case["tag"], ("ident", "nl"))
            self.assertGreaterEqual(len(case["query"].split()), derive.MIN_WORDS)
            self.assertFalse(derive.is_meta(case["query"]), case["id"])
            self.assertTrue(case["gold"], case["id"])
            self.assertEqual(case["gold_files"], sorted({g["path"] for g in case["gold"]}))
            for g in case["gold"]:
                self.assertTrue(derive.is_source_path(g["path"]), g["path"])
                self.assertLessEqual(g["lines"][0], g["lines"][1])


if __name__ == "__main__":
    unittest.main()
