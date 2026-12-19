//! WS-36 contracts of symbol navigation: the name-path grammar (relative, absolute,
//! overload index, substring, kinds, path scope), bodies and doc comments sliced from
//! the working tree and never stored, the ambiguity envelope and refine map, file and
//! directory overviews with depth, and a symbol's context grouped by relation with its
//! reference lines, snippets and epistemic envelope.

use std::fs;
use std::path::Path;
use std::process::Command;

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
    fs::write(p, content).unwrap();
}

const STORE_GO: &str = "package svc\n\n// Store keeps entries.\ntype Store struct {\n\titems map[string]int\n}\n\n// Capture records one entry.\n// It returns the new count.\nfunc (s *Store) Capture(key string) int {\n\ts.items[key]++\n\treturn len(s.items)\n}\n\n// Capture is also a free function.\nfunc Capture(key string) int { return NewStore().Capture(key) }\n\nfunc NewStore() *Store { return &Store{items: map[string]int{}} }\n";

/// Go (resolved), TypeScript (resolved) and Python (name matches only).
fn fixture() -> TempDir {
    let dir = TempDir::new().unwrap();
    let root = dir.path();
    write(root, "svc/store.go", STORE_GO);
    write(
        root,
        "svc/server.go",
        "package svc\n\nfunc Serve() int {\n\tst := NewStore()\n\treturn st.Capture(\"a\") + Capture(\"b\")\n}\n",
    );
    write(
        root,
        "web/widget.ts",
        "export class Widget {\n  render(): number { return 1; }\n}\nexport function render(): number { return new Widget().render(); }\n",
    );
    write(
        root,
        "rb/app.rb",
        "def handler(x)\n  x\nend\n\ndef handler(x, y)\n  x + y\nend\n\nclass Service\n  def run\n    handler(1, 2)\n  end\n\n  def helper\n    self.run\n  end\nend\n",
    );
    git(root, &["init", "-q"]);
    git(root, &["config", "user.email", "t@t"]);
    git(root, &["config", "user.name", "t"]);
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", "c"]);
    run(&["index", "build", root.to_str().unwrap()]);
    dir
}

