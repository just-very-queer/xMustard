//! WS-17 contracts of the scope/import resolver (PAR-IMP-01, PAR-IMP-05), exercised
//! through the real `xmustard-core index build|update|impact` binary against disposable
//! Git repositories.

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

fn repo(files: &[(&str, &str)]) -> TempDir {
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

/// One resolved edge: (src path, src qualified name or `<file>`, kind, access, dst path,
/// dst qualified name or `<file>`).
type EdgeKey = (String, String, String, String, String, String);
/// (confidence, provenance, reason, weight)
type EdgeVal = (f64, String, String, i64);

fn symbol_edges(conn: &Connection) -> BTreeMap<EdgeKey, EdgeVal> {
    let mut st = conn
        .prepare(
            "SELECT a.path, coalesce(s.qualified_name, '<file>'), e.kind, coalesce(e.access, ''),
                    b.path, coalesce(d.qualified_name, '<file>'),
                    e.confidence, e.provenance, e.reason, e.weight
             FROM edges e JOIN files a ON a.id = e.src_file JOIN files b ON b.id = e.dst_file
             LEFT JOIN symbols s ON s.id = e.src_symbol LEFT JOIN symbols d ON d.id = e.dst_symbol
             WHERE e.layer = 'symbol'",
        )
        .unwrap();
    st.query_map([], |r| {
        Ok((
            (
                r.get(0)?,
                r.get(1)?,
                r.get(2)?,
                r.get(3)?,
                r.get(4)?,
                r.get(5)?,
            ),
            (r.get(6)?, r.get(7)?, r.get(8)?, r.get(9)?),
        ))
    })
    .unwrap()
    .map(Result::unwrap)
    .collect()
}

fn edge<'m>(
    m: &'m BTreeMap<EdgeKey, EdgeVal>,
    from: (&str, &str),
    kind: &str,
    access: &str,
    to: (&str, &str),
) -> &'m EdgeVal {
    let key = (
        from.0.to_string(),
        from.1.to_string(),
        kind.to_string(),
        access.to_string(),
        to.0.to_string(),
        to.1.to_string(),
    );
    m.get(&key)
        .unwrap_or_else(|| panic!("missing edge {key:?}\nhave: {:#?}", m.keys()))
}

/// (path, path) file pairs holding an edge of the given layer.
fn layer_edges(conn: &Connection, layer: &str) -> BTreeSet<(String, String)> {
    let mut st = conn
        .prepare(
            "SELECT a.path, b.path FROM edges e JOIN files a ON a.id = e.src_file
             JOIN files b ON b.id = e.dst_file WHERE e.layer = ?1",
        )
        .unwrap();
    st.query_map([layer], |r| Ok((r.get(0)?, r.get(1)?)))
        .unwrap()
        .map(Result::unwrap)
        .collect()
}

/// (path, name, cause) → count
fn drops(conn: &Connection) -> BTreeMap<(String, String, String), i64> {
    let mut st = conn
        .prepare(
            "SELECT f.path, n.name, r.cause, r.count FROM resolve_drops r
             JOIN files f ON f.id = r.file_id JOIN names n ON n.id = r.name_id",
        )
        .unwrap();
    st.query_map([], |r| Ok(((r.get(0)?, r.get(1)?, r.get(2)?), r.get(3)?)))
        .unwrap()
        .map(Result::unwrap)
        .collect()
}

const TS_BASE: &str = "export class Base {\n  greet(): string { return 'hi'; }\n}\n\
    export function helperFn(): number { return 1; }\n";
const TS_UTIL: &str = "export function formatValue(x: number): string { return String(x); }\n\
    export const LIMIT = 10;\n";
const TS_BARREL: &str =
    "export { formatValue as fmtValue } from './util';\nexport * from './base';\n";
const TS_WIDGET: &str = r#"import { Base } from './base';
import { fmtValue, helperFn } from './index';
import * as util from './util';
import React from 'react';

export class Widget extends Base {
  count: number = 0;
  render(): string {
    this.count = this.count + 1;
    const g = this.greet();
    return fmtValue(helperFn()) + util.formatValue(util.LIMIT) + g + this.local();
  }
  local(): string { return "x"; }
}

function sameFileHelper(): number { return 2; }

export function makeWidget(): Widget {
  const w = new Widget();
  w.render();
  const other = getAny();
  other.render();
  React.createElement();
  // sameFileHelper and formatValue are only named in this comment
  const s = "sameFileHelper formatValue";
  return w;
}

export function useHelper(): number { return sameFileHelper(); }
"#;
const TS_GLOBALS: &str = "function globalOnlyThing(): number { return 3; }\n";
const TS_USES_GLOBAL: &str = "export function useGlobal(): number { return globalOnlyThing(); }\n";
const GO_MOD: &str = "module example.com/app\n\ngo 1.22\n";
const GO_STORE: &str = r#"package store

// Store keeps items. NewStore and bump are named in this doc comment only.
type Store struct {
	items map[string]int
}

func NewStore() *Store { return &Store{} }

func (s *Store) Put(k string, v int) {
	s.items[k] = v
	s.bump()
}

type Getter interface {
	Get(k string) int
}
"#;
const GO_EXTRA: &str = r#"package store

func (s *Store) bump() {}

func (s *Store) Clear() { s.items = nil }

func (s *Store) Get(k string) int { return s.items[k] + helper() }

func helper() int { return 1 }
"#;
const GO_MAIN: &str = r#"package main

import (
	"fmt"

	"example.com/app/pkg/store"
)

func run(g store.Getter) int {
	s := store.NewStore()
	s.Put("a", 1)
	fmt.Println("store.NewStore and helper are only named in a string")
	return g.Get("a")
}
"#;

fn fixture() -> TempDir {
    repo(&[
        ("web/base.ts", TS_BASE),
        ("web/util.ts", TS_UTIL),
        ("web/index.ts", TS_BARREL),
        ("web/widget.ts", TS_WIDGET),
        ("web/globals.ts", TS_GLOBALS),
        ("web/uses_global.ts", TS_USES_GLOBAL),
        ("go.mod", GO_MOD),
        ("pkg/store/store.go", GO_STORE),
        ("pkg/store/extra.go", GO_EXTRA),
        ("cmd/main.go", GO_MAIN),
    ])
}

#[test]
fn resolution_tiers_imports_reexports_namespaces_packages_and_receivers() {
    let r = fixture();
    let conn = db(&index("build", r.path(), &[]));
    let e = symbol_edges(&conn);
    let w = "web/widget.ts";

    // same file: 0.95, scope-proven
    let same = edge(&e, (w, "useHelper"), "CALLS", "", (w, "sameFileHelper"));
    assert_eq!(
        (same.0, same.1.as_str(), same.2.as_str()),
        (0.95, "scope", "same-file")
    );
    // named import: 0.9
    let base = edge(&e, (w, "Widget"), "EXTENDS", "", ("web/base.ts", "Base"));
    assert_eq!(
        (base.0, base.1.as_str(), base.2.as_str()),
        (0.9, "scope", "import")
    );
    // aliased re-export through the barrel, and `export *`
    let fmt = edge(
        &e,
        (w, "Widget.render"),
        "CALLS",
        "",
        ("web/util.ts", "formatValue"),
    );
    assert_eq!((fmt.0, fmt.2.as_str(), fmt.3), (0.9, "re-export", 2));
    edge(
        &e,
        (w, "Widget.render"),
        "CALLS",
        "",
        ("web/base.ts", "helperFn"),
    );
    edge(
        &e,
        (w, "<file>"),
        "IMPORTS",
        "",
        ("web/base.ts", "helperFn"),
    );
    // namespace import member
    let lim = edge(
        &e,
        (w, "Widget.render"),
        "USES",
        "",
        ("web/util.ts", "LIMIT"),
    );
    assert_eq!(lim.2, "namespace-import");
    // this-typed members, inherited first-wins, read and write access
    edge(
        &e,
        (w, "Widget.render"),
        "CALLS",
        "",
        ("web/base.ts", "Base.greet"),
    );
    edge(&e, (w, "Widget.render"), "CALLS", "", (w, "Widget.local"));
    edge(
        &e,
        (w, "Widget.render"),
        "ACCESSES",
        "write",
        (w, "Widget.count"),
    );
    edge(
        &e,
        (w, "Widget.render"),
        "ACCESSES",
        "read",
        (w, "Widget.count"),
    );
    // constructed local: `const w = new Widget(); w.render()`
    let recv = edge(&e, (w, "makeWidget"), "CALLS", "", (w, "Widget.render"));
    assert_eq!(recv.2, "receiver-typed");
    // declarations
    edge(&e, (w, "Widget"), "HAS_METHOD", "", (w, "Widget.render"));
    edge(&e, (w, "Widget"), "HAS_PROPERTY", "", (w, "Widget.count"));
    // global fallback: 0.5, provenance lexical
    let g = edge(
        &e,
        ("web/uses_global.ts", "useGlobal"),
        "CALLS",
        "",
        ("web/globals.ts", "globalOnlyThing"),
    );
    assert_eq!(
        (g.0, g.1.as_str(), g.2.as_str()),
        (0.5, "lexical", "global-unique-name")
    );

    // Go: package-qualified call, constructor-typed and parameter-typed receivers
    let m = "cmd/main.go";
    let s = "pkg/store/store.go";
    let x = "pkg/store/extra.go";
    let pkg = edge(&e, (m, "run"), "CALLS", "", (s, "NewStore"));
    assert_eq!((pkg.0, pkg.2.as_str()), (0.9, "package"));
    edge(&e, (m, "run"), "CALLS", "", (s, "Store.Put"));
    edge(&e, (m, "run"), "CALLS", "", (s, "Getter.Get"));
    edge(&e, (m, "run"), "USES", "", (s, "Getter"));
    edge(&e, (m, "<file>"), "IMPORTS", "", (s, "<file>"));
    edge(&e, (m, "<file>"), "IMPORTS", "", (x, "<file>"));
    // method receivers: a method on the same type declared in another package file
    let bump = edge(&e, (s, "Store.Put"), "CALLS", "", (x, "Store.bump"));
    assert_eq!((bump.0, bump.2.as_str()), (0.9, "receiver-typed"));
    // `s.items[k] = v` is a WRITE. This assertion read "read" until WS-FIX-19: it pinned
    // the bug the row was opened for, because the extractor stopped at the
    // `selector_expression` and never saw the assignment through the `index_expression`
    // above it.
    let items = edge(
        &e,
        (s, "Store.Put"),
        "ACCESSES",
        "write",
        (s, "Store.items"),
    );
    assert_eq!(items.0, 0.95);
    edge(&e, (x, "Store.Get"), "ACCESSES", "read", (s, "Store.items"));
    edge(
        &e,
        (x, "Store.Clear"),
        "ACCESSES",
        "write",
        (s, "Store.items"),
    );
    edge(&e, (x, "Store.Get"), "CALLS", "", (x, "helper"));
    edge(&e, (s, "Store"), "HAS_METHOD", "", (s, "Store.Put"));
    let far = edge(&e, (s, "Store"), "HAS_METHOD", "", (x, "Store.bump"));
    assert_eq!(far.2, "same-package");

    // every tier sets its confidence and provenance
    for ((_, _, kind, _, _, _), (conf, prov, reason, _)) in &e {
        let want = match reason.as_str() {
            "global-unique-name" => (0.5, "lexical"),
            "same-file" | "declaration" => (0.95, "scope"),
            _ => (if *conf == 0.95 { 0.95 } else { 0.9 }, "scope"),
        };
        assert_eq!((*conf, prov.as_str()), want, "{kind} {reason}");
    }
}

