//! WS-39 contracts of the Rust, Python and Java resolvers (PAR-IMP-01, PAR-IMP-05),
//! exercised through the real `xmustard-core index build|update` binary against
//! disposable Git repositories built from `tests/fixtures/resolve/more/{py,java,rust}`.

use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::path::Path;
use std::process::{Command, Output};

use rusqlite::{Connection, OpenFlags};
use serde_json::Value;
use tempfile::TempDir;

const BIN: &str = env!("CARGO_BIN_EXE_xmustard-core");

fn git(root: &Path, args: &[&str]) {
    let out = Command::new("git")
        .arg("-C")
        .arg(root)
        .args(args)
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "git {args:?}: {}",
        String::from_utf8_lossy(&out.stderr)
    );
}

fn write(root: &Path, rel: &str, content: &str) {
    let p = root.join(rel);
    fs::create_dir_all(p.parent().unwrap()).unwrap();
    fs::write(&p, content).unwrap();
    // an hour old: never inside the racy stat window of the next scan
    let an_hour_ago = std::time::SystemTime::now() - std::time::Duration::from_secs(3600);
    fs::File::options()
        .write(true)
        .open(&p)
        .unwrap()
        .set_modified(an_hour_ago)
        .unwrap();
}

fn ok_json(out: &Output) -> Value {
    assert!(
        out.status.success(),
        "exit {:?}: {}",
        out.status,
        String::from_utf8_lossy(&out.stderr)
    );
    serde_json::from_slice(&out.stdout).unwrap()
}

fn index(cmd: &str, root: &Path, extra: &[&str]) -> Value {
    let mut args = vec!["index", cmd, root.to_str().unwrap()];
    args.extend_from_slice(extra);
    ok_json(&Command::new(BIN).args(&args).output().unwrap())
}

fn db(report: &Value) -> Connection {
    let path = report["index_path"].as_str().unwrap();
    Connection::open_with_flags(path, OpenFlags::SQLITE_OPEN_READ_ONLY).unwrap()
}

fn digest(root: &Path) -> String {
    index("stats", root, &["--digest"])["content_digest"]
        .as_str()
        .unwrap()
        .to_string()
}

fn fixtures() -> std::path::PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/resolve/more")
}

/// A fresh repository holding the fixture trees `(fixture, prefix)` (each fixture's
/// `truth` folder left out), every file under its prefix.
fn repo_of(fixture: &[(&str, &str)]) -> TempDir {
    fn walk(base: &Path, dir: &Path, out: &mut Vec<String>) {
        for e in fs::read_dir(dir).unwrap() {
            let p = e.unwrap().path();
            match p.is_dir() {
                true => walk(base, &p, out),
                false => out.push(p.strip_prefix(base).unwrap().to_string_lossy().into()),
            }
        }
    }
    let dir = TempDir::new().unwrap();
    for (name, prefix) in fixture {
        let base = fixtures().join(name);
        let mut rels = Vec::new();
        walk(&base, &base, &mut rels);
        for rel in rels.iter().filter(|r| !r.starts_with("truth/")) {
            let to = [*prefix, rel.as_str()]
                .into_iter()
                .filter(|s| !s.is_empty())
                .collect::<Vec<_>>()
                .join("/");
            write(
                dir.path(),
                &to,
                &fs::read_to_string(base.join(rel)).unwrap(),
            );
        }
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    dir
}

fn single(name: &str) -> TempDir {
    repo_of(&[(name, "")])
}

/// One resolved edge: (src path, src qualified name or `<file>`, kind, dst path, dst
/// qualified name or `<file>`) → (confidence, reason).
type Edges = BTreeMap<(String, String, String, String, String), (f64, String)>;

fn edges(conn: &Connection) -> Edges {
    let mut st = conn
        .prepare(
            "SELECT a.path, coalesce(s.qualified_name, '<file>'), e.kind,
                    b.path, coalesce(d.qualified_name, '<file>'), e.confidence, e.reason
             FROM edges e JOIN files a ON a.id = e.src_file JOIN files b ON b.id = e.dst_file
             LEFT JOIN symbols s ON s.id = e.src_symbol LEFT JOIN symbols d ON d.id = e.dst_symbol
             WHERE e.layer = 'symbol'",
        )
        .unwrap();
    st.query_map([], |r| {
        Ok((
            (r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?, r.get(4)?),
            (r.get(5)?, r.get(6)?),
        ))
    })
    .unwrap()
    .map(Result::unwrap)
    .collect()
}

fn has(e: &Edges, from: (&str, &str), kind: &str, to: (&str, &str)) -> Option<(f64, String)> {
    let key = (
        from.0.to_string(),
        from.1.to_string(),
        kind.to_string(),
        to.0.to_string(),
        to.1.to_string(),
    );
    e.get(&key).cloned()
}

#[track_caller]
fn edge(e: &Edges, from: (&str, &str), kind: &str, to: (&str, &str), conf: f64, reason: &str) {
    let got = has(e, from, kind, to)
        .unwrap_or_else(|| panic!("missing {from:?} {kind} {to:?}\nhave: {:#?}", e.keys()));
    assert_eq!(got.0, conf, "confidence of {from:?} {kind} {to:?}");
    assert_eq!(got.1, reason, "reason of {from:?} {kind} {to:?}");
}

/// (path, name, cause) → count
fn drops(conn: &Connection) -> BTreeSet<(String, String, String)> {
    let mut st = conn
        .prepare(
            "SELECT f.path, n.name, r.cause FROM resolve_drops r
             JOIN files f ON f.id = r.file_id JOIN names n ON n.id = r.name_id",
        )
        .unwrap();
    st.query_map([], |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)))
        .unwrap()
        .map(Result::unwrap)
        .collect()
}

fn drop_of(d: &BTreeSet<(String, String, String)>, path: &str, name: &str, cause: &str) -> bool {
    d.contains(&(path.into(), name.into(), cause.into()))
}

#[test]
fn python_binds_imports_relative_paths_namespaces_reexports_and_c3() {
    let r = single("py");
    let rep = index("build", r.path(), &[]);
    let conn = db(&rep);
    let e = edges(&conn);
    let (main, models, util, mro) = ("main.py", "pkg/models.py", "pkg/util.py", "pkg/mro.py");

    // `import pkg.util as u`: a module alias; `from pkg import twice`: a name re-exported
    // by `pkg/__init__.py` through `from .util import *`
    edge(
        &e,
        (main, "run"),
        "CALLS",
        (util, "format_value"),
        0.9,
        "module-import",
    );
    edge(&e, (main, "run"), "CALLS", (util, "twice"), 0.9, "import");
    // a namespace package (`ns/` has no `__init__.py`): `from ns import thing`
    edge(
        &e,
        (main, "run"),
        "CALLS",
        ("ns/thing.py", "make"),
        0.9,
        "module-import",
    );
    // `from pkg import Child` binds through the package's re-export to its class
    edge(
        &e,
        (main, "<file>"),
        "IMPORTS",
        (models, "Child"),
        0.9,
        "py-import",
    );
    // a receiver typed by its constructor (`c = Child()` in a function)
    edge(
        &e,
        (main, "run"),
        "CALLS",
        (models, "Child.run"),
        0.9,
        "receiver-typed",
    );
    // relative imports: `from .util import format_value`, `from . import util`
    edge(
        &e,
        (models, "<file>"),
        "IMPORTS",
        (util, "format_value"),
        0.9,
        "py-import",
    );
    edge(
        &e,
        (mro, "A.base_only"),
        "CALLS",
        (util, "twice"),
        0.9,
        "module-import",
    );
    edge(
        &e,
        (mro, "<file>"),
        "IMPORTS",
        (util, "<file>"),
        0.9,
        "py-import",
    );
    // `self.greet()` in a subclass: the base's method, found on the enclosing type
    edge(
        &e,
        (models, "Child.run"),
        "CALLS",
        (models, "Base.shout"),
        0.95,
        "this",
    );
    edge(
        &e,
        (models, "Child"),
        "EXTENDS",
        (models, "Base"),
        0.95,
        "same-file",
    );
    edge(
        &e,
        (models, "Base"),
        "HAS_METHOD",
        (models, "Base.greet"),
        0.95,
        "declaration",
    );
    // C3: D(B, C) with `who` on A and C is searched D, B, C, A: C wins (a depth-first
    // first-wins search would find A.who first)
    edge(
        &e,
        (mro, "probe"),
        "CALLS",
        (mro, "C.who"),
        0.95,
        "receiver-typed",
    );
    assert!(
        has(&e, (mro, "probe"), "CALLS", (mro, "A.who")).is_none(),
        "{e:#?}"
    );
    edge(
        &e,
        (mro, "probe"),
        "CALLS",
        (mro, "A.base_only"),
        0.95,
        "receiver-typed",
    );

    // an untyped receiver is a boundary, not an edge
    let d = drops(&conn);
    assert!(drop_of(&d, models, "upper", "receiver_untyped"), "{d:#?}");

    // every edge is a scope proof: no lexical (name-only) edge in this fixture
    let provenance: BTreeSet<String> = conn
        .prepare("SELECT DISTINCT provenance FROM edges WHERE layer = 'symbol'")
        .unwrap()
        .query_map([], |r| r.get(0))
        .unwrap()
        .map(Result::unwrap)
        .collect();
    assert_eq!(provenance, BTreeSet::from(["scope".to_string()]));
}