fn run(args: &[&str]) -> Value {
    let out = Command::new(BIN).args(args).output().unwrap();
    assert!(
        out.status.success(),
        "{args:?}: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    serde_json::from_slice(&out.stdout).unwrap()
}

fn nav(sub: &str, root: &Path, flags: &[&str], arg: &str) -> Value {
    let mut args = vec!["symbolgraph", sub];
    args.extend_from_slice(flags);
    args.extend_from_slice(&[root.to_str().unwrap(), "ws", arg]);
    run(&args)
}

fn name_paths(v: &Value, key: &str) -> Vec<String> {
    v[key]
        .as_array()
        .unwrap_or(&Vec::new())
        .iter()
        .map(|s| s["name_path"].as_str().unwrap().to_string())
        .collect()
}

#[test]
fn name_path_grammar_fixtures() {
    let r = fixture();
    let root = r.path();
    // a bare name matches every container, ranked; two symbols is ambiguous
    let all = nav("find-symbol", root, &[], "Capture");
    assert_eq!(all["total"], 2, "{all}");
    assert_eq!(all["ambiguous"], true);
    let mut got = name_paths(&all, "symbols");
    got.sort();
    assert_eq!(got, ["Capture", "Store/Capture"]);
    for s in all["symbols"].as_array().unwrap() {
        assert!(s["uid"].as_str().unwrap().contains(":svc/store.go:"), "{s}");
        assert!(s["relevance"].as_f64().unwrap() > 0.9, "{s}");
        assert!(s.get("body").is_none() && s.get("info").is_none(), "{s}");
    }
    assert_eq!(all["freshness"]["source"], "index", "{all}");
    // relative: the container chain ends with Store
    let rel = nav("find-symbol", root, &[], "Store/Capture");
    assert_eq!(name_paths(&rel, "symbols"), ["Store/Capture"]);
    assert_eq!(rel["ambiguous"], false);
    // absolute: the top-level Capture only
    let abs = nav("find-symbol", root, &[], "/Capture");
    assert_eq!(name_paths(&abs, "symbols"), ["Capture"]);
    // overload index: the second handler in source order
    let second = nav("find-symbol", root, &[], "handler[1]");
    assert_eq!(second["total"], 1, "{second}");
    assert_eq!(second["symbols"][0]["lines"][0], 5, "{second}");
    let first = nav("find-symbol", root, &[], "handler[0]");
    assert_eq!(first["symbols"][0]["lines"][0], 1, "{first}");
    // substring, case-insensitive, on the last segment
    let sub = nav("find-symbol", root, &["--substring"], "captur");
    assert_eq!(sub["total"], 2, "{sub}");
    assert!(nav("find-symbol", root, &[], "captur")["total"] == 0);
    // kinds include and exclude
    let only_fn = nav("find-symbol", root, &["--kinds=-Method"], "Capture");
    assert_eq!(name_paths(&only_fn, "symbols"), ["Capture"]);
    let only_method = nav("find-symbol", root, &["--kinds=method"], "Capture");
    assert_eq!(name_paths(&only_method, "symbols"), ["Store/Capture"]);
    // path scope
    let web = nav("find-symbol", root, &["--path-glob=web/**"], "render");
    assert!(web["total"].as_u64().unwrap() >= 1, "{web}");
    assert!(
        web["symbols"]
            .as_array()
            .unwrap()
            .iter()
            .all(|s| s["path"] == "web/widget.ts")
    );
    // depth lists children
    let deep = nav("find-symbol", root, &["--depth=1"], "Service");
    assert_eq!(
        name_paths(&deep["symbols"][0], "children"),
        ["Service/run", "Service/helper"]
    );
}

#[test]
fn bodies_are_sliced_from_the_working_tree() {
    let r = fixture();
    let root = r.path();
    let v = nav(
        "find-symbol",
        root,
        &["--include-body", "--include-info"],
        "Store/Capture",
    );
    let s = &v["symbols"][0];
    assert!(
        s["body"].as_str().unwrap().contains("s.items[key]++"),
        "{s}"
    );
    assert!(
        s["body"]
            .as_str()
            .unwrap()
            .starts_with("func (s *Store) Capture"),
        "{s}"
    );
    assert!(
        s["info"]["signature"]
            .as_str()
            .unwrap()
            .starts_with("func (s *Store) Capture(key string) int"),
        "{s}"
    );
    assert!(
        s["info"]["doc"]
            .as_str()
            .unwrap()
            .contains("Capture records one entry."),
        "{s}"
    );
    // an edit the index has not seen withholds the body instead of showing stale bytes
    write(
        root,
        "svc/store.go",
        &STORE_GO.replace("s.items[key]++", "s.items[key] += 2"),
    );
    let v = nav("find-symbol", root, &["--include-body"], "Store/Capture");
    let s = &v["symbols"][0];
    assert!(s.get("body").is_none(), "{s}");
    assert_eq!(s["unavailable"], "file changed since it was indexed");
    // the store holds no body text under the default retention
    let db = run(&["index", "stats", root.to_str().unwrap()]);
    let path = db["index_path"].as_str().unwrap().to_string();
    let conn = rusqlite::Connection::open(path).unwrap();
    let stored: i64 = conn
        .query_row("SELECT count(*) FROM chunk_text", [], |r| r.get(0))
        .unwrap();
    assert_eq!(stored, 0);
}

#[test]
fn ambiguous_names_return_ranked_candidates_and_a_refine_map() {
    let r = fixture();
    let v = nav("find-symbol", r.path(), &["--max-matches=1"], "Capture");
    assert_eq!(v["total"], 2, "{v}");
    assert_eq!(v["total_candidates"], 2);
    assert_eq!(v["candidates_truncated"], true);
    assert_eq!(v["symbols"].as_array().unwrap().len(), 1);
    assert_eq!(v["omitted"], 1);
    let mut refine: Vec<String> = v["refine"]["svc/store.go"]
        .as_array()
        .unwrap()
        .iter()
        .map(|x| x.as_str().unwrap().to_string())
        .collect();
    refine.sort();
    assert_eq!(refine, ["Capture", "Store/Capture"]);
    let next = nav(
        "find-symbol",
        r.path(),
        &["--max-matches=1", "--offset=1"],
        "Capture",
    );
    assert_eq!(next["symbols"].as_array().unwrap().len(), 1);
    assert_ne!(next["symbols"][0]["uid"], v["symbols"][0]["uid"]);
    // the context of an ambiguous name lists candidates with their UIDs
    let ctx = nav("context", r.path(), &[], "Capture");
    assert_eq!(ctx["found"], false, "{ctx}");
    assert_eq!(ctx["ambiguous"], true);
    assert_eq!(ctx["candidates"].as_array().unwrap().len(), 2);
}

#[test]
fn file_and_directory_overviews() {
    let r = fixture();
    let root = r.path();
    let f = nav("overview", root, &["--depth=1"], "svc/store.go");
    assert_eq!(f["kind"], "file", "{f}");
    assert_eq!(f["depth"], 1);
    assert_eq!(f["symbols_by_kind"]["Function"], 2, "{f}");
    let store = f["symbols"]
        .as_array()
        .unwrap()
        .iter()
        .find(|s| s["name_path"] == "Store")
        .unwrap();
    assert_eq!(
        name_paths(store, "children"),
        ["Store/items", "Store/Capture"],
        "{f}"
    );
    assert!(store["lines"][0].as_u64().unwrap() <= 4);
    let flat = nav("overview", root, &["--depth=0"], "svc/store.go");
    assert!(
        flat["symbols"]
            .as_array()
            .unwrap()
            .iter()
            .all(|s| s.get("children").is_none()),
        "{flat}"
    );
    let d = nav("overview", root, &[], "svc");
    assert_eq!(d["kind"], "directory", "{d}");
    assert_eq!(d["files_total"], 2);
    let files: Vec<&str> = d["files"]
        .as_array()
        .unwrap()
        .iter()
        .map(|f| f["path"].as_str().unwrap())
        .collect();
    assert_eq!(files, ["svc/server.go", "svc/store.go"]);
    assert!(
        d["files"][1]["symbols_by_kind"]["Function"]
            .as_u64()
            .unwrap()
            >= 2
    );
    let top = nav("overview", root, &[], ".");
    let dirs: Vec<&str> = top["dirs"]
        .as_array()
        .unwrap()
        .iter()
        .map(|x| x["path"].as_str().unwrap())
        .collect();
    assert_eq!(dirs, ["rb", "svc", "web"], "{top}");
    assert_eq!(nav("overview", root, &[], "nope")["kind"], "not_indexed");
    assert_eq!(nav("overview", root, &[], "sv")["kind"], "not_indexed");
}

#[test]
fn context_groups_references_by_relation() {
    let r = fixture();
    let root = r.path();
    let ctx = nav("context", root, &["--include-content"], "Store/Capture");
    assert_eq!(ctx["found"], true, "{ctx}");
    assert!(ctx["symbol"]["content"].is_null());
    assert!(
        ctx["symbol"]["body"]
            .as_str()
            .unwrap()
            .contains("s.items[key]++"),
        "{ctx}"
    );
    let serve = ctx["incoming"]
        .as_array()
        .unwrap()
        .iter()
        .find(|e| e["name_path"] == "Serve")
        .unwrap_or_else(|| panic!("Serve calls Store.Capture: {ctx}"));
    assert_eq!(serve["relation"], "CALLS");
    assert_eq!(serve["layer"], 1);
    assert_eq!(serve["line"], 5, "{serve}");
    assert!(
        serve["snippet"]
            .as_str()
            .unwrap()
            .contains("5: \treturn st.Capture"),
        "{serve}"
    );
    assert_eq!(serve["provenance"], "scope");
    assert!(ctx["incoming_by_relation"]["CALLS"].as_u64().unwrap() >= 1);
    assert_eq!(ctx["epistemic"]["resolved_language"], true);
    // by UID
    let uid = ctx["symbol"]["uid"].as_str().unwrap().to_string();
    let by_uid = nav("context", root, &[], &uid);
    assert_eq!(by_uid["symbol"]["uid"], uid.as_str());
    // outgoing and deeper layers
    let chain = nav("context", root, &["--chain-depth=1"], "/Capture");
    assert!(
        chain["outgoing"]
            .as_array()
            .unwrap()
            .iter()
            .any(|e| e["name_path"] == "NewStore"),
        "{chain}"
    );
    assert!(
        chain["incoming"]
            .as_array()
            .unwrap()
            .iter()
            .all(|e| e["layer"].as_u64().unwrap() <= 2)
    );
    // a language without the resolver (Ruby): name matches, a lower bound
    let py = nav("context", root, &[], "Service/run");
    let helper = py["incoming"]
        .as_array()
        .unwrap()
        .iter()
        .find(|e| e["name_path"] == "Service/helper")
        .unwrap_or_else(|| panic!("helper calls run: {py}"));
    assert_eq!(helper["provenance"], "lexical");
    assert_eq!(helper["relation"], "CALLS");
    assert_eq!(py["epistemic"]["completeness"], "lower_bound");
    assert_eq!(py["epistemic"]["resolved_language"], false);
    assert_eq!(nav("context", root, &[], "Nope")["found"], false);
    // a type's members are its outgoing HAS_METHOD and HAS_PROPERTY edges
    let store = nav("context", root, &[], "/Store");
    let rel = |name: &str| -> Vec<String> {
        store["outgoing"]
            .as_array()
            .unwrap()
            .iter()
            .filter(|e| e["name_path"] == name)
            .map(|e| e["relation"].as_str().unwrap().to_string())
            .collect()
    };
    assert!(
        rel("Store/Capture").contains(&"HAS_METHOD".to_string()),
        "{store}"
    );
    assert!(
        rel("Store/items").contains(&"HAS_PROPERTY".to_string()),
        "{store}"
    );
    assert!(
        store["outgoing_by_relation"]["HAS_METHOD"]
            .as_u64()
            .unwrap()
            >= 1
    );
}

// C-FRAMES.2: `--edges-only` answers the same edges and envelope as the full read, and
// nothing that reads a file or computes complexity: no signature, no snippets, no
// complexity (inside the service that would start a one-shot child), so the task
// search's neighbour lane costs index reads alone.
#[test]
fn an_edges_only_context_reads_no_file_and_no_complexity() {
    let r = fixture();
    let root = r.path();
    write(root, "svc/route.go", ROUTE_GO);
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", "route"]);
    run(&["index", "build", root.to_str().unwrap()]);
    let full = nav("context", root, &[], "Store/Capture");
    let edges = nav("context", root, &["--edges-only"], "Store/Capture");
    assert_eq!(edges["found"], true, "{edges}");
    assert_eq!(edges["edges_only"], true, "{edges}");
    assert!(full.get("edges_only").is_none(), "{full}");
    for k in [
        "incoming",
        "outgoing",
        "incoming_by_relation",
        "outgoing_by_relation",
        "epistemic",
    ] {
        let strip = |v: &Value| -> Value {
            let mut v = v[k].clone();
            if let Some(a) = v.as_array_mut() {
                for e in a {
                    e.as_object_mut().unwrap().remove("snippet");
                }
            }
            v
        };
        assert_eq!(strip(&edges), strip(&full), "{k} differs");
    }
    let serve = edges["incoming"]
        .as_array()
        .unwrap()
        .iter()
        .find(|e| e["name_path"] == "Serve")
        .unwrap_or_else(|| panic!("Serve calls Store.Capture: {edges}"));
    assert_eq!(serve["line"], 5, "{serve}");
    assert!(serve.get("snippet").is_none(), "{serve}");
    assert!(full["symbol"].get("info").is_some(), "{full}");
    assert!(edges["symbol"].get("info").is_none(), "{edges}");
    // a measured callable: the full read computes its complexity, the edge read does not
    assert!(
        nav("context", root, &[], "/Route")
            .get("complexity")
            .is_some()
    );
    let route = nav("context", root, &["--edges-only"], "/Route");
    assert_eq!(route["found"], true, "{route}");
    assert!(route.get("complexity").is_none(), "{route}");
    assert!(route.get("complexity_unavailable").is_none(), "{route}");
}

// C-FRAMES.2 review: a resolved incoming edge's line is the referrer's first reference
// of the kind the edge was built from. Handle reads NewStore as a value (line 4, a USES
// edge) before it calls it (line 6, the CALLS edge): the CALLS edge sits on the call, not
// on the earlier read, so a caller is never said to call the symbol on a line that does
// not.
#[test]
fn a_resolved_edge_sits_on_a_reference_of_its_own_kind() {
    let r = fixture();
    let root = r.path();
    write(
        root,
        "svc/handle.go",
        "package svc\n\nfunc Handle() int {\n\tvar f = NewStore\n\t_ = f\n\treturn len(NewStore().items)\n}\n",
    );
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", "handle"]);
    run(&["index", "build", root.to_str().unwrap()]);
    let ctx = nav("context", root, &["--edges-only"], "/NewStore");
    assert_eq!(ctx["found"], true, "{ctx}");
    let line = |relation: &str| -> Value {
        ctx["incoming"]
            .as_array()
            .unwrap()
            .iter()
            .find(|e| e["name_path"] == "Handle" && e["relation"] == relation)
            .unwrap_or_else(|| panic!("Handle has a {relation} edge to NewStore: {ctx}"))["line"]
            .clone()
    };
    assert_eq!(line("CALLS"), 6, "the call, not the earlier read: {ctx}");
    assert_eq!(line("USES"), 4, "the read: {ctx}");
}

// C-FRAMES.2 review: a caller that binds the symbol through an import alias (TS
// `import { allowRequest as ar }`, Python `from m import allow as a`) holds no reference
// to the symbol's own name; its CALLS edge still sits on the call through the alias, read
// from the edge's `via`. A caller that calls a namesake method (`g.NewStore()`, line 9)
// before the symbol (`NewStore()`, line 10) cannot be placed by its references, which do
// not record what they bound: it keeps its declaration line (7), marked
// `line_is_declaration`, and is never said to call the symbol on the namesake's line.
#[test]
fn a_caller_is_placed_through_its_alias_and_never_on_a_namesakes_call() {
    let r = fixture();
    let root = r.path();
    write(
        root,
        "web/bucket.ts",
        "export function allowRequest(): boolean {\n  return true;\n}\n",
    );
    write(
        root,
        "web/consumer.ts",
        "import { allowRequest as ar } from './bucket';\n\nexport function consumeToken(): void {\n  const n = 1;\n  ar();\n}\n",
    );
    write(root, "pkg/__init__.py", "");
    write(root, "pkg/bucket.py", "def allow():\n    return True\n");
    write(
        root,
        "pkg/consumer.py",
        "from pkg.bucket import allow as a\n\n\ndef consume():\n    x = 1\n    a()\n",
    );
    write(
        root,
        "svc/gate.go",
        "package svc\n\ntype gate struct{}\n\nfunc (gate) NewStore() int { return 0 }\n\nfunc Admit() {\n\tvar g gate\n\tg.NewStore()\n\tNewStore()\n}\n",
    );
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", "callers"]);
    run(&["index", "build", root.to_str().unwrap()]);
    let caller = |target: &str, name: &str| -> Value {
        let ctx = nav("context", root, &["--edges-only"], target);
        assert_eq!(ctx["found"], true, "{ctx}");
        ctx["incoming"]
            .as_array()
            .unwrap()
            .iter()
            .find(|e| e["name_path"] == name && e["relation"] == "CALLS")
            .unwrap_or_else(|| panic!("{name} calls {target}: {ctx}"))
            .clone()
    };
    let ts = caller("/allowRequest", "consumeToken");
    assert_eq!(ts["provenance"], "scope", "{ts}");
    assert_eq!(ts["line"], 5, "the call through the alias: {ts}");
    assert!(ts.get("line_is_declaration").is_none(), "{ts}");
    let py = caller("/allow", "consume");
    assert_eq!(py["line"], 6, "the call through the alias: {py}");
    assert!(py.get("line_is_declaration").is_none(), "{py}");
    let go = caller("/NewStore", "Admit");
    assert_eq!(
        go["line"], 7,
        "the declaration, not the namesake's call: {go}"
    );
    assert_eq!(go["line_is_declaration"], true, "{go}");
}

// C-FRAMES.2: the proof counts every name the referrer's file binds the symbol by. A
// caller that imports it under two aliases, `a` (the edge's via) and `b`, and calls a
// namesake `x.a()` first is not placed on that call: its `b()` is a candidate too, so
// its three candidate lines do not prove the first bound one, and it keeps its
// declaration line (5). A type's HAS_METHOD edge to its method is built by no
// reference: it sits on the type's declaration (1), never on a line of the class body
// that names the method.
#[test]
fn a_second_alias_and_a_member_edge_keep_the_declaration_line() {
    let r = fixture();
    let root = r.path();
    write(
        root,
        "web/limit.ts",
        "export function allow(): boolean {\n  return true;\n}\n",
    );
    write(
        root,
        "web/other.ts",
        "export class Other {\n  a(): void {}\n}\n",
    );
    write(
        root,
        "web/caller.ts",
        "import { allow as a } from './limit';\nimport { allow as b } from './limit';\nimport { Other } from './other';\n\nexport function caller(x: Other): void {\n  x.a();\n  a();\n  b();\n}\n",
    );
    write(root, "pkg/__init__.py", "");
    write(
        root,
        "pkg/box.py",
        "class Box:\n    def run(self):\n        return 1\n\n    print(run)\n",
    );
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", "aliases"]);
    run(&["index", "build", root.to_str().unwrap()]);
    let incoming = |target: &str, name: &str, relation: &str| -> Value {
        let ctx = nav("context", root, &["--edges-only"], target);
        assert_eq!(ctx["found"], true, "{ctx}");
        ctx["incoming"]
            .as_array()
            .unwrap()
            .iter()
            .find(|e| e["name_path"] == name && e["relation"] == relation)
            .unwrap_or_else(|| panic!("{name} {relation} {target}: {ctx}"))
            .clone()
    };
    let ts = incoming("/allow", "caller", "CALLS");
    assert_eq!(ts["provenance"], "scope", "{ts}");
    assert_eq!(ts["weight"], 2, "a() and b() are bound, x.a() is not: {ts}");
    assert_eq!(ts["line"], 5, "the declaration, not x.a(): {ts}");
    assert_eq!(ts["line_is_declaration"], true, "{ts}");
    let member = incoming("Box/run", "Box", "HAS_METHOD");
    assert_eq!(member["line"], 1, "the type's declaration: {member}");
    assert_eq!(member["line_is_declaration"], true, "{member}");
}

const ROUTE_GO: &str = "package svc\n\nfunc Route(kind string, n int) int {\n\tif kind == \"a\" {\n\t\tfor i := 0; i < n; i++ {\n\t\t\tif i%2 == 0 && i > 2 {\n\t\t\t\tn--\n\t\t\t}\n\t\t}\n\t} else {\n\t\tn++\n\t}\n\treturn n\n}\n";

const BROKEN_PY: &str = "def broken(a):\n    if a:\n        return 1\n    x = 1 +\n    return x\n";

// H-COMPLEX: explain symbol= reports a callable's stored complexity, its rank among
// the callables of its language and the heaviest increments, recomputed from the file
// while it still hashes to its indexed blob.
#[test]
fn context_reports_a_callables_complexity_with_its_breakdown() {
    let r = fixture();
    let root = r.path();
    write(root, "svc/route.go", ROUTE_GO);
    // a file past the segmented bound is extracted lexically: its callables are not
    // measured
    let mut big = String::from("package svc\n\nfunc Big(a bool) {\n\tif a {\n\t}\n}\n");
    while big.len() <= xmustard_core::index::extract::MAX_SEGMENTED_BYTES {
        big.push_str("// padding past the parse bounds\n");
    }
    write(root, "svc/big.go", &big);
    // a file that parsed with errors is measured from its partial tree: a lower bound
    write(root, "svc/broken.py", BROKEN_PY);
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", "route"]);
    run(&["index", "build", root.to_str().unwrap()]);
    let ctx = nav("context", root, &[], "/Route");
    assert_eq!(ctx["found"], true, "{ctx}");
    assert!(ctx.get("complexity_unavailable").is_none(), "{ctx}");
    let c = &ctx["complexity"];
    assert!(c.get("lower_bound").is_none(), "{c}");
    let broken = nav("context", root, &[], "/broken");
    assert_eq!(broken["found"], true, "{broken}");
    assert_eq!(
        broken["complexity"]["lower_bound"],
        "the file parsed with errors: a branch inside an error region is not counted",
        "{broken}"
    );
    assert_eq!(c["cyclomatic"], 5, "{c}");
    assert_eq!(c["cognitive"], 8, "{c}");
    assert_eq!(c["max_nesting"], 3, "{c}");
    assert_eq!(c["params"], 2, "{c}");
    assert_eq!(c["loc"], 12, "{c}");
    // Serve, NewStore, both Captures and Route: four of five Go callables are simpler
    assert_eq!(c["cognitive_percentile"], 80, "{c}");
    let got: Vec<(u64, String, u64)> = c["contributions"]
        .as_array()
        .unwrap()
        .iter()
        .map(|x| {
            (
                x["line"].as_u64().unwrap(),
                x["kind"].as_str().unwrap().to_string(),
                x["weight"].as_u64().unwrap(),
            )
        })
        .collect();
    let want: Vec<(u64, String, u64)> = [
        (6, "if", 3),
        (5, "loop", 2),
        (4, "if", 1),
        (6, "logical", 1),
        (10, "else", 1),
    ]
    .into_iter()
    .map(|(l, k, w)| (l, k.to_string(), w))
    .collect();
    assert_eq!(got, want, "{c}");
    assert!(c.get("contributions_unavailable").is_none(), "{c}");
    // the simplest callable ranks at 0; a type has no complexity
    let simple = nav("context", root, &[], "/NewStore");
    assert_eq!(simple["complexity"]["cognitive"], 0, "{simple}");
    assert_eq!(simple["complexity"]["cognitive_percentile"], 0, "{simple}");
    let store = nav("context", root, &[], "/Store");
    assert!(store.get("complexity").is_none(), "{store}");
    assert!(store.get("complexity_unavailable").is_none(), "{store}");
    // a callable the index did not measure says why instead of going silent
    let unmeasured = nav("context", root, &[], "/Big");
    assert_eq!(unmeasured["found"], true, "{unmeasured}");
    assert!(unmeasured.get("complexity").is_none(), "{unmeasured}");
    assert_eq!(
        unmeasured["complexity_unavailable"],
        "not measured: the file was extracted lexically (past the parse bounds, or no grammar \
         in this build)",
        "{unmeasured}"
    );
    // an edit the index has not seen keeps the indexed numbers but withholds the
    // breakdown, which would explain other bytes
    write(root, "svc/route.go", &ROUTE_GO.replace("n++", "n += 2"));
    let stale = nav("context", root, &[], "/Route");
    assert_eq!(stale["complexity"]["cognitive"], 8, "{stale}");
    assert!(
        stale["complexity"].get("contributions").is_none(),
        "{stale}"
    );
    assert_eq!(
        stale["complexity"]["contributions_unavailable"],
        "file changed since it was indexed"
    );
}

// G-SEGPARSE: the breakdown re-parses a file under the parse bounds the index was
// built with (stored in its meta), not the defaults. Built with a raised
// `--max-parse-bytes`, a 70 KiB function is parsed whole and measured; under the default
// bounds it would be a lexical window, and explain would withhold its contributions.
#[test]
fn context_recomputes_complexity_under_the_index_parse_bounds() {
    let r = fixture();
    let root = r.path();
    let mut giant =
        String::from("package svc\n\nfunc Giant(a int) int {\n\tif a > 0 {\n\t\ta--\n\t}\n");
    while giant.len() < 70 << 10 {
        giant.push_str(&format!("\t{}a++\n", " ".repeat(100)));
    }
    giant.push_str("\treturn a\n}\n");
    assert!(giant.len() > xmustard_core::index::extract::DEFAULT_MAX_PARSE_BYTES);
    write(root, "svc/giant.go", &giant);
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", "giant"]);
    run(&[
        "index",
        "build",
        root.to_str().unwrap(),
        "--max-parse-bytes",
        "131072",
    ]);
    let ctx = nav("context", root, &[], "/Giant");
    assert_eq!(ctx["found"], true, "{ctx}");
    let c = &ctx["complexity"];
    assert!(c.get("contributions_unavailable").is_none(), "{c}");
    let kinds: Vec<&str> = c["contributions"]
        .as_array()
        .unwrap_or_else(|| panic!("{ctx}"))
        .iter()
        .map(|x| x["kind"].as_str().unwrap())
        .collect();
    assert_eq!(kinds, ["if"], "{c}");
}

// G-SEGPARSE: in a file parsed in windows (segmentation turned on by the operator's
// environment; it is off by default) with one window extracted lexically, explain
// names the window as a cause only when it can be one. A 70 KiB function is lexical for
// its range under the default bounds, so it is told its window was lexical; an interface
// method in a window that parsed has a signature hash, so it is told it has no body.
#[test]
fn an_unmeasured_callable_names_its_lexical_window_only_when_it_lies_in_one() {
    let r = fixture();
    let root = r.path();
    let mut giant = String::from(
        "package svc\n\n// Doer does.\ntype Doer interface {\n\tDo(x int) int\n}\n\nfunc Small(a int) int {\n\tif a > 0 {\n\t\treturn a\n\t}\n\treturn 0\n}\n\nfunc Giant(a int) int {\n\tif a > 0 {\n\t\ta--\n\t}\n",
    );
    while giant.len() < 70 << 10 {
        giant.push_str(&format!("\t{}a++\n", " ".repeat(100)));
    }
    giant.push_str("\treturn a\n}\n");
    assert!(giant.len() > xmustard_core::index::extract::DEFAULT_MAX_PARSE_BYTES);
    write(root, "svc/giant.go", &giant);
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", "giant"]);
    let out = Command::new(BIN)
        .args(["index", "build", root.to_str().unwrap()])
        .env("XMUSTARD_INDEX_MAX_SEGMENTED_BYTES", "524288")
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );
    let rep: Value = serde_json::from_slice(&out.stdout).unwrap();
    assert_eq!(
        rep["coverage"]["language_support"]["go"]["partial_lexical"], 1,
        "{rep}"
    );
    // the window that parsed measured its body
    let small = nav("context", root, &[], "/Small");
    assert_eq!(small["complexity"]["cognitive"], 1, "{small}");
    let lexical = nav("context", root, &[], "/Giant");
    assert_eq!(lexical["found"], true, "{lexical}");
    assert!(lexical.get("complexity").is_none(), "{lexical}");
    assert_eq!(
        lexical["complexity_unavailable"],
        "not measured: a declaration without a body, one the complexity walk could not \
         place, or one in a window of the file that was extracted lexically (past the parse \
         bounds, or a window the parser could not read)",
        "{lexical}"
    );
    let bodyless = nav("context", root, &[], "Doer/Do");
    assert_eq!(bodyless["found"], true, "{bodyless}");
    assert!(bodyless.get("complexity").is_none(), "{bodyless}");
    assert_eq!(
        bodyless["complexity_unavailable"],
        "not measured: a declaration without a body, or one the complexity walk could not \
         place",
        "{bodyless}"
    );
    // impact names the lexical window among its coverage causes (`coverage:<reason>`
    // for every loss reason the index records), so its answer is a lower bound
    let impact = nav("impact", root, &[], "Small");
    assert_eq!(
        impact["epistemic"]["causes"]["coverage:partial_lexical"], 1,
        "{impact}"
    );
    assert_eq!(
        impact["epistemic"]["completeness"], "lower_bound",
        "{impact}"
    );
}

