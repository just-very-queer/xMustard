//! Segmented parsing of large grammar files (G-SEGPARSE).
//!
//! The oracle is one whole-file tree-sitter parse of the same text without the parse
//! guards (`oracle_whole_file`): a file between `max_parse_bytes` and
//! `max_segmented_bytes`, parsed in windows of top-level units, must give the facts and
//! UIDs that parse gives. The fixtures are generated (deterministically) to hold the
//! constructs a cut could break: doc comments above a declaration, decorators and
//! attributes, multi-line literals holding declaration-shaped text, Go methods far from
//! their receiver type, a TypeScript `export { }` clause naming declarations from
//! earlier windows, and a Rust test module.

use std::collections::BTreeMap;
use std::fmt::Write as _;

use xmustard_core::index::extract::{
    DEFAULT_MAX_PARSE_BYTES, DEFAULT_MAX_SEGMENTED_BYTES, Lang, MAX_SEGMENTED_BYTES, ParseBounds,
    body_hashes, extract_symbols, extract_with_body_hashes, extract_with_bounds, oracle_whole_file,
};
use xmustard_core::index::facts::{FileFacts, SymbolFact};

/// Extract `text` the way the index does with segmentation turned on by the operator (up
/// to [`MAX_SEGMENTED_BYTES`]; it is off by default, `DEFAULT_MAX_SEGMENTED_BYTES`).
fn extract(lang: Lang, text: &str, invalid: bool, max_parse_bytes: usize) -> FileFacts {
    extract_with_bounds(
        lang,
        text,
        invalid,
        ParseBounds::new(max_parse_bytes, MAX_SEGMENTED_BYTES),
    )
}

/// A reference with its names spelled out, so name tables built in another order compare.
type Ref = (String, u32, u32, u32, i32, u8, u8, Option<String>);

fn refs(f: &FileFacts) -> Vec<Ref> {
    let mut v: Vec<Ref> = f
        .refs
        .iter()
        .map(|r| {
            (
                f.names[r.name_idx()].clone(),
                r.1,
                r.2,
                r.3,
                r.4,
                r.5,
                r.6,
                r.qual_idx().map(|q| f.names[q].clone()),
            )
        })
        .collect();
    v.sort();
    v
}

fn imports(f: &FileFacts) -> Vec<String> {
    let mut v: Vec<String> = f.imports.iter().map(|i| format!("{i:?}")).collect();
    v.sort();
    v
}

/// The first symbol that differs, for a readable failure.
fn first_symbol_diff(a: &[SymbolFact], b: &[SymbolFact]) -> String {
    for (i, (x, y)) in a.iter().zip(b).enumerate() {
        if x != y {
            return format!("symbol {i}:\n segmented {x:?}\n whole     {y:?}");
        }
    }
    format!("lengths {} vs {}", a.len(), b.len())
}

/// Extract `text` the way the index does and require the whole-file oracle's facts.
fn assert_oracle(lang: Lang, text: &str) -> FileFacts {
    assert!(text.len() > DEFAULT_MAX_PARSE_BYTES, "{} bytes", text.len());
    assert!(text.len() <= MAX_SEGMENTED_BYTES, "{} bytes", text.len());
    let seg = extract(lang, text, false, DEFAULT_MAX_PARSE_BYTES);
    let whole = oracle_whole_file(lang, text).expect("whole-file parse");
    assert!(seg.segmented, "{lang:?} was not segmented");
    assert!(!seg.partial_lexical, "{lang:?}: a window fell back");
    assert!(!seg.lexical_fallback);
    assert_eq!(seg.engine, "tree_sitter");
    assert!(!whole.parse_errors, "{lang:?} fixture does not parse");
    assert_eq!(
        (
            seg.parse_errors,
            seg.nesting_truncated,
            seg.symbols_truncated
        ),
        (
            whole.parse_errors,
            whole.nesting_truncated,
            whole.symbols_truncated
        )
    );
    assert!(
        seg.symbols == whole.symbols,
        "{lang:?}: {}",
        first_symbol_diff(&seg.symbols, &whole.symbols)
    );
    let (sr, wr) = (refs(&seg), refs(&whole));
    if sr != wr {
        let only_seg: Vec<_> = sr.iter().filter(|r| !wr.contains(r)).take(5).collect();
        let only_whole: Vec<_> = wr.iter().filter(|r| !sr.contains(r)).take(5).collect();
        panic!(
            "{lang:?}: refs differ ({} vs {}); only segmented {only_seg:?}; only whole {only_whole:?}",
            sr.len(),
            wr.len()
        );
    }
    assert_eq!(imports(&seg), imports(&whole), "{lang:?} imports");
    assert_eq!(seg.chunks, whole.chunks, "{lang:?} chunks");
    assert_eq!(seg.line_count, whole.line_count);
    let mut names = seg.names.clone();
    let mut wnames = whole.names.clone();
    names.sort();
    wnames.sort();
    assert_eq!(names, wnames, "{lang:?} name tables");
    assert!(
        seg.symbols.len() > 200,
        "{lang:?}: {} symbols",
        seg.symbols.len()
    );
    seg
}

// ---------------------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------------------

