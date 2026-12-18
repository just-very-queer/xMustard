//! WS-07 contracts of the code index store, exercised through the real
//! `xmustard-core index build|update|stats` binary against disposable Git repositories.

use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::{Command, Output, Stdio};

use rusqlite::{Connection, OpenFlags};
use serde_json::Value;
use tempfile::TempDir;

mod memprobe;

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
    fs::write(p, content).unwrap();
}

/// Backdate a file's mtime so its stat key is not racy (a file written within the
/// second before a scan is always re-hashed on the next update).
fn backdate(path: &Path) {
    let an_hour_ago = std::time::SystemTime::now() - std::time::Duration::from_secs(3600);
    fs::File::options()
        .write(true)
        .open(path)
        .unwrap()
        .set_modified(an_hour_ago)
        .unwrap();
}

fn repo(files: &[(&str, &str)]) -> TempDir {
    let dir = TempDir::new().unwrap();
    for (rel, content) in files {
        write(dir.path(), rel, content);
        backdate(&dir.path().join(rel));
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    dir
}

fn commit_all(root: &Path) {
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", "edit"]);
}

fn run(args: &[&str]) -> Output {
    Command::new(BIN).args(args).output().unwrap()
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
    ok_json(&run(&args))
}

fn db(report: &Value) -> Connection {
    let path = report["index_path"].as_str().unwrap();
    Connection::open_with_flags(path, OpenFlags::SQLITE_OPEN_READ_ONLY).unwrap()
}

fn digest(root: &Path, extra: &[&str]) -> String {
    let mut args = vec!["--digest"];
    args.extend_from_slice(extra);
    index("stats", root, &args)["content_digest"]
        .as_str()
        .unwrap()
        .to_string()
}

/// (qualified_name, kind) → (uid, container uid, start_line, local) for one file.
type SymbolMap = BTreeMap<(String, String), (String, Option<String>, i64, bool)>;
/// (kind, module, name, alias, resolved path) per import, in source order.
type ImportRow = (
    String,
    String,
    Option<String>,
    Option<String>,
    Option<String>,
);

fn symbols_of(conn: &Connection, path: &str) -> SymbolMap {
    let mut st = conn
        .prepare(
            "SELECT s.qualified_name, s.kind, s.uid, c.uid, s.start_line, s.local
             FROM symbols s JOIN files f ON f.id = s.file_id
             LEFT JOIN symbols c ON c.id = s.container_id WHERE f.path = ?1",
        )
        .unwrap();
    st.query_map([path], |r| {
        Ok((
            (r.get(0)?, r.get(1)?),
            (r.get(2)?, r.get(3)?, r.get(4)?, r.get(5)?),
        ))
    })
    .unwrap()
    .map(Result::unwrap)
    .collect()
}

fn uids(conn: &Connection) -> BTreeSet<String> {
    let mut st = conn.prepare("SELECT uid FROM symbols").unwrap();
    st.query_map([], |r| r.get(0))
        .unwrap()
        .map(Result::unwrap)
        .collect()
}

fn ref_names(conn: &Connection, path: &str) -> BTreeSet<String> {
    let mut st = conn
        .prepare(
            "SELECT n.name FROM refs r JOIN names n ON n.id = r.name_id
             JOIN files f ON f.id = r.file_id WHERE f.path = ?1",
        )
        .unwrap();
    st.query_map([path], |r| r.get(0))
        .unwrap()
        .map(Result::unwrap)
        .collect()
}

fn imports_of(conn: &Connection, path: &str) -> Vec<ImportRow> {
    let mut st = conn
        .prepare(
            "SELECT i.kind, i.module, i.name, i.alias, t.path FROM imports i
             JOIN files f ON f.id = i.file_id LEFT JOIN files t ON t.id = i.resolved_file_id
             WHERE f.path = ?1 ORDER BY i.ord",
        )
        .unwrap();
    st.query_map([path], |r| {
        Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?, r.get(4)?))
    })
    .unwrap()
    .map(Result::unwrap)
    .collect()
}

/// (from, to, kind) → weight for the structure layer.
fn edges(conn: &Connection) -> BTreeMap<(String, String, String), i64> {
    let mut st = conn
        .prepare(
            "SELECT a.path, b.path, e.kind, e.weight FROM edges e
             JOIN files a ON a.id = e.src_file JOIN files b ON b.id = e.dst_file
             WHERE e.layer = 'structure'",
        )
        .unwrap();
    st.query_map([], |r| Ok(((r.get(0)?, r.get(1)?, r.get(2)?), r.get(3)?)))
        .unwrap()
        .map(Result::unwrap)
        .collect()
}

fn has(map: &SymbolMap, q: &str, kind: &str) -> bool {
    map.contains_key(&(q.to_string(), kind.to_string()))
}

fn get<'a>(map: &'a SymbolMap, q: &str, kind: &str) -> &'a (String, Option<String>, i64, bool) {
    map.get(&(q.to_string(), kind.to_string()))
        .unwrap_or_else(|| panic!("missing {kind} {q}: {map:#?}"))
}

const RUST_FIXTURE: &str = r#"//! Shapes.
pub mod geometry {
    pub struct Point {
        pub x: f64,
        pub y: f64,
    }

    impl Point {
        pub fn new(x: f64, y: f64) -> Self {
            Point { x, y }
        }

        pub fn norm(&self) -> f64 {
            let sq = |v: f64| v * v;
            (sq(self.x) + sq(self.y)).sqrt()
        }
    }

    pub mod inner {
        pub fn helper_inner() -> u32 {
            1
        }
    }
}

pub trait Area {
    fn area(&self) -> f64;
}

impl Area for geometry::Point {
    fn area(&self) -> f64 {
        0.0
    }
}

pub use geometry::inner::helper_inner;

pub enum Shape {
    Circle(f64),
    Square { side: f64 },
}
"#;

const GO_FIXTURE: &str = r#"package server

import (
	"fmt"
	h "net/http"
)

// Server handles requests.
type Server struct {
	Addr string
	mux  *h.ServeMux
}

type Handler interface {
	Serve(name string) error
}

func (s *Server) Start(port int) error {
	logf := func(msg string) { fmt.Println(msg) }
	logf("start")
	return nil
}

func NewServer(addr string) *Server { return &Server{Addr: addr} }
"#;

const TS_FIXTURE: &str = r#"import { Base } from './base';
export { helper as aliasHelper } from './util';
export * from './types';

export namespace Outer {
  export class Inner {
    method(): number {
      return 1;
    }
  }
}

export class Widget extends Base {
  private count = 0;
  render(a: string): string;
  render(a: number): string;
  render(a: any): string {
    const format = (v: unknown) => String(v);
    return format(a);
  }
  handle = () => {
    this.count += 1;
  };
}

export const makeWidget = (): Widget => new Widget();
"#;

const TSX_FIXTURE: &str = r#"import React from 'react';

export function View(props: { title: string }) {
  const onClick = () => console.log(props.title);
  return <button onClick={onClick}>{props.title}</button>;
}
"#;

const JSX_FIXTURE: &str = r#"const helpers = require('./util');

class Legacy extends React.Component {
  static defaultProps = {};
  render() {
    return <div>{helpers.helper(this.props)}</div>;
  }
}

module.exports = { Legacy };
"#;

const JS_FIXTURE: &str = r#"export function helper(x) {
  return x * 2;
}

export const api = {
  fetchAll() {
    return [];
  },
  name: 'api',
};
"#;

#[test]
fn extraction_fixtures_cover_nesting_impls_methods_closures_and_reexports() {
    let r = repo(&[
        ("src/shapes.rs", RUST_FIXTURE),
        ("server/server.go", GO_FIXTURE),
        ("web/widget.ts", TS_FIXTURE),
        ("web/base.ts", "export class Base {}\n"),
        ("web/types.ts", "export type Id = string;\n"),
        ("web/view.tsx", TSX_FIXTURE),
        ("web/legacy.jsx", JSX_FIXTURE),
        ("web/util.js", JS_FIXTURE),
    ]);
    let rep = index("build", r.path(), &[]);
    assert_eq!(rep["mode"], "full");
    assert_eq!(rep["coverage"]["eligible_files"], 8);
    assert_eq!(rep["coverage"]["indexed_files"], 8);
    assert_eq!(rep["coverage"]["extraction"]["tree_sitter"], 8);
    assert_eq!(rep["coverage"]["complete"], true, "{rep:#}");
    let conn = db(&rep);

    // ---- Rust: modules, impl blocks, trait impls, methods, closures, re-exports ----
    let rs = symbols_of(&conn, "src/shapes.rs");
    for (q, k) in [
        ("geometry", "Module"),
        ("geometry.Point", "Struct"),
        ("geometry.Point.x", "Property"),
        ("geometry.Point", "Impl"),
        ("geometry.inner", "Module"),
        ("Area", "Trait"),
        ("Area.area", "Method"),
        ("Point", "Impl"),
        ("Point.area", "Method"),
        ("Shape", "Enum"),
        ("Shape.Circle", "EnumMember"),
    ] {
        assert!(has(&rs, q, k), "rust missing {k} {q}: {rs:#?}");
    }
    let new = get(&rs, "geometry.Point.new", "Method");
    assert_eq!(new.0, "Method:src/shapes.rs:geometry.Point.new#2");
    assert_eq!(new.1.as_deref(), Some("Impl:src/shapes.rs:geometry.Point"));
    let sq = get(&rs, "geometry.Point.norm.sq", "Function");
    assert_eq!(sq.0, "Function:src/shapes.rs:geometry.Point.norm.sq#1");
    assert_eq!(
        sq.1.as_deref(),
        Some("Method:src/shapes.rs:geometry.Point.norm#0")
    );
    assert!(sq.3, "closure inside a method is local");
    let hi = get(&rs, "geometry.inner.helper_inner", "Function");
    assert_eq!(hi.1.as_deref(), Some("Module:src/shapes.rs:geometry.inner"));
    let rs_imports = imports_of(&conn, "src/shapes.rs");
    assert!(
        rs_imports.contains(&(
            "reexport".into(),
            "geometry::inner".into(),
            Some("helper_inner".into()),
            None,
            None
        )),
        "{rs_imports:?}"
    );

    // ---- Go: receiver methods attach to their type, closures, interface methods ----
    let go = symbols_of(&conn, "server/server.go");
    let server = get(&go, "Server", "Struct");
    assert_eq!(server.2, 8, "doc comment line starts the struct");
    let start = get(&go, "Server.Start", "Method");
    assert_eq!(start.0, "Method:server/server.go:Server.Start#1");
    assert_eq!(start.1.as_deref(), Some("Struct:server/server.go:Server"));
    let logf = get(&go, "Server.Start.logf", "Function");
    assert!(logf.3);
    assert!(has(&go, "Server.Addr", "Property"));
    assert!(has(&go, "Handler.Serve", "Method"));
    assert_eq!(
        get(&go, "NewServer", "Function").0,
        "Function:server/server.go:NewServer#1"
    );
    let go_imports = imports_of(&conn, "server/server.go");
    assert_eq!(go_imports.len(), 2);
    assert_eq!(go_imports[1].1, "net/http");
    assert_eq!(go_imports[1].3.as_deref(), Some("h"));

    // ---- TypeScript: nested namespace/class, overloads, closures, class fields ----
    let ts = symbols_of(&conn, "web/widget.ts");
    let inner = get(&ts, "Outer.Inner.method", "Method");
    assert_eq!(inner.1.as_deref(), Some("Class:web/widget.ts:Outer.Inner"));
    assert!(has(&ts, "Outer", "Namespace"));
    let renders: BTreeSet<String> = {
        let mut st = conn
            .prepare("SELECT uid FROM symbols WHERE qualified_name = 'Widget.render'")
            .unwrap();
        st.query_map([], |r| r.get(0))
            .unwrap()
            .map(Result::unwrap)
            .collect()
    };
    assert_eq!(
        renders.len(),
        3,
        "three distinct overload UIDs: {renders:?}"
    );
    assert!(
        renders
            .iter()
            .all(|u| u.starts_with("Method:web/widget.ts:Widget.render#1~"))
    );
    let fmt = get(&ts, "Widget.render.format", "Function");
    assert!(fmt.3 && fmt.0.ends_with("#1"));
    assert!(has(&ts, "Widget.handle", "Method"));
    assert!(has(&ts, "Widget.count", "Property"));
    assert_eq!(
        get(&ts, "makeWidget", "Function").0,
        "Function:web/widget.ts:makeWidget#0"
    );
    let ts_imports = imports_of(&conn, "web/widget.ts");
    assert_eq!(
        ts_imports,
        vec![
            (
                "import".into(),
                "./base".into(),
                Some("Base".into()),
                None,
                Some("web/base.ts".into())
            ),
            (
                "reexport".into(),
                "./util".into(),
                Some("helper".into()),
                Some("aliasHelper".into()),
                Some("web/util.js".into())
            ),
            (
                "reexport_all".into(),
                "./types".into(),
                Some("*".into()),
                None,
                Some("web/types.ts".into())
            ),
        ]
    );
    let exported: bool = conn
        .query_row(
            "SELECT exported FROM symbols WHERE uid = 'Function:web/widget.ts:makeWidget#0'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert!(exported);

    // ---- TSX / JSX / JS ----
    let tsx = symbols_of(&conn, "web/view.tsx");
    assert!(has(&tsx, "View", "Function"));
    assert!(get(&tsx, "View.onClick", "Function").3);
    let jsx = symbols_of(&conn, "web/legacy.jsx");
    assert!(has(&jsx, "Legacy", "Class"));
    assert!(has(&jsx, "Legacy.render", "Method"));
    assert!(has(&jsx, "Legacy.defaultProps", "Property"));
    assert_eq!(
        imports_of(&conn, "web/legacy.jsx")[0],
        (
            "require".into(),
            "./util".into(),
            None,
            None,
            Some("web/util.js".into())
        )
    );
    let js = symbols_of(&conn, "web/util.js");
    assert!(has(&js, "helper", "Function"));
    assert_eq!(
        get(&js, "api.fetchAll", "Method").1.as_deref(),
        Some("Const:web/util.js:api")
    );

    // ---- lexical edges: relative imports, inheritance, calls ----
    let e = edges(&conn);
    assert!(
        e.contains_key(&(
            "web/widget.ts".into(),
            "web/base.ts".into(),
            "imports".into()
        )),
        "{e:#?}"
    );
    assert!(
        e.contains_key(&(
            "web/widget.ts".into(),
            "web/base.ts".into(),
            "inherits".into()
        )),
        "{e:#?}"
    );
    assert!(
        e.contains_key(&(
            "web/legacy.jsx".into(),
            "web/util.js".into(),
            "calls".into()
        )),
        "{e:#?}"
    );
    let prov: String = conn
        .query_row(
            "SELECT DISTINCT provenance FROM edges WHERE layer != 'symbol'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(prov, "lexical");
}

#[test]
fn uids_are_stable_across_unrelated_edits_and_overloads_get_suffixes() {
    let v1 = "export function alpha(a: number): number {\n  return a;\n}\n\
              export function over(a: string): void;\n\
              export function over(a: number): void;\n\
              export function over(a: any): void {}\n\
              export class K {\n  m(): void {}\n}\n";
    let r = repo(&[
        ("a.ts", v1),
        ("b.go", "package b\n\nfunc Beta(x int) int { return x }\n"),
    ]);
    let first = uids(&db(&index("build", r.path(), &[])));
    let overloads: Vec<&String> = first.iter().filter(|u| u.contains(":over#1")).collect();
    assert_eq!(overloads.len(), 3);
    assert!(overloads.iter().all(|u| u.contains("#1~")), "{overloads:?}");
    assert_eq!(overloads.iter().collect::<BTreeSet<_>>().len(), 3);
    assert!(
        first.contains("Function:a.ts:alpha#1"),
        "no suffix without a collision"
    );

    // unrelated edits: a new function above, a changed body, shifted lines.
    let v2 = format!(
        "export function inserted(): void {{}}\n\n{}",
        v1.replace("return a;", "return a + 1;")
    );
    write(r.path(), "a.ts", &v2);
    write(
        r.path(),
        "b.go",
        "package b\n\n// Beta doubles.\nfunc Beta(x int) int { return x * 2 }\n",
    );
    let rep = index("update", r.path(), &[]);
    assert_eq!(rep["mode"], "incremental");
    let second = uids(&db(&rep));
    assert!(
        first.is_subset(&second),
        "old UIDs changed: {:?}",
        first.difference(&second)
    );
    assert_eq!(
        second.difference(&first).cloned().collect::<Vec<_>>(),
        vec!["Function:a.ts:inserted#0".to_string()]
    );
}

#[test]
fn strings_and_comments_produce_no_references_or_edges() {
    let r = repo(&[
        (
            "b.ts",
            "export function ghostHelper(): number {\n  return 1;\n}\n",
        ),
        (
            "a.ts",
            "// ghostHelper is only mentioned in this comment\n\
             const msg = \"call ghostHelper later\";\n\
             /* block: ghostHelper */\n\
             export function other(): string {\n  return `template ghostHelper ${msg}`;\n}\n",
        ),
        (
            "c.ts",
            "import { ghostHelper } from './b';\nexport const v = ghostHelper();\n",
        ),
        (
            "g.go",
            "package g\n\n// UsesGhost mentions GhostThing\nfunc UsesGhost() string { return \"GhostThing\" }\n",
        ),
        ("t.go", "package g\n\ntype GhostThing struct{}\n"),
    ]);
    let rep = index("build", r.path(), &[]);
    let conn = db(&rep);
    let a_refs = ref_names(&conn, "a.ts");
    assert!(
        !a_refs.contains("ghostHelper"),
        "comment/string words became references: {a_refs:?}"
    );
    assert!(
        a_refs.contains("msg"),
        "template substitutions are code: {a_refs:?}"
    );
    assert!(!ref_names(&conn, "g.go").contains("GhostThing"));
    let e = edges(&conn);
    assert!(
        !e.keys().any(|(from, _, _)| from == "a.ts"),
        "false lexical edge: {e:#?}"
    );
    assert!(
        !e.keys().any(|(from, to, _)| from == "g.go" && to == "t.go"),
        "{e:#?}"
    );
    assert!(
        e.contains_key(&("c.ts".into(), "b.ts".into(), "calls".into())),
        "{e:#?}"
    );
    assert!(
        e.contains_key(&("c.ts".into(), "b.ts".into(), "imports".into())),
        "{e:#?}"
    );

    // the legacy lexical graph does create the false edges this index removes.
    let legacy = xmustard_core::symbolgraph::build_symbol_graph(r.path(), "ws");
    assert!(
        legacy
            .edges
            .iter()
            .any(|e| e.from_path == "a.ts" && e.to_path == "b.ts"),
        "legacy regression fixture no longer shows the false edge"
    );
}

#[test]
fn lexical_edges_match_the_legacy_graph_without_comments_or_strings() {
    let r = repo(&[
        (
            "core.rs",
            "pub fn compute_widget() -> i32 { 1 }\npub trait Renderable {}\npub struct Gadget {}\n",
        ),
        (
            "app.rs",
            "use crate::core::compute_widget;\nstruct Wrap {}\nimpl Renderable for Wrap {}\nfn run() -> i32 { let _g = Gadget {}; compute_widget() }\n",
        ),
        ("core_test.rs", "fn check() { let _ = compute_widget(); }\n"),
        (
            "web/a.ts",
            "import { make } from './b';\nexport function useMake() { if (make()) { return 1; } return 0; }\n",
        ),
        (
            "web/b.ts",
            "export function make(): boolean { return true; }\n",
        ),
    ]);
    let conn = db(&index("build", r.path(), &[]));
    let ours = edges(&conn);
    let legacy = xmustard_core::symbolgraph::build_symbol_graph(r.path(), "ws");
    let theirs: BTreeMap<(String, String, String), i64> = legacy
        .edges
        .iter()
        .map(|e| {
            (
                (e.from_path.clone(), e.to_path.clone(), e.kind.clone()),
                e.weight as i64,
            )
        })
        .collect();
    assert_eq!(ours, theirs);
    let flows: BTreeSet<(String, String, String)> = {
        let mut st = conn
            .prepare(
                "SELECT a.path, b.path, e.kind FROM edges e JOIN files a ON a.id = e.src_file
                 JOIN files b ON b.id = e.dst_file WHERE e.layer = 'flow'",
            )
            .unwrap();
        st.query_map([], |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)))
            .unwrap()
            .map(Result::unwrap)
            .collect()
    };
    let legacy_flows: BTreeSet<(String, String, String)> = legacy
        .flow_edges
        .iter()
        .map(|e| (e.from_path.clone(), e.to_path.clone(), e.kind.clone()))
        .collect();
    assert_eq!(flows, legacy_flows);
}

