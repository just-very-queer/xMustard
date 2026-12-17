"""Contracts of the co-change harness (EVAL-COCHANGE).

The harness itself needs a built core and fetched history, so it is run by
`make bench-impact`; these tests pin, offline, the parts that decide its numbers: seed
selection, the skip rules, error rows kept out of every aggregate, precision@k and
recall@k, the seed-only walk, companions reading only earlier history, the cache check
and the ratchet (graded rows, selection, metrics).
"""

import contextlib
import copy
import glob
import io
import json
import os
import re
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import cochange  # noqa: E402

SNAP = "p" * 40


def commit(sha, files, parents=("parent",)):
    return (sha, list(parents), list(files))


def classifier(index_files, present=None, excludes=()):
    present = set(index_files) if present is None else present
    return cochange.make_classifier(index_files, present, excludes)


GO = {f"pkg/{c}.go": "go" for c in "abcdefghijklmnopqrstuvwxyz"}


class ParseLogTests(unittest.TestCase):
    def test_commits_files_and_parents_survive_unusual_names(self):
        m = cochange.COMMIT_MARK
        text = (f"{m}aaa p1\0\nsrc/a b.go\0src/new\nline.go\0\0"
                f"{m}bbb\0\nsrc/c.go\0\0{m}ccc p1 p2\0")
        got = cochange.parse_log(text)
        self.assertEqual(got, [("aaa", ["p1"], ["src/a b.go", "src/new\nline.go"]),
                               ("bbb", [], ["src/c.go"]),
                               ("ccc", ["p1", "p2"], [])])


class SelectionTests(unittest.TestCase):
    def select(self, history, n=10, index=GO, present=None):
        source = classifier(index, present)
        present = set(index) if present is None else present
        return cochange.select_commits(history, SNAP, source, present, n)

    def test_seed_is_the_first_changed_source_file_in_sorted_order(self):
        sel, _, _ = self.select([commit("c1", ["pkg/z.go", "README.md", "pkg/b.go", "pkg/m.go"])])
        self.assertEqual(sel, [("c1", ["pkg/b.go", "pkg/m.go", "pkg/z.go"])])
        row = cochange.impact_row(lambda *a: {"ranked": [], "depth1": [], "seed_symbols": 0,
                                              "seed_symbols_truncated": False},
                                  "c1", sel[0][1], classifier(GO), "first_visit")
        self.assertEqual(row["seed"], "pkg/b.go")
        self.assertEqual(row["actual"], ["pkg/m.go", "pkg/z.go"])

    def test_every_skip_is_counted_by_reason(self):
        many = [f"pkg/{c}.go" for c in "abcdefghijklmnopqrstu"]  # 21 files
        index = {f: "go" for f in many}
        index["pkg/gone.go"] = "go"
        present = set(index) - {"pkg/gone.go"}
        history = [
            commit(SNAP, ["pkg/a.go", "pkg/b.go"]),           # the snapshot itself
            commit("root", ["pkg/a.go", "pkg/b.go"], ()),     # no parent
            commit("docs", ["README.md", "docs/x.md"]),       # no source files
            commit("one", ["pkg/a.go", "README.md"]),         # single source file
            commit("big", many),                              # 21 > MAX_FILES
            commit("gone", ["pkg/a.go", "pkg/gone.go"]),      # absent at the snapshot
            commit("ok", ["pkg/a.go", "pkg/b.go"]),
        ]
        sel, skipped, scanned = self.select(history, index=index, present=present)
        self.assertEqual([s for s, _ in sel], ["ok"])
        self.assertEqual(skipped, {"snapshot": 1, "no_parent": 1, "no_source_files": 1,
                                   "single_file": 1, "too_many_files": 1, "not_at_snapshot": 1})
        self.assertEqual(scanned, 7)

    def test_the_file_count_window_is_inclusive_two_to_twenty(self):
        twenty = [f"pkg/{c}.go" for c in "abcdefghijklmnopqrst"]
        sel, skipped, _ = self.select([commit("twenty", twenty), commit("two", twenty[:2])])
        self.assertEqual([s for s, _ in sel], ["twenty", "two"])
        self.assertEqual(sum(skipped.values()), 0)

    def test_selection_stops_at_n_and_counts_only_what_it_scanned(self):
        history = [commit(f"c{i}", ["pkg/a.go", "pkg/b.go"]) for i in range(5)]
        history.insert(1, commit("one", ["pkg/a.go"]))
        sel, skipped, scanned = self.select(history, n=3)
        self.assertEqual([s for s, _ in sel], ["c0", "c1", "c2"])
        self.assertEqual(scanned, 4)
        self.assertEqual(skipped["single_file"], 1)

    def test_a_present_file_counts_only_when_the_index_has_it(self):
        index = {"src/a.go": "go"}
        present = {"src/a.go", "vendor/b.go", "README.md"}
        source = classifier(index, present, excludes=("enterprise/",))
        self.assertEqual(source("src/a.go"), "go")
        self.assertIsNone(source("vendor/b.go"))           # present, not indexed
        self.assertEqual(source("old/removed.py"), "python")  # history only: by extension
        self.assertIsNone(source("old/notes.txt"))
        self.assertIsNone(source("enterprise/x.py"))       # excluded tree never counts