/// Statements without declarations, so a fixture's symbol density stays realistic.
fn ts_body(i: usize) -> String {
    let mut b = String::new();
    for k in 0..12 {
        let _ = writeln!(
            b,
            "  total = total * {k} + Math.max(total, {i}) - offset.length;"
        );
    }
    b
}

fn ts_unit(i: usize) -> String {
    match i % 6 {
        0 => format!(
            "/**\n * Computes the {i}th value.\n * function ghost{i}() {{ is not code }}\n */\nexport function compute{i}(a: number, b: string): number {{\n{body}  if (a > {i}) {{\n    return a + b.length;\n  }}\n  for (let k = 0; k < a; k++) {{\n    a = helper{p}(a, k) ?? a;\n  }}\n  return a;\n}}\n\n",
            p = i.saturating_sub(6),
            body = ts_body(i)
        ),
        1 => format!(
            "@Component({{\n  selector: 'app-{i}',\n  template: `\n<div>\nexport class Fake{i} {{}}\n</div>\n`,\n}})\nexport class Widget{i} extends Base implements Shape {{\n  private count{i} = 0;\n  static readonly label = \"w{i}\";\n\n  constructor(private readonly svc: Service, name: string) {{\n    super(name);\n  }}\n\n  render(x: number): string {{\n    const msg = `value ${{x}}\n  function notReal() {{}}\n`;\n    return this.format(msg, x > {i} ? 'big' : 'small');\n  }}\n\n  format(s: string, tag: string): string {{\n    return s + tag + this.count{i};\n  }}\n}}\n\n"
        ),
        2 => format!(
            "export interface Shape{i} {{\n  area(): number;\n  name: string;\n  scale(by: number, around?: Point): Shape{i};\n}}\n\nexport type Pair{i} = [number, string] | {{ left: number; right: string }};\n\n"
        ),
        3 => format!(
            "enum Color{i} {{\n  Red = 1,\n  Green,\n  Blue = \"blue\",\n}}\n\nconst arrow{i} = (a: number, b: number): number =>\n  a * b + {i};\n\nlet counter{i} = 0\nfunction helper{i}(a: number, k: number): number {{\n  counter{i} += k;\n  return arrow{i}(a, k) + counter{i};\n}}\n\n"
        ),
        4 => format!(
            "namespace Space{i} {{\n  export function inner(a: string): string {{\n    return a.toUpperCase();\n  }}\n  export const value = inner('x');\n}}\n\nabstract class Abstract{i}<T> {{\n  abstract run(input: T): Promise<void>;\n  async start(input: T): Promise<void> {{\n{body}    try {{\n      await this.run(input);\n    }} catch (e) {{\n      console.error(e);\n    }} finally {{\n      this.stop();\n    }}\n  }}\n  stop(): void {{}}\n}}\n\n",
            body = ts_body(i)
        ),
        _ => format!(
            "// plain comment {i}\n// spanning two lines\ndeclare function external{i}(x: unknown): void;\n\nconst table{i}: Record<string, number> = {{\n  a: 1,\n  b: 2,\n}};\n\nfunction chained{i}() {{\n  return [1, 2, 3]\n    .map((x) => x * {i})\n    .filter((x) => x > 1);\n}}\n\n"
        ),
    }
}

fn ts_fixture(target: usize) -> (String, Vec<String>) {
    let prelude = "import { Service } from './service';\nimport * as path from 'path';\nimport type { Point, Base } from \"./geometry\";\n\nlet total = 0;\nconst offset = 'abc';\n\n";
    let mut text = String::from(prelude);
    let mut units = Vec::new();
    let mut i = 0;
    while text.len() < target {
        let u = ts_unit(i);
        text.push_str(&u);
        units.push(u);
        i += 1;
    }
    let tail = "export { compute0, helper3, Widget1 };\nexport default Widget1;\n";
    text.push_str(tail);
    units.push(tail.to_string());
    (text, units)
}

fn py_unit(i: usize) -> String {
    match i % 6 {
        0 => format!(
            "@register(\"handler{i}\")\n@retry(times=3,\n       delay=0.5)\ndef handler{i}(event, context=None, *args, **kwargs):\n    \"\"\"Handle event {i}.\n\ndef fake{i}():\n    pass\n\"\"\"\n    if event is None:\n        return None\n    elif event.kind == {i}:\n        return helper{p}(event)\n    for item in event.items:\n        if item:\n            continue\n    return [x for x in event.items if x]\n\n\n",
            p = i.saturating_sub(5)
        ),
        1 => format!(
            "class Model{i}(Base, metaclass=Meta):\n    \"\"\"A model.\"\"\"\n\n    field_{i} = Column(Integer)\n\n    def __init__(self, name, value={i}):\n        self.name = name\n        self.value = value\n\n    @property\n    def label(self):\n        return f\"{{self.name}}-{i}\"\n\n    @staticmethod\n    def build(raw):\n        return Model{i}(raw[\"name\"])\n\n    async def save(self, session):\n        async with session.begin():\n            await session.add(self)\n\n\n"
        ),
        2 => format!(
            "CONSTANT_{i} = {{\n    \"a\": 1,\n    \"b\": [\n        2, 3,\n    ],\n}}\n\nresult_{i} = compute(\n    CONSTANT_{i},\n    flag=True,\n)\n\n\n"
        ),
        3 => format!(
            "def helper{i}(event):\n    def inner(x):\n        return x * {i}\n    try:\n        value = inner(event.size)\n    except ValueError as err:\n        raise RuntimeError(\"bad\") from err\n    else:\n        return value\n    finally:\n        log(event)\n\n\n"
        ),
        // an import under `if TYPE_CHECKING:` and imports in a function body (G-PYIMPORT)
        5 => format!(
            "if TYPE_CHECKING:\n    from .models{i} import Model{i}Type\n    import collections.abc as cabc{i}\n\n\ndef lazy{i}(x):\n    import json\n    from .late import late{i}\n    return json.dumps(late{i}(x))\n\n\n"
        ),
        _ => format!(
            "if FEATURE_{i}:\n    def toggled{i}():\n        return True\nelse:\n    def toggled{i}():\n        return False\n\ntotal_{i} = 1 + \\\n    2\n\n\n"
        ),
    }
}