fn many_files(n: usize) -> Vec<(String, String)> {
    (0..n)
        .map(|i| {
            (
                format!("pkg/m{i:03}.ts"),
                format!(
                    "import {{ shared }} from './shared';\nexport function fn{i:03}Worker(): number {{\n  return shared() + {i};\n}}\n"
                ),
            )
        })
        .chain(std::iter::once((
            "pkg/shared.ts".to_string(),
            "export function shared(): number { return 1; }\n".to_string(),
        )))
        .collect()
}

fn repo_owned(files: &[(String, String)]) -> TempDir {
    let refs: Vec<(&str, &str)> = files
        .iter()
        .map(|(a, b)| (a.as_str(), b.as_str()))
        .collect();
    repo(&refs)
}

#[test]
fn incremental_update_touches_only_changed_files() {
    let r = repo_owned(&many_files(20));
    let full = index("build", r.path(), &[]);
    assert_eq!(full["counters"]["reparsed"], 21);

    let noop = index("update", r.path(), &[]);
    assert_eq!(noop["mode"], "noop");
    assert_eq!(noop["counters"]["reparsed"], 0);
    assert_eq!(noop["counters"]["unchanged"], 21);
    assert_eq!(
        noop["counters"]["bytes_read"], 0,
        "unchanged stat keys skip the read"
    );

    // touched but identical: hashed once, then its refreshed stat key skips the read
    let touched = r.path().join("pkg/m003.ts");
    fs::write(&touched, fs::read(&touched).unwrap()).unwrap();
    backdate(&touched);
    let t1 = index("update", r.path(), &[]);
    assert_eq!(t1["mode"], "noop");
    assert!(t1["counters"]["bytes_read"].as_u64().unwrap() > 0);
    let t2 = index("update", r.path(), &[]);
    assert_eq!(t2["counters"]["bytes_read"], 0);

    // a body edit: only that file is reparsed and re-resolved.
    write(
        r.path(),
        "pkg/m007.ts",
        "import { shared } from './shared';\nexport function fn007Worker(): number {\n  return shared() * 7;\n}\n",
    );
    let up = index("update", r.path(), &[]);
    assert_eq!(up["mode"], "incremental");
    assert_eq!(up["counters"]["reparsed"], 1);
    assert_eq!(up["counters"]["written"], 1);
    assert_eq!(up["counters"]["unchanged"], 20);
    assert_eq!(up["counters"]["reresolved"], 1);

    // a rename of an exported function re-resolves only the files that name it.
    write(
        r.path(),
        "pkg/shared.ts",
        "export function sharedRenamed(): number { return 1; }\n",
    );
    let up2 = index("update", r.path(), &["--paths", "pkg/shared.ts"]);
    assert_eq!(up2["counters"]["files_scanned"], 1);
    assert_eq!(up2["counters"]["reparsed"], 1);
    // shared.ts itself plus the 20 importers that mention `shared`.
    assert_eq!(up2["counters"]["reresolved"], 21);
    let conn = db(&up2);
    // the fact cache keeps every live file's facts after the update's GC.
    let cached: i64 = conn
        .query_row("SELECT count(*) FROM fact_cache", [], |r| r.get(0))
        .unwrap();
    assert!(cached >= 21, "live facts were collected: {cached}");
    let calls: i64 = conn
        .query_row("SELECT count(*) FROM edges WHERE kind = 'calls'", [], |r| {
            r.get(0)
        })
        .unwrap();
    assert_eq!(calls, 0, "edges to the removed name are gone");
    assert_eq!(digest(r.path(), &[]), {
        let other = TempDir::new().unwrap();
        let dir = other.path().join("idx");
        index("build", r.path(), &["--index-dir", dir.to_str().unwrap()]);
        digest(r.path(), &["--index-dir", dir.to_str().unwrap()])
    });
}

