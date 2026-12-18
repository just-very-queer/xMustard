//! Per-callable complexity (H-COMPLEX).
//!
//! `tests/fixtures/complexity/<file>` holds one caret fixture per pack: a comment
//! `cx cyclo=N cog=N nest=N` before a callable gives that callable's expected
//! cyclomatic, cognitive and max-nesting numbers. The guard test reads every callable of
//! these fixtures and of the language fixtures (`tests/fixtures/lang`) and fails when one
//! reads cyclomatic 1 while its own text has a branch keyword: a pack whose kind table
//! misses a node kind. `oracle/*.tsv` are the numbers gocyclo/gocognit (Go) and fallow
//! (TypeScript) give for `oracle/oracle.{go,ts}`, recorded by
//! `scripts/bench/complexity_oracle.sh`.

use std::collections::BTreeSet;
use std::path::{Path, PathBuf};
use std::time::Instant;

use xmustard_core::index::extract::{
    DEFAULT_MAX_PARSE_BYTES, Lang, MAX_SEGMENTED_BYTES, ParseBounds, complexity_breakdown,
    complexity_breakdown_with, extract, extract_with_bounds,
};
use xmustard_core::index::facts::{FileFacts, SymbolFact};
use xmustard_core::index::metrics::{Metrics, annotate};

fn dir() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/complexity")
}

fn facts_of(path: &Path) -> (Lang, String, FileFacts) {
    let text = std::fs::read_to_string(path).unwrap();
    let lang = Lang::for_path(path.to_str().unwrap()).unwrap();
    let facts = extract(lang, &text, false, DEFAULT_MAX_PARSE_BYTES);
    (lang, text, facts)
}

fn metrics(s: &SymbolFact) -> Option<Metrics> {
    Metrics::unpack(s.metrics)
}

/// `(marker line, expected)` for every `cx cyclo=.. cog=.. nest=..` comment.
fn markers(text: &str) -> Vec<(u32, Metrics)> {
    let re = regex::Regex::new(r"cx cyclo=(\d+) cog=(\d+) nest=(\d+)").unwrap();
    text.lines()
        .enumerate()
        .filter_map(|(i, l)| {
            let c = re.captures(l)?;
            Some((
                i as u32 + 1,
                Metrics {
                    cyclomatic: c[1].parse().unwrap(),
                    cognitive: c[2].parse().unwrap(),
                    max_nesting: c[3].parse().unwrap(),
                },
            ))
        })
        .collect()
}

fn fixtures() -> Vec<PathBuf> {
    let mut out: Vec<PathBuf> = std::fs::read_dir(dir())
        .unwrap()
        .map(|e| e.unwrap().path())
        .filter(|p| p.is_file())
        .collect();
    out.sort();
    out
}

/// The callable a marker on `line` describes: the first one named after it.
fn marked(facts: &FileFacts, line: u32) -> Option<&SymbolFact> {
    facts
        .symbols
        .iter()
        .filter(|s| s.is_callable() && s.name_line > line)
        .min_by_key(|s| s.name_line)
}

#[test]
fn caret_fixtures_match_for_every_pack() {
    let mut covered = BTreeSet::new();
    let mut failures = Vec::new();
    for path in fixtures() {
        let (lang, text, facts) = facts_of(&path);
        if !lang.has_grammar() {
            continue;
        }
        let name = path.file_name().unwrap().to_string_lossy().to_string();
        assert_eq!(facts.engine, "tree_sitter", "{name}");
        assert!(!facts.parse_errors, "{name} parses with errors");
        let marks = markers(&text);
        assert!(!marks.is_empty(), "{name} has no markers");
        for (line, want) in marks {
            let Some(s) = marked(&facts, line) else {
                failures.push(format!("{name}:{line}: no callable after the marker"));
                continue;
            };
            let got = metrics(s);
            if got != Some(want) {
                failures.push(format!(
                    "{name}:{line} {}: want {want:?}, got {got:?}",
                    s.qualified_name
                ));
            }
        }
        covered.insert(lang.name());
    }
    assert!(failures.is_empty(), "{}", failures.join("\n"));
    let packs: BTreeSet<&str> = xmustard_core::index::lang::PACKS
        .iter()
        .filter(|p| p.grammar.is_some())
        .map(|p| p.name)
        .collect();
    assert_eq!(covered, packs, "every compiled pack has a caret fixture");
}