#[test]
fn java_binds_packages_static_imports_inheritance_interfaces_and_overloads() {
    let r = single("java");
    let rep = index("build", r.path(), &[]);
    let conn = db(&rep);
    let e = edges(&conn);
    let j = "src/main/java/com/acme/";
    let f = |n: &str| format!("{j}{n}");
    let (main, circle, base, shape, strings) = (
        f("app/Main.java"),
        f("Circle.java"),
        f("Base.java"),
        f("Shape.java"),
        f("util/Strings.java"),
    );

    // single-type import, package wildcard (`com.acme.util.*`) and static import
    edge(
        &e,
        (&main, "<file>"),
        "IMPORTS",
        (&circle, "Circle"),
        0.9,
        "java-import",
    );
    edge(
        &e,
        (&main, "<file>"),
        "IMPORTS",
        (&strings, "Strings.twice"),
        0.9,
        "java-import",
    );
    edge(
        &e,
        (&main, "Main.run"),
        "CALLS",
        (&strings, "Strings.twice"),
        0.9,
        "import",
    );
    edge(
        &e,
        (&main, "Main.run"),
        "CALLS",
        (&strings, "Strings.pad"),
        0.9,
        "static-member",
    );
    edge(
        &e,
        (&main, "Main.run"),
        "USES",
        (&strings, "Strings"),
        0.9,
        "wildcard-import",
    );
    // a receiver typed by its declaration; a method inherited from the superclass
    edge(
        &e,
        (&main, "Main.run"),
        "CALLS",
        (&circle, "Circle.describe"),
        0.9,
        "receiver-typed",
    );
    edge(
        &e,
        (&main, "Main.run"),
        "CALLS",
        (&base, "Base.greet"),
        0.9,
        "receiver-typed",
    );
    edge(
        &e,
        (&main, "Main.run"),
        "CALLS",
        (&circle, "Circle.unit"),
        0.9,
        "static-member",
    );
    // an interface-typed receiver binds to the interface member, a dispatch boundary
    edge(
        &e,
        (&main, "Main.run"),
        "CALLS",
        (&shape, "Shape.area"),
        0.9,
        "receiver-typed",
    );
    // implicit `this`: members of the class and of its superclass, same package
    edge(
        &e,
        (&circle, "Circle.describe"),
        "CALLS",
        (&circle, "Circle.area"),
        0.95,
        "implicit-this",
    );
    edge(
        &e,
        (&circle, "Circle.describe"),
        "CALLS",
        (&base, "Base.greet"),
        0.9,
        "implicit-this",
    );
    edge(
        &e,
        (&circle, "Circle"),
        "EXTENDS",
        (&base, "Base"),
        0.9,
        "same-package",
    );
    edge(
        &e,
        (&base, "Base"),
        "IMPLEMENTS",
        (&shape, "Shape"),
        0.9,
        "same-package",
    );
    edge(
        &e,
        (&strings, "Strings.twice"),
        "CALLS",
        (&strings, "Strings.pad"),
        0.95,
        "implicit-this",
    );

    // the overloaded `scale` binds to a declaration but is recorded as ambiguous
    edge(
        &e,
        (&circle, "Circle.describe"),
        "CALLS",
        (&circle, "Circle.scale"),
        0.95,
        "implicit-this",
    );
    let d = drops(&conn);
    assert!(drop_of(&d, &circle, "scale", "ambiguous"), "{d:#?}");
    assert!(drop_of(&d, &main, "area", "dispatch_boundary"), "{d:#?}");
}

#[test]
fn rust_binds_use_paths_trait_impls_and_associated_functions() {
    let r = single("rust");
    let rep = index("build", r.path(), &[]);
    let conn = db(&rep);
    let e = edges(&conn);
    let (app, shapes, util) = ("src/app.rs", "src/shapes.rs", "src/util.rs");

    // `use crate::shapes::{Circle, Shape, Square}`, `use crate::util`, an aliased `use`
    edge(
        &e,
        (app, "<file>"),
        "IMPORTS",
        (shapes, "Circle"),
        0.9,
        "use",
    );
    edge(&e, (app, "<file>"), "IMPORTS", (util, "helper"), 0.9, "use");
    edge(&e, (app, "run"), "CALLS", (util, "helper"), 0.9, "import");
    // `util::twice` through the module `use crate::util` names
    edge(
        &e,
        (app, "run"),
        "CALLS",
        (util, "twice"),
        0.9,
        "module-import",
    );
    // `Circle::new` and a local typed by it: `c.grow()`, `c.area()`
    edge(
        &e,
        (app, "run"),
        "CALLS",
        (shapes, "Circle.new"),
        0.9,
        "static-member",
    );
    edge(
        &e,
        (app, "run"),
        "CALLS",
        (shapes, "Circle.grow"),
        0.9,
        "receiver-typed",
    );
    edge(
        &e,
        (app, "run"),
        "CALLS",
        (shapes, "Circle.area"),
        0.9,
        "receiver-typed",
    );
    edge(
        &e,
        (app, "run"),
        "CALLS",
        (shapes, "Square.area"),
        0.9,
        "receiver-typed",
    );
    // `c.describe()` is the trait's default method, found through `impl Shape for Circle`
    edge(
        &e,
        (app, "run"),
        "CALLS",
        (shapes, "Shape.describe"),
        0.9,
        "receiver-typed",
    );
    // `self.area()` in a trait default method: the trait's own (dispatched) member
    edge(
        &e,
        (shapes, "Shape.describe"),
        "CALLS",
        (shapes, "Shape.area"),
        0.95,
        "this",
    );
    // an impl block's methods and trait belong to the type
    edge(
        &e,
        (shapes, "Circle"),
        "HAS_METHOD",
        (shapes, "Circle.new"),
        0.95,
        "declaration",
    );
    edge(
        &e,
        (shapes, "Circle"),
        "HAS_METHOD",
        (shapes, "Circle.area"),
        0.95,
        "declaration",
    );
    edge(
        &e,
        (shapes, "Circle"),
        "IMPLEMENTS",
        (shapes, "Shape"),
        0.95,
        "same-file",
    );
    edge(
        &e,
        (shapes, "Circle.grow"),
        "ACCESSES",
        (shapes, "Circle.r"),
        0.95,
        "this",
    );
    // `pub mod shapes;` in lib.rs loads the module's file
    edge(
        &e,
        ("src/lib.rs", "<file>"),
        "IMPORTS",
        (shapes, "<file>"),
        0.9,
        "use",
    );

    let d = drops(&conn);
    assert!(drop_of(&d, shapes, "area", "dispatch_boundary"), "{d:#?}");
    assert!(drop_of(&d, app, "len", "receiver_untyped"), "{d:#?}");
}