/// C-TESTKIND: Go package lookups skip exactly the files the Go toolchain leaves out of
/// a package's build (`_test.go`). A `test_utils.go` is a package member and a package
/// under `test/` is importable; the legacy path predicate dropped both.
#[test]
fn go_package_members_follow_the_toolchain_not_test_like_names() {
    let r = repo(&[
        ("go.mod", GO_MOD),
        (
            "pkg/calc/calc.go",
            "package calc\n\nfunc Add(a, b int) int { return a + b }\n",
        ),
        (
            "pkg/calc/test_utils.go",
            "package calc\n\nfunc Double(x int) int { return Add(x, x) }\n",
        ),
        (
            "pkg/calc/calc_test.go",
            "package calc\n\nimport (\n\t\"testing\"\n\n\t\"example.com/app/test/helpers\"\n)\n\nfunc TestOnly() int { return 1 }\n\nfunc TestE2E(t *testing.T) { helpers.Setup() }\n",
        ),
        (
            "test/helpers/helpers.go",
            "package helpers\n\nfunc Setup() int { return 1 }\n",
        ),
        (
            "cmd/main.go",
            "package main\n\nimport \"example.com/app/pkg/calc\"\n\nfunc run() int { return calc.Double(2) + calc.TestOnly() }\n",
        ),
    ]);
    let conn = db(&index("build", r.path(), &[]));
    let e = symbol_edges(&conn);
    let double = edge(
        &e,
        ("cmd/main.go", "run"),
        "CALLS",
        "",
        ("pkg/calc/test_utils.go", "Double"),
    );
    assert_eq!(double.2, "package");
    edge(
        &e,
        ("pkg/calc/calc_test.go", "TestE2E"),
        "CALLS",
        "",
        ("test/helpers/helpers.go", "Setup"),
    );
    // a _test.go export is never an import target of another package
    assert!(
        !e.keys()
            .any(|k| k.0 == "cmd/main.go" && k.4 == "pkg/calc/calc_test.go"),
        "{:#?}",
        e.keys()
    );
}

#[test]
fn names_in_strings_and_comments_never_create_symbol_edges() {
    let r = fixture();
    let conn = db(&index("build", r.path(), &[]));
    let e = symbol_edges(&conn);
    // widget.ts names sameFileHelper/formatValue in a comment and a string inside
    // makeWidget; main.go names NewStore/helper in a string; store.go's doc comment
    // names NewStore and bump.
    let from = |path: &str, sym: &str| {
        e.keys()
            .filter(|k| k.0 == path && k.1 == sym)
            .map(|k| k.5.clone())
            .collect::<BTreeSet<_>>()
    };
    let make = from("web/widget.ts", "makeWidget");
    assert!(
        !make.contains("sameFileHelper") && !make.contains("formatValue"),
        "{make:?}"
    );
    assert!(!from("cmd/main.go", "run").contains("helper"));
    assert_eq!(
        e.keys()
            .filter(|k| k.0 == "cmd/main.go" && k.5 == "NewStore")
            .count(),
        1,
        "one call, not the string mention"
    );
    assert!(
        !e.keys()
            .any(|k| k.0 == "pkg/store/store.go" && k.1 == "Store" && k.2 == "CALLS"),
        "doc comment names made an edge: {e:#?}"
    );
}

#[test]
fn drop_counters_record_untyped_receivers_external_calls_and_boundaries() {
    let r = fixture();
    let rep = index("build", r.path(), &[]);
    let counters = &rep["counters"]["resolve"];
    assert!(
        counters["drops"]["receiver_untyped"].as_u64().unwrap() >= 1,
        "{counters}"
    );
    assert!(
        counters["drops"]["external"].as_u64().unwrap() >= 3,
        "{counters}"
    );
    assert_eq!(
        counters["files"],
        10 - 1,
        "every Go and TS file but go.mod: {counters}"
    );
    for tier in ["same_file", "import_scoped", "global"] {
        assert!(counters["tiers"][tier].as_u64().unwrap() >= 1, "{counters}");
    }
    let d = drops(&db(&rep));
    let has = |p: &str, n: &str, c: &str| d.contains_key(&(p.into(), n.into(), c.into()));
    // `other.render()` with `other` untyped
    assert!(has("web/widget.ts", "render", "receiver_untyped"), "{d:#?}");
    // an interface call and an interface nobody is decided to implement
    assert!(has("cmd/main.go", "Get", "dispatch_boundary"), "{d:#?}");
    assert!(
        has("pkg/store/store.go", "Getter", "undecided_interface"),
        "{d:#?}"
    );
    // external bindings are counted but not kept (they never hide an in-repo dependent)
    assert!(!d.keys().any(|k| k.2 == "external"), "{d:#?}");
}

/// Every listed item of an impact v2 answer, with its depth.
fn impact_items(v: &Value) -> Vec<(u64, &Value)> {
    v["by_depth"]
        .as_array()
        .unwrap_or_else(|| panic!("{v:#}"))
        .iter()
        .flat_map(|t| {
            let d = t["depth"].as_u64().unwrap();
            t["items"].as_array().unwrap().iter().map(move |i| (d, i))
        })
        .collect()
}

// `index impact` reads the graph segment (WS-35): the resolved symbol edges with their
// confidence, provenance and reason, and the completeness envelope from the segment's
// drop sections.
#[test]
fn impact_returns_resolved_edges_with_confidence_provenance_and_completeness() {
    let r = fixture();
    index("build", r.path(), &[]);
    let put = index("impact", r.path(), &["--symbol", "Store.Put"]);
    assert_eq!(put["graph"], "resolved");
    assert_eq!(put["epistemic"]["completeness"], "exact", "{put:#}");
    let hits = impact_items(&put);
    assert_eq!(hits.len(), 1, "{put:#}");
    let (depth, run) = hits[0];
    assert_eq!(depth, 1);
    assert_eq!(run["name"], "run");
    assert_eq!(run["edge"], "CALLS");
    assert_eq!(run["confidence"], 0.9);
    assert_eq!(run["provenance"], "scope");
    assert!(!run["reason"].as_str().unwrap().is_empty(), "{run:#}");
    assert_eq!(put["risk"], "LOW");

    // Store.Get is reachable through the Getter interface: a lower bound, with why, and
    // no dependent found is UNKNOWN risk
    let get = index("impact", r.path(), &["--symbol", "Store.Get"]);
    assert_eq!(get["epistemic"]["completeness"], "lower_bound", "{get:#}");
    assert_eq!(
        get["epistemic"]["causes"]["dispatch_boundary"], 1,
        "{get:#}"
    );
    assert!(
        get["epistemic"]["boundaries"]
            .as_array()
            .unwrap()
            .iter()
            .any(|b| b["path"] == "cmd/main.go" && b["name"] == "Get")
    );
    assert_eq!(get["risk"], "UNKNOWN");
    assert!(get["risk_note"].as_str().unwrap().contains("lower bound"));

    // two hops, confidence multiplies along the path
    let fv = index("impact", r.path(), &["--symbol", "formatValue"]);
    let (depth, two) = impact_items(&fv)
        .into_iter()
        .find(|(_, i)| i["name"] == "makeWidget")
        .unwrap_or_else(|| panic!("{fv:#}"));
    assert_eq!(depth, 2);
    assert_eq!(two["confidence"], 0.855);
    assert_eq!(two["via"], "Widget.render");
    // makeWidget calls render on an untyped receiver elsewhere: lower bound
    assert_eq!(fv["epistemic"]["completeness"], "lower_bound");

    // a language the resolver does not own falls back to lexical file edges
    let rr = repo(&[
        ("core.rb", "def compute_widget\n  1\nend\n"),
        ("app.rb", "def run\n  compute_widget()\nend\n"),
    ]);
    index("build", rr.path(), &[]);
    let lex = index("impact", rr.path(), &["--symbol", "compute_widget"]);
    assert_eq!(lex["graph"], "lexical");
    assert_eq!(lex["epistemic"]["completeness"], "lower_bound");
    assert_eq!(lex["epistemic"]["causes"]["lexical_graph"], 1);
    let (_, app) = impact_items(&lex)[0];
    assert_eq!(app["path"], "app.rb");
    assert_eq!(app["kind"], "File");
    assert_eq!(app["provenance"], "lexical");
}

