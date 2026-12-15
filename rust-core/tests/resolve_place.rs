//! G-PLACE contracts: in-repo modules of monorepos are placed (Python package roots and
//! manifest roots, Rust `[lib] name`/`[lib] path` and `#[path]`, Go `replace`), and an
//! absolute module path that starts in the repository but that no file holds is stored
//! as `unplaced_module`, so impact answers a lower bound instead of an exact count.
//! Exercised through the real `xmustard-core` binary against disposable Git
//! repositories built from `tests/fixtures/resolve/more/place`.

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

fn ok_json(args: &[&str]) -> Value {
    let out: Output = Command::new(BIN).args(args).output().unwrap();
    assert!(
        out.status.success(),
        "{args:?} exit {:?}: {}",
        out.status,
        String::from_utf8_lossy(&out.stderr)
    );
    serde_json::from_slice(&out.stdout).unwrap()
}

fn index(cmd: &str, root: &Path) -> Value {
    ok_json(&["index", cmd, root.to_str().unwrap()])
}

/// `index update` with the watcher's `--paths` batch.
fn update_paths(root: &Path, paths: &[&str]) -> Value {
    let mut args = vec!["index", "update", root.to_str().unwrap(), "--paths"];
    args.extend(paths);
    ok_json(&args)
}

/// The names impact lists as dependents of `name`.
fn impact_names(root: &Path, name: &str) -> (Value, BTreeSet<String>) {
    let v = ok_json(&["symbolgraph", "impact", root.to_str().unwrap(), "ws", name]);
    let names = v["by_depth"]
        .as_array()
        .unwrap_or_else(|| panic!("{v:#}"))
        .iter()
        .flat_map(|d| d["items"].as_array().cloned().unwrap_or_default())
        .filter_map(|i| i["name"].as_str().map(str::to_string))
        .collect();
    (v, names)
}

fn db(report: &Value) -> Connection {
    let path = report["index_path"].as_str().unwrap();
    Connection::open_with_flags(path, OpenFlags::SQLITE_OPEN_READ_ONLY).unwrap()
}

fn digest(root: &Path) -> String {
    ok_json(&["index", "stats", root.to_str().unwrap(), "--digest"])["content_digest"]
        .as_str()
        .unwrap()
        .to_string()
}