/// A callable's own text: its declaration minus the callables declared inside it.
fn own_text(facts: &FileFacts, text: &str, s: &SymbolFact) -> String {
    let mut own = text[s.start_byte as usize..s.end_byte as usize].to_string();
    for inner in facts.symbols.iter().filter(|o| {
        o.is_callable()
            && s.start_byte <= o.start_byte
            && o.end_byte <= s.end_byte
            && (o.start_byte, o.end_byte) != (s.start_byte, s.end_byte)
    }) {
        let (a, b) = (
            (inner.start_byte - s.start_byte) as usize,
            (inner.end_byte - s.start_byte) as usize,
        );
        own.replace_range(a..b, &" ".repeat(b - a));
    }
    own
}

/// Comments and string literals, blanked: a keyword in prose is not a branch.
fn code_only(lang: Lang, text: &str) -> String {
    let line_comment = match lang {
        Lang::Python | Lang::Ruby | Lang::Bash => "#",
        _ => "//",
    };
    text.lines()
        .map(|l| {
            let l = l.split(line_comment).next().unwrap_or("");
            let re = regex::Regex::new(r#""[^"]*"|'[^']*'"#).unwrap();
            re.replace_all(l, "\"\"").into_owned()
        })
        .collect::<Vec<_>>()
        .join("\n")
}

#[test]
fn no_callable_reads_cyclomatic_one_while_its_text_branches() {
    let keyword = regex::Regex::new(
        r"\b(if|while|case|when|catch|except|rescue|elif|elsif|until|guard)\b|&&|\|\|",
    )
    .unwrap();
    let lang_dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/lang");
    let mut paths = fixtures();
    paths.extend(
        std::fs::read_dir(&lang_dir)
            .unwrap()
            .map(|e| e.unwrap().path())
            .filter(|p| p.extension().is_some_and(|e| e != "golden")),
    );
    let mut checked = 0;
    let mut failures = Vec::new();
    for path in paths {
        let (lang, text, facts) = facts_of(&path);
        if !lang.has_grammar() || facts.engine != "tree_sitter" {
            continue;
        }
        for s in facts.symbols.iter().filter(|s| s.is_callable()) {
            let Some(m) = metrics(s) else { continue };
            checked += 1;
            let own = code_only(lang, &own_text(&facts, &text, s));
            if m.cyclomatic == 1
                && let Some(k) = keyword.find(&own)
            {
                failures.push(format!(
                    "{}: {} reads cyclomatic 1 but has `{}`",
                    path.display(),
                    s.qualified_name,
                    k.as_str()
                ));
            }
        }
    }
    assert!(checked > 100, "only {checked} callables were checked");
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

fn symbol<'a>(facts: &'a FileFacts, qualified: &str) -> &'a SymbolFact {
    facts
        .symbols
        .iter()
        .find(|s| s.qualified_name == qualified)
        .unwrap_or_else(|| panic!("no symbol {qualified}"))
}

// A named function declared inside another is its own frame: its branches never count
// toward its parent, while an anonymous closure nests its parent's body.
#[test]
fn named_nested_callables_are_their_own_frames() {
    for (file, outer, inner) in [
        ("sample.go", "outer", "outer.inner"),
        ("sample.py", "outer", "outer.inner"),
        ("sample.ts", "outer", "outer.inner"),
        ("sample.rs", "outer", "outer.inner"),
    ] {
        let (_, _, facts) = facts_of(&dir().join(file));
        let o = metrics(symbol(&facts, outer)).unwrap();
        let i = metrics(symbol(&facts, inner)).unwrap();
        assert_eq!((o.cyclomatic, o.cognitive), (2, 1), "{file} outer");
        assert_eq!(
            (i.cyclomatic, i.cognitive, i.max_nesting),
            (3, 3, 2),
            "{file} inner"
        );
    }
    let (_, _, facts) = facts_of(&dir().join("sample.go"));
    // `run(func() { for { if } })`: the literal nests, so the if weighs 3
    assert_eq!(
        metrics(symbol(&facts, "each")).unwrap(),
        Metrics {
            cyclomatic: 3,
            cognitive: 5,
            max_nesting: 3
        }
    );
}

