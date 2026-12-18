//! Tag-query fact extraction for the [`Extractor::Tags`](super::Extractor) packs.
//!
//! One parse, one pass of the pack's tag query and one cursor walk per file:
//! - `@definition.*` matches become symbols. Their containers come from source nesting,
//!   which also yields the dotted qualified name, depth and locality; a function whose
//!   container is a type or module ([`METHOD_OWNERS`]) is a method;
//! - every identifier node of the pack's `ident_kinds`, and every `@reference.*` node,
//!   that is not a declaration name becomes a reference. Comments and string literals
//!   hold no identifier nodes, so prose and literals never become references;
//! - `@import.*` matches become imports, and identifiers inside them are import
//!   references.

use std::collections::{HashMap, HashSet};

use streaming_iterator::StreamingIterator;
use tree_sitter::{Node, Parser, QueryCursor};

use super::{Lang, METHOD_OWNERS, fact_kind, tag_query};
use crate::index::deadguard::TypeChecking;
use crate::index::extract::{
    MAX_DOC_DEPTH, MAX_REFS_PER_FILE, MAX_SYMBOLS_PER_FILE, decl_end_line, doc_start_line, qualify,
    signature_hash,
};
use crate::index::facts::{
    FileFacts, ImportFact, RefFact, SCOPED_BIND, SymbolFact, flow, ref_kind,
};
use crate::index::metrics::Breakdown;
use crate::index::testkind::{self, TestClass};

/// Node kinds that put their descendants on the return path.
const RETURN_KINDS: &[&str] = &["return_statement", "return_expression", "return"];

/// Longest declaration header (source before the name) read by the export rule.
const MAX_HEADER_BYTES: usize = 512;

struct Def<'t> {
    node: Node<'t>,
    name: Node<'t>,
    /// The `@params` list, or the declaration's own `parameter` children for grammars
    /// without a list node (Swift).
    params: Vec<Node<'t>>,
    /// `FileFacts` kind of the `@definition.<label>`.
    kind: &'static str,
}

fn list_arity(list: Node<'_>) -> u32 {
    let mut c = list.walk();
    list.named_children(&mut c)
        .filter(|n| !n.kind().contains("comment"))
        .count() as u32
}

/// Reference kind for a `@reference.<tag>`.
fn ref_tag(tag: &str) -> Option<u8> {
    Some(match tag {
        "call" => ref_kind::CALL,
        "member_call" => ref_kind::MEMBER_CALL,
        "member" => ref_kind::MEMBER,
        "type" => ref_kind::TYPE,
        "extends" => ref_kind::EXTENDS,
        "implements" => ref_kind::IMPLEMENTS,
        "write" => ref_kind::WRITE,
        "bind" => ref_kind::BIND,
        _ => return None,
    })
}

/// When several tags name one node, the most specific wins: a broad `type` or
/// `member` pattern never overrides a call, write, binding or heritage tag.
fn specificity(kind: u8) -> u8 {
    match kind {
        ref_kind::TYPE => 0,
        ref_kind::MEMBER => 1,
        ref_kind::CALL => 2,
        ref_kind::BIND => 4,
        _ => 3,
    }
}

/// Member accesses the scope resolver types through their object: (language, access
/// node kind, object field, member field).
const MEMBER_ACCESS: &[(Lang, &str, &str, &str)] = &[
    (Lang::Python, "attribute", "object", "attribute"),
    (Lang::Java, "field_access", "object", "field"),
    (Lang::Java, "method_invocation", "object", "name"),
];

/// Node kinds an access object may have to serve as a qualifier: a plain name, `this`,
/// `super`, or a dotted chain of names (`pkg.mod`, Python `self.repo`, Java
/// `this.repo` and `Registry.INSTANCE`).
const QUALIFIER_KINDS: &[&str] = &[
    "identifier",
    "this",
    "super",
    "attribute",
    "field_access",
    "type_identifier",
];