class FingerprintTests(unittest.TestCase):
    def test_the_selection_fingerprint_names_the_commits_and_their_files(self):
        sel = [("c1", ["pkg/a.go", "pkg/b.go"]), ("c2", ["pkg/c.go", "pkg/d.go"])]
        fp = cochange.selection_fingerprint(sel)
        self.assertRegex(fp, r"^[0-9a-f]{64}$")
        self.assertEqual(fp, cochange.selection_fingerprint(copy.deepcopy(sel)))
        self.assertNotEqual(fp, cochange.selection_fingerprint(sel[::-1]))
        self.assertNotEqual(fp, cochange.selection_fingerprint([sel[0], ("c2", ["pkg/c.go", "pkg/e.go"])]))
        self.assertNotEqual(fp, cochange.selection_fingerprint(sel[:1]))


class CacheTests(unittest.TestCase):
    def test_a_cached_checkout_with_local_changes_is_not_reused(self):
        with tempfile.TemporaryDirectory() as root:
            cochange.git(["init", "-q"], root)
            with open(os.path.join(root, "a.go"), "w") as f:
                f.write("package a\n")
            cochange.git(["add", "a.go"], root)
            cochange.git(["-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "a"], root)
            self.assertEqual(cochange.worktree_changes(root), [])
            with open(os.path.join(root, ".xmustardignore"), "w") as f:
                f.write("/enterprise/\n")  # the harness writes this one itself
            self.assertEqual(cochange.worktree_changes(root), [])
            with open(os.path.join(root, "stray.go"), "w") as f:
                f.write("package a\n")
            self.assertEqual(cochange.worktree_changes(root), ["?? stray.go"])
            os.remove(os.path.join(root, "stray.go"))
            with open(os.path.join(root, "a.go"), "a") as f:
                f.write("// edited\n")
            self.assertEqual(cochange.worktree_changes(root), [" M a.go"])


def git_commit(root, msg):
    cochange.git(["add", "-A"], root)
    cochange.git(["-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false",
                  "commit", "-q", "-m", msg], root)


class PrepareTests(unittest.TestCase):
    """`prepare` against a local origin: what it reuses from the cache and what it refetches."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.origin = os.path.join(self.tmp.name, "origin")
        self.cache = os.path.join(self.tmp.name, "cache")
        os.makedirs(os.path.join(self.origin, "vendor"))
        cochange.git(["init", "-q"], self.origin)
        for rel in ("a.go", "vendor/v.go"):
            with open(os.path.join(self.origin, rel), "w") as f:
                f.write("package a\n")
        git_commit(self.origin, "one")
        head = cochange.git(["rev-parse", "HEAD"], self.origin).stdout.strip()
        tree = cochange.git(["rev-parse", "HEAD^{tree}"], self.origin).stdout.strip()
        self.spec = {"commit": head, "tree": tree, "mirrors": [self.origin], "url": None,
                     "history_depth": None, "exclude": []}

    def prepare(self, **over):
        return cochange.prepare("t", {**self.spec, **over}, self.cache)

    def test_a_clean_cached_checkout_is_reused_and_a_dirty_one_refetched(self):
        first = self.prepare()
        self.assertEqual(first["fetched_from"], self.origin)
        self.assertEqual(self.prepare()["fetched_from"], "cache")
        stray = os.path.join(first["root"], "stray.go")
        with open(stray, "w") as f:
            f.write("package a\n")
        again = self.prepare()
        self.assertEqual(again["fetched_from"], self.origin)
        self.assertFalse(os.path.exists(stray))
        with open(os.path.join(first["root"], "a.go"), "a") as f:
            f.write("// edited\n")
        self.assertEqual(self.prepare()["fetched_from"], self.origin)

    def test_a_dropped_exclude_does_not_survive_in_a_cached_checkout(self):
        root = self.prepare(exclude=["vendor"])["root"]
        ignore = os.path.join(root, ".xmustardignore")
        self.assertEqual(cochange.read_text(ignore), "/vendor\n")
        self.assertEqual(self.prepare(exclude=["vendor"])["fetched_from"], "cache")
        reused = self.prepare(exclude=[])
        self.assertEqual(reused["fetched_from"], "cache")
        self.assertFalse(os.path.exists(ignore))

    def test_a_snapshot_that_tracks_its_own_ignore_file_cannot_take_excludes(self):
        with open(os.path.join(self.origin, ".xmustardignore"), "w") as f:
            f.write("/vendor/\n")
        git_commit(self.origin, "two")
        head = cochange.git(["rev-parse", "HEAD"], self.origin).stdout.strip()
        tree = cochange.git(["rev-parse", "HEAD^{tree}"], self.origin).stdout.strip()
        self.spec.update(commit=head, tree=tree)
        root = self.prepare()["root"]
        self.assertEqual(cochange.read_text(os.path.join(root, ".xmustardignore")), "/vendor/\n")
        with self.assertRaises(cochange.HarnessError):
            self.prepare(exclude=["other"])


class MetricTests(unittest.TestCase):
    def test_precision_and_recall_at_k(self):
        ranked = ["a", "x", "b", "y"]
        actual = {"a", "b", "c"}
        self.assertEqual(cochange.precision_at(ranked, actual, 10), 0.5)  # 2 hits of 4 listed
        self.assertEqual(cochange.precision_at(ranked, actual, 1), 1.0)
        self.assertAlmostEqual(cochange.recall_at(ranked, actual, 10), 2 / 3)
        self.assertAlmostEqual(cochange.recall_at(ranked, actual, 2), 1 / 3)
        self.assertEqual(cochange.precision_at([], actual, 10), 0.0)
        self.assertEqual(cochange.recall_at([], actual, 10), 0.0)
        s = cochange.scores(ranked, actual)
        self.assertEqual(s["precision@10"], 0.5)
        self.assertEqual(s["f1@10"], round(2 * 0.5 * (2 / 3) / (0.5 + 2 / 3), 4))

    def test_hits_past_k_do_not_count_at_k(self):
        ranked = [f"n{i}" for i in range(10)] + ["hit"]
        self.assertEqual(cochange.recall_at(ranked, {"hit"}, 10), 0.0)
        self.assertEqual(cochange.recall_at(ranked, {"hit"}, 20), 1.0)


class ErrorRowTests(unittest.TestCase):
    def test_a_failed_prediction_is_an_error_row_kept_out_of_every_aggregate(self):
        source = classifier(GO)

        def predict(sha, seed, variant):
            if sha == "bad":
                raise cochange.CoreError("changes exited 1: boom")
            return {"ranked": ["pkg/b.go"], "depth1": [], "seed_symbols": 0,
                    "seed_symbols_truncated": False}

        rows = [cochange.impact_row(predict, sha, ["pkg/a.go", "pkg/b.go"], source, "first_visit")
                for sha in ("good", "bad")]
        self.assertEqual(rows[1]["status"], "error")
        self.assertIn("boom", rows[1]["error"])
        self.assertNotIn("precision@10", rows[1])
        # an error row that somehow carried perfect numbers must still not count
        rows.append({**rows[1], "precision@10": 1.0, "recall@10": 1.0, "recall@20": 1.0,
                     "f1@10": 1.0, "language": "go"})
        agg = cochange.aggregate(rows, cochange.IMPACT_METRICS)
        self.assertEqual(agg["all"]["rows"], 1)
        self.assertEqual(agg["all"]["precision@10"], 1.0)  # the one good row: b of [b]
        self.assertEqual(agg["all"]["recall@10"], 1.0)
        self.assertEqual(cochange.row_counts(rows), {"ok": 1, "error": 2, "skipped": 0})
        rows[0]["recall@10"] = 0.0
        self.assertEqual(cochange.aggregate(rows, cochange.IMPACT_METRICS)["all"]["recall@10"], 0.0)

    def test_a_core_that_cannot_start_is_an_error_row(self):
        def predict(sha, seed, variant):
            if sha == "bad":
                raise FileNotFoundError(2, "No such file or directory", "/nope/xmustard-core")
            return {"ranked": [], "depth1": [], "seed_symbols": 0, "seed_symbols_truncated": False}

        rows = [cochange.impact_row(predict, sha, ["pkg/a.go", "pkg/b.go"], classifier(GO), "first_visit")
                for sha in ("good", "bad")]
        self.assertEqual([r["status"] for r in rows], ["ok", "error"])
        self.assertIn("FileNotFoundError", rows[1]["error"])
        self.assertEqual(cochange.aggregate(rows, cochange.IMPACT_METRICS)["all"]["rows"], 1)

        def gone(sub, root, *rest, flags=()):
            raise FileNotFoundError(2, "No such file or directory", "/nope/xmustard-core")

        self.assertIn("probe failed", cochange.weighted_unavailable(gone, "/r", "a.go"))

    def test_aggregates_are_per_language_and_over_all(self):
        rows = [
            {"status": "ok", "language": "go", "m": 1.0},
            {"status": "ok", "language": "rust", "m": 0.0},
            {"status": "skipped", "language": "rust", "m": 1.0},
        ]
        agg = cochange.aggregate(rows, ("m",))
        self.assertEqual(agg["all"], {"rows": 2, "m": 0.5})
        self.assertEqual(agg["go"], {"rows": 1, "m": 1.0})
        self.assertEqual(agg["rust"], {"rows": 1, "m": 0.0})
        self.assertEqual(cochange.aggregate([], ("m",)), {"all": {"rows": 0}})


class PredictorTests(unittest.TestCase):
    CHANGES = {"changed_symbols": [
        {"name": "Widget.render", "kind": "Method", "path": "pkg/a.go", "line": 9, "graph_match": "exact"},
        {"name": "helper", "kind": "Function", "path": "pkg/a.go", "line": 3, "graph_match": "moved"},
        {"name": "helper", "kind": "Function", "path": "pkg/a.go", "line": 30, "graph_match": "exact"},
        {"name": "fresh", "kind": "Function", "path": "pkg/a.go", "line": 40, "graph_match": "none"},
        {"name": "other", "kind": "Function", "path": "pkg/b.go", "line": 1, "graph_match": "exact"},
    ]}

    def test_only_the_seed_files_mapped_symbols_are_walked(self):
        uids, cut = cochange.seed_uids(self.CHANGES, "pkg/a.go")
        self.assertEqual(uids, ["Function:pkg/a.go:helper", "Method:pkg/a.go:Widget.render"])
        self.assertFalse(cut)
        uids, cut = cochange.seed_uids(self.CHANGES, "pkg/a.go", limit=1)
        self.assertEqual(uids, ["Function:pkg/a.go:helper"])
        self.assertTrue(cut)

    def fake_core(self, walks=None, partial=False):
        calls = []

        def call(sub, root, *rest, flags=()):
            calls.append((sub, rest, tuple(flags)))
            if sub == "impact-file":
                return {"found": True, "impacted": [{"path": "pkg/r1.go", "distance": 1},
                                                    {"path": "pkg/r2.go", "distance": 2}]}
            if sub == "changes":
                return self.CHANGES
            w = (walks or {}).get(rest[0], {"by_depth": []})
            return {**w, "partial": partial}

        return call, calls

    def test_prediction_unites_file_referrers_and_the_seed_walks(self):
        walks = {"Function:pkg/a.go:helper": {"by_depth": [
            {"depth": 1, "items": [{"path": "pkg/c.go"}, {"path": "pkg/a.go"}]},
            {"depth": 2, "items": [{"path": "pkg/r1.go"}, {"path": "pkg/d.go"}]}]}}
        call, calls = self.fake_core(walks)
        got = cochange.predict_impact(call, "/r", "abc", "pkg/a.go")
        self.assertEqual(got["ranked"], ["pkg/c.go", "pkg/r1.go", "pkg/d.go", "pkg/r2.go"])
        self.assertEqual(got["depth1"], ["pkg/r1.go"])
        self.assertEqual(calls[0], ("impact-file", ("pkg/a.go", "2"), ()))
        sub, _, flags = calls[1]
        self.assertEqual(sub, "changes")
        self.assertIn("--scope=commit", flags)
        self.assertIn("--head=abc", flags)
        walked = [rest[0] for sub, rest, _ in calls if sub == "impact"]
        self.assertEqual(walked, ["Function:pkg/a.go:helper", "Method:pkg/a.go:Widget.render"])
        for sub, _, flags in calls:
            if sub == "impact":
                self.assertIn("--max-depth=2", flags)

    def test_unmatched_walks_and_cut_changes_are_counted_not_hidden(self):
        walks = {"Function:pkg/a.go:helper": {"targets": [{"uid": "x"}], "by_depth": []}}
        call, _ = self.fake_core(walks)
        got = cochange.predict_impact(call, "/r", "abc", "pkg/a.go")
        self.assertEqual(got["seed_symbols"], 2)
        self.assertEqual(got["seed_walks_unmatched"], 1)  # Widget.render named no target
        self.assertEqual((got["changes_partial"], got["changes_truncated"]), (False, False))

        def cut(sub, root, *rest, flags=()):
            if sub == "changes":
                return {**self.CHANGES, "partial": True, "truncated": True}
            return call(sub, root, *rest, flags=flags)

        got = cochange.predict_impact(cut, "/r", "abc", "pkg/a.go")
        self.assertEqual((got["changes_partial"], got["changes_truncated"]), (True, True))
        row = cochange.impact_row(lambda *a: got, "c", ["pkg/a.go", "pkg/b.go"], classifier(GO), "first_visit")
        self.assertEqual(row["status"], "ok")
        bad = {"status": "error", "seed_symbols": 9, "seed_walks_unmatched": 9}
        self.assertEqual(cochange.degraded([row, row, bad]), {
            "seed_symbols_truncated": 0, "seed_walks": 4, "seed_walks_unmatched": 2,
            "rows_with_unmatched_walks": 2, "changes_partial": 2, "changes_truncated": 2})

    def test_a_walk_that_hit_its_time_budget_is_an_error(self):
        call, _ = self.fake_core(partial=True)
        with self.assertRaises(cochange.CoreError):
            cochange.predict_impact(call, "/r", "abc", "pkg/a.go")

    def test_a_seed_missing_from_the_graph_is_an_error(self):
        def call(sub, root, *rest, flags=()):
            return {"found": False, "impacted": []}

        with self.assertRaises(cochange.CoreError):
            cochange.predict_impact(call, "/r", "abc", "pkg/a.go")

    def test_first_visit_and_weighted_ranking(self):
        refs = [("z.go", 1), ("seed.go", 1), ("y.go", 2)]
        walks = [{"by_depth": [{"depth": 1, "items": [{"path": "b.go", "score": 0.3}]},
                               {"depth": 2, "items": [{"path": "a.go", "score": 0.9},
                                                      {"path": "y.go", "score": 0.1}]}]}]
        self.assertEqual(cochange.rank(refs, walks, "seed.go"), ["b.go", "z.go", "a.go", "y.go"])
        self.assertEqual(cochange.rank(refs, walks, "seed.go", "weighted"),
                         ["a.go", "b.go", "y.go", "z.go"])

    def test_weighted_is_unavailable_until_the_core_ranks_by_score(self):
        def old(sub, root, *rest, flags=()):
            raise cochange.CoreError("impact exited 2: symbolgraph impact: unknown impact flag --order")

        self.assertIn("C-WEIGHTED", cochange.weighted_unavailable(old, "/r", "a.go"))
        self.assertIsNone(cochange.weighted_unavailable(lambda *a, **k: {}, "/r", "a.go"))

    def test_a_core_that_rejects_an_order_value_is_a_probe_failure_not_unlanded(self):
        def rejects(sub, root, *rest, flags=()):
            raise cochange.CoreError("impact exited 2: symbolgraph impact: --order: unknown order score")

        why = cochange.weighted_unavailable(rejects, "/r", "a.go")
        self.assertTrue(why.startswith("probe failed"), why)
        self.assertNotIn("C-WEIGHTED", why)

    def test_the_circular_upper_bound_adds_the_seeds_own_referrers(self):
        def predict(sha, seed, variant):
            return {"ranked": ["pkg/r.go", "pkg/b.go"], "depth1": ["pkg/r.go"], "seed_symbols": 0,
                    "seed_symbols_truncated": False}

        row = cochange.impact_row(predict, "c", ["pkg/a.go", "pkg/b.go"], classifier(GO), "first_visit")
        self.assertEqual(row["precision@10"], 0.5)
        self.assertEqual(row["circular"]["precision@10"], 1.0)


class CompanionTests(unittest.TestCase):
    GRADED = ("graded", ["pkg/a.go", "pkg/b.go", "pkg/c.go"])

    def test_holdout_is_predicted_from_earlier_history_only(self):
        # Both leaks would change the answer: the later commit pairs a predicting file
        # (b) with x, so counting the future ranks x; the graded commit pairs b and c
        # with the held-out a, so counting it before grading makes a a hit. Earlier
        # history never pairs a with anything.
        source = classifier(GO)
        history = [  # newest first, as git log gives it
            commit("later", ["pkg/b.go", "pkg/x.go"]),
            commit("graded", self.GRADED[1]),
            commit("old1", ["pkg/c.go", "pkg/d.go"]),
            commit("old0", ["pkg/b.go", "pkg/d.go"]),
        ]
        out = cochange.run_companions(history, [self.GRADED], source)
        row = out["details"][0]
        self.assertEqual(row["held_out"], "pkg/a.go")
        self.assertEqual(row["top"], ["pkg/d.go"])
        self.assertFalse(row["hit"])
        self.assertEqual((row["recall@5"], row["precision@5"]), (0.0, 0.0))
        self.assertEqual(out["aggregates"]["all"], {"rows": 1, "recall@5": 0.0, "precision@5": 0.0})

    def test_an_earlier_co_change_is_a_hit(self):
        source = classifier(GO)
        history = [
            commit("graded", self.GRADED[1]),
            commit("old2", ["pkg/b.go", "pkg/a.go"]),
            commit("old1", ["pkg/b.go", "pkg/d.go"]),
            commit("old0", ["pkg/b.go"]),
        ]
        row = cochange.run_companions(history, [self.GRADED], source)["details"][0]
        # b was touched 3 times, with a once and with d once: conf 1/3 each, tie on
        # support, then path
        self.assertEqual(row["top"], ["pkg/a.go", "pkg/d.go"])
        self.assertEqual((row["recall@5"], row["precision@5"]), (1.0, 0.5))

    def test_no_history_predicts_nothing_and_scores_zero(self):
        out = cochange.run_companions([commit("g", ["pkg/a.go", "pkg/b.go"])],
                                      [("g", ["pkg/a.go", "pkg/b.go"])], classifier(GO))
        self.assertEqual(out["empty_predictions"], 1)
        self.assertEqual(out["aggregates"]["all"]["recall@5"], 0.0)

    def test_confidence_ranks_before_support(self):
        single = {"r": 4, "s": 1}
        pairs = {"r": {"c1": 2, "c2": 1}, "s": {"c2": 1}}
        self.assertEqual(cochange.predict_companions({"r", "s"}, single, pairs), ["c2", "c1"])


class CoreCompanionTests(unittest.TestCase):
    """The `core` companions variant: the product's own answer, read at the parent."""

    SELECTED = [("c1", ["pkg/a.go", "pkg/b.go", "pkg/c.go"]), ("c2", ["pkg/d.go", "pkg/e.go"])]

    def answers(self, by_commit):
        asked = []

        def call(root, sha, rest):
            asked.append((root, sha, list(rest)))
            ans = by_commit[sha]
            if isinstance(ans, Exception):
                raise ans
            return ans

        return call, asked

    @staticmethod
    def ok(*paths):
        return {"basis": "history", "status": "ok", "candidates": len(paths),
                "companions": [{"path": p, "confidence": 0.9, "support": 3} for p in paths]}

    def test_the_held_out_file_is_graded_against_the_cores_top_five(self):
        call, asked = self.answers({
            # a non-source companion is served, so it takes a slot like any other
            "c1": self.ok("docs/a.md", "pkg/x.go", "pkg/y.go", "pkg/z.go", "go.sum", "pkg/a.go"),
            "c2": self.ok("pkg/x.go", "pkg/d.go"),
        })
        out = cochange.run_core_companions(call, "/r", self.SELECTED, classifier(GO), jobs=1)
        rows = {r["commit"]: r for r in out["details"]}
        # past the top 5: a miss
        self.assertEqual((rows["c1"]["hit"], rows["c1"]["recall@5"], rows["c1"]["precision@5"]), (False, 0.0, 0.0))
        self.assertEqual(rows["c2"]["top"], ["pkg/x.go", "pkg/d.go"])
        self.assertEqual((rows["c2"]["recall@5"], rows["c2"]["precision@5"]), (1.0, 0.5))
        self.assertEqual(out["aggregates"]["all"], {"rows": 2, "recall@5": 0.5, "precision@5": 0.25})
        # the other files are asked, the probe first
        self.assertEqual(asked[0], ("/r", "c1", ["pkg/b.go", "pkg/c.go"]))
        self.assertIn(("/r", "c2", ["pkg/e.go"]), asked)

    def test_a_failed_or_unavailable_answer_is_an_error_row_never_a_zero(self):
        call, _ = self.answers({
            "c1": self.ok("pkg/a.go"),
            "c2": {"basis": "history", "status": "unavailable", "reason": "shallow clone", "companions": []},
        })
        out = cochange.run_core_companions(call, "/r", self.SELECTED, classifier(GO), jobs=2)
        self.assertEqual(out["rows"], {"ok": 1, "error": 1, "skipped": 0})
        self.assertEqual(out["aggregates"]["all"], {"rows": 1, "recall@5": 1.0, "precision@5": 1.0})
        err = [r for r in out["details"] if r["status"] == "error"][0]
        self.assertIn("shallow clone", err["error"])

    def test_a_core_without_companions_reports_the_variant_unavailable(self):
        call, asked = self.answers({"c1": cochange.CoreError("companions exited 2: usage"), "c2": self.ok()})
        out = cochange.run_core_companions(call, "/r", self.SELECTED, classifier(GO), jobs=1)
        self.assertIn("no usable changetrack companions", out["unavailable"])
        self.assertEqual(len(asked), 1)

    def test_the_caller_reads_the_parent_and_opts_into_shallow_fixtures(self):
        with tempfile.TemporaryDirectory() as d:
            core = os.path.join(d, "core")
            with open(core, "w") as f:
                f.write("#!/bin/sh\nprintf '%s\\n' \"$@\" > " + os.path.join(d, "args") +
                        "\necho '{\"status\":\"ok\",\"companions\":[]}'\n")
            os.chmod(core, 0o755)
            ans = cochange.core_companions_caller(core)("/root", "abc", ["x.go", "--y.go"])
            self.assertEqual(ans["status"], "ok")
            with open(os.path.join(d, "args")) as f:
                args = f.read().split("\n")[:-1]
        self.assertEqual(args, ["changetrack", "companions", "--head=abc^", "--allow-shallow", "--",
                                "/root", "x.go", "--y.go"])


def target_report(snapshot="s1", n=300, all_p10=0.2, go_rows=30, go_p10=0.2, circular=0.9,
                  all_rows=40, fingerprint="f1", weighted=None):
    agg = {"all": {"rows": all_rows, "precision@10": all_p10, "recall@10": 0.3, "recall@20": 0.4, "f1@10": 0.25},
           "go": {"rows": go_rows, "precision@10": go_p10, "recall@10": 0.3, "recall@20": 0.4, "f1@10": 0.25}}
    circ = {"all": {"rows": all_rows, "precision@10": circular, "recall@10": circular,
                    "recall@20": circular, "f1@10": circular}}
    rows = {"ok": all_rows, "error": 40 - all_rows, "skipped": 0}
    return {"snapshot": {"commit": snapshot}, "selection": {"n": n, "fingerprint": fingerprint},
            "impact": {"variants": {"first_visit": {"rows": rows, "aggregates": agg, "circular_upper_bound": circ},
                                    "weighted": weighted or {"unavailable": "no order=score"}}},
            "companions": {"rows": {"ok": 40, "error": 0, "skipped": 0},
                           "aggregates": {"all": {"rows": 40, "recall@5": 0.5, "precision@5": 0.1}}}}


def measured_variant(p10=0.2, rows=40):
    return {"rows": {"ok": rows, "error": 40 - rows, "skipped": 0},
            "aggregates": {"all": {"rows": rows, "precision@10": p10, "recall@10": 0.3,
                                   "recall@20": 0.4, "f1@10": 0.25}}}


def run(*targets, modes=("impact", "companions"), variants=("first_visit", "weighted")):
    return {"protocol": {"modes": list(modes), "variants": list(variants)},
            "targets": {f"t{i}" if i else "t": t for i, t in enumerate(targets)}}


class RatchetTests(unittest.TestCase):
    def baseline(self):
        base = {"tolerance": 0.01, "min_rows": 20, "targets": {}, "floors": {}}
        return cochange.raise_floors(base, {"targets": {"t": target_report()}})

    def failed(self, checks):
        return [c["check"] for c in checks if not c["ok"]]

    def test_no_floors_yet_reports_without_gating(self):
        checks = cochange.ratchet({"floors": {}}, {"targets": {"t": target_report()}})
        self.assertEqual(self.failed(checks), [])

    def test_a_drop_beyond_tolerance_fails_and_noise_within_it_passes(self):
        base = self.baseline()
        ok = cochange.ratchet(base, {"targets": {"t": target_report(all_p10=0.195)}})
        self.assertEqual(self.failed(ok), [])
        bad = cochange.ratchet(base, {"targets": {"t": target_report(all_p10=0.18)}})
        self.assertEqual(self.failed(bad), ["impact/first_visit/all precision@10"])

    def test_a_thin_language_is_reported_not_gated_but_all_always_is(self):
        base = self.baseline()
        thin = cochange.ratchet(base, {"targets": {"t": target_report(go_rows=5, go_p10=0.0)}})
        self.assertEqual(self.failed(thin), [])
        thick = cochange.ratchet(base, {"targets": {"t": target_report(go_p10=0.0)}})
        self.assertEqual(self.failed(thick), ["impact/first_visit/go precision@10"])

    def test_the_circular_upper_bound_is_never_gated(self):
        base = self.baseline()
        self.assertNotIn("circular", json.dumps(base))
        checks = cochange.ratchet(base, {"targets": {"t": target_report(circular=0.0)}})
        self.assertEqual(self.failed(checks), [])

    def test_another_snapshot_or_n_is_incomparable(self):
        base = self.baseline()
        for rep in (target_report(snapshot="s2"), target_report(n=100)):
            checks = cochange.ratchet(base, {"targets": {"t": rep}})
            self.assertEqual(self.failed(checks), ["comparable to its baseline"])

    def test_a_target_that_failed_to_measure_fails_the_gate(self):
        checks = cochange.ratchet(self.baseline(), {"targets": {"t": {"error": "fetch failed"}}})
        self.assertEqual(self.failed(checks), ["measured"])

    def test_a_variant_whose_rows_all_failed_fails_on_all(self):
        rep = target_report()
        rep["impact"]["variants"]["first_visit"]["aggregates"] = {"all": {"rows": 0}}
        checks = cochange.ratchet(self.baseline(), {"targets": {"t": rep}})
        self.assertEqual(self.failed(checks), ["impact/first_visit/all rows"])

    def test_the_same_means_over_fewer_graded_rows_fail(self):
        # 30 of 40 predictions became error rows; the 10 survivors keep every mean
        checks = cochange.ratchet(self.baseline(), run(target_report(all_rows=10, go_rows=10)))
        self.assertEqual(self.failed(checks), ["impact/first_visit/all rows"])
        detail = [c["detail"] for c in checks if c["check"] == "impact/first_visit/all rows"][0]
        self.assertIn("30 error rows", detail)
        allowed = {**self.baseline(), "row_tolerance": 30}
        self.assertEqual(self.failed(cochange.ratchet(allowed, run(target_report(all_rows=10, go_rows=10)))), [])
        more = cochange.ratchet(self.baseline(), run(target_report()))
        self.assertIn("impact/first_visit/all rows", [c["check"] for c in more if c["ok"]])

    def test_another_selection_of_commits_is_incomparable(self):
        checks = cochange.ratchet(self.baseline(), run(target_report(fingerprint="f2")))
        self.assertEqual(self.failed(checks), ["comparable to its baseline"])
        self.assertIn("selected commits differ", checks[0]["detail"])

    def test_a_gated_variant_that_stops_being_measured_fails_unless_not_asked_for(self):
        rep = target_report(weighted=measured_variant())
        base = cochange.raise_floors(self.baseline(), run(rep))
        self.assertIn("weighted", base["floors"]["t"]["metrics"]["impact"])
        gone = target_report(weighted={"unavailable": "probe failed: boom"})
        checks = cochange.ratchet(base, run(gone))
        self.assertEqual(self.failed(checks), ["impact/weighted measured"])
        self.assertIn("probe failed: boom", [c["detail"] for c in checks if not c["ok"]][0])
        unasked = target_report()
        del unasked["impact"]["variants"]["weighted"]
        self.assertEqual(self.failed(cochange.ratchet(base, run(unasked, variants=("first_visit",)))), [])
        no_impact = target_report()
        del no_impact["impact"]
        self.assertEqual(self.failed(cochange.ratchet(base, run(no_impact, modes=("companions",)))), [])

    def test_floors_only_move_up_and_a_reset_replaces_them(self):
        base = self.baseline()
        floors = base["floors"]["t"]
        self.assertEqual(floors["snapshot"], "s1")
        self.assertEqual(floors["protocol"], cochange.PROTOCOL)
        self.assertNotIn("weighted", floors["metrics"]["impact"])  # unavailable: no floor
        down = cochange.raise_floors(base, {"targets": {"t": target_report(all_p10=0.1)}})
        self.assertEqual(down["floors"]["t"]["metrics"]["impact"]["first_visit"]["all"]["precision@10"], 0.2)
        up = cochange.raise_floors(base, {"targets": {"t": target_report(all_p10=0.3)}})
        self.assertEqual(up["floors"]["t"]["metrics"]["impact"]["first_visit"]["all"]["precision@10"], 0.3)
        moved = cochange.raise_floors(base, {"targets": {"t": target_report(snapshot="s2", all_p10=0.1)}})
        self.assertEqual(moved["floors"]["t"], floors)  # never silently re-baselined
        reset = cochange.raise_floors(base, {"targets": {"t": target_report(snapshot="s2", all_p10=0.1)}},
                                      reset=True)
        self.assertEqual(reset["floors"]["t"]["snapshot"], "s2")
        self.assertEqual(reset["floors"]["t"]["metrics"]["impact"]["first_visit"]["all"]["precision@10"], 0.1)
        self.assertEqual(base, self.baseline())  # the input is not mutated

    def test_a_reset_that_did_not_measure_every_floored_mode_is_refused(self):
        base = self.baseline()
        self.assertIn("companions", base["floors"]["t"]["metrics"])
        no_companions = target_report(snapshot="s2", all_p10=0.1)
        del no_companions["companions"]
        notes, refused = [], []
        new = cochange.raise_floors(base, run(no_companions, modes=("impact",)), reset=True,
                                    notes=notes, refused=refused)
        self.assertEqual(new["floors"]["t"], base["floors"]["t"])
        self.assertEqual(refused, ["t"])
        self.assertTrue(any("companions/holdout" in n for n in notes), notes)
        # a floored variant that became unavailable is refused the same way
        with_weighted = cochange.raise_floors(base, run(target_report(weighted=measured_variant())))
        gone = target_report(snapshot="s2", weighted={"unavailable": "probe failed: boom"})
        refused = []
        kept = cochange.raise_floors(with_weighted, run(gone), reset=True, refused=refused)
        self.assertEqual(kept["floors"]["t"], with_weighted["floors"]["t"])
        self.assertEqual(refused, ["t"])
        # every floored mode measured cleanly: the reset goes through
        refused = []
        ok = cochange.raise_floors(base, run(target_report(snapshot="s2", all_p10=0.1)), reset=True,
                                   refused=refused)
        self.assertEqual(refused, [])
        self.assertEqual(ok["floors"]["t"]["snapshot"], "s2")
        self.assertIn("companions", ok["floors"]["t"]["metrics"])

    def test_a_reset_from_a_run_with_error_rows_is_refused(self):
        base = self.baseline()
        notes, refused = [], []
        new = cochange.raise_floors(base, run(target_report(snapshot="s2", all_rows=10, go_rows=10)),
                                    reset=True, notes=notes, refused=refused)
        self.assertEqual(new["floors"]["t"], base["floors"]["t"])
        self.assertEqual(refused, ["t"])
        self.assertTrue(any("impact/first_visit (30)" in n for n in notes), notes)

    def test_a_narrow_reset_is_refused_before_anything_is_measured(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "baseline.json")
            base = cochange.load_json(cochange.BASELINE_PATH)
            with open(path, "w") as f:
                json.dump(base, f)
            name = sorted(base["floors"])[0]
            with self.assertRaises(SystemExit) as cm, contextlib.redirect_stderr(io.StringIO()):
                cochange.main(["--baseline", path, "--targets", name, "--modes", "impact",
                               "--reset-baseline", "--core-bin", "/nonexistent/xmustard-core",
                               "--cache", os.path.join(d, "cache")])
            self.assertEqual(cm.exception.code, 2)
            self.assertEqual(cochange.load_json(path), base)
            self.assertFalse(os.path.exists(os.path.join(d, "cache")))

    def test_floors_never_rise_from_a_run_that_graded_fewer_rows(self):
        base = self.baseline()
        notes = []
        short = cochange.raise_floors(base, run(target_report(all_rows=10, all_p10=0.9)), notes=notes)
        self.assertEqual(short["floors"]["t"]["metrics"]["impact"]["first_visit"],
                         base["floors"]["t"]["metrics"]["impact"]["first_visit"])
        self.assertTrue(any("graded 10 rows" in n for n in notes), notes)
        # the holdout graded all its rows, so it is raised as usual (to the same values)
        self.assertEqual(short["floors"]["t"]["metrics"]["companions"], base["floors"]["t"]["metrics"]["companions"])
        other = cochange.raise_floors(base, run(target_report(fingerprint="f2", all_p10=0.9)))
        self.assertEqual(other["floors"]["t"], base["floors"]["t"])
        self.assertEqual(base["floors"]["t"]["selection"], "f1")


class CoreCompanionRatchetTests(unittest.TestCase):
    @staticmethod
    def with_core(recall=0.4, rows=40, unavailable=None):
        rep = target_report()
        if unavailable:
            rep["companions"]["core"] = {"unavailable": unavailable}
        else:
            rep["companions"]["core"] = {
                "rows": {"ok": rows, "error": 40 - rows, "skipped": 0},
                "aggregates": {"all": {"rows": rows, "recall@5": recall, "precision@5": 0.1}}}
        return rep

    def test_the_core_variant_is_floored_gated_and_must_stay_measured(self):
        base = cochange.raise_floors({"tolerance": 0.01, "min_rows": 20, "targets": {}, "floors": {}},
                                     run(self.with_core()))
        self.assertEqual(base["floors"]["t"]["metrics"]["companions"]["core"]["all"]["recall@5"], 0.4)
        self.assertIn("holdout", base["floors"]["t"]["metrics"]["companions"])
        failed = lambda checks: [c["check"] for c in checks if not c["ok"]]  # noqa: E731
        self.assertEqual(failed(cochange.ratchet(base, run(self.with_core()))), [])
        self.assertEqual(failed(cochange.ratchet(base, run(self.with_core(recall=0.3)))),
                         ["companions/core/all recall@5"])
        gone = cochange.ratchet(base, run(self.with_core(unavailable="the core has no usable changetrack companions")))
        self.assertEqual(failed(gone), ["companions/core measured"])
        self.assertIn("no usable changetrack companions", [c["detail"] for c in gone if not c["ok"]][0])
        self.assertEqual(failed(cochange.ratchet(base, run(self.with_core(rows=30)))), ["companions/core/all rows"])

    def test_details_are_stripped_for_the_console(self):
        rep = self.with_core()
        rep["companions"]["core"]["details"] = [{"commit": "c"}]
        rep["companions"]["details"] = [{"commit": "c"}]
        out = cochange.strip_details({"targets": {"t": rep}})
        self.assertNotIn("details", out["targets"]["t"]["companions"])
        self.assertNotIn("details", out["targets"]["t"]["companions"]["core"])


class CheckedInFileTests(unittest.TestCase):
    def test_extension_table_matches_the_language_packs(self):
        lang = os.path.join(HERE, "..", "..", "rust-core", "src", "index", "lang")
        packs = {}
        for path in glob.glob(os.path.join(lang, "*.rs")):
            with open(path) as f:
                text = f.read()
            for name, exts in re.findall(r'name: "([a-z]+)",\s*extensions: &\[([^\]]*)\]', text):
                for e in re.findall(r'"([^"]+)"', exts):
                    packs[e] = name
        self.assertGreater(len(packs), 20)
        self.assertEqual(cochange.EXTENSIONS, packs)

    def test_targets_are_pinned_and_fixtures_carry_enough_history(self):
        base = cochange.load_json(cochange.BASELINE_PATH)
        fixtures = cochange.load_json(cochange.FIXTURES_PATH)
        specs = cochange.target_specs(base, fixtures)
        self.assertIn("xmustard", specs)
        for name, spec in specs.items():
            self.assertRegex(spec["commit"], r"^[0-9a-f]{40}$", name)
            self.assertRegex(spec["tree"], r"^[0-9a-f]{40}$", name)
            if "fixture" in base["targets"][name]:
                self.assertGreaterEqual(spec["history_depth"], 300, name)
        for name, rec in base.get("floors", {}).items():
            self.assertEqual(rec["snapshot"], specs[name]["commit"], name)
            self.assertEqual(rec["protocol"], cochange.PROTOCOL, name)
            self.assertRegex(rec["selection"], r"^[0-9a-f]{64}$", name)
        self.assertGreater(base["min_rows"], 0)
        self.assertGreaterEqual(base["tolerance"], 0)
        self.assertGreaterEqual(base["row_tolerance"], 0)

    def test_unknown_targets_are_refused(self):
        base = cochange.load_json(cochange.BASELINE_PATH)
        fixtures = cochange.load_json(cochange.FIXTURES_PATH)
        with self.assertRaises(cochange.HarnessError):
            cochange.target_specs(base, fixtures, ["nope"])
        self.assertEqual(list(cochange.target_specs(copy.deepcopy(base), fixtures, ["xmustard"])),
                         ["xmustard"])


if __name__ == "__main__":
    unittest.main()
