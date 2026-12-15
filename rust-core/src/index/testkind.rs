// SPDX-License-Identifier: MIT
// Copyright (c) 2025 DeusData
// Copyright (c) 2026 xMustard contributors
//
// The per-language test-path conventions are translated from codebase-memory-mcp
// (https://github.com/DeusData/codebase-memory-mcp), src/pipeline/pass_tests.c
// (`cbm_is_test_path`, `cbm_is_test_func_name`), at upstream commit 96c3f41c
// (2026-10-02); see NOTICE and third_party/codebase-memory-mcp/LICENSE. Changes made by
// xMustard contributors: the language-agnostic suffix list became per-language rules
// chosen by the file's language, checked before (not beside) the directory rules;
// suffixes are case-sensitive where the language's toolchain is; directories match
// whole path segments only (upstream's substring `/test/` and prefix `test_` are
// dropped, so `src/test_utils.go` stays production code); Java/Kotlin `src/test/`,
// `*Tests` and `*IT`, C# `.Tests/` projects, Swift `*Tests`, Dart `_test` and the
// JS/TS module extensions were added; a third class, Fixture, covers test support
// (`conftest.py`, `__mocks__/`, `testdata/`, `@pytest.fixture`); and test functions are
// recognized from attributes, annotations and decorators in the syntax tree rather
// than from their names.

//! The one test, fixture and role classifier (C-TESTKIND).
//!
//! Every consumer that asks "is this test code?" asks here: the index's `files.role`
//! and `symbols.test` columns, the graph segment's per-file and per-symbol class bits,
//! impact's and trace's `include_tests` filter, the lexical `tests` edges, the scope
//! resolver's package filters, and the legacy symbol graph and repo map.
//!
//! - [`classify_path`] decides a file from its path: the file's language rule first,
//!   then, only when no language rule matched, the directory rules.
//! - [`decl_class`] decides a declaration from its own attributes, annotations or
//!   decorators (Rust `#[test]` and `#[cfg(test)]`, Java/Kotlin `@Test`, C# `[Fact]`,
//!   Python `@pytest.fixture`). It reads only the file's bytes, so the content-keyed
//!   fact cache can hold it.
//! - [`symbol_class`] combines the two when a symbol row is written: a declaration's
//!   own class wins, and otherwise the symbol takes its file's class. Name rules (Go
//!   `TestX`, Python `test_x`) need no code of their own: they apply only inside test
//!   files, whose symbols are already test code.
//! - [`role`] names a file for the envelope tiers: code, test, fixture, example or
//!   generated.
//!
//! The classes are stored as two bits (0 prod, 1 test, 2 fixture): in `symbols.test`,
//! in bits 14-15 of the segment's symbol rows, and in its per-file class section.

use std::path::Path;

use tree_sitter::Node;

use super::lang::Lang;

/// Whether code is production code, test code, or test support (fixtures, mocks, test
/// data). Stored as its discriminant in two bits, so one more class still fits.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash, Default)]
#[non_exhaustive]
pub enum TestClass {
    #[default]
    Prod = 0,
    Test = 1,
    Fixture = 2,
}

impl TestClass {
    pub fn as_u8(self) -> u8 {
        self as u8
    }

    /// The class of a stored value; anything unknown is production code.
    pub fn from_u8(v: u8) -> TestClass {
        match v {
            1 => TestClass::Test,
            2 => TestClass::Fixture,
            _ => TestClass::Prod,
        }
    }

    /// Test or fixture: what `include_tests=false` leaves out.
    pub fn is_test_like(self) -> bool {
        self != TestClass::Prod
    }

    /// `prod` | `test` | `fixture`.
    pub fn as_str(self) -> &'static str {
        match self {
            TestClass::Prod => "prod",
            TestClass::Test => "test",
            TestClass::Fixture => "fixture",
        }
    }

    /// The `files.role` value: `code` | `test` | `fixture`.
    pub fn file_role(self) -> &'static str {
        match self {
            TestClass::Prod => "code",
            TestClass::Test => "test",
            TestClass::Fixture => "fixture",
        }
    }

    /// The class of a `files.role` value.
    pub fn from_file_role(role: &str) -> TestClass {
        match role {
            "test" => TestClass::Test,
            "fixture" => TestClass::Fixture,
            _ => TestClass::Prod,
        }
    }
}

