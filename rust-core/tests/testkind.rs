//! C-TESTKIND: the one test, fixture and role classifier at path and symbol level.
//!
//! - Symbol flags per language: the extractor marks a declaration from its own
//!   attributes, annotations or decorators, and everything a test declaration contains
//!   inherits its class (`extract` alone, no index).
//! - The index stores the classes: `files.role` is `code`, `test` or `fixture`, and
//!   `symbols.test` combines a declaration's own class with its file's; the graph
//!   segment carries the same classes in its per-file section and its symbol rows.
//! - A store or segment from before the change is rebuilt rather than misread.
//!
//! The path rules themselves are pinned by `src/testdata/test_path_golden.tsv`
//! (`testkind::tests`).

use std::collections::BTreeMap;
use std::fs;
use std::path::Path;
use std::process::{Command, Output};

use rusqlite::{Connection, OpenFlags};
use serde_json::Value;
use tempfile::TempDir;
use xmustard_core::index::csr::GraphStorage;
use xmustard_core::index::extract::{DEFAULT_MAX_PARSE_BYTES, Lang, extract};
use xmustard_core::index::facts::FileFacts;
use xmustard_core::index::reader;

const BIN: &str = env!("CARGO_BIN_EXE_xmustard-core");
const PROD: u8 = 0;
const TEST: u8 = 1;
const FIXTURE: u8 = 2;

// ---------------------------------------------------------------------------
// Symbol flags, per language
// ---------------------------------------------------------------------------

fn facts(lang: Lang, text: &str) -> Option<FileFacts> {
    if !lang.has_grammar() {
        eprintln!("skip: {} pack not compiled in", lang.name());
        return None;
    }
    let f = extract(lang, text, false, DEFAULT_MAX_PARSE_BYTES);
    assert_eq!(f.engine, "tree_sitter", "{}", lang.name());
    assert!(!f.parse_errors, "{} fixture parses cleanly", lang.name());
    Some(f)
}

/// qualified name → class, for every symbol of the file.
fn classes(f: &FileFacts) -> BTreeMap<String, u8> {
    f.symbols
        .iter()
        .map(|s| (format!("{} {}", s.kind, s.qualified_name), s.test))
        .collect()
}

fn assert_classes(lang: Lang, text: &str, want: &[(&str, u8)]) {
    let Some(f) = facts(lang, text) else { return };
    let got = classes(&f);
    for (sym, class) in want {
        assert_eq!(
            got.get(*sym),
            Some(class),
            "{}: {sym} (all: {got:#?})",
            lang.name()
        );
    }
}

#[test]
fn rust_test_attributes_and_cfg_test_modules_mark_their_items() {
    let text = r#"
pub fn hub() -> u32 { 1 }

#[test]
fn plain() { hub(); }

#[test]
// a comment between the attribute and the item
fn commented() {}

#[tokio::test(flavor = "multi_thread")]
async fn tokio_case() {}

#[rstest]
fn rs_case() {}

#[bench]
fn bench_case() {}

/// A documented helper.
#[inline]
fn helper() {}

#[derive(Debug)]
struct NotTest;

#[cfg(not(test))]
fn real() {}

#[cfg(test)]
mod tests {
    use super::*;

    fn util() -> u32 { hub() }

    #[test]
    fn inner() { util(); }

    struct Fx;

    impl Fx {
        fn m(&self) {}
    }
}
"#;
    assert_classes(
        Lang::Rust,
        text,
        &[
            ("Function hub", PROD),
            ("Function plain", TEST),
            ("Function commented", TEST),
            ("Function tokio_case", TEST),
            ("Function rs_case", TEST),
            ("Function bench_case", TEST),
            ("Function helper", PROD),
            ("Struct NotTest", PROD),
            ("Function real", PROD),
            ("Module tests", TEST),
            ("Function tests.util", TEST),
            ("Function tests.inner", TEST),
            ("Struct tests.Fx", TEST),
        ],
    );
    // the impl and its method inherit the module's class
    let f = facts(Lang::Rust, text).unwrap();
    for s in f.symbols.iter().filter(|s| s.qualified_name.contains("Fx")) {
        assert_eq!(s.test, TEST, "{} {}", s.kind, s.qualified_name);
    }
}

#[test]
fn a_rust_file_opening_with_cfg_test_is_test_code() {
    let text = "//! Unit tests of the parent module.\n#![cfg(test)]\n\nuse super::*;\n\nfn helper() {}\n\nstruct Case;\n";
    assert_classes(
        Lang::Rust,
        text,
        &[("Function helper", TEST), ("Struct Case", TEST)],
    );
    let plain = "#![allow(dead_code)]\nfn helper() {}\n";
    assert_classes(Lang::Rust, plain, &[("Function helper", PROD)]);
}