#[test]
fn unresolved_impact_has_null_count_and_unknown_risk() {
    let r = repo(&[(
        "src/lib.ts",
        "export function loner(): number { return 1; }\n",
    )]);
    index("build", r.path(), &[]);

    let known = index("impact", r.path(), &["--symbol", "loner"]);
    assert_eq!(known["impacted_count"], 0, "{known:#}");

    let missing = index("impact", r.path(), &["--symbol", "notInGraph"]);
    assert_eq!(missing["impacted_count"], Value::Null, "{missing:#}");
    assert_eq!(missing["risk"], "UNKNOWN", "{missing:#}");
}

#[test]
fn updates_re_resolve_only_the_dependents_of_changed_exports() {
    let r = fixture();
    index("build", r.path(), &[]);

    // a body edit changes no export: only the edited file re-resolves
    write(
        r.path(),
        "web/util.ts",
        &TS_UTIL.replace("String(x)", "String(x + 1)"),
    );
    let rep = index("update", r.path(), &[]);
    assert_eq!(rep["mode"], "incremental");
    assert_eq!(rep["counters"]["reresolved"], 1, "{:#}", rep["counters"]);
    assert_eq!(rep["counters"]["resolve"]["files"], 1);
    // edges into the rewritten file still point at its (re-inserted) symbols
    let e = symbol_edges(&db(&rep));
    edge(
        &e,
        ("web/widget.ts", "Widget.render"),
        "CALLS",
        "",
        ("web/util.ts", "formatValue"),
    );
    let incremental = digest(r.path());
    index("build", r.path(), &[]);
    assert_eq!(
        incremental,
        digest(r.path()),
        "update drifted from a full build"
    );

    // renaming an export re-resolves the files that name it (the barrel re-exports it,
    // the widget calls it through a namespace import) and nothing else
    write(
        r.path(),
        "web/util.ts",
        &TS_UTIL.replace("formatValue", "formatNumber"),
    );
    let rep = index("update", r.path(), &[]);
    assert_eq!(rep["counters"]["reresolved"], 3, "{:#}", rep["counters"]);
    let e = symbol_edges(&db(&rep));
    assert!(
        !e.keys().any(|k| k.5 == "formatValue"),
        "stale edge: {e:#?}"
    );
    let incremental = digest(r.path());
    index("build", r.path(), &[]);
    assert_eq!(incremental, digest(r.path()));

    // a Go method added away from its type: the type's file owns HAS_METHOD
    write(
        r.path(),
        "pkg/store/extra.go",
        &format!("{GO_EXTRA}\nfunc (s *Store) Reset() {{}}\n"),
    );
    let rep = index("update", r.path(), &[]);
    assert_eq!(rep["counters"]["reresolved"], 2, "{:#}", rep["counters"]);
    edge(
        &symbol_edges(&db(&rep)),
        ("pkg/store/store.go", "Store"),
        "HAS_METHOD",
        "",
        ("pkg/store/extra.go", "Store.Reset"),
    );
    let incremental = digest(r.path());
    index("build", r.path(), &[]);
    assert_eq!(incremental, digest(r.path()));

    // deleting a file re-resolves the files whose edges pointed into it
    fs::remove_file(r.path().join("web/globals.ts")).unwrap();
    let rep = index("update", r.path(), &[]);
    assert_eq!(rep["counters"]["reresolved"], 1, "{:#}", rep["counters"]);
    assert!(
        !symbol_edges(&db(&rep))
            .keys()
            .any(|k| k.5 == "globalOnlyThing")
    );
    let incremental = digest(r.path());
    index("build", r.path(), &[]);
    assert_eq!(incremental, digest(r.path()));
}

#[test]
fn changing_a_base_class_re_resolves_callers_of_inherited_members() {
    let r = repo(&[
        (
            "web/base.ts",
            "export class Parent {\n  greetPeople(): string { return 'p'; }\n}\n\
             export class Other {\n  greetPeople(): string { return 'o'; }\n}\n",
        ),
        (
            "web/child.ts",
            "import { Parent, Other } from './base';\nexport class Child extends Parent {}\n",
        ),
        (
            "web/use.ts",
            "import { Child } from './child';\n\
             export function caller(c: Child): string { return c.greetPeople(); }\n",
        ),
    ]);
    let (u, b) = (("web/use.ts", "caller"), "web/base.ts");
    let e = symbol_edges(&db(&index("build", r.path(), &[])));
    edge(&e, u, "CALLS", "", (b, "Parent.greetPeople"));

    let child = "import { Parent, Other } from './base';\nexport class Child extends Other {}\n";
    write(r.path(), "web/child.ts", child);
    let rep = index("update", r.path(), &[]);
    assert_eq!(rep["mode"], "incremental");
    let e = symbol_edges(&db(&rep));
    edge(&e, u, "CALLS", "", (b, "Other.greetPeople"));
    assert!(
        !e.keys()
            .any(|k| k.0 == "web/use.ts" && k.5 == "Parent.greetPeople"),
        "stale edge: {e:#?}"
    );
    let incremental = digest(r.path());
    index("build", r.path(), &[]);
    assert_eq!(
        incremental,
        digest(r.path()),
        "update drifted from a full build"
    );
}

#[test]
fn es_modules_hide_unexported_names_and_many_rows_in_one_file_stay_ambiguous() {
    let overloads = "function dupeName(x: number): void;\n".repeat(9);
    let r = repo(&[
        ("web/cjs.js", "function hiddenHelper() { return 1; }\n"),
        (
            "web/esm.ts",
            "export const shown = 1;\nfunction hiddenHelper() { return 2; }\n",
        ),
        (
            "web/use.ts",
            "import { hiddenHelper } from './esm';\nimport { hiddenHelper as h } from './cjs';\n\
             export function useThem() { return hiddenHelper() + h() + dupeName(1); }\n",
        ),
        (
            "web/a.ts",
            &format!("{overloads}function dupeName(x: number): void {{}}\n"),
        ),
        ("web/b.ts", "function dupeName(x: number): void {}\n"),
    ]);
    let rep = index("build", r.path(), &[]);
    let e = symbol_edges(&db(&rep));
    let to = |path: &str| {
        e.keys()
            .any(|k| k.0 == "web/use.ts" && k.2 == "CALLS" && k.4 == path)
    };
    // an ES module's unexported declaration is no export; a CommonJS one is
    assert!(!to("web/esm.ts") && to("web/cjs.js"), "{e:#?}");
    let d = drops(&db(&rep));
    let has = |n: &str, c: &str| d.contains_key(&("web/use.ts".into(), n.into(), c.into()));
    assert!(has("hiddenHelper", "unresolved"), "{d:#?}");
    // nine rows in a.ts do not hide b.ts: ambiguous, not a unique global
    assert!(!to("web/a.ts") && !to("web/b.ts"), "{e:#?}");
    assert!(has("dupeName", "ambiguous"), "{d:#?}");

    // dropping the module's last export makes its declarations CommonJS exports again
    write(
        r.path(),
        "web/esm.ts",
        "function hiddenHelper() { return 2; }\n",
    );
    let rep = index("update", r.path(), &[]);
    assert_eq!(rep["mode"], "incremental");
    let incremental = digest(r.path());
    index("build", r.path(), &[]);
    assert_eq!(
        incremental,
        digest(r.path()),
        "update drifted from a full build"
    );
}

/// Copy a fixture tree into a fresh repository.
fn repo_from(dir: &Path) -> TempDir {
    let mut files = Vec::new();
    fn walk(base: &Path, d: &Path, out: &mut Vec<(String, String)>) {
        for e in fs::read_dir(d).unwrap() {
            let p = e.unwrap().path();
            if p.is_dir() {
                walk(base, &p, out);
            } else {
                let rel = p
                    .strip_prefix(base)
                    .unwrap()
                    .to_string_lossy()
                    .replace('\\', "/");
                out.push((rel, fs::read_to_string(&p).unwrap()));
            }
        }
    }
    walk(dir, dir, &mut files);
    let refs: Vec<(&str, &str)> = files
        .iter()
        .map(|(a, b)| (a.as_str(), b.as_str()))
        .collect();
    repo(&refs)
}