/// The language rules a path is judged by. Derived from the index's language when the
/// caller has one, else from the extension (Dart has no grammar pack but has a rule).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Family {
    Go,
    Rust,
    Python,
    Js,
    Jvm,
    CSharp,
    Ruby,
    Php,
    Swift,
    Dart,
    C,
    Other,
}

fn family(path: &str, lang: Option<Lang>) -> Family {
    if let Some(lang) = lang {
        return match lang {
            Lang::Go => Family::Go,
            Lang::Rust => Family::Rust,
            Lang::Python => Family::Python,
            Lang::TypeScript | Lang::Tsx | Lang::JavaScript => Family::Js,
            Lang::Java | Lang::Kotlin => Family::Jvm,
            Lang::CSharp => Family::CSharp,
            Lang::Ruby => Family::Ruby,
            Lang::Php => Family::Php,
            Lang::Swift => Family::Swift,
            Lang::C | Lang::Cpp => Family::C,
            Lang::Bash => Family::Other,
        };
    }
    let ext = Path::new(path)
        .extension()
        .and_then(|e| e.to_str())
        .unwrap_or("")
        .to_ascii_lowercase();
    match ext.as_str() {
        "go" => Family::Go,
        "rs" => Family::Rust,
        "py" | "pyi" => Family::Python,
        "js" | "jsx" | "ts" | "tsx" | "mjs" | "cjs" | "mts" | "cts" => Family::Js,
        "java" | "kt" | "kts" => Family::Jvm,
        "cs" => Family::CSharp,
        "rb" => Family::Ruby,
        "php" => Family::Php,
        "swift" => Family::Swift,
        "dart" => Family::Dart,
        "c" | "cc" | "cpp" | "cxx" | "h" | "hh" | "hpp" | "hxx" => Family::C,
        _ => Family::Other,
    }
}

/// Module extensions after a JS/TS `.test.` or `.spec.` marker.
const JS_EXTENSIONS: &[&str] = &["js", "jsx", "ts", "tsx", "mjs", "cjs", "mts", "cts"];

/// Directory names that make a file test support when no language rule matched.
const FIXTURE_DIRS: &[&str] = &[
    "testdata",
    "fixtures",
    "__fixtures__",
    "__mocks__",
    "__snapshots__",
];
/// Directory names that make a file test code when no language rule matched.
const TEST_DIRS: &[&str] = &["test", "tests", "Tests", "__tests__"];

/// A path split once: its directory segments and its file name.
struct Parts<'a> {
    dirs: Vec<&'a str>,
    base: &'a str,
}

