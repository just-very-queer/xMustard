"""Unit tests for the WS-N30 lane metrics in scripts/bench/retrieval_gate.py.

Stdlib only, no binaries and no network:

    python3 -m unittest discover -s scripts/bench -p 'test_*.py'

The expected numbers are worked out by hand here and in
api-go/cmd/xmustard-eval/gold_test.go, so the Python gate and the Go report are held to
the same arithmetic rather than to each other.
"""

import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import retrieval_gate as gate  # noqa: E402


class AucCoverageTest(unittest.TestCase):
    def test_perfect_ranking_scores_one(self):
        # both items delivered by the first result: coverage 1.0 at every step -> 1.0
        self.assertEqual(gate.auc_coverage([0, 0], 2, 2), 1.0)
        # the second item only on the second delivery: 0.5 then 1.0 -> 0.75
        self.assertEqual(gate.auc_coverage([0, 1], 2, 2), 0.75)

    def test_by_hand_two_items_four_deliveries(self):
        # first hit at 0-based rank 1, second at rank 2. Coverage after each of 4
        # deliveries: 0, 0.5, 1.0, 1.0 -> mean 2.5/4 = 0.625, the same figure as the Go
        # test (which uses the identical arithmetic).
        self.assertEqual(gate.auc_coverage([1, 2], 2, 4), 0.625)
        # the x axis is the deliveries that happened: two items hit by one delivery is
        # 1.0 even though there are two items (not diluted by the gold count).
        self.assertEqual(gate.auc_coverage([0, 0], 2, 1), 1.0)

    def test_last_item_only(self):
        # only the second item, on the last of four deliveries: one item covered at step
        # 4 -> 0.5/4 = 0.125
        self.assertEqual(gate.auc_coverage([3], 2, 4), 0.125)

    def test_shared_rank_counts_every_item(self):
        # ten gold files all first hit at rank 0 (one query each): every item is found
        # on the first delivery, so the gate's 10/10 pass must score 1.0, not 1/10.
        self.assertEqual(gate.auc_coverage([0] * 10, 10, 10), 1.0)
        # six items all found only at rank 5 of 6: coverage 0,0,0,0,0,1 -> mean 1/6.
        self.assertEqual(gate.auc_coverage([5] * 6, 6, 6), round(1 / 6, 6))

    def test_split_ranks_below_perfect(self):
        # five items at rank 0 and five at rank 1 of ten deliveries: coverage after the
        # first delivery is 0.5, then 1.0 for the other nine -> (0.5 + 9)/10 = 0.95.
        # Before the WS-N30 review this scored 1.0 after a clamp against a one-item-per-
        # step curve; normalising against the all-at-rank-0 curve (1.0) removes the clamp.
        self.assertEqual(gate.auc_coverage([0] * 5 + [1] * 5, 10, 10), 0.95)
        # a genuinely worse ordering still scores far below 1: ten items, one found by
        # delivery 1 and nine only by delivery 10 -> coverage 0.1 for nine steps, then
        # 1.0: (9 * 0.1 + 1.0)/10 = 0.19.
        self.assertEqual(gate.auc_coverage([0] + [9] * 9, 10, 10), 0.19)

    def test_nothing_ranked_is_none(self):
        self.assertIsNone(gate.auc_coverage([], 2, 4))
        self.assertIsNone(gate.auc_coverage([0], 0, 4))


class LaneScoresTest(unittest.TestCase):
    def test_by_hand(self):
        spec = {
            "queries": [
                {"id": "q1", "kind": "search", "gold": {"path": "a.go", "span": [1, 2]}},
                {"id": "q2", "kind": "search", "gold": {"path": "b.go", "span": [3, 4]}},
                {"id": "c1", "kind": "contradiction", "gold": {"path": "a.go", "span": [1, 2]}},
            ]
        }
        hits = {
            "q1": [{"path": "x.go"}, {"path": "a.go", "line": 1}, {"path": "a.go", "line": 1}],
            "q2": [{"path": "b.go", "line": 3}],
        }
        got = gate.lane_scores(spec, hits)
        # two search (query, item) pairs; q1's gold is first hit at rank 1, q2's at rank 0
        # -> ranks [1, 0], AUC = mean(0.5, 1.0) = 0.75. A second hit on q1's gold does
        # not change its rank.
        self.assertEqual(got["gold_items"], 2)
        self.assertEqual(got["auc_coverage"], 0.75)
        # Redundancy is recorded, not gated: one run per query makes it a constant 0,
        # and the pass result carries the field (with its note) for a future shape.
        self.assertEqual(got["redundancy"], 0.0)
        self.assertIn("redundancy_note", got)

    def test_no_items_still_reports_redundancy(self):
        # a pass with no search query records the field too, not only when items exist.
        got = gate.lane_scores({"queries": []}, {})
        self.assertEqual(got["gold_items"], 0)
        self.assertIsNone(got["auc_coverage"])
        self.assertEqual(got["redundancy"], 0.0)
        self.assertIn("redundancy_note", got)

    def test_shared_path_across_queries_is_two_items(self):
        # the same path is gold for two queries: that is two items, ranked independently.
        spec = {"queries": [
            {"id": "q1", "kind": "search", "gold": {"path": "a.go", "span": [1, 2]}},
            {"id": "q2", "kind": "search", "gold": {"path": "a.go", "span": [5, 6]}},
        ]}
        hits = {"q1": [{"path": "a.go", "line": 1}], "q2": [{"path": "y.go", "line": 1}, {"path": "a.go", "line": 5}]}
        got = gate.lane_scores(spec, hits)
        self.assertEqual(got["gold_items"], 2)
        # ranks [0, 1] -> mean(1.0, 0.5) = 0.75
        self.assertEqual(got["auc_coverage"], 0.75)

    def test_span_must_match_to_rank(self):
        # a hit on the gold path outside the gold span is not a hit on the item: the item
        # is never ranked and AUC is n/a.
        spec = {"queries": [{"id": "q", "kind": "search", "gold": {"path": "a.go", "span": [5, 6]}}]}
        got = gate.lane_scores(spec, {"q": [{"path": "a.go", "line": 1}, {"path": "a.go", "line": 2}]})
        self.assertEqual(got["gold_items"], 1)
        self.assertIsNone(got["auc_coverage"])

    def test_non_search_queries_are_not_items(self):
        spec = {"queries": [
            {"id": "q", "kind": "search", "gold": {"path": "a.go", "span": [1, 2]}},
            {"id": "c", "kind": "contradiction", "gold": {"path": "a.go", "span": [1, 2]}},
        ]}
        got = gate.lane_scores(spec, {"q": [{"path": "a.go", "line": 1}]})
        self.assertEqual(got["gold_items"], 1)
        self.assertEqual(got["auc_coverage"], 1.0)


if __name__ == "__main__":
    unittest.main()