fn py_fixture(target: usize) -> String {
    let mut text = String::from(
        "\"\"\"Module docstring.\"\"\"\nimport os\nimport sys\nfrom typing import (\n    TYPE_CHECKING,\n    Any,\n    Optional,\n)\nfrom .base import Base, Column, Integer, Meta, compute, log, register, retry\n\n\n",
    );
    let mut i = 0;
    while text.len() < target {
        text.push_str(&py_unit(i));
        i += 1;
    }
    text.push_str("if __name__ == \"__main__\":\n    handler0(None)\n");
    text
}

fn go_unit(i: usize, types: usize) -> String {
    let t = i % types;
    match i % 5 {
        0 => format!(
            "// Get{i} returns a value.\n// func Fake{i}() {{ is a comment }}\nfunc (s *Server{t}) Get{i}(ctx context.Context, key string) (string, error) {{\n\tif key == \"\" {{\n\t\treturn \"\", fmt.Errorf(\"empty key %d\", {i})\n\t}}\n\tfor k := range s.items {{\n\t\tif k == key {{\n\t\t\treturn s.lookup(k), nil\n\t\t}}\n\t}}\n\treturn s.Get{i}(ctx, key[1:])\n}}\n\n"
        ),
        1 => format!(
            "const query{i} = `\nSELECT *\nfunc Fake{i}() {{\n}}\n`\n\nvar (\n\tcount{i}  int\n\tlabel{i} = \"x\"\n)\n\n"
        ),
        2 => format!(
            "type Handler{i} interface {{\n\tHandle(ctx context.Context, req *Request) error\n\tName() string\n}}\n\ntype Pair{i}[K comparable, V any] struct {{\n\tKey   K\n\tValue V\n}}\n\n"
        ),
        3 => format!(
            "func helper{i}(a, b int, rest ...string) int {{\n\tswitch {{\n\tcase a > b:\n\t\treturn a\n\tcase len(rest) > 0:\n\t\treturn b + len(rest)\n\tdefault:\n\t\treturn helper{i}(b, a)\n\t}}\n}}\n\n"
        ),
        _ => format!(
            "func (p Pair{q}[K, V]) Swap{i}() Pair{q}[K, V] {{\n\treturn p\n}}\n\nfunc (s Server{t}) value{i}() int {{\n\tdefer func() {{\n\t\t_ = recover()\n\t}}()\n\treturn len(s.items) +\n\t\t{i}\n}}\n\n",
            q = i - 2
        ),
    }
}

fn go_fixture(target: usize) -> String {
    let types = 6;
    let mut text = String::from(
        "// Package big is generated.\npackage big\n\nimport (\n\t\"context\"\n\t\"fmt\"\n)\n\n",
    );
    for t in 0..types {
        let _ = write!(
            text,
            "// Server{t} serves.\ntype Server{t} struct {{\n\titems map[string]int\n}}\n\nfunc (s *Server{t}) lookup(k string) string {{\n\treturn k\n}}\n\n"
        );
    }
    let mut i = 0;
    while text.len() < target {
        text.push_str(&go_unit(i, types));
        i += 1;
    }
    text
}