impl<'a> Parts<'a> {
    fn of(path: &'a str) -> Parts<'a> {
        let mut segs: Vec<&str> = path.split('/').filter(|s| !s.is_empty()).collect();
        let base = segs.pop().unwrap_or("");
        Parts { dirs: segs, base }
    }

    fn has_dir(&self, names: &[&str]) -> bool {
        self.dirs.iter().any(|d| names.contains(d))
    }

    /// Whether the directories contain `first/second` as consecutive segments.
    fn has_dir_pair(&self, first: &str, second: &str) -> bool {
        self.dirs
            .windows(2)
            .any(|w| w[0] == first && w[1] == second)
    }

    /// The file name without its last extension, and the extension.
    fn stem_ext(&self) -> (&'a str, &'a str) {
        self.base.rsplit_once('.').unwrap_or((self.base, ""))
    }
}

/// The class a language's own conventions give a path, if any rule matched.
fn language_rule(fam: Family, p: &Parts<'_>) -> Option<TestClass> {
    let (stem, ext) = p.stem_ext();
    let test = |hit: bool| hit.then_some(TestClass::Test);
    match fam {
        Family::Go => test(p.base.ends_with("_test.go")),
        Family::Rust => test(
            p.has_dir(&["tests", "benches"])
                || p.base == "tests.rs"
                || p.base.ends_with("_test.rs"),
        ),
        Family::Python => {
            if p.base == "conftest.py" {
                return Some(TestClass::Fixture);
            }
            test(ext == "py" && (stem.starts_with("test_") || stem.ends_with("_test")))
        }
        Family::Js => {
            if p.has_dir(&["__mocks__"]) {
                return Some(TestClass::Fixture);
            }
            let marked = JS_EXTENSIONS.contains(&ext)
                && (stem.ends_with(".test") || stem.ends_with(".spec"));
            test(marked || p.has_dir(&["__tests__"]))
        }
        Family::Jvm => {
            if p.has_dir_pair("src", "testFixtures") {
                return Some(TestClass::Fixture);
            }
            let it = stem
                .strip_suffix("IT")
                .and_then(|s| s.chars().last())
                .is_some_and(|c| c.is_ascii_lowercase() || c.is_ascii_digit());
            test(
                p.has_dir_pair("src", "test")
                    || p.has_dir_pair("src", "androidTest")
                    || stem.ends_with("Test")
                    || stem.ends_with("Tests")
                    || it,
            )
        }
        Family::CSharp => test(
            (ext == "cs" && (stem.ends_with("Tests") || stem.ends_with("Test")))
                || p.dirs.iter().any(|d| d.ends_with(".Tests")),
        ),
        Family::Ruby => test(
            p.base.ends_with("_spec.rb") || p.base.ends_with("_test.rb") || p.has_dir(&["spec"]),
        ),
        Family::Php => test(p.base.ends_with("Test.php")),
        Family::Swift => test(p.base.ends_with("Tests.swift")),
        Family::Dart => test(p.base.ends_with("_test.dart")),
        Family::C => test(
            matches!(ext, "c" | "cc" | "cpp" | "cxx")
                && (stem.ends_with("_test") || stem.ends_with("_unittest")),
        ),
        Family::Other => None,
    }
}

/// The class of a repository-relative path (`/`-separated). `lang` is the index's
/// language for the file when the caller knows it; `None` picks the rules by extension.
///
/// The file's language rule decides first; the directory rules (a `testdata/`,
/// `fixtures/`, `__fixtures__/`, `__mocks__/` or `__snapshots__/` segment is Fixture,
/// else a `test/`, `tests/`, `Tests/` or `__tests__/` segment is Test) apply only when
/// no language rule matched. Names compare case-sensitively, as the toolchains do.
pub fn classify_path(path: &str, lang: Option<Lang>) -> TestClass {
    let p = Parts::of(path);
    if let Some(class) = language_rule(family(path, lang), &p) {
        return class;
    }
    if p.has_dir(FIXTURE_DIRS) {
        TestClass::Fixture
    } else if p.has_dir(TEST_DIRS) {
        TestClass::Test
    } else {
        TestClass::Prod
    }
}

/// [`classify_path`] with the language taken from the path's extension: test or
/// fixture. For callers that hold only a path (the resolver's candidate lists, the
/// lexical edges, the legacy graph).
pub fn is_test_path(path: &str) -> bool {
    classify_path(path, Lang::for_path(path)).is_test_like()
}

/// Whether the Go toolchain leaves a file out of its package's importable build: a
/// `_test.go` file (the Go language rule of [`classify_path`]) or a file under a
/// `testdata/` directory, which `go build` ignores. The scope resolver's Go package
/// lookups ask this rather than [`is_test_path`]: a directory named `test/` or `tests/`
/// makes its files test code for impact, but they are still an importable package, and
/// the files of one directory are one package whatever its name.
pub fn go_outside_package_build(path: &str) -> bool {
    let p = Parts::of(path);
    language_rule(Family::Go, &p) == Some(TestClass::Test) || p.has_dir(&["testdata"])
}

/// Directory names whose files are examples.
const EXAMPLE_DIRS: &[&str] = &["example", "examples", "_examples"];
/// Directory names whose files are generated.
const GENERATED_DIRS: &[&str] = &["generated", "__generated__"];
/// File-name endings of generated code.
const GENERATED_SUFFIXES: &[&str] = &[
    ".pb.go",
    "_pb2.py",
    "_pb2_grpc.py",
    ".pb.cc",
    ".pb.h",
    "_generated.go",
    ".g.dart",
    ".freezed.dart",
    ".g.cs",
    ".designer.cs",
    ".Designer.cs",
    ".min.js",
];

/// A file's role for the envelope tiers: `test` or `fixture` from [`classify_path`],
/// else `generated` (generated-code file names and directories), else `example` (an
/// `example/`, `examples/` or `_examples/` segment), else `code`. Decided from the path
/// alone, so it never depends on file content.
pub fn role(path: &str) -> &'static str {
    let class = classify_path(path, Lang::for_path(path));
    if class.is_test_like() {
        return class.file_role();
    }
    let p = Parts::of(path);
    let generated = GENERATED_SUFFIXES.iter().any(|s| p.base.ends_with(s))
        || p.base.starts_with("zz_generated")
        || p.base.contains(".generated.")
        || p.base.contains(".gen.")
        || p.has_dir(GENERATED_DIRS);
    if generated {
        "generated"
    } else if p.has_dir(EXAMPLE_DIRS) {
        "example"
    } else {
        "code"
    }
}