/// Bindings whose declaration names their type: (language, kind of the bound name's
/// parent, hops from that parent to the declaration, the declaration's type field).
const BIND_TYPES: &[(Lang, &str, usize, &str)] = &[
    (Lang::Java, "formal_parameter", 0, "type"),
    (Lang::Java, "variable_declarator", 1, "type"),
    (Lang::Java, "enhanced_for_statement", 0, "type"),
    (Lang::Java, "resource", 0, "type"),
    (Lang::Java, "instanceof_expression", 0, "right"),
    (Lang::Python, "typed_parameter", 0, "type"),
    (Lang::Python, "typed_default_parameter", 0, "type"),
];

/// `node` is the member of an access with an object (`o.name`, `o.name()`), whatever the
/// object is.
fn is_accessed_member(lang: Lang, node: Node<'_>) -> bool {
    let Some(parent) = node.parent() else {
        return false;
    };
    MEMBER_ACCESS.iter().any(|&(l, kind, object, member)| {
        l == lang
            && kind == parent.kind()
            && parent.child_by_field_name(member).map(|m| m.id()) == Some(node.id())
            && parent.child_by_field_name(object).is_some()
    })
}

/// The qualifier of a member reference: the dotted name of its access object.
fn qualifier(lang: Lang, node: Node<'_>, src: &[u8]) -> Option<String> {
    let parent = node.parent()?;
    let &(_, _, object, member) = MEMBER_ACCESS
        .iter()
        .find(|(l, kind, ..)| *l == lang && *kind == parent.kind())?;
    if parent.child_by_field_name(member)?.id() != node.id() {
        return None;
    }
    let obj = parent.child_by_field_name(object)?;
    let t = text(src, obj);
    let plain = t
        .bytes()
        .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'.' | b'$'));
    (QUALIFIER_KINDS.contains(&obj.kind()) && plain).then(|| t.to_string())
}

/// A type as written, up to its generic arguments or array brackets (`a.B<C>[]` → `a.B`).
fn type_name(t: &str) -> Option<String> {
    let n: String = t
        .trim_matches(['"', '\''])
        .chars()
        .take_while(|c| c.is_alphanumeric() || matches!(c, '_' | '.' | '$'))
        .collect();
    (!n.is_empty()).then_some(n)
}

/// The type a binding's declaration names, or the class its initializer constructs
/// (`var x = new T()`, Python `x = T()` in a function); after [`SCOPED_BIND`] for a
/// binding scoped to one expression or block.
fn bind_hint(lang: Lang, node: Node<'_>, src: &[u8]) -> Option<String> {
    let parent = node.parent()?;
    let hint = type_hint(lang, parent, node, src);
    match scoped(lang, parent) {
        true => Some(format!("{SCOPED_BIND}{}", hint.unwrap_or_default())),
        false => hint,
    }
}

fn type_hint(lang: Lang, parent: Node<'_>, node: Node<'_>, src: &[u8]) -> Option<String> {
    let declared = BIND_TYPES
        .iter()
        .find(|(l, kind, ..)| *l == lang && *kind == parent.kind())
        .and_then(|&(_, _, hops, field)| {
            let mut decl = parent;
            for _ in 0..hops {
                decl = decl.parent()?;
            }
            type_name(text(src, decl.child_by_field_name(field)?)).filter(|t| t != "var")
        })
        .or_else(|| child_type(lang, parent, node, src));
    declared.or_else(|| {
        let value = match parent.kind() {
            "variable_declarator" => parent.child_by_field_name("value")?,
            "assignment" => parent.child_by_field_name("right")?,
            _ => return None,
        };
        let ctor = match value.kind() {
            "object_creation_expression" => value.child_by_field_name("type")?,
            "call" => value.child_by_field_name("function")?,
            _ => return None,
        };
        let t = type_name(text(src, ctor))?;
        // Python constructors are called by their class name: capitalized
        let class = t.rsplit('.').next().unwrap_or(&t);
        (lang != Lang::Python || class.starts_with(char::is_uppercase)).then_some(t)
    })
}