// else-if adds a flat 1 and no nesting; the closing else adds 1; nesting inside an
// else-if body is the if's own level.
#[test]
fn else_if_is_flat_and_the_breakdown_explains_the_count() {
    let path = dir().join("sample.go");
    let (lang, text, facts) = facts_of(&path);
    let g = symbol(&facts, "grade");
    let b = complexity_breakdown(lang, &text, g.start_byte, g.end_byte).unwrap();
    let kinds: Vec<(&str, u32, u32)> = b
        .contributions
        .iter()
        .map(|c| (c.kind, c.weight, c.nesting))
        .collect();
    assert_eq!(
        kinds,
        vec![
            ("if", 1, 0),
            ("else_if", 1, 0),
            ("else_if", 1, 0),
            ("else", 1, 0)
        ]
    );
    assert_eq!(b.metrics, metrics(g).unwrap());
    // every breakdown sums to the stored cognitive number
    for s in facts.symbols.iter().filter(|s| s.metrics != 0) {
        let b = complexity_breakdown(lang, &text, s.start_byte, s.end_byte).unwrap();
        let sum: u32 = b.contributions.iter().map(|c| c.weight).sum();
        assert_eq!(sum, metrics(s).unwrap().cognitive, "{}", s.qualified_name);
        assert_eq!(b.metrics.pack(), s.metrics, "{}", s.qualified_name);
    }
    let n = symbol(&facts, "nested");
    let b = complexity_breakdown(lang, &text, n.start_byte, n.end_byte).unwrap();
    let weights: Vec<(u32, &str, u32)> = b
        .contributions
        .iter()
        .map(|c| (c.line, c.kind, c.weight))
        .collect();
    assert_eq!(
        weights,
        vec![(11, "loop", 1), (12, "if", 2), (13, "loop", 3)]
    );
    // a range that declares no callable has no breakdown, and says so
    assert_eq!(
        complexity_breakdown(lang, &text, 0, 7),
        Err("no callable with a body is declared at the indexed span")
    );
}

