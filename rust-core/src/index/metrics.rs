// SPDX-License-Identifier: MIT
//
// Copyright (c) 2026 Bart Waardenburg (fallow)
// Copyright (c) 2025 DeusData (codebase-memory-mcp)
// Copyright (c) 2026 xMustard contributors
//
// Translated from fallow crates/extract/src/complexity.rs (the per-function frame
// stack, per-increment contributions, the boolean-operator sequence rule and the
// exclusion of optional chaining) and from codebase-memory-mcp internal/cbm/helpers.c
// and internal/cbm/lang_specs.c (the loop and branch node-kind lists, the named-node
// guard and the Campbell nesting penalty). Changes made by xMustard contributors: the
// Oxc visitor became one explicit-stack tree-sitter cursor walk driven by per-pack
// kind tables (`MetricKinds`) for all fifteen packs; frames are the file's callable
// symbols, so a named nested callable is its own frame and an anonymous one nests its
// enclosing frame; else-if and else are recognised from the `else` keyword leaf;
// operator sequences are counted in source order over parenthesised chains; direct
// recursion comes from the file's reference facts; `??` and `?.` are counted by
// neither metric; and the result is packed into 32 bits per symbol, with the
// contributions recomputed only on demand.

//! Per-callable cyclomatic and cognitive complexity (H-COMPLEX).
//!
//! One explicit-stack walk per parsed file, run before the tree drops, gives every
//! callable symbol (Function, Method, Constructor with a body) three numbers:
//! - **cyclomatic**: 1 + branches (if and else-if) + loops + non-default cases +
//!   catches + ternaries + logical operators (`&&`, `||`, `and`, `or`);
//! - **cognitive** (Campbell, SonarSource 2018): +1 plus the nesting level for an if,
//!   loop, switch, catch or ternary; +1 flat for an else-if, an else and a labelled
//!   jump; +1 for each change of logical operator in a sequence; +1 for each direct
//!   recursive call (by name, unqualified, through the receiver: `self.f`, `this.f`,
//!   Go's `r.f`, Python's `cls.f` but not the first parameter of a `@staticmethod`, or
//!   through the declaring type or namespace: `Tree.size()`, `Foo::f()`; in a Go,
//!   Python, Rust, PHP or JS/TS method an unqualified call names a free function and is
//!   not one). Optional chaining and null coalescing are never counted;
//! - **max_nesting**: the deepest nesting of those structures. An anonymous callable
//!   (a closure, lambda or block) raises the nesting of its body without an increment.
//!
//! Each callable symbol is its own frame: the walk attributes a node to the innermost
//! callable symbol whose declaration node contains it, so a named nested function never
//! adds to its parent. Only named nodes are counted (an anonymous `if` keyword token has
//! the same kind name as Ruby's `if` node); the `else` keyword and logical operators are
//! leaves and are read as such.
//!
//! The three numbers are packed into one `u32` per symbol (`symbols.metrics`; 0 means
//! none): cyclomatic in bits 20-31, cognitive in bits 8-19 and max_nesting in bits 0-7,
//! each saturating. The per-increment breakdown (`contributions`) is not stored: it is
//! recomputed for one symbol on demand by re-parsing its file ([`breakdown`]).

use std::cell::RefCell;
use std::collections::HashMap;
use std::rc::Rc;

use serde::Serialize;
use tree_sitter::{Node, TreeCursor};

use super::facts::{FileFacts, SymbolFact, ref_kind};
use super::lang::Lang;

/// Node kinds that drive the walk for one pack. Kinds are node-type names of the pack's
/// grammar; every structural list matches named nodes only.
pub struct MetricKinds {
    /// If-like statements and expressions: +1 cyclomatic, +1+nesting cognitive, and
    /// they nest their body. One in an else position is an else-if (+1 flat).
    pub branch: &'static [&'static str],
    /// Else-if clauses that are their own kind (`elif_clause`, `elsif`).
    pub elif: &'static [&'static str],
    pub loops: &'static [&'static str],
    /// Switch-like statements: +1+nesting cognitive, no cyclomatic of their own.
    pub switch: &'static [&'static str],
    /// Cases of a switch: +1 cyclomatic unless it is the default case.
    pub case: &'static [&'static str],
    pub catch: &'static [&'static str],
    pub ternary: &'static [&'static str],
    /// The else keyword: a leaf (anonymous, or Swift's named `else`).
    pub else_kw: &'static [&'static str],
    /// Nodes that wrap an else branch (`else_clause`, Ruby's `else`).
    pub else_wrap: &'static [&'static str],
    /// Binary nodes whose operator token may be a logical operator.
    pub logical_parent: &'static [&'static str],
    /// Logical operator tokens (anonymous leaves).
    pub logical_ops: &'static [&'static str],
    /// Callable nodes: named declarations and anonymous closures. An anonymous one
    /// that is not a symbol nests its enclosing frame.
    pub callable: &'static [&'static str],
    /// Jumps that count when labelled (and goto, always).
    pub jump: &'static [&'static str],
    /// Child kinds that make a jump labelled.
    pub jump_label: &'static [&'static str],
    /// Transparent single-child wrappers between an else keyword and its if.
    pub wrappers: &'static [&'static str],
}

const ELSE: &[&str] = &["else"];
const NONE: &[&str] = &[];
const AND_OR: &[&str] = &["&&", "||"];

/// Children of a nesting structure in these fields are its header (condition, subject,
/// loop clauses): they stay at the structure's own nesting level.
const HEADER_FIELDS: &[&str] = &[
    "condition",
    "test",
    "value",
    "initializer",
    "init",
    "initialize",
    "update",
    "increment",
    "left",
    "right",
    "pattern",
    "subject",
    "collection",
    "discriminant",
];

/// Unfielded children of these kinds are a header too (Kotlin's `when (subject)`).
const HEADER_KINDS: &[&str] = &["when_subject"];

