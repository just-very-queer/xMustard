// SPDX-License-Identifier: MIT
// Copyright (c) 2026 Tirth Kanani
// Copyright (c) 2026 xMustard contributors
//
// The relation weights, the per-hop decay and the score floor are translated from
// code-review-graph (https://github.com/tirth8205/code-review-graph), at upstream commit
// 6b12d11 (2026-09-18): code_review_graph/constants.py (IMPACT_EDGE_WEIGHTS,
// IMPACT_DEFAULT_EDGE_WEIGHT, IMPACT_DEPTH_DECAY, IMPACT_SCORE_FLOOR and the rule that
// CONTAINS is never traversed toward dependents) and code_review_graph/graph.py
// (get_impact_radius's per-hop score, parent score × weight × decay, with a floor); see
// NOTICE and third_party/code-review-graph/LICENSE. Changes made by xMustard
// contributors: upstream's relationship names are mapped onto xMustard's relation types
// and lexical edge kinds (INHERITS → EXTENDS and `inherits`, REFERENCES and DEPENDS_ON →
// USES, ACCESSES and `references`, IMPORTS_FROM → IMPORTS and `imports`, TESTED_BY →
// the lexical `tests` kind, CONTAINS → HAS_METHOD and HAS_PROPERTY); each hop is also
// multiplied by the edge's own resolver confidence; the constants are fixed, not read
// from the environment; the walk that applies them is level-synchronous with no
// re-entry (rust-core/src/index/impact.rs) instead of upstream's best-score relaxation;
// and the floor zeroes a score instead of pruning the node, so the score ranks a
// dependent without changing which dependents an answer lists. The break kinds are
// xMustard's own.

//! Relation-aware impact scoring (C-WEIGHTED): how strongly a dependent is coupled to
//! the target, as a score in [0, 1] the walk keeps per node.
//!
//! A seed scores 1. A node reached at depth d scores the maximum, over every admitted
//! edge from a node at depth d - 1, of
//! `parent score × edge confidence × relation weight × DECAY`, and a score below
//! [`FLOOR`] is 0 (the node is still listed: the floor ranks, it never prunes).

use super::impact::Direction;

/// Each hop multiplies the score by this (upstream's IMPACT_DEPTH_DECAY).
pub const DECAY: f64 = 0.6;

/// A score below this is 0 (upstream's IMPACT_SCORE_FLOOR). A plain call chain of
/// confidence-1 edges falls under it at its sixth hop: 0.6^6 ≈ 0.047.
pub const FLOOR: f64 = 0.05;

/// The weight of a kind no row of [`WEIGHTS`] names (upstream's
/// IMPACT_DEFAULT_EDGE_WEIGHT).
pub const DEFAULT_WEIGHT: f64 = 0.5;

/// What breaks in a dependent when the target changes, by the kind of the edge that
/// reached it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
#[non_exhaustive]
pub enum BreakKind {
    /// It calls the target.
    Call,
    /// It extends, implements or declares it as a member.
    Type,
    /// It imports it.
    Import,
    /// It uses or accesses it otherwise.
    Use,
}

impl BreakKind {
    pub fn as_str(self) -> &'static str {
        match self {
            BreakKind::Call => "call",
            BreakKind::Type => "type",
            BreakKind::Import => "import",
            BreakKind::Use => "use",
        }
    }

    /// The kind's bit in a set of break kinds.
    pub fn bit(self) -> u8 {
        1 << (self as u8)
    }
}

/// One edge kind (a typed relation or a lexical `structure` kind): its weight and what
/// it breaks.
struct Row {
    kind: &'static str,
    weight: f64,
    breaks: BreakKind,
}