#[test]
fn delete_rename_and_create_sequences_match_a_full_build() {
    let r = repo(&[
        (
            "src/lib.rs",
            "pub fn compute_total(x: i32) -> i32 { x }\npub struct Ledger {}\n",
        ),
        ("src/use_total.rs", "fn go() -> i32 { compute_total(1) }\n"),
        (
            "src/old_name.rs",
            "pub fn legacy_entry() { let _l = Ledger {}; }\n",
        ),
        ("src/gone.rs", "pub fn deleted_symbol() {}\n"),
        (
            "src/caller.rs",
            "fn c() { deleted_symbol(); legacy_entry(); }\n",
        ),
        (
            "web/index.ts",
            "import { later } from './later';\nexport const x = later;\n",
        ),
    ]);
    index("build", r.path(), &[]);
    let fresh_digest = |root: &Path| {
        let other = TempDir::new().unwrap();
        let dir = other.path().join("idx");
        let d = dir.to_str().unwrap().to_string();
        index("build", root, &["--index-dir", &d, "--no-cache"]);
        digest(root, &["--index-dir", &d])
    };

    // delete + rename (content unchanged) + create + dirty edit, all uncommitted
    fs::remove_file(r.path().join("src/gone.rs")).unwrap();
    git(r.path(), &["mv", "src/old_name.rs", "src/new_name.rs"]);
    write(r.path(), "web/later.ts", "export const later = 1;\n");
    write(
        r.path(),
        "src/lib.rs",
        "pub fn compute_total(x: i32) -> i32 { x + 1 }\npub struct Ledger {}\n",
    );
    let up = index("update", r.path(), &[]);
    assert_eq!(up["mode"], "incremental", "{up:#}");
    assert_eq!(
        up["counters"]["deleted"], 2,
        "gone.rs and the old rename path"
    );
    assert!(
        up["counters"]["reused_from_cache"].as_u64().unwrap() >= 1,
        "rename reuses facts: {up:#}"
    );
    assert_eq!(
        up["counters"]["reparsed"], 1,
        "only lib.rs is parsed: {up:#}"
    );
    assert_eq!(digest(r.path(), &[]), fresh_digest(r.path()));

    // a created file resolves a previously dangling relative import
    git(r.path(), &["add", "-A"]);
    let up = index("update", r.path(), &[]);
    assert_eq!(up["mode"], "incremental");
    let conn = db(&up);
    let resolved: Option<String> = conn
        .query_row(
            "SELECT t.path FROM imports i JOIN files f ON f.id = i.file_id
             LEFT JOIN files t ON t.id = i.resolved_file_id WHERE f.path = 'web/index.ts'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(resolved.as_deref(), Some("web/later.ts"));
    assert!(edges(&conn).contains_key(&(
        "web/index.ts".into(),
        "web/later.ts".into(),
        "imports".into()
    )));
    assert_eq!(digest(r.path(), &[]), fresh_digest(r.path()));

    // commit, then delete the importer target again, announced as a watcher batch
    commit_all(r.path());
    fs::remove_file(r.path().join("web/later.ts")).unwrap();
    let up = index("update", r.path(), &["--paths", "web/later.ts"]);
    assert_eq!(up["counters"]["deleted"], 1);
    assert_eq!(up["counters"]["files_scanned"], 0);
    assert_eq!(digest(r.path(), &[]), fresh_digest(r.path()));

    // reverting to a previously indexed version is served from the fact cache
    git(r.path(), &["checkout", "--", "web/later.ts"]);
    let up = index("update", r.path(), &[]);
    assert_eq!(up["counters"]["reused_from_cache"], 1, "{up:#}");
    assert_eq!(up["counters"]["reparsed"], 0);
}

/// Files with a symbol-layer `IMPORTS` edge to `to`.
fn import_edges_into(conn: &Connection, to: &str) -> BTreeSet<String> {
    let mut st = conn
        .prepare(
            "SELECT DISTINCT a.path FROM edges e JOIN files a ON a.id = e.src_file
             JOIN files b ON b.id = e.dst_file
             WHERE e.kind = 'IMPORTS' AND e.layer = 'symbol' AND b.path = ?1",
        )
        .unwrap();
    st.query_map([to], |r| r.get(0))
        .unwrap()
        .map(Result::unwrap)
        .collect()
}

/// EVAL-ROT regression (shrunk: `(add, exact, 0x9f892e7e0289c28d)`, one step, replayed in
/// `index_fidelity::shrunk_sequences_replay_equal_to_a_rebuild`). A Go import links its
/// importer to every file of the package, so a file added to an imported package must
/// re-resolve the package's importers; the update left them linked to the old files.
#[test]
fn a_go_file_added_to_an_imported_package_links_its_importers() {
    let r = repo(&[
        ("go.mod", "module example.com/fid\n\ngo 1.22\n"),
        (
            "util/math.go",
            "package util\n\n// Clamp keeps n non-negative.\nfunc Clamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n",
        ),
        (
            "main.go",
            "package main\n\nimport \"example.com/fid/util\"\n\nfunc main() {\n\t_ = util.Clamp(1)\n}\n",
        ),
    ]);
    index("build", r.path(), &[]);
    // a plain update, then a watcher batch naming the new file
    for (file, args) in [
        ("util/gen.go", &[][..]),
        ("util/gen2.go", &["--paths", "util/gen2.go"][..]),
    ] {
        write(
            r.path(),
            file,
            "package util\n\nfunc gen() int {\n\treturn Clamp(2)\n}\n",
        );
        git(r.path(), &["add", file]);
        let up = index("update", r.path(), args);
        assert_eq!(up["mode"], "incremental", "{file}: {up:#}");
        let importers = import_edges_into(&db(&up), file);
        assert!(importers.contains("main.go"), "{file}: {importers:?}");
        assert_eq!(digest(r.path(), &[]), fresh_digest(r.path(), &[]), "{file}");
    }
}

/// EVAL-ROT regression (shrunk: `(java_package_move, exact, 0xda8036a85b7c95db)`,
/// `(java_package_move, partial, 0x399128000462deff)`, replayed in `index_fidelity`):
/// an import of a class its package does not hold (`import com.fid.Config;`) links the
/// importer to every file of the package `com.fid`, so a class moved into that package
/// must re-resolve the importer; the update left it linked to the old files only.
#[test]
fn a_java_class_moved_into_an_imported_package_links_its_importers() {
    let j = "src/main/java/com/fid";
    let (app, summary, math) = (
        format!("{j}/App.java"),
        format!("{j}/report/Summary.java"),
        format!("{j}/util/MathUtil.java"),
    );
    let r = repo(&[
        (
            app.as_str(),
            "package com.fid;\n\npublic class App {\n    public static void main(String[] args) {\n    }\n}\n",
        ),
        (
            summary.as_str(),
            "package com.fid.report;\n\nimport com.fid.Config;\n\npublic class Summary {\n    public static String of() {\n        return \"ok\";\n    }\n}\n",
        ),
        (
            math.as_str(),
            "package com.fid.util;\n\npublic class MathUtil {\n    public static long clamp(long n) {\n        return n < 0 ? 0 : n;\n    }\n}\n",
        ),
    ]);
    index("build", r.path(), &[]);
    let (from, to) = (math, format!("{j}/MathUtil.java"));
    git(r.path(), &["mv", &from, &to]);
    let moved = fs::read_to_string(r.path().join(&to))
        .unwrap()
        .replace("package com.fid.util;", "package com.fid;");
    write(r.path(), &to, &moved);
    let up = index("update", r.path(), &["--paths", &from, &to]);
    assert_eq!(up["mode"], "incremental", "{up:#}");
    let importers = import_edges_into(&db(&up), &to);
    assert!(importers.contains(&summary), "{importers:?}");
    assert_eq!(digest(r.path(), &[]), fresh_digest(r.path(), &[]));
}

/// EVAL-ROT regression (found by `delete` with a partial batch: seed 0x2, step 343; the
/// shrinker's 180 s budget left 20 steps, so this is the bug reduced by hand). An
/// `__init__.py` makes its directory a package, and a package file's absolute imports
/// are looked up from the package root rather than from the file's ancestors, so
/// removing one changes how every file below it resolves; the update re-resolved none
/// of them.
#[test]
fn removing_an_init_py_re_resolves_the_files_below_it() {
    let r = repo(&[
        ("py/base.py", "def helper():\n    return 1\n"),
        ("py/app/helpers/__init__.py", ""),
        (
            "py/app/helpers/gen.py",
            "from base import helper\n\n\ndef gen():\n    return helper()\n",
        ),
    ]);
    index("build", r.path(), &[]);
    fs::remove_file(r.path().join("py/app/helpers/__init__.py")).unwrap();
    let up = index(
        "update",
        r.path(),
        &["--paths", "py/app/helpers/__init__.py"],
    );
    assert_eq!(up["mode"], "incremental", "{up:#}");
    assert_eq!(digest(r.path(), &[]), fresh_digest(r.path(), &[]));
    // and back: the file is a package member again
    git(r.path(), &["checkout", "--", "py/app/helpers/__init__.py"]);
    index("update", r.path(), &[]);
    assert_eq!(digest(r.path(), &[]), fresh_digest(r.path(), &[]));
}

/// EVAL-ROT review regression: a repository-root `__init__.py` is what a root file's
/// `from . import x` (and a subdirectory file's `from .. import x`) resolves through, so
/// adding or removing it must re-resolve those files, though its directory is the empty
/// path.
#[test]
fn adding_or_removing_a_root_init_py_re_resolves_relative_importers() {
    let r = repo(&[
        ("x.py", "def go():\n    return 1\n"),
        (
            "a.py",
            "from . import x\n\n\ndef run():\n    return x.go()\n",
        ),
        (
            "sub/b.py",
            "from .. import x\n\n\ndef walk():\n    return x.go()\n",
        ),
    ]);
    index("build", r.path(), &[]);
    let before = digest(r.path(), &[]);
    // a watcher batch naming the file, then a plain update for the removal
    write(r.path(), "__init__.py", "");
    git(r.path(), &["add", "__init__.py"]);
    let up = index("update", r.path(), &["--paths", "__init__.py"]);
    assert_eq!(up["mode"], "incremental", "{up:#}");
    let added = digest(r.path(), &[]);
    assert_eq!(added, fresh_digest(r.path(), &[]), "added");
    assert_ne!(
        added, before,
        "the root package changes how the imports resolve"
    );
    fs::remove_file(r.path().join("__init__.py")).unwrap();
    git(r.path(), &["add", "-A"]);
    let up = index("update", r.path(), &[]);
    assert_eq!(up["mode"], "incremental", "{up:#}");
    assert_eq!(
        digest(r.path(), &[]),
        fresh_digest(r.path(), &[]),
        "removed"
    );
}

/// EVAL-ROT regression (found by a same-size edit that renamed a Go type in a survey
/// run; reduced by hand, as seed 0x2 does not reach it in 400 steps). Renaming a
/// type whose methods stay put leaves `l.Add()` in another file without a receiver type
/// (`NewLedger` still returns `*Ledger`), though that file names neither the type nor
/// anything that changed; the update kept its old call edge.
#[test]
fn renaming_a_type_re_resolves_calls_typed_through_it() {
    let r = repo(&[
        ("go.mod", "module example.com/fid\n\ngo 1.22\n"),
        (
            "ledger/ledger.go",
            "package ledger\n\ntype Ledger struct{}\n\nfunc NewLedger() *Ledger {\n\treturn &Ledger{}\n}\n\nfunc (l *Ledger) Add(n int) {}\n",
        ),
        (
            "main.go",
            "package main\n\nimport \"example.com/fid/ledger\"\n\nfunc main() {\n\tl := ledger.NewLedger()\n\tl.Add(1)\n}\n",
        ),
    ]);
    index("build", r.path(), &[]);
    let text = fs::read_to_string(r.path().join("ledger/ledger.go")).unwrap();
    write(
        r.path(),
        "ledger/ledger.go",
        &text.replace("type Ledger struct", "type LedgEr struct"),
    );
    let up = index("update", r.path(), &[]);
    assert_eq!(up["mode"], "incremental", "{up:#}");
    assert_eq!(digest(r.path(), &[]), fresh_digest(r.path(), &[]));
}

/// EVAL-ROT review regression: a Go package is named by its import path, and a package
/// at a module root by the module path itself, whose last element need not be the
/// directory's name (`svc/` is `example.com/tools`, the repo root `.../widget`). A file
/// added to or removed from such a package must re-link the package's importers.
#[test]
fn a_go_file_added_to_a_module_root_package_links_its_importers() {
    for (gomod, module, pkg) in [
        ("go.mod", "github.com/acme/widget", ""),
        ("svc/go.mod", "example.com/tools", "svc/"),
    ] {
        let name = module.rsplit('/').next().unwrap();
        let lib = format!("{pkg}lib.go");
        let main = format!("{pkg}cmd/w/main.go");
        let r = repo_owned(&[
            (gomod.to_string(), format!("module {module}\n\ngo 1.22\n")),
            (
                lib.clone(),
                format!("package {name}\n\nfunc Hello() int {{\n\treturn 1\n}}\n"),
            ),
            (
                main.clone(),
                format!(
                    "package main\n\nimport \"{module}\"\n\nfunc main() {{\n\t_ = {name}.Hello()\n}}\n"
                ),
            ),
        ]);
        index("build", r.path(), &[]);
        assert!(
            import_edges_into(&db(&index("stats", r.path(), &[])), &lib).contains(&main),
            "{module}: the fixture's import resolves"
        );
        let extra = format!("{pkg}extra.go");
        let extra2 = format!("{pkg}extra2.go");
        // a plain update, then a watcher batch naming the new file
        for (file, args) in [
            (extra.as_str(), vec![]),
            (extra2.as_str(), vec!["--paths", extra2.as_str()]),
        ] {
            write(
                r.path(),
                file,
                &format!("package {name}\n\nfunc gen() int {{\n\treturn Hello()\n}}\n"),
            );
            git(r.path(), &["add", file]);
            let up = index("update", r.path(), &args);
            assert_eq!(up["mode"], "incremental", "{module} {file}: {up:#}");
            let importers = import_edges_into(&db(&up), file);
            assert!(importers.contains(&main), "{module} {file}: {importers:?}");
            assert_eq!(
                digest(r.path(), &[]),
                fresh_digest(r.path(), &[]),
                "{module} {file}"
            );
        }
    }
}

/// EVAL-ROT review regression: a module named as the first segment of an import's
/// module. `import app.util` binds `app`, so a `py/app.py` added beside the package
/// `py/app/` (which it shadows for this resolver) changes what `app.setup()` calls in a
/// file whose only import row is `app.util`; the update must re-resolve that file.
#[test]
fn a_module_shadowing_the_first_segment_of_an_import_re_resolves_its_importers() {
    let r = repo(&[
        ("py/app/__init__.py", "def setup():\n    return 1\n"),
        ("py/app/util.py", "def fmt():\n    return 2\n"),
        (
            "py/main.py",
            "import app.util\n\n\ndef run():\n    return app.setup()\n",
        ),
    ]);
    index("build", r.path(), &[]);
    write(r.path(), "py/app.py", "def other():\n    return 3\n");
    git(r.path(), &["add", "py/app.py"]);
    let up = index("update", r.path(), &["--paths", "py/app.py"]);
    assert_eq!(up["mode"], "incremental", "{up:#}");
    assert_eq!(digest(r.path(), &[]), fresh_digest(r.path(), &[]));
    // and back
    fs::remove_file(r.path().join("py/app.py")).unwrap();
    git(r.path(), &["add", "-A"]);
    let up = index("update", r.path(), &["--paths", "py/app.py"]);
    assert_eq!(up["mode"], "incremental", "{up:#}");
    assert_eq!(digest(r.path(), &[]), fresh_digest(r.path(), &[]));
}

/// EVAL-ROT review regression: whether `__init__.py` exists decides the package root
/// of the files below it, but its content does not, so an edit to its imports (a Python
/// import counts as a re-export) re-resolves the file and its importers, not every file
/// of the package.
#[test]
fn editing_an_init_py_does_not_re_resolve_the_files_below_it() {
    let mut files: Vec<(String, String)> = vec![
        ("py/base.py".into(), "def helper():\n    return 1\n".into()),
        ("py/pkg/__init__.py".into(), "import os\n".into()),
    ];
    for i in 0..5 {
        files.push((
            format!("py/pkg/m{i}.py"),
            format!("from base import helper\n\n\ndef f{i}():\n    return helper()\n"),
        ));
    }
    let r = repo_owned(&files);
    index("build", r.path(), &[]);
    write(r.path(), "py/pkg/__init__.py", "import os\nimport sys\n");
    let up = index("update", r.path(), &["--paths", "py/pkg/__init__.py"]);
    assert_eq!(up["mode"], "incremental", "{up:#}");
    assert_eq!(up["counters"]["reresolved"], 1, "{:#}", up["counters"]);
    assert_eq!(digest(r.path(), &[]), fresh_digest(r.path(), &[]));
}

/// EVAL-ROT review regression (cost): a class added to a Java package re-resolves the
/// importers of classes the package does not declare (those link every file of it), not
/// the importers of a class it declares, whichever file declares it. Adding the class
/// one of them was missing, or deleting the file that declared one, still re-resolves.
#[test]
fn a_class_added_to_a_java_package_re_resolves_only_importers_of_undeclared_classes() {
    let j = "src/main/java/com/fid";
    let importer = |name: &str, class: &str| {
        (
            format!("{j}/app/{name}.java"),
            format!(
                "package com.fid.app;\n\nimport com.fid.{class};\n\npublic class {name} {{\n    public static int run() {{\n        return 1;\n    }}\n}}\n"
            ),
        )
    };
    let r = repo_owned(&[
        (
            format!("{j}/Base.java"),
            "package com.fid;\n\npublic class Base {\n    public int v() {\n        return 1;\n    }\n}\n"
                .to_string(),
        ),
        (
            format!("{j}/Helpers.java"),
            "package com.fid;\n\npublic class Helpers {\n}\n\nclass Config {\n}\n".to_string(),
        ),
        importer("UsesBase", "Base"),
        importer("UsesMissing", "Missing"),
        importer("UsesConfig", "Config"),
    ]);
    index("build", r.path(), &[]);
    let step = |r: &TempDir, paths: &[&str], resolved: u64, what: &str| {
        git(r.path(), &["add", "-A"]);
        let up = index("update", r.path(), &[&["--paths"][..], paths].concat());
        assert_eq!(up["mode"], "incremental", "{what}: {up:#}");
        assert_eq!(
            up["counters"]["reresolved"], resolved,
            "{what}: {:#}",
            up["counters"]
        );
        assert_eq!(digest(r.path(), &[]), fresh_digest(r.path(), &[]), "{what}");
    };
    // the new class and UsesMissing; not UsesBase (Base.java) or UsesConfig (Helpers.java)
    let extra = format!("{j}/Extra.java");
    write(
        r.path(),
        &extra,
        "package com.fid;\n\npublic class Extra {\n}\n",
    );
    step(&r, &[&extra], 2, "Extra added");
    // a file declaring the missing class under another name binds UsesMissing
    let defs = format!("{j}/Defs.java");
    write(r.path(), &defs, "package com.fid;\n\nclass Missing {\n}\n");
    step(&r, &[&defs], 2, "Missing declared");
    // the file declaring Config goes: UsesConfig links every file of the package again
    let helpers = format!("{j}/Helpers.java");
    fs::remove_file(r.path().join(&helpers)).unwrap();
    step(&r, &[&helpers], 1, "Config's file deleted");
}

/// EVAL-ROT review regression (cost): an added `__init__.py` re-resolves the Python files
/// beside it (now package members, so their absolute imports are looked up from the
/// package root) and the relative importers below it, not every file below it.
#[test]
fn an_added_init_py_re_resolves_its_members_and_relative_importers_only() {
    let r = repo(&[
        (
            "py/pkg/top.py",
            "import json\n\n\ndef top():\n    return json\n",
        ),
        (
            "py/pkg/sub/deep.py",
            "import json\n\n\ndef deep():\n    return json\n",
        ),
        (
            "py/pkg/sub/rel.py",
            "from .. import top\n\n\ndef rel():\n    return top.top()\n",
        ),
    ]);
    index("build", r.path(), &[]);
    write(r.path(), "py/pkg/__init__.py", "");
    git(r.path(), &["add", "-A"]);
    let up = index("update", r.path(), &["--paths", "py/pkg/__init__.py"]);
    assert_eq!(up["mode"], "incremental", "{up:#}");
    // __init__.py, top.py and rel.py; not deep.py
    assert_eq!(up["counters"]["reresolved"], 3, "{:#}", up["counters"]);
    assert_eq!(digest(r.path(), &[]), fresh_digest(r.path(), &[]));
    fs::remove_file(r.path().join("py/pkg/__init__.py")).unwrap();
    git(r.path(), &["add", "-A"]);
    let up = index("update", r.path(), &["--paths", "py/pkg/__init__.py"]);
    assert_eq!(up["counters"]["reresolved"], 2, "{:#}", up["counters"]);
    assert_eq!(digest(r.path(), &[]), fresh_digest(r.path(), &[]));
}

#[test]
fn untracked_files_are_indexed_only_when_configured() {
    let r = repo(&[("a.ts", "export function tracked() {}\n")]);
    write(r.path(), "b.ts", "export function untracked() {}\n");
    write(r.path(), "ignored.ts", "export function nope() {}\n");
    write(r.path(), ".gitignore", "ignored.ts\n");
    let rep = index("build", r.path(), &[]);
    assert_eq!(rep["coverage"]["indexed_files"], 1);
    let rep = index("update", r.path(), &["--include-untracked"]);
    assert_eq!(rep["reason"], "config_changed");
    assert_eq!(
        rep["coverage"]["indexed_files"], 2,
        "untracked, not ignored"
    );
}

#[test]
fn dirty_flag_and_fingerprint_changes_force_a_full_rebuild() {
    let r = repo_owned(&many_files(4));
    let rep = index("build", r.path(), &[]);
    let path = rep["index_path"].as_str().unwrap().to_string();
    let set = |k: &str, v: &str| {
        let c = Connection::open(&path).unwrap();
        c.execute("UPDATE meta SET value = ?2 WHERE key = ?1", [k, v])
            .unwrap();
    };
    set("incremental_in_progress", "1");
    let up = index("update", r.path(), &[]);
    assert_eq!(
        (up["mode"].as_str(), up["reason"].as_str()),
        (Some("full"), Some("dirty_flag"))
    );
    set("schema_fingerprint", "stale");
    let up = index("update", r.path(), &[]);
    assert_eq!(up["reason"], "schema_changed");
    set("analyzer_version", "xm-analyzer-0");
    let up = index("update", r.path(), &[]);
    assert_eq!(up["reason"], "analyzer_changed");
    let up = index("update", r.path(), &["--content-retention", "none"]);
    assert_eq!(up["reason"], "retention_changed");
    // a healthy index updates in place
    let up = index("update", r.path(), &["--content-retention", "none"]);
    assert_eq!(up["mode"], "noop");
    let stats = index("stats", r.path(), &[]);
    assert_eq!(stats["incremental_in_progress"], false);
    assert!(stats["needs_full_rebuild"].is_null(), "{stats:#}");
}

#[test]
fn escalation_gate_needs_half_the_files_and_at_least_fifty() {
    let edit_first = |root: &Path, n: usize| {
        for i in 0..n {
            write(
                root,
                &format!("pkg/m{i:03}.ts"),
                &format!(
                    "import {{ shared }} from './shared';\nexport function fn{i:03}Worker(): number {{\n  return shared() - {i};\n}}\n"
                ),
            );
        }
    };
    let r = repo_owned(&many_files(99)); // 100 files with shared.ts
    index("build", r.path(), &[]);
    edit_first(r.path(), 49);
    let up = index("update", r.path(), &[]);
    assert_eq!(up["mode"], "incremental", "49 of 100 stays incremental");
    assert_eq!(up["counters"]["escalated"], false);
    commit_all(r.path());
    index("update", r.path(), &[]);
    let r2 = repo_owned(&many_files(99));
    index("build", r2.path(), &[]);
    edit_first(r2.path(), 51);
    let up = index("update", r2.path(), &[]);
    assert_eq!(up["mode"], "full");
    assert_eq!(up["reason"], "escalated");
    assert_eq!(up["counters"]["escalated"], true);

    // more than half, but fewer than 50 files: still incremental
    let r3 = repo_owned(&many_files(9));
    index("build", r3.path(), &[]);
    edit_first(r3.path(), 8);
    let up = index("update", r3.path(), &[]);
    assert_eq!(up["mode"], "incremental");
}

fn contains(hay: &[u8], needle: &str) -> bool {
    hay.windows(needle.len()).any(|w| w == needle.as_bytes())
}

fn db_bytes(report: &Value) -> Vec<u8> {
    let p = PathBuf::from(report["index_path"].as_str().unwrap());
    let mut all = fs::read(&p).unwrap();
    for suffix in ["-wal", "-shm"] {
        if let Ok(b) = fs::read(format!("{}{suffix}", p.display())) {
            all.extend(b);
        }
    }
    all
}

#[test]
fn content_retention_none_stores_no_source_text() {
    let src = "// zebracomment explains the quokka pathway\n\
               export function renderWidget(id: number): string {\n\
               \x20 const secretToken = \"hunter2 open sesame\";\n\
               \x20 return `${secretToken}-${id}`;\n\
               }\n";
    let r = repo(&[("w.ts", src)]);
    let line = "const secretToken = \"hunter2 open sesame\";";

    let none = index("build", r.path(), &["--content-retention", "none"]);
    assert_eq!(none["content_retention"], "none");
    let bytes = db_bytes(&none);
    for needle in [
        "zebracomment",
        "quokka",
        "hunter2",
        "sesame",
        line,
        "renderWidget(id",
    ] {
        assert!(
            !contains(&bytes, needle),
            "content_retention=none stored {needle:?}"
        );
    }
    let conn = db(&none);
    let texts: i64 = conn
        .query_row("SELECT count(*) FROM chunk_text", [], |r| r.get(0))
        .unwrap();
    assert_eq!(texts, 0);
    // identifiers stay searchable through the contentless postings
    let hits: i64 = conn
        .query_row(
            "SELECT count(*) FROM chunk_fts WHERE chunk_fts MATCH 'secret AND token'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(hits, 1);
    let lit: i64 = conn
        .query_row(
            "SELECT count(*) FROM chunk_fts WHERE chunk_fts MATCH 'hunter2'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(lit, 0);
    drop(conn);

    // symbol: still no source text, but literal words are postings
    let sym = index("build", r.path(), &["--content-retention", "symbol"]);
    let bytes = db_bytes(&sym);
    assert!(!contains(&bytes, line));
    assert!(!contains(&bytes, "hunter2 open sesame"));
    let conn = db(&sym);
    let texts: i64 = conn
        .query_row("SELECT count(*) FROM chunk_text", [], |r| r.get(0))
        .unwrap();
    assert_eq!(texts, 0);
    let lit: i64 = conn
        .query_row(
            "SELECT count(*) FROM chunk_fts WHERE chunk_fts MATCH 'hunter2'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(lit, 1);
    drop(conn);

    // full: chunk text is kept for snippets
    let full = index("build", r.path(), &["--content-retention", "full"]);
    let conn = db(&full);
    let text: String = conn
        .query_row("SELECT group_concat(text, '') FROM chunk_text", [], |r| {
            r.get(0)
        })
        .unwrap();
    assert!(text.contains(line));
}

#[test]
fn output_is_deterministic() {
    let r = repo(&[
        ("src/shapes.rs", RUST_FIXTURE),
        ("server/server.go", GO_FIXTURE),
        ("web/widget.ts", TS_FIXTURE),
        ("web/util.js", JS_FIXTURE),
    ]);
    let run_once = || {
        let t = TempDir::new().unwrap();
        let d = t.path().join("idx");
        let d = d.to_str().unwrap().to_string();
        let mut rep = index("build", r.path(), &["--index-dir", &d, "--no-cache"]);
        let dig = digest(r.path(), &["--index-dir", &d]);
        rep.as_object_mut().unwrap().remove("timing");
        rep.as_object_mut().unwrap().remove("index_path");
        (rep, dig)
    };
    let (a, da) = run_once();
    let (b, db_) = run_once();
    assert_eq!(a, b);
    assert_eq!(da, db_);
}

#[test]
fn envelope_bounds_are_reported_as_coverage_losses() {
    let r = repo_owned(&many_files(4)); // 5 files
    let rep = index("build", r.path(), &["--max-files", "3"]);
    let cov = &rep["coverage"];
    assert_eq!(cov["eligible_files"], 5);
    assert_eq!(cov["indexed_files"], 3);
    assert_eq!(cov["loss_counts"]["envelope_files"], 2);
    assert_eq!(cov["envelope"]["exceeded"], serde_json::json!(["files"]));
    assert_eq!(cov["complete"], false);

    let rep = index("build", r.path(), &["--max-symbols", "2"]);
    assert_eq!(rep["coverage"]["symbols"], 2);
    assert_eq!(rep["coverage"]["loss_counts"]["symbol_budget"], 3);

    let big = "x".repeat(2048);
    write(
        r.path(),
        "pkg/huge.ts",
        &format!("export const blob = \"{big}\";\n"),
    );
    commit_all(r.path());
    let rep = index("build", r.path(), &["--max-file-size", "1024"]);
    assert_eq!(rep["coverage"]["loss_counts"]["oversized"], 1);
    // a grammar file above max_parse_bytes is extracted lexically and says so
    let rep = index("build", r.path(), &["--max-parse-bytes", "1024"]);
    assert_eq!(rep["coverage"]["loss_counts"]["lexical_fallback"], 1);
    let conn = db(&rep);
    let lex: String = conn
        .query_row(
            "SELECT parse_status FROM files WHERE path = 'pkg/huge.ts'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(lex, "regex");
}

#[test]
fn ignore_files_and_non_git_mode() {
    let r = repo(&[
        ("src/keep.ts", "export function keep() {}\n"),
        ("gen/out.ts", "export function generated() {}\n"),
        ("vendor/lib.go", "package lib\n\nfunc Vendored() {}\n"),
        ("third_party/x/y.go", "package y\n\nfunc Third() {}\n"),
        (".gitignore", "ci/\n"),
        (".xmustardignore", "gen/\n!vendor/\n"),
    ]);
    write(
        r.path(),
        "ci/private.ts",
        "export function privateCode() {}\n",
    );
    git(r.path(), &["add", "-f", "ci/private.ts"]);
    commit_all(r.path());
    let rep = index("build", r.path(), &[]);
    let conn = db(&rep);
    let mut st = conn
        .prepare("SELECT path FROM files ORDER BY path")
        .unwrap();
    let paths: Vec<String> = st
        .query_map([], |r| r.get(0))
        .unwrap()
        .map(Result::unwrap)
        .collect();
    assert_eq!(paths, vec!["ci/private.ts", "src/keep.ts", "vendor/lib.go"]);
    assert_eq!(rep["coverage"]["ignored_files"], 2);

    // outside Git: refused unless allowed; then .gitignore applies
    let plain = TempDir::new().unwrap();
    write(plain.path(), "a.ts", "export function a() {}\n");
    write(plain.path(), "skip/b.ts", "export function b() {}\n");
    write(plain.path(), ".gitignore", "skip/\n");
    let d = plain.path().join("idx");
    let out = run(&[
        "index",
        "build",
        plain.path().to_str().unwrap(),
        "--index-dir",
        d.to_str().unwrap(),
    ]);
    assert!(!out.status.success());
    let rep = index(
        "build",
        plain.path(),
        &["--allow-non-git", "--index-dir", d.to_str().unwrap()],
    );
    assert_eq!(rep["repo_mode"], "non-git");
    assert_eq!(rep["coverage"]["indexed_files"], 1);
}

#[test]
fn path_status_matches_the_indexer_and_reports_ignore_sources() {
    let r = repo(&[
        ("src/keep.ts", "export function keep() {}\n"),
        ("force.ts", "export function force() {}\n"),
        ("excluded.ts", "export function excluded() {}\n"),
        (".env.md", "secret documentation\n"),
        (".gitignore", "force.ts\nprivate-untracked.ts\n"),
        (".xmustardignore", "excluded.ts\n"),
    ]);
    git(r.path(), &["add", "-f", "force.ts"]);
    commit_all(r.path());
    write(
        r.path(),
        "private-untracked.ts",
        "export function secret() {}\n",
    );
    write(r.path(), "untracked.ts", "export function untracked() {}\n");

    let report = index("build", r.path(), &[]);
    let conn = db(&report);
    let mut query = conn
        .prepare("SELECT path FROM files ORDER BY path")
        .unwrap();
    let indexed: Vec<String> = query
        .query_map([], |row| row.get(0))
        .unwrap()
        .map(Result::unwrap)
        .collect();
    assert_eq!(indexed, vec!["force.ts", "src/keep.ts"]);

    let status = |path: &str| {
        let root = r.path().to_str().unwrap();
        let out = run(&["index", "path-status", root, "--path", path]);
        ok_json(&out)
    };
    for path in ["force.ts", "src/keep.ts"] {
        assert_eq!(status(path)["indexed"], true, "{path}");
        assert!(indexed.iter().any(|indexed_path| indexed_path == path));
    }
    for (path, expected_file) in [
        ("excluded.ts", ".xmustardignore"),
        ("private-untracked.ts", ".gitignore"),
    ] {
        let result = status(path);
        assert_eq!(result["state"], "ignored", "{path}: {result}");
        assert_eq!(result["ignore_rule"]["file"], expected_file, "{result}");
        assert_eq!(result["indexed"], false);
    }
    assert_eq!(status("untracked.ts")["state"], "untracked");
    let secret_doc = status(".env.md");
    assert_eq!(secret_doc["state"], "not-indexed", "{secret_doc}");
    assert_eq!(secret_doc["reason"], "secret_path", "{secret_doc}");
}

fn synthetic_file(i: usize) -> (String, String) {
    let dir = format!("mod{:02}", i % 50);
    match i % 5 {
        0 => (
            format!("{dir}/svc{i}.go"),
            format!(
                "package mod{m:02}\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\n// Service{i} serves requests.\ntype Service{i} struct {{\n\tName string\n\tcount int\n}}\n\n// Handle{i} handles one request.\nfunc (s *Service{i}) Handle{i}(input string) (string, error) {{\n\tclean := func(v string) string {{ return strings.TrimSpace(v) }}\n\tif clean(input) == \"\" {{\n\t\treturn \"\", fmt.Errorf(\"empty input for service {i}\")\n\t}}\n\ts.count++\n\treturn fmt.Sprintf(\"%s:%d\", s.Name, s.count), nil\n}}\n\nfunc NewService{i}(name string) *Service{i} {{\n\treturn &Service{i}{{Name: name}}\n}}\n",
                m = i % 50
            ),
        ),
        1 => (
            format!("{dir}/lib{i}.rs"),
            format!(
                "use std::collections::HashMap;\n\n/// Store{i} keeps values.\npub struct Store{i} {{\n    items: HashMap<String, u64>,\n}}\n\nimpl Store{i} {{\n    pub fn new() -> Self {{\n        Store{i} {{ items: HashMap::new() }}\n    }}\n\n    pub fn put(&mut self, key: &str, value: u64) -> Option<u64> {{\n        // keep the previous value\n        self.items.insert(key.to_string(), value)\n    }}\n\n    pub fn total(&self) -> u64 {{\n        let add = |acc: u64, v: &u64| acc + v;\n        self.items.values().fold(0, add)\n    }}\n}}\n\npub fn helper_{i}(x: u64) -> u64 {{\n    if x > {i} {{ return x - 1; }}\n    x + 1\n}}\n"
            ),
        ),
        2 => (
            format!("{dir}/widget{i}.ts"),
            format!(
                "import {{ helper{p} }} from './util{p}';\n\nexport interface Props{i} {{\n  title: string;\n  count?: number;\n}}\n\n/** Widget{i} renders things. */\nexport class Widget{i} {{\n  private cache = new Map<string, number>();\n\n  constructor(private readonly props: Props{i}) {{}}\n\n  render(prefix: string): string {{\n    const format = (v: number) => `${{prefix}}-${{v}}`;\n    return format(this.props.count ?? {i});\n  }}\n\n  update(key: string): void {{\n    this.cache.set(key, helper{p}({i}));\n  }}\n}}\n\nexport const make{i} = (p: Props{i}) => new Widget{i}(p);\n",
                p = i + 1
            ),
        ),
        3 => (
            format!("{dir}/util{i}.js"),
            format!(
                "export function helper{i}(value) {{\n  // double the value\n  return value * 2 + {i};\n}}\n\nexport const api{i} = {{\n  fetchAll() {{\n    return fetch('/api/{i}').then((r) => r.json());\n  }},\n  name: 'api{i}',\n}};\n"
            ),
        ),
        _ => (
            format!("{dir}/view{i}.tsx"),
            format!(
                "import React from 'react';\n\nexport function View{i}(props: {{ title: string }}) {{\n  const onClick = () => console.log(props.title);\n  return <button onClick={{onClick}}>{{props.title}}</button>;\n}}\n"
            ),
        ),
    }
}

/// Memory bounds of the 5,000-file build, in MiB (see `memprobe`). On the Linux build
/// box (WS-FIX-06, load average 5-12) the build's own anonymous memory peaked at 4.3 MiB
/// with the debug binary and 3.9 MiB with the release one, and RSS at 23.6-24.9 MiB and
/// 15.8-17.0 MiB.
///
/// - Dirty peak (Linux `RssAnon + RssShmem`), the strict bound: 6 MiB. macOS has no
///   measurement of this fixture, and its footprint also counts allocator state that
///   RssAnon leaves out, so there the footprint is printed, not asserted.
/// - RSS peak: 25 MiB, the heavy slot's line, in a release build (`cargo test
///   --release`); 32 MiB in a debug build, whose code pages count in RSS.
///
/// The heavy slot's 25 MiB is a line for the release binary: the Go side declares it
/// when `index build` takes the slot (`rustcore/heavy.go`), and budget gate v2 (WS-10)
/// measures the release core, index builds included, in the process tree it gates.
const BUILD_5000_DIRTY_MIB: Option<f64> = if cfg!(target_os = "linux") {
    Some(6.0)
} else {
    None
};
const BUILD_5000_DEBUG_RSS_MIB: f64 = 32.0;

#[test]
fn build_of_5000_files_has_no_file_cap_and_peaks_under_25_mib() {
    let dir = TempDir::new().unwrap();
    for i in 0..5000 {
        let (rel, content) = synthetic_file(i);
        write(dir.path(), &rel, &content);
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    let out_path = dir.path().join("report.json");
    let peaks = memprobe::child_peaks(
        Command::new(BIN)
            .args(["index", "build", dir.path().to_str().unwrap(), "--no-cache"])
            .stdout(Stdio::from(fs::File::create(&out_path).unwrap()))
            .stderr(Stdio::inherit()),
    );
    assert!(peaks.status.success());
    let rep: Value = serde_json::from_slice(&fs::read(&out_path).unwrap()).unwrap();
    let cov = &rep["coverage"];
    assert_eq!(cov["eligible_files"], 5000);
    assert_eq!(cov["indexed_files"], 5000, "no file cap: {cov:#}");
    assert_eq!(cov["complete"], true, "{cov:#}");
    assert!(cov["symbols"].as_u64().unwrap() > 20_000);
    let (dirty, rss) = (memprobe::mib(peaks.dirty), memprobe::mib(peaks.tree_rss));
    peaks.assert_sampled_dirty("index build of 5,000 files");
    eprintln!(
        "index build of 5,000 files: dirty peak {dirty:.1} MiB, RSS peak {rss:.1} MiB \
         (own {:.1}), report {:?}",
        memprobe::mib(peaks.rss),
        rep["timing"]
    );
    if let Some(line) = BUILD_5000_DIRTY_MIB {
        assert!(
            dirty <= line,
            "dirty peak {dirty:.1} MiB exceeds the {line} MiB bound"
        );
    }
    let line = memprobe::rss_line(25.0, BUILD_5000_DEBUG_RSS_MIB);
    assert!(
        rss <= line,
        "peak RSS {rss:.1} MiB exceeds the {line} MiB bound"
    );
}

/// A dense grammar file just under the segmented bound (G-SEGPARSE): functions of
/// long numeric arrays, so its parse trees are as heavy per byte as source gets (about
/// two tokens per three bytes) while its facts stay few, which isolates what parsing in
/// windows costs from what holding a large file's facts costs. Each function has about
/// 2,000 tokens, so windows are bound by `WINDOW_TOKENS` before their byte size.
fn dense_file(k: usize, bound: usize) -> (String, String) {
    let arr: String = (0..1000).map(|n| format!("{}, ", n % 10)).collect();
    let arr = arr.trim_end_matches(", ");
    let (rel, head) = match k % 4 {
        0 => (format!("dense/d{k}.ts"), "import { a } from './a';\n\n"),
        1 => (format!("dense/d{k}.go"), "package dense\n\n"),
        2 => (format!("dense/d{k}.rs"), "use crate::a::a;\n\n"),
        _ => (format!("dense/d{k}.py"), "from a import a\n\n\n"),
    };
    let unit = |i: usize| -> String {
        match k % 4 {
            0 => format!(
                "export function f{k}_{i}(x: number): number {{\n  const t = [{arr}];\n  return a(x) + t.length;\n}}\n\n"
            ),
            1 => format!(
                "func F{k}x{i}(x int) int {{\n\tt := []int{{{arr}}}\n\treturn a(x) + len(t)\n}}\n\n"
            ),
            2 => format!(
                "pub fn f{k}_{i}(x: i64) -> i64 {{\n    let t = [{arr}];\n    a(x) + t.len() as i64\n}}\n\n"
            ),
            _ => format!("def f{k}_{i}(x):\n    t = [{arr}]\n    return a(x) + len(t)\n\n\n"),
        }
    };
    let mut text = String::from(head);
    for i in 0.. {
        let u = unit(i);
        if text.len() + u.len() > bound {
            break;
        }
        text.push_str(&u);
    }
    (rel, text)
}

/// The segmented bound an operator turns segmentation on with
/// (`XMUSTARD_INDEX_MAX_SEGMENTED_BYTES`, `--max-segmented-bytes`); off by default.
const SEGMENTED: usize = xmustard_core::index::extract::MAX_SEGMENTED_BYTES;

/// Dirty-memory bound of the 5,000-file build with twenty dense files at the segmented
/// bound, parsed in windows, on Linux (release, three runs: 5.4 MiB each, peak RSS
/// 20.4-21.1 MiB; the same tree extracted lexically, as before G-SEGPARSE: 4.3 and 20.2;
/// after review round 2, 5.3-5.4 and 21.1-21.5; 2026-12-18, three runs each: windows
/// 5.35-5.38 and 21.6-22.2, lexically 4.3-4.5 and 21.1-21.4).
const BUILD_DENSE_DIRTY_MIB: Option<f64> = if cfg!(target_os = "linux") {
    Some(7.0)
} else {
    None
};

/// RSS line of the same build in a debug binary (the release line is the heavy slot's
/// 25 MiB). The debug binary's code pages count in RSS, and the windowed parse pages in
/// more of them: on the Linux build box (load average about 5) the plain 5,000-file
/// build peaked at 30.8-31.0 MiB in debug and this one at 31.6-32.7 MiB (dirty 5.9-6.0,
/// under the strict bound above), so it cannot share the plain build's 32 MiB.
const BUILD_DENSE_DEBUG_RSS_MIB: f64 = 36.0;

/// The 5,000-file build plus twenty token-dense 512 KiB grammar files, each parsed in
/// windows (G-SEGPARSE, turned on by the operator: it is off by default), stays within
/// the heavy slot's 25 MiB line: a window's tree is the largest parse, and one file's
/// facts are held at a time. Files dense in references are
/// `reference_dense_files_hold_the_heavy_line_by_default`'s.
#[test]
fn build_of_5000_files_and_twenty_dense_512k_files_peaks_under_25_mib() {
    let dir = TempDir::new().unwrap();
    for i in 0..5000 {
        let (rel, content) = synthetic_file(i);
        write(dir.path(), &rel, &content);
    }
    for k in 0..20 {
        let (rel, content) = dense_file(k, SEGMENTED);
        assert!(content.len() > SEGMENTED - (12 << 10) && content.len() <= SEGMENTED);
        write(dir.path(), &rel, &content);
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    let out_path = dir.path().join("report.json");
    let peaks = memprobe::child_peaks(
        Command::new(BIN)
            .args(["index", "build", dir.path().to_str().unwrap(), "--no-cache"])
            .env("XMUSTARD_INDEX_MAX_SEGMENTED_BYTES", SEGMENTED.to_string())
            .stdout(Stdio::from(fs::File::create(&out_path).unwrap()))
            .stderr(Stdio::inherit()),
    );
    assert!(peaks.status.success());
    let rep: Value = serde_json::from_slice(&fs::read(&out_path).unwrap()).unwrap();
    let cov = &rep["coverage"];
    assert_eq!(cov["indexed_files"], 5020, "{cov:#}");
    let langs = cov["language_support"].as_object().unwrap();
    let count = |k: &str| -> u64 { langs.values().map(|l| l[k].as_u64().unwrap()).sum() };
    assert_eq!(count("segmented_parse"), 20, "{cov:#}");
    assert_eq!(
        count("partial_lexical") + count("bound_exceeded"),
        0,
        "{cov:#}"
    );
    let (dirty, rss) = (memprobe::mib(peaks.dirty), memprobe::mib(peaks.tree_rss));
    peaks.assert_sampled_dirty("index build of 5,000 files and 20 dense files");
    eprintln!(
        "index build of 5,000 files and 20 dense 512 KiB files: dirty peak {dirty:.1} MiB, \
         RSS peak {rss:.1} MiB (own {:.1}), report {:?}",
        memprobe::mib(peaks.rss),
        rep["timing"]
    );
    if let Some(line) = BUILD_DENSE_DIRTY_MIB {
        assert!(
            dirty <= line,
            "dirty peak {dirty:.1} MiB exceeds the {line} MiB bound"
        );
    }
    let line = memprobe::rss_line(25.0, BUILD_DENSE_DEBUG_RSS_MIB);
    assert!(
        rss <= line,
        "peak RSS {rss:.1} MiB exceeds the {line} MiB bound"
    );
}

/// A reference-dense grammar file just under the segmented bound: functions of short
/// calls, about 150,000 references by the lexical count, so both extractors stop at
/// `MAX_REFS_PER_FILE`. This is the file `MAX_SEGMENTED_BYTES` is bounded by: its facts
/// are as large as one file's facts get, held whole while it is extracted.
fn ref_dense_file(k: usize, bound: usize) -> (String, String) {
    let (rel, head) = match k % 4 {
        0 => (format!("refs/r{k}.ts"), "import { a } from './a';\n\n"),
        1 => (format!("refs/r{k}.go"), "package refs\n\n"),
        2 => (format!("refs/r{k}.rs"), "use crate::a::a;\n\n"),
        _ => (format!("refs/r{k}.py"), "from a import a\n\n\n"),
    };
    let unit = |i: usize| -> String {
        let calls = |indent: &str, end: &str| -> String {
            (0..24)
                .map(|j| {
                    format!(
                        "{indent}h{}(a, b{j}, c, d{}, e){end}\n",
                        (i + j) % 97,
                        i % 13
                    )
                })
                .collect()
        };
        match k % 4 {
            0 => format!(
                "export function f{k}_{i}(x: number): number {{\n{}  return x;\n}}\n\n",
                calls("  ", ";")
            ),
            1 => format!(
                "func F{k}x{i}(x int) int {{\n{}\treturn x\n}}\n\n",
                calls("\t", "")
            ),
            2 => format!(
                "pub fn f{k}_{i}(x: i64) -> i64 {{\n{}    x\n}}\n\n",
                calls("    ", ";")
            ),
            _ => format!("def f{k}_{i}(x):\n{}    return x\n\n\n", calls("    ", "")),
        }
    };
    let mut text = String::from(head);
    for i in 0.. {
        let u = unit(i);
        if text.len() + u.len() > bound {
            break;
        }
        text.push_str(&u);
    }
    (rel, text)
}

/// How much more dirty memory a build of reference-dense files may take parsed in
/// windows (the operator's setting) than extracted lexically, the default and main's
/// path (`--max-segmented-bytes 0`): about one window's tree. Measured on Linux,
/// release, 12 files, single runs: 10.4-10.9 MiB lexically, 11.3-11.4 in windows
/// (before each window's tree was dropped ahead of its merge, windowed runs reached
/// 13.0: the heap's layout moves with the HashMap seeds). An allocation trace of one
/// file puts the live heap peak level (8.42 MiB lexically, 8.34 in windows); parsing
/// every window and keeping no facts before a lexical extraction costs the same
/// 11.5-11.9, so the difference is the window trees' pages the allocator keeps, not the
/// merge.
const REF_DENSE_TOLERANCE_MIB: f64 = 1.5;

/// Builds of one repository's index in a fresh directory: peaks and report.
struct RefDenseRun {
    dirty: f64,
    rss: f64,
    tree_rss: f64,
    file: f64,
    rep: Value,
}

fn ref_dense_build(root: &Path, extra: &[&str]) -> RefDenseRun {
    use std::os::unix::fs::PermissionsExt;
    let index_dir = TempDir::new().unwrap();
    // an operator-named index directory must be private
    fs::set_permissions(index_dir.path(), fs::Permissions::from_mode(0o700)).unwrap();
    let out_path = root.join("report.json");
    let mut args = vec![
        "index",
        "build",
        root.to_str().unwrap(),
        "--no-cache",
        "--index-dir",
        index_dir.path().to_str().unwrap(),
    ];
    args.extend_from_slice(extra);
    let peaks = memprobe::child_peaks(
        Command::new(BIN)
            .args(&args)
            .env_remove("XMUSTARD_INDEX_MAX_SEGMENTED_BYTES")
            .stdout(Stdio::from(fs::File::create(&out_path).unwrap()))
            .stderr(Stdio::inherit()),
    );
    assert!(peaks.status.success());
    peaks.assert_sampled_dirty("index build of reference-dense files");
    let rep: Value = serde_json::from_slice(&fs::read(&out_path).unwrap()).unwrap();
    fs::remove_file(&out_path).unwrap();
    let run = RefDenseRun {
        dirty: memprobe::mib(peaks.dirty),
        rss: memprobe::mib(peaks.rss),
        tree_rss: memprobe::mib(peaks.tree_rss),
        file: memprobe::mib(peaks.file),
        rep,
    };
    eprintln!(
        "  run {extra:?}: dirty {:.1} MiB, RSS {:.1} (tree {:.1}), file-backed {:.1}",
        run.dirty, run.rss, run.tree_rss, run.file
    );
    run
}

fn coverage_count(rep: &Value, k: &str) -> u64 {
    rep["coverage"]["language_support"]
        .as_object()
        .unwrap()
        .values()
        .map(|l| l[k].as_u64().unwrap())
        .sum()
}

/// The default holds the heavy slot's 25 MiB RSS line on files dense in references, and
/// turning segmentation on costs at most about one window's tree in dirty memory there.
///
/// Segmentation is off by default (lead ruling 12): in windows, twelve reference-dense
/// files at the segmented bound peak at 25.7-26.2 MiB RSS (Linux, release, five runs;
/// lexically 21.7-22.2): about +1 MiB dirty and +2.8 MiB of the grammars' clean,
/// file-backed pages at the peak, and neither a lower bound (256 or 384 KiB) nor smaller
/// windows (3,000 tokens) brings it under the line with margin.
///
/// 1. Opt-in cost: the twelve files are built three times extracted lexically
///    (`--max-segmented-bytes 0`) and three times in windows (`--max-segmented-bytes`
///    at the bound); the lowest dirty peak of the windowed runs may exceed the lexical
///    one by `REF_DENSE_TOLERANCE_MIB`. A larger window, a tree kept past its window, or
///    a merge that holds facts twice moves it past the tolerance. RSS is printed.
/// 2. The default: eight token-dense 512 KiB files join them, so twenty dense 512 KiB
///    files with reference-dense content (the plan's Wave 2 acceptance, read for the
///    shipped default), and five builds under the default settings each stay within the
///    line, own and process-tree RSS (measured 21.6-22.1 MiB).
///
/// Release only (`make check-rss-lines`): the release binary's lines, on Linux, where
/// dirty memory is measured.
#[test]
#[cfg_attr(
    debug_assertions,
    ignore = "release-only memory guard: make check-rss-lines"
)]
fn reference_dense_files_hold_the_heavy_line_by_default() {
    let dir = TempDir::new().unwrap();
    for k in 0..12 {
        let (rel, content) = ref_dense_file(k, SEGMENTED);
        assert!(content.len() > SEGMENTED - (12 << 10) && content.len() <= SEGMENTED);
        write(dir.path(), &rel, &content);
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    // the lowest of three runs each: one run's heap layout can add a block either way
    let lowest = |extra: &[&str]| -> RefDenseRun {
        (0..3)
            .map(|_| ref_dense_build(dir.path(), extra))
            .min_by(|a, b| a.dirty.total_cmp(&b.dirty))
            .unwrap()
    };
    let on = SEGMENTED.to_string();
    let lex = lowest(&["--max-segmented-bytes", "0"]);
    let seg = lowest(&["--max-segmented-bytes", &on]);
    assert_eq!(coverage_count(&lex.rep, "bound_exceeded"), 12);
    assert_eq!(coverage_count(&seg.rep, "segmented_parse"), 12);
    eprintln!(
        "index build of 12 reference-dense 512 KiB files: lexical dirty {:.1} MiB, RSS {:.1} \
         (file-backed {:.1}); in windows dirty {:.1} MiB, RSS {:.1} (file-backed {:.1}); \
         references {} and {}",
        lex.dirty,
        lex.rss,
        lex.file,
        seg.dirty,
        seg.rss,
        seg.file,
        lex.rep["coverage"]["references"],
        seg.rep["coverage"]["references"]
    );
    if cfg!(target_os = "linux") {
        assert!(
            seg.dirty <= lex.dirty + REF_DENSE_TOLERANCE_MIB,
            "in windows {:.1} MiB dirty against {:.1} MiB lexically",
            seg.dirty,
            lex.dirty
        );
    }
    for k in 0..8 {
        let (rel, content) = dense_file(k, SEGMENTED);
        write(dir.path(), &rel, &content);
    }
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "dense"]);
    let line = memprobe::rss_line(25.0, BUILD_DENSE_DEBUG_RSS_MIB);
    for _ in 0..5 {
        let run = ref_dense_build(dir.path(), &[]);
        assert!(
            run.rss <= line && run.tree_rss <= line,
            "twenty dense files under the default: RSS {:.1} MiB (tree {:.1}) past the \
             {line} MiB line",
            run.rss,
            run.tree_rss
        );
        assert_eq!(coverage_count(&run.rep, "bound_exceeded"), 20);
        assert_eq!(coverage_count(&run.rep, "segmented_parse"), 0);
    }
}

/// Facts made in windows depend on `max_parse_bytes` (the window cap, the largest unit
/// parsed alone), so a rebuild under another bound reparses the file instead of
/// reusing the cached facts: here a 20 KiB function is lexical for its range under a
/// 16 KiB bound and parsed under a 32 KiB one (segmentation turned on by the operator).
#[test]
fn facts_parsed_in_windows_are_cached_per_parse_bound() {
    let on = SEGMENTED.to_string();
    let mut text = String::from("package p\n\nimport \"fmt\"\n\nfunc Mid() {\n");
    while text.len() < 20 << 10 {
        text.push_str("\tsomeRatherLongVariableName := anotherRatherLongFunctionName\n");
    }
    text.push_str("}\n\n");
    for i in 0..300 {
        text.push_str(&format!(
            "func G{i}(x int) string {{\n\treturn fmt.Sprint(x, {i})\n}}\n\n"
        ));
    }
    assert!(text.len() > 32 << 10);
    let r = repo(&[("mid.go", &text)]);
    let partial = |rep: &Value| -> u64 {
        rep["coverage"]["language_support"]["go"]["partial_lexical"]
            .as_u64()
            .unwrap()
    };
    let narrow = index(
        "build",
        r.path(),
        &["--max-parse-bytes", "16384", "--max-segmented-bytes", &on],
    );
    assert_eq!(
        narrow["coverage"]["language_support"]["go"]["segmented_parse"],
        0
    );
    assert_eq!(partial(&narrow), 1, "{:#}", narrow["coverage"]);
    let wide = index(
        "build",
        r.path(),
        &["--max-parse-bytes", "32768", "--max-segmented-bytes", &on],
    );
    assert_eq!(wide["counters"]["reparsed"], 1, "{:#}", wide["counters"]);
    assert_eq!(partial(&wide), 0, "{:#}", wide["coverage"]);
    assert_eq!(
        wide["coverage"]["language_support"]["go"]["segmented_parse"],
        1
    );
    // the same bound again reuses its own entry
    let again = index(
        "build",
        r.path(),
        &["--max-parse-bytes", "32768", "--max-segmented-bytes", &on],
    );
    assert_eq!(
        again["counters"]["reused_from_cache"], 1,
        "{:#}",
        again["counters"]
    );
}

#[test]
fn invalid_utf8_files_are_indexed_from_their_lossy_text() {
    let r = repo(&[("ok.ts", "export function fine() {}\n")]);
    let mut bytes = b"export function before\xff\xfeName(): number {\n  return 1;\n}\nexport function after(): void {}\n".to_vec();
    bytes.extend_from_slice(b"// trailing \xc3\x28 comment\n");
    fs::write(r.path().join("bad.ts"), &bytes).unwrap();
    backdate(&r.path().join("bad.ts"));
    commit_all(r.path());
    let rep = index("build", r.path(), &["--content-retention", "full"]);
    assert_eq!(rep["coverage"]["loss_counts"]["invalid_utf8"], 1, "{rep:#}");
    let conn = db(&rep);
    let (after_sym, text): (i64, String) = conn
        .query_row(
            "SELECT (SELECT count(*) FROM symbols WHERE uid = 'Function:bad.ts:after#0'),
                    (SELECT group_concat(t.text, '') FROM chunk_text t JOIN chunks c ON c.id = t.chunk_id
                     JOIN files f ON f.id = c.file_id WHERE f.path = 'bad.ts')",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .unwrap();
    assert_eq!(after_sym, 1);
    assert!(
        text.contains("export function after(): void {}"),
        "{text:?}"
    );
    assert!(text.contains('\u{fffd}'));
}

// ---- review round 1 regressions ----

fn run_env(args: &[&str], env: &[(&str, &str)]) -> Output {
    let mut cmd = Command::new(BIN);
    cmd.args(args);
    for (k, v) in env {
        cmd.env(k, v);
    }
    cmd.output().unwrap()
}

/// Every term of `chunk_fts`'s vocabulary (any column).
fn vocab(conn: &Connection) -> BTreeSet<String> {
    conn.execute_batch(
        "CREATE VIRTUAL TABLE IF NOT EXISTS temp.v_row USING fts5vocab(main, chunk_fts, row);",
    )
    .unwrap();
    let mut st = conn.prepare("SELECT term FROM temp.v_row").unwrap();
    st.query_map([], |r| r.get(0))
        .unwrap()
        .map(Result::unwrap)
        .collect()
}

fn names(conn: &Connection) -> BTreeSet<String> {
    let mut st = conn.prepare("SELECT name FROM names").unwrap();
    st.query_map([], |r| r.get(0))
        .unwrap()
        .map(Result::unwrap)
        .collect()
}

/// Code padding that keeps a file above the 64 KiB parse cap.
fn rust_padding(n: usize) -> String {
    (0..n)
        .map(|i| format!("pub fn pad_{i}(x: u32) -> u32 {{ x + {i} }}\n"))
        .collect()
}

#[test]
fn fallback_extractor_keeps_literals_out_of_references_names_and_postings() {
    let big_rs = format!(
        "{}pub fn uses_nothing() -> &'static str {{\n    let _raw = r#\"raw \"GhostRaw\" here\"#;\n    \"the secret passphrase is hunter2 swordfish\n GhostTarget end\"\n}}\n",
        rust_padding(2200)
    );
    assert!(big_rs.len() > 64 << 10);
    let big_tsx = format!(
        "{}export function Panel() {{\n  return <p className=\"GhostClass\">Open renderGhostPanel now</p>;\n}}\n",
        (0..1800)
            .map(|i| format!("export const pad{i} = (x: number) => x + {i};\n"))
            .collect::<String>()
    );
    assert!(big_tsx.len() > 64 << 10);
    let r = repo(&[
        ("src/big.rs", &big_rs),
        (
            "src/defs.rs",
            "pub struct GhostTarget;\npub fn GhostRaw() {}\n",
        ),
        ("web/big.tsx", &big_tsx),
        ("web/defs.ts", "export function renderGhostPanel() {}\n"),
        (
            "Legacy.java",
            "class Legacy {\n  String s = \"\"\"\n    text block mentions GhostJava and AKIASECRETJAVA\n    \"\"\";\n  void run() { helper(s); }\n}\n",
        ),
        ("Ghost.java", "class GhostJava {}\n"),
        (
            "r.rb",
            "def run\n  doc = <<~EOS\n    rubyheredocsecret mentions GhostRuby\n  EOS\n  q = %q{rubypercentsecret}\n  finish(doc, q)\nend\n",
        ),
        ("g.rb", "class GhostRuby\nend\n"),
    ]);
    // segmentation off: the fallback extractor is what this test is about (G-SEGPARSE
    // would parse both files in windows)
    let rep = index(
        "build",
        r.path(),
        &["--content-retention", "none", "--max-segmented-bytes", "0"],
    );
    assert_eq!(
        rep["coverage"]["loss_counts"]["lexical_fallback"], 2,
        "{:#}",
        rep["coverage"]
    );
    let conn = db(&rep);
    for (path, ghosts) in [
        (
            "src/big.rs",
            &[
                "GhostTarget",
                "GhostRaw",
                "hunter2",
                "swordfish",
                "passphrase",
            ][..],
        ),
        (
            "web/big.tsx",
            &["renderGhostPanel", "GhostClass", "Open"][..],
        ),
        ("Legacy.java", &["GhostJava", "AKIASECRETJAVA", "block"][..]),
        (
            "r.rb",
            &["GhostRuby", "rubyheredocsecret", "rubypercentsecret", "EOS"][..],
        ),
    ] {
        let refs = ref_names(&conn, path);
        for g in ghosts {
            assert!(
                !refs.contains(*g),
                "{path}: literal word {g} is a reference"
            );
        }
    }
    assert!(ref_names(&conn, "src/big.rs").contains("x"));
    assert!(ref_names(&conn, "Legacy.java").contains("helper"));
    assert!(ref_names(&conn, "r.rb").contains("finish"));
    let e = edges(&conn);
    for (from, to) in [
        ("src/big.rs", "src/defs.rs"),
        ("web/big.tsx", "web/defs.ts"),
        ("Legacy.java", "Ghost.java"),
        ("Legacy.java", "r.rb"),
        ("r.rb", "g.rb"),
    ] {
        assert!(
            !e.keys().any(|(f, t, _)| f == from && t == to),
            "false edge {from} -> {to}: {e:#?}"
        );
    }
    // content_retention=none: literal words reach neither the names nor the postings
    let (n, v) = (names(&conn), vocab(&conn));
    for w in [
        "hunter2",
        "swordfish",
        "passphrase",
        "rubyheredocsecret",
        "rubypercentsecret",
        "AKIASECRETJAVA",
    ] {
        assert!(!n.contains(w), "names table holds literal word {w}");
        assert!(
            !v.contains(&w.to_lowercase()),
            "postings hold literal word {w}"
        );
    }
    drop(conn);
    for needle in ["hunter2", "rubyheredocsecret", "AKIASECRETJAVA"] {
        assert!(!contains(&db_bytes(&rep), needle), "{needle} stored");
    }
}

#[test]
fn symbol_retention_postings_cannot_rebuild_the_source() {
    let src = "// zebracomment explains the quokka pathway\n\
               export function renderWidget(id: number): string {\n\
               \x20 const secretToken = \"zq9xk2lmvbp7wr4tnd8hs3fy6gc1ej5a hunter2 open sesame\";\n\
               \x20 return `${secretToken}-${id}`;\n\
               }\n";
    let r = repo(&[("w.ts", src)]);
    let rep = index("build", r.path(), &[]);
    assert_eq!(rep["content_retention"], "symbol");
    let conn = db(&rep);
    conn.execute_batch(
        "CREATE VIRTUAL TABLE temp.v_inst USING fts5vocab(main, chunk_fts, instance);",
    )
    .unwrap();
    let mut st = conn
        .prepare("SELECT term FROM temp.v_inst WHERE col = 'body' ORDER BY doc, offset")
        .unwrap();
    let stream: Vec<String> = st
        .query_map([], |r| r.get(0))
        .unwrap()
        .map(Result::unwrap)
        .collect();
    let joined = stream.join(" ");
    assert!(!stream.is_empty());
    for phrase in [
        "zebracomment explains the quokka pathway",
        "hunter2 open sesame",
        "export function renderwidget",
    ] {
        assert!(
            !joined.contains(phrase),
            "source order recoverable ({phrase:?}): {joined}"
        );
    }
    let mut sorted = stream.clone();
    sorted.sort();
    assert_eq!(
        stream, sorted,
        "positions follow the sorted bag, not the source"
    );
    // words stay searchable; the credential-shaped token does not
    let v = vocab(&conn);
    assert!(v.contains("quokka") && v.contains("renderwidget"));
    assert!(!v.contains("zq9xk2lmvbp7wr4tnd8hs3fy6gc1ej5a"));
    let hits: i64 = conn
        .query_row(
            "SELECT count(*) FROM chunk_fts WHERE chunk_fts MATCH 'render AND widget'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(hits, 1);
}

#[test]
fn unreadable_and_oversized_files_do_not_block_the_noop_exit() {
    let r = repo(&[
        ("a.rs", "pub fn a() {}\n"),
        ("b.rs", "pub fn b() {}\n"),
        ("sub/c.rs", "pub fn c() {}\n"),
    ]);
    let big: String = rust_padding(40_000);
    assert!(big.len() > 1 << 20);
    write(r.path(), "huge.rs", &big);
    backdate(&r.path().join("huge.rs"));
    commit_all(r.path());
    // a tracked file reached through a symlinked directory cannot be read beneath the root
    fs::rename(r.path().join("sub"), r.path().join("real")).unwrap();
    std::os::unix::fs::symlink("real", r.path().join("sub")).unwrap();
    let rep = index("build", r.path(), &[]);
    let losses = &rep["coverage"]["loss_counts"];
    assert_eq!(losses["oversized"], 1, "{losses:#}");
    // refused by the beneath-root read (reported as symlink or not_regular by platform)
    let read_failures =
        losses["symlink"].as_u64().unwrap_or(0) + losses["not_regular"].as_u64().unwrap_or(0);
    assert_eq!(read_failures, 1, "{losses:#}");
    for _ in 0..2 {
        let up = index("update", r.path(), &[]);
        assert_eq!(
            (up["mode"].as_str(), up["reason"].as_str()),
            (Some("noop"), Some("unchanged")),
            "{:#}",
            up["counters"]
        );
        assert_eq!(up["counters"]["written"], 0);
    }
}

#[test]
fn a_racy_stat_key_is_never_trusted() {
    let r = repo(&[("a.ts", "export function alphaOne() {}\n")]);
    let rep = index("build", r.path(), &[]);
    // same-size edit that a coarse timestamp cannot see: the stored key equals the key
    // the next scan computes, but it is marked racy.
    let p = r.path().join("a.ts");
    fs::write(&p, "export function alphaTwo() {}\n").unwrap();
    fs::File::options()
        .write(true)
        .open(&p)
        .unwrap()
        .set_modified(std::time::SystemTime::now() + std::time::Duration::from_secs(120))
        .unwrap();
    let key = xmustard_core::index::scan::StatKey::of(&fs::symlink_metadata(&p).unwrap());
    let c = Connection::open(rep["index_path"].as_str().unwrap()).unwrap();
    c.execute(
        "UPDATE files SET stat_key = ?1 WHERE path = 'a.ts'",
        [format!("racy:{}", key.encode())],
    )
    .unwrap();
    drop(c);
    let up = index("update", r.path(), &[]);
    assert_eq!(up["mode"], "incremental", "{up:#}");
    assert!(up["counters"]["bytes_read"].as_u64().unwrap() > 0);
    let syms = symbols_of(&db(&up), "a.ts");
    assert!(has(&syms, "alphaTwo", "Function"), "{syms:#?}");
}

#[test]
fn a_writer_that_waited_for_the_lock_scans_the_tree_after_it() {
    let r = repo(&[("a.ts", "export function a() {}\n")]);
    let rep = index("build", r.path(), &[]);
    let dir = PathBuf::from(rep["index_path"].as_str().unwrap())
        .parent()
        .unwrap()
        .to_path_buf();
    let held = fs::File::options()
        .write(true)
        .open(dir.join("index.lock"))
        .unwrap();
    held.lock().unwrap();
    let child = Command::new(BIN)
        .args(["index", "update", r.path().to_str().unwrap()])
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    // the update is now waiting for the lock; the tree changes meanwhile.
    std::thread::sleep(std::time::Duration::from_millis(700));
    write(r.path(), "z.ts", "export function zeta() {}\n");
    commit_all(r.path());
    let head = String::from_utf8(
        Command::new("git")
            .arg("-C")
            .arg(r.path())
            .args(["rev-parse", "HEAD"])
            .output()
            .unwrap()
            .stdout,
    )
    .unwrap();
    held.unlock().unwrap();
    let out = child.wait_with_output().unwrap();
    let up = ok_json(&out);
    assert_eq!(up["last_commit"].as_str(), Some(head.trim()), "{up:#}");
    assert_eq!(up["coverage"]["indexed_files"], 2, "{:#}", up["coverage"]);
}

#[test]
fn an_index_past_the_envelope_updates_incrementally_and_exits_early() {
    let files: Vec<(String, String)> = (0..6)
        .map(|i| {
            (
                format!("m{i}.ts"),
                format!(
                    "export function f{i}a() {{}}\nexport function f{i}b() {{}}\nexport function f{i}c() {{}}\n"
                ),
            )
        })
        .collect();
    let r = repo_owned(&files);
    // each file is 75 bytes: 200 bytes keep two, and the edits below move the boundary
    for flags in [
        &["--max-files", "3"][..],
        &["--max-symbols", "7"][..],
        &["--max-total-bytes", "200"][..],
    ] {
        let rep = index("build", r.path(), flags);
        assert_eq!(rep["coverage"]["complete"], false, "{flags:?}");
        let rows: i64 = db(&rep)
            .query_row("SELECT count(*) FROM files", [], |r| r.get(0))
            .unwrap();
        for _ in 0..2 {
            let up = index("update", r.path(), flags);
            assert_eq!(up["mode"], "noop", "{flags:?}: {up:#}");
        }
        // an edit inside the kept set stays incremental and equals a full build
        write(
            r.path(),
            "m0.ts",
            "export function f0a() {}\nexport function f0z() {}\n",
        );
        let up = index("update", r.path(), flags);
        assert_eq!(up["mode"], "incremental", "{flags:?}: {up:#}");
        let inc = digest(r.path(), flags);
        index("build", r.path(), flags);
        assert_eq!(
            inc,
            digest(r.path(), flags),
            "{flags:?}: incremental != full"
        );
        // a new file ahead in path order moves the boundary: still incremental
        write(r.path(), "a0.ts", "export function early() {}\n");
        commit_all(r.path());
        let up = index("update", r.path(), flags);
        assert_eq!(up["mode"], "incremental", "{flags:?}: {up:#}");
        let inc = digest(r.path(), flags);
        let full = index("build", r.path(), flags);
        assert_eq!(
            inc,
            digest(r.path(), flags),
            "{flags:?}: incremental != full"
        );
        if flags[0] == "--max-files" {
            // files past the envelope are counted, not stored
            assert_eq!(full["coverage"]["loss_counts"]["envelope_files"], 4);
            assert_eq!(full["coverage"]["eligible_files"], 7);
            let now: i64 = db(&full)
                .query_row("SELECT count(*) FROM files", [], |r| r.get(0))
                .unwrap();
            assert_eq!((rows, now), (3, 3));
        }
        fs::remove_file(r.path().join("a0.ts")).unwrap();
        write(r.path(), "m0.ts", &files[0].1);
        commit_all(r.path());
    }
}

/// Digest of a fresh full build of `root` with `flags`, in a scratch index directory.
fn fresh_digest(root: &Path, flags: &[&str]) -> String {
    let other = TempDir::new().unwrap();
    let d = other.path().join("idx");
    let d = d.to_str().unwrap();
    let mut args: Vec<&str> = flags.to_vec();
    args.extend(["--index-dir", d, "--no-cache"]);
    index("build", root, &args);
    let mut args: Vec<&str> = flags.to_vec();
    args.extend(["--index-dir", d]);
    digest(root, &args)
}

#[test]
fn deletes_inside_the_envelope_admit_the_next_file_like_a_full_build() {
    // 53-byte files with one symbol each: every bound keeps the first two or three
    let files: Vec<(String, String)> = (0..6)
        .map(|i| {
            (
                format!("m{i}.ts"),
                format!("export function g{i}xxxxxxxxxxxxxxxxxx() {{ return {i}; }}\n"),
            )
        })
        .collect();
    let r = repo_owned(&files);
    for flags in [
        &["--max-total-bytes", "150"][..],
        &["--max-files", "3"][..],
        &["--max-symbols", "3"][..],
    ] {
        let rep = index("build", r.path(), flags);
        assert_eq!(rep["coverage"]["complete"], false, "{flags:?}");
        // a kept file deleted: the next one enters the envelope with its stat unchanged
        fs::remove_file(r.path().join("m0.ts")).unwrap();
        let up = index("update", r.path(), flags);
        assert_eq!(up["mode"], "incremental", "{flags:?}: {up:#}");
        assert_eq!(
            digest(r.path(), flags),
            fresh_digest(r.path(), flags),
            "{flags:?}: incremental != full after a delete"
        );
        let again = index("update", r.path(), flags);
        assert_eq!(again["mode"], "noop", "{flags:?}: {again:#}");
        // a watcher batch naming only the deleted file admits the next one too
        fs::remove_file(r.path().join("m1.ts")).unwrap();
        let mut batch = flags.to_vec();
        batch.extend(["--paths", "m1.ts"]);
        let up = index("update", r.path(), &batch);
        assert_eq!(up["mode"], "incremental", "{flags:?}: {up:#}");
        assert_eq!(
            digest(r.path(), flags),
            fresh_digest(r.path(), flags),
            "{flags:?}: watcher batch != full"
        );
        assert_eq!(index("update", r.path(), flags)["mode"], "noop");
        // both files back: the boundary moves the other way
        git(r.path(), &["checkout", "--", "m0.ts", "m1.ts"]);
        index("update", r.path(), flags);
        assert_eq!(
            digest(r.path(), flags),
            fresh_digest(r.path(), flags),
            "{flags:?}: restore != full"
        );
    }
}

/// Memory bounds of the deeply nested and dense build, in MiB (see `memprobe`). On the
/// Linux build box (2026-12-15, load average 5-12) the worker's own anonymous memory
/// peaked at 4.7 MiB with the debug binary and 4.1 MiB with the release one, and the
/// process tree's RSS at 25.4-26.0 MiB and 15.4-15.6 MiB.
///
/// - Dirty peak (Linux `RssAnon + RssShmem`), the strict bound: 6.5 MiB. macOS prints its
///   footprint instead, as for the 5,000-file build.
/// - RSS peak: 25 MiB, the heavy slot's line, in a release build; 32 MiB in a debug build,
///   whose code pages count in RSS.
const DEEP_NESTING_DIRTY_MIB: Option<f64> = if cfg!(target_os = "linux") {
    Some(6.5)
} else {
    None
};
const DEEP_NESTING_DEBUG_RSS_MIB: f64 = 32.0;

#[test]
fn deep_nesting_is_bounded_and_reported() {
    // 4,600 nested functions in 64 KB: quadratic qualified names (measured 167 MiB) and a
    // deep tree-sitter stack; now extracted lexically past MAX_PARSE_NESTING.
    let mut deep = "function a(){".repeat(4600);
    deep.push_str(&"}".repeat(4600));
    deep.push('\n');
    assert!(deep.len() < 64 << 10);
    // 200 levels of long names: parsed, with qualified names bounded by a hashed prefix.
    let name = "n".repeat(40);
    let mut named = format!("function {name}(){{").repeat(200);
    named.push_str(&"}".repeat(200));
    named.push('\n');
    // shapes without brackets that nest just as deep (64,000 bytes each; measured before
    // the guards: 53.9, 55.2, 47.5, 47.6, 28.7, 38.1, 68.1 MiB), and flat ones dense
    // enough to cost as much (26.2 MiB for `a;` repeated, 26.2 MiB for a member chain)
    let fill = |prefix: &str, unit: &str, suffix: &str| {
        let n = (64_000 - prefix.len() - suffix.len()) / unit.len();
        format!("{prefix}{}{suffix}", unit.repeat(n))
    };
    let mut ternary = String::from("const t = ");
    for i in 0.. {
        let step = format!("a?{i}:");
        if ternary.len() + step.len() > 63_990 {
            break;
        }
        ternary.push_str(&step);
    }
    ternary.push_str("0;\n");
    let shapes = [
        ("neg.rs", fill("fn f() { let x = ", "-", "1; }\n")),
        ("refs.rs", fill("fn f() { let x = ", "&", "1; }\n")),
        ("not.ts", fill("const x = ", "!", "x;\n")),
        ("deref.go", fill("package p\nfunc f() { _ = ", "*", "p }\n")),
        ("ternary.js", ternary),
        (
            "generic.ts",
            format!("type T = {}B{};\n", "A<".repeat(21_000), ">".repeat(21_000)),
        ),
        ("ltexpr.ts", fill("const x = ", "a<", "a;\n")),
        ("member.rs", fill("fn f() { let y = y", ".a", "; }\n")),
        ("flat.ts", fill("", "a;", "\n")),
    ];
    let mut files: Vec<(&str, &str)> = vec![
        ("deep.ts", &deep),
        ("named.ts", &named),
        ("ok.ts", "export function ok() {}\n"),
    ];
    files.extend(shapes.iter().map(|(p, c)| (*p, c.as_str())));
    let dir = repo(&files);
    let out_path = dir.path().join("report.json");
    let peaks = memprobe::child_peaks(
        Command::new(BIN)
            .args(["index", "build", dir.path().to_str().unwrap(), "--no-cache"])
            .stdout(Stdio::from(fs::File::create(&out_path).unwrap()))
            .stderr(Stdio::inherit()),
    );
    assert!(peaks.status.success());
    let rep: Value = serde_json::from_slice(&fs::read(&out_path).unwrap()).unwrap();
    let losses = &rep["coverage"]["loss_counts"];
    // deep.ts and named.ts, plus the six unbracketed deep shapes
    assert_eq!(losses["nesting_truncated"], 8, "{losses:#}");
    // deep.ts and every shape: extracted lexically, still indexed
    assert_eq!(losses["lexical_fallback"], 10, "{losses:#}");
    assert_eq!(rep["coverage"]["indexed_files"], 12);
    let conn = db(&rep);
    let (named_syms, longest): (i64, i64) = conn
        .query_row(
            "SELECT count(*), max(length(s.qualified_name)) FROM symbols s
             JOIN files f ON f.id = s.file_id WHERE f.path = 'named.ts'",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .unwrap();
    assert_eq!(named_syms, 200);
    assert!(
        longest <= 256 + 41,
        "qualified names grow with depth: {longest}"
    );
    let engine: String = conn
        .query_row(
            "SELECT parse_status FROM files WHERE path = 'named.ts'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(engine, "tree_sitter");
    let (dirty, mib) = (memprobe::mib(peaks.dirty), memprobe::mib(peaks.tree_rss));
    peaks.assert_sampled_dirty("deeply nested and dense build");
    eprintln!("deeply nested and dense build: peak RSS {mib:.1} MiB, dirty peak {dirty:.1} MiB");
    if let Some(line) = DEEP_NESTING_DIRTY_MIB {
        assert!(
            dirty <= line,
            "dirty peak {dirty:.1} MiB for nested 64 KB files exceeds the {line} MiB bound"
        );
    }
    let line = memprobe::rss_line(25.0, DEEP_NESTING_DEBUG_RSS_MIB);
    assert!(
        mib <= line,
        "peak RSS {mib:.1} MiB for nested 64 KB files exceeds the {line} MiB bound"
    );
}

/// Memory bounds of the worker on 120,000 tracked entries past the envelope, in MiB (see
/// `memprobe`). On the Linux build box (2026-12-15, load average 5-12) the worker's own
/// anonymous memory peaked at 2.8-2.9 MiB with the debug binary and 2.3-2.4 MiB with the
/// release one, and its RSS at 24.7-25.3 MiB and 14.1-14.5 MiB.
///
/// - Dirty peak (Linux `RssAnon + RssShmem`), the strict bound: 4 MiB. macOS prints its
///   footprint instead, as for the 5,000-file build.
/// - RSS peak: 25 MiB, the heavy slot's line, in a release build; 32 MiB in a debug build,
///   whose code pages count in RSS.
const TRACKED_SETS_DIRTY_MIB: Option<f64> = if cfg!(target_os = "linux") {
    Some(4.0)
} else {
    None
};
const TRACKED_SETS_DEBUG_RSS_MIB: f64 = 32.0;

#[test]
fn tracked_sets_far_past_the_envelope_keep_the_worker_bounded() {
    let dir = TempDir::new().unwrap();
    git(dir.path(), &["init", "-q"]);
    let blob = String::from_utf8(
        Command::new("git")
            .arg("-C")
            .arg(dir.path())
            .args(["hash-object", "-w", "--stdin"])
            .stdin(Stdio::null())
            .output()
            .unwrap()
            .stdout,
    )
    .unwrap();
    let blob = blob.trim();
    // 20,000 present files and 100,000 tracked entries missing from the worktree
    let mut info = String::new();
    for i in 0..20_000 {
        let rel = format!("p{:02}/f{i:05}.ts", i % 100);
        write(dir.path(), &rel, &format!("export const v{i} = {i};\n"));
        info.push_str(&format!("100644 {blob}\t{rel}\n"));
    }
    for i in 0..100_000 {
        info.push_str(&format!("100644 {blob}\tgone/g{i:06}.ts\n"));
    }
    let mut child = Command::new("git")
        .arg("-C")
        .arg(dir.path())
        .args(["update-index", "--add", "--index-info"])
        .stdin(Stdio::piped())
        .spawn()
        .unwrap();
    {
        use std::io::Write;
        child
            .stdin
            .take()
            .unwrap()
            .write_all(info.as_bytes())
            .unwrap();
    }
    assert!(child.wait().unwrap().success());
    drop(info);
    let out_path = dir.path().join("report.json");
    let peaks = memprobe::child_peaks(
        Command::new(BIN)
            .args([
                "index",
                "build",
                dir.path().to_str().unwrap(),
                "--no-cache",
                "--max-files",
                "2000",
            ])
            .stdout(Stdio::from(fs::File::create(&out_path).unwrap()))
            .stderr(Stdio::inherit()),
    );
    assert!(peaks.status.success());
    let rep: Value = serde_json::from_slice(&fs::read(&out_path).unwrap()).unwrap();
    let cov = &rep["coverage"];
    assert_eq!(cov["indexed_files"], 2000, "{cov:#}");
    assert_eq!(cov["eligible_files"], 20_000);
    assert_eq!(cov["loss_counts"]["envelope_files"], 18_000);
    assert_eq!(cov["worktree_deleted_files"], 100_000);
    assert_eq!(cov["losses"].as_array().unwrap().len(), 200);
    assert_eq!(cov["losses_truncated"], true);
    let rows: i64 = db(&rep)
        .query_row("SELECT count(*) FROM files", [], |r| r.get(0))
        .unwrap();
    assert_eq!(rows, 2000, "files past the envelope have no rows");
    let (dirty, mib) = (memprobe::mib(peaks.dirty), memprobe::mib(peaks.rss));
    // `git ls-files` itself holds the whole Git index (about 28 MiB for 120k entries,
    // measured alone); it is an external child and runs while the worker is at its
    // scan-time low, so the worker's own peak is the bound asserted here.
    peaks.assert_sampled_dirty("120,000 tracked entries past the envelope");
    eprintln!(
        "120,000 tracked entries past the envelope: worker peak RSS {mib:.1} MiB (sampled), \
         with children {:.1} MiB, dirty peak {dirty:.1} MiB",
        memprobe::mib(peaks.tree_rss)
    );
    if let Some(line) = TRACKED_SETS_DIRTY_MIB {
        assert!(
            dirty <= line,
            "worker dirty peak {dirty:.1} MiB exceeds the {line} MiB bound"
        );
    }
    let line = memprobe::rss_line(25.0, TRACKED_SETS_DEBUG_RSS_MIB);
    assert!(
        mib <= line,
        "worker peak RSS {mib:.1} MiB exceeds the {line} MiB bound"
    );
    let up = index("update", dir.path(), &["--max-files", "2000"]);
    assert_eq!(up["mode"], "noop", "{up:#}");
}

#[test]
fn a_corrupt_store_is_rebuilt_instead_of_failing_every_update() {
    let r = repo_owned(&many_files(4));
    let rep = index("build", r.path(), &[]);
    let path = PathBuf::from(rep["index_path"].as_str().unwrap());
    let mut bytes = fs::read(&path).unwrap();
    for b in bytes.iter_mut().skip(4096) {
        *b = 0xAB;
    }
    fs::write(&path, &bytes).unwrap();
    let up = index("update", r.path(), &[]);
    assert_eq!(
        (up["mode"].as_str(), up["reason"].as_str()),
        (Some("full"), Some("corrupt_index")),
        "{up:#}"
    );
    assert_eq!(index("update", r.path(), &[])["mode"], "noop");
}

#[test]
fn non_git_indexes_are_private_and_repo_config_cannot_widen_access() {
    use std::os::unix::fs::PermissionsExt;
    let plain = TempDir::new().unwrap();
    let cache = TempDir::new().unwrap();
    write(plain.path(), "a.ts", "export function a() {}\n");
    write(
        plain.path(),
        ".xmustard.json",
        r#"{"index":{"allow_non_git":true,"content_retention":"full","include_untracked":true}}"#,
    );
    let env = [("XDG_CACHE_HOME", cache.path().to_str().unwrap())];
    let root = plain.path().to_str().unwrap();
    let out = run_env(&["index", "build", root], &env);
    assert!(
        !out.status.success(),
        "a repository file enabled non-Git indexing"
    );
    let rep = ok_json(&run_env(&["index", "build", root, "--allow-non-git"], &env));
    assert_eq!(rep["repo_mode"], "non-git");
    assert_eq!(
        rep["content_retention"], "symbol",
        "repo file raised retention"
    );
    let db_path = PathBuf::from(rep["index_path"].as_str().unwrap());
    let cache_root = fs::canonicalize(cache.path()).unwrap();
    assert!(
        fs::canonicalize(&db_path).unwrap().starts_with(&cache_root),
        "{db_path:?} is not in the per-user cache"
    );
    let mode = |p: &Path| fs::metadata(p).unwrap().permissions().mode() & 0o777;
    assert_eq!(mode(db_path.parent().unwrap()), 0o700);
    assert_eq!(mode(&db_path), 0o600);
    assert_eq!(mode(&db_path.parent().unwrap().join("index.lock")), 0o600);
}

#[test]
fn nested_and_untracked_ignore_files_apply() {
    let r = repo(&[
        ("pkg/keep.ts", "export function keep() {}\n"),
        ("pkg/gen.ts", "export function generated() {}\n"),
        ("pkg/.xmustardignore", "gen.ts\n"),
        ("backend/data/seed.ts", "export const seed = 1;\n"),
        ("lib/a.ts", "export function a() {}\n"),
    ]);
    let rep = index("build", r.path(), &[]);
    let paths = |rep: &Value| -> Vec<String> {
        let conn = db(rep);
        let mut st = conn
            .prepare("SELECT path FROM files ORDER BY path")
            .unwrap();
        st.query_map([], |r| r.get(0))
            .unwrap()
            .map(Result::unwrap)
            .collect()
    };
    // nested tracked ignore file, and the shared default for backend/data
    assert_eq!(paths(&rep), vec!["lib/a.ts", "pkg/keep.ts"]);
    // an untracked ignore file counts only when untracked files are indexed
    write(r.path(), "lib/.xmustardignore", "a.ts\n");
    write(r.path(), "lib/b.ts", "export function b() {}\n");
    assert_eq!(
        paths(&index("build", r.path(), &[])),
        vec!["lib/a.ts", "pkg/keep.ts"]
    );
    assert_eq!(
        paths(&index("build", r.path(), &["--include-untracked"])),
        vec!["lib/b.ts", "pkg/keep.ts"]
    );
}

/// Memory bounds of the worker on max-size ignore files, in MiB (see `memprobe`). On the
/// Linux build box (2026-12-15, load average 5-12) the worker's own anonymous memory
/// peaked at 2.0-2.1 MiB with the debug binary and 1.5 MiB with the release one, and its
/// RSS at 23.9-24.5 MiB and 13.3-13.7 MiB.
///
/// - Dirty peak (Linux `RssAnon + RssShmem`), the strict bound: 3 MiB. macOS prints its
///   footprint instead, as for the 5,000-file build.
/// - RSS peak: 25 MiB, the heavy slot's line, in a release build; 32 MiB in a debug build,
///   whose code pages count in RSS.
const IGNORE_FILES_DIRTY_MIB: Option<f64> = if cfg!(target_os = "linux") {
    Some(3.0)
} else {
    None
};
const IGNORE_FILES_DEBUG_RSS_MIB: f64 = 32.0;

#[test]
fn max_size_ignore_files_keep_the_worker_bounded() {
    // Ten nested .xmustardignore files at the 64 KiB cap, filled with rules that keep every
    // automaton state alive, beside ten 1 MB ones (skipped whole), above 20 files with
    // 200-byte names. Measured before the bounds: 322 MiB, then `git ls-files` timed out.
    let dir = TempDir::new().unwrap();
    let rule = |i: usize| format!("{}*b{i:03}*\n", "*a".repeat(30));
    let capped: String = (0..970).map(rule).collect();
    assert!(capped.len() <= 64 << 10);
    let huge = format!("{}*b\n", "*a".repeat(500)).repeat(1000);
    let mut nested = PathBuf::new();
    for d in 0..10 {
        nested = nested.join(format!("n{d}"));
        let rel = nested.to_str().unwrap();
        write(dir.path(), &format!("{rel}/.xmustardignore"), &capped);
        write(dir.path(), &format!("big{d}/.xmustardignore"), &huge);
    }
    let rel = nested.to_str().unwrap().to_string();
    for i in 0..20 {
        write(
            dir.path(),
            &format!("{rel}/{}{i:03}.ts", "a".repeat(200)),
            &format!("export const v{i} = {i};\n"),
        );
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    let out_path = dir.path().join("report.json");
    let t = std::time::Instant::now();
    let peaks = memprobe::child_peaks(
        Command::new(BIN)
            .args(["index", "build", dir.path().to_str().unwrap(), "--no-cache"])
            .stdout(Stdio::from(fs::File::create(&out_path).unwrap()))
            .stderr(Stdio::inherit()),
    );
    let elapsed = t.elapsed();
    assert!(peaks.status.success());
    let rep: Value = serde_json::from_slice(&fs::read(&out_path).unwrap()).unwrap();
    let cov = &rep["coverage"];
    assert_eq!(cov["indexed_files"], 20, "{cov:#}");
    // the ten 1 MB files, the lines past the per-file and total rule bounds, and the
    // eight capped files left unread once the bounds were full
    assert!(
        cov["ignore_rules_dropped"].as_u64().unwrap() > 900,
        "{cov:#}"
    );
    let (dirty, mib) = (memprobe::mib(peaks.dirty), memprobe::mib(peaks.rss));
    peaks.assert_sampled_dirty("max-size ignore files");
    eprintln!(
        "max-size ignore files: worker peak RSS {mib:.1} MiB, dirty peak {dirty:.1} MiB in {elapsed:?}"
    );
    if let Some(line) = IGNORE_FILES_DIRTY_MIB {
        assert!(
            dirty <= line,
            "worker dirty peak {dirty:.1} MiB exceeds the {line} MiB bound"
        );
    }
    let line = memprobe::rss_line(25.0, IGNORE_FILES_DEBUG_RSS_MIB);
    assert!(
        mib <= line,
        "worker peak RSS {mib:.1} MiB exceeds the {line} MiB bound"
    );
    assert!(
        elapsed < std::time::Duration::from_secs(60),
        "{elapsed:?} for 20 files"
    );
}

/// A directory the operator named keeps its mode when it carries no group- or
/// other-write bit. `0o755` is the read-permissive case the old warning existed
/// for, and it keeps working: only the write bits are a refusal (WS-FIX-11).
#[test]
fn an_operator_named_index_dir_keeps_its_read_permissive_mode() {
    use std::os::unix::fs::PermissionsExt;
    let r = repo(&[("a.ts", "export function a() {}\n")]);
    let shared = TempDir::new().unwrap();
    let named = shared.path().join("shared");
    fs::create_dir(&named).unwrap();
    fs::write(named.join("notes.txt"), "unrelated\n").unwrap();
    fs::set_permissions(&named, fs::Permissions::from_mode(0o755)).unwrap();
    let mode = |p: &Path| fs::metadata(p).unwrap().permissions().mode() & 0o777;
    let out = run(&[
        "index",
        "build",
        r.path().to_str().unwrap(),
        "--index-dir",
        named.to_str().unwrap(),
    ]);
    let rep = ok_json(&out);
    assert_eq!(mode(&named), 0o755, "the operator's directory was chmodded");
    assert!(
        !String::from_utf8_lossy(&out.stderr).contains("index: warning"),
        "a read-permissive directory should not warn at all: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    assert_eq!(mode(Path::new(rep["index_path"].as_str().unwrap())), 0o600);
    assert_eq!(mode(&named.join("index.lock")), 0o600);
    // a directory the worker creates is private
    let created = shared.path().join("new").join("idx");
    index(
        "build",
        r.path(),
        &["--index-dir", created.to_str().unwrap()],
    );
    assert_eq!(mode(&created), 0o700);
}

/// An existing operator-named index directory that another local user can write
/// is refused: it is a poison channel, since such a user can replace `index.db`
/// or `index.lock` even though both are created 0o600 (WS-FIX-11). The refusal
/// names the mode and the remedy.
#[test]
fn a_writable_operator_named_index_dir_is_refused() {
    use std::os::unix::fs::PermissionsExt;
    // 0o777: other-writable, 0o775: group-writable only. The group bit is the
    // same hole, so both are refused.
    for mode_oct in [0o777u32, 0o775] {
        let r = repo(&[("a.ts", "export function a() {}\n")]);
        let shared = TempDir::new().unwrap();
        let named = shared.path().join("shared");
        fs::create_dir(&named).unwrap();
        fs::set_permissions(&named, fs::Permissions::from_mode(mode_oct)).unwrap();
        let out = run(&[
            "index",
            "build",
            r.path().to_str().unwrap(),
            "--index-dir",
            named.to_str().unwrap(),
        ]);
        let stderr = String::from_utf8_lossy(&out.stderr).into_owned();
        assert!(
            !out.status.success(),
            "0o{mode_oct:o} index dir was accepted: {stderr}"
        );
        assert!(
            stderr.contains("chmod 700"),
            "0o{mode_oct:o}: no chmod remedy in the refusal: {stderr}"
        );
        assert!(
            stderr.contains(&named.display().to_string()),
            "0o{mode_oct:o}: the refusal does not name the directory: {stderr}"
        );
        assert!(
            stderr.contains(&format!("0o{mode_oct:o}")),
            "0o{mode_oct:o}: the refusal does not name the offending mode: {stderr}"
        );
        assert!(
            !named.join(xmustard_core::index::DB_FILE).exists(),
            "0o{mode_oct:o}: refused build still wrote an index"
        );
        // the refusal must not have tightened the operator's directory for them
        let still = fs::metadata(&named).unwrap().permissions().mode() & 0o777;
        assert_eq!(still, mode_oct, "0o{mode_oct:o}: the refusal chmodded it");
    }
}

/// The refusal is on the write bits alone: an execute bit for group and other, with no
/// write bit for either, is accepted. This pins the mask to `0o022` rather than to
/// `0o077`, which is the bug WS-FIX-11 fixes.
///
/// The two cases are `0o710` (group may traverse, other has no bits at all) and `0o711`
/// (group and other may both traverse). Neither may write, so both are accepted; the old
/// `0o077` mask warned on both.
#[test]
fn an_execute_only_operator_named_index_dir_is_accepted() {
    use std::os::unix::fs::PermissionsExt;
    for mode_oct in [0o710u32, 0o711] {
        let r = repo(&[("a.ts", "export function a() {}\n")]);
        let shared = TempDir::new().unwrap();
        let named = shared.path().join("shared");
        fs::create_dir(&named).unwrap();
        fs::set_permissions(&named, fs::Permissions::from_mode(mode_oct)).unwrap();
        let out = run(&[
            "index",
            "build",
            r.path().to_str().unwrap(),
            "--index-dir",
            named.to_str().unwrap(),
        ]);
        let rep = ok_json(&out);
        let mode = |p: &Path| fs::metadata(p).unwrap().permissions().mode() & 0o777;
        assert_eq!(
            mode(&named),
            mode_oct,
            "0o{mode_oct:o}: the operator's directory was chmodded"
        );
        assert_eq!(
            mode(&named.join(xmustard_core::index::DB_FILE)),
            0o600,
            "0o{mode_oct:o}"
        );
        assert!(
            rep["index_path"]
                .as_str()
                .unwrap()
                .ends_with(xmustard_core::index::DB_FILE),
            "0o{mode_oct:o}"
        );
    }
}

/// An **existing** operator-named directory already at `0700` is accepted and kept. The
/// sibling assertion in `an_operator_named_index_dir_keeps_its_read_permissive_mode`
/// covers a directory the core creates, which cannot catch a regression limited to an
/// existing one, so this is the spec's `0700` case as its own test (WS-FIX-11).
#[test]
fn an_existing_private_operator_named_index_dir_is_accepted() {
    use std::os::unix::fs::PermissionsExt;
    let r = repo(&[("a.ts", "export function a() {}\n")]);
    let shared = TempDir::new().unwrap();
    let named = shared.path().join("shared");
    fs::create_dir(&named).unwrap();
    fs::write(named.join("notes.txt"), "unrelated\n").unwrap();
    fs::set_permissions(&named, fs::Permissions::from_mode(0o700)).unwrap();
    let out = run(&[
        "index",
        "build",
        r.path().to_str().unwrap(),
        "--index-dir",
        named.to_str().unwrap(),
    ]);
    let rep = ok_json(&out);
    let mode = |p: &Path| fs::metadata(p).unwrap().permissions().mode() & 0o777;
    assert_eq!(mode(&named), 0o700, "the operator's directory was chmodded");
    assert_eq!(mode(&named.join(xmustard_core::index::DB_FILE)), 0o600);
    assert!(
        named.join("notes.txt").exists(),
        "the build disturbed the directory"
    );
    assert_eq!(
        rep["index_path"].as_str().unwrap(),
        named.join(xmustard_core::index::DB_FILE).to_str().unwrap()
    );
}

/// A **reader** refuses the same directory a writer refuses, and says so instead of
/// answering from a store another local user could have replaced (WS-FIX-11). Without
/// this the guard covers `index build` only, and a read would consume exactly the
/// poisoned `index.db` the writer refused to create.
///
/// `index stats` is the read-only path through `open_read_only`; `index search` reaches
/// the same store through `reader::locate`.
#[test]
fn a_read_refuses_a_writable_operator_named_index_dir() {
    use std::os::unix::fs::PermissionsExt;
    let r = repo(&[("a.ts", "export function alpha() { return 1; }\n")]);
    let shared = TempDir::new().unwrap();
    let named = shared.path().join("shared");
    fs::create_dir(&named).unwrap();
    fs::set_permissions(&named, fs::Permissions::from_mode(0o700)).unwrap();
    let built = run(&[
        "index",
        "build",
        r.path().to_str().unwrap(),
        "--index-dir",
        named.to_str().unwrap(),
    ]);
    ok_json(&built);

    // group-writable, holding a valid index a reader would otherwise serve
    fs::set_permissions(&named, fs::Permissions::from_mode(0o770)).unwrap();
    let read = run(&[
        "index",
        "stats",
        r.path().to_str().unwrap(),
        "--index-dir",
        named.to_str().unwrap(),
    ]);
    let stderr = String::from_utf8_lossy(&read.stderr).into_owned();
    assert!(
        !read.status.success(),
        "a reader served an index from a group-writable directory: {stderr}"
    );
    assert!(
        stderr.contains("writable by other users") && stderr.contains("chmod 700"),
        "the reader's refusal is not the guard's refusal: {stderr}"
    );
    assert!(
        stderr.contains(&named.display().to_string()),
        "the reader's refusal does not name the directory: {stderr}"
    );

    // the same directory is served once the operator has tightened it
    fs::set_permissions(&named, fs::Permissions::from_mode(0o700)).unwrap();
    let again = run(&[
        "index",
        "stats",
        r.path().to_str().unwrap(),
        "--index-dir",
        named.to_str().unwrap(),
    ]);
    let rep = ok_json(&again);
    assert_eq!(
        rep["exists"], true,
        "no index reported after chmod 700: {rep:#}"
    );
}

/// The refusal reaches the **search** path too, which opens the store through
/// `reader::locate` rather than `open_read_only`. A search in an untrusted directory
/// does not answer from the store another local user planted (WS-FIX-11).
///
/// The assertion is on the *provenance* of the answer, not on whether a symbol was
/// found. Search legitimately degrades: it recomputes a graph from the working tree, so
/// a symbol it finds that way is a correct answer to a different question. What must
/// not happen is the store being read, which is what `freshness.source` and the
/// degradation line report: a served index answers `source: "index"`, a refused one
/// falls back and says so.
#[test]
fn a_search_does_not_answer_from_a_writable_index_dir() {
    use std::os::unix::fs::PermissionsExt;
    let r = repo(&[
        ("a.ts", "export function alphaOnlyName() { return 1; }\n"),
        ("b.ts", "export function betaOnlyName() { return 2; }\n"),
    ]);
    let shared = TempDir::new().unwrap();
    let named = shared.path().join("shared");
    fs::create_dir(&named).unwrap();
    fs::set_permissions(&named, fs::Permissions::from_mode(0o700)).unwrap();
    ok_json(&run(&[
        "index",
        "build",
        r.path().to_str().unwrap(),
        "--index-dir",
        named.to_str().unwrap(),
    ]));

    let search_in = |dir: &Path| -> Value {
        let out = Command::new(BIN)
            .args(["search", r.path().to_str().unwrap(), "ws", "alphaOnlyName"])
            .env("XMUSTARD_INDEX_DIR", dir)
            .output()
            .unwrap();
        assert!(
            out.status.success(),
            "search failed: {}",
            String::from_utf8_lossy(&out.stderr)
        );
        serde_json::from_slice(&out.stdout).unwrap()
    };

    // served from the trusted directory: the index itself answers
    let trusted = search_in(&named);
    assert_eq!(
        trusted["freshness"]["source"].as_str(),
        Some("index"),
        "the trusted directory did not serve the index: {trusted:#}"
    );

    // group-writable: the store is not opened, and the answer says it came from
    // somewhere else rather than from the planted index
    fs::set_permissions(&named, fs::Permissions::from_mode(0o770)).unwrap();
    let untrusted = search_in(&named);
    assert_ne!(
        untrusted["freshness"]["source"].as_str(),
        Some("index"),
        "a search answered from a group-writable index directory: {untrusted:#}"
    );
    assert_eq!(
        untrusted["coverage"]["work"]["graph_cache"], "miss",
        "the untrusted store was still read: {untrusted:#}"
    );
    // a refusal and a repository that was never indexed both reach the caller as no
    // index, so the answer has to say which it was: a silent degradation reads as
    // "never indexed" and sends the operator looking in the wrong place.
    let detail = untrusted["coverage"]["work"]["graph_cache_detail"]
        .as_str()
        .unwrap_or_default()
        .to_string();
    assert!(
        detail.contains("refused") && detail.contains("chmod 700"),
        "the degradation does not name the refusal: {detail}"
    );

    // and it serves again once the operator tightens it, so the refusal is not a
    // permanent loss of the index
    fs::set_permissions(&named, fs::Permissions::from_mode(0o700)).unwrap();
    assert_eq!(
        search_in(&named)["freshness"]["source"].as_str(),
        Some("index"),
        "the index did not come back after chmod 700"
    );
}

/// A **default** per-scope index directory that already exists and is permissive is
/// tightened to `0700`, not left as it is (WS-FIX-11). The operator named nothing
/// here, so the directory is ours at any mode; round 2 found that restricting the
/// tightening to freshly created directories left an existing one exactly as wide,
/// which is a regression against the behaviour before this row.
#[test]
fn an_existing_permissive_default_index_dir_is_tightened() {
    use std::os::unix::fs::PermissionsExt;
    let r = repo(&[("a.ts", "export function a() {}\n")]);
    // no --index-dir and no XMUSTARD_INDEX_DIR: the default per-scope directory, which
    // the build reports so the test does not have to re-derive it
    let out = run(&["index", "build", r.path().to_str().unwrap()]);
    let rep = ok_json(&out);
    let scope = PathBuf::from(rep["index_path"].as_str().unwrap())
        .parent()
        .expect("an index path has a directory")
        .to_path_buf();
    assert_eq!(
        fs::metadata(&scope).unwrap().permissions().mode() & 0o777,
        0o700,
        "a directory the core created is not private"
    );

    // widened behind the build, the way another local user or a careless umask would
    fs::set_permissions(&scope, fs::Permissions::from_mode(0o777)).unwrap();
    assert_eq!(
        fs::metadata(&scope).unwrap().permissions().mode() & 0o777,
        0o777
    );
    ok_json(&run(&["index", "build", r.path().to_str().unwrap()]));
    assert_eq!(
        fs::metadata(&scope).unwrap().permissions().mode() & 0o777,
        0o700,
        "an existing default index directory was left world-writable"
    );
    // the store inside it is owner-only too, which is where the facts live
    assert_eq!(
        fs::metadata(scope.join(xmustard_core::index::DB_FILE))
            .unwrap()
            .permissions()
            .mode()
            & 0o777,
        0o600
    );
}
