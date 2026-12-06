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
        # two items first, in order
        self.assertEqual(gate.auc_coverage([0, 1], 2, 2), 1.0)

    def test_by_hand_two_items_four_deliveries(self):
        # first hit at 0-based rank 1, second at rank 2. Coverage curve after each of 4
        # deliveries: 0, 0.5, 1.0, 1.0 -> area 2.5/4. Best: 0.5, 1, 1, 1 -> 3.5/4.
        # 2.5/3.5 = 0.714286, the same figure as the Go test.
        self.assertEqual(gate.auc_coverage([1, 2], 2, 4), 0.714286)

    def test_last_item_only(self):
        # only the second item, on the last of four deliveries: 0.5/3.5 = 0.142857
        self.assertEqual(gate.auc_coverage([3], 2, 4), 0.142857)

    def test_shared_rank_counts_every_item(self):
        # ten gold files all first hit at rank 0 (one query each): every item is found
        # on the first delivery, so the gate's 10/10 pass must score 1.0, not 1/10.
        self.assertEqual(gate.auc_coverage([0] * 10, 10, 10), 1.0)
        # six items all found only at rank 5 of 6: coverage 0,0,0,0,0,1 -> 1/6; best
        # 7/12 -> 2/7.
        self.assertEqual(gate.auc_coverage([5] * 6, 6, 6), 0.285714)

    def test_nothing_ranked_is_none(self):
        self.assertIsNone(gate.auc_coverage([], 2, 4))
        self.assertIsNone(gate.auc_coverage([0], 0, 4))


class RedundancyTest(unittest.TestCase):
    def test_by_hand(self):
        # two gold paths delivered: a once, b three times -> b is redundant, 1/2
        self.assertEqual(gate.redundancy({}, {"a": 1, "b": 3}), 0.5)
        # each delivered once -> 0
        self.assertEqual(gate.redundancy({}, {"a": 1, "b": 1}), 0.0)
        # nothing delivered -> n/a, not 0
        self.assertIsNone(gate.redundancy({}, {"a": 0}))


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
            "q1": [{"path": "x.go"}, {"path": "a.go"}, {"path": "a.go"}],
            "q2": [{"path": "b.go"}],
        }
        got = gate.lane_scores(spec, hits)
        # two gold paths; q1's first hit is at rank 1, q2's at rank 0 -> ranks [1, 0]
        # sorted by construction of auc (order-independent). delivered: a twice, b once.
        self.assertEqual(got["gold_paths"], 2)
        self.assertEqual(got["redundancy"], 0.5)
        self.assertEqual(got["auc_coverage"], gate.auc_coverage([1, 0], 2, 2))

    def test_gold_path_hit_order_is_not_the_issue(self):
        # a query that hits its gold path twice does not make the path redundant unless
        # the pass delivered it twice overall; the share is over gold paths.
        spec = {"queries": [{"id": "q", "kind": "search", "gold": {"path": "a.go", "span": [1, 2]}}]}
        got = gate.lane_scores(spec, {"q": [{"path": "a.go"}, {"path": "a.go"}]})
        self.assertEqual(got["gold_paths"], 1)
        self.assertEqual(got["redundancy"], 1.0)


if __name__ == "__main__":
    unittest.main()