// A breakdown that cannot be recomputed names its own cause: explain passes it on as
// `contributions_unavailable`, so a file past the parse bounds is not confused with a
// span the walk could not place.
#[test]
fn a_missing_breakdown_names_its_cause() {
    let mut big = String::from("package p\n\nfunc f(a bool) {\n\tif a {\n\t}\n}\n");
    while big.len() <= MAX_SEGMENTED_BYTES {
        big.push_str("// padding past the parse bounds\n");
    }
    assert_eq!(
        complexity_breakdown(Lang::Go, &big, 13, 40),
        Err("the file is past the parse bounds")
    );
    // between the parse and the segmented bounds, with segmentation turned on by the
    // operator, the breakdown comes from the window that declares the callable
    // (G-SEGPARSE); off, the default, the file is past the bounds as before
    let on = ParseBounds::segmented();
    let mut seg = String::from("package p\n\nfunc g() {}\n\n");
    let mut i = 0;
    while seg.len() <= 2 * DEFAULT_MAX_PARSE_BYTES {
        seg.push_str(&format!("func pad{i}(x int) int {{\n\treturn x\n}}\n\n"));
        i += 1;
    }
    let at = seg.len();
    seg.push_str("func f(a bool) {\n\tif a {\n\t}\n}\n");
    let facts = extract_with_bounds(Lang::Go, &seg, false, on);
    assert!(facts.segmented && !facts.partial_lexical);
    let f = symbol(&facts, "f");
    assert_eq!(f.start_byte as usize, at);
    assert_eq!(
        complexity_breakdown(Lang::Go, &seg, f.start_byte, f.end_byte),
        Err("the file is past the parse bounds")
    );
    let b = complexity_breakdown_with(Lang::Go, &seg, f.start_byte, f.end_byte, on).unwrap();
    let alone = "package p\n\nfunc f(a bool) {\n\tif a {\n\t}\n}\n";
    let fa = symbol(
        &extract(Lang::Go, alone, false, DEFAULT_MAX_PARSE_BYTES),
        "f",
    )
    .clone();
    let a = complexity_breakdown(Lang::Go, alone, fa.start_byte, fa.end_byte).unwrap();
    assert_eq!(b.metrics, a.metrics);
    assert_eq!(b.contributions.len(), a.contributions.len());
    let shift = f.start_line - fa.start_line;
    assert!(
        b.contributions
            .iter()
            .zip(&a.contributions)
            .all(|(x, y)| x.line == y.line + shift)
    );
    // in the segmented range, a callable whose window was extracted lexically says so,
    // rather than that no callable is declared there
    let mut part = String::from("package p\n\nfunc g() {}\n\nfunc huge(a bool) {\n");
    while part.len() <= DEFAULT_MAX_PARSE_BYTES + (8 << 10) {
        part.push_str("\tif a {\n\t\tsomeRatherLongFunctionName(anotherRatherLongArgument)\n\t}\n");
    }
    part.push_str("}\n\nfunc tail() {}\n");
    let facts = extract_with_bounds(Lang::Go, &part, false, on);
    assert!(facts.segmented && facts.partial_lexical);
    let huge = symbol(&facts, "huge");
    assert_eq!(
        complexity_breakdown_with(Lang::Go, &part, huge.start_byte, huge.end_byte, on),
        Err("the file was parsed in windows and the callable's window was extracted lexically")
    );
    // in the segmented range, a file that cannot be read in windows (its brackets do
    // not balance) is past the bounds, as the index extracts it lexically whole; it was
    // never given to the parser
    let mut stray = String::from("package p\n\nfunc f(a bool) {\n\tif a {\n\t}\n}\n}\n");
    while stray.len() <= 2 * DEFAULT_MAX_PARSE_BYTES {
        stray.push_str("func pad(x int) int {\n\treturn x\n}\n\n");
    }
    assert!(extract_with_bounds(Lang::Go, &stray, false, on).lexical_fallback);
    assert_eq!(
        complexity_breakdown_with(Lang::Go, &stray, 13, 40, on),
        Err("the file is past the parse bounds")
    );
    let small = "package p\n\nfunc f(a bool) {\n\tif a {\n\t}\n}\n";
    let facts = extract(Lang::Go, small, false, DEFAULT_MAX_PARSE_BYTES);
    let f = symbol(&facts, "f");
    assert!(complexity_breakdown(Lang::Go, small, f.start_byte, f.end_byte).is_ok());
    assert_eq!(
        complexity_breakdown(Lang::Go, small, f.start_byte, f.end_byte - 1),
        Err("no callable with a body is declared at the indexed span")
    );
}

#[test]
fn direct_recursion_counts_each_call() {
    for (file, name) in [
        ("sample.go", "fact"),
        ("sample.py", "fact"),
        ("sample.py", "Tree.depth"),
        ("sample.rs", "Tree.depth"),
        ("sample.ts", "Tree.depth"),
        ("Sample.java", "Sample.fact"),
        ("sample.kt", "Sample.fact"),
        ("sample.cpp", "Tree.depth"),
        ("sample.cpp", "size"),
    ] {
        let path = dir().join(file);
        let (lang, text, facts) = facts_of(&path);
        let s = symbol(&facts, name);
        let b = complexity_breakdown(lang, &text, s.start_byte, s.end_byte)
            .unwrap_or_else(|e| panic!("{file} {name}: {e}"));
        let rec: Vec<&str> = b
            .contributions
            .iter()
            .map(|c| c.kind)
            .filter(|k| *k == "recursion")
            .collect();
        assert_eq!(rec, vec!["recursion"], "{file} {name}");
    }
}