/// The loop whose named children up to its closing `)` are its header, per pack:
/// Kotlin's `for (x in xs) body` (tree-sitter-kotlin-ng gives `for_statement` no field,
/// so its iterated expression would otherwise nest like its body). Swift's
/// `for_statement` has neither fields for a body nor parentheses, so this is per pack.
fn paren_header_loop(lang: Lang) -> Option<&'static str> {
    (lang == Lang::Kotlin).then_some("for_statement")
}

/// Parenthesised expressions continue a logical operator sequence.
const PARENS: &[&str] = &["parenthesized_expression", "parenthesized_statements"];

/// Qualifiers of a member call that make it a direct recursive call.
const SELF_QUALIFIERS: &[&str] = &["self", "this", "Self", "$this", "static"];

pub static GO: MetricKinds = MetricKinds {
    branch: &["if_statement"],
    elif: NONE,
    loops: &["for_statement"],
    switch: &[
        "expression_switch_statement",
        "type_switch_statement",
        "select_statement",
    ],
    case: &["expression_case", "type_case", "communication_case"],
    catch: NONE,
    ternary: NONE,
    else_kw: ELSE,
    else_wrap: NONE,
    logical_parent: &["binary_expression"],
    logical_ops: AND_OR,
    callable: &["func_literal", "function_declaration", "method_declaration"],
    jump: &["break_statement", "continue_statement", "goto_statement"],
    jump_label: &["label_name"],
    wrappers: NONE,
};

pub static RUST: MetricKinds = MetricKinds {
    branch: &["if_expression"],
    elif: NONE,
    loops: &["for_expression", "while_expression", "loop_expression"],
    switch: &["match_expression"],
    case: &["match_arm"],
    catch: NONE,
    ternary: NONE,
    else_kw: ELSE,
    else_wrap: &["else_clause"],
    logical_parent: &["binary_expression"],
    logical_ops: AND_OR,
    callable: &["closure_expression", "function_item"],
    jump: &["break_expression", "continue_expression"],
    jump_label: &["label"],
    wrappers: NONE,
};

/// TypeScript, TSX and JavaScript.
pub static JS: MetricKinds = MetricKinds {
    branch: &["if_statement"],
    elif: NONE,
    loops: &[
        "for_statement",
        "for_in_statement",
        "while_statement",
        "do_statement",
    ],
    switch: &["switch_statement"],
    case: &["switch_case"],
    catch: &["catch_clause"],
    ternary: &["ternary_expression"],
    else_kw: ELSE,
    else_wrap: &["else_clause"],
    logical_parent: &["binary_expression"],
    logical_ops: AND_OR,
    callable: &[
        "arrow_function",
        "function_expression",
        "function",
        "function_declaration",
        "generator_function",
        "generator_function_declaration",
        "method_definition",
    ],
    jump: &["break_statement", "continue_statement"],
    jump_label: &["statement_identifier"],
    wrappers: NONE,
};

pub static PYTHON: MetricKinds = MetricKinds {
    branch: &["if_statement"],
    elif: &["elif_clause"],
    loops: &["for_statement", "while_statement"],
    switch: &["match_statement"],
    case: &["case_clause"],
    catch: &["except_clause", "except_group_clause"],
    ternary: &["conditional_expression"],
    else_kw: ELSE,
    else_wrap: &["else_clause"],
    logical_parent: &["boolean_operator"],
    logical_ops: &["and", "or"],
    callable: &["lambda", "function_definition"],
    jump: NONE,
    jump_label: NONE,
    wrappers: NONE,
};

pub static JAVA: MetricKinds = MetricKinds {
    branch: &["if_statement"],
    elif: NONE,
    loops: &[
        "for_statement",
        "enhanced_for_statement",
        "while_statement",
        "do_statement",
    ],
    switch: &["switch_expression"],
    case: &["switch_label"],
    catch: &["catch_clause"],
    ternary: &["ternary_expression"],
    else_kw: ELSE,
    else_wrap: NONE,
    logical_parent: &["binary_expression"],
    logical_ops: AND_OR,
    callable: &[
        "lambda_expression",
        "method_declaration",
        "constructor_declaration",
    ],
    jump: &["break_statement", "continue_statement"],
    jump_label: &["identifier"],
    wrappers: NONE,
};

pub static RUBY: MetricKinds = MetricKinds {
    branch: &["if", "unless", "if_modifier", "unless_modifier"],
    elif: &["elsif"],
    loops: &["while", "until", "for", "while_modifier", "until_modifier"],
    switch: &["case", "case_match"],
    case: &["when", "in_clause"],
    catch: &["rescue", "rescue_modifier"],
    ternary: &["conditional"],
    else_kw: ELSE,
    else_wrap: &["else"],
    logical_parent: &["binary"],
    logical_ops: &["&&", "||", "and", "or"],
    callable: &["block", "do_block", "lambda", "method", "singleton_method"],
    jump: NONE,
    jump_label: NONE,
    wrappers: NONE,
};

pub static C: MetricKinds = MetricKinds {
    branch: &["if_statement"],
    elif: NONE,
    loops: &["for_statement", "while_statement", "do_statement"],
    switch: &["switch_statement"],
    case: &["case_statement"],
    catch: &["seh_except_clause"],
    ternary: &["conditional_expression"],
    else_kw: ELSE,
    else_wrap: &["else_clause"],
    logical_parent: &["binary_expression"],
    logical_ops: AND_OR,
    callable: &["function_definition"],
    jump: &["goto_statement"],
    jump_label: NONE,
    wrappers: NONE,
};

pub static CPP: MetricKinds = MetricKinds {
    branch: &["if_statement"],
    elif: NONE,
    loops: &[
        "for_statement",
        "for_range_loop",
        "while_statement",
        "do_statement",
    ],
    switch: &["switch_statement"],
    case: &["case_statement"],
    catch: &["catch_clause", "seh_except_clause"],
    ternary: &["conditional_expression"],
    else_kw: ELSE,
    else_wrap: &["else_clause"],
    logical_parent: &["binary_expression"],
    logical_ops: &["&&", "||", "and", "or"],
    callable: &["lambda_expression", "function_definition"],
    jump: &["goto_statement"],
    jump_label: NONE,
    wrappers: NONE,
};

