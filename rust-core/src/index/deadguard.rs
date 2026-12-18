// SPDX-License-Identifier: MIT
// Copyright (c) 2026 Tirth Kanani
// Copyright (c) 2026 xMustard contributors
//
// The discovery of `typing.TYPE_CHECKING` aliases, with an alias dropped when the module
// rebinds it, is translated from code-review-graph
// (https://github.com/tirth8205/code-review-graph), at upstream commit 6b12d11
// (2026-09-18): code_review_graph/parser.py (`_python_type_checking_aliases` and the
// `_PythonScopeBindingVisitor` it reads module bindings with); see NOTICE and
// third_party/code-review-graph/LICENSE. Changes made by xMustard contributors: the
// walk reads a tree-sitter-python tree instead of a Python `ast` module, so a binding is
// a target identifier (an assignment or `for` target, a `with ... as` target, a walrus
// name, a `del` target, an `except ... as` name, a `case` capture, an import's bound
// name, a function or class name, a `global` name a function assigns) rather than an
// `ast.Name` in a store or delete context; comprehensions are scopes of their own (only
// their first iterable and their walrus names bind in the module); a binding inside an
// `if <TYPE_CHECKING alias>:` body never runs and does not rebind the alias; the
// condition test reads only the alias itself and `<typing alias>.TYPE_CHECKING`,
// optionally parenthesized (upstream's three-valued `not`/`and`/`or` evaluation is not
// taken here); and the result is used to classify import statements, not to prune dead
// branches.

//! Statically dead Python code (G-PYIMPORT; G-SCOPE (b) builds on it): which names of a
//! module stand for `typing.TYPE_CHECKING`, which is false whenever the program runs.
//!
//! An import under `if TYPE_CHECKING:` never runs, so it never forces the imported
//! module's initialization ([`crate::index::resolve::scope::IMPORT_KINDS`]). The names
//! are found at module level only: `from typing import TYPE_CHECKING [as X]` binds `X`
//! and `import typing [as t]` binds `t` (read as `t.TYPE_CHECKING`). Any other binding
//! of such a name at module level (an assignment, another import, a definition, a loop,
//! `with`, `except ... as` target, a `case` capture, a walrus, a `del`, a `global`
//! name assigned in a function) means the name may not be the constant, and it is
//! dropped. Function and class bodies, lambdas and comprehensions bind in their own
//! scope, except a comprehension's first iterable and its walrus names; a binding under
//! `if <alias>:` never runs and is not counted. Not read: `exec`, `globals()[..] =`
//! and other dynamic rebindings.

use std::collections::HashSet;

use tree_sitter::Node;

use super::facts::ImportFact;

/// The names of one Python module that stand for `typing.TYPE_CHECKING`.
#[derive(Debug, Default, Clone, PartialEq, Eq)]
pub struct TypeChecking {
    /// Names bound to the constant itself (`from typing import TYPE_CHECKING [as X]`).
    pub names: HashSet<String>,
    /// Names bound to the `typing` module (`import typing [as t]`).
    pub modules: HashSet<String>,
}

fn text<'s>(src: &'s [u8], n: Node<'_>) -> &'s str {
    std::str::from_utf8(&src[n.byte_range()]).unwrap_or("")
}

/// The name an import binds for one imported item (`dotted_name` or `aliased_import`):
/// the alias, else the first segment (`import a.b` binds `a`) or the name.
fn bound_name<'s>(src: &'s [u8], item: Node<'_>, first_segment: bool) -> (&'s str, &'s str) {
    match item.kind() {
        "aliased_import" => {
            let name = item
                .child_by_field_name("name")
                .map_or("", |n| text(src, n));
            let alias = item
                .child_by_field_name("alias")
                .map_or("", |n| text(src, n));
            (name, alias)
        }
        _ => {
            let name = text(src, item);
            let bound = match first_segment {
                true => name.split('.').next().unwrap_or(name),
                false => name,
            };
            (name, bound)
        }
    }
}

/// The items an import statement names (its `name` fields).
fn import_items<'t>(stmt: Node<'t>) -> Vec<Node<'t>> {
    let mut c = stmt.walk();
    stmt.children_by_field_name("name", &mut c).collect()
}