// A method recurses through its receiver (Go's `t.depth`, Python's `cls.count`); where
// an unqualified call cannot reach a method (Go, Python, JS/TS), a call of the free
// function sharing its name is not recursion.
#[test]
fn recursion_follows_the_receiver() {
    for (file, name, kind, want) in [
        ("sample.go", "depth", "Method", 1),
        ("sample.py", "count", "Method", 1),
        ("sample.go", "Close", "Method", 0),
        ("sample.py", "len", "Method", 0),
        ("sample.ts", "size", "Method", 0),
    ] {
        let path = dir().join(file);
        let (lang, text, facts) = facts_of(&path);
        let s = facts
            .symbols
            .iter()
            .find(|s| s.name == name && s.kind == kind)
            .unwrap_or_else(|| panic!("{file}: no {kind} {name}"));
        let b = complexity_breakdown(lang, &text, s.start_byte, s.end_byte).unwrap();
        let rec = b
            .contributions
            .iter()
            .filter(|c| c.kind == "recursion")
            .count();
        assert_eq!(rec, want, "{file} {name}");
    }
}

// A static method has no receiver: the first parameter of a Python `@staticmethod` is an
// argument, so `n.tally()` is not recursion. A static method recurses through the name
// of the class that declares it (`Counter.fact`, `Sample.fall`).
#[test]
fn static_methods_recurse_through_their_class_not_their_first_parameter() {
    for (file, name, want) in [
        ("sample.py", "Counter.tally", 0),
        ("sample.py", "Counter.again", 0),
        ("sample.py", "Counter.fact", 1),
        ("sample.py", "Counter.again_self", 0),
        ("sample.py", "detached", 0),
        ("sample.ts", "Counter.fact", 1),
        ("Sample.java", "Sample.fall", 1),
    ] {
        let (lang, text, facts) = facts_of(&dir().join(file));
        let s = symbol(&facts, name);
        let b = complexity_breakdown(lang, &text, s.start_byte, s.end_byte).unwrap();
        let rec = b
            .contributions
            .iter()
            .filter(|c| c.kind == "recursion")
            .count();
        assert_eq!(rec, want, "{file} {name}");
    }
}

// A Python callable spans its `function_definition`, decorators outside: the walk reads
// `@staticmethod` from the `decorated_definition` parent and measures the def's body.
// A tags change that widened the span to the decorators would drop every decorated
// method's metrics; this fails first.
#[test]
fn python_callables_span_their_function_definition() {
    let (lang, text, facts) = facts_of(&dir().join("sample.py"));
    let mut parser = tree_sitter::Parser::new();
    parser.set_language(&lang.grammar().unwrap()).unwrap();
    let tree = parser.parse(&text, None).unwrap();
    for name in ["Tree.count", "Counter.fact", "Counter.again"] {
        let s = symbol(&facts, name);
        let node = tree
            .root_node()
            .descendant_for_byte_range(s.start_byte as usize, s.end_byte as usize)
            .unwrap();
        assert_eq!(
            (node.kind(), node.start_byte(), node.end_byte()),
            (
                "function_definition",
                s.start_byte as usize,
                s.end_byte as usize
            ),
            "{name}"
        );
        assert_eq!(
            node.parent().unwrap().kind(),
            "decorated_definition",
            "{name}"
        );
        assert!(metrics(s).is_some(), "{name}");
    }
}

/// Milliseconds the complexity walk alone takes over `text`, best of `reps` (the parse
/// and the extraction are not timed).
fn walk_ms(lang: Lang, text: &str, reps: u32) -> f64 {
    let facts = extract(lang, text, false, DEFAULT_MAX_PARSE_BYTES);
    assert_eq!(facts.engine, "tree_sitter");
    let mut parser = tree_sitter::Parser::new();
    parser.set_language(&lang.grammar().unwrap()).unwrap();
    let tree = parser.parse(text, None).unwrap();
    let mut best = f64::MAX;
    for _ in 0..reps {
        let mut f = facts.clone();
        let t = Instant::now();
        annotate(lang, tree.root_node(), text.as_bytes(), &mut f, None);
        best = best.min(t.elapsed().as_secs_f64() * 1e3);
    }
    best
}