/// The weight table. HAS_METHOD and HAS_PROPERTY stand for upstream's CONTAINS: a
/// member's container is not its dependent, so [`weight`] gives them 0 upstream.
const WEIGHTS: &[Row] = &[
    row("CALLS", 1.0, BreakKind::Call),
    row("EXTENDS", 0.9, BreakKind::Type),
    row("IMPLEMENTS", 0.9, BreakKind::Type),
    row("USES", 0.6, BreakKind::Use),
    row("ACCESSES", 0.6, BreakKind::Use),
    row("IMPORTS", 0.5, BreakKind::Import),
    row("HAS_METHOD", 0.3, BreakKind::Type),
    row("HAS_PROPERTY", 0.3, BreakKind::Type),
    // the lexical kinds (impact::LEXICAL_RELATIONS)
    row("calls", 1.0, BreakKind::Call),
    row("inherits", 0.9, BreakKind::Type),
    row("tests", 0.7, BreakKind::Call),
    row("references", 0.6, BreakKind::Use),
    row("imports", 0.5, BreakKind::Import),
];

const fn row(kind: &'static str, weight: f64, breaks: BreakKind) -> Row {
    Row {
        kind,
        weight,
        breaks,
    }
}

fn lookup(kind: &str) -> Option<&'static Row> {
    WEIGHTS.iter().find(|r| r.kind == kind)
}

/// The weight of an edge of `kind` walked in `dir`.
pub fn weight(kind: &str, dir: Direction) -> f64 {
    match (kind, dir) {
        ("HAS_METHOD" | "HAS_PROPERTY", Direction::Upstream) => 0.0,
        _ => lookup(kind).map_or(DEFAULT_WEIGHT, |r| r.weight),
    }
}

/// What an edge of `kind` breaks; `use` for a kind the table does not name.
pub fn break_kind(kind: &str) -> BreakKind {
    lookup(kind).map_or(BreakKind::Use, |r| r.breaks)
}

/// The score one hop from a parent scoring `parent` over an edge of confidence
/// `confidence` and `kind`, walked in `dir`: 0 under the floor.
pub fn hop(parent: f64, confidence: f64, kind: &str, dir: Direction) -> f64 {
    let s = parent * confidence * weight(kind, dir) * DECAY;
    if s < FLOOR { 0.0 } else { s }
}

/// A score as an answer reports it: four decimal places.
pub fn reported(score: f64) -> f64 {
    (score * 10_000.0).round() / 10_000.0
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn weights_follow_the_relation_and_the_direction() {
        let up = Direction::Upstream;
        assert_eq!(weight("CALLS", up), 1.0);
        assert_eq!(weight("EXTENDS", up), 0.9);
        assert_eq!(weight("IMPLEMENTS", up), 0.9);
        assert_eq!(weight("USES", up), 0.6);
        assert_eq!(weight("ACCESSES", up), 0.6);
        assert_eq!(weight("IMPORTS", up), 0.5);
        assert_eq!(weight("HAS_METHOD", up), 0.0, "a container is no dependent");
        assert_eq!(weight("HAS_PROPERTY", Direction::Downstream), 0.3);
        assert_eq!(weight("tests", up), 0.7);
        assert_eq!(weight("returns", up), DEFAULT_WEIGHT);
    }

    #[test]
    fn break_kinds_cover_every_walked_kind() {
        for (kind, want) in [
            ("CALLS", "call"),
            ("calls", "call"),
            ("tests", "call"),
            ("EXTENDS", "type"),
            ("inherits", "type"),
            ("HAS_METHOD", "type"),
            ("IMPORTS", "import"),
            ("imports", "import"),
            ("USES", "use"),
            ("ACCESSES", "use"),
            ("references", "use"),
        ] {
            assert_eq!(break_kind(kind).as_str(), want, "{kind}");
        }
        let bits: Vec<u8> = [
            BreakKind::Call,
            BreakKind::Type,
            BreakKind::Import,
            BreakKind::Use,
        ]
        .map(BreakKind::bit)
        .to_vec();
        assert_eq!(bits, [1, 2, 4, 8]);
    }

    /// The floor zeroes a confidence-1 call chain at its sixth hop, and a zero stays
    /// zero.
    #[test]
    fn the_floor_zeroes_the_sixth_hop_of_a_call_chain() {
        let mut s = 1.0;
        let mut scores = Vec::new();
        for _ in 0..7 {
            s = hop(s, 1.0, "CALLS", Direction::Upstream);
            scores.push(reported(s));
        }
        assert_eq!(scores, [0.6, 0.36, 0.216, 0.1296, 0.0778, 0.0, 0.0]);
    }
}