fn rs_unit(i: usize) -> String {
    match i % 5 {
        0 => format!(
            "/// A record.\n/// fn ghost() {{}} in a doc comment\n#[derive(Debug, Clone)]\n#[serde(rename_all = \"camelCase\")]\npub struct Record{i} {{\n    pub id: u64,\n    name: String,\n}}\n\nimpl Record{i} {{\n    pub fn new(id: u64, name: &str) -> Self {{\n        Self {{ id, name: name.to_string() }}\n    }}\n\n    fn depth(&self, n: u32) -> u32 {{\n        if n == 0 {{ 0 }} else {{ self.depth(n - 1) + 1 }}\n    }}\n}}\n\n"
        ),
        1 => format!(
            "pub trait Visitor{i} {{\n    fn visit(&mut self, node: &Node) -> bool;\n    fn leave(&mut self) {{}}\n}}\n\nimpl Visitor{i} for Walker {{\n    fn visit(&mut self, node: &Node) -> bool {{\n        match node.kind {{\n            Kind::A => true,\n            Kind::B | Kind::C => self.visit(node),\n            _ => false,\n        }}\n    }}\n}}\n\n"
        ),
        2 => format!(
            "const TEMPLATE_{i}: &str = r#\"\nfn fake_{i}() {{\n}}\n\"#;\n\nstatic COUNT_{i}: AtomicUsize = AtomicUsize::new({i});\n\nmacro_rules! make_{i} {{\n    ($x:expr) => {{\n        $x + {i}\n    }};\n}}\n\n"
        ),
        3 => format!(
            "pub enum Shape{i} {{\n    Circle {{ r: f64 }},\n    Square(f64),\n    Empty,\n}}\n\npub(crate) fn area{i}(s: &Shape{i}) -> f64 {{\n    match s {{\n        Shape{i}::Circle {{ r }} => 3.14 * r * r,\n        Shape{i}::Square(x) => x * x,\n        Shape{i}::Empty => 0.0,\n    }}\n}}\n\n"
        ),
        _ => format!(
            "mod inner_{i} {{\n    use super::*;\n\n    pub fn run(x: i32) -> i32 {{\n        x.checked_mul({i})\n            .unwrap_or_default()\n    }}\n}}\n\nfn generic_{i}<T: Clone + Default>(items: &[T]) -> Vec<T>\nwhere\n    T: std::fmt::Debug,\n{{\n    items.iter().cloned().collect()\n}}\n\n"
        ),
    }
}

fn rs_fixture(target: usize) -> String {
    let mut text = String::from(
        "//! Generated.\n#![allow(dead_code)]\n\nuse std::collections::HashMap;\nuse std::sync::atomic::{AtomicUsize, Ordering};\npub use crate::node::{Kind, Node, Walker};\n\n",
    );
    let mut i = 0;
    while text.len() < target - 600 {
        text.push_str(&rs_unit(i));
        i += 1;
    }
    text.push_str(
        "#[cfg(test)]\nmod tests {\n    use super::*;\n\n    #[test]\n    fn record_depth() {\n        assert_eq!(Record0::new(1, \"a\").depth(2), 2);\n    }\n}\n",
    );
    text
}

// ---------------------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------------------

#[test]
fn typescript_300k_equals_the_whole_file_parse() {
    let (text, _) = ts_fixture(300 << 10);
    let f = assert_oracle(Lang::TypeScript, &text);
    // the `export { }` clause names declarations from the first windows
    let exported = |q: &str| {
        f.symbols
            .iter()
            .find(|s| s.qualified_name == q)
            .unwrap()
            .exported
    };
    assert!(exported("helper3") && exported("compute0"));
    assert!(!exported("helper9"));
}

#[test]
fn python_150k_with_decorators_equals_the_whole_file_parse() {
    let text = py_fixture(150 << 10);
    let f = assert_oracle(Lang::Python, &text);
    // a decorator stays with its declaration: the declaration's lines start at it
    let h = f.symbols.iter().find(|s| s.name == "handler6").unwrap();
    let line = text.lines().nth(h.start_line as usize - 1).unwrap();
    assert!(line.starts_with("@register"), "{line}");
    // a docstring's declaration-shaped text is not a symbol
    assert!(!f.symbols.iter().any(|s| s.name.starts_with("fake")));
    // every window sees the prelude's `TYPE_CHECKING` import, so an import under the
    // guard, or in a function body, far past the first window keeps its kind (the
    // oracle comparison above checks every import row)
    let late = |kind: &str| {
        f.imports
            .iter()
            .filter(|i| i.kind == kind)
            .map(|i| i.line)
            .max()
            .unwrap_or(0)
    };
    let last_line = text.lines().count() as u32;
    assert!(
        late("import_type_checking") > last_line / 2,
        "{:?}",
        f.imports.len()
    );
    assert!(late("import_local") > last_line / 2);
}

/// A typing import past the prelude (after a `try:` import block and an `__all__`) is
/// in the first window only, and is not repeated; a `TYPE_CHECKING` block in a later
/// window still reads it, through the name or the module alias, as a whole-file parse
/// does (the oracle compares every import row, kind included).
#[test]
fn python_typing_import_past_the_prelude_guards_every_later_window() {
    let mut text = String::from(
        "\"\"\"Module docstring.\"\"\"\nimport os\n\ntry:\n    import ujson as json\nexcept ImportError:\n    import json\n\n__all__ = [\"handler0\"]\n\nfrom typing import TYPE_CHECKING, Any, Optional\nimport typing as tp\nfrom .base import Base, Column, Integer, Meta, compute, log, register, retry\n\n\n",
    );
    let mut i = 0;
    while text.len() < 150 << 10 {
        text.push_str(&py_unit(i));
        if i % 6 == 2 {
            let _ = write!(
                text,
                "if tp.TYPE_CHECKING:\n    import decimal as dec{i}\n\n\n"
            );
        }
        i += 1;
    }
    let f = assert_oracle(Lang::Python, &text);
    let last_line = text.lines().count() as u32;
    // the last guarded import through each spelling of the guard
    let late = |module: &str| {
        f.imports
            .iter()
            .filter(|i| i.kind == "import_type_checking" && i.module.starts_with(module))
            .map(|i| i.line)
            .max()
            .unwrap_or(0)
    };
    assert!(late(".models") > last_line / 2, "{:?}", f.imports.len());
    assert!(late("decimal") > last_line / 2);
}

