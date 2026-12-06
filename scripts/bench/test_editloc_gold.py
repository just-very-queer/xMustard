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

    def test_top_k_ladder_is_ascending(self):
        self.assertEqual(list(editloc_gold.TOP_K), sorted(editloc_gold.TOP_K))
        self.assertEqual(editloc_gold.TOP_K[0], 1)


if __name__ == "__main__":
    unittest.main()