pub static CSHARP: MetricKinds = MetricKinds {
    branch: &["if_statement"],
    elif: NONE,
    loops: &[
        "for_statement",
        "foreach_statement",
        "while_statement",
        "do_statement",
    ],
    switch: &["switch_statement", "switch_expression"],
    case: &["switch_section", "switch_expression_arm"],
    catch: &["catch_clause"],
    ternary: &["conditional_expression"],
    else_kw: ELSE,
    else_wrap: NONE,
    logical_parent: &["binary_expression"],
    logical_ops: AND_OR,
    callable: &[
        "lambda_expression",
        "anonymous_method_expression",
        "local_function_statement",
        "method_declaration",
        "constructor_declaration",
    ],
    jump: &["goto_statement"],
    jump_label: NONE,
    wrappers: NONE,
};

pub static PHP: MetricKinds = MetricKinds {
    branch: &["if_statement"],
    elif: &["else_if_clause"],
    loops: &[
        "for_statement",
        "foreach_statement",
        "while_statement",
        "do_statement",
    ],
    switch: &["switch_statement", "match_expression"],
    case: &["case_statement", "match_conditional_expression"],
    catch: &["catch_clause"],
    ternary: &["conditional_expression"],
    else_kw: ELSE,
    else_wrap: &["else_clause"],
    logical_parent: &["binary_expression"],
    logical_ops: &["&&", "||", "and", "or"],
    callable: &[
        "anonymous_function",
        "arrow_function",
        "function_definition",
        "method_declaration",
    ],
    jump: &["goto_statement"],
    jump_label: NONE,
    wrappers: NONE,
};

pub static KOTLIN: MetricKinds = MetricKinds {
    branch: &["if_expression"],
    elif: NONE,
    loops: &["for_statement", "while_statement", "do_while_statement"],
    switch: &["when_expression"],
    case: &["when_entry"],
    catch: &["catch_block"],
    ternary: NONE,
    else_kw: ELSE,
    else_wrap: NONE,
    logical_parent: &[
        "binary_expression",
        "conjunction_expression",
        "disjunction_expression",
    ],
    logical_ops: AND_OR,
    callable: &[
        "lambda_literal",
        "anonymous_function",
        "function_declaration",
        "secondary_constructor",
    ],
    jump: NONE,
    jump_label: NONE,
    wrappers: &["control_structure_body"],
};

pub static SWIFT: MetricKinds = MetricKinds {
    branch: &["if_statement", "guard_statement"],
    elif: NONE,
    loops: &["for_statement", "while_statement", "repeat_while_statement"],
    switch: &["switch_statement"],
    case: &["switch_entry"],
    catch: &["catch_block"],
    ternary: &["ternary_expression"],
    else_kw: ELSE,
    else_wrap: NONE,
    logical_parent: &["conjunction_expression", "disjunction_expression"],
    logical_ops: AND_OR,
    callable: &["lambda_literal", "function_declaration", "init_declaration"],
    jump: NONE,
    jump_label: NONE,
    wrappers: NONE,
};

pub static BASH: MetricKinds = MetricKinds {
    branch: &["if_statement"],
    elif: &["elif_clause"],
    loops: &["for_statement", "c_style_for_statement", "while_statement"],
    switch: &["case_statement"],
    case: &["case_item"],
    catch: NONE,
    ternary: &["ternary_expression"],
    else_kw: ELSE,
    else_wrap: &["else_clause"],
    logical_parent: &["list", "binary_expression"],
    logical_ops: AND_OR,
    callable: &["function_definition"],
    jump: NONE,
    jump_label: NONE,
    wrappers: NONE,
};

// ---- packing ----

pub const MAX_CYCLOMATIC: u32 = 0xFFF;
pub const MAX_COGNITIVE: u32 = 0xFFF;
pub const MAX_NESTING: u32 = 0xFF;

/// One callable's numbers.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize)]
pub struct Metrics {
    pub cyclomatic: u32,
    pub cognitive: u32,
    pub max_nesting: u32,
}

impl Metrics {
    /// The packed `symbols.metrics` value, each field saturating. Never 0 (cyclomatic
    /// is at least 1), so 0 stands for "none".
    pub fn pack(self) -> u32 {
        (self.cyclomatic.clamp(1, MAX_CYCLOMATIC) << 20)
            | (self.cognitive.min(MAX_COGNITIVE) << 8)
            | self.max_nesting.min(MAX_NESTING)
    }

    /// Inverse of `pack`; None for 0.
    pub fn unpack(v: u32) -> Option<Metrics> {
        (v != 0).then_some(Metrics {
            cyclomatic: v >> 20,
            cognitive: (v >> 8) & MAX_COGNITIVE,
            max_nesting: v & MAX_NESTING,
        })
    }
}

/// The cognitive part of a packed value, as SQL reads it: `(metrics >> 8) & 4095`.
pub const SQL_COGNITIVE: &str = "((s.metrics >> 8) & 4095)";

/// Every [`Contribution::kind`] the walk records.
pub const CONTRIBUTION_KINDS: &[&str] = &[
    "if",
    "else_if",
    "else",
    "loop",
    "switch",
    "catch",
    "ternary",
    "logical",
    "jump",
    "recursion",
];

/// One cognitive increment of a callable's breakdown.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct Contribution {
    pub line: u32,
    /// if, else_if, else, loop, switch, catch, ternary, logical, jump, recursion.
    pub kind: &'static str,
    pub weight: u32,
    /// The nesting level that weighted it (0 for a flat increment).
    pub nesting: u32,
}

