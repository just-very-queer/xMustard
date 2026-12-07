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
        # expected marker; a case with neither would let a marker drift pass silently
        for case in load_cases()["cases"]:
            self.assertIsNotNone(editloc_gold.expected_marker(case), f"{case['id']} pins no marker")

    def test_top_k_ladder_is_ascending(self):
        self.assertEqual(list(editloc_gold.TOP_K), sorted(editloc_gold.TOP_K))
        self.assertEqual(editloc_gold.TOP_K[0], 1)


if __name__ == "__main__":
    unittest.main()