// Every walk below keeps an explicit stack: the parse guards bound bracket and prefix
// nesting, not a left-associative chain (`a + a + ...` is one tree level per term), so a
// recursive walk could run out of stack on a generated file.

/// Identifiers bound by an assignment, `for`, `with` or `del` target.
fn targets(src: &[u8], n: Node<'_>, out: &mut HashSet<String>) {
    let mut stack = vec![n];
    while let Some(n) = stack.pop() {
        match n.kind() {
            "identifier" => {
                out.insert(text(src, n).to_string());
            }
            "pattern_list"
            | "tuple_pattern"
            | "list_pattern"
            | "list_splat_pattern"
            | "parenthesized_expression"
            | "tuple"
            | "list"
            | "expression_list"
            | "as_pattern_target" => {
                let mut c = n.walk();
                stack.extend(n.named_children(&mut c));
            }
            // `a.b = ..`, `a[i] = ..`: no name is bound
            _ => {}
        }
    }
}

/// Names a walrus binds in the enclosing scope from inside a comprehension: every
/// `named_expression` name, nested comprehensions included, but not inside a lambda,
/// function or class, which are scopes of their own.
fn walrus_names(src: &[u8], n: Node<'_>, out: &mut HashSet<String>) {
    let mut stack = vec![n];
    while let Some(n) = stack.pop() {
        match n.kind() {
            "lambda" | "function_definition" | "class_definition" => continue,
            "named_expression" => {
                if let Some(name) = n.child_by_field_name("name") {
                    out.insert(text(src, name).to_string());
                }
            }
            _ => {}
        }
        let mut c = n.walk();
        stack.extend(n.named_children(&mut c));
    }
}

/// Names a `case` pattern captures: a bare name (`case x`), an `as` name, a star or
/// double-star name; not a dotted value (`case a.B`), a class name (`case P(..)`), a
/// keyword (`P(k=..)`) or a mapping key.
fn pattern_names(src: &[u8], n: Node<'_>, out: &mut HashSet<String>) {
    let mut stack = vec![n];
    while let Some(n) = stack.pop() {
        let mut skip: Vec<usize> = Vec::new();
        match n.kind() {
            "identifier" => {
                out.insert(text(src, n).to_string());
                continue;
            }
            "dotted_name" if n.named_child_count() > 1 => continue,
            "class_pattern" | "keyword_pattern" => skip.extend(n.named_child(0).map(|c| c.id())),
            "dict_pattern" => {
                let mut c = n.walk();
                skip.extend(n.children_by_field_name("key", &mut c).map(|k| k.id()));
            }
            _ => {}
        }
        let mut c = n.walk();
        stack.extend(
            n.named_children(&mut c)
                .filter(|ch| !skip.contains(&ch.id())),
        );
    }
}

/// Names a function or class body declares `global` (not in a nested scope).
fn global_names(src: &[u8], body: Node<'_>, out: &mut HashSet<String>) {
    let mut stack = vec![body];
    while let Some(n) = stack.pop() {
        let mut c = n.walk();
        for ch in n.named_children(&mut c) {
            match ch.kind() {
                "function_definition" | "class_definition" | "lambda" => {}
                "global_statement" => {
                    let mut cc = ch.walk();
                    for name in ch.named_children(&mut cc) {
                        out.insert(text(src, name).to_string());
                    }
                }
                _ => stack.push(ch),
            }
        }
    }
}