/// One callable's numbers with every cognitive increment, in source order.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Breakdown {
    pub metrics: Metrics,
    pub contributions: Vec<Contribution>,
}

// ---- the per-language kind table ----

const BRANCH: u16 = 1;
const ELIF: u16 = 1 << 1;
const LOOP: u16 = 1 << 2;
const SWITCH: u16 = 1 << 3;
const CASE: u16 = 1 << 4;
const CATCH: u16 = 1 << 5;
const TERNARY: u16 = 1 << 6;
const ELSE_KW: u16 = 1 << 7;
const ELSE_WRAP: u16 = 1 << 8;
const LOGICAL: u16 = 1 << 9;
const LOGICAL_OP: u16 = 1 << 10;
const CALLABLE: u16 = 1 << 11;
const JUMP: u16 = 1 << 12;
const JUMP_LABEL: u16 = 1 << 13;
const WRAPPER: u16 = 1 << 14;
const PAREN: u16 = 1 << 15;

/// Roles by node kind id for one grammar.
struct Table {
    roles: Vec<u16>,
    /// The kind id of the pack's [`paren_header_loop`] (0: none).
    paren_loop: u16,
}

impl Table {
    fn build(lang: Lang) -> Option<Table> {
        let language = lang.grammar()?;
        let k = lang.pack().metrics;
        let named_lists: [(&[&str], u16); 13] = [
            (k.branch, BRANCH),
            (k.elif, ELIF),
            (k.loops, LOOP),
            (k.switch, SWITCH),
            (k.case, CASE),
            (k.catch, CATCH),
            (k.ternary, TERNARY),
            (k.else_wrap, ELSE_WRAP),
            (k.logical_parent, LOGICAL),
            (k.callable, CALLABLE),
            (k.jump, JUMP),
            (k.jump_label, JUMP_LABEL),
            (k.wrappers, WRAPPER),
        ];
        let n = language.node_kind_count();
        let mut roles = vec![0u16; n];
        for (id, role) in roles.iter_mut().enumerate() {
            let id = id as u16;
            let Some(name) = language.node_kind_for_id(id) else {
                continue;
            };
            if language.node_kind_is_named(id) {
                for (list, bit) in named_lists {
                    if list.contains(&name) {
                        *role |= bit;
                    }
                }
                if PARENS.contains(&name) {
                    *role |= PAREN;
                }
            } else if k.logical_ops.contains(&name) {
                *role |= LOGICAL_OP;
            }
            // a leaf, named (Swift) or not; checked for having no children when read
            if k.else_kw.contains(&name) {
                *role |= ELSE_KW;
            }
        }
        let paren_loop =
            paren_header_loop(lang).map_or(0, |kind| language.id_for_node_kind(kind, true));
        Some(Table { roles, paren_loop })
    }

    fn of(&self, node: Node<'_>) -> u16 {
        self.roles
            .get(node.kind_id() as usize)
            .copied()
            .unwrap_or(0)
    }
}

thread_local! {
    /// Role tables per language, built once per language per thread.
    static TABLES: RefCell<HashMap<Lang, Rc<Table>>> = RefCell::new(HashMap::new());
}

fn table(lang: Lang) -> Option<Rc<Table>> {
    TABLES.with(|cache| {
        if let Some(t) = cache.borrow().get(&lang) {
            return Some(t.clone());
        }
        let t = Rc::new(Table::build(lang)?);
        cache.borrow_mut().insert(lang, t.clone());
        Some(t)
    })
}

// ---- the walk ----

/// One callable frame on the walk's stack.
struct Frame {
    /// The frame's symbols (those sharing its declaration node): `pending[from..to]`.
    from: usize,
    to: usize,
    cyclomatic: u32,
    cognitive: u32,
    nesting: u32,
    max_nesting: u32,
    /// Kind id of the last logical operator of the current sequence (0: none). A
    /// sequence nested in another (in a call argument, an index or a closure) saves the
    /// enclosing one's value on its root's entry and restores it when the root is left.
    logic_last: u16,
    /// A Python `@staticmethod`: its first parameter is not a receiver.
    static_method: bool,
    /// The frame's own callable node has been seen (its root, or the first callable
    /// node inside a declaration root such as `f := func() {}`).
    own_seen: bool,
    /// The declaration has a body (an abstract or interface method does not).
    has_body: bool,
    /// Contributions are recorded (the symbol `breakdown` asked for).
    record: bool,
    contributions: Vec<Contribution>,
}

impl Frame {
    fn add(&mut self, node: Node<'_>, kind: &'static str, weight: u32, nesting: u32) {
        self.cognitive = self.cognitive.saturating_add(weight);
        if self.record {
            self.contributions.push(Contribution {
                line: node.start_position().row as u32 + 1,
                kind,
                weight,
                nesting,
            });
        }
    }

    /// +1 plus the nesting penalty, for a structure that nests its body.
    fn nested(&mut self, node: Node<'_>, kind: &'static str) {
        let n = self.nesting;
        self.add(node, kind, 1 + n, n);
        self.max_nesting = self.max_nesting.max(n + 1);
    }

    fn metrics(&self) -> Metrics {
        Metrics {
            cyclomatic: self.cyclomatic,
            cognitive: self.cognitive,
            max_nesting: self.max_nesting,
        }
    }
}

/// One node on the walk's path from the root, with what entering it changed (undone
/// when it is left). The path stands in for `Node::parent` and `Node::prev_sibling`:
/// tree-sitter answers those by descending from the root, so asking them per node
/// costs O(depth) each and O(n²) over a deep chain such as `a && b && ...`.
#[derive(Clone, Copy)]
struct Entry<'t> {
    node: Node<'t>,
    /// The node's previous sibling, named or not.
    prev: Option<Node<'t>>,
    /// A logical node with its operator, or a parenthesis inside one: a logical child
    /// continues its sequence.
    seq: bool,
    /// The node opened a frame.
    frame: bool,
    /// The node raised its frame's nesting.
    inc: bool,
    /// Its body children nest one level deeper.
    nest_children: bool,
    /// A nesting structure whose body is its `body` field: its other named children
    /// without a field are header (Go's `for_clause` and `range_clause` or bare
    /// condition, PHP's foreach subject, a C# catch filter), not body.
    unfielded_header: bool,
    /// A loop without fields (Kotlin's `for_statement`): its named children are header
    /// until its closing `)` is passed, the body after it.
    paren_header: bool,
    /// The node is the root of a logical operator sequence: the frame's `logic_last`
    /// before it, restored when it is left.
    logic_saved: Option<u16>,
}