/// The first window of a Python file is unfit (a top-level syntax error near the top),
/// so it is extracted lexically. The typing imports it holds, in the prelude or past
/// it, still guard the `if TYPE_CHECKING:` blocks of every later window: no guarded
/// import becomes a plain `import`, which the import-cycle check counts (main reads the
/// whole file lexically and stores them `import_indented`, which it leaves out).
#[test]
fn python_typing_import_in_a_lexical_first_window_still_guards_later_windows() {
    for head in [
        // in the prelude, which every later window repeats
        "from typing import TYPE_CHECKING\nimport typing as tp\nfrom .base import Base\n\n\n$ broken = 1\n\n\n",
        // past the prelude, in the lexical window only
        "import os\n\n\n$ broken = 1\n\n\nfrom typing import TYPE_CHECKING\nimport typing as tp\n\n\n",
    ] {
        let mut text = String::from(head);
        let mut i = 0;
        while text.len() < 150 << 10 {
            text.push_str(&py_unit(i));
            if i % 6 == 2 {
                let _ = write!(
                    text,
                    "if tp.TYPE_CHECKING:\n    import decimal as dec{i}\n\n\n"
                );
            }
            i += 1;
        }
        let seg = extract(Lang::Python, &text, false, DEFAULT_MAX_PARSE_BYTES);
        assert!(seg.segmented && seg.partial_lexical, "{head}");
        let guarded: Vec<_> = seg
            .imports
            .iter()
            .filter(|i| i.module.starts_with(".models") || i.module == "decimal")
            .collect();
        let late = guarded
            .iter()
            .filter(|i| i.kind == "import_type_checking")
            .count();
        assert!(
            guarded.len() > 40 && late > guarded.len() / 2,
            "{head}: {late} of {}",
            guarded.len()
        );
        // the first window's own are lexical rows; none is a plain import
        assert!(
            guarded
                .iter()
                .all(|i| matches!(i.kind.as_str(), "import_type_checking" | "import_indented")),
            "{head}: {:?}",
            guarded.iter().find(|i| !i.kind.ends_with("checking"))
        );
    }
}

#[test]
fn go_200k_equals_the_whole_file_parse() {
    let text = go_fixture(200 << 10);
    let f = assert_oracle(Lang::Go, &text);
    // a method far from its receiver type is attached to it
    let last_get = f
        .symbols
        .iter()
        .filter(|s| s.name.starts_with("Get"))
        .max_by_key(|s| s.start_byte)
        .unwrap();
    assert!((last_get.start_byte as usize) > 150 << 10);
    let c = last_get.container.expect("attached to its receiver type") as usize;
    assert!(f.symbols[c].name.starts_with("Server"));
    assert!(!f.symbols.iter().any(|s| s.name.starts_with("Fake")));
}

#[test]
fn rust_120k_equals_the_whole_file_parse() {
    let text = rs_fixture(120 << 10);
    let f = assert_oracle(Lang::Rust, &text);
    assert!(
        !f.symbols
            .iter()
            .any(|s| s.name.starts_with("fake") || s.name == "ghost")
    );
    // the test module at the end keeps its test class
    let t = f.symbols.iter().find(|s| s.name == "record_depth").unwrap();
    assert_eq!(t.test, 1);
}

/// Past `MAX_SYMBOLS_PER_FILE` both parses keep the same symbols and say they were
/// truncated. The references differ, as a documented departure: past the bound the
/// whole-file walk records no more declarations, so it loses the scopes of the
/// callables it no longer records (their locals and parameters stop being bindings),
/// while each window records its own declarations and the merge keeps the references
/// they hold, only without a container. The segmented references are a superset.
#[test]
fn past_the_symbol_bound_symbols_agree_and_refs_are_a_superset() {
    let mut text = String::from("import { a } from './a';\n\n");
    let mut i = 0;
    while text.len() < 300 << 10 {
        let _ = write!(
            text,
            "export function f{i}(x: number, y: number) {{\n  for (let k = 0; k < x; k++) {{ y += k; }}\n  return a(y);\n}}\n\nexport const c{i} = 1;\ninterface I{i} {{ a: number; b: string }}\n\n"
        );
        i += 1;
    }
    let seg = extract(Lang::TypeScript, &text, false, DEFAULT_MAX_PARSE_BYTES);
    let whole = oracle_whole_file(Lang::TypeScript, &text).unwrap();
    assert!(seg.segmented && !seg.partial_lexical);
    assert!(whole.symbols_truncated && seg.symbols_truncated);
    assert!(
        seg.symbols == whole.symbols,
        "{}",
        first_symbol_diff(&seg.symbols, &whole.symbols)
    );
    let sr = refs(&seg);
    let missing: Vec<_> = refs(&whole)
        .into_iter()
        .filter(|r| sr.binary_search(r).is_err())
        .take(5)
        .collect();
    assert!(missing.is_empty(), "{missing:?}");
}