/// Parents of a Java binding visible only inside one statement or expression: an
/// enhanced-for, lambda, catch, try-with-resources or pattern variable. (A pattern
/// variable's scope follows flow, `if (!(o instanceof T t)) return; t.m();`, but never
/// covers the whole method either.)
const JAVA_SCOPED_PARENTS: &[&str] = &[
    "enhanced_for_statement",
    "lambda_expression",
    "inferred_parameters",
    "catch_formal_parameter",
    "resource",
    "instanceof_expression",
    "type_pattern",
    "record_pattern_component",
];

/// A binding (by its parent) that is not visible in the whole enclosing function: a
/// Java statement- or expression-scoped variable (a lambda's parameters typed or not),
/// or a Python binding whose parent is a comprehension's `for` clause (directly or
/// through a tuple of targets) or a lambda's parameters, which Python 3 scopes to that
/// expression. A Python binding outside any function (a module- or class-level `for`,
/// `with ... as`, `except ... as` or walrus target) is scoped too: the scope model
/// would make it a local of every function of the file (module level) or of every
/// method (class level, which Python does not let reach its methods), hiding the
/// module's own declaration of the name from them.
fn scoped(lang: Lang, parent: Node<'_>) -> bool {
    match lang {
        Lang::Java => {
            JAVA_SCOPED_PARENTS.contains(&parent.kind())
                || (parent.kind() == "formal_parameter"
                    && parent
                        .parent()
                        .filter(|p| p.kind() == "formal_parameters")
                        .and_then(|p| p.parent())
                        .is_some_and(|l| l.kind() == "lambda_expression"))
        }
        Lang::Python => {
            let owner = match parent.kind() {
                "pattern_list" | "tuple_pattern" => parent.parent(),
                _ => Some(parent),
            };
            owner.is_some_and(|n| matches!(n.kind(), "for_in_clause" | "lambda_parameters"))
                || !in_python_function(parent)
        }
        _ => false,
    }
}

/// `node` is inside a function body or signature: its nearest enclosing function or
/// class definition is a function (a lambda counts as a function).
fn in_python_function(node: Node<'_>) -> bool {
    let mut cur = Some(node);
    while let Some(n) = cur {
        match n.kind() {
            "function_definition" | "lambda" => return true,
            "class_definition" => return false,
            _ => cur = n.parent(),
        }
    }
    false
}

/// The type of a Java binding whose declaration holds it in a child without a field
/// name: a catch parameter of one type (`catch (E e)`, not `catch (A | B e)`), a type or
/// record pattern variable (`case T t`).
fn child_type(lang: Lang, parent: Node<'_>, node: Node<'_>, src: &[u8]) -> Option<String> {
    let kinds = [
        "catch_formal_parameter",
        "type_pattern",
        "record_pattern_component",
    ];
    if lang != Lang::Java || !kinds.contains(&parent.kind()) {
        return None;
    }
    let mut c = parent.walk();
    let ty = parent
        .named_children(&mut c)
        .find(|n| n.id() != node.id() && n.kind() != "modifiers")?;
    let ty = match ty.kind() {
        "catch_type" => {
            let mut c = ty.walk();
            let mut alternatives = ty.named_children(&mut c);
            let one = alternatives.next()?;
            alternatives.next().is_none().then_some(one)?
        }
        _ => ty,
    };
    type_name(text(src, ty)).filter(|t| t != "var")
}

fn text<'s>(src: &'s [u8], n: Node<'_>) -> &'s str {
    std::str::from_utf8(&src[n.byte_range()])
        .unwrap_or("")
        .trim()
}

fn clean_module(s: &str) -> String {
    s.trim_matches(|c: char| matches!(c, '"' | '\'' | '`' | '<' | '>') || c.is_whitespace())
        .split_whitespace()
        .collect()
}