/// The deepest node spanning exactly `node`'s bytes (a declaration such as Go's
/// `inner := func() {}` names its function literal, wrapped in an expression list).
fn innermost(node: Node<'_>) -> Node<'_> {
    let mut n = node;
    'down: loop {
        let mut c = n.walk();
        for ch in n.named_children(&mut c) {
            if (ch.start_byte(), ch.end_byte()) == (node.start_byte(), node.end_byte()) {
                n = ch;
                continue 'down;
            }
        }
        return n;
    }
}

/// Whether a callable declaration node has a body.
fn has_body(node: Node<'_>, roles: u16) -> bool {
    if node.child_by_field_name("body").is_some() {
        return true;
    }
    let mut c = node.walk();
    let found = node.named_children(&mut c).any(|ch| {
        matches!(
            ch.kind(),
            "function_body" | "block" | "compound_statement" | "statement_block"
        )
    });
    // a callable expression (an arrow with an expression body) always has one
    found || (roles & CALLABLE != 0 && node.child_count() > 0 && !is_declaration(node))
}

/// Declarations whose missing body means a signature only.
fn is_declaration(node: Node<'_>) -> bool {
    matches!(
        node.kind(),
        "function_declaration"
            | "method_declaration"
            | "method_definition"
            | "function_definition"
            | "constructor_declaration"
            | "function_item"
            | "secondary_constructor"
            | "init_declaration"
    )
}

/// Whether `leaf` (an else keyword under `parent`) is followed by an if: the else-if
/// counts instead. An else's parent (an if or an else clause) has a handful of children.
fn else_precedes_if(t: &Table, leaf: Node<'_>, parent: Node<'_>) -> bool {
    let mut c = parent.walk();
    let mut n = parent
        .children(&mut c)
        .skip_while(|ch| ch.id() != leaf.id())
        .skip(1)
        .find(|ch| ch.is_named());
    while let Some(x) = n {
        if t.of(x) & WRAPPER != 0 && x.named_child_count() == 1 {
            n = x.named_child(0);
            continue;
        }
        return t.of(x) & BRANCH != 0;
    }
    false
}

/// Whether an else keyword whose ancestors are `up` belongs to an if (not to a loop's or
/// a try's else).
fn else_of_branch(t: &Table, up: &[Entry<'_>]) -> bool {
    let mut path = up.iter().rev();
    let Some(mut g) = path.next().map(|e| e.node) else {
        return false;
    };
    if t.of(g) & ELSE_WRAP != 0 {
        match path.next() {
            Some(p) => g = p.node,
            None => return false,
        }
    }
    // Swift's guard requires its else: it is the guard's own exit, not a branch
    t.of(g) & (BRANCH | ELIF) != 0 && g.kind() != "guard_statement"
}

/// Whether the branch node of entry `e`, whose ancestors are `up`, stands in an else
/// position (an else-if): its previous sibling, or that of the single-child wrappers
/// around it, is an else keyword.
fn is_else_if(t: &Table, e: &Entry<'_>, up: &[Entry<'_>]) -> bool {
    let mut prev = e.prev;
    for a in up.iter().rev() {
        if t.of(a.node) & WRAPPER != 0 && a.node.named_child_count() == 1 {
            prev = a.prev;
        } else {
            break;
        }
    }
    prev.is_some_and(|p| t.of(p) & ELSE_KW != 0 && p.child_count() == 0)
}

/// The logical operator token of `node`, if it is a logical binary node.
/// `scratch` is a cursor the walk reuses, so a binary node costs no allocation.
fn logical_op<'t>(t: &Table, node: Node<'t>, scratch: &mut TreeCursor<'t>) -> Option<u16> {
    if t.of(node) & LOGICAL == 0 {
        return None;
    }
    scratch.reset(node);
    if !scratch.goto_first_child() {
        return None;
    }
    loop {
        let ch = scratch.node();
        if !ch.is_named() && t.of(ch) & LOGICAL_OP != 0 {
            return Some(ch.kind_id());
        }
        if !scratch.goto_next_sibling() {
            return None;
        }
    }
}

/// Whether a case node is its switch's default (`default`, Kotlin's `else`, a `_` or
/// `*` pattern).
fn is_default(node: Node<'_>, src: &[u8]) -> bool {
    let mut c = node.walk();
    for (i, ch) in node.children(&mut c).enumerate() {
        match ch.kind() {
            "default" | "default_keyword" => return true,
            "else" if i == 0 => return true,
            _ => {}
        }
    }
    node.named_child(0).is_some_and(|p| {
        let text = src.get(p.start_byte()..p.end_byte()).unwrap_or_default();
        matches!(text, b"_" | b"*")
    })
}

/// Whether the child the cursor is on, under nesting structure `parent`, is part of the
/// structure's header (it stays at the structure's own nesting level).
fn in_header(field: Option<&str>, node: Node<'_>, parent: &Entry<'_>) -> bool {
    match field {
        Some(name) => HEADER_FIELDS.contains(&name),
        None => {
            node.is_named()
                && (parent.unfielded_header
                    || parent.paren_header
                    || HEADER_KINDS.contains(&node.kind()))
        }
    }
}