/// The units of a file split across files that each parse whole give the same
/// declarations as the file parsed in windows.
#[test]
fn split_across_files_gives_the_same_declarations() {
    let (text, units) = ts_fixture(300 << 10);
    let prelude = "import { Service } from './service';\n";
    let seg = extract(Lang::TypeScript, &text, false, DEFAULT_MAX_PARSE_BYTES);
    assert!(seg.segmented && !seg.partial_lexical);
    let mut split: Vec<(String, String, Option<u32>)> = Vec::new();
    // the first file holds the fixture's own prelude, with its two declarations
    let mut part = text[..text.find("/**").unwrap()].to_string();
    let mut flush = |part: &mut String| {
        let f = extract(Lang::TypeScript, part, false, DEFAULT_MAX_PARSE_BYTES);
        assert!(!f.segmented && f.engine == "tree_sitter");
        split.extend(
            f.symbols
                .iter()
                .map(|s| (s.kind.clone(), s.qualified_name.clone(), s.arity)),
        );
        *part = String::from(prelude);
    };
    for u in &units {
        if part.len() + u.len() > 60 << 10 {
            flush(&mut part);
        }
        part.push_str(u);
    }
    flush(&mut part);
    let key = |v: &mut Vec<(String, String, Option<u32>)>| {
        v.sort();
        std::mem::take(v)
    };
    let mut whole: Vec<_> = seg
        .symbols
        .iter()
        .map(|s| (s.kind.clone(), s.qualified_name.clone(), s.arity))
        .collect();
    let (whole, split) = (key(&mut whole), key(&mut split));
    if whole != split {
        let only_seg: Vec<_> = whole
            .iter()
            .filter(|s| !split.contains(s))
            .take(8)
            .collect();
        let only_split: Vec<_> = split
            .iter()
            .filter(|s| !whole.contains(s))
            .take(8)
            .collect();
        panic!(
            "{} vs {}: only segmented {only_seg:?}; only split {only_split:?}",
            whole.len(),
            split.len()
        );
    }
}

/// A file that grows past `max_parse_bytes` keeps the UIDs of what it already declared.
#[test]
fn a_file_growing_from_60_to_70_kib_keeps_its_uids() {
    for lang in [Lang::Go, Lang::TypeScript] {
        let small = match lang {
            Lang::Go => go_fixture(60 << 10),
            _ => ts_fixture(60 << 10).0,
        };
        let small = &small[..small.len().min(60 << 10)];
        // cut at the last unit boundary below 60 KiB
        let cut = match lang {
            Lang::Go => small
                .rfind("\n\n// Get")
                .or_else(|| small.rfind("\n\nfunc ")),
            _ => small
                .rfind("\n\n/**")
                .or_else(|| small.rfind("\n\nexport ")),
        }
        .unwrap()
            + 2;
        let small = &small[..cut];
        let mut grown = small.to_string();
        let mut i = 10_000;
        while grown.len() < 70 << 10 {
            grown.push_str(&match lang {
                Lang::Go => go_unit(i * 5 + 3, 6),
                _ => ts_unit(i * 6 + 3),
            });
            i += 1;
        }
        let before = extract(lang, small, false, DEFAULT_MAX_PARSE_BYTES);
        let after = extract(lang, &grown, false, DEFAULT_MAX_PARSE_BYTES);
        assert!(!before.segmented && before.engine == "tree_sitter");
        assert!(after.segmented && !after.partial_lexical, "{lang:?}");
        let ids = |f: &FileFacts| -> BTreeMap<(String, String, Option<u32>, String), String> {
            f.symbols
                .iter()
                .filter(|s| (s.start_byte as usize) < cut)
                .map(|s| {
                    (
                        (
                            s.kind.clone(),
                            s.qualified_name.clone(),
                            s.arity,
                            s.uid_suffix.clone(),
                        ),
                        s.signature_hash.clone(),
                    )
                })
                .collect()
        };
        assert_eq!(ids(&before), ids(&after), "{lang:?}");
        assert!(ids(&before).len() > 50);
    }
}

/// A single function larger than a window is extracted lexically for its own range;
/// the windows around it parse.
#[test]
fn a_70k_function_is_lexical_for_its_range_only() {
    let mut text = String::from(
        "package big\n\nimport \"fmt\"\n\nfunc before(a int) int {\n\treturn a\n}\n\nfunc giant(x int) int {\n",
    );
    let start = text.find("func giant").unwrap();
    while text.len() < 75 << 10 {
        text.push_str("\tx = x + 1\n\tfmt.Println(x)\n");
    }
    text.push_str("\treturn x\n}\n");
    let end = text.len();
    text.push_str("\nfunc after(b string) string {\n\treturn b\n}\n");
    let f = extract(Lang::Go, &text, false, DEFAULT_MAX_PARSE_BYTES);
    assert!(
        f.segmented && f.partial_lexical && !f.lexical_fallback,
        "{f:?}"
    );
    assert_eq!(f.engine, "tree_sitter");
    let sym = |n: &str| f.symbols.iter().find(|s| s.name == n).unwrap();
    let giant = sym("giant");
    assert!(giant.start_byte as usize >= start && (giant.end_byte as usize) <= end);
    assert!(
        giant.signature_hash.is_empty(),
        "lexical: no signature hash"
    );
    // parsed with the grammar: signatures and complexity
    assert!(!sym("before").signature_hash.is_empty() && sym("before").metrics != 0);
    assert!(!sym("after").signature_hash.is_empty() && sym("after").metrics != 0);
    assert_eq!(
        sym("after").start_line,
        text[..text.find("func after").unwrap()].lines().count() as u32 + 1
    );
}

