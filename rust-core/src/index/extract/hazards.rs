// SPDX-License-Identifier: Apache-2.0
// Copyright CocoIndex and the CocoIndex contributors
// Copyright (c) 2026 xMustard contributors
//
// The shallow-error trust rule is translated from CocoIndex
// (https://github.com/cocoindex-io/cocoindex), rust/code_ast/src/hazards.rs
// (`scan_tree_hazards`, `SHALLOW_ERROR_MAX_DEPTH`, `SHALLOW_ERROR_MIN_BYTES`), at
// upstream commit 90b043b (2026-10-03); see NOTICE and third_party/cocoindex/LICENSE.
// This file remains under the Apache License, Version 2.0. Changes made by xMustard
// contributors: the deep-subtree spans (`deep_spans`, `MAX_TREE_DEPTH`) are dropped, so
// the result is one verdict rather than a struct; the walk descends only into subtrees
// that hold an error and never below the shallow depth, instead of the whole tree; and a
// MISSING node at the shallow depth is unfit whatever its size (upstream ignores
// zero-width ones), and so is an ERROR node of any size directly under the root, because
// in a window of a segmented parse they are the marks of a cut inside a construct: the
// construct the window cuts off ends in a missing closing token, and the window that
// starts inside one leaves its closing token stray at the top level.

//! Whether one window's syntax tree can be trusted (G-SEGPARSE): a window of a
//! segmented parse whose tree fails this check is extracted lexically for its byte
//! range instead.

use tree_sitter::Node;

/// Deepest level (the root is 0) at which an error reshapes the tree's skeleton.
const SHALLOW_ERROR_MAX_DEPTH: usize = 3;

/// Smallest ERROR node at that depth that marks the tree unfit. Upstream calibrated it
/// on the llvm and spark corpora: damaged files show errors of 17 bytes or more at depth
/// 3 or less, while healthy files, even with thousands of deep error bytes, have at most
/// 1 byte of shallow error.
const SHALLOW_ERROR_MIN_BYTES: usize = 8;

/// A sizeable ERROR node or any MISSING node near the top of the tree, or any ERROR
/// node directly under the root: error recovery reshaped the window's top structure (a
/// declaration truncated, its members leaking out as siblings, a stray closing token),
/// so no fact derived from the tree can be trusted. Deep errors are local hiccups the
/// extractors tolerate, as a whole-file parse does.
pub(crate) fn unfit(root: Node<'_>) -> bool {
    if root.is_error() {
        return true;
    }
    if !root.has_error() {
        return false;
    }
    let mut cursor = root.walk();
    let mut depth = 0usize;
    loop {
        let node = cursor.node();
        if node.is_missing()
            || (node.is_error()
                && (depth == 1 || node.end_byte() - node.start_byte() >= SHALLOW_ERROR_MIN_BYTES))
        {
            return true;
        }
        // only subtrees holding an error can hold one at the shallow depth
        if depth < SHALLOW_ERROR_MAX_DEPTH && node.has_error() && cursor.goto_first_child() {
            depth += 1;
            continue;
        }
        loop {
            if cursor.goto_next_sibling() {
                break;
            }
            if depth == 0 || !cursor.goto_parent() {
                return false;
            }
            depth -= 1;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tree_sitter::Parser;

    fn parse(src: &str) -> tree_sitter::Tree {
        let mut p = Parser::new();
        p.set_language(&tree_sitter_rust::LANGUAGE.into()).unwrap();
        p.parse(src, None).unwrap()
    }

    #[test]
    fn healthy_and_deep_errors_are_fit_shallow_ones_are_not() {
        assert!(!unfit(
            parse("fn a() {}\nfn b() { let x = 1; }\n").root_node()
        ));
        // a stray token deep in a body: a local hiccup
        let deep = parse("fn a() { if x { if y { let z = (1 +); } } }\n");
        assert!(deep.root_node().has_error());
        assert!(!unfit(deep.root_node()));
        // the tail of a body the cut separated from its head
        assert!(unfit(
            parse("    let y = compute(1, 2);\n    y\n}\n\nfn b() {}\n").root_node()
        ));
        // the head of a body the cut separated from its tail: a MISSING closing brace
        assert!(unfit(parse("fn a() {\n    let x = 1;\n").root_node()));
    }

    #[test]
    fn a_stray_closing_token_at_the_top_is_unfit() {
        let mut p = Parser::new();
        p.set_language(&tree_sitter_go::LANGUAGE.into()).unwrap();
        let t = p.parse("\treturn a + 1\n}\n\nfunc b() {}\n", None).unwrap();
        assert!(unfit(t.root_node()));
        let t = p.parse("package p\n\nfunc b() {}\n", None).unwrap();
        assert!(!unfit(t.root_node()));
    }
}