/// Whether a Python def carries the `@staticmethod` decorator, read from the tree: the
/// `decorated_definition` parent of the declaration. A Python callable's span is its
/// `function_definition` (the decorators are outside it), which
/// `python_callables_span_their_function_definition` in tests/complexity.rs pins.
fn python_static(parent: Option<Node<'_>>, src: &[u8]) -> bool {
    let Some(d) = parent.filter(|p| p.kind() == "decorated_definition") else {
        return false;
    };
    let mut c = d.walk();
    d.named_children(&mut c)
        .filter(|ch| ch.kind() == "decorator")
        .any(|ch| {
            let text = src.get(ch.start_byte()..ch.end_byte()).unwrap_or_default();
            skip_ws(text)
                .strip_prefix(b"@")
                .map(skip_ws)
                .and_then(|t| t.strip_prefix(b"staticmethod"))
                .is_some_and(|rest| {
                    let rest = skip_ws(rest);
                    rest.is_empty() || rest.starts_with(b"#")
                })
        })
}

/// Whether a jump is labelled (or a goto).
fn labelled(t: &Table, node: Node<'_>) -> bool {
    if node.kind() == "goto_statement" {
        return true;
    }
    let mut c = node.walk();
    node.named_children(&mut c)
        .any(|ch| t.of(ch) & JUMP_LABEL != 0)
}

/// Walk the tree once and set `metrics` on every callable symbol of `facts`. When
/// `want` names a declaration's byte range, its breakdown is recorded and returned.
pub fn annotate(
    lang: Lang,
    root: Node<'_>,
    src: &[u8],
    facts: &mut FileFacts,
    want: Option<(u32, u32)>,
) -> Option<Breakdown> {
    let t = table(lang)?;
    // callable symbols in walk order: start ascending, the wider first
    let mut pending: Vec<u32> = (0..facts.symbols.len() as u32)
        .filter(|&i| facts.symbols[i as usize].is_callable())
        .collect();
    pending.sort_by_key(|&i| {
        let s = &facts.symbols[i as usize];
        (s.start_byte, std::cmp::Reverse(s.end_byte), i)
    });
    let mut next = 0usize;
    let mut results: Vec<Frame> = Vec::new();
    let mut frames: Vec<Frame> = Vec::new();
    let mut entries: Vec<Entry<'_>> = Vec::new();
    let mut cursor: TreeCursor<'_> = root.walk();
    let mut scratch: TreeCursor<'_> = root.walk();
    // the previous sibling of the node the cursor is on
    let mut prev: Option<Node<'_>> = None;
    loop {
        let node = cursor.node();
        let (start, end) = (node.start_byte() as u32, node.end_byte() as u32);
        let roles = t.of(node);
        let mut e = Entry {
            node,
            prev,
            seq: (roles & LOGICAL != 0 && logical_op(&t, node, &mut scratch).is_some())
                || (roles & PAREN != 0 && entries.last().is_some_and(|p| p.seq)),
            frame: false,
            inc: false,
            nest_children: false,
            unfielded_header: false,
            paren_header: false,
            logic_saved: None,
        };
        // a fieldless loop's header ends at its closing parenthesis
        if !node.is_named()
            && node.kind() == ")"
            && let Some(p) = entries.last_mut()
        {
            p.paren_header = false;
        }
        // symbols whose declaration node was passed without a match get no frame
        while next < pending.len() && facts.symbols[pending[next] as usize].start_byte < start {
            next += 1;
        }
        while next < pending.len() {
            let s = &facts.symbols[pending[next] as usize];
            if s.start_byte == start && s.end_byte > end {
                next += 1; // its node was an ancestor that ended elsewhere
                continue;
            }
            break;
        }
        if next < pending.len() {
            let s = &facts.symbols[pending[next] as usize];
            if (s.start_byte, s.end_byte) == (start, end) {
                let from = next;
                while next < pending.len()
                    && (
                        facts.symbols[pending[next] as usize].start_byte,
                        facts.symbols[pending[next] as usize].end_byte,
                    ) == (start, end)
                {
                    next += 1;
                }
                frames.push(Frame {
                    from,
                    to: next,
                    cyclomatic: 1,
                    cognitive: 0,
                    nesting: 0,
                    max_nesting: 0,
                    logic_last: 0,
                    static_method: lang == Lang::Python
                        && python_static(entries.last().map(|p| p.node), src),
                    own_seen: roles & CALLABLE != 0,
                    has_body: {
                        let decl = innermost(node);
                        has_body(decl, t.of(decl))
                    },
                    record: want == Some((start, end)),
                    contributions: Vec::new(),
                });
                e.frame = true;
            }
        }
        if !e.frame
            && let Some(f) = frames.last_mut()
        {
            if entries
                .last()
                .is_some_and(|p| p.nest_children && !in_header(cursor.field_name(), node, p))
            {
                f.nesting += 1;
                e.inc = true;
            }
            visit(&t, node, roles, src, f, &mut e, &entries);
        }
        entries.push(e);
        // outside every frame, a subtree that declares no pending callable has nothing
        // to count (imports, type declarations, top-level values): it is not entered
        let inert = frames.is_empty()
            && pending
                .get(next)
                .is_none_or(|&i| facts.symbols[i as usize].start_byte >= end);
        if !inert && cursor.goto_first_child() {
            prev = None;
            continue;
        }
        loop {
            if let Some(left) = entries.pop() {
                if let Some(f) = frames.last_mut() {
                    if left.inc {
                        f.nesting = f.nesting.saturating_sub(1);
                    }
                    if let Some(saved) = left.logic_saved {
                        f.logic_last = saved;
                    }
                }
                if left.frame
                    && let Some(f) = frames.pop()
                {
                    results.push(f);
                }
                prev = Some(left.node);
            }
            if cursor.goto_next_sibling() {
                break;
            }
            if !cursor.goto_parent() {
                return finish(lang, facts, src, &pending, results);
            }
        }
    }
}