/// Names one module-level statement binds in the module's scope: function and class
/// bodies and lambdas are scopes of their own (a body, at any depth, binds in the module
/// only the names it declares `global`), a comprehension binds only through its first
/// iterable and its walrus names, and the body of an `if`/`elif` on one of `guard`'s
/// names never runs.
fn bindings(src: &[u8], n: Node<'_>, guard: &TypeChecking, out: &mut HashSet<String>) {
    // the scopes met so far: the module's (`None`: every name binds there), then one per
    // function or class body, holding the names it declares `global`
    let mut scopes: Vec<Option<HashSet<String>>> = vec![None];
    let mut stack: Vec<(Node<'_>, usize)> = vec![(n, 0)];
    let mut found = HashSet::new();
    while let Some((n, scope)) = stack.pop() {
        // names this node binds in `scope`
        found.clear();
        let mut skip = None;
        let mut descend = true;
        match n.kind() {
            "function_definition" | "class_definition" => {
                descend = false;
                if let Some(name) = n.child_by_field_name("name") {
                    found.insert(text(src, name).to_string());
                }
                if let Some(body) = n.child_by_field_name("body") {
                    let mut globals = HashSet::new();
                    global_names(src, body, &mut globals);
                    // a nested body may declare a name `global` even when this one does not
                    scopes.push(Some(globals));
                    let inner = scopes.len() - 1;
                    let mut c = body.walk();
                    stack.extend(body.named_children(&mut c).map(|st| (st, inner)));
                }
            }
            "case_clause" => {
                descend = false;
                let mut c = n.walk();
                for ch in n.named_children(&mut c) {
                    match ch.kind() {
                        "case_pattern" => pattern_names(src, ch, &mut found),
                        _ => stack.push((ch, scope)),
                    }
                }
            }
            "decorated_definition" => {
                descend = false;
                stack.extend(n.child_by_field_name("definition").map(|d| (d, scope)));
            }
            "lambda" => descend = false,
            "list_comprehension"
            | "set_comprehension"
            | "dictionary_comprehension"
            | "generator_expression" => {
                // Python 3: the comprehension's targets are its own; its first iterable is
                // evaluated in the enclosing scope, and a walrus binds there
                descend = false;
                let mut c = n.walk();
                let mut first = true;
                for ch in n.named_children(&mut c) {
                    if first && ch.kind() == "for_in_clause" {
                        first = false;
                        let mut cc = ch.walk();
                        stack.extend(
                            ch.children_by_field_name("right", &mut cc)
                                .map(|r| (r, scope)),
                        );
                    } else {
                        walrus_names(src, ch, &mut found);
                    }
                }
            }
            "import_statement" => {
                descend = false;
                for item in import_items(n) {
                    found.insert(bound_name(src, item, true).1.to_string());
                }
            }
            "import_from_statement" | "future_import_statement" => {
                descend = false;
                for item in import_items(n) {
                    found.insert(bound_name(src, item, false).1.to_string());
                }
            }
            "assignment" | "augmented_assignment" | "for_statement" => {
                if let Some(left) = n.child_by_field_name("left") {
                    targets(src, left, &mut found);
                }
            }
            "named_expression" => {
                if let Some(name) = n.child_by_field_name("name") {
                    found.insert(text(src, name).to_string());
                }
            }
            // `with x as t:`, and `except E as t:` (which binds, then deletes, `t`), whose
            // `E as t` tree-sitter-python 0.25 parses as an `as_pattern` too
            "as_pattern" => {
                if let Some(alias) = n.child_by_field_name("alias") {
                    targets(src, alias, &mut found);
                }
            }
            "delete_statement" => {
                descend = false;
                let mut c = n.walk();
                for ch in n.named_children(&mut c) {
                    targets(src, ch, &mut found);
                }
            }
            "if_statement" | "elif_clause"
                if n.child_by_field_name("condition")
                    .is_some_and(|c| guard.is_guard(c, src)) =>
            {
                skip = n.child_by_field_name("consequence").map(|b| b.id());
            }
            _ => {}
        }
        match &scopes[scope] {
            None => out.extend(found.drain()),
            Some(globals) => out.extend(found.drain().filter(|n| globals.contains(n))),
        }
        if descend {
            let mut c = n.walk();
            stack.extend(
                n.named_children(&mut c)
                    .filter(|ch| Some(ch.id()) != skip)
                    .map(|ch| (ch, scope)),
            );
        }
    }
}

impl TypeChecking {
    /// The `TYPE_CHECKING` names of the module rooted at `root`.
    ///
    /// A rebinding under `if <alias>:` is skipped only while that alias still stands, so
    /// the names are narrowed until they no longer change: dropping one alias can expose
    /// a rebinding it guarded. Each round only drops names, so this ends.
    pub fn of(root: Node<'_>, src: &[u8]) -> TypeChecking {
        TypeChecking::of_window(root, src, &TypeChecking::default(), None)
    }

    /// The names in force in one window of a module parsed in windows (G-SEGPARSE):
    /// `seed`, the names the windows before it left in force, with the typing imports of
    /// the window's own statements, narrowed by its own statements. The root's children
    /// inside `skip` (the repeated prelude, which the first window read) are left out, so
    /// a name a window before this one rebound stays dropped. A typing import must run
    /// before an `if TYPE_CHECKING:` that reads it, so it lies in that block's window or
    /// an earlier one; a rebinding in a later window is not seen.
    pub fn of_window(
        root: Node<'_>,
        src: &[u8],
        seed: &TypeChecking,
        skip: Option<(usize, usize)>,
    ) -> TypeChecking {
        let mut out = seed.clone();
        // names the typing imports themselves bind to something else
        let mut imported = HashSet::new();
        let mut rest = Vec::new();
        let mut c = root.walk();
        let skipped =
            |n: Node<'_>| skip.is_some_and(|(a, b)| n.start_byte() >= a && n.end_byte() <= b);
        for stmt in root.named_children(&mut c).filter(|n| !skipped(*n)) {
            match stmt.kind() {
                "import_statement" => {
                    for item in import_items(stmt) {
                        let (name, bound) = bound_name(src, item, true);
                        if name == "typing" {
                            out.modules.insert(bound.to_string());
                        } else {
                            imported.insert(bound.to_string());
                        }
                    }
                }
                "import_from_statement"
                    if stmt
                        .child_by_field_name("module_name")
                        .is_some_and(|m| text(src, m) == "typing") =>
                {
                    for item in import_items(stmt) {
                        let (name, bound) = bound_name(src, item, false);
                        if name == "TYPE_CHECKING" {
                            out.names.insert(bound.to_string());
                        } else {
                            imported.insert(bound.to_string());
                        }
                    }
                }
                _ => rest.push(stmt),
            }
        }
        if out.is_empty() {
            // no typing import: nothing to narrow
            return out;
        }
        loop {
            let mut shadowed = imported.clone();
            for stmt in &rest {
                bindings(src, *stmt, &out, &mut shadowed);
            }
            let before = (out.names.len(), out.modules.len());
            out.names.retain(|n| !shadowed.contains(n));
            out.modules.retain(|n| !shadowed.contains(n));
            if (out.names.len(), out.modules.len()) == before {
                return out;
            }
        }
    }

    pub fn is_empty(&self) -> bool {
        self.names.is_empty() && self.modules.is_empty()
    }

    /// Adds the module-level typing imports of a window extracted lexically (G-SEGPARSE:
    /// past the parse guards or unfit), read from its import rows, each with the text of
    /// its line: `from typing import TYPE_CHECKING [as X]` binds `X`, `import typing [as
    /// t]` binds `t`. Only rows at column 0 (kind `import`) count; the window's
    /// rebindings are not read, since it has no tree.
    pub fn add_lexical_imports<'a>(
        &mut self,
        rows: impl IntoIterator<Item = (&'a ImportFact, &'a str)>,
    ) {
        for (i, line) in rows {
            if i.kind != "import" || i.module != "typing" {
                continue;
            }
            let bound = |default: &str| i.alias.clone().unwrap_or_else(|| default.to_string());
            match i.name.as_deref() {
                Some("TYPE_CHECKING") if line.starts_with("from ") => {
                    self.names.insert(bound("TYPE_CHECKING"));
                }
                None if line.starts_with("import ") => {
                    self.modules.insert(bound("typing"));
                }
                _ => {}
            }
        }
    }

    /// `cond` is one of the module's `TYPE_CHECKING` names, or `<typing alias>.TYPE_CHECKING`,
    /// optionally parenthesized: false whenever the program runs.
    pub fn is_guard(&self, cond: Node<'_>, src: &[u8]) -> bool {
        match cond.kind() {
            "identifier" => self.names.contains(text(src, cond)),
            "attribute" => {
                let (Some(object), Some(attr)) = (
                    cond.child_by_field_name("object"),
                    cond.child_by_field_name("attribute"),
                ) else {
                    return false;
                };
                object.kind() == "identifier"
                    && text(src, attr) == "TYPE_CHECKING"
                    && self.modules.contains(text(src, object))
            }
            "parenthesized_expression" => {
                let mut c = cond.walk();
                let inner: Vec<Node<'_>> = cond.named_children(&mut c).collect();
                matches!(inner.as_slice(), [one] if self.is_guard(*one, src))
            }
            _ => false,
        }
    }
}