/// Resolver CALLS edges between callables against ground truth, per language: Python's is
/// the calls that actually run (`sys.setprofile`); Java's and Rust's are the callee each
/// call binds to by the language rules, checked to compile with javac and rustc.
/// Precision is what EVAL-09 records; recall is reported alongside it.
/// A committed repository of `(path, content)` files.
fn committed(files: &[(&str, &str)]) -> TempDir {
    let dir = TempDir::new().unwrap();
    for (rel, content) in files {
        write(dir.path(), rel, content);
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    dir
}

/// A repository of `(path, content)` files, built and indexed.
fn built(files: &[(&str, &str)]) -> (TempDir, Connection) {
    let dir = committed(files);
    let conn = db(&index("build", dir.path(), &[]));
    (dir, conn)
}

#[test]
fn rust_same_name_types_keep_their_own_methods_and_traits() {
    let (_r, conn) = built(&[
        (
            "Cargo.toml",
            "[package]\nname = \"x\"\nversion = \"0.1.0\"\n",
        ),
        (
            "src/lib.rs",
            "pub mod a;\npub mod b;\npub mod app;\npub mod shapes;\npub mod shape_impl;\n",
        ),
        (
            "src/a.rs",
            "pub trait Named { fn label(&self) -> u8; }\npub struct Config {}\nimpl Config { pub fn fresh() {} }\n",
        ),
        (
            "src/b.rs",
            "pub trait Named { fn label(&self) -> u8; }\npub struct Config {}\nimpl Config { pub fn reload(&self) {} }\nimpl Named for Config { fn label(&self) -> u8 { 1 } }\n",
        ),
        (
            "src/app.rs",
            "use crate::a::Config;\npub fn run(c: Config) { c.reload(); c.label(); }\n",
        ),
        ("src/shapes.rs", "pub struct Circle { pub r: f64 }\n"),
        (
            "src/shape_impl.rs",
            "use crate::shapes::Circle;\nimpl Circle {\n  pub fn make() -> Circle { Circle { r: 1.0 } }\n  pub fn scale(&self) -> f64 { self.r }\n}\n",
        ),
    ]);
    let e = edges(&conn);
    // a::Config has neither `reload` nor `label`: nothing binds them to b::Config
    let wrong = |to: &str| {
        e.keys()
            .any(|k| k.0 == "src/app.rs" && k.2 == "CALLS" && k.3 == "src/b.rs" && k.4 == to)
    };
    assert!(!wrong("Config.reload"), "{:#?}", e.keys());
    assert!(!wrong("Config.label"), "{:#?}", e.keys());
    // an impl block in another file: the methods belong to the struct, and `Circle { r }`
    // names the struct
    let owner: String = conn
        .query_row(
            "SELECT s.kind FROM edges e JOIN symbols s ON s.id = e.src_symbol
             JOIN symbols d ON d.id = e.dst_symbol
             WHERE e.kind = 'HAS_METHOD' AND d.qualified_name = 'Circle.make'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(owner, "Struct");
    edge(
        &e,
        ("src/shape_impl.rs", "Circle.make"),
        "USES",
        ("src/shapes.rs", "Circle"),
        0.9,
        "import",
    );
}

#[test]
fn java_single_type_import_shadows_the_same_package() {
    let (_r, conn) = built(&[
        (
            "src/com/acme/util/Strings.java",
            "package com.acme.util;\npublic class Strings { public static String shout(String s) { return s; } }\n",
        ),
        (
            "src/com/acme/app/Strings.java",
            "package com.acme.app;\npublic class Strings { public static String shout(String s) { return s; } }\n",
        ),
        (
            "src/com/acme/app/Main.java",
            "package com.acme.app;\nimport com.acme.util.Strings;\npublic class Main { void main() { Strings.shout(\"x\"); } }\n",
        ),
        (
            "src/com/acme/app/Other.java",
            "package com.acme.app;\npublic class Other { void go() { Strings.shout(\"x\"); } }\n",
        ),
    ]);
    let e = edges(&conn);
    let main = "src/com/acme/app/Main.java";
    assert!(
        has(
            &e,
            (main, "Main.main"),
            "CALLS",
            ("src/com/acme/util/Strings.java", "Strings.shout")
        )
        .is_some(),
        "{:#?}",
        e.keys()
    );
    assert!(
        has(
            &e,
            (main, "Main.main"),
            "CALLS",
            ("src/com/acme/app/Strings.java", "Strings.shout")
        )
        .is_none()
    );
    // without an import the file's own package binds
    edge(
        &e,
        ("src/com/acme/app/Other.java", "Other.go"),
        "CALLS",
        ("src/com/acme/app/Strings.java", "Strings.shout"),
        0.9,
        "static-member",
    );
}

#[test]
fn python_last_import_wins_and_a_package_does_not_import_its_own_siblings_as_roots() {
    let (_r, conn) = built(&[
        ("app/__init__.py", ""),
        ("app/first.py", "def helper():\n    return 1\n"),
        ("app/second.py", "def helper():\n    return 2\n"),
        ("app/json.py", "def loads(s):\n    return s\n"),
        (
            "app/use.py",
            "from app.first import helper\nfrom app.second import helper\nimport json\n\ndef run():\n    helper()\n    json.loads('1')\n",
        ),
    ]);
    let e = edges(&conn);
    assert!(
        has(
            &e,
            ("app/use.py", "run"),
            "CALLS",
            ("app/second.py", "helper")
        )
        .is_some(),
        "{:#?}",
        e.keys()
    );
    assert!(
        has(
            &e,
            ("app/use.py", "run"),
            "CALLS",
            ("app/first.py", "helper")
        )
        .is_none()
    );
    assert!(has(&e, ("app/use.py", "run"), "CALLS", ("app/json.py", "loads")).is_none());
}

#[test]
fn precision_against_ground_truth() {
    let mut total = (0usize, 0usize, 0usize);
    for lang in ["py", "java", "rust"] {
        let r = single(lang);
        let conn = db(&index("build", r.path(), &[]));
        let ours: BTreeSet<(String, String)> = conn
            .prepare(
                "SELECT a.path || '::' || s.qualified_name, b.path || '::' || d.qualified_name
                 FROM edges e JOIN files a ON a.id = e.src_file JOIN files b ON b.id = e.dst_file
                 JOIN symbols s ON s.id = e.src_symbol JOIN symbols d ON d.id = e.dst_symbol
                 WHERE e.layer = 'symbol' AND e.kind = 'CALLS'
                   AND d.kind IN ('Function', 'Method')",
            )
            .unwrap()
            .query_map([], |r| Ok((r.get(0)?, r.get(1)?)))
            .unwrap()
            .map(Result::unwrap)
            .collect();
        let truth_file = fixtures()
            .join(lang)
            .join(format!("truth/{lang}_calls.json"));
        let truth: BTreeSet<(String, String)> =
            serde_json::from_str::<Vec<(String, String)>>(&fs::read_to_string(truth_file).unwrap())
                .unwrap()
                .into_iter()
                .collect();
        let hit = ours.intersection(&truth).count();
        let precision = hit as f64 / ours.len().max(1) as f64;
        let recall = hit as f64 / truth.len().max(1) as f64;
        eprintln!(
            "resolver precision {lang}: {hit}/{} = {precision:.3}, recall {hit}/{} = {recall:.3}\n  \
             false: {:?}\n  missed: {:?}",
            ours.len(),
            truth.len(),
            ours.difference(&truth).collect::<Vec<_>>(),
            truth.difference(&ours).collect::<Vec<_>>(),
        );
        assert!(precision >= 0.9, "{lang} precision {precision:.3}");
        assert!(recall >= 0.9, "{lang} recall {recall:.3}");
        total = (total.0 + hit, total.1 + ours.len(), total.2 + truth.len());
    }
    eprintln!(
        "resolver precision overall: {}/{} = {:.3}, recall {}/{} = {:.3}",
        total.0,
        total.1,
        total.0 as f64 / total.1 as f64,
        total.0,
        total.2,
        total.0 as f64 / total.2 as f64
    );
}

#[test]
fn coverage_is_reported_per_language() {
    let r = repo_of(&[("py", "py"), ("java", "java"), ("rust", "rust")]);
    let rep = index("build", r.path(), &[]);
    let langs = &rep["counters"]["resolve"]["languages"];
    for (family, files) in [("python", 6), ("java", 5), ("rust", 4)] {
        assert_eq!(langs[family]["files"], files, "{family}: {langs:#}");
        assert!(langs[family]["edges"].as_u64().unwrap() > 0, "{langs:#}");
    }
    assert_eq!(rep["counters"]["resolve"]["files"], 15);
    // the same trees resolved apart give the same edges: paths under a prefix bind alike
    let apart = edges(&db(&index("build", single("py").path(), &[])));
    let together = edges(&db(&rep));
    let stripped: Edges = together
        .into_iter()
        .filter(|(k, _)| k.0.starts_with("py/"))
        .map(|(k, v)| {
            (
                (
                    k.0.trim_start_matches("py/").into(),
                    k.1,
                    k.2,
                    k.3.trim_start_matches("py/").into(),
                    k.4,
                ),
                v,
            )
        })
        .collect();
    assert_eq!(apart, stripped);
}

#[test]
fn update_after_an_export_or_a_module_change_matches_a_full_build() {
    let r = single("py");
    index("build", r.path(), &[]);
    // rename an export the importers name, and import modules that do not exist yet
    write(
        r.path(),
        "pkg/util.py",
        "def format_value(x):\n    return str(x)\n\n\ndef double(x):\n    return format_value(x) * 2\n",
    );
    write(
        r.path(),
        "main.py",
        "import pkg.util as u\nimport late\nimport sidefx\nfrom pkg import Child, twice\n\n\n\
         def run():\n    late.go()\n    twice(3)\n    return u.double(1)\n",
    );
    let rep = index("update", r.path(), &[]);
    assert_eq!(rep["mode"], "incremental");
    // a module with a symbol, and one with none (only its import edge tells)
    write(r.path(), "late.py", "def go():\n    return 1\n");
    write(r.path(), "sidefx.py", "print('loaded')\n");
    git(r.path(), &["add", "-A"]);
    let rep = index("update", r.path(), &[]);
    assert_eq!(rep["mode"], "incremental");
    let incremental = edges(&db(&rep));
    assert!(
        has(&incremental, ("main.py", "run"), "CALLS", ("late.py", "go")).is_some(),
        "{incremental:#?}"
    );
    assert!(
        has(
            &incremental,
            ("main.py", "<file>"),
            "IMPORTS",
            ("sidefx.py", "<file>")
        )
        .is_some(),
        "{incremental:#?}"
    );
    let digest_after = digest(r.path());
    let full = edges(&db(&index("build", r.path(), &[])));
    assert_eq!(
        digest_after,
        digest(r.path()),
        "update drifted from a full build"
    );
    assert_eq!(incremental, full, "update edges drifted from a full build");

    // removing the modules again unbinds the imports
    fs::remove_file(r.path().join("late.py")).unwrap();
    fs::remove_file(r.path().join("sidefx.py")).unwrap();
    git(r.path(), &["add", "-A"]);
    git(r.path(), &["commit", "-qm", "rm"]);
    let rep = index("update", r.path(), &[]);
    let incremental = edges(&db(&rep));
    let full = edges(&db(&index("build", r.path(), &[])));
    assert_eq!(incremental, full, "delete drifted from a full build");
    assert!(
        has(&full, ("main.py", "run"), "CALLS", ("late.py", "go")).is_none(),
        "{full:#?}"
    );
}

/// Drops of one file, any cause, on `name`.
fn causes_of(d: &BTreeSet<(String, String, String)>, path: &str, name: &str) -> Vec<String> {
    d.iter()
        .filter(|(p, n, _)| p == path && n == name)
        .map(|(.., c)| c.clone())
        .collect()
}

#[track_caller]
fn untyped_impact(root: &Path, symbol: &str) {
    lower_bound_impact(root, symbol, "receiver_untyped");
}

/// Impact on `symbol` is a lower bound with at least one `cause`.
#[track_caller]
fn lower_bound_impact(root: &Path, symbol: &str, cause: &str) {
    let v = index("impact", root, &["--symbol", symbol]);
    assert_eq!(v["graph"], "resolved", "{v:#}");
    assert_eq!(v["epistemic"]["completeness"], "lower_bound", "{v:#}");
    assert!(
        v["epistemic"]["causes"][cause].as_u64().unwrap_or(0) >= 1,
        "{v:#}"
    );
}

// G-UNTYPED: a dotted receiver whose head is a value in scope (`self.repo`, a parameter's
// attribute) fails as untyped and is kept, so impact on the member is a lower bound; a
// stdlib module import stays External and is not kept.
#[test]
fn python_dotted_receivers_are_untyped_not_external() {
    let r = committed(&[
        (
            "repo.py",
            "class Repo:\n    def save(self):\n        return 1\n",
        ),
        (
            "svc.py",
            "import os\nfrom repo import Repo\n\n\nclass Svc:\n    def __init__(self):\n        \
             self.repo = Repo()\n\n    def run(self):\n        return self.repo.save()\n\n\n\
             def where():\n    return os.path.join(\"a\", \"b\")\n",
        ),
        (
            "use.py",
            "def through(holder):\n    return holder.repo.save()\n",
        ),
    ]);
    let rep = index("build", r.path(), &[]);
    let d = drops(&db(&rep));
    assert_eq!(
        causes_of(&d, "svc.py", "save"),
        ["receiver_untyped"],
        "{d:#?}"
    );
    assert_eq!(
        causes_of(&d, "use.py", "save"),
        ["receiver_untyped"],
        "{d:#?}"
    );
    // `os.path.join`: an import bound to a module outside the repository, counted only
    assert!(causes_of(&d, "svc.py", "join").is_empty(), "{d:#?}");
    let python = &rep["counters"]["resolve"]["languages"]["python"];
    assert!(
        python["drops"]["external"].as_u64().unwrap() >= 1,
        "{python:#}"
    );
    untyped_impact(r.path(), "Repo.save");
}

// G-UNTYPED: a Java bare field receiver (`repo.save()`) fails as untyped and is kept; a
// member type of the enclosing class is a static access through it; a name nothing in
// the repository declares (`Math`) stays External.
#[test]
fn java_field_receivers_are_untyped_and_member_types_are_static() {
    let r = committed(&[
        (
            "src/com/acme/Repo.java",
            "package com.acme;\npublic class Repo { public void save() {} }\n",
        ),
        (
            "src/com/acme/Svc.java",
            "package com.acme;\npublic class Svc {\n  private Repo repo = new Repo();\n  \
             int run() { repo.save(); return Math.max(1, 2); }\n}\n",
        ),
        (
            "src/com/acme/Outer.java",
            "package com.acme;\npublic class Outer {\n  static class Helper { static void help() {} }\n  \
             void run() { Helper.help(); }\n}\n",
        ),
    ]);
    let rep = index("build", r.path(), &[]);
    let conn = db(&rep);
    let d = drops(&conn);
    let svc = "src/com/acme/Svc.java";
    assert_eq!(causes_of(&d, svc, "save"), ["receiver_untyped"], "{d:#?}");
    assert!(causes_of(&d, svc, "max").is_empty(), "{d:#?}");
    let outer = "src/com/acme/Outer.java";
    edge(
        &edges(&conn),
        (outer, "Outer.run"),
        "CALLS",
        (outer, "Outer.Helper.help"),
        0.95,
        "static-member",
    );
    untyped_impact(r.path(), "Repo.save");
}

// G-UNTYPED: a field a base class gains or loses, two levels up, re-resolves a subclass's
// bare qualifier (the qualifier is also a read reference of the field's name), so an
// update matches a full build.
#[test]
fn java_inherited_field_change_reresolves_subclass_qualifiers() {
    let base = "src/com/acme/Base.java";
    let child = "src/com/acme/Child.java";
    let r = committed(&[
        (
            "src/com/acme/Repo.java",
            "package com.acme;\npublic class Repo { public void save() {} }\n",
        ),
        (base, "package com.acme;\npublic class Base {\n}\n"),
        (
            "src/com/acme/Mid.java",
            "package com.acme;\npublic class Mid extends Base {\n}\n",
        ),
        (
            child,
            "package com.acme;\npublic class Child extends Mid {\n  void go() { repo.save(); }\n}\n",
        ),
    ]);
    let d = drops(&db(&index("build", r.path(), &[])));
    assert!(causes_of(&d, child, "save").is_empty(), "{d:#?}");
    for (content, want) in [
        (
            "package com.acme;\npublic class Base {\n  protected Repo repo;\n}\n",
            vec!["receiver_untyped".to_string()],
        ),
        ("package com.acme;\npublic class Base {\n}\n", vec![]),
    ] {
        write(r.path(), base, content);
        let rep = index("update", r.path(), &[]);
        assert_eq!(rep["mode"], "incremental");
        let d = drops(&db(&rep));
        assert_eq!(causes_of(&d, child, "save"), want, "{d:#?}");
        let incremental = digest(r.path());
        index("build", r.path(), &[]);
        assert_eq!(
            incremental,
            digest(r.path()),
            "update drifted from a full build"
        );
    }
}

/// A repository of `files`: the reference to `name` in `path` is a kept
/// `receiver_untyped` drop, and impact on `symbol` is a lower bound for it.
#[track_caller]
fn untyped_case(files: &[(&str, &str)], path: &str, name: &str, symbol: &str) {
    let r = committed(files);
    let d = drops(&db(&index("build", r.path(), &[])));
    assert_eq!(
        causes_of(&d, path, name),
        ["receiver_untyped"],
        "{path}: {d:#?}"
    );
    untyped_impact(r.path(), symbol);
}

const PY_REPO: (&str, &str) = (
    "repo.py",
    "class Repo:\n    instance = None\n\n    def save(self):\n        return 1\n",
);
const JAVA_REPO: (&str, &str) = (
    "src/com/acme/Repo.java",
    "package com.acme;\npublic class Repo { public void save() {} }\n",
);
const JAVA_REGISTRY: (&str, &str) = (
    "src/com/acme/Registry.java",
    "package com.acme;\npublic class Registry {\n  public static Repo INSTANCE = new Repo();\n}\n",
);

// G-UNTYPED: a dotted qualifier whose head names an in-repo symbol that is no local (an
// imported class, a module-level variable here or through an import, a same-package or
// imported Java class) leaves its member untyped and kept, never External; so does a
// parameter that shadows an imported module, and a Java field that shares its name with
// a method declared before it. Each case alone makes impact on the member a lower bound.
const PY_SETTINGS: &str = "from repo import Repo\n\n\nclass Settings:\n    def __init__(self):\n        \
                           self.db = Repo()\n\n\nsettings = Settings()\n";

#[test]
fn python_imported_class_head_is_untyped() {
    let app = "from repo import Repo\n\n\ndef run():\n    return Repo.instance.save()\n";
    untyped_case(&[PY_REPO, ("app.py", app)], "app.py", "save", "Repo.save");
}

#[test]
fn python_imported_module_variable_head_is_untyped() {
    let app = "from config import settings\n\n\ndef run():\n    return settings.db.save()\n";
    untyped_case(
        &[PY_REPO, ("config.py", PY_SETTINGS), ("app.py", app)],
        "app.py",
        "save",
        "Repo.save",
    );
}

#[test]
fn python_own_module_variable_head_is_untyped() {
    let config = format!("{PY_SETTINGS}\n\ndef run():\n    return settings.db.save()\n");
    untyped_case(
        &[PY_REPO, ("config.py", config.as_str())],
        "config.py",
        "save",
        "Repo.save",
    );
}

#[test]
fn python_parameter_shadowing_an_imported_module_is_untyped() {
    let app = "import repo\n\n\ndef run(repo):\n    return repo.Repo.save()\n";
    untyped_case(&[PY_REPO, ("app.py", app)], "app.py", "save", "Repo.save");
}

#[test]
fn java_same_package_class_head_is_untyped() {
    let single = "src/com/acme/Single.java";
    let src =
        "package com.acme;\npublic class Single {\n  void go() { Registry.INSTANCE.save(); }\n}\n";
    untyped_case(
        &[JAVA_REPO, JAVA_REGISTRY, (single, src)],
        single,
        "save",
        "Repo.save",
    );
}

#[test]
fn java_imported_class_head_is_untyped() {
    let other = "src/com/other/Use.java";
    let src = "package com.other;\nimport com.acme.Registry;\npublic class Use {\n  \
               void go() { Registry.INSTANCE.save(); }\n}\n";
    untyped_case(
        &[JAVA_REPO, JAVA_REGISTRY, (other, src)],
        other,
        "save",
        "Repo.save",
    );
}

#[test]
fn java_field_named_like_an_earlier_method_is_untyped() {
    let sizes = "src/com/acme/Sizes.java";
    let src = "package com.acme;\npublic class Sizes {\n  int size() { return 0; }\n  Repo size;\n  \
               void go() { size.save(); }\n}\n";
    untyped_case(&[JAVA_REPO, (sizes, src)], sizes, "save", "Repo.save");
}

// G-UNTYPED: a Java call through an object that is no plain name (`this.repo.save()`,
// `get().save()`, `new Repo().save()`) is a member call with an untyped receiver: kept,
// and never bound as a bare name to the enclosing class's own `save`.
#[test]
fn java_calls_through_any_object_are_untyped_not_bare_names() {
    let chain = "src/com/acme/Chain.java";
    for call in ["this.repo.save()", "get().save()", "new Repo().save()"] {
        let src = format!(
            "package com.acme;\npublic class Chain {{\n  Repo repo;\n  \
             Repo get() {{ return repo; }}\n  void save() {{}}\n  void go() {{ {call}; }}\n}}\n"
        );
        let r = committed(&[JAVA_REPO, (chain, src.as_str())]);
        let conn = db(&index("build", r.path(), &[]));
        let d = drops(&conn);
        assert_eq!(
            causes_of(&d, chain, "save"),
            ["receiver_untyped"],
            "{call}: {d:#?}"
        );
        let e = edges(&conn);
        assert!(
            has(&e, (chain, "Chain.go"), "CALLS", (chain, "Chain.save")).is_none(),
            "{call}: {e:#?}"
        );
        untyped_impact(r.path(), "Repo.save");
    }
}

// G-UNTYPED: a dotted head bound by an import to a module outside the repository, or
// declared nowhere, stays External: counted, not kept.
#[test]
fn dotted_heads_outside_the_repository_stay_external() {
    let r = committed(&[
        PY_REPO,
        (
            "app.py",
            "import os\nfrom os import path\n\n\ndef run():\n    return path.sep.join(\"a\") + \
             os.path.join(\"b\") + nowhere.thing.join(\"c\")\n",
        ),
        (
            "src/com/acme/Out.java",
            "package com.acme;\npublic class Out {\n  void go() { System.out.println(\"x\"); }\n}\n",
        ),
    ]);
    let rep = index("build", r.path(), &[]);
    let d = drops(&db(&rep));
    assert!(causes_of(&d, "app.py", "join").is_empty(), "{d:#?}");
    assert!(
        causes_of(&d, "src/com/acme/Out.java", "println").is_empty(),
        "{d:#?}"
    );
    for lang in ["python", "java"] {
        let l = &rep["counters"]["resolve"]["languages"][lang];
        assert!(l["drops"]["external"].as_u64().unwrap() >= 1, "{l:#}");
    }
}

// G-UNTYPED: adding or removing the declaration a dotted head names re-resolves the
// qualifier (`Registry.INSTANCE.save()` is untyped while `Registry` exists, External
// once nothing declares it), and an update matches a full build.
#[test]
fn a_dotted_head_declaration_change_reresolves_the_qualifier() {
    let single = "src/com/acme/Single.java";
    let r = committed(&[
        JAVA_REPO,
        (
            single,
            "package com.acme;\npublic class Single {\n  void go() { Registry.INSTANCE.save(); }\n}\n",
        ),
    ]);
    let d = drops(&db(&index("build", r.path(), &[])));
    assert!(causes_of(&d, single, "save").is_empty(), "{d:#?}");
    for (present, want) in [
        (true, vec!["receiver_untyped".to_string()]),
        (false, vec![]),
    ] {
        match present {
            true => write(r.path(), JAVA_REGISTRY.0, JAVA_REGISTRY.1),
            false => fs::remove_file(r.path().join(JAVA_REGISTRY.0)).unwrap(),
        }
        git(r.path(), &["add", "-A"]);
        let rep = index("update", r.path(), &[]);
        assert_eq!(rep["mode"], "incremental");
        let d = drops(&db(&rep));
        assert_eq!(causes_of(&d, single, "save"), want, "{d:#?}");
        let incremental = digest(r.path());
        index("build", r.path(), &[]);
        assert_eq!(
            incremental,
            digest(r.path()),
            "update drifted from a full build"
        );
    }
}

// G-UNTYPED: a dotted qualifier whose head an import binds to an in-repo module that
// does not hold the whole path (`config.settings.db` after `import config`,
// `models.Repo.instance` after `from app import models`) is typed through that module:
// the member is untyped and kept, never External.
#[test]
fn python_module_import_head_is_untyped() {
    let app = "import config\n\n\ndef run():\n    return config.settings.db.save()\n";
    untyped_case(
        &[PY_REPO, ("config.py", PY_SETTINGS), ("app.py", app)],
        "app.py",
        "save",
        "Repo.save",
    );
}

#[test]
fn python_from_imported_module_class_head_is_untyped() {
    let use_ = "from app import models\n\n\ndef run():\n    return models.Repo.instance.save()\n";
    untyped_case(
        &[
            ("app/__init__.py", ""),
            ("app/models.py", PY_REPO.1),
            ("use.py", use_),
        ],
        "use.py",
        "save",
        "Repo.save",
    );
}

// G-UNTYPED: a class reached through an imported module is a static access through it
// (`models.Repo.save(r)`), where it used to end External.
#[test]
fn python_class_through_an_imported_module_binds_its_members() {
    let (_r, conn) = built(&[
        ("app/__init__.py", ""),
        ("app/models.py", PY_REPO.1),
        (
            "use.py",
            "from app import models\nimport app.models\n\n\ndef run(r):\n    \
             return models.Repo.save(r) + app.models.Repo.save(r)\n",
        ),
    ]);
    edge(
        &edges(&conn),
        ("use.py", "run"),
        "CALLS",
        ("app/models.py", "Repo.save"),
        0.9,
        "static-member",
    );
    let d = drops(&conn);
    assert!(causes_of(&d, "use.py", "save").is_empty(), "{d:#?}");
}

// G-UNTYPED: Python loop, `with`, `except`, comprehension, walrus and lambda targets are
// locals: a member through them is untyped and kept, never External.
#[test]
fn python_loop_with_and_comprehension_targets_are_untyped() {
    for body in [
        "    for repo in repos:\n        repo.save()\n",
        "    for i, repo in pairs(repos):\n        repo.save()\n",
        "    with opened(repos) as repo:\n        repo.save()\n",
        "    try:\n        pass\n    except Failure as repo:\n        repo.save()\n",
        "    return [repo.save() for repo in repos]\n",
        "    if (repo := first(repos)):\n        repo.save()\n",
        "    return sorted(repos, key=lambda repo: repo.save())\n",
    ] {
        let app = format!("def run(repos):\n{body}");
        let r = committed(&[PY_REPO, ("app.py", app.as_str())]);
        let d = drops(&db(&index("build", r.path(), &[])));
        assert_eq!(
            causes_of(&d, "app.py", "save"),
            ["receiver_untyped"],
            "{body}: {d:#?}"
        );
        untyped_impact(r.path(), "Repo.save");
    }
}

const JAVA_ITEM: (&str, &str) = (
    "src/com/acme/Item.java",
    "package com.acme;\npublic class Item { public int price; }\n",
);
const JAVA_ORDER: (&str, &str) = (
    "src/com/acme/Order.java",
    "package com.acme;\npublic class Order {\n  public Item item;\n  public void ship() {}\n}\n",
);

// G-UNTYPED: a nested field read or write through a Java enhanced-for, lambda, catch,
// resource or pattern variable (`o.item.price`) is untyped and kept, so impact on the
// field is a lower bound; a declared loop variable types its receiver (`o.ship()`).
#[test]
fn java_loop_and_lambda_heads_are_untyped() {
    let use_ = "src/com/acme/Use.java";
    for body in [
        "for (Order o : orders) { t += o.item.price; }",
        "for (Order o : orders) { o.item.price = t; }",
        "orders.forEach(o -> System.out.println(o.item.price));",
        "orders.forEach((o) -> System.out.println(o.item.price));",
        "for (Object x : orders) { if (x instanceof Order o) { t += o.item.price; } }",
        "try { t = 1; } catch (RuntimeException o) { t += o.item.price; }",
    ] {
        let src = format!(
            "package com.acme;\npublic class Use {{\n  int total(java.util.List<Order> orders) {{\n    \
             int t = 0;\n    {body}\n    return t;\n  }}\n}}\n"
        );
        let r = committed(&[JAVA_ITEM, JAVA_ORDER, (use_, src.as_str())]);
        let d = drops(&db(&index("build", r.path(), &[])));
        assert_eq!(
            causes_of(&d, use_, "price"),
            ["receiver_untyped"],
            "{body}: {d:#?}"
        );
        untyped_impact(r.path(), "Item.price");
    }
    let src = "package com.acme;\npublic class Use {\n  void all(java.util.List<Order> orders) {\n    \
               for (Order o : orders) { o.ship(); }\n  }\n}\n";
    let (_r, conn) = built(&[JAVA_ITEM, JAVA_ORDER, (use_, src)]);
    edge(
        &edges(&conn),
        (use_, "Use.all"),
        "CALLS",
        ("src/com/acme/Order.java", "Order.ship"),
        0.9,
        "receiver-typed",
    );
}

// G-UNTYPED: a Java member type reached through another class (`Outer.Inner.run()`) and
// a fully qualified in-repo name (`com.acme.Util.run()`, `com.acme.Util.LIMIT`) bind as
// the language resolves them, `Outer.this.m()` binds the enclosing instance's method,
// and a fully qualified name outside the repository stays External.
#[test]
fn java_nested_types_and_qualified_names_bind() {
    let outer = "src/com/acme/Outer.java";
    let util = "src/com/acme/Util.java";
    let use_ = "src/com/other/Use.java";
    let (_r, conn) = built(&[
        (
            outer,
            "package com.acme;\npublic class Outer {\n  public static class Inner { public static void run() {} }\n  \
             void m() {}\n  class In { void go() { Outer.this.m(); } }\n}\n",
        ),
        (
            util,
            "package com.acme;\npublic class Util {\n  public static int LIMIT = 1;\n  \
             public static void run() {}\n}\n",
        ),
        (
            use_,
            "package com.other;\nimport com.acme.Outer;\npublic class Use {\n  int go() {\n    \
             Outer.Inner.run();\n    com.acme.Util.run();\n    java.util.Collections.emptyList();\n    \
             return com.acme.Util.LIMIT;\n  }\n}\n",
        ),
    ]);
    let e = edges(&conn);
    edge(
        &e,
        (use_, "Use.go"),
        "CALLS",
        (outer, "Outer.Inner.run"),
        0.9,
        "static-member",
    );
    edge(
        &e,
        (use_, "Use.go"),
        "CALLS",
        (util, "Util.run"),
        0.9,
        "qualified-name",
    );
    edge(
        &e,
        (use_, "Use.go"),
        "ACCESSES",
        (util, "Util.LIMIT"),
        0.9,
        "qualified-name",
    );
    edge(
        &e,
        (outer, "Outer.In.go"),
        "CALLS",
        (outer, "Outer.m"),
        0.95,
        "this",
    );
    let d = drops(&conn);
    for name in ["run", "LIMIT", "emptyList", "m"] {
        assert!(causes_of(&d, use_, name).is_empty(), "{name}: {d:#?}");
    }
    assert!(causes_of(&d, outer, "m").is_empty(), "{d:#?}");
}

const JAVA_BOX: (&str, &str) = (
    "src/com/acme/Box.java",
    "package com.acme;\npublic class Box { public void ship() {} }\n",
);
const JAVA_ERRORS: (&str, &str) = (
    "src/com/acme/AErr.java",
    "package com.acme;\npublic class AErr extends RuntimeException { public int code() { return 1; } }\n",
);

// G-UNTYPED: the scope model has no blocks, so two bindings of one name in one method
// with different types (sibling loops, sibling catch blocks, a typed loop variable and
// an untyped lambda parameter) leave every receiver through that name untyped and kept:
// none of them is typed by whichever binding came first. Only the second binding's
// site calls the member, so an edge typed by the first binding would be wrong.
#[test]
fn java_same_name_bindings_of_different_types_are_untyped() {
    let use_ = "src/com/acme/Use.java";
    for (body, name, wrong) in [
        (
            "for (Order o : orders) { o.item = null; }\n    for (Box o : boxes) { o.ship(); }",
            "ship",
            ("src/com/acme/Order.java", "Order.ship"),
        ),
        (
            "for (Order o : orders) { o.item = null; }\n    boxes.forEach(o -> o.ship());",
            "ship",
            ("src/com/acme/Order.java", "Order.ship"),
        ),
        (
            "try { t = 1; } catch (AErr e) { t += 1; }\n    \
             try { t = 2; } catch (IllegalStateException e) { t += e.code(); }",
            "code",
            ("src/com/acme/AErr.java", "AErr.code"),
        ),
    ] {
        let src = format!(
            "package com.acme;\npublic class Use {{\n  int all(java.util.List<Order> orders, \
             java.util.List<Box> boxes) {{\n    int t = 0;\n    {body}\n    return t;\n  }}\n}}\n"
        );
        let (_r, conn) = built(&[
            JAVA_ITEM,
            JAVA_ORDER,
            JAVA_BOX,
            JAVA_ERRORS,
            (use_, src.as_str()),
        ]);
        let e = edges(&conn);
        assert!(
            has(&e, (use_, "Use.all"), "CALLS", wrong).is_none(),
            "{body}: {:#?}",
            e.keys()
        );
        let d = drops(&conn);
        assert_eq!(
            causes_of(&d, use_, name),
            ["receiver_untyped"],
            "{body}: {d:#?}"
        );
    }
}

// G-UNTYPED: a Java bare call names a method, never a variable (methods and variables
// are separate namespaces), so a parameter, loop or lambda variable of the same name
// does not hide the call's edge.
#[test]
fn java_bare_calls_are_never_locals() {
    let job = "src/com/acme/Job.java";
    let (_r, conn) = built(&[(
        job,
        "package com.acme;\npublic class Job {\n  void run() {}\n  void save() {}\n  \
         void go(Runnable run, java.util.List<String> xs) {\n    run();\n    \
         xs.forEach(save -> {});\n    save();\n  }\n}\n",
    )]);
    let e = edges(&conn);
    for to in ["Job.run", "Job.save"] {
        edge(
            &e,
            (job, "Job.go"),
            "CALLS",
            (job, to),
            0.95,
            "implicit-this",
        );
    }
}

// G-UNTYPED: a Python comprehension target or lambda parameter is scoped to its
// expression. At module level it is not visible in a function, so a bare call there of
// a module function of the same name keeps its edge.
#[test]
fn python_module_level_comprehension_and_lambda_targets_do_not_hide_bare_names() {
    for top in [
        "DEFAULTS = {key: v for key, v in ENV.items()}\n",
        "SCALE = lambda key: key + 1\n",
    ] {
        let app = format!(
            "ENV = {{}}\n\n\ndef key():\n    return 1\n\n\n{top}\n\ndef run():\n    return key()\n"
        );
        let (_r, conn) = built(&[("app.py", app.as_str())]);
        edge(
            &edges(&conn),
            ("app.py", "run"),
            "CALLS",
            ("app.py", "key"),
            0.95,
            "same-file",
        );
    }
}

// G-UNTYPED: in a function, a bare name that a comprehension target or lambda parameter
// of the function also binds is that binding inside its expression and the module's
// name elsewhere. The resolver has no expression positions, so where the module
// declares the name the reference is a kept `ambiguous` drop: never a silent local
// (impact `exact` without the caller), never an edge that is wrong inside the
// expression (`[LIMIT + 1 for LIMIT in xs]` does not read the module's `LIMIT`).
#[test]
fn python_function_level_scoped_targets_leave_module_names_ambiguous() {
    for (body, name, symbol, kind) in [
        (
            "    names = [key for key in ENV]\n    return key()\n",
            "key",
            "key",
            "CALLS",
        ),
        (
            "    pick = sorted(ENV, key=lambda key: key)\n    return key()\n",
            "key",
            "key",
            "CALLS",
        ),
        (
            "    return [LIMIT + 1 for LIMIT in ENV]\n",
            "LIMIT",
            "LIMIT",
            "ACCESSES",
        ),
    ] {
        let app =
            format!("ENV = {{}}\nLIMIT = 3\n\n\ndef key():\n    return 1\n\n\ndef run():\n{body}");
        let r = committed(&[("app.py", app.as_str())]);
        let conn = db(&index("build", r.path(), &[]));
        let e = edges(&conn);
        assert!(
            has(&e, ("app.py", "run"), kind, ("app.py", symbol)).is_none(),
            "{body}: {:#?}",
            e.keys()
        );
        let d = drops(&conn);
        assert_eq!(
            causes_of(&d, "app.py", name),
            ["ambiguous"],
            "{body}: {d:#?}"
        );
        lower_bound_impact(r.path(), symbol, "ambiguous");
    }
}

// G-UNTYPED: a Java enhanced-for, lambda, catch or pattern variable is scoped to its
// statement or expression, but the resolver binds it to the whole method. A bare read
// or write of its name where an enclosing type declares a field of that name may be
// either, so it is a kept `ambiguous` drop, never a silent local: impact on the field
// is a lower bound. A receiver through the variable is still typed by it, and one no
// field shares stays a local.
#[test]
fn java_scoped_variables_named_like_fields_are_ambiguous() {
    let c = "src/com/acme/C.java";
    let (r, conn) = built(&[
        JAVA_ITEM,
        JAVA_ORDER,
        (
            "src/com/acme/Listener.java",
            "package com.acme;\npublic class Listener { public void handle() {} }\n",
        ),
        (
            c,
            "package com.acme;\npublic class C {\n  int count;\n  int total;\n  Listener listener;\n  \
             int f(java.util.List<Integer> xs) { xs.forEach(count -> {}); return count; }\n  \
             int k(java.util.List<Integer> xs) { xs.forEach((Integer total) -> {}); return total; }\n  \
             void g(java.util.List<Listener> extra) { for (Listener listener : extra) { listener.handle(); } }\n  \
             int h(java.util.List<Order> orders) { int t = 0; for (Order o : orders) { t += o.item.price; } return t; }\n}\n",
        ),
    ]);
    let e = edges(&conn);
    for (method, field) in [("C.f", "C.count"), ("C.k", "C.total")] {
        assert!(
            has(&e, (c, method), "ACCESSES", (c, field)).is_none(),
            "{method}: {:#?}",
            e.keys()
        );
    }
    // the loop variable types `listener.handle()` only where no field shares its name
    assert!(
        has(
            &e,
            (c, "C.g"),
            "CALLS",
            ("src/com/acme/Listener.java", "Listener.handle")
        )
        .is_none(),
        "{:#?}",
        e.keys()
    );
    let d = drops(&conn);
    assert_eq!(causes_of(&d, c, "count"), ["ambiguous"], "{d:#?}");
    assert_eq!(causes_of(&d, c, "total"), ["ambiguous"], "{d:#?}");
    assert_eq!(causes_of(&d, c, "listener"), ["ambiguous"], "{d:#?}");
    assert_eq!(causes_of(&d, c, "handle"), ["receiver_untyped"], "{d:#?}");
    assert!(causes_of(&d, c, "o").is_empty(), "{d:#?}");
    lower_bound_impact(r.path(), "C.count", "ambiguous");
    lower_bound_impact(r.path(), "C.total", "ambiguous");
}

// G-UNTYPED: a Python function local the extractor binds no type for (assigned from
// anything but a call, or inside a nested block) is still a value of the function: a
// member through it is untyped and kept, never External.
#[test]
fn python_written_locals_are_untyped() {
    for body in [
        "    repo = holder.repo\n    return repo.save()\n",
        "    repo = holder['repo']\n    return repo.save()\n",
        "    if holder:\n        repo = make(holder)\n        return repo.save()\n",
    ] {
        let app = format!("def run(holder):\n{body}");
        untyped_case(
            &[PY_REPO, ("app.py", app.as_str())],
            "app.py",
            "save",
            "Repo.save",
        );
    }
}

// G-UNTYPED: a plain assignment in a function is not a local for a bare name (`global`
// makes it the module's): the read keeps its edge to the module variable.
#[test]
fn python_written_names_do_not_hide_module_variables() {
    let (_r, conn) = built(&[(
        "app.py",
        "current = None\n\n\ndef reset():\n    global current\n    current = None\n    \
         return current\n",
    )]);
    assert!(
        has(
            &edges(&conn),
            ("app.py", "reset"),
            "ACCESSES",
            ("app.py", "current")
        )
        .is_some(),
        "{:#?}",
        edges(&conn).keys()
    );
}

// G-UNTYPED: a Java fully qualified name through a package no changed file names
// (`com.acme.sub.Helper.f()`): a sibling file that makes the package appear or
// disappear re-resolves it (Unresolved while the package exists without `Helper`,
// External once nothing declares it), and an update matches a full build.
#[test]
fn a_java_package_appearing_reresolves_fully_qualified_names() {
    let use_ = "src/org/x/Use.java";
    let other = "src/com/acme/sub/Other.java";
    let r = committed(&[(
        use_,
        "package org.x;\npublic class Use {\n  void go() { com.acme.sub.Helper.f(); }\n}\n",
    )]);
    let d = drops(&db(&index("build", r.path(), &[])));
    assert!(causes_of(&d, use_, "f").is_empty(), "{d:#?}");
    for (present, want) in [(true, vec!["unresolved".to_string()]), (false, vec![])] {
        match present {
            true => write(
                r.path(),
                other,
                "package com.acme.sub;\npublic class Other {}\n",
            ),
            false => fs::remove_file(r.path().join(other)).unwrap(),
        }
        git(r.path(), &["add", "-A"]);
        let rep = index("update", r.path(), &[]);
        assert_eq!(rep["mode"], "incremental");
        let d = drops(&db(&rep));
        assert_eq!(causes_of(&d, use_, "f"), want, "{d:#?}");
        let incremental = digest(r.path());
        index("build", r.path(), &[]);
        assert_eq!(
            incremental,
            digest(r.path()),
            "update drifted from a full build"
        );
    }
}

// G-UNTYPED: a Rust dotted qualifier is a path (`util::inner::twice()`), which a local
// of the same name as its head (`let util`) does not shadow: it still binds through the
// module the `use` names, never as an untyped receiver.
#[test]
fn rust_paths_are_not_shadowed_by_locals() {
    let app = "src/app.rs";
    let (_r, conn) = built(&[
        (
            "Cargo.toml",
            "[package]\nname = \"x\"\nversion = \"0.1.0\"\n",
        ),
        ("src/lib.rs", "pub mod util;\npub mod app;\n"),
        ("src/util.rs", "pub mod inner;\n"),
        ("src/util/inner.rs", "pub fn twice() {}\n"),
        (
            app,
            "use crate::util;\npub fn run() {\n    let util = 3;\n    let _ = util;\n    \
             util::inner::twice();\n}\n",
        ),
    ]);
    let e = edges(&conn);
    assert!(
        has(&e, (app, "run"), "CALLS", ("src/util/inner.rs", "twice")).is_some(),
        "{:#?}",
        e.keys()
    );
    let d = drops(&conn);
    assert!(causes_of(&d, app, "twice").is_empty(), "{d:#?}");
}

// G-UNTYPED: a scoped binding (a comprehension target) leaves a kept cause of the
// enclosing scopes as it is: a name the global tier finds several definers for stays an
// `ambiguous` drop, and one an import binds to a missing item stays `unresolved`, as
// they are without the binding. Only a name nothing in the repository declares is the
// local.
#[test]
fn python_scoped_bindings_keep_the_enclosing_kept_causes() {
    let handlers = [
        ("one.py", "def handle():\n    return 1\n"),
        ("two.py", "def handle():\n    return 2\n"),
    ];
    let body = "def run(items):\n    names = [handle for handle in items]\n    return handle()\n";
    let (_r, conn) = built(&[handlers[0], handlers[1], ("app.py", body)]);
    let d = drops(&conn);
    assert_eq!(causes_of(&d, "app.py", "handle"), ["ambiguous"], "{d:#?}");

    let app = format!("from lib import handle\n\n\n{body}");
    let (_r, conn) = built(&[
        ("lib.py", "def other():\n    return 1\n"),
        ("app.py", app.as_str()),
    ]);
    let d = drops(&conn);
    assert_eq!(causes_of(&d, "app.py", "handle"), ["unresolved"], "{d:#?}");

    let only = "def run(items):\n    names = [label for label in items]\n    return names\n";
    let (_r, conn) = built(&[("app.py", only)]);
    let d = drops(&conn);
    assert!(causes_of(&d, "app.py", "label").is_empty(), "{d:#?}");
}

// G-UNTYPED: a module- or class-level `for` target is no local of the file's functions
// or of the class's methods: a function calling the module function of the same name
// keeps its edge.
#[test]
fn python_module_and_class_level_targets_do_not_hide_module_functions() {
    for (src, caller) in [
        (
            "def handler():\n    return 1\n\n\nfor handler in []:\n    pass\n\n\n\
             def run():\n    return handler()\n",
            "run",
        ),
        (
            "def handler():\n    return 1\n\n\nclass Registry:\n    for handler in []:\n        \
             pass\n\n    def run(self):\n        return handler()\n",
            "Registry.run",
        ),
        (
            "def handler():\n    return 1\n\n\nwith opened() as handler:\n    pass\n\n\n\
             def run():\n    return handler()\n",
            "run",
        ),
    ] {
        let (_r, conn) = built(&[("app.py", src)]);
        let e = edges(&conn);
        assert!(
            has(&e, ("app.py", caller), "CALLS", ("app.py", "handler")).is_some(),
            "{src}: {:#?}",
            e.keys()
        );
    }
}

// G-UNTYPED: a Java loop variable named like a field does not type a receiver through
// its declared type: a use after the block names the field (`Box o`), so `o.ship()` is
// untyped and kept, never a wrong edge to `Order.ship`.
#[test]
fn java_scoped_binding_named_like_a_field_does_not_type_its_receiver() {
    let c = "src/com/acme/C.java";
    let r = committed(&[
        JAVA_ITEM,
        JAVA_ORDER,
        JAVA_BOX,
        (
            c,
            "package com.acme;\npublic class C {\n  Box o;\n  \
             void go(java.util.List<Order> orders) { for (Order o : orders) { } o.ship(); }\n}\n",
        ),
    ]);
    let conn = db(&index("build", r.path(), &[]));
    let e = edges(&conn);
    for target in [
        ("src/com/acme/Order.java", "Order.ship"),
        ("src/com/acme/Box.java", "Box.ship"),
    ] {
        assert!(
            has(&e, (c, "C.go"), "CALLS", target).is_none(),
            "{target:?}: {:#?}",
            e.keys()
        );
    }
    let d = drops(&conn);
    assert_eq!(causes_of(&d, c, "ship"), ["receiver_untyped"], "{d:#?}");
    untyped_impact(r.path(), "Order.ship");
}

// G-UNTYPED: a member reached through a head only the global tier names (a class of the
// same package in another source root) is no stronger evidence than the head: the edge
// keeps the global tier's confidence.
#[test]
fn java_member_through_a_global_head_keeps_the_global_tier() {
    let use_ = "src/test/java/com/acme/Use.java";
    let (_r, conn) = built(&[
        (
            "src/main/java/com/acme/Util.java",
            "package com.acme;\npublic class Util {\n  public static class Helper {\n    \
             public static void run() {}\n  }\n}\n",
        ),
        (
            use_,
            "package com.acme;\npublic class Use {\n  void go() { Util.Helper.run(); }\n}\n",
        ),
    ]);
    edge(
        &edges(&conn),
        (use_, "Use.go"),
        "CALLS",
        ("src/main/java/com/acme/Util.java", "Util.Helper.run"),
        0.5,
        "static-member",
    );
}