/// Combine a declaration's own class (from [`decl_class`], inherited through its
/// containers) with its file's class: the declaration's wins when it has one.
pub fn symbol_class(file: TestClass, own: TestClass) -> TestClass {
    if own.is_test_like() { own } else { file }
}

/// Rust attribute paths that mark a test function (`#[tokio::test(flavor = ...)]`
/// matches on the path before its arguments).
const RUST_TEST_ATTRS: &[&str] = &["test", "tokio::test", "rstest", "bench"];
/// Java and Kotlin annotations that mark a test method (the last name segment).
const JVM_TEST_ANNOTATIONS: &[&str] = &["Test", "ParameterizedTest", "RepeatedTest"];
/// C# attributes that mark a test method (the last name segment, `Attribute` dropped).
const CSHARP_TEST_ATTRIBUTES: &[&str] = &["Fact", "Theory", "Test", "TestMethod"];
/// Python decorators that mark a fixture.
const PYTHON_FIXTURE_DECORATORS: &[&str] = &["pytest.fixture", "fixture"];

fn node_text<'s>(n: Node<'_>, src: &'s [u8]) -> &'s str {
    src.get(n.byte_range())
        .and_then(|b| std::str::from_utf8(b).ok())
        .unwrap_or("")
}

/// `text` without whitespace.
fn compact(text: &str) -> String {
    text.chars().filter(|c| !c.is_whitespace()).collect()
}

/// The callee path of an attribute or annotation body: `tokio::test(flavor=..)` →
/// `tokio::test`, `org.junit.Test` → `org.junit.Test`.
fn attr_path(body: &str) -> &str {
    body.split(['(', '=', ',']).next().unwrap_or("").trim()
}

/// The last segment of a dotted or `::` path.
fn last_segment(path: &str) -> &str {
    path.rsplit(['.', ':']).next().unwrap_or(path)
}

/// The class a Rust attribute body (inside `#[...]` or `#![...]`) gives its item.
fn rust_attr_class(body: &str) -> TestClass {
    let body = compact(body);
    if body == "cfg(test)" || RUST_TEST_ATTRS.contains(&attr_path(&body)) {
        TestClass::Test
    } else {
        TestClass::Prod
    }
}

/// The attribute body of a Rust `attribute_item` or `inner_attribute_item`.
fn rust_attr_body(item: Node<'_>, src: &[u8]) -> String {
    let mut c = item.walk();
    let attr = item
        .named_children(&mut c)
        .find(|n| n.kind() == "attribute");
    attr.map(|a| node_text(a, src).to_string())
        .unwrap_or_default()
}