/// The stored kind of a Python import (`import`, `wildcard`) by where it runs
/// (G-PYIMPORT): with the suffix `_type_checking` under `if TYPE_CHECKING:` (or an
/// `elif` on it; [`TypeChecking`]), where it never runs; else `_local` inside a function
/// or method body, where it runs on the first call rather than when the module loads.
/// Either way it binds like its plain form and never forces the imported module's
/// initialization (`resolve::scope::IMPORT_KINDS`). A class body runs when the module
/// loads, so an import there stays plain.
fn python_import_kind(kind: &str, node: Node<'_>, guard: &TypeChecking, src: &[u8]) -> String {
    let mut local = false;
    let (mut child, mut at) = (node, node.parent());
    while let Some(p) = at {
        match p.kind() {
            "function_definition" => local = true,
            "if_statement" | "elif_clause"
                if !guard.is_empty()
                    && p.child_by_field_name("consequence").map(|b| b.id()) == Some(child.id())
                    && p.child_by_field_name("condition")
                        .is_some_and(|c| guard.is_guard(c, src)) =>
            {
                return format!("{kind}_type_checking");
            }
            _ => {}
        }
        (child, at) = (p, p.parent());
    }
    match local {
        true => format!("{kind}_local"),
        false => kind.to_string(),
    }
}

/// Everything one pass of the tag query yields.
#[derive(Default)]
struct Tagged<'t> {
    defs: Vec<Def<'t>>,
    ref_tags: HashMap<usize, u8>,
    imports: Vec<ImportFact>,
    import_nodes: HashSet<usize>,
}

/// A Python module's `TYPE_CHECKING` names carried across the windows of a segmented
/// parse, and the byte range the next window's reading of them skips.
pub(crate) type Carry<'c> = (&'c mut TypeChecking, Option<(usize, usize)>);

/// Whether `node` lies inside the byte range `skip` (a window's repeated prelude).
fn skipped(node: Node<'_>, skip: Option<(usize, usize)>) -> bool {
    skip.is_some_and(|(a, b)| node.start_byte() >= a && node.end_byte() <= b)
}

fn run_query<'t>(
    lang: Lang,
    root: Node<'t>,
    src: &[u8],
    skip: Option<(usize, usize)>,
    type_checking: Option<Carry<'_>>,
) -> Option<Tagged<'t>> {
    let query = tag_query(lang)?;
    let names = query.capture_names();
    let mut out = Tagged::default();
    let mut seen_imports = HashSet::new();
    // the module's `TYPE_CHECKING` names (Python): a whole file finds them on its first
    // import; a window of a segmented file starts from the names the windows before it
    // left in force, since its typing import can lie in an earlier window
    let mut guard: Option<TypeChecking> = match type_checking {
        Some((carry, carry_skip)) if lang == Lang::Python => {
            *carry = TypeChecking::of_window(root, src, carry, carry_skip);
            Some(carry.clone())
        }
        _ => None,
    };
    let mut cursor = QueryCursor::new();
    let mut matches = cursor.matches(&query, root, src);
    while let Some(m) = matches.next() {
        let (mut def, mut import) = (None, None);
        let (mut name, mut module, mut imported, mut alias) = (None, None, None, None);
        let mut params = Vec::new();
        for c in m.captures {
            let cap = names[c.index as usize];
            match cap.split_once('.') {
                Some(("definition", label)) => def = Some((c.node, label)),
                Some(("import", kind)) => import = Some((c.node, kind)),
                Some(("reference", tag)) => {
                    if let Some(k) = ref_tag(tag) {
                        let e = out.ref_tags.entry(c.node.id()).or_insert(k);
                        if specificity(k) > specificity(*e) {
                            *e = k;
                        }
                    }
                }
                _ => match cap {
                    "name" => name = Some(c.node),
                    "params" => params.push(c.node),
                    "module" => module = Some(c.node),
                    "imported" => imported = Some(c.node),
                    "alias" => alias = Some(c.node),
                    _ => {}
                },
            }
        }
        if let (Some((node, label)), Some(name)) = (def, name)
            && let Some(kind) = fact_kind(label)
            && !skipped(node, skip)
        {
            if params.is_empty() {
                let mut c = node.walk();
                params = node
                    .named_children(&mut c)
                    .filter(|n| n.kind() == "parameter")
                    .collect();
            }
            out.defs.push(Def {
                node,
                name,
                params,
                kind,
            });
        }
        if let (Some((node, kind)), Some(module)) = (import, module)
            && !skipped(node, skip)
        {
            let kind = match lang {
                Lang::Python => {
                    let guard = guard.get_or_insert_with(|| TypeChecking::of(root, src));
                    python_import_kind(kind, node, guard, src)
                }
                _ => kind.to_string(),
            };
            let fact = ImportFact {
                line: node.start_position().row as u32 + 1,
                kind,
                module: clean_module(text(src, module)),
                name: imported.map(|n| text(src, n).to_string()),
                alias: alias.map(|n| text(src, n).to_string()),
            };
            out.import_nodes.insert(node.id());
            if !fact.module.is_empty() && seen_imports.insert(format!("{fact:?}")) {
                out.imports.push(fact);
            }
        }
    }
    Some(out)
}