// The walk reads a node's ancestors and previous sibling from its own stack, never from
// `Node::parent` or `Node::prev_sibling`, which tree-sitter answers by descending from the
// root: a left-nested `x && x && ...` chain, as deep as it is long, is walked in about the
// time of a flat body of the same tokens, not in time quadratic in its depth.
#[test]
fn a_deep_logical_chain_is_walked_in_linear_time() {
    // `&&x` is three tokens: 7,000 of them stay within MAX_PARSE_TOKENS
    let n = 7_000;
    let chain = format!(
        "package p\n\nfunc f(x bool) bool {{\n\treturn x{}\n}}\n",
        "&&x".repeat(n)
    );
    let flat = format!(
        "package p\n\nfunc f(x bool) bool {{\n{}\treturn x\n}}\n",
        "\tx = x\n".repeat(n)
    );
    let facts = extract(Lang::Go, &chain, false, DEFAULT_MAX_PARSE_BYTES);
    let m = metrics(symbol(&facts, "f")).unwrap();
    // 7,001 saturates at 4,095; one operator kind is one sequence
    assert_eq!((m.cyclomatic, m.cognitive), (4095, 1));
    // best of five, the two bodies alternating, so a load burst on a busy machine slows
    // both rather than one: the quadratic walk was over 250 times the flat body
    let (mut deep, mut wide) = (f64::MAX, f64::MAX);
    for _ in 0..5 {
        deep = deep.min(walk_ms(Lang::Go, &chain, 1));
        wide = wide.min(walk_ms(Lang::Go, &flat, 1));
    }
    eprintln!("walk: chain of {n} operators {deep:.2} ms, flat body {wide:.2} ms");
    assert!(
        deep < 20.0 * wide.max(1.0),
        "the chain took {deep:.2} ms, the flat body {wide:.2} ms"
    );
}

// Each field saturates: a function of 4,200 ifs reads 4095 for both counts.
#[test]
fn counts_saturate_at_twelve_bits() {
    let mut src = String::from("package p\n\nfunc big(a bool) {\n");
    for _ in 0..4200 {
        src.push_str("if a {\n}\n");
    }
    src.push_str("}\n");
    let facts = extract(Lang::Go, &src, false, DEFAULT_MAX_PARSE_BYTES);
    assert_eq!(facts.engine, "tree_sitter");
    let m = metrics(symbol(&facts, "big")).unwrap();
    assert_eq!((m.cyclomatic, m.cognitive, m.max_nesting), (4095, 4095, 1));
    let packed = Metrics {
        cyclomatic: 70_000,
        cognitive: 70_000,
        max_nesting: 999,
    }
    .pack();
    assert_eq!(packed, u32::MAX);
    assert_eq!(
        Metrics::unpack(packed),
        Some(Metrics {
            cyclomatic: 4095,
            cognitive: 4095,
            max_nesting: 255
        })
    );
    assert_eq!(Metrics::unpack(0), None);
}

// Non-callables, signatures without a body and lexically extracted files carry none.
#[test]
fn only_callables_with_a_body_are_measured() {
    for (file, none) in [
        ("sample.ts", "Shape.area"),
        ("sample.rs", "Shape.area"),
        ("Sample.java", "Shape.area"),
        ("sample.kt", "Shape.area"),
        ("Sample.cs", "IShape.Area"),
    ] {
        let (_, _, facts) = facts_of(&dir().join(file));
        assert_eq!(symbol(&facts, none).metrics, 0, "{file} {none}");
        for s in facts.symbols.iter().filter(|s| !s.is_callable()) {
            assert_eq!(s.metrics, 0, "{file} {}", s.qualified_name);
        }
    }
    let text = std::fs::read_to_string(dir().join("sample.go")).unwrap();
    // past a 16-byte parse bound with segmentation off: the whole file lexically
    let bounds = ParseBounds::new(16, 0);
    let lexical = extract_with_bounds(Lang::Go, &text, false, bounds);
    assert_ne!(lexical.engine, "tree_sitter");
    assert!(lexical.symbols.iter().all(|s| s.metrics == 0));
}