/// Whether a Rust source file opens with `#![cfg(test)]`: every item in it is test
/// code (a `tests.rs` included by `#[cfg(test)] mod tests;` often says so itself).
pub(crate) fn rust_file_class(root: Node<'_>, src: &[u8]) -> TestClass {
    let mut c = root.walk();
    for n in root.named_children(&mut c) {
        match n.kind() {
            "inner_attribute_item" => {
                if compact(&rust_attr_body(n, src)) == "cfg(test)" {
                    return TestClass::Test;
                }
            }
            "line_comment" | "block_comment" => {}
            _ => break,
        }
    }
    TestClass::Prod
}

/// The class a declaration's own attributes, annotations or decorators give it, or
/// Prod. `decl` is the declaration node the extractor records (a Rust `function_item`
/// or `mod_item`, a Java or C# `method_declaration`, a Kotlin `function_declaration`,
/// a Python `function_definition`). Reads only nodes next to the declaration: its
/// preceding attribute siblings (Rust), its modifier and attribute-list children
/// (Java, Kotlin, C#) or its decorating parent (Python).
///
/// Rust `#[test]`, `#[tokio::test]`, `#[rstest]`, `#[bench]` and `#[cfg(test)]`; Java
/// and Kotlin `@Test`, `@ParameterizedTest`, `@RepeatedTest`; C# `[Fact]`, `[Theory]`,
/// `[Test]`, `[TestMethod]` are Test. Python `@pytest.fixture` is Fixture. Go, Python
/// test functions and JS/TS are judged at file level only.
pub(crate) fn decl_class(lang: Lang, decl: Node<'_>, src: &[u8]) -> TestClass {
    match lang {
        Lang::Rust => {
            let mut prev = decl.prev_sibling();
            while let Some(p) = prev {
                match p.kind() {
                    "attribute_item" => {
                        let class = rust_attr_class(&rust_attr_body(p, src));
                        if class.is_test_like() {
                            return class;
                        }
                    }
                    "line_comment" | "block_comment" => {}
                    _ => break,
                }
                prev = p.prev_sibling();
            }
            TestClass::Prod
        }
        Lang::Java | Lang::Kotlin => {
            let mut hit = false;
            each_child(decl, |n| match n.kind() {
                "modifiers" => each_child(n, |m| hit |= jvm_annotation_is_test(m, src)),
                _ => hit |= jvm_annotation_is_test(n, src),
            });
            if hit {
                TestClass::Test
            } else {
                TestClass::Prod
            }
        }
        Lang::CSharp => {
            let mut hit = false;
            each_child(decl, |n| {
                if n.kind() == "attribute_list" {
                    each_child(n, |a| {
                        if a.kind() != "attribute" {
                            return;
                        }
                        let name = a
                            .child_by_field_name("name")
                            .map(|x| node_text(x, src))
                            .unwrap_or("");
                        let name = compact(name);
                        let last = last_segment(&name);
                        let last = last.strip_suffix("Attribute").unwrap_or(last);
                        hit |= CSHARP_TEST_ATTRIBUTES.contains(&last);
                    });
                }
            });
            if hit {
                TestClass::Test
            } else {
                TestClass::Prod
            }
        }
        Lang::Python => {
            let Some(parent) = decl.parent() else {
                return TestClass::Prod;
            };
            if parent.kind() != "decorated_definition" {
                return TestClass::Prod;
            }
            let mut hit = false;
            each_child(parent, |d| {
                if d.kind() == "decorator" {
                    let body = compact(node_text(d, src));
                    let path = attr_path(body.trim_start_matches('@'));
                    hit |= PYTHON_FIXTURE_DECORATORS.contains(&path);
                }
            });
            if hit {
                TestClass::Fixture
            } else {
                TestClass::Prod
            }
        }
        _ => TestClass::Prod,
    }
}