#[test]
fn java_and_kotlin_test_annotations_mark_methods() {
    let java = r#"
package p;

import org.junit.jupiter.api.Test;

class FooTest {
    @Test
    void plain() {}

    @org.junit.Test
    public void qualified() {}

    @ParameterizedTest
    @ValueSource(ints = {1})
    void param(int x) {}

    @RepeatedTest(3)
    void repeated() {}

    @Override
    public String toString() { return ""; }

    void helper() {}
}
"#;
    assert_classes(
        Lang::Java,
        java,
        &[
            ("Class FooTest", PROD),
            ("Method FooTest.plain", TEST),
            ("Method FooTest.qualified", TEST),
            ("Method FooTest.param", TEST),
            ("Method FooTest.repeated", TEST),
            ("Method FooTest.toString", PROD),
            ("Method FooTest.helper", PROD),
        ],
    );
    let kotlin = r#"
package p

import org.junit.jupiter.api.Test

class FooTest {
    @Test
    fun plain() {}

    @ParameterizedTest
    fun param(x: Int) {}

    @Suppress("unused")
    fun helper() {}
}
"#;
    assert_classes(
        Lang::Kotlin,
        kotlin,
        &[
            ("Method FooTest.plain", TEST),
            ("Method FooTest.param", TEST),
            ("Method FooTest.helper", PROD),
        ],
    );
}

#[test]
fn csharp_test_attributes_mark_methods() {
    let text = r#"
using Xunit;

public class CalcTests
{
    [Fact]
    public void Adds() {}

    [Theory, InlineData(1)]
    public void Theories(int x) {}

    [Xunit.FactAttribute]
    public void Qualified() {}

    [TestMethod]
    public void MsTest() {}

    [Test]
    public void NUnit() {}

    [Obsolete]
    public void Old() {}

    public void Helper() {}
}
"#;
    assert_classes(
        Lang::CSharp,
        text,
        &[
            ("Method CalcTests.Adds", TEST),
            ("Method CalcTests.Theories", TEST),
            ("Method CalcTests.Qualified", TEST),
            ("Method CalcTests.MsTest", TEST),
            ("Method CalcTests.NUnit", TEST),
            ("Method CalcTests.Old", PROD),
            ("Method CalcTests.Helper", PROD),
        ],
    );
}

#[test]
fn pytest_fixtures_are_fixtures_and_test_functions_take_their_file_class() {
    let text = r#"
import pytest
from pytest import fixture


@pytest.fixture
def db():
    return 1


@pytest.fixture(scope="module")
def conn():
    return 2


@fixture
def bare():
    return 3


@pytest.mark.parametrize("x", [1])
def test_param(x):
    pass


def test_plain():
    pass


class TestThing:
    @pytest.fixture
    def thing(self):
        return 1

    def test_it(self, thing):
        pass


@staticmethod
def other():
    pass
"#;
    assert_classes(
        Lang::Python,
        text,
        &[
            ("Function db", FIXTURE),
            ("Function conn", FIXTURE),
            ("Function bare", FIXTURE),
            ("Method TestThing.thing", FIXTURE),
            // names alone never decide: a test file makes these test code
            ("Function test_param", PROD),
            ("Function test_plain", PROD),
            ("Method TestThing.test_it", PROD),
            ("Function other", PROD),
        ],
    );
}

#[test]
fn go_and_typescript_are_judged_at_file_level_only() {
    let go = "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n\nfunc Testable() {}\n";
    assert_classes(
        Lang::Go,
        go,
        &[("Function TestAdd", PROD), ("Function Testable", PROD)],
    );
    let ts = "describe('x', () => {});\nexport function helper(): number { return 1; }\n";
    assert_classes(Lang::TypeScript, ts, &[("Function helper", PROD)]);
}

// ---------------------------------------------------------------------------
// Storage: files.role, symbols.test and the segment
// ---------------------------------------------------------------------------

fn git(root: &Path, args: &[&str]) {
    let out = Command::new("git")
        .arg("-C")
        .arg(root)
        .args(args)
        .env("GIT_CONFIG_NOSYSTEM", "1")
        .env("GIT_CONFIG_GLOBAL", "/dev/null")
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "git {args:?}: {}",
        String::from_utf8_lossy(&out.stderr)
    );
}