/// Count one node into frame `f`. `up` holds the node's ancestors, the parent last.
fn visit<'t>(
    t: &Table,
    node: Node<'t>,
    roles: u16,
    src: &[u8],
    f: &mut Frame,
    e: &mut Entry<'t>,
    up: &[Entry<'t>],
) {
    if roles == 0 {
        return;
    }
    if !node.is_named() {
        if roles & LOGICAL_OP != 0 && up.last().is_some_and(|p| t.of(p.node) & LOGICAL != 0) {
            f.cyclomatic = f.cyclomatic.saturating_add(1);
            let op = node.kind_id();
            if f.logic_last != op {
                f.logic_last = op;
                f.add(node, "logical", 1, 0);
            }
        } else if roles & ELSE_KW != 0 && node.child_count() == 0 {
            visit_else(t, node, f, up);
        }
        return;
    }
    if roles & ELSE_KW != 0 && node.child_count() == 0 {
        visit_else(t, node, f, up); // Swift's named `else` leaf
        return;
    }
    if roles & CALLABLE != 0 {
        if !f.own_seen && f.nesting == 0 {
            f.own_seen = true; // `f := func() {}`: the declaration's own function
        } else {
            e.nest_children = true;
        }
        return;
    }
    if roles & BRANCH != 0 {
        f.cyclomatic = f.cyclomatic.saturating_add(1);
        if is_else_if(t, e, up) {
            f.add(node, "else_if", 1, 0);
        } else {
            f.nested(node, "if");
            e.nest_children = true;
            e.unfielded_header = node.child_by_field_name("body").is_some();
        }
    } else if roles & ELIF != 0 {
        f.cyclomatic = f.cyclomatic.saturating_add(1);
        f.add(node, "else_if", 1, 0);
    } else if roles & (LOOP | CATCH | TERNARY) != 0 {
        f.cyclomatic = f.cyclomatic.saturating_add(1);
        let kind = match () {
            _ if roles & LOOP != 0 => "loop",
            _ if roles & CATCH != 0 => "catch",
            _ => "ternary",
        };
        f.nested(node, kind);
        e.nest_children = true;
        e.unfielded_header = node.child_by_field_name("body").is_some();
        e.paren_header = t.paren_loop != 0 && node.kind_id() == t.paren_loop;
    } else if roles & SWITCH != 0 {
        f.nested(node, "switch");
        e.nest_children = true;
        e.unfielded_header = node.child_by_field_name("body").is_some();
    } else if roles & CASE != 0 {
        if !is_default(node, src) {
            f.cyclomatic = f.cyclomatic.saturating_add(1);
        }
    } else if roles & JUMP != 0 && labelled(t, node) {
        f.add(node, "jump", 1, 0);
    }
    // a node with a logical operator whose parent is not in a sequence starts a new
    // one; the enclosing sequence's last operator comes back when it is left. A binary
    // node without a logical operator (`i-1`, `a == b`) neither starts nor ends one.
    if roles & LOGICAL != 0 && e.seq && !up.last().is_some_and(|p| p.seq) {
        e.logic_saved = Some(f.logic_last);
        f.logic_last = 0;
    }
}

fn visit_else(t: &Table, leaf: Node<'_>, f: &mut Frame, up: &[Entry<'_>]) {
    let Some(parent) = up.last() else {
        return;
    };
    if else_of_branch(t, up) && !else_precedes_if(t, leaf, parent.node) {
        f.add(leaf, "else", 1, 0);
    }
}

/// The first non-blank byte at or after `i`.
fn next_byte(src: &[u8], i: usize) -> Option<u8> {
    src.get(i..)?
        .iter()
        .copied()
        .find(|b| *b != b' ' && *b != b'\t')
}

/// The qualifier written before the name at `at` (`obj` of `obj.f`, `obj->f`,
/// `Obj::f`, `obj?.f`), or None for an unqualified name.
fn qualifier_before(src: &[u8], at: usize) -> Option<&str> {
    let mut i = at.min(src.len());
    let blank = |b: u8| b == b' ' || b == b'\t';
    while i > 0 && blank(src[i - 1]) {
        i -= 1;
    }
    let head = &src[..i];
    let sep = [&b"?."[..], b"->", b"::", b"."]
        .into_iter()
        .find(|s| head.ends_with(s))?;
    i -= sep.len();
    while i > 0 && blank(src[i - 1]) {
        i -= 1;
    }
    let end = i;
    while i > 0 && (src[i - 1].is_ascii_alphanumeric() || matches!(src[i - 1], b'_' | b'$')) {
        i -= 1;
    }
    Some(std::str::from_utf8(&src[i..end]).unwrap_or(""))
}

/// Packs where [`SELF_QUALIFIERS`] are keywords naming the receiver. In Go and Python
/// they are ordinary identifiers (a `@staticmethod`'s or a free function's parameter
/// may be named `self`); there the receiver is the one the declaration names
/// ([`receiver_name`]).
fn keyword_receiver(lang: Lang) -> bool {
    !matches!(lang, Lang::Go | Lang::Python)
}

/// Packs whose methods are reached only through their receiver: an unqualified call
/// inside a method names a free function, never the method itself.
fn explicit_receiver(lang: Lang) -> bool {
    matches!(
        lang,
        Lang::Go
            | Lang::Python
            | Lang::Rust
            | Lang::Php
            | Lang::TypeScript
            | Lang::Tsx
            | Lang::JavaScript
    )
}

fn ident_len(b: &[u8]) -> usize {
    b.iter()
        .take_while(|c| c.is_ascii_alphanumeric() || **c == b'_')
        .count()
}

fn skip_ws(b: &[u8]) -> &[u8] {
    let n = b.iter().take_while(|c| c.is_ascii_whitespace()).count();
    &b[n..]
}