fn each_child<'t>(n: Node<'t>, mut f: impl FnMut(Node<'t>)) {
    let mut c = n.walk();
    for child in n.named_children(&mut c) {
        f(child);
    }
}

fn jvm_annotation_is_test(n: Node<'_>, src: &[u8]) -> bool {
    if !matches!(n.kind(), "annotation" | "marker_annotation") {
        return false;
    }
    let body = compact(node_text(n, src));
    let path = attr_path(body.trim_start_matches('@'));
    // Kotlin's use-site target (`@get:Test`) precedes the name
    JVM_TEST_ANNOTATIONS.contains(&last_segment(path))
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The shared golden: `path<TAB>class<TAB>role`, one row per path. Every row must
    /// hold; the file pins accept and reject cases of every rule.
    #[test]
    fn classify_path_and_role_match_the_golden() {
        let spec = include_str!("../testdata/test_path_golden.tsv");
        let mut checked = 0;
        let mut wrong = Vec::new();
        for (i, line) in spec.lines().enumerate() {
            if line.trim().is_empty() || line.starts_with('#') {
                continue;
            }
            let cols: Vec<&str> = line.split('\t').collect();
            assert_eq!(
                cols.len(),
                3,
                "golden line {} needs 3 columns: {line:?}",
                i + 1
            );
            let (path, class, want_role) = (cols[0], cols[1], cols[2]);
            let got = classify_path(path, Lang::for_path(path));
            if got.as_str() != class {
                wrong.push(format!("{path}: class {} want {class}", got.as_str()));
            }
            if role(path) != want_role {
                wrong.push(format!("{path}: role {} want {want_role}", role(path)));
            }
            checked += 1;
        }
        assert!(wrong.is_empty(), "golden mismatches:\n{}", wrong.join("\n"));
        assert!(
            checked >= 100,
            "the golden pins about 100 paths, got {checked}"
        );
    }

    #[test]
    fn the_index_language_picks_the_rules_and_the_extension_is_the_fallback() {
        // the same name under Go rules is production code, under Python rules a test
        assert_eq!(
            classify_path("pkg/test_utils.go", Some(Lang::Go)),
            TestClass::Prod
        );
        assert_eq!(
            classify_path("pkg/test_utils.py", Some(Lang::Python)),
            TestClass::Test
        );
        // Dart has no grammar pack: its rule comes from the extension
        assert_eq!(classify_path("lib/widget_test.dart", None), TestClass::Test);
        assert!(is_test_path("src/foo_test.go"));
        assert!(!is_test_path("src/test_utils.go"));
    }

    #[test]
    fn go_package_membership_follows_the_toolchain_not_directory_names() {
        assert!(go_outside_package_build("pkg/calc/calc_test.go"));
        assert!(go_outside_package_build("pkg/parser/testdata/input.go"));
        // test code for impact, but an importable package for the resolver
        assert!(is_test_path("test/e2e/framework/util.go"));
        assert!(!go_outside_package_build("test/e2e/framework/util.go"));
        assert!(!go_outside_package_build("pkg/tests/helpers.go"));
        assert!(!go_outside_package_build("src/test_utils.go"));
        assert!(!go_outside_package_build("pkg/calc/calc.go"));
    }

    #[test]
    fn a_declaration_class_wins_over_its_file_class() {
        use TestClass::*;
        assert_eq!(symbol_class(Prod, Test), Test);
        assert_eq!(symbol_class(Test, Fixture), Fixture);
        assert_eq!(symbol_class(Fixture, Prod), Fixture);
        assert_eq!(symbol_class(Test, Prod), Test);
        assert_eq!(symbol_class(Prod, Prod), Prod);
        for c in [Prod, Test, Fixture] {
            assert_eq!(TestClass::from_u8(c.as_u8()), c);
            assert_eq!(TestClass::from_file_role(c.file_role()), c);
        }
        assert_eq!(TestClass::from_u8(3), Prod);
    }
}