/// `name<TAB>cyclomatic<TAB>cognitive` rows recorded from an external tool.
fn oracle(file: &str) -> Vec<(String, u32, u32)> {
    std::fs::read_to_string(dir().join("oracle").join(file))
        .unwrap()
        .lines()
        .filter(|l| !l.starts_with('#') && !l.trim().is_empty())
        .map(|l| {
            let f: Vec<&str> = l.split('\t').collect();
            (
                f[0].to_string(),
                f[1].parse().unwrap(),
                f[2].parse().unwrap(),
            )
        })
        .collect()
}

// gocyclo and gocognit (Go) and fallow (TypeScript) agree with every function of the
// oracle fixtures.
#[test]
fn oracle_tools_agree_on_go_and_typescript() {
    for (source, golden) in [("oracle.go", "go.tsv"), ("oracle.ts", "ts.tsv")] {
        let (_, _, facts) = facts_of(&dir().join("oracle").join(source));
        let rows = oracle(golden);
        assert!(rows.len() >= 10, "{golden} has {} rows", rows.len());
        let mut failures = Vec::new();
        for (name, cyclo, cog) in rows {
            // the tools name a method by its simple name
            let s = facts
                .symbols
                .iter()
                .find(|s| s.is_callable() && s.name == name)
                .unwrap_or_else(|| panic!("{source}: no callable {name}"));
            let m = metrics(s).unwrap();
            if (m.cyclomatic, m.cognitive) != (cyclo, cog) {
                failures.push(format!(
                    "{source} {name}: oracle {cyclo}/{cog}, xMustard {}/{}",
                    m.cyclomatic, m.cognitive
                ));
            }
        }
        assert!(failures.is_empty(), "{}", failures.join("\n"));
    }
}

/// Every source file under `root`, skipping dependency, build and VCS directories.
fn source_files(root: &Path, out: &mut Vec<(PathBuf, Lang)>) {
    let Ok(dir) = std::fs::read_dir(root) else {
        return;
    };
    let mut entries: Vec<PathBuf> = dir.filter_map(|e| e.ok().map(|e| e.path())).collect();
    entries.sort();
    for p in entries {
        let name = p
            .file_name()
            .unwrap_or_default()
            .to_string_lossy()
            .to_string();
        if p.is_dir() {
            if !matches!(
                name.as_str(),
                ".git" | "node_modules" | "target" | "dist" | "vendor"
            ) {
                source_files(&p, out);
            }
        } else if let Some(lang) = p.to_str().and_then(Lang::for_path) {
            out.push((p, lang));
        }
    }
}

/// `(files, parsed, extraction ms, walk ms)` over `files`, each file's time the best of
/// `reps`. Extraction runs the walk; the walk alone is timed on a separate parse.
fn extraction_time(files: &[(PathBuf, Lang)], reps: u32) -> (usize, usize, f64, f64) {
    let (mut n, mut parsed, mut extract_ms, mut walk_total) = (0, 0, 0.0, 0.0);
    for (path, lang) in files {
        let Ok(text) = std::fs::read_to_string(path) else {
            continue;
        };
        n += 1;
        let mut best = f64::MAX;
        let mut facts = FileFacts::default();
        for _ in 0..reps {
            let t = Instant::now();
            facts = extract(*lang, &text, false, DEFAULT_MAX_PARSE_BYTES);
            best = best.min(t.elapsed().as_secs_f64() * 1e3);
        }
        extract_ms += best;
        if facts.engine != "tree_sitter" {
            continue;
        }
        parsed += 1;
        walk_total += walk_ms(*lang, &text, reps);
    }
    (n, parsed, extract_ms, walk_total)
}