// H-COMPLEX: a store of the previous schema (no `symbols.metrics`) is still read until
// its next update rebuilds it. explain symbol= answers from it without `complexity`
// and says why, and the store's content digest still reads.
#[test]
fn an_older_store_answers_context_without_complexity() {
    let r = fixture();
    let root = r.path();
    write(root, "svc/route.go", ROUTE_GO);
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", "route"]);
    run(&["index", "build", root.to_str().unwrap()]);
    let current = nav("context", root, &[], "/Route");
    assert_eq!(current["complexity"]["cognitive"], 8, "{current}");
    assert!(current.get("degradations").is_none(), "{current}");
    let stats = run(&["index", "stats", root.to_str().unwrap()]);
    let path = stats["index_path"].as_str().unwrap().to_string();
    let conn = rusqlite::Connection::open(path).unwrap();
    conn.execute_batch(
        "ALTER TABLE symbols DROP COLUMN metrics;
         UPDATE meta SET value = '4' WHERE key = 'schema_version';",
    )
    .unwrap();
    drop(conn);
    let old = nav("context", root, &[], "/Route");
    assert_eq!(old["found"], true, "{old}");
    assert!(old.get("complexity").is_none(), "{old}");
    assert_eq!(
        old["degradations"][0],
        format!(
            "complexity needs index schema {}; the store is schema 4 until its next update \
             rebuilds it",
            xmustard_core::index::schema::SCHEMA_VERSION
        ),
        "{old}"
    );
    assert!(old["symbol"]["name_path"].is_string(), "{old}");
    let digest = run(&["index", "stats", root.to_str().unwrap(), "--digest"]);
    assert!(digest["content_digest"].is_string(), "{digest}");
}