#[cfg(all(test, feature = "lang-python"))]
mod tests {
    use super::*;
    use tree_sitter::Parser;

    fn of(src: &str) -> TypeChecking {
        let mut p = Parser::new();
        p.set_language(&tree_sitter_python::LANGUAGE.into())
            .unwrap();
        let tree = p.parse(src, None).unwrap();
        TypeChecking::of(tree.root_node(), src.as_bytes())
    }

    fn set(names: &[&str]) -> HashSet<String> {
        names.iter().map(|s| s.to_string()).collect()
    }

    #[test]
    fn finds_the_constant_and_the_typing_module_under_their_aliases() {
        let tc = of("from typing import TYPE_CHECKING\nimport typing\n");
        assert_eq!(tc.names, set(&["TYPE_CHECKING"]));
        assert_eq!(tc.modules, set(&["typing"]));
        let tc = of("from typing import TYPE_CHECKING as TC, Any\nimport typing as t, os\n");
        assert_eq!(tc.names, set(&["TC"]));
        assert_eq!(tc.modules, set(&["t"]));
    }

    #[test]
    fn a_name_rebound_in_the_module_is_dropped() {
        for (rebinding, alias) in [
            ("TC = True\n", "TC"),
            ("TC: bool = True\n", "TC"),
            ("t = object()\n", "t"),
            ("for TC in range(2): pass\n", "TC"),
            ("with open('x') as t: pass\n", "t"),
            ("if (TC := True): pass\n", "TC"),
            ("def TC(): pass\n", "TC"),
            ("@wrap\ndef t(): pass\n", "t"),
            ("class t: pass\n", "t"),
            ("from os import path as TC\n", "TC"),
            ("import os as t\n", "t"),
            ("import t.sub\n", "t"),
            ("if True:\n    TC = 1\n", "TC"),
            (
                "try:\n    import os as t\nexcept ImportError:\n    pass\n",
                "t",
            ),
            ("del TC\n", "TC"),
            ("TC, other = 1, 2\n", "TC"),
            ("[TC for x in y]\n", "-"),
            ("[x for TC in y]\n", "-"),
            ("{TC: 1 for TC in y}\n", "-"),
            ("list(x for x in y if (TC := x))\n", "TC"),
            ("[x for x in [z for t in y]]\n", "-"),
            ("try:\n    pass\nexcept Exception as t:\n    pass\n", "t"),
            ("match x:\n    case [1] as TC:\n        pass\n", "TC"),
            ("match x:\n    case t:\n        pass\n", "t"),
            ("match x:\n    case [1, *TC]:\n        pass\n", "TC"),
            ("match x:\n    case {'k': t}:\n        pass\n", "t"),
            ("match x:\n    case t.Foo:\n        pass\n", "-"),
            ("match x:\n    case P(t=1):\n        pass\n", "-"),
            ("def f():\n    global TC\n    TC = 1\n", "TC"),
            ("class K:\n    global t\n    t = 1\n", "t"),
            (
                "def f():\n    global TC\n    def g():\n        TC = 1\n",
                "-",
            ),
            // a nested function's `global` binds the module's name whatever its parent says
            (
                "def f():\n    def g():\n        global TC\n        TC = 1\n",
                "TC",
            ),
            (
                "class K:\n    def m(self):\n        global t\n        import os as t\n",
                "t",
            ),
            ("if TC:\n    t = 1\n", "-"),
            ("if t.TYPE_CHECKING:\n    TC = 1\n", "-"),
            ("if TC:\n    pass\nelse:\n    t = 1\n", "t"),
            ("if x:\n    pass\nelif TC:\n    t = 1\n", "-"),
        ] {
            let src =
                format!("from typing import TYPE_CHECKING as TC\nimport typing as t\n{rebinding}");
            let tc = of(&src);
            let (kept_tc, kept_t) = (tc.names.contains("TC"), tc.modules.contains("t"));
            assert_eq!(
                (kept_tc, kept_t),
                (alias != "TC", alias != "t"),
                "{rebinding:?} rebinds {alias}: {tc:?}"
            );
        }
    }