/// Resolver CALLS edges on a precision fixture against the type checker's ground truth
/// (go/types, which gopls uses; the TypeScript checker, which tsserver uses): the
/// ground truth is regenerated by `tests/fixtures/resolve/precision/truth/gen_*`.
/// Precision is what EVAL-09 records; recall is reported alongside it.
#[test]
fn precision_against_type_checker_ground_truth() {
    let base = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/resolve/precision");
    let mut total = (0usize, 0usize, 0usize);
    for lang in ["go", "ts"] {
        let r = repo_from(&base.join(lang));
        let conn = db(&index("build", r.path(), &[]));
        let ours: BTreeSet<(String, String)> = symbol_edges(&conn)
            .into_keys()
            .filter(|k| k.2 == "CALLS")
            .map(|k| (format!("{}::{}", k.0, k.1), format!("{}::{}", k.4, k.5)))
            .collect();
        let truth: BTreeSet<(String, String)> = serde_json::from_str::<Vec<(String, String)>>(
            &fs::read_to_string(base.join(format!("truth/{lang}_calls.json"))).unwrap(),
        )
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

// ---------------------------------------------------------------------------
// WS-FIX-19: the WS-17 minors whose status was unknown. Each test here measures the
// behaviour the row names. Where the behaviour is already correct the test pins it,
// so a later change that reintroduces the finding fails instead of passing silently.
// ---------------------------------------------------------------------------

// Item 2, "Go selector writes read as `read`": REPRODUCED, and fixed here. A plain
// selector write (`b.Count = n`), a package-level var and a cross-file receiver were
// already `write`; an index-assignment (`b.Items["k"] = n`) was `read`, because
// `is_write_target` looked two ancestors up for the assignment and stopped at the
// `index_expression` above the selector. `WRITE_WRAPPERS` makes that level transparent.
//
// Each read assertion sits in a function whose ONLY mention of the symbol is a read, so
// it cannot be satisfied by a write that was misread: `ReadsOnly` names each symbol once.
// Without that separation a write classified as `read` would pass the read assertion and
// the test could not see the finding it is named for.
#[test]
fn a_go_selector_write_is_a_write_and_not_a_read() {
    let r = repo(&[
        ("go.mod", GO_MOD),
        (
            "pkg/s/s.go",
            r#"package s

type Box struct {
	Count int
	Name  string
	Items map[string]int
}

var Global int

// WritesOnly names each symbol exactly once, in write position.
func WritesOnly(b *Box, n int) {
	b.Count = n
	b.Name = "x"
	b.Items["k"] = n
	Global = n
}

// ReadsOnly names each symbol exactly once, in read position.
func ReadsOnly(b *Box) (int, int, int, int) {
	return b.Count + len(b.Name) + len(b.Items) + Global
}

// CompoundsOnly: `b.Count += 1` is a WRITE. The RHS is also a read of `b.Count`,
    // but the extractor emits one reference per name occurrence and the write
    // classification wins, so only the write edge exists.
func CompoundsOnly(b *Box) { b.Count += 1 }

// SubscriptOnly: `b.Items[b.Name] = 1` writes b.Items and READS b.Name as the key.
// The key is a subscript, not the base, so a wrapper traversal that ignored which
// child of the index expression it came through would call this a write (review
// round 2, finding 1).
func SubscriptOnly(b *Box) { b.Items[b.Name] = 1 }
"#,
        ),
        (
            "pkg/s/u.go",
            "package s\n\nfunc Other(b *Box) { b.Count = 9 }\n",
        ),
    ]);
    let conn = db(&index("build", r.path(), &[]));
    let e = symbol_edges(&conn);
    let s = "pkg/s/s.go";
    let x = "pkg/s/u.go";
    // plain selector writes, an index-write and a package-level var
    edge(&e, (s, "WritesOnly"), "ACCESSES", "write", (s, "Box.Count"));
    edge(&e, (s, "WritesOnly"), "ACCESSES", "write", (s, "Box.Name"));
    edge(&e, (s, "WritesOnly"), "ACCESSES", "write", (s, "Box.Items"));
    edge(&e, (s, "WritesOnly"), "ACCESSES", "write", (s, "Global"));
    // the reads: only ReadsOnly mentions these symbols, and it reads them
    let c = edge(&e, (s, "ReadsOnly"), "ACCESSES", "read", (s, "Box.Count"));
    assert_eq!(c.0, 0.95);
    edge(&e, (s, "ReadsOnly"), "ACCESSES", "read", (s, "Box.Name"));
    edge(&e, (s, "ReadsOnly"), "ACCESSES", "read", (s, "Box.Items"));
    edge(&e, (s, "ReadsOnly"), "ACCESSES", "read", (s, "Global"));
    // `b.Count += 1`: a compound assignment is a write
    edge(
        &e,
        (s, "CompoundsOnly"),
        "ACCESSES",
        "write",
        (s, "Box.Count"),
    );
    // `b.Items[b.Name] = 1`: the BASE is written, the SUBSCRIPT is read
    edge(
        &e,
        (s, "SubscriptOnly"),
        "ACCESSES",
        "write",
        (s, "Box.Items"),
    );
    edge(
        &e,
        (s, "SubscriptOnly"),
        "ACCESSES",
        "read",
        (s, "Box.Name"),
    );
    // a write through a receiver typed in ANOTHER file of the same package
    let far = edge(&e, (x, "Other"), "ACCESSES", "write", (s, "Box.Count"));
    assert_eq!((far.0, far.2.as_str()), (0.9, "receiver-typed"));
}

// Item 3, "Go/TS lexical file edges": NOT REPRODUCED as a defect. The WS-17 Decision
// (plan line 1319) keeps the lexical `structure`/`flow` layers beside the resolved
// `symbol` layer for exactly these two languages, as data for the legacy consumers.
// A Go package-qualified call and a TS named import BOTH resolve
// to symbol edges, and both files still keep their file-level edge, so `index impact`
// on a resolved symbol walks `symbol` while a file-level consumer still has `lexical`.
#[test]
fn a_resolved_go_or_ts_edge_keeps_its_lexical_file_edge() {
    let r = repo(&[
        (
            "web/a.ts",
            "export function alpha(): number { return 1; }\n",
        ),
        (
            "web/b.ts",
            "import { alpha } from './a';\nexport function beta(): number { return alpha(); }\n",
        ),
        ("go.mod", GO_MOD),
        ("pkg/x/x.go", "package x\n\nfunc Alpha() int { return 1 }\n"),
        (
            "pkg/y/y.go",
            "package y\n\nimport \"example.com/app/pkg/x\"\n\nfunc Beta() int { return x.Alpha() }\n",
        ),
    ]);
    let conn = db(&index("build", r.path(), &[]));
    // the resolved symbol layer
    let e = symbol_edges(&conn);
    let ts = edge(&e, ("web/b.ts", "beta"), "CALLS", "", ("web/a.ts", "alpha"));
    assert_eq!(
        (ts.0, ts.1.as_str(), ts.2.as_str()),
        (0.9, "scope", "import")
    );
    let go = edge(
        &e,
        ("pkg/y/y.go", "Beta"),
        "CALLS",
        "",
        ("pkg/x/x.go", "Alpha"),
    );
    assert_eq!(
        (go.0, go.1.as_str(), go.2.as_str()),
        (0.9, "scope", "package")
    );
    // and the lexical file edges the Decision keeps beside them
    let lexical = layer_edges(&conn, "structure");
    assert!(
        lexical.contains(&("web/b.ts".into(), "web/a.ts".into())),
        "the TS importer lost its lexical file edge: {lexical:?}"
    );
    assert!(
        lexical.contains(&("pkg/y/y.go".into(), "pkg/x/x.go".into())),
        "the Go importer lost its lexical file edge: {lexical:?}"
    );
}

// Item 4, "the TS global-tier candidate limit": NOT REPRODUCED. The global tier
// resolves a unique top-level definition for every referencing file, not only for
// one, so a nine-caller fixture must produce nine edges at 0.5/lexical. The lookup
// is bounded (`top_level_files(..., 2)` decides uniqueness however many rows one file
// holds), so the candidate set cannot grow with the number of callers.
#[test]
fn a_global_tier_name_resolves_for_every_calling_file() {
    let mut list: Vec<(String, String)> = vec![(
        "src/uniq.ts".to_string(),
        "export function oneAndOnlyUniqueName(): number { return 1; }\n".to_string(),
    )];
    // nine caller files, each calling the name with NO import: the global tier, not the
    // import tier (which would resolve at 0.9 and prove nothing about the candidate set)
    for i in 1..=9 {
        list.push((
            format!("src/c{i}.ts"),
            format!("export function c{i}(): number {{ return oneAndOnlyUniqueName(); }}\n"),
        ));
    }
    let dir = TempDir::new().unwrap();
    for (rel, content) in &list {
        write(dir.path(), rel, content);
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    let conn = db(&index("build", dir.path(), &[]));
    let e = symbol_edges(&conn);
    let mut callers = 0;
    for ((_, _, kind, _, dst_path, dst_name), (conf, prov, reason, _)) in &e {
        if kind == "CALLS" && dst_name == "oneAndOnlyUniqueName" && dst_path == "src/uniq.ts" {
            assert_eq!(
                (*conf, prov.as_str(), reason.as_str()),
                (0.5, "lexical", "global-unique-name")
            );
            callers += 1;
        }
    }
    assert_eq!(callers, 9, "one global-tier caller is missing: {e:?}");
}

// Item 5, "`find_export` falling back to a non-exported declaration": NOT REPRODUCED
// as a defect. `imports_ts::find` falls back to a file's top-level declaration when the
// file uses NO ES export syntax at all (`has_es_exports`), which is the documented rule —
// "a CommonJS file (no ES export syntax) exports without the keyword" — and the index does
// not read `module.exports`. So a non-ES-module file's declarations ARE its exports by
// design, and a barrel naming one is honoured correctly rather than falling back wrongly.
// Three halves, so the rule's boundary is what is pinned and not just one side of it.
#[test]
fn find_export_follows_a_real_re_export_and_stops_at_an_es_module_boundary() {
    // (a) `deep.ts` declares `secret` and re-exports it by name: a true positive.
    let r = repo(&[
        (
            "src/deep.ts",
            "function secret(): number { return 1; }\nexport { secret };\n",
        ),
        ("src/barrel.ts", "export { secret } from './deep';\n"),
        (
            "src/use.ts",
            "import { secret } from './barrel';\nexport function go(): number { return secret(); }\n",
        ),
    ]);
    let conn = db(&index("build", r.path(), &[]));
    let e = symbol_edges(&conn);
    let hit = edge(
        &e,
        ("src/use.ts", "go"),
        "CALLS",
        "",
        ("src/deep.ts", "secret"),
    );
    assert_eq!((hit.0, hit.2.as_str()), (0.9, "re-export"));

    // (b) the documented non-ES-module rule, and the half the reviewer's finding is
    // about. `find_export`'s fallback fires when the file uses NO ES export syntax --
    // `imports_ts.rs` says "a CommonJS file (no ES export syntax) exports without the
    // keyword" -- and the index does not read `module.exports`, so the rule is exactly
    // "no ES export syntax", not "has a CommonJS export". `cjs.js` is written as a real
    // CommonJS module so the fixture matches the rule it exercises; the assertion would
    // be the same without the `module.exports` line, and that is the limitation, stated
    // here rather than left for the next reader to assume otherwise.
    let r2 = repo(&[
        (
            "src/cjs.js",
            "function helper() { return 1; }\nmodule.exports = { helper };\n",
        ),
        ("src/barrel2.js", "export { helper } from './cjs';\n"),
        (
            "src/use2.js",
            "import { helper } from './barrel2';\nexport function go2() { return helper(); }\n",
        ),
    ]);
    let e2 = symbol_edges(&db(&index("build", r2.path(), &[])));
    let cjs = edge(
        &e2,
        ("src/use2.js", "go2"),
        "CALLS",
        "",
        ("src/cjs.js", "helper"),
    );
    assert_eq!((cjs.0, cjs.2.as_str()), (0.9, "re-export"));

    // (c) and the guard really is the boundary: an ES module that exports something ELSE
    // does NOT export `hidden`, so the barrel's claim is refused even though the
    // declaration is there. This is the half that regresses if the `!has_es_exports`
    // guard is dropped.
    let r3 = repo(&[
        (
            "src/mod.ts",
            "export const shown = 1;\nfunction hidden(): number { return 2; }\n",
        ),
        ("src/barrel3.ts", "export { hidden } from './mod';\n"),
        (
            "src/use3.ts",
            "import { hidden } from './barrel3';\nexport function go3(): number { return hidden(); }\n",
        ),
    ]);
    let e3 = symbol_edges(&db(&index("build", r3.path(), &[])));
    let leaked = e3.iter().any(|((_, _, _, _, dst_path, dst_name), _)| {
        dst_path == "src/mod.ts" && dst_name == "hidden"
    });
    assert!(
        !leaked,
        "an unexported declaration resolved through a barrel: {e3:?}"
    );
}

// ---------------------------------------------------------------------------
// G-TSMOD: TS/JS module resolution through tsconfig `paths`/`baseUrl`, pnpm workspaces
// and package `exports`, and default imports bound by the export named `default`.
// ---------------------------------------------------------------------------

const PNPM_WORKSPACE: &str = "# the workspace\npackages:\n  - 'packages/*'\n  - \"apps/*\"\n";
const ROOT_PACKAGE: &str = r#"{ "name": "acme", "private": true }"#;
const CORE_PACKAGE: &str = r#"{
  "name": "@acme/core",
  "main": "./dist/index.cjs",
  "exports": {
    ".": {
      "require": "./dist/index.cjs",
      "import": "./dist/index.js",
      "types": "./dist/index.d.ts"
    },
    "./utils/*": { "import": "./dist/utils/*.js" }
  }
}"#;
// JSONC: comments and trailing commas, and an `extends` chain
const WEB_TSCONFIG: &str = r#"{
  // the web app's config
  "extends": "../../tsconfig.base.json",
  "compilerOptions": {
    "baseUrl": ".",
    "paths": { "~/*": ["src/*"], },
  },
}"#;
const BASE_TSCONFIG: &str = "{ \"compilerOptions\": { \"strict\": true } }\n";
const WEB_MAIN: &str = r#"import { coreRun, makeId } from '@acme/core';
import { upper } from '@acme/core/utils/strings';
import fmt from '~/lib/format';
import doubled from '~/lib/twice';

export function start(): string {
  return upper(fmt(doubled(coreRun())) + makeId('x'));
}
"#;

fn pnpm_fixture() -> TempDir {
    repo(&[
        ("pnpm-workspace.yaml", PNPM_WORKSPACE),
        ("package.json", ROOT_PACKAGE),
        ("tsconfig.base.json", BASE_TSCONFIG),
        ("packages/core/package.json", CORE_PACKAGE),
        (
            "packages/core/src/index.ts",
            "export function coreRun(): number { return 1; }\nexport { default as makeId } from './make';\n",
        ),
        (
            "packages/core/src/make.ts",
            "export default function (prefix: string): string { return prefix + '1'; }\n",
        ),
        (
            "packages/core/src/utils/strings.ts",
            "export function upper(s: string): string { return s.toUpperCase(); }\n",
        ),
        ("apps/web/package.json", r#"{ "name": "@acme/web" }"#),
        ("apps/web/tsconfig.json", WEB_TSCONFIG),
        (
            "apps/web/src/lib/format.ts",
            "export default function (n: number): string { return String(n); }\n",
        ),
        (
            "apps/web/src/lib/twice.ts",
            "export default (n: number): number => n * 2;\n",
        ),
        ("apps/web/src/main.ts", WEB_MAIN),
    ])
}

fn target_keys(
    conn: &Connection,
    path: &str,
) -> BTreeMap<String, (Option<String>, Option<String>)> {
    let mut st = conn
        .prepare(
            "SELECT i.module, i.target_key, t.path FROM imports i JOIN files f ON f.id = i.file_id
             LEFT JOIN files t ON t.id = i.resolved_file_id WHERE f.path = ?1",
        )
        .unwrap();
    st.query_map([path], |r| Ok((r.get(0)?, (r.get(1)?, r.get(2)?))))
        .unwrap()
        .map(Result::unwrap)
        .collect()
}

// The pnpm fixture: `@acme/core` with conditional `exports` mapped from `dist/` to its
// `src/` twin, a subpath pattern, a `~/*` paths alias in a JSONC tsconfig reached through
// `extends`, anonymous default function and arrow exports, a renamed default import and
// a default forwarded through a barrel. Every import binds; no `unresolved_module` is left.
#[test]
fn workspace_packages_tsconfig_paths_and_default_exports_resolve() {
    let r = pnpm_fixture();
    let rep = index("build", r.path(), &[]);
    let conn = db(&rep);

    let keys = target_keys(&conn, "apps/web/src/main.ts");
    let want = |k: &str, t: &str| (Some(k.to_string()), Some(t.to_string()));
    assert_eq!(
        keys["@acme/core"],
        want("packages/core/src/index", "packages/core/src/index.ts")
    );
    assert_eq!(
        keys["@acme/core/utils/strings"],
        want(
            "packages/core/src/utils/strings.js",
            "packages/core/src/utils/strings.ts"
        )
    );
    assert_eq!(
        keys["~/lib/format"],
        want("apps/web/src/lib/format", "apps/web/src/lib/format.ts")
    );

    let e = symbol_edges(&conn);
    let main = ("apps/web/src/main.ts", "start");
    for (to, reason) in [
        (("packages/core/src/index.ts", "coreRun"), "import"),
        (("packages/core/src/utils/strings.ts", "upper"), "import"),
        // anonymous defaults, imported under other names
        (("apps/web/src/lib/format.ts", "default"), "import"),
        (("apps/web/src/lib/twice.ts", "default"), "import"),
        // `export { default as makeId } from './make'`
        (("packages/core/src/make.ts", "default"), "re-export"),
    ] {
        let hit = edge(&e, main, "CALLS", "", to);
        assert_eq!((hit.0, hit.2.as_str()), (0.9, reason), "{to:?}");
    }
    // the agent surface reads these edges: `index impact` (the impact tool's graph)
    // reaches the workspace importer through the package mapping
    let imp = index("impact", r.path(), &["--symbol", "coreRun"]);
    assert_eq!(imp["graph"], "resolved", "{imp:#}");
    assert!(
        impact_items(&imp)
            .iter()
            .any(|(d, i)| *d == 1 && i["name"] == "start" && i["path"] == "apps/web/src/main.ts"),
        "{imp:#}"
    );

    let d = drops(&conn);
    assert!(
        !d.keys().any(|(_, _, cause)| cause == "unresolved_module"),
        "unresolved_module left: {d:#?}"
    );
    assert!(
        !d.keys().any(|(p, _, _)| p == "apps/web/src/main.ts"),
        "main.ts drops: {d:#?}"
    );
    assert_eq!(
        rep["counters"]["resolve"]["drops"]["unresolved_module"],
        Value::Null
    );

    // a bare package next to `baseUrl: "."` stays a package: no in-repo file is there
    write(
        r.path(),
        "apps/web/src/view.ts",
        "import React from 'react';\nexport function view(): number { return React.createElement(); }\n",
    );
    git(r.path(), &["add", "-A"]);
    let rep = index("update", r.path(), &[]);
    let d = drops(&db(&rep));
    let view: BTreeSet<&str> = d
        .keys()
        .filter(|(p, _, _)| p == "apps/web/src/view.ts")
        .map(|(_, _, cause)| cause.as_str())
        .collect();
    assert_eq!(view, BTreeSet::from(["unresolved_module"]), "{d:#?}");
    let incremental = digest(r.path());
    index("build", r.path(), &[]);
    assert_eq!(
        incremental,
        digest(r.path()),
        "update drifted from a full build"
    );
}

// A config edit re-resolves the files whose alias keys it moves, and the update equals a
// full build; a module file appearing under `baseUrl` binds the bare import that names it.
#[test]
fn a_tsconfig_edit_or_a_new_base_url_module_re_resolves_the_importers() {
    let tsconfig = |target: &str| {
        format!(
            "{{ \"compilerOptions\": {{ \"baseUrl\": \"src\", \"paths\": {{ \"@lib/*\": [\"{target}/*\"] }} }} }}\n"
        )
    };
    let r = repo(&[
        ("tsconfig.json", &tsconfig("lib")),
        (
            "src/lib/a.ts",
            "export function alpha(): number { return 1; }\n",
        ),
        (
            "src/next/a.ts",
            "export function alpha(): number { return 2; }\n",
        ),
        (
            "src/main.ts",
            "import { alpha } from '@lib/a';\nimport { later } from 'shared/later';\nexport function run(): number { return alpha() + later(); }\n",
        ),
        (
            "src/other.ts",
            "export function other(): number { return 3; }\n",
        ),
    ]);
    let conn = db(&index("build", r.path(), &[]));
    let run = ("src/main.ts", "run");
    edge(
        &symbol_edges(&conn),
        run,
        "CALLS",
        "",
        ("src/lib/a.ts", "alpha"),
    );
    // `shared/later` names no file under baseUrl yet: a package, as far as anyone knows
    assert_eq!(
        drops(&conn).get(&(
            "src/main.ts".to_string(),
            "later".to_string(),
            "unresolved_module".to_string()
        )),
        Some(&1)
    );
    drop(conn);

    write(r.path(), "tsconfig.json", &tsconfig("next"));
    let rep = index("update", r.path(), &[]);
    assert_eq!(rep["mode"], "incremental", "{rep:#}");
    // only the importer re-resolves, not the unrelated file
    assert_eq!(rep["counters"]["reresolved"], 1, "{:#}", rep["counters"]);
    let e = symbol_edges(&db(&rep));
    edge(&e, run, "CALLS", "", ("src/next/a.ts", "alpha"));
    assert!(
        !e.contains_key(&(
            "src/main.ts".into(),
            "run".into(),
            "CALLS".into(),
            "".into(),
            "src/lib/a.ts".into(),
            "alpha".into()
        )),
        "stale alias edge: {e:#?}"
    );
    let incremental = digest(r.path());
    index("build", r.path(), &[]);
    assert_eq!(
        incremental,
        digest(r.path()),
        "config edit drifted from a full build"
    );

    // a comment in the config moves no key: nothing re-resolves
    write(
        r.path(),
        "tsconfig.json",
        &format!("// unchanged meaning\n{}", tsconfig("next")),
    );
    let rep = index("update", r.path(), &[]);
    // the config is no indexed file and no key moved: no generation at all, and the
    // counter says so
    assert_eq!(rep["mode"], "noop", "{rep:#}");
    assert_eq!(
        rep["counters"].get("reresolved"),
        Some(&Value::from(0)),
        "{rep:#}"
    );

    // the module appears under baseUrl: the bare import binds to it
    write(
        r.path(),
        "src/shared/later.ts",
        "export function later(): number { return 4; }\n",
    );
    git(r.path(), &["add", "-A"]);
    let rep = index("update", r.path(), &[]);
    edge(
        &symbol_edges(&db(&rep)),
        run,
        "CALLS",
        "",
        ("src/shared/later.ts", "later"),
    );
    let incremental = digest(r.path());
    index("build", r.path(), &[]);
    assert_eq!(
        incremental,
        digest(r.path()),
        "a new baseUrl module drifted"
    );
}

// A config edit that moves most files' alias keys is a full rebuild: the escalation
// gate counts the files it re-resolves.
#[test]
fn a_config_edit_that_moves_most_alias_keys_escalates() {
    let tsconfig = |dir: &str| {
        format!("{{ \"compilerOptions\": {{ \"paths\": {{ \"@s/*\": [\"{dir}/*\"] }} }} }}\n")
    };
    let mut files: Vec<(String, String)> = (0..60)
        .map(|i| {
            (
                format!("app/m{i:02}.ts"),
                format!("import {{ shared }} from '@s/shared';\nexport function f{i:02}(): number {{ return shared(); }}\n"),
            )
        })
        .collect();
    files.push(("tsconfig.json".into(), tsconfig("one")));
    files.push((
        "one/shared.ts".into(),
        "export function shared(): number { return 1; }\n".into(),
    ));
    files.push((
        "two/shared.ts".into(),
        "export function shared(): number { return 2; }\n".into(),
    ));
    let refs: Vec<(&str, &str)> = files
        .iter()
        .map(|(a, b)| (a.as_str(), b.as_str()))
        .collect();
    let r = repo(&refs);
    index("build", r.path(), &[]);
    write(r.path(), "tsconfig.json", &tsconfig("two"));
    let rep = index("update", r.path(), &[]);
    assert_eq!(rep["reason"], "escalated", "{rep:#}");
    assert_eq!(rep["counters"]["escalated"], true);
    let e = symbol_edges(&db(&rep));
    edge(
        &e,
        ("app/m07.ts", "f07"),
        "CALLS",
        "",
        ("two/shared.ts", "shared"),
    );
}

/// The update's digest, then the full build's.
fn update_and_build_digests(root: &Path) -> (Value, String, String) {
    let rep = index("update", root, &[]);
    let incremental = digest(root);
    index("build", root, &[]);
    (rep, incremental, digest(root))
}

// A workspace package appearing or going away moves the keys of the imports naming it:
// the update reads the package set from the written file table, as a full build does,
// so `@acme/new` binds once its package and source exist and is a package again once
// its last module is gone.
#[test]
fn adding_or_removing_a_workspace_package_updates_like_a_full_build() {
    let r = repo(&[
        (
            "package.json",
            r#"{ "name": "acme", "private": true, "workspaces": ["packages/*"] }"#,
        ),
        (
            "packages/old/package.json",
            r#"{ "name": "@acme/old", "types": "./src/index.ts" }"#,
        ),
        (
            "packages/old/src/index.ts",
            "export function oldThing(): number { return 1; }\n",
        ),
        (
            "apps/web/src/main.ts",
            "import { oldThing } from '@acme/old';\nimport { newThing } from '@acme/new';\nexport function start(): number { return oldThing() + newThing(); }\n",
        ),
        (
            "apps/web/src/other.ts",
            "export function other(): number { return 3; }\n",
        ),
        (
            "apps/web/src/more.ts",
            "export function more(): number { return 4; }\n",
        ),
    ]);
    let conn = db(&index("build", r.path(), &[]));
    let start = ("apps/web/src/main.ts", "start");
    edge(
        &symbol_edges(&conn),
        start,
        "CALLS",
        "",
        ("packages/old/src/index.ts", "oldThing"),
    );
    let new_drop = (
        "apps/web/src/main.ts".to_string(),
        "newThing".to_string(),
        "unresolved_module".to_string(),
    );
    assert_eq!(drops(&conn).get(&new_drop), Some(&1));
    drop(conn);

    write(
        r.path(),
        "packages/new/package.json",
        r#"{ "name": "@acme/new", "exports": "./src/index.ts" }"#,
    );
    write(
        r.path(),
        "packages/new/src/index.ts",
        "export function newThing(): number { return 2; }\n",
    );
    git(r.path(), &["add", "-A"]);
    let (rep, incremental, full) = update_and_build_digests(r.path());
    assert_eq!(rep["mode"], "incremental", "{rep:#}");
    assert_eq!(
        incremental, full,
        "an added package drifted from a full build"
    );
    let conn = db(&rep);
    edge(
        &symbol_edges(&conn),
        start,
        "CALLS",
        "",
        ("packages/new/src/index.ts", "newThing"),
    );
    assert_eq!(drops(&conn).get(&new_drop), None);
    drop(conn);

    // its only module goes: the directory holds no indexed source, so it is no
    // workspace package and `@acme/new` is a package import again
    fs::remove_file(r.path().join("packages/new/src/index.ts")).unwrap();
    git(r.path(), &["add", "-A"]);
    let (rep, incremental, full) = update_and_build_digests(r.path());
    assert_eq!(rep["mode"], "incremental", "{rep:#}");
    assert_eq!(
        incremental, full,
        "a removed package drifted from a full build"
    );
    assert_eq!(drops(&db(&rep)).get(&new_drop), Some(&1));
}

// `"*": ["node_modules/*", ...]` matches every bare specifier. TypeScript tries each
// target and, when none resolves, goes on to the packages: `react` stays a package
// (`unresolved_module`), not a broken in-repo import; a later target naming an indexed
// file binds, and a prefixed alias naming no file is still `unresolved`.
#[test]
fn a_catch_all_paths_pattern_leaves_packages_unresolved_modules() {
    let r = repo(&[
        (
            "tsconfig.json",
            r#"{ "compilerOptions": { "paths": { "*": ["node_modules/*", "src/types/*"], "@app/*": ["src/*"] } } }"#,
        ),
        (
            "src/types/shim.ts",
            "export function shimmed(): number { return 1; }\n",
        ),
        (
            "src/main.ts",
            "import React from 'react';\nimport { shimmed } from 'shim';\nimport { gone } from '@app/missing';\nimport { later } from 'later';\nexport function run(): number { return React.createElement() + shimmed() + gone() + later(); }\n",
        ),
        ("src/a.ts", "export function a1(): number { return 1; }\n"),
        ("src/b.ts", "export function b1(): number { return 1; }\n"),
    ]);
    let rep = index("build", r.path(), &[]);
    let conn = db(&rep);
    let keys = target_keys(&conn, "src/main.ts");
    assert_eq!(keys["react"], (None, None));
    assert_eq!(keys["later"], (None, None));
    assert_eq!(
        keys["shim"],
        (
            Some("src/types/shim".to_string()),
            Some("src/types/shim.ts".to_string())
        )
    );
    assert_eq!(
        keys["@app/missing"],
        (Some("src/missing".to_string()), None)
    );
    let run = ("src/main.ts", "run");
    edge(
        &symbol_edges(&conn),
        run,
        "CALLS",
        "",
        ("src/types/shim.ts", "shimmed"),
    );
    let d = drops(&conn);
    let main_drop = |name: &str, cause: &str| {
        d.get(&(
            "src/main.ts".to_string(),
            name.to_string(),
            cause.to_string(),
        ))
        .copied()
    };
    assert!(main_drop("gone", "unresolved").is_some(), "{d:#?}");
    assert!(main_drop("later", "unresolved_module").is_some(), "{d:#?}");
    assert!(
        !d.keys()
            .any(|(p, n, c)| p == "src/main.ts" && n != "gone" && c == "unresolved"),
        "a package read as a broken in-repo import: {d:#?}"
    );
    drop(conn);

    // the second target appears: the catch-all's key depends on which files exist, so
    // the update re-keys `later` and binds it, as a full build does
    write(
        r.path(),
        "src/types/later.ts",
        "export function later(): number { return 2; }\n",
    );
    git(r.path(), &["add", "-A"]);
    let (rep, incremental, full) = update_and_build_digests(r.path());
    assert_eq!(rep["mode"], "incremental", "{rep:#}");
    assert_eq!(incremental, full, "a new catch-all target drifted");
    edge(
        &symbol_edges(&db(&rep)),
        run,
        "CALLS",
        "",
        ("src/types/later.ts", "later"),
    );
}

// `export * from` forwards every name but `default`: a default import of a barrel binds
// the barrel's own default declaration, never an anonymous default of a module it
// star-exports, and a barrel with no default of its own gives none.
#[test]
fn export_star_never_forwards_a_default() {
    let r = repo(&[
        (
            "src/index.ts",
            "export * from './hooks';\nexport default function App(): number { return 1; }\n",
        ),
        ("src/bare.ts", "export * from './hooks';\n"),
        (
            "src/hooks.ts",
            "export default (): number => 2;\nexport function useThing(): number { return 3; }\n",
        ),
        (
            "src/main.ts",
            "import App, { useThing } from './index';\nimport Bare from './bare';\nexport function run(): number { return App() + useThing() + Bare(); }\n",
        ),
    ]);
    let e = symbol_edges(&db(&index("build", r.path(), &[])));
    let run = ("src/main.ts", "run");
    let app = edge(&e, run, "CALLS", "", ("src/index.ts", "App"));
    assert_eq!((app.0, app.2.as_str()), (0.9, "import"));
    let used = edge(&e, run, "CALLS", "", ("src/hooks.ts", "useThing"));
    assert_eq!(used.2, "re-export");
    assert!(
        !e.keys()
            .any(|k| k.0 == "src/main.ts" && k.4 == "src/hooks.ts" && k.5 == "default"),
        "a default forwarded through `export *`: {e:#?}"
    );
}

// A module gaining an export named `default` changes what `import x from` binds, though
// no importer names `default`: its importers, and the importers of a barrel forwarding
// its default by name, re-resolve, and the update equals a full build.
#[test]
fn gaining_a_default_export_re_resolves_its_default_importers() {
    let r = repo(&[
        (
            "src/a.ts",
            "export function fmt(n: number): string { return String(n); }\n",
        ),
        ("src/barrel.ts", "export { default } from './a';\n"),
        (
            "src/use.ts",
            "import fmt from './a';\nexport function show(): string { return fmt(1); }\n",
        ),
        (
            "src/via.ts",
            "import shown from './barrel';\nexport function via(): string { return shown(2); }\n",
        ),
        ("src/x.ts", "export function x1(): number { return 1; }\n"),
        ("src/y.ts", "export function y1(): number { return 1; }\n"),
    ]);
    let e = symbol_edges(&db(&index("build", r.path(), &[])));
    // no default yet: the local alias binds the named export
    edge(&e, ("src/use.ts", "show"), "CALLS", "", ("src/a.ts", "fmt"));

    write(
        r.path(),
        "src/a.ts",
        "export function fmt(n: number): string { return String(n); }\nexport default (n: number): string => String(n * 2);\n",
    );
    let (rep, incremental, full) = update_and_build_digests(r.path());
    assert_eq!(rep["mode"], "incremental", "{rep:#}");
    assert_eq!(incremental, full, "a new default export drifted");
    let e = symbol_edges(&db(&rep));
    edge(
        &e,
        ("src/use.ts", "show"),
        "CALLS",
        "",
        ("src/a.ts", "default"),
    );
    let via = edge(
        &e,
        ("src/via.ts", "via"),
        "CALLS",
        "",
        ("src/a.ts", "default"),
    );
    assert_eq!(via.2, "re-export");
}

// A workspace package with no `exports`, `types`, `typings` or `main` maps to its
// directory, as Node falls back to `index.*` there: a root `index.ts` binds; a package
// whose only source is `src/index.ts` is mapped but missing (`unresolved`).
#[test]
fn a_package_without_exports_or_entries_maps_to_its_directory() {
    let r = repo(&[
        (
            "package.json",
            r#"{ "name": "root", "workspaces": ["packages/*"] }"#,
        ),
        ("packages/plain/package.json", r#"{ "name": "plain" }"#),
        (
            "packages/plain/index.ts",
            "export function plainThing(): number { return 1; }\n",
        ),
        ("packages/srconly/package.json", r#"{ "name": "srconly" }"#),
        (
            "packages/srconly/src/index.ts",
            "export function srcThing(): number { return 2; }\n",
        ),
        (
            "app/main.ts",
            "import { plainThing } from 'plain';\nimport { srcThing } from 'srconly';\nexport function run(): number { return plainThing() + srcThing(); }\n",
        ),
    ]);
    let conn = db(&index("build", r.path(), &[]));
    let keys = target_keys(&conn, "app/main.ts");
    assert_eq!(
        keys["plain"],
        (
            Some("packages/plain".to_string()),
            Some("packages/plain/index.ts".to_string())
        )
    );
    assert_eq!(
        keys["srconly"],
        (Some("packages/srconly".to_string()), None)
    );
    edge(
        &symbol_edges(&conn),
        ("app/main.ts", "run"),
        "CALLS",
        "",
        ("packages/plain/index.ts", "plainThing"),
    );
    let d = drops(&conn);
    assert!(
        d.contains_key(&(
            "app/main.ts".to_string(),
            "srcThing".to_string(),
            "unresolved".to_string()
        )),
        "{d:#?}"
    );
}

/// `repo` over owned pairs.
fn repo_owned(files: &[(String, String)]) -> TempDir {
    let refs: Vec<(&str, &str)> = files
        .iter()
        .map(|(a, b)| (a.as_str(), b.as_str()))
        .collect();
    repo(&refs)
}

const ZZ_TSCONFIG: &str = r#"{ "compilerOptions": { "paths": { "@z/*": ["lib/*"] } } }"#;

/// `count` directories of one TS file each (with a `{}` tsconfig when `configs`), then
/// `zz/`, sorting last, whose tsconfig maps `@z/*` for `zz/src/a.ts`.
fn many_dirs_then_zz(count: usize, configs: bool) -> TempDir {
    let mut files: Vec<(String, String)> = Vec::new();
    for i in 0..count {
        files.push((
            format!("d{i:04}/m.ts"),
            format!("export function f{i:04}(): number {{ return {i}; }}\n"),
        ));
        if configs {
            files.push((format!("d{i:04}/tsconfig.json"), "{}\n".to_string()));
        }
    }
    files.push(("zz/tsconfig.json".into(), ZZ_TSCONFIG.into()));
    files.push((
        "zz/lib/b.ts".into(),
        "export function bee(): number { return 1; }\n".into(),
    ));
    files.push((
        "zz/src/a.ts".into(),
        "import { bee } from '@z/b';\nexport function run(): number { return bee(); }\n".into(),
    ));
    repo_owned(&files)
}

/// A content-only edit of `zz/src/a.ts` as a watcher batch names it: the update's
/// report, and whether its digest equals a full build's.
fn batch_edit_of_zz(root: &Path) -> (Value, String, String) {
    write(
        root,
        "zz/src/a.ts",
        "import { bee } from '@z/b';\nexport function run(): number { return bee() + 1; }\n",
    );
    let rep = index("update", root, &["--paths", "zz/src/a.ts"]);
    let incremental = digest(root);
    index("build", root, &[]);
    (rep, incremental, digest(root))
}

// Probes for configs that do not exist cost nothing against the config bound: past 600
// config-less directories, the one tsconfig sorting last still governs its files, in a
// build and in a content-only batch update alike.
#[test]
fn a_nested_config_past_many_config_less_directories_governs() {
    let r = many_dirs_then_zz(600, false);
    let conn = db(&index("build", r.path(), &[]));
    assert_eq!(
        target_keys(&conn, "zz/src/a.ts")["@z/b"],
        (
            Some("zz/lib/b".to_string()),
            Some("zz/lib/b.ts".to_string())
        )
    );
    edge(
        &symbol_edges(&conn),
        ("zz/src/a.ts", "run"),
        "CALLS",
        "",
        ("zz/lib/b.ts", "bee"),
    );
    drop(conn);
    let (rep, incremental, full) = batch_edit_of_zz(r.path());
    assert_eq!(rep["mode"], "incremental", "{rep:#}");
    assert_eq!(incremental, full, "a batch edit drifted from a full build");
}

// Past the config bound a config reads as absent, and which ones are past it follows
// the order they are read in: a content-only batch update reads them in a full build's
// order, so it drops the same ones and equals a full build.
#[test]
fn configs_past_the_bound_drop_alike_in_a_build_and_a_batch_update() {
    let r = many_dirs_then_zz(1030, true);
    let conn = db(&index("build", r.path(), &[]));
    // zz's tsconfig sorts past the bound: `@z/b` is unmapped
    assert_eq!(target_keys(&conn, "zz/src/a.ts")["@z/b"], (None, None));
    drop(conn);
    let (rep, incremental, full) = batch_edit_of_zz(r.path());
    assert_eq!(rep["mode"], "incremental", "{rep:#}");
    assert_eq!(
        incremental, full,
        "a capped batch edit drifted from a full build"
    );
}

// A barrel can forward an export under another name. `export { foo as default } from`
// binds a default import of the barrel to `foo`, and `export { default as makeId } from`
// then `export { makeId } from` hands a default on by name: when the module gains `foo`
// and a default, the importers of those barrels re-resolve though none names `foo` or
// `default`, and the update equals a full build.
#[test]
fn an_export_forwarded_under_another_name_re_resolves_its_importers() {
    let r = repo(&[
        (
            "src/a.ts",
            "export function other(): number { return 0; }\n",
        ),
        ("src/barrel.ts", "export { foo as default } from './a';\n"),
        (
            "src/use.ts",
            "import X from './barrel';\nexport function run(): number { return X(); }\n",
        ),
        ("src/b.ts", "export { default as makeId } from './a';\n"),
        ("src/c.ts", "export { makeId } from './b';\n"),
        (
            "src/d.ts",
            "import { makeId } from './c';\nexport function mk(): number { return makeId(); }\n",
        ),
        ("src/x.ts", "export function x1(): number { return 1; }\n"),
    ]);
    index("build", r.path(), &[]);
    write(
        r.path(),
        "src/a.ts",
        "export function other(): number { return 0; }\nexport function foo(): number { return 1; }\nexport default (): number => 2;\n",
    );
    let (rep, incremental, full) = update_and_build_digests(r.path());
    assert_eq!(rep["mode"], "incremental", "{rep:#}");
    assert_eq!(
        incremental, full,
        "a renamed forward drifted from a full build"
    );
    let e = symbol_edges(&db(&rep));
    edge(&e, ("src/use.ts", "run"), "CALLS", "", ("src/a.ts", "foo"));
    edge(&e, ("src/d.ts", "mk"), "CALLS", "", ("src/a.ts", "default"));
}

// An in-repo package whose `exports` blocks a subpath (`null`) or does not list it is
// still an in-repo package: the import is a broken in-repo one (`unresolved`), keyed by
// the path it names, never a package (`unresolved_module`).
#[test]
fn a_subpath_a_workspace_package_does_not_export_is_unresolved() {
    let r = repo(&[
        (
            "package.json",
            r#"{ "name": "root", "workspaces": ["packages/*"] }"#,
        ),
        (
            "packages/core/package.json",
            r#"{ "name": "@acme/core", "exports": { ".": "./src/index.ts", "./internal/*": null } }"#,
        ),
        (
            "packages/core/src/index.ts",
            "export function coreRun(): number { return 1; }\n",
        ),
        (
            "app/main.ts",
            "import { hidden } from '@acme/core/internal/x';\nimport { other } from '@acme/core/unlisted';\nexport function run(): number { return hidden() + other(); }\n",
        ),
    ]);
    let conn = db(&index("build", r.path(), &[]));
    let keys = target_keys(&conn, "app/main.ts");
    assert_eq!(
        keys["@acme/core/internal/x"],
        (Some("packages/core/internal/x".to_string()), None)
    );
    assert_eq!(
        keys["@acme/core/unlisted"],
        (Some("packages/core/unlisted".to_string()), None)
    );
    let d = drops(&conn);
    for name in ["hidden", "other"] {
        assert!(
            d.contains_key(&(
                "app/main.ts".to_string(),
                name.to_string(),
                "unresolved".to_string()
            )),
            "{name}: {d:#?}"
        );
    }
    assert!(
        !d.keys().any(|(_, _, c)| c == "unresolved_module"),
        "{d:#?}"
    );
}

// A batch naming a JSON file is a config change only when the file is a config's usual
// name or an `extends` target the last run followed: an unrelated JSON edit takes the
// noop path, an edit of `configs/base.json` (extended under its own name) re-keys the
// alias it moves, and the update equals a full build.
#[test]
fn only_config_json_files_trigger_a_config_reread() {
    // `paths` without `baseUrl` are relative to the config declaring them
    let base = |dir: &str| {
        format!("{{ \"compilerOptions\": {{ \"paths\": {{ \"@s/*\": [\"../{dir}/*\"] }} }} }}\n")
    };
    let r = repo(&[
        ("tsconfig.json", r#"{ "extends": "./configs/base" }"#),
        ("configs/base.json", &base("one")),
        ("data/fixture.json", "{ \"a\": 1 }\n"),
        (
            "one/shared.ts",
            "export function shared(): number { return 1; }\n",
        ),
        (
            "two/shared.ts",
            "export function shared(): number { return 2; }\n",
        ),
        (
            "app/main.ts",
            "import { shared } from '@s/shared';\nexport function run(): number { return shared(); }\n",
        ),
    ]);
    let conn = db(&index("build", r.path(), &[]));
    let stored: String = conn
        .query_row(
            "SELECT value FROM meta WHERE key = 'ts_module_triggers'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(stored, "configs/base.json");
    edge(
        &symbol_edges(&conn),
        ("app/main.ts", "run"),
        "CALLS",
        "",
        ("one/shared.ts", "shared"),
    );
    drop(conn);

    write(r.path(), "data/fixture.json", "{ \"a\": 2 }\n");
    let rep = index("update", r.path(), &["--paths", "data/fixture.json"]);
    assert_eq!(rep["mode"], "noop", "{rep:#}");
    assert_eq!(
        rep["counters"]["module_configs_reread"], false,
        "an unrelated JSON file re-read the configs: {:#}",
        rep["counters"]
    );

    write(r.path(), "configs/base.json", &base("two"));
    let rep = index("update", r.path(), &["--paths", "configs/base.json"]);
    assert_eq!(rep["mode"], "incremental", "{rep:#}");
    assert_eq!(
        rep["counters"]["module_configs_reread"], true,
        "{:#}",
        rep["counters"]
    );
    assert_eq!(rep["counters"]["reresolved"], 1, "{:#}", rep["counters"]);
    edge(
        &symbol_edges(&db(&rep)),
        ("app/main.ts", "run"),
        "CALLS",
        "",
        ("two/shared.ts", "shared"),
    );
    let incremental = digest(r.path());
    index("build", r.path(), &[]);
    assert_eq!(incremental, digest(r.path()), "an extends edit drifted");
}

// A config edit that moves a barrel's `export ... from '@alias'` rebinds the files bound
// through that barrel, though none of them is written and none names what moved: a
// named import through a further `export *` barrel, an `export *` forward, and a
// default forwarded by `export { default } from`. A batch naming the tsconfig and a
// listed update re-resolve them, and each equals a full build.
#[test]
fn a_config_edit_re_resolves_the_files_bound_through_a_moved_barrel() {
    let tsconfig = |dir: &str| {
        format!("{{ \"compilerOptions\": {{ \"paths\": {{ \"@s/*\": [\"{dir}/*\"] }} }} }}\n")
    };
    let r = repo(&[
        ("tsconfig.json", &tsconfig("pkg")),
        (
            "pkg/shared.ts",
            "export function shared(): number { return 1; }\n",
        ),
        (
            "alt/shared.ts",
            "export function shared(): number { return 2; }\n",
        ),
        (
            "pkg/stars.ts",
            "export function starred(): number { return 1; }\n",
        ),
        (
            "alt/stars.ts",
            "export function starred(): number { return 2; }\n",
        ),
        (
            "pkg/def.ts",
            "export default function (): number { return 1; }\n",
        ),
        (
            "alt/def.ts",
            "export default function (): number { return 2; }\n",
        ),
        (
            "app/barrel.ts",
            "export { shared } from '@s/shared';\nexport * from '@s/stars';\nexport { default } from '@s/def';\n",
        ),
        ("app/outer.ts", "export * from './barrel';\n"),
        (
            "app/use.ts",
            "import { shared, starred } from './outer';\nimport D from './barrel';\nexport function run(): number { return shared() + starred() + D(); }\n",
        ),
    ]);
    let check = |rep: &Value, dir: &str| {
        let e = symbol_edges(&db(rep));
        for (file, name) in [
            ("shared", "shared"),
            ("stars", "starred"),
            ("def", "default"),
        ] {
            edge(
                &e,
                ("app/use.ts", "run"),
                "CALLS",
                "",
                (&format!("{dir}/{file}.ts"), name),
            );
        }
    };
    check(&index("build", r.path(), &[]), "pkg");

    write(r.path(), "tsconfig.json", &tsconfig("alt"));
    let rep = index("update", r.path(), &["--paths", "tsconfig.json"]);
    assert_eq!(rep["mode"], "incremental", "{rep:#}");
    check(&rep, "alt");
    let incremental = digest(r.path());
    index("build", r.path(), &[]);
    assert_eq!(
        incremental,
        digest(r.path()),
        "a batch config edit under a barrel drifted from a full build"
    );

    write(r.path(), "tsconfig.json", &tsconfig("pkg"));
    let (rep, incremental, full) = update_and_build_digests(r.path());
    assert_eq!(rep["mode"], "incremental", "{rep:#}");
    assert_eq!(
        incremental, full,
        "a listed config edit under a barrel drifted from a full build"
    );
    check(&index("build", r.path(), &[]), "pkg");
}

// A barrel the batch rewrites before the module it forwards (paths sort `src/index.ts`
// before `src/make.ts`) has its import rows unresolved while the batch writes; the
// renamed-forward walk for the module's new default runs again once the imports are
// resolved, so the importer of `makeId` binds to the new default as a full build does.
#[test]
fn a_forward_through_a_barrel_rewritten_in_the_same_batch_re_resolves_its_importers() {
    let r = repo(&[
        (
            "src/index.ts",
            "export { default as makeId } from './make';\nexport function helper(): number { return 1; }\n",
        ),
        (
            "src/make.ts",
            "export function other(): number { return 0; }\n",
        ),
        (
            "app/use.ts",
            "import { makeId } from '../src/index';\nexport function run(): number { return makeId(); }\n",
        ),
    ]);
    index("build", r.path(), &[]);
    write(
        r.path(),
        "src/index.ts",
        "export { default as makeId } from './make';\nexport function helper(): number { return 2; }\n",
    );
    write(
        r.path(),
        "src/make.ts",
        "export function other(): number { return 0; }\nexport default (): number => 2;\n",
    );
    let rep = index(
        "update",
        r.path(),
        &["--paths", "src/index.ts", "src/make.ts"],
    );
    assert_eq!(rep["mode"], "incremental", "{rep:#}");
    edge(
        &symbol_edges(&db(&rep)),
        ("app/use.ts", "run"),
        "CALLS",
        "",
        ("src/make.ts", "default"),
    );
    let incremental = digest(r.path());
    index("build", r.path(), &[]);
    assert_eq!(
        incremental,
        digest(r.path()),
        "a forward through a rewritten barrel drifted from a full build"
    );
}