/// Extract the facts of one file with its pack's tag query; None without a grammar.
pub fn extract(lang: Lang, text_src: &str) -> Option<FileFacts> {
    extract_with(lang, text_src, None, false, true).map(|(facts, ..)| facts)
}

/// `extract`, and the complexity breakdown of the callable declared at `want` (a byte
/// range) when one is asked for; with `body` the symbols' body hashes, and without
/// `index_facts` no complexity measured and no reference kept.
pub fn extract_with(
    lang: Lang,
    text_src: &str,
    want: Option<(u32, u32)>,
    body: bool,
    index_facts: bool,
) -> Option<(FileFacts, Option<Breakdown>, Option<Vec<u64>>)> {
    let mut parser = Parser::new();
    parser.set_language(&lang.grammar()?).ok()?;
    // Retained-heap hooks (WS-N17), as in the walker path: the probe owns the tree.
    let tree = super::super::retained::TrackedTree::new(parser.parse(text_src, None)?);
    drop(parser);
    let (src, root) = (text_src.as_bytes(), tree.root_node());
    let (facts, breakdown) = tree_facts(lang, src, root, None, None, want, index_facts)?;
    // the changeset's body hashes, from this tree rather than a second parse
    let hashes =
        body.then(|| crate::index::extract::body_hashes_of(lang, src, root, &facts.symbols));
    Some((facts, breakdown, hashes))
}

/// The tag-query facts of one parsed tree, and the breakdown asked for. `skip`, a byte
/// range, leaves out the root's children inside it: the prelude a window of a segmented
/// parse repeats (G-SEGPARSE). `type_checking` carries a Python module's
/// `TYPE_CHECKING` names from window to window (None for a whole file), with the range
/// the carry skips: the repeated prelude once a window has read it, else none. Without
/// `index_facts` no complexity is measured and no reference is kept.
pub(crate) fn tree_facts(
    lang: Lang,
    src: &[u8],
    root: Node<'_>,
    skip: Option<(usize, usize)>,
    type_checking: Option<Carry<'_>>,
    want: Option<(u32, u32)>,
    index_facts: bool,
) -> Option<(FileFacts, Option<Breakdown>)> {
    let tagged = run_query(lang, root, src, skip, type_checking)?;
    let mut facts = FileFacts {
        engine: "tree_sitter".into(),
        parse_errors: root.has_error(),
        ..Default::default()
    };
    let def_names = symbols(lang, tagged.defs, src, &mut facts);
    if index_facts {
        references(
            lang,
            root,
            src,
            skip,
            &tagged.ref_tags,
            &tagged.import_nodes,
            &def_names,
            &mut facts,
        );
    }
    facts.imports = tagged.imports;
    // complexity, before the tree drops (H-COMPLEX)
    let breakdown = index_facts
        .then(|| crate::index::metrics::annotate(lang, root, src, &mut facts, want))
        .flatten();
    Some((facts, breakdown))
}