    #[test]
    fn a_left_associative_chain_tens_of_thousands_of_levels_deep_is_walked_without_recursion() {
        // `a + a + ...` is one tree level per term, under the parse guards' bounds; each
        // walk keeps its own stack, so a debug test thread's 2 MiB stack is enough
        let chain = "a + ".repeat(10_000) + "a";
        let head = "from typing import TYPE_CHECKING as TC\nimport typing as t\n";
        for (body, alias) in [
            (format!("x = {chain}\n"), "-"),
            (format!("TC = {chain}\n"), "TC"),
            (format!("def f():\n    global t\n    y = {chain}\n"), "-"),
            (format!("def f():\n    global t\n    t = {chain}\n"), "t"),
            (format!("v = [x for x in {chain}]\n"), "-"),
            (format!("v = [(t := {chain}) for x in y]\n"), "t"),
            (
                format!("match x:\n    case [1] as TC:\n        y = {chain}\n"),
                "TC",
            ),
            (format!("if TC:\n    t = {chain}\n"), "-"),
        ] {
            let tc = of(&format!("{head}{body}"));
            let (kept_tc, kept_t) = (tc.names.contains("TC"), tc.modules.contains("t"));
            assert_eq!(
                (kept_tc, kept_t),
                (alias != "TC", alias != "t"),
                "{alias}: {tc:?}"
            );
        }
    }