/// Past `max_segmented_bytes`, or with segmentation off (the default), the file is
/// lexical as before.
#[test]
fn past_the_segmented_bound_the_file_is_lexical() {
    let text = go_fixture(200 << 10);
    assert_eq!(DEFAULT_MAX_SEGMENTED_BYTES, 0);
    assert_eq!(ParseBounds::default().max_segmented_bytes, 0);
    let off = ParseBounds::new(DEFAULT_MAX_PARSE_BYTES, 0);
    let f = extract_with_bounds(Lang::Go, &text, false, off);
    assert!(f.lexical_fallback && !f.segmented && f.engine != "tree_sitter");
    assert_eq!(
        f,
        extract_with_bounds(Lang::Go, &text, false, ParseBounds::default())
    );
    let smaller = ParseBounds::new(DEFAULT_MAX_PARSE_BYTES, 100 << 10);
    let f = extract_with_bounds(Lang::Go, &text, false, smaller);
    assert!(f.lexical_fallback && !f.segmented);
    // a file of one line has no cut points: lexical
    let one_line = format!("package p; var x = []int{{{}}}\n", "1, ".repeat(30_000));
    let f = extract(Lang::Go, &one_line, false, DEFAULT_MAX_PARSE_BYTES);
    assert!(f.lexical_fallback && !f.segmented);
}

/// Every language with a grammar segments a large file of its top-level declarations
/// without a window falling back.
#[test]
fn every_grammar_segments_a_plain_large_file() {
    let cases: &[(Lang, &str, &str)] = &[
        (
            Lang::Java,
            "package p;\n\nimport java.util.List;\n\n",
            "/** Doc {i}. */\n@Deprecated\nclass C{i} {{\n    int f(int a) {{ return a + {i}; }}\n}}\n\n",
        ),
        (
            Lang::Kotlin,
            "package p\n\nimport kotlin.math.max\n\n",
            "/** Doc. */\nfun f{i}(a: Int): Int {{\n    return max(a, {i})\n}}\n\nclass K{i} {{\n    val x = {i}\n}}\n\n",
        ),
        (
            Lang::Swift,
            "import Foundation\n\n",
            "/// Doc.\nfunc f{i}(a: Int) -> Int {{\n    return a + {i}\n}}\n\nstruct S{i} {{\n    var x = {i}\n}}\n\n",
        ),
        (
            Lang::CSharp,
            "using System;\n\nnamespace P;\n\n",
            "/// <summary>Doc.</summary>\n[Serializable]\npublic class C{i}\n{{\n    public int F(int a) {{ return a + {i}; }}\n}}\n\n",
        ),
        (
            Lang::C,
            "#include <stdio.h>\n\n",
            "/* doc */\nstatic int f{i}(int a)\n{{\n    return a + {i};\n}}\n\nstruct s{i} {{ int x; }};\n\n",
        ),
        (
            Lang::Cpp,
            "#include <vector>\nusing namespace std;\n\n",
            "// doc\nclass C{i} {{\npublic:\n    int f(int a) const {{ return a + {i}; }}\n}};\n\nint g{i}(int a) {{ return a; }}\n\n",
        ),
        (
            Lang::Php,
            "<?php\nnamespace App;\n\nuse Foo\\Bar;\n\n",
            "/** Doc. */\nfunction f{i}($a) {{\n    return $a + {i};\n}}\n\nclass C{i} {{\n    public function m($x) {{ return $x; }}\n}}\n\n",
        ),
        (
            Lang::Ruby,
            "require 'json'\n\n",
            "# doc\nclass C{i}\n  def f(a)\n    a + {i}\n  end\nend\n\ndef g{i}(x)\n  x\nend\n\n",
        ),
        (
            Lang::Bash,
            "#!/bin/bash\nset -e\n\n",
            "# doc\nfunction f{i} {{\n  echo \"{i}\"\n}}\n\ng{i}() {{\n  case \"$1\" in\n    a) echo a ;;\n  esac\n}}\n\n",
        ),
        (
            Lang::JavaScript,
            "import fs from 'fs';\n\n",
            "/** doc */\nexport function f{i}(a) {{\n  return a + {i};\n}}\n\nclass C{i} {{\n  m(x) {{ return x; }}\n}}\n\n",
        ),
        (
            Lang::Tsx,
            "import React from 'react';\n\n",
            "export function View{i}(props: {{ n: number }}) {{\n  return <div className=\"v\">{{props.n + {i}}}</div>;\n}}\n\n",
        ),
    ];
    for (lang, prelude, unit) in cases {
        if !lang.has_grammar() {
            continue;
        }
        let mut text = prelude.to_string();
        let mut i = 0;
        while text.len() < 100 << 10 {
            text.push_str(
                &unit
                    .replace("{i}", &i.to_string())
                    .replace("{{", "{")
                    .replace("}}", "}"),
            );
            i += 1;
        }
        let f = extract(*lang, &text, false, DEFAULT_MAX_PARSE_BYTES);
        assert!(
            f.segmented && !f.partial_lexical && !f.lexical_fallback,
            "{lang:?}"
        );
        if let Some(whole) = oracle_whole_file(*lang, &text) {
            assert_eq!(
                f.symbols.len(),
                whole.symbols.len(),
                "{lang:?}: {}",
                first_symbol_diff(&f.symbols, &whole.symbols)
            );
            assert!(
                f.symbols == whole.symbols,
                "{lang:?}: {}",
                first_symbol_diff(&f.symbols, &whole.symbols)
            );
            assert_eq!(refs(&f), refs(&whole), "{lang:?}");
        }
    }
}