/// Symbols from the definitions, in source order; returns the declaration name nodes.
fn symbols(
    lang: Lang,
    mut defs: Vec<Def<'_>>,
    src: &[u8],
    facts: &mut FileFacts,
) -> HashSet<usize> {
    defs.sort_by_key(|d| (d.node.start_byte(), std::cmp::Reverse(d.node.end_byte())));
    let mut seen = HashSet::new();
    defs.retain(|d| seen.insert(d.node.id()));
    // every declaration name, kept or past the symbol bound, is never a reference
    let def_names = defs.iter().map(|d| d.name.id()).collect();
    // enclosing symbols: (end byte, symbol index, inside a callable body)
    let mut open: Vec<(usize, u32, bool)> = Vec::new();
    for d in defs {
        let (start, end) = (d.node.start_byte(), d.node.end_byte());
        while open.last().is_some_and(|o| o.0 < end) {
            open.pop();
        }
        if facts.symbols.len() >= MAX_SYMBOLS_PER_FILE {
            facts.symbols_truncated = true;
            break;
        }
        let owner_idx = open.last().map(|o| o.1);
        let owner = owner_idx.map(|i| &facts.symbols[i as usize]);
        let kind = match (d.kind, owner) {
            ("Function", Some(o)) if METHOD_OWNERS.contains(&o.kind.as_str()) => "Method",
            (kind, _) => kind,
        };
        let name = text(src, d.name).to_string();
        let prefix = owner.map(|o| o.qualified_name.clone()).unwrap_or_default();
        let qualified_name = qualify(&prefix, &name, &mut facts.nesting_truncated);
        let local = open.last().is_some_and(|o| o.2);
        let callable = matches!(kind, "Function" | "Method" | "Constructor");
        let header_from = d
            .name
            .start_byte()
            .saturating_sub(MAX_HEADER_BYTES)
            .max(start);
        let header = src
            .get(header_from..d.name.start_byte())
            .and_then(|h| std::str::from_utf8(h).ok())
            .unwrap_or("");
        let pos = d.name.start_position();
        let params: Vec<Option<Node<'_>>> = d.params.iter().copied().map(Some).collect();
        // the declaration's own annotations or decorators, else its container's class;
        // a decorator lookup walks from the root, so it is skipped when too deep
        let own = if open.len() > MAX_DOC_DEPTH / 4 {
            TestClass::Prod
        } else {
            testkind::decl_class(lang, d.node, src)
        };
        let inherited = owner.map_or(TestClass::Prod, |o| TestClass::from_u8(o.test));
        let test = testkind::symbol_class(inherited, own).as_u8();
        let idx = facts.symbols.len() as u32;
        facts.symbols.push(SymbolFact {
            qualified_name,
            kind: kind.to_string(),
            container: owner_idx,
            arity: callable.then(|| match d.params.as_slice() {
                [list] if list.kind() != "parameter" => list_arity(*list),
                each => each.len() as u32,
            }),
            start_byte: start as u32,
            end_byte: end as u32,
            // a symbol level spans several syntax levels
            start_line: doc_start_line(d.node, open.len() > MAX_DOC_DEPTH / 4)
                .min(pos.row as u32 + 1),
            end_line: decl_end_line(d.node),
            name_line: pos.row as u32 + 1,
            name_col: pos.column as u32,
            signature_hash: signature_hash(src, &params),
            exported: !local && lang.pack().export.exported(&name, header),
            depth: open.len() as u32,
            local,
            uid_suffix: String::new(),
            metrics: 0,
            name,
            test,
        });
        open.push((end, idx, local || callable));
    }
    def_names
}