    #[test]
    fn a_guard_that_is_itself_rebound_does_not_hide_the_rebindings_under_it() {
        // `TC` is rebound, so `if TC:` may run, and its body rebinds `t`
        let src = "from typing import TYPE_CHECKING as TC\nimport typing as t\n";
        let tc = of(&format!("{src}TC = True\nif TC:\n    t = 1\n"));
        assert!(tc.is_empty(), "{tc:?}");
    }

    #[test]
    fn bindings_inside_functions_classes_and_attributes_do_not_shadow() {
        let tc = of("from typing import TYPE_CHECKING\nimport typing as t\n\
             def f():\n    TYPE_CHECKING = True\n    t = 1\n\
             class C:\n    TYPE_CHECKING = 1\n\
             obj.TYPE_CHECKING = True\nobj[t] = 1\n\
             g = lambda TYPE_CHECKING: TYPE_CHECKING\n");
        assert_eq!(tc.names, set(&["TYPE_CHECKING"]));
        assert_eq!(tc.modules, set(&["t"]));
    }

    #[test]
    fn nothing_without_a_typing_import() {
        assert!(of("TYPE_CHECKING = False\nif TYPE_CHECKING:\n    import a\n").is_empty());
        assert!(of("from typing_extensions import TYPE_CHECKING\n").is_empty());
    }

    #[test]
    fn guards_are_the_alias_or_the_module_attribute() {
        let src = "from typing import TYPE_CHECKING as TC\nimport typing as t\n\
                   if TC: pass\nif t.TYPE_CHECKING: pass\nif (TC): pass\n\
                   if typing.TYPE_CHECKING: pass\nif t.OTHER: pass\nif not TC: pass\n";
        let mut p = Parser::new();
        p.set_language(&tree_sitter_python::LANGUAGE.into())
            .unwrap();
        let tree = p.parse(src, None).unwrap();
        let tc = TypeChecking::of(tree.root_node(), src.as_bytes());
        let root = tree.root_node();
        let mut c = root.walk();
        let guards: Vec<bool> = root
            .named_children(&mut c)
            .filter(|n| n.kind() == "if_statement")
            .map(|n| tc.is_guard(n.child_by_field_name("condition").unwrap(), src.as_bytes()))
            .collect();
        assert_eq!(guards, vec![true, true, true, false, false, false]);
    }
}