/// The extraction-time cost of the complexity walk on the gold repos (the H-COMPLEX
/// target is +10% or less): the retrieval gold repo, this repository's `api-go` and
/// `rust-core/src`, and the reference corpora under `XM_EXTRACT_CORPORA` (one directory
/// per corpus). Extraction with the walk is timed per file, the walk alone on a separate
/// parse, each the best of `XM_EXTRACT_REPS` (default 3); without the walk is their
/// difference. `cargo test --release --test complexity -- --ignored extraction_time
/// --nocapture`.
#[test]
#[ignore]
fn extraction_time_on_the_gold_repos() {
    let manifest = Path::new(env!("CARGO_MANIFEST_DIR"));
    let repo = manifest.parent().unwrap();
    let mut corpora: Vec<(String, PathBuf)> = vec![
        ("bench-gold".into(), repo.join("scripts/bench/gold/repo")),
        ("api-go".into(), repo.join("api-go")),
        ("rust-core".into(), manifest.join("src")),
    ];
    if let Ok(dir) = std::env::var("XM_EXTRACT_CORPORA") {
        let mut more: Vec<PathBuf> = std::fs::read_dir(&dir)
            .unwrap()
            .map(|e| e.unwrap().path())
            .filter(|p| p.is_dir())
            .collect();
        more.sort();
        for p in more {
            corpora.push((p.file_name().unwrap().to_string_lossy().into(), p));
        }
    }
    let reps: u32 = std::env::var("XM_EXTRACT_REPS")
        .ok()
        .and_then(|v| v.parse().ok())
        .unwrap_or(3);
    let (mut all_extract, mut all_walk) = (0.0, 0.0);
    println!("corpus\tfiles\tparsed\textract_ms\twalk_ms\twithout_walk_ms\tdelta_pct");
    for (name, root) in corpora {
        let mut files = Vec::new();
        source_files(&root, &mut files);
        let (n, parsed, extract_ms, walk) = extraction_time(&files, reps);
        all_extract += extract_ms;
        all_walk += walk;
        let without = extract_ms - walk;
        println!(
            "{name}\t{n}\t{parsed}\t{extract_ms:.1}\t{walk:.1}\t{without:.1}\t{:.2}",
            100.0 * walk / without.max(f64::MIN_POSITIVE)
        );
    }
    let without = all_extract - all_walk;
    let pct = 100.0 * all_walk / without;
    println!("all\t\t\t{all_extract:.1}\t{all_walk:.1}\t{without:.1}\t{pct:.2}");
    assert!(pct <= 10.0, "the walk adds {pct:.2}% to extraction");
}

/// Prints the syntax tree of every fixture (kinds, fields, named or not): the tool for
/// writing a pack's `MetricKinds`. `cargo test --test complexity -- --ignored
/// dump_fixture_trees --nocapture`.
#[test]
#[ignore]
fn dump_fixture_trees() {
    let only = std::env::var("XM_DUMP").unwrap_or_default();
    for path in fixtures() {
        let name = path.file_name().unwrap().to_string_lossy().to_string();
        if !only.is_empty() && !name.contains(&only) {
            continue;
        }
        let (lang, text, _) = facts_of(&path);
        let Some(grammar) = lang.grammar() else {
            continue;
        };
        let mut parser = tree_sitter::Parser::new();
        parser.set_language(&grammar).unwrap();
        let tree = parser.parse(&text, None).unwrap();
        println!("==== {name}");
        if std::env::var("XM_REFS").is_ok() {
            let facts = extract(lang, &text, false, DEFAULT_MAX_PARSE_BYTES);
            for r in &facts.refs {
                println!(
                    "ref {} line={} kind={} sym={:?} qual={:?}",
                    facts.names[r.name_idx()],
                    r.line(),
                    r.kind(),
                    r.symbol()
                        .map(|s| facts.symbols[s as usize].qualified_name.clone()),
                    r.qual_idx().map(|q| facts.names[q].clone())
                );
            }
            continue;
        }
        dump(tree.root_node(), None, 0);
    }
}

fn dump(n: tree_sitter::Node<'_>, field: Option<&str>, depth: usize) {
    let field = field.map(|f| format!("{f}: ")).unwrap_or_default();
    let label = if n.is_named() {
        n.kind().to_string()
    } else {
        format!("{:?}", n.kind())
    };
    println!(
        "{}{field}{label} @{}",
        "  ".repeat(depth),
        n.start_position().row + 1
    );
    let mut c = n.walk();
    if c.goto_first_child() {
        loop {
            dump(c.node(), c.field_name(), depth + 1);
            if !c.goto_next_sibling() {
                break;
            }
        }
    }
}