/// A file that crosses `max_parse_bytes` is hashed window by window
/// (`extract_with_body_hashes`), a smaller one in one parse; the change set calls an
/// edit cosmetic only when the two sides' body hashes are equal, so a file that grew
/// past the bound must hash every symbol as the whole-file parse does.
#[test]
fn segmented_body_hashes_equal_the_whole_file_parse() {
    let mut cases = vec![
        (Lang::Go, go_fixture(200 << 10)),
        (Lang::TypeScript, ts_fixture(300 << 10).0),
        (Lang::Python, py_fixture(150 << 10)),
        (Lang::Rust, rs_fixture(120 << 10)),
    ];
    // C has no prelude here: the large function is a window of its own, whose tree
    // starts at the function's doc comment and ends at its closing brace
    let mut c = String::from(
        "/* small */\nstatic int small(int a)\n{\n    return a;\n}\n\n/* big */\nstatic int big(int a)\n{\n",
    );
    for i in 0..1500 {
        let _ = writeln!(c, "    a = a + {i};");
    }
    c.push_str("    return a;\n}\n\n");
    let mut i = 0;
    while c.len() < 100 << 10 {
        let _ = write!(
            c,
            "/* f{i} */\nstatic int f{i}(int a)\n{{\n    return a + {i};\n}}\n\n"
        );
        i += 1;
    }
    cases.push((Lang::C, c));
    for (lang, text) in &cases {
        if !lang.has_grammar() {
            continue;
        }
        let (facts, hashes) =
            extract_with_body_hashes(*lang, text, false, ParseBounds::segmented());
        assert!(facts.segmented && !facts.partial_lexical, "{lang:?}");
        let whole = oracle_whole_file(*lang, text).unwrap();
        assert_eq!(facts.symbols, whole.symbols, "{lang:?}");
        let seg = hashes.unwrap_or_else(|| panic!("{lang:?}: no body hashes"));
        let want = body_hashes(*lang, text, &whole.symbols).unwrap();
        let differ: Vec<&str> = seg
            .iter()
            .zip(&want)
            .zip(&whole.symbols)
            .filter(|((a, b), _)| a != b)
            .map(|(_, s)| s.qualified_name.as_str())
            .take(5)
            .collect();
        assert!(
            differ.is_empty(),
            "{lang:?}: body hashes differ for {differ:?}"
        );
        assert_eq!(seg.len(), want.len());
    }
}

/// The symbols-only reader of change tracking (`extract_symbols`, C-HUNKGROUND) reads a
/// file in the segmented range in the same windows as the index: the same symbols with
/// no complexity, no references and no chunks, and with the same body hashes as
/// `extract_with_body_hashes`.
#[test]
fn the_symbols_only_reader_reads_a_segmented_file_in_the_same_windows() {
    let cases = [
        (Lang::Go, go_fixture(200 << 10)),
        (Lang::TypeScript, ts_fixture(300 << 10).0),
        (Lang::Python, py_fixture(150 << 10)),
    ];
    for (lang, text) in &cases {
        if !lang.has_grammar() {
            continue;
        }
        let bounds = ParseBounds::segmented();
        let (full, full_hashes) = extract_with_body_hashes(*lang, text, false, bounds);
        assert!(full.segmented && !full.partial_lexical, "{lang:?}");
        let (lean, lean_hashes) = extract_symbols(*lang, text, false, bounds, true);
        assert!(lean.segmented && lean.engine == "tree_sitter", "{lang:?}");
        let unmetered = |f: &FileFacts| {
            let mut s = f.symbols.clone();
            s.iter_mut().for_each(|s| s.metrics = 0);
            s
        };
        assert_eq!(lean.symbols, unmetered(&full), "{lang:?}");
        assert!(lean.refs.is_empty() && lean.chunks.is_empty(), "{lang:?}");
        assert_eq!(lean_hashes, full_hashes, "{lang:?}");
        assert!(lean_hashes.is_some(), "{lang:?}");
        // without body hashes asked for, none are computed
        assert_eq!(extract_symbols(*lang, text, false, bounds, false).1, None);
        // segmentation off (the default): both read the file lexically
        let (off, _) = extract_symbols(*lang, text, false, ParseBounds::default(), false);
        assert_eq!(off.engine, "regex", "{lang:?}");
    }
}