fn repo(files: &[(&str, &str)]) -> TempDir {
    let dir = TempDir::new().unwrap();
    let an_hour_ago = std::time::SystemTime::now() - std::time::Duration::from_secs(3600);
    for (rel, content) in files {
        let p = dir.path().join(rel);
        fs::create_dir_all(p.parent().unwrap()).unwrap();
        fs::write(&p, content).unwrap();
        // never inside the racy stat window of the next scan
        fs::File::options()
            .write(true)
            .open(&p)
            .unwrap()
            .set_modified(an_hour_ago)
            .unwrap();
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    dir
}

fn run(args: &[&str]) -> Output {
    Command::new(BIN).args(args).output().unwrap()
}

fn index(cmd: &str, root: &Path) -> Value {
    let out = run(&["index", cmd, root.to_str().unwrap()]);
    assert!(
        out.status.success(),
        "index {cmd}: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    serde_json::from_slice(&out.stdout).unwrap()
}

fn mixed_repo() -> TempDir {
    repo(&[
        (
            "src/lib.rs",
            "pub fn hub() -> u32 { 1 }\n\n#[cfg(test)]\nmod tests {\n    use super::*;\n\n    #[test]\n    fn hub_works() { let _ = hub(); }\n}\n",
        ),
        (
            "tests/integration.rs",
            "fn setup() -> u32 { 2 }\n\n#[test]\nfn runs() { setup(); }\n",
        ),
        (
            "pkg/calc/calc.go",
            "package calc\n\nfunc Add(a, b int) int { return a + b }\n",
        ),
        (
            "pkg/calc/calc_test.go",
            "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { Add(1, 2) }\n\nfunc Testable() {}\n",
        ),
        (
            "pkg/calc/test_utils.go",
            "package calc\n\nfunc Helper() int { return Add(1, 1) }\n",
        ),
        (
            "tests/conftest.py",
            "import pytest\n\n\ndef make():\n    return 1\n",
        ),
        (
            "tests/test_api.py",
            "import pytest\n\n\n@pytest.fixture\ndef db():\n    return 1\n\n\ndef test_x(db):\n    pass\n",
        ),
        (
            "web/__mocks__/fs.ts",
            "export function readFile(): string { return ''; }\n",
        ),
    ])
}

/// (path, role) and (path, symbol name) → class, from `index.db`.
fn stored(db: &str) -> (BTreeMap<String, String>, BTreeMap<(String, String), u8>) {
    let c = Connection::open_with_flags(db, OpenFlags::SQLITE_OPEN_READ_ONLY).unwrap();
    let roles = c
        .prepare("SELECT path, role FROM files")
        .unwrap()
        .query_map([], |r| Ok((r.get(0)?, r.get(1)?)))
        .unwrap()
        .map(Result::unwrap)
        .collect();
    let syms = c
        .prepare(
            "SELECT f.path, n.name, s.test FROM symbols s JOIN files f ON f.id = s.file_id
             JOIN names n ON n.id = s.name_id",
        )
        .unwrap()
        .query_map([], |r| {
            Ok(((r.get(0)?, r.get(1)?), r.get::<_, i64>(2)? as u8))
        })
        .unwrap()
        .map(Result::unwrap)
        .collect();
    (roles, syms)
}

#[test]
fn the_index_stores_file_roles_and_symbol_classes_and_the_segment_carries_them() {
    let r = mixed_repo();
    let rep = index("build", r.path());
    let db = rep["index_path"].as_str().unwrap().to_string();
    let (roles, syms) = stored(&db);
    let role = |p: &str| roles.get(p).map(String::as_str);
    assert_eq!(role("src/lib.rs"), Some("code"));
    assert_eq!(role("tests/integration.rs"), Some("test"));
    assert_eq!(role("pkg/calc/calc.go"), Some("code"));
    assert_eq!(role("pkg/calc/calc_test.go"), Some("test"));
    assert_eq!(role("pkg/calc/test_utils.go"), Some("code"));
    assert_eq!(role("tests/conftest.py"), Some("fixture"));
    assert_eq!(role("tests/test_api.py"), Some("test"));
    assert_eq!(role("web/__mocks__/fs.ts"), Some("fixture"));

    let sym = |p: &str, n: &str| syms.get(&(p.to_string(), n.to_string())).copied();
    // an inline Rust test in a production file is test code; the file's own code is not
    assert_eq!(sym("src/lib.rs", "hub"), Some(PROD));
    assert_eq!(sym("src/lib.rs", "tests"), Some(TEST));
    assert_eq!(sym("src/lib.rs", "hub_works"), Some(TEST));
    // a test file's symbols take its class, helpers included
    assert_eq!(sym("tests/integration.rs", "setup"), Some(TEST));
    assert_eq!(sym("pkg/calc/calc_test.go", "TestAdd"), Some(TEST));
    assert_eq!(sym("pkg/calc/calc_test.go", "Testable"), Some(TEST));
    assert_eq!(sym("pkg/calc/calc.go", "Add"), Some(PROD));
    assert_eq!(sym("pkg/calc/test_utils.go", "Helper"), Some(PROD));
    // a fixture file's symbols are fixtures; a pytest fixture in a test file is one too
    assert_eq!(sym("tests/conftest.py", "make"), Some(FIXTURE));
    assert_eq!(sym("tests/test_api.py", "db"), Some(FIXTURE));
    assert_eq!(sym("tests/test_api.py", "test_x"), Some(TEST));
    assert_eq!(sym("web/__mocks__/fs.ts", "readFile"), Some(FIXTURE));

    // the segment carries the same classes: files in path order, symbols in id order
    let (seg, _) = reader::load_segment(Path::new(&db), GraphStorage::File).unwrap();
    assert_eq!(seg.footer.version, 3);
    let c = Connection::open_with_flags(&db, OpenFlags::SQLITE_OPEN_READ_ONLY).unwrap();
    let want_files: Vec<u8> = c
        .prepare("SELECT role FROM files WHERE parse_status IN ('tree_sitter','regex','none') ORDER BY path")
        .unwrap()
        .query_map([], |r| r.get::<_, String>(0))
        .unwrap()
        .map(|r| match r.unwrap().as_str() {
            "test" => TEST,
            "fixture" => FIXTURE,
            _ => PROD,
        })
        .collect();
    assert_eq!(seg.file_classes().unwrap(), want_files);
    let want_syms: Vec<u8> = c
        .prepare(
            "SELECT s.test FROM symbols s JOIN files f ON f.id = s.file_id
             WHERE f.parse_status IN ('tree_sitter','regex','none') ORDER BY s.id",
        )
        .unwrap()
        .query_map([], |r| r.get::<_, i64>(0))
        .unwrap()
        .map(|r| r.unwrap() as u8)
        .collect();
    let got_syms: Vec<u8> = (0..seg.counts().symbols)
        .map(|s| {
            let row = seg.symbol(s).unwrap();
            assert_eq!(row.rank, 0, "the rank bits stay zero until R-RANK");
            row.test
        })
        .collect();
    assert_eq!(got_syms, want_syms);
    assert!(got_syms.contains(&TEST) && got_syms.contains(&FIXTURE));
}

#[test]
fn a_store_from_before_the_test_column_is_rebuilt() {
    let r = mixed_repo();
    let rep = index("build", r.path());
    let db = rep["index_path"].as_str().unwrap().to_string();
    {
        // what a schema-4 store looks like: no symbols.test, and its version
        let c = Connection::open(&db).unwrap();
        c.execute_batch(
            "ALTER TABLE symbols DROP COLUMN test;
             UPDATE meta SET value = '4' WHERE key = 'schema_version';",
        )
        .unwrap();
    }
    let up = index("update", r.path());
    assert_eq!(
        (up["mode"].as_str(), up["reason"].as_str()),
        (Some("full"), Some("schema_changed")),
        "{up:#}"
    );
    let (_, syms) = stored(&db);
    assert_eq!(
        syms.get(&("src/lib.rs".to_string(), "hub_works".to_string())),
        Some(&TEST)
    );
}

#[test]
fn a_segment_of_the_previous_format_is_refused_and_rewritten() {
    let r = mixed_repo();
    let rep = index("build", r.path());
    let db = rep["index_path"].as_str().unwrap().to_string();
    let seg_name: String = Connection::open_with_flags(&db, OpenFlags::SQLITE_OPEN_READ_ONLY)
        .unwrap()
        .query_row(
            "SELECT value FROM meta WHERE key = 'graph_segment'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    let seg_path = Path::new(&db).parent().unwrap().join(&seg_name);
    // stamp the footer with format 2: same length, so only the version differs
    let mut bytes = fs::read(&seg_path).unwrap();
    let needle = b"\"version\":3,";
    let at = bytes
        .windows(needle.len())
        .rposition(|w| w == needle)
        .expect("footer names its version");
    bytes[at + needle.len() - 2] = b'2';
    fs::write(&seg_path, &bytes).unwrap();

    // a reader never interprets an old layout
    assert!(reader::load_segment(Path::new(&db), GraphStorage::File).is_err());
    // the next update writes the segment again, in the current format
    let up = index("update", r.path());
    assert_eq!(up["mode"], "noop", "{up:#}");
    let (seg, _) = reader::load_segment(Path::new(&db), GraphStorage::File).unwrap();
    assert_eq!(seg.footer.version, 3);
    assert!(seg.file_classes().unwrap().contains(&FIXTURE));
}