#[allow(clippy::too_many_arguments)]
fn references(
    lang: Lang,
    root: Node<'_>,
    src: &[u8],
    skip: Option<(usize, usize)>,
    ref_tags: &HashMap<usize, u8>,
    import_nodes: &HashSet<usize>,
    def_names: &HashSet<usize>,
    facts: &mut FileFacts,
) {
    let idents = lang.pack().ident_kinds;
    let mut name_ix: HashMap<String, u32> = HashMap::new();
    // symbols enclosing the walk position: (end byte, index); `next` is the first symbol
    // not yet entered (symbols are in start order, like the walk)
    let mut open: Vec<(u32, u32)> = Vec::new();
    let mut next = 0usize;
    // per ancestor: (return path, condition, import) flags it set
    let mut flags: Vec<(bool, bool, bool)> = Vec::new();
    let (mut n_ret, mut n_cond, mut n_import) = (0u32, 0u32, 0u32);
    let mut cursor = root.walk();
    loop {
        let node = cursor.node();
        // a child of the root inside `skip` is neither read nor entered
        let left_out = flags.len() == 1 && skipped(node, skip);
        let f = match left_out {
            true => (false, false, false),
            false => (
                RETURN_KINDS.contains(&node.kind()),
                cursor.field_name() == Some("condition"),
                import_nodes.contains(&node.id()),
            ),
        };
        n_ret += f.0 as u32;
        n_cond += f.1 as u32;
        n_import += f.2 as u32;
        flags.push(f);
        let tag = ref_tags.get(&node.id()).copied();
        let candidate = !left_out
            && node.is_named()
            && (tag.is_some() || idents.contains(&node.kind()))
            && !def_names.contains(&node.id());
        if candidate {
            if facts.refs.len() >= MAX_REFS_PER_FILE {
                facts.symbols_truncated = true;
                return;
            }
            let at = node.start_byte() as u32;
            while next < facts.symbols.len() && facts.symbols[next].start_byte <= at {
                let s = &facts.symbols[next];
                while open.last().is_some_and(|o| o.0 <= s.start_byte) {
                    open.pop();
                }
                open.push((s.end_byte, next as u32));
                next += 1;
            }
            while open.last().is_some_and(|o| o.0 <= at) {
                open.pop();
            }
            let name = text(src, node);
            // a name needs a word character (`.` is Bash's source command, `_` a discard)
            if name != "_" && name.chars().any(|c| c.is_alphanumeric() || c == '_') {
                let kind = match (n_import > 0, tag) {
                    (true, _) => ref_kind::IMPORT,
                    (false, Some(k)) => k,
                    (false, None) => ref_kind::READ,
                };
                let fl = flow::classify(n_ret > 0, n_cond > 0, kind == ref_kind::WRITE);
                let ni = *name_ix.entry(name.to_string()).or_insert_with(|| {
                    facts.names.push(name.to_string());
                    (facts.names.len() - 1) as u32
                });
                let pos = node.start_position();
                let qual = match kind {
                    ref_kind::BIND => bind_hint(lang, node, src),
                    _ => qualifier(lang, node, src),
                };
                // a Java call through an object that is no qualifier (`a().b()`,
                // `new A().b()`) is a member call: its receiver is untyped, never a bare
                // name of the enclosing scope
                let kind = match (kind, &qual) {
                    (ref_kind::CALL, None) if is_accessed_member(lang, node) => {
                        ref_kind::MEMBER_CALL
                    }
                    _ => kind,
                };
                let qual = qual.map_or(-1, |q| {
                    *name_ix.entry(q.clone()).or_insert_with(|| {
                        facts.names.push(q);
                        (facts.names.len() - 1) as u32
                    }) as i32
                });
                facts.refs.push(RefFact(
                    ni,
                    pos.row as u32 + 1,
                    pos.column as u32,
                    at,
                    open.last().map(|o| o.1 as i32).unwrap_or(-1),
                    kind,
                    fl,
                    qual,
                ));
            }
        }
        if !left_out && cursor.goto_first_child() {
            continue;
        }
        loop {
            let (r, c, i) = flags.pop().unwrap_or_default();
            n_ret -= r as u32;
            n_cond -= c as u32;
            n_import -= i as u32;
            if cursor.goto_next_sibling() {
                break;
            }
            if !cursor.goto_parent() {
                return;
            }
        }
    }
}