/// The name a method's receiver is bound to, when the pack names it in the
/// declaration: Go's receiver (`r` of `func (r *T) f()`) and Python's first parameter
/// (`cls` of `def f(cls)`), except in a `@staticmethod` (`static_method`), which has no
/// receiver. `self`, `this` and the like are [`SELF_QUALIFIERS`].
fn receiver_name<'a>(
    lang: Lang,
    src: &'a [u8],
    sym: &SymbolFact,
    static_method: bool,
) -> Option<&'a str> {
    if static_method {
        return None;
    }
    let decl = src.get(sym.start_byte as usize..sym.end_byte as usize)?;
    let params = match lang {
        // `func (r *T) f(`: the receiver list comes first
        Lang::Go => decl.strip_prefix(b"func")?,
        // `def f(cls, ...)`, possibly after decorators and `async`
        Lang::Python => {
            let name = sym.name.as_bytes();
            let mut from = 0;
            loop {
                let at = from + decl.get(from..)?.windows(3).position(|w| w == b"def")?;
                from = at + 3;
                let after = &decl[from..];
                let rest = skip_ws(after);
                if rest.len() < after.len()
                    && rest.starts_with(name)
                    && ident_len(&rest[name.len()..]) == 0
                {
                    break &rest[name.len()..];
                }
            }
        }
        _ => return None,
    };
    let rest = skip_ws(skip_ws(params).strip_prefix(b"(")?);
    let n = ident_len(rest);
    if n == 0 {
        return None;
    }
    // an unnamed Go receiver (`(T)`, `(T[K])`) is its type alone
    if lang == Lang::Go && matches!(skip_ws(&rest[n..]).first(), None | Some(b')' | b'[' | b'.')) {
        return None;
    }
    std::str::from_utf8(&rest[..n]).ok()
}

/// The name of the type or namespace that lexically declares `sym` (not an enclosing
/// callable: `outer.inner()` is a property read, not a call of the nested function).
fn container_name<'a>(facts: &'a FileFacts, sym: &SymbolFact) -> Option<&'a str> {
    let c = &facts.symbols[sym.container? as usize];
    (!c.is_callable()).then_some(c.name.as_str())
}

/// The scope an out-of-line C++ definition names before its own name (`Tree` of
/// `int Tree::size() {`): its declaring type, which the definition's symbol has no
/// container for.
fn declared_scope<'a>(lang: Lang, src: &'a [u8], sym: &SymbolFact) -> Option<&'a str> {
    if lang != Lang::Cpp || sym.container.is_some() {
        return None;
    }
    let decl = src.get(sym.start_byte as usize..sym.end_byte as usize)?;
    let head = &decl[..decl.iter().position(|&b| b == b'{').unwrap_or(decl.len())];
    let pat = format!("::{}", sym.name);
    let at = head
        .windows(pat.len())
        .enumerate()
        .filter(|(i, w)| {
            *w == pat.as_bytes() && ident_len(head.get(i + pat.len()..).unwrap_or_default()) == 0
        })
        .map(|(i, _)| i)
        .last()?;
    qualifier_before(src, sym.start_byte as usize + at + 2).filter(|q| !q.is_empty())
}

/// Add direct recursion from the reference facts, pack every frame into its symbols
/// and return the recorded breakdown.
fn finish(
    lang: Lang,
    facts: &mut FileFacts,
    src: &[u8],
    pending: &[u32],
    mut results: Vec<Frame>,
) -> Option<Breakdown> {
    // symbol index -> its frame in `results`
    let mut frame_of = vec![u32::MAX; facts.symbols.len()];
    for (k, f) in results.iter().enumerate() {
        for &i in &pending[f.from..f.to] {
            frame_of[i as usize] = k as u32;
        }
    }
    for r in &facts.refs {
        let Some(s) = r.symbol() else { continue };
        let Some(&k) = frame_of.get(s as usize).filter(|k| **k != u32::MAX) else {
            continue;
        };
        if facts.names[r.name_idx()] != facts.symbols[s as usize].name {
            continue;
        }
        let at = r.start_byte() as usize;
        let end = at + facts.names[r.name_idx()].len();
        // a call: tagged as one, or a name read directly followed by `(` (Swift)
        let call = match r.kind() {
            ref_kind::CALL | ref_kind::MEMBER_CALL => true,
            ref_kind::READ => next_byte(src, end) == Some(b'('),
            _ => false,
        };
        let sym = &facts.symbols[s as usize];
        let static_method = results[k as usize].static_method;
        // direct: through the receiver itself (`self.f`, `this->f`, a Go receiver
        // `r.f`), through the name of the type or namespace that declares it
        // (`Tree.size()` in a static method, `Foo::f()`), or unqualified where an
        // unqualified call can reach the callable: not in a method of a pack whose
        // methods are only reached through the receiver (there `len()` inside
        // `def len(self)` calls the free function)
        let direct = match qualifier_before(src, at) {
            None => !(sym.kind == "Method" && explicit_receiver(lang)),
            Some(q) => {
                (SELF_QUALIFIERS.contains(&q) && keyword_receiver(lang))
                    || (sym.kind == "Method"
                        && receiver_name(lang, src, sym, static_method) == Some(q))
                    || container_name(facts, sym).or_else(|| declared_scope(lang, src, sym))
                        == Some(q)
            }
        };
        if call && direct {
            let f = &mut results[k as usize];
            f.cognitive = f.cognitive.saturating_add(1);
            if f.record {
                f.contributions.push(Contribution {
                    line: r.line(),
                    kind: "recursion",
                    weight: 1,
                    nesting: 0,
                });
            }
        }
    }
    let mut out = None;
    for f in results {
        if !f.has_body {
            continue;
        }
        let packed = f.metrics().pack();
        for &i in &pending[f.from..f.to] {
            facts.symbols[i as usize].metrics = packed;
        }
        if f.record {
            let mut contributions = f.contributions;
            contributions.sort_by_key(|c| c.line);
            out = Some(Breakdown {
                metrics: Metrics {
                    cyclomatic: f.cyclomatic,
                    cognitive: f.cognitive,
                    max_nesting: f.max_nesting,
                },
                contributions,
            });
        }
    }
    out
}
