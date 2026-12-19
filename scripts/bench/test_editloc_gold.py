"""Contracts of the edit-location gold measurement (WS-N18).

The script itself needs a built core and a scratch repository, so it is run by
`make bench-editloc`; these tests pin the parts that must not drift: the checked-in gold
is well formed, every case names a path that exists in the fixture, gold spans are
in-bounds, and the coverage/precision arithmetic is what the score reports.
"""

import json
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import editloc_gold  # noqa: E402


def load_cases():
    with open(os.path.join(HERE, "editloc-gold", "cases.json")) as f:
        return json.load(f)


class EditLocGoldCaseTests(unittest.TestCase):
    def test_cases_are_well_formed(self):
        spec = load_cases()
        self.assertIn("coverage_min", spec)
        self.assertTrue(0 < spec["coverage_min"] <= 1)
        ids = set()
        for case in spec["cases"]:
            self.assertNotIn(case["id"], ids, "duplicate case id")
            ids.add(case["id"])
            self.assertTrue(case["issue_text"].strip())
            gold = case["gold"]
            lo, hi = gold["lines"]
            self.assertLessEqual(lo, hi)
            path = os.path.join(HERE, "gold", "repo", gold["path"])
            self.assertTrue(os.path.isfile(path), f"gold path missing: {path}")
            with open(path) as f:
                lines = f.readlines()
            self.assertLessEqual(hi, len(lines), f"{case['id']}: gold span past the file")
            for touched in case.get("touched_files") or [gold["path"]]:
                self.assertTrue(
                    os.path.isfile(os.path.join(HERE, "gold", "repo", touched)),
                    f"{case['id']}: touched file missing: {touched}",
                )

    def test_covered_requires_the_path_and_an_intersecting_span(self):
        gold = {"path": "a.go", "lines": [10, 14]}
        self.assertTrue(editloc_gold.covered({"path": "a.go", "line_span": [12, 12]}, gold))
        self.assertTrue(editloc_gold.covered({"path": "a.go", "line_span": [1, 10]}, gold))
        self.assertTrue(editloc_gold.covered({"path": "a.go", "line_span": [14, 40]}, gold))
        self.assertFalse(editloc_gold.covered({"path": "a.go", "line_span": [15, 40]}, gold))
        self.assertFalse(editloc_gold.covered({"path": "a.go", "line_span": [1, 9]}, gold))
        self.assertFalse(editloc_gold.covered({"path": "b.go", "line_span": [10, 14]}, gold))

    def test_score_counts_coverage_and_precision_at_k(self):
        case = {"gold": {"path": "a.go", "lines": [10, 14]}, "touched_files": ["a.go"]}
        body = {
            "candidates": [
                {"path": "a.go", "line_span": [10, 14]},
                {"path": "b.go", "line_span": [1, 2]},
                {"path": "a.go", "line_span": [30, 40]},
            ]
        }
        hits, precise, listed = editloc_gold.score(case, body, 2)
        self.assertEqual((hits, precise, listed), (1, 1, 2))
        hits, precise, listed = editloc_gold.score(case, body, 3)
        # the third candidate is on the gold path but misses the span, so it is precise
        # (same file) yet not a coverage hit
        self.assertEqual((hits, precise, listed), (1, 2, 3))

    def test_precision_is_null_when_nothing_is_listed(self):
        # an empty answer has not been precise: it must not read as 1.0
        self.assertIsNone(editloc_gold.precision_of(0, 0))
        self.assertEqual(editloc_gold.precision_of(1, 2), 0.5)

    def test_expected_marker_reads_the_pinned_flag(self):
        self.assertEqual(editloc_gold.expected_marker({"id": "a", "expect_exact": True}), "exact")
        self.assertEqual(editloc_gold.expected_marker({"id": "b", "expect_lower_bound": True}), "lower_bound")
        self.assertIsNone(editloc_gold.expected_marker({"id": "c"}))
        with self.assertRaises(ValueError):
            editloc_gold.expected_marker({"id": "d", "expect_exact": True, "expect_lower_bound": True})

    def test_every_case_pins_a_marker(self):
        # the ladder's exact/lower_bound split is only pinned if each case names its
        # expected marker; a case with neither would let a marker drift pass silently.
        # A task-stage case answers through mode=task, which carries no such marker.
        for case in load_cases()["cases"]:
            if editloc_gold.stage_of(case) == editloc_gold.STAGE_TASK:
                self.assertIsNone(editloc_gold.expected_marker(case), f"{case['id']} is a task case")
                continue
            self.assertIsNotNone(editloc_gold.expected_marker(case), f"{case['id']} pins no marker")

    def test_stages_split_the_gold(self):
        # C-FRAMES.1: the traceback cases are task-stage cases with their own floor; the
        # edit-location cases stay the ten the coverage_min floor was measured on
        spec = load_cases()
        stages = [editloc_gold.stage_of(c) for c in spec["cases"]]
        self.assertEqual(stages.count(editloc_gold.STAGE_EDITLOC), 10)
        self.assertGreaterEqual(stages.count(editloc_gold.STAGE_TASK), 5)
        # at least five of them paste a real stack trace, not a compiler location
        inputs = [editloc_gold.input_of(c) for c in spec["cases"] if editloc_gold.stage_of(c) == editloc_gold.STAGE_TASK]
        self.assertGreaterEqual(inputs.count(editloc_gold.INPUT_TRACEBACK), 5)
        self.assertIn(editloc_gold.INPUT_COMPILER, inputs)
        # C-FRAMES.2: every edit-location case's own wording is also a task-stage issue
        # case with the same gold, so mode=task's fused lanes are measured on prose
        issues = {c["issue_text"]: c for c in spec["cases"] if editloc_gold.stage_of(c) == editloc_gold.STAGE_TASK
                  and editloc_gold.input_of(c) == editloc_gold.INPUT_ISSUE}
        for c in spec["cases"]:
            if editloc_gold.stage_of(c) == editloc_gold.STAGE_EDITLOC:
                self.assertIn(c["issue_text"], issues, f"{c['id']} has no issue-input task case")
                self.assertEqual(issues[c["issue_text"]]["gold"], c["gold"], c["id"])
        self.assertTrue(0 <= spec["issue_coverage_min"] <= 1)
        # at least one issue case is graded through a lane other than editloc, so the
        # issue ladder measures the fusion and not only the stage it contains
        vias = {editloc_gold.via_lane_of(c) for c in spec["cases"] if editloc_gold.stage_of(c) == editloc_gold.STAGE_TASK}
        self.assertTrue(vias & {"identifier", "concept"}, vias)
        with self.assertRaises(ValueError):
            editloc_gold.via_lane_of({"id": "x", "stage": "task", "input": "issue", "via_lane": "nope"})
        with self.assertRaises(ValueError):
            editloc_gold.via_lane_of({"id": "x", "stage": "task", "via_lane": "concept"})
        with self.assertRaises(ValueError):
            editloc_gold.input_of({"id": "x", "input": "nope"})
        self.assertTrue(0 < spec["task_coverage_min"] <= 1)
        # the traceback-only floor is enforced on its own (the Wave 1 target), so more
        # compiler cases can never carry a failing traceback lane past the combined floor
        self.assertTrue(0.8 <= spec["traceback_coverage_min"] <= 1)
        with self.assertRaises(ValueError):
            editloc_gold.stage_of({"id": "x", "stage": "nope"})
        for case in spec["cases"]:
            if editloc_gold.stage_of(case) == editloc_gold.STAGE_TASK:
                # a traceback case must fit mode=task's query bound (TaskMaxQueryBytes)
                self.assertLessEqual(len(case["issue_text"].encode()), 16 << 10, case["id"])

    def test_task_body_maps_ranges_to_candidates(self):
        answer = {"ranges": [
            {"kind": "symbol", "path": "a.go", "lines": [10, 14], "name": "F", "lanes": ["frame"]},
            {"kind": "file", "path": "b.go"},
        ]}
        body = editloc_gold.task_body(answer)
        self.assertEqual(body["total"], 2)
        self.assertEqual(body["candidates"][0]["line_span"], [10, 14])
        # a range without lines spans nothing, so it can be precise but never covers
        self.assertEqual(body["candidates"][1]["line_span"], [0, 0])
        case = {"gold": {"path": "a.go", "lines": [12, 12]}, "touched_files": ["a.go"]}
        self.assertEqual(editloc_gold.score(case, body, 1), (1, 1, 1))
        self.assertEqual(editloc_gold.task_body(None), {"candidates": [], "total": 0})

    def test_task_gold_spans_match_the_fixture(self):
        # C-FRAMES.1: each task case's gold span is a whole definition in the fixture
        # (it opens on its doc comment or its declaration and closes on its brace), and
        # the issue text names a location of the gold file inside that span, so the
        # frame lane's answer is graded against the code the trace points into
        import re

        for case in load_cases()["cases"]:
            if editloc_gold.stage_of(case) != editloc_gold.STAGE_TASK or editloc_gold.input_of(case) == editloc_gold.INPUT_ISSUE:
                # an issue case is the edit-location case's prose, graded on its gold
                continue
            gold = case["gold"]
            lo, hi = gold["lines"]
            with open(os.path.join(HERE, "gold", "repo", gold["path"])) as f:
                lines = f.read().splitlines()
            first, last = lines[lo - 1].strip(), lines[hi - 1].strip()
            self.assertTrue(first.startswith("//") or re.match(r"(pub )?(fn|func|impl|export (async )?function|class|def) ", first),
                            f"{case['id']}: the span opens on {first!r}, not a definition or its doc comment")
            self.assertEqual(last, "}", f"{case['id']}: the span closes on {last!r}, not the definition's brace")
            if lo > 1:
                self.assertFalse(lines[lo - 2].strip().startswith("//"),
                                 f"{case['id']}: the span starts inside a doc comment")
            named = [int(n) for n in re.findall(r"(?:^|[/\s(])" + re.escape(gold["path"]) + r":(\d+)", case["issue_text"])]
            self.assertTrue(any(lo <= n <= hi for n in named),
                            f"{case['id']}: the issue names {gold['path']} at {named}, none inside {gold['lines']}")

    def test_frame_lane_body_counts_only_frame_ranges(self):
        # the traceback floor is the frame lane's: a concept range on the gold file keeps
        # its position but cannot cover, and a frame range still covers at its own rank
        body = editloc_gold.task_body({"ranges": [
            {"kind": "symbol", "path": "a.go", "lines": [10, 14], "name": "F", "lanes": ["concept"]},
            {"kind": "symbol", "path": "a.go", "lines": [10, 14], "name": "F", "lanes": ["frame"]},
        ]})
        case = {"gold": {"path": "a.go", "lines": [12, 12]}, "touched_files": ["a.go"]}
        self.assertEqual(editloc_gold.score(case, body, 1)[0], 1)
        framed = editloc_gold.frame_lane_body(body)
        self.assertEqual(editloc_gold.score(case, framed, 1), (0, 0, 1))
        self.assertEqual(editloc_gold.score(case, framed, 3)[0], 1)

    def test_top_k_ladder_is_ascending(self):
        self.assertEqual(list(editloc_gold.TOP_K), sorted(editloc_gold.TOP_K))
        self.assertEqual(editloc_gold.TOP_K[0], 1)

    def test_lane_body_keeps_positions_and_covers_only_through_the_lane(self):
        body = {"candidates": [
            {"path": "a.go", "line_span": [1, 5], "lanes": ["editloc"]},
            {"path": "a.go", "line_span": [1, 5], "lanes": ["identifier", "editloc"]},
        ]}
        graded = editloc_gold.lane_body(body, "identifier")
        case = {"gold": {"path": "a.go", "lines": [1, 5]}}
        self.assertEqual(editloc_gold.score(case, graded, 1)[0], 0)
        self.assertEqual(editloc_gold.score(case, graded, 2)[0], 1)


if __name__ == "__main__":
    unittest.main()