#[cfg(all(test, feature = "lang-python"))]
mod tests {
    use super::*;

    /// (line, kind, module) of every import fact of a Python source.
    fn kinds(src: &str) -> Vec<(u32, String, String)> {
        let facts = extract(Lang::Python, src).unwrap();
        facts
            .imports
            .into_iter()
            .map(|i| (i.line, i.kind, i.module))
            .collect()
    }

    fn row(line: u32, kind: &str, module: &str) -> (u32, String, String) {
        (line, kind.to_string(), module.to_string())
    }

    #[test]
    fn python_imports_in_functions_are_local_and_class_bodies_are_not() {
        let src = "import a\n\
                   def f():\n    import b\n    from c import x\n\
                   class K:\n    import d\n    def m(self):\n        from e import *\n\
                   async def g():\n    import h\n\
                   try:\n    import i\nexcept ImportError:\n    i = None\n";
        assert_eq!(
            kinds(src),
            vec![
                row(1, "import", "a"),
                row(3, "import_local", "b"),
                row(4, "import_local", "c"),
                row(6, "import", "d"),
                row(8, "wildcard_local", "e"),
                row(10, "import_local", "h"),
                row(12, "import", "i"),
            ]
        );
    }

    #[test]
    fn python_imports_under_type_checking_are_type_only() {
        let src = "from typing import TYPE_CHECKING\n\
                   if TYPE_CHECKING:\n    import a\n    from b import *\nelse:\n    import c\n\
                   if os.name == 'nt':\n    import d\nelif TYPE_CHECKING:\n    import e\n\
                   def f():\n    if TYPE_CHECKING:\n        import g\n";
        assert_eq!(
            kinds(src),
            vec![
                row(1, "import", "typing"),
                row(3, "import_type_checking", "a"),
                row(4, "wildcard_type_checking", "b"),
                row(6, "import", "c"),
                row(8, "import", "d"),
                row(10, "import_type_checking", "e"),
                row(13, "import_type_checking", "g"),
            ]
        );
    }

    #[test]
    fn a_python_file_with_a_ten_thousand_term_expression_is_extracted() {
        // one tree level per term, within the parse bounds (24k tokens, 64 KiB): the
        // TYPE_CHECKING walk must not recurse per level
        let chain = "a+".repeat(10_000) + "a";
        let src = format!(
            "from typing import TYPE_CHECKING\nx = {chain}\nif TYPE_CHECKING:\n    import b\n"
        );
        use crate::index::extract::{DEFAULT_MAX_PARSE_BYTES, extract};
        let facts = extract(Lang::Python, &src, false, DEFAULT_MAX_PARSE_BYTES);
        assert_eq!(facts.engine, "tree_sitter", "parsed, not read lexically");
        let got: Vec<_> = facts
            .imports
            .into_iter()
            .map(|i| (i.line, i.kind, i.module))
            .collect();
        assert_eq!(
            got,
            vec![
                row(1, "import", "typing"),
                row(4, "import_type_checking", "b")
            ]
        );
    }

    #[test]
    fn python_type_checking_through_a_typing_alias_and_not_a_rebound_one() {
        let aliased = "import typing as t\nif t.TYPE_CHECKING:\n    import a\n";
        assert_eq!(kinds(aliased)[1], row(3, "import_type_checking", "a"));
        let rebound = "import typing as t\nt = object()\nif t.TYPE_CHECKING:\n    import a\n";
        assert_eq!(kinds(rebound)[1], row(4, "import", "a"));
        let unbound = "if TYPE_CHECKING:\n    import a\n";
        assert_eq!(kinds(unbound)[0], row(2, "import", "a"));
    }
}