/// A fresh repository holding the `place` fixture tree.
fn fixture() -> TempDir {
    fn walk(base: &Path, dir: &Path, out: &mut Vec<String>) {
        for e in fs::read_dir(dir).unwrap() {
            let p = e.unwrap().path();
            match p.is_dir() {
                true => walk(base, &p, out),
                false => out.push(p.strip_prefix(base).unwrap().to_string_lossy().into()),
            }
        }
    }
    let base = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/resolve/more/place");
    let mut rels = Vec::new();
    walk(&base, &base, &mut rels);
    let dir = TempDir::new().unwrap();
    for rel in &rels {
        write(
            dir.path(),
            rel,
            &fs::read_to_string(base.join(rel)).unwrap(),
        );
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    dir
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

fn has(e: &Edges, from: (&str, &str), kind: &str, to: (&str, &str)) -> bool {
    e.contains_key(&(
        from.0.to_string(),
        from.1.to_string(),
        kind.to_string(),
        to.0.to_string(),
        to.1.to_string(),
    ))
}

#[track_caller]
fn edge(e: &Edges, from: (&str, &str), kind: &str, to: (&str, &str)) {
    assert!(
        has(e, from, kind, to),
        "missing {from:?} {kind} {to:?}\nhave: {:#?}",
        e.keys()
    );
}

/// (path, name, cause) of every stored drop.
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

#[track_caller]
fn dropped(d: &BTreeSet<(String, String, String)>, path: &str, name: &str, cause: &str) {
    assert!(
        d.contains(&(path.into(), name.into(), cause.into())),
        "no {cause} drop of {name} in {path}: {d:#?}"
    );
}

const API: &str = "backend/app/api.py";

#[test]
fn python_packages_under_monorepo_roots_are_placed_and_misses_are_unplaced() {
    let r = fixture();
    let rep = index("build", r.path());
    let conn = db(&rep);
    let e = edges(&conn);
    // `backend/app` is imported as `app` by its own members: `backend` is a package root
    edge(
        &e,
        (API, "handle"),
        "CALLS",
        ("backend/app/services.py", "serve"),
    );
    edge(
        &e,
        (API, "handle"),
        "CALLS",
        ("backend/app/services.py", "Store.get"),
    );
    edge(
        &e,
        (API, "handle"),
        "CALLS",
        ("backend/app/models.py", "make_model"),
    );
    // a second `app` under `tools/`: each package binds its own, by the nearest root
    edge(
        &e,
        ("tools/app/cli.py", "main"),
        "CALLS",
        ("tools/app/services.py", "serve"),
    );
    assert!(!has(
        &e,
        (API, "handle"),
        "CALLS",
        ("tools/app/services.py", "serve")
    ));
    // a namespace package (no `__init__.py`) placed because a manifest declares its root
    edge(
        &e,
        ("svc/src/svcmain/run.py", "start"),
        "CALLS",
        ("svc/src/nsplug/hook.py", "fire"),
    );
    // stdlib-named imports stay external: never the repository's `json.py`/`types.py`,
    // nor a stdlib-named package under a nested root (`backend/http`)
    for (to, name) in [
        ("backend/json.py", "dumps"),
        ("backend/types.py", "SimpleNamespace"),
        ("backend/http/__init__.py", "HTTPStatus"),
    ] {
        assert!(!has(&e, (API, "handle"), "CALLS", (to, name)), "{e:#?}");
        assert!(!has(&e, (API, "handle"), "USES", (to, name)), "{e:#?}");
    }
    // nor a stdlib-named module under a manifest's `packages.find` root
    let run = ("svc/src/svcmain/run.py", "start");
    assert!(
        !e.keys()
            .any(|k| (k.0.as_str(), k.1.as_str()) == run && k.3 == "svc/src/types.py"),
        "{e:#?}"
    );
    // a script at the repository root imports from the root first (its own directory)
    let root_main = ("main.py", "run");
    edge(&e, root_main, "CALLS", ("helpers.py", "assist"));
    assert!(!has(
        &e,
        root_main,
        "CALLS",
        ("backend/helpers/__init__.py", "assist")
    ));
    // a namespace package at the repository root is placed without a manifest, as
    // before G-PLACE: the root is on the interpreter's path
    edge(&e, root_main, "CALLS", ("nsroot/tool.py", "fire_ns"));
    // a package under the root and under another root equally far: the root wins
    edge(
        &e,
        ("scripts/report.py", "report"),
        "CALLS",
        ("shared/util.py", "share"),
    );
    // a script's own directory comes before every package root, the nearest included:
    // `runner/run.py` imports `runner/lone.py`, not the `lone` package of the root
    // `runner/src` its manifest declares, though that root lies below the script's
    // directory (the interpreter puts the script's directory first on its path)
    let runner = ("runner/run.py", "run_lone");
    edge(&e, runner, "CALLS", ("runner/lone.py", "launch"));
    assert!(!has(
        &e,
        runner,
        "CALLS",
        ("runner/src/lone/__init__.py", "launch")
    ));
    // the repository root holds its modules as it did before G-PLACE: a script in a
    // subdirectory and a member of a root package import the root's `helpers.py`, never
    // `backend/helpers`, a top-level package of a root they share nothing with
    for from in [
        ("scripts/tool.py", "use_helper"),
        ("shared/util.py", "share_assist"),
    ] {
        edge(&e, from, "CALLS", ("helpers.py", "assist"));
        assert!(!has(
            &e,
            from,
            "CALLS",
            ("backend/helpers/__init__.py", "assist")
        ));
    }
    // a root namespace directory (`tests/`, no `__init__.py`) beside a package of the
    // same name under another root (`backend/tests`): the root's test imports its own
    let test = ("tests/test_place.py", "test_value");
    edge(
        &e,
        test,
        "CALLS",
        ("tests/conftest_util.py", "fixture_value"),
    );
    assert!(!has(
        &e,
        test,
        "CALLS",
        ("backend/tests/conftest_util.py", "fixture_value")
    ));
    // a test tree mirroring the src-layout package `src/myproj` as a bare
    // `tests/myproj/` (no `__init__.py`, as pytest's importlib mode allows): the regular
    // package beats the namespace portion on the script's own directory, as on the
    // interpreter's path, for a test beside the mirror and one nested below it, and a
    // submodule of the package is never the mirror's module of the same name
    let smoke = ("tests/test_smoke.py", "test_smoke");
    edge(&e, smoke, "CALLS", ("src/myproj/__init__.py", "create_app"));
    edge(&e, smoke, "CALLS", ("src/myproj/helpers.py", "real_help"));
    assert!(
        !has(&e, smoke, "CALLS", ("tests/myproj/helpers.py", "real_help")),
        "{e:#?}"
    );
    edge(
        &e,
        ("tests/unit/test_nested.py", "test_nested"),
        "CALLS",
        ("src/myproj/__init__.py", "create_app"),
    );
    // an attribute chain through an in-repo module is typed through its head
    // (`app.models.Outer.Inner.run()` after `import app.models`)
    edge(
        &e,
        ("backend/app/chain.py", "chain"),
        "CALLS",
        ("backend/app/models.py", "Outer.Inner.run"),
    );
    // a package found only by its `__init__.py` outside the importer's root (a fixture
    // copy of a dependency) places nothing for it, even for an importer under a directory
    // the two share (`tests/test_http.py` beside `tests/fixtures/proj`): `requests`
    // stays external there, as before G-PLACE, and nothing is stored. `app`, held by two
    // package roots (`backend`, `tools`) that neither reaches `scripts/`, binds neither
    for (from, to) in [
        (
            ("scripts/fetch.py", "fetch"),
            ("tests/fixtures/proj/requests/__init__.py", "get"),
        ),
        (
            ("tests/test_http.py", "test_http"),
            ("tests/fixtures/proj/requests/__init__.py", "get"),
        ),
        (
            ("scripts/sync.py", "sync"),
            ("backend/app/services.py", "serve"),
        ),
        (
            ("scripts/sync.py", "sync"),
            ("tools/app/services.py", "serve"),
        ),
    ] {
        assert!(!has(&e, from, "CALLS", to), "{e:#?}");
    }

    // a root declared by a fixture project's own manifest (`tests/fixtures/pkgproj`)
    // places imports only for the project's files: `yaml` elsewhere stays external
    let fixture_yaml = ("tests/fixtures/pkgproj/src/yaml/__init__.py", "load");
    edge(
        &e,
        ("tests/fixtures/pkgproj/run.py", "run_fixture"),
        "CALLS",
        fixture_yaml,
    );
    assert!(
        !has(&e, ("scripts/conf.py", "conf"), "CALLS", fixture_yaml),
        "{e:#?}"
    );
    // so does an example project's (`examples/demo`), though no test path holds it
    assert!(
        !has(
            &e,
            ("scripts/conf.py", "conf"),
            "CALLS",
            ("examples/demo/src/demokit/__init__.py", "build")
        ),
        "{e:#?}"
    );
    // a workspace package whose name only starts like a test (`packages/test_utils`)
    // is no sample project: its declared root places imports repository-wide
    edge(
        &e,
        ("scripts/check.py", "check"),
        "CALLS",
        ("packages/test_utils/src/testkit/__init__.py", "assert_ok"),
    );

    let d = drops(&conn);
    assert!(!d.iter().any(|(p, _, _)| p == "scripts/conf.py"), "{d:#?}");
    for p in ["tests/test_smoke.py", "tests/unit/test_nested.py"] {
        assert!(!d.iter().any(|(q, _, _)| q == p), "{p}: {d:#?}");
    }
    // the one top-level package of the repository's own code that holds `corekit`
    // (`infra/corekit`) lies under a root that does not reach `ops/`: in-repo, so the
    // binding is unplaced, never external
    dropped(&d, "ops/deploy.py", "boot_corekit", "unplaced_module");
    assert!(
        !e.keys().any(|k| k.0 == "ops/deploy.py" && k.2 == "CALLS"),
        "{e:#?}"
    );
    // `app.missing`: in-repo (`app` is a package) but no file holds it
    dropped(&d, API, "ghost", "unplaced_module");
    dropped(&d, API, "vanished", "unplaced_module");
    // a PEP 420 directory under a root that no manifest declares
    dropped(&d, API, "hello", "unplaced_module");
    dropped(&d, API, "greet", "unplaced_module");
    // the same top-level package under two manifest-declared roots, equally near the
    // importer (`libs/alpha/src/kit`, `libs/beta/src/kit`)
    dropped(&d, "libs/sync.py", "tool", "ambiguous");
    assert!(
        !e.keys().any(|k| k.0 == "libs/sync.py" && k.2 == "CALLS"),
        "{e:#?}"
    );
    assert!(
        !d.iter()
            .any(|(p, _, _)| p == "scripts/fetch.py" || p == "tests/test_http.py"),
        "{d:#?}"
    );
    // the second `app` under `tools/`: for an importer neither `app` root reaches,
    // equally far from both (`scripts/sync.py`), the binding is ambiguous, never external
    dropped(&d, "scripts/sync.py", "serve", "ambiguous");
    // so is a name a wildcard import of that `app` may bind (`from app import *`): one
    // two in-repo files declare (`serve`), and one no indexed file declares
    // (`relay_all`), which without the wildcard would be external
    dropped(&d, "scripts/star.py", "serve", "ambiguous");
    dropped(&d, "scripts/star.py", "relay_all", "ambiguous");
    assert!(
        !e.keys().any(|k| k.0 == "scripts/star.py" && k.2 == "CALLS"),
        "{e:#?}"
    );
    // a wildcard import of an unplaced module: a name nothing else binds is unplaced
    dropped(&d, "backend/app/wild.py", "phantom", "unplaced_module");
    // stdlib names are external, which is never stored
    assert!(
        !d.iter()
            .any(|(p, n, _)| p == API
                && (n == "dumps" || n == "SimpleNamespace" || n == "HTTPStatus")),
        "{d:#?}"
    );
    assert!(
        !d.iter()
            .any(|(p, n, _)| p == run.0 && n == "MappingProxyType"),
        "{d:#?}"
    );

    let unplaced = &rep["counters"]["resolve"]["unplaced"]["python"];
    let first: Vec<&str> = unplaced["first"]
        .as_array()
        .unwrap_or_else(|| panic!("{:#}", rep["counters"]["resolve"]))
        .iter()
        .map(|v| v.as_str().unwrap())
        .collect();
    assert!(
        first.contains(&"app.missing") && first.contains(&"plugins") && first.contains(&"corekit"),
        "{unplaced:#}"
    );
    // only paths meant as modules are counted: the prefixes of an attribute chain
    // tried on the way are not (`app.models.Outer` of `app.models.Outer.Inner.run()`)
    assert!(
        !first.iter().any(|m| m.starts_with("app.models.")),
        "{unplaced:#}"
    );
    assert_eq!(unplaced["modules"].as_u64().unwrap() as usize, first.len());
    assert!(
        rep["counters"]["resolve"]["drops"]["unplaced_module"]
            .as_u64()
            .unwrap()
            >= 4
    );
}

#[test]
fn rust_lib_name_lib_path_and_path_attributes_place_modules() {
    let r = fixture();
    let rep = index("build", r.path());
    let conn = db(&rep);
    let e = edges(&conn);
    let main = "crates/app/src/main.rs";
    // `[lib] name = "core_lib"`, `[lib] path = "lib/entry.rs"`
    edge(
        &e,
        (main, "main"),
        "CALLS",
        ("crates/core/lib/shapes.rs", "area"),
    );
    edge(
        &e,
        (main, "main"),
        "CALLS",
        ("crates/core/lib/entry.rs", "core_fn"),
    );
    // `#[path = "generated/gen_impl.rs"] pub mod gen;`, through the crate and from inside
    edge(
        &e,
        (main, "main"),
        "CALLS",
        ("crates/core/lib/generated/gen_impl.rs", "made"),
    );
    edge(
        &e,
        ("crates/core/lib/entry.rs", "core_fn"),
        "CALLS",
        ("crates/core/lib/generated/gen_impl.rs", "made"),
    );
    edge(
        &e,
        ("crates/core/lib/entry.rs", "<file>"),
        "IMPORTS",
        ("crates/core/lib/generated/gen_impl.rs", "<file>"),
    );
    edge(
        &e,
        ("crates/core/lib/entry.rs", "<file>"),
        "IMPORTS",
        ("crates/core/lib/shapes.rs", "<file>"),
    );
    // a workspace crate whose crate root no file holds
    let d = drops(&conn);
    dropped(&d, main, "thing", "unplaced_module");
    let first = rep["counters"]["resolve"]["unplaced"]["rust"]["first"].to_string();
    assert!(first.contains("\"ghost\""), "{first}");

    // `[lib] path = "src/lib.rs"` beside a `src/main.rs` binary: the binary keeps its
    // own crate root, so its `mod util;` and the calls through it resolve
    let bin = "crates/tool/src/main.rs";
    edge(
        &e,
        (bin, "<file>"),
        "IMPORTS",
        ("crates/tool/src/util.rs", "<file>"),
    );
    edge(
        &e,
        (bin, "main"),
        "CALLS",
        ("crates/tool/src/util.rs", "tool_helper"),
    );
    assert!(!d.iter().any(|(p, _, _)| p == bin), "{d:#?}");
    let (v, callers) = impact_names(r.path(), "tool_helper");
    assert!(callers.contains("main"), "the binary's caller: {v:#}");

    // a default-layout package with `src/lib.rs` and `src/main.rs`: `self::` and
    // `crate::` in the binary's root name the binary's own crate, never the library's
    // root, though both define `run_here`
    let both_bin = ("crates/both/src/main.rs", "main");
    edge(
        &e,
        both_bin,
        "CALLS",
        ("crates/both/src/main.rs", "run_here"),
    );
    assert!(
        !has(
            &e,
            both_bin,
            "CALLS",
            ("crates/both/src/lib.rs", "run_here")
        ),
        "{e:#?}"
    );

    // `super::` names the parent module: `geo/flat.rs` reaches `geo/mod.rs`, by a path
    // and by a `use`
    let flat = "crates/tool/src/geo/flat.rs";
    let origin = ("crates/tool/src/geo/mod.rs", "origin");
    edge(&e, (flat, "flat_origin"), "CALLS", origin);
    edge(&e, (flat, "<file>"), "IMPORTS", origin);
    assert!(!d.iter().any(|(p, _, _)| p == flat), "{d:#?}");

    // inside an inline `mod tests`, `super` is the file's own module: `use super::*`
    // imports nothing from `geo/mod.rs`, `super::helper()` and `helper()` stay in the
    // file, and `super::super::origin()` reaches the parent `geo`
    let inner = "crates/tool/src/geo/inner.rs";
    let geo = "crates/tool/src/geo/mod.rs";
    assert!(
        !has(&e, (inner, "<file>"), "IMPORTS", (geo, "<file>")),
        "{e:#?}"
    );
    assert!(
        !e.keys()
            .any(|k| k.0 == inner && k.3 == geo && k.4 == "helper"),
        "{e:#?}"
    );
    edge(&e, (inner, "tests.t"), "CALLS", (inner, "helper"));
    edge(&e, (inner, "tests.t"), "CALLS", (geo, "origin"));
    // a `self::` path outside any impl is a module path, not a receiver
    edge(&e, (inner, "inner_entry"), "CALLS", (inner, "helper"));
    assert!(!d.iter().any(|(p, _, _)| p == inner), "{d:#?}");

    // inside inline modules a path names the module it reaches, an inline one too, and a
    // module path is never the receiver: `super::len(..)` in an impl inside `mod imp`
    // is the file's `len`, not the method itself; in `mod builder { mod tests { .. } }`
    // `super::new()` and `use super::new` are `builder::new`, `self::setup()` the tests'
    // own `setup`, and `super::super::setup()` the file's
    let nested = "crates/tool/src/geo/nested.rs";
    edge(&e, (nested, "imp.Foo.len"), "CALLS", (nested, "len"));
    assert!(
        !has(
            &e,
            (nested, "imp.Foo.len"),
            "CALLS",
            (nested, "imp.Foo.len")
        ),
        "{e:#?}"
    );
    let t = (nested, "builder.tests.t");
    edge(&e, t, "CALLS", (nested, "builder.new"));
    edge(&e, t, "CALLS", (nested, "builder.tests.setup"));
    for wrong in ["new", "setup"] {
        assert!(!has(&e, t, "CALLS", (nested, wrong)), "{wrong}: {e:#?}");
    }
    edge(&e, (nested, "<file>"), "IMPORTS", (nested, "builder.new"));
    assert!(
        !has(&e, (nested, "<file>"), "IMPORTS", (nested, "new")),
        "{e:#?}"
    );
    edge(
        &e,
        (nested, "builder.tests.file_setup"),
        "CALLS",
        (nested, "setup"),
    );
    assert!(!d.iter().any(|(p, _, _)| p == nested), "{d:#?}");

    // a file reached through `#[path]` takes the module path of its mount (`gen`, not
    // its layout's `generated::gen_impl`): its `super::shapes` is the crate root's
    let gen_impl = "crates/core/lib/generated/gen_impl.rs";
    edge(
        &e,
        (gen_impl, "made_area"),
        "CALLS",
        ("crates/core/lib/shapes.rs", "area"),
    );
    assert!(!d.iter().any(|(p, _, _)| p == gen_impl), "{d:#?}");
}

#[test]
fn go_replace_directives_and_missing_packages() {
    let r = fixture();
    let rep = index("build", r.path());
    let conn = db(&rep);
    let e = edges(&conn);
    let main = "go/app/main.go";
    // two modules declare `example.com/shared`; the importer's go.mod replaces it
    edge(
        &e,
        (main, "main"),
        "CALLS",
        ("go/shared-v2/shared.go", "Hello"),
    );
    assert!(!has(
        &e,
        (main, "main"),
        "CALLS",
        ("go/shared/shared.go", "Hello")
    ));
    // a package path inside the module that no directory holds
    let d = drops(&conn);
    dropped(&d, main, "Gone", "unplaced_module");
    // through a dot import of such a path only exported names are unplaced: predeclared
    // (`len`) and lowercase names stay external, which is never stored
    let dot = "go/app/dot.go";
    dropped(&d, dot, "Faded", "unplaced_module");
    assert!(!d.iter().any(|(p, n, _)| p == dot && n == "len"), "{d:#?}");
    edge(&e, (dot, "dotted"), "CALLS", (dot, "helper"));
    let first = rep["counters"]["resolve"]["unplaced"]["go"]["first"].to_string();
    assert!(first.contains("example.com/app/missing"), "{first}");
}

#[test]
fn java_package_directories_make_a_miss_unplaced() {
    let r = fixture();
    let rep = index("build", r.path());
    let d = drops(&db(&rep));
    let main = "java/src/main/java/com/acme/app/Main.java";
    // `com.acme.gone`: `com/acme` is a package directory of the repository
    dropped(&d, main, "Thing", "unplaced_module");
    dropped(&d, main, "make", "unplaced_module");
    // `org.other`: nothing of the repository, so external (not stored); and a JDK
    // package stays external even where the repository holds a package beside it
    // (`javax/annotation/Local.java`, imported `javax.annotation.processing`)
    assert!(
        !d.iter()
            .any(|(p, n, _)| p == main
                && ["Lib", "call", "Processor", "check"].contains(&n.as_str())),
        "{d:#?}"
    );
}

/// Every unplaced binding of the fixture makes impact on the name it hides a lower
/// bound with the `unplaced_module` cause (G-PLACE's evaluation target).
#[test]
fn impact_through_an_unplaced_module_is_a_lower_bound() {
    let r = fixture();
    index("build", r.path());
    let cases = [
        ("ghost", "backend/app/api.py"),
        ("vanished", "backend/app/api.py"),
        ("greet", "backend/app/api.py"),
        ("thing", "crates/app/src/main.rs"),
        ("Gone", "go/app/main.go"),
        ("make", "java/src/main/java/com/acme/app/Main.java"),
        ("phantom", "backend/app/wild.py"),
        ("boot_corekit", "ops/deploy.py"),
    ];
    let mut lower = 0;
    for (name, importer) in cases {
        let v = ok_json(&[
            "symbolgraph",
            "impact",
            r.path().to_str().unwrap(),
            "ws",
            name,
        ]);
        let ep = &v["epistemic"];
        assert_eq!(ep["completeness"], "lower_bound", "{name}: {v:#}");
        assert!(
            ep["causes"]["unplaced_module"].as_u64().unwrap_or(0) >= 1,
            "{name}: {v:#}"
        );
        assert!(
            ep["boundaries"]
                .as_array()
                .unwrap()
                .iter()
                .any(|b| b["path"] == importer && b["cause"] == "unplaced_module"),
            "{name}: {v:#}"
        );
        lower += 1;
    }
    assert_eq!(
        lower,
        cases.len(),
        "every unplaced fixture case is a lower bound"
    );
}

/// An update that moves a top-level package, adds an unplaced module, adds a stub or a
/// Java package directory, retargets a `#[path]` declaration or edits a manifest matches
/// a full build of the same tree. Each step is one that only its own mechanism catches:
/// the placement diff, the `.pyi` and Java directory diffs, the `#[path]` dependents and
/// the manifest digest.
#[test]
fn update_after_placement_changes_matches_a_full_build() {
    let r = fixture();
    index("build", r.path());
    let check = |what: &str, batch: Option<&[&str]>, mode: &str| {
        git(r.path(), &["add", "-A"]);
        let rep = match batch {
            Some(paths) => update_paths(r.path(), paths),
            None => index("update", r.path()),
        };
        assert_eq!(rep["mode"], mode, "{what}: {rep:#}");
        if mode == "full" {
            assert_eq!(rep["reason"], "manifests_changed", "{what}: {rep:#}");
        }
        let conn = db(&rep);
        let (inc_edges, inc_drops) = (edges(&conn), drops(&conn));
        drop(conn);
        let after = digest(r.path());
        let full = db(&index("build", r.path()));
        assert_eq!(
            inc_edges,
            edges(&full),
            "{what}: edges drifted from a full build"
        );
        assert_eq!(
            inc_drops,
            drops(&full),
            "{what}: drops drifted from a full build"
        );
        assert_eq!(after, digest(r.path()), "{what}: digest drifted");
        (inc_edges, inc_drops)
    };
    let inc = "incremental";

    // the unplaced module appears: its names bind
    write(
        r.path(),
        "backend/app/missing.py",
        "def ghost():\n    return 8\n\n\ndef vanished():\n    return 9\n",
    );
    let (e, _) = check("add app/missing.py", None, inc);
    edge(
        &e,
        (API, "handle"),
        "CALLS",
        ("backend/app/missing.py", "vanished"),
    );

    // the namespace directory becomes a top-level package
    write(r.path(), "backend/plugins/__init__.py", "");
    let (e, _) = check("add plugins/__init__.py", None, inc);
    edge(
        &e,
        (API, "handle"),
        "CALLS",
        ("backend/plugins/hello.py", "greet"),
    );

    // the beta root stops holding `kit`: the script binds the one root left
    fs::remove_file(r.path().join("libs/beta/src/kit/__init__.py")).unwrap();
    write(
        r.path(),
        "libs/beta/src/kitb/__init__.py",
        "def tool():\n    return 'b'\n",
    );
    let (e, _) = check("move libs/beta/src/kit to kitb", None, inc);
    edge(
        &e,
        ("libs/sync.py", "lib_sync"),
        "CALLS",
        ("libs/alpha/src/kit/__init__.py", "tool"),
    );

    // a module file appears at the repository root under the name of the far fixture
    // package: the root holds it, so the unrelated script binds it now
    write(
        r.path(),
        "requests.py",
        "def get(url):\n    return 'root'\n",
    );
    let (e, _) = check("add requests.py at the root", None, inc);
    for from in [
        ("scripts/fetch.py", "fetch"),
        ("tests/test_http.py", "test_http"),
    ] {
        edge(&e, from, "CALLS", ("requests.py", "get"));
    }

    // a stub alone makes `typed` a directory of Python code under a root: the import
    // through it is in-repo now, unplaced (the stub declares no name the importer uses,
    // so only the placement diff re-resolves it)
    write(
        r.path(),
        "backend/typed/stub.pyi",
        "def other() -> int: ...\n",
    );
    let (_, d) = check("add typed/stub.pyi", None, inc);
    dropped(&d, "backend/app/extra.py", "contract", "unplaced_module");

    // the first file of a Java package directory `org/other`: `org.other` is a package
    // of the repository now, which holds no `Lib`
    write(
        r.path(),
        "java/src/main/java/org/other/Peer.java",
        "package org.other;\n\npublic class Peer {}\n",
    );
    let (_, d) = check("add org/other/Peer.java", None, inc);
    dropped(
        &d,
        "java/src/main/java/com/acme/app/Main.java",
        "Lib",
        "unresolved",
    );

    // a `#[path]` declaration retargeted to a file already indexed: the module keeps
    // its name and the target its symbols, so only the declaration's dependents move:
    // the importers, and the two files, which take and lose the mount's module path
    write(
        r.path(),
        "crates/core/lib/generated/gen_alt.rs",
        "pub fn made() -> u8 {\n    3\n}\n\npub fn alt_area() -> u8 {\n    super::shapes::area()\n}\n",
    );
    let (e, _) = check("add generated/gen_alt.rs", None, inc);
    let (gen_impl, gen_alt) = (
        "crates/core/lib/generated/gen_impl.rs",
        "crates/core/lib/generated/gen_alt.rs",
    );
    let shapes = ("crates/core/lib/shapes.rs", "area");
    assert!(!has(&e, (gen_alt, "alt_area"), "CALLS", shapes));
    write(
        r.path(),
        "crates/core/lib/entry.rs",
        "pub mod shapes;\n#[path = \"generated/gen_alt.rs\"]\npub mod gen;\n\npub fn core_fn() -> u8 {\n    gen::made()\n}\n",
    );
    let (e, d) = check("retarget #[path]", Some(&["crates/core/lib/entry.rs"]), inc);
    edge(
        &e,
        ("crates/app/src/main.rs", "main"),
        "CALLS",
        (gen_alt, "made"),
    );
    edge(&e, (gen_alt, "alt_area"), "CALLS", shapes);
    assert!(!has(&e, (gen_impl, "made_area"), "CALLS", shapes));
    dropped(&d, gen_impl, "area", "unresolved");

    // a `#[path]` declaration whose file does not exist yet, then the file: the
    // declaration is unchanged when the file appears, so only the importers through the
    // module's name catch it (`use core_lib::gen2;` names no symbol of the file)
    let main_rs = "crates/app/src/main.rs";
    let main_src = fs::read_to_string(r.path().join(main_rs)).unwrap();
    write(
        r.path(),
        main_rs,
        &format!("use core_lib::gen2;\n{main_src}"),
    );
    write(
        r.path(),
        "crates/core/lib/entry.rs",
        "pub mod shapes;\n#[path = \"generated/gen_alt.rs\"]\npub mod gen;\n#[path = \"generated/gen_late.rs\"]\npub mod gen2;\n\npub fn core_fn() -> u8 {\n    gen::made()\n}\n",
    );
    check("declare #[path] to a missing file", None, inc);
    let gen_late = "crates/core/lib/generated/gen_late.rs";
    write(r.path(), gen_late, "pub fn late_made() -> u8 {\n    5\n}\n");
    let (e, _) = check("add the missing #[path] target", None, inc);
    edge(&e, (main_rs, "<file>"), "IMPORTS", (gen_late, "<file>"));

    // the missing Go package directory gets a file that exports nothing: the import is
    // placed now, so `Gone` is unresolved there, no longer unplaced
    write(r.path(), "go/app/missing/doc.go", "package missing\n");
    let (_, d) = check("add go/app/missing/doc.go", None, inc);
    dropped(&d, "go/app/main.go", "Gone", "unresolved");
    assert!(
        !d.contains(&(
            "go/app/main.go".into(),
            "Gone".into(),
            "unplaced_module".into()
        )),
        "{d:#?}"
    );

    // a module of its own whose one Go file is a test file (no IMPORTS edge leads into
    // it): when that file goes, the go.mod above it is no longer read, so the manifest
    // digest moves and the update rebuilds, which re-resolves the importer
    write(
        r.path(),
        "go/solo/go.mod",
        "module example.com/solo\n\ngo 1.22\n",
    );
    write(r.path(), "go/solo/sub/sub_test.go", "package sub\n");
    let main_go = "go/app/main.go";
    write(
        r.path(),
        main_go,
        "package main\n\nimport (\n\t\"example.com/app/missing\"\n\t\"example.com/shared\"\n\t\"example.com/solo/sub\"\n)\n\nfunc main() {\n\tshared.Hello()\n\tmissing.Gone()\n\tsub.Lost()\n}\n",
    );
    let (_, d) = check("add the go/solo module", None, "full");
    assert!(
        d.iter().any(|(p, n, _)| p == main_go && n == "Lost"),
        "{d:#?}"
    );
    fs::remove_file(r.path().join("go/solo/sub/sub_test.go")).unwrap();
    let (_, d) = check("delete the last Go file of go/solo", None, "full");
    assert!(
        !d.iter().any(|(p, n, _)| p == main_go && n == "Lost"),
        "{d:#?}"
    );

    // `backend` becomes a package: `app` is no top-level package any more, which no
    // import of `app` names by its stem
    write(r.path(), "backend/__init__.py", "");
    let (e, _) = check("add backend/__init__.py", None, inc);
    assert!(!has(
        &e,
        (API, "handle"),
        "CALLS",
        ("backend/app/services.py", "serve")
    ));

    // manifests: no indexed file changes, the digest rebuilds
    write(
        r.path(),
        "svc/pyproject.toml",
        "[project]\nname = \"svc\"\n",
    );
    let (e, d) = check("pyproject.toml drops its root", None, "full");
    assert!(!has(
        &e,
        ("svc/src/svcmain/run.py", "start"),
        "CALLS",
        ("svc/src/nsplug/hook.py", "fire")
    ));
    dropped(&d, "svc/src/svcmain/run.py", "fire", "unplaced_module");

    write(
        r.path(),
        "crates/core/Cargo.toml",
        "[package]\nname = \"my-core\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[lib]\nname = \"core_two\"\npath = \"lib/entry.rs\"\n",
    );
    let (e, _) = check(
        "Cargo.toml renames the lib (watcher batch)",
        Some(&["crates/core/Cargo.toml"]),
        "full",
    );
    assert!(!has(
        &e,
        ("crates/app/src/main.rs", "main"),
        "CALLS",
        ("crates/core/lib/shapes.rs", "area")
    ));

    write(
        r.path(),
        "go/app/go.mod",
        "module example.com/app\n\ngo 1.22\n",
    );
    let (e, _) = check(
        "go.mod drops its replace (watcher batch)",
        Some(&["go/app/go.mod"]),
        "full",
    );
    edge(
        &e,
        ("go/app/main.go", "main"),
        "CALLS",
        ("go/shared/shared.go", "Hello"),
    );

    // a manifest edit that no scheme reads (a version bump, a dependency, a `require`
    // line, a tool section) keeps the digest: no rebuild, and no indexed file changed
    write(
        r.path(),
        "crates/core/Cargo.toml",
        "[package]\nname = \"my-core\"\nversion = \"0.2.0\"\nedition = \"2021\"\n\n[lib]\nname = \"core_two\"\npath = \"lib/entry.rs\"\n\n[dependencies]\nserde = \"1\"\n",
    );
    write(
        r.path(),
        "go/app/go.mod",
        "module example.com/app\n\ngo 1.22\n\nrequire example.com/dep v1.2.3\n",
    );
    write(
        r.path(),
        "svc/pyproject.toml",
        "[project]\nname = \"svc\"\n\n[tool.ruff]\nline-length = 100\n",
    );
    check(
        "manifest edits outside placement (watcher batch)",
        Some(&[
            "crates/core/Cargo.toml",
            "go/app/go.mod",
            "svc/pyproject.toml",
        ]),
        "noop",
    );

    // a batch with no manifest and no added file stays in place
    write(
        r.path(),
        "backend/app/models.py",
        "def make_model():\n    return 4\n",
    );
    check(
        "edit models.py (watcher batch)",
        Some(&["backend/app/models.py"]),
        inc,
    );
}
