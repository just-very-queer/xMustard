//! WS-14 contracts of the index query side: the graph segment equals the edges table,
//! queries on it equal the legacy graph algorithms on the same edges, snapshot swaps
//! never tear a read, results carry freshness and honest coverage, and the resident
//! service stays within its memory line on a 100k-symbol resolved graph.
//!
//! Set `XMUSTARD_PARITY_FIXTURES` to a directory holding `cline` and `pi-mono` clones
//! (Apache-2.0 / MIT) to run the legacy-equality check on them too; the indexes are
//! written to a temporary directory, never into the fixtures.

use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::io::{BufReader, Read};
use std::path::{Path, PathBuf};
use std::process::{Child, ChildStdin, ChildStdout, Command, Stdio};
use std::sync::atomic::{AtomicBool, AtomicU32, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use rusqlite::{Connection, OpenFlags, params};
use serde_json::{Value, json};
use tempfile::TempDir;
use xmustard_core::index::config::IndexConfig;
use xmustard_core::index::csr::{
    self, Edge, FILE_IN, FILE_OUT, FileEdge, GraphStorage, IN, OUT, Segment,
};
use xmustard_core::index::{self, meta, reader, schema};
use xmustard_core::serve::{read_header, write_frame};
use xmustard_core::symbolgraph::{
    self as sg, GraphEdge, GraphFileNode, GraphSymbolNode, QueryGraph, SymbolGraph,
};

mod memprobe;

const BIN: &str = env!("CARGO_BIN_EXE_xmustard-core");
const INDEXED: &str = "'tree_sitter','regex','none'";

fn git(root: &Path, args: &[&str]) -> String {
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
    String::from_utf8_lossy(&out.stdout).trim().to_string()
}

fn write(root: &Path, rel: &str, content: &str) {
    let p = root.join(rel);
    fs::create_dir_all(p.parent().unwrap()).unwrap();
    fs::write(p, content).unwrap();
}

fn repo(files: &[(&str, &str)]) -> TempDir {
    let dir = TempDir::new().unwrap();
    for (rel, content) in files {
        write(dir.path(), rel, content);
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    commit(dir.path(), "c");
    dir
}

fn commit(root: &Path, msg: &str) {
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", msg]);
}

/// A temporary directory to hand the index as an operator-named `--index-dir`, created
/// `0700` at creation time so its mode does not come from the umask of whoever runs the
/// suite (WS-FIX-27). `TempDir::new` creates through `fs::create_dir`, which takes the umask's
/// bits: under a `0002` login umask the directory lands at `0775` and WS-FIX-11's refusal
/// answers a fixture that changed nothing. A umask narrows a creation-time mode and never
/// widens it, so no umask can add the group- or other-**write** bit that `classify_dir`
/// refuses (`mode & 0o022`); unlike a `chmod` after the fact, it also leaves no window in
/// which the directory is wider than the guard will accept.
///
/// `0700` is stronger than the guard needs — `classify_dir` accepts group- and other-read
/// and execute bits — and it is not the only mode the umask can produce: one clearing owner
/// bits narrows it to the complement (`0o700 & ~0o177` is `0o600`), which the owner cannot
/// traverse and which `classify_dir` does not notice, since it reads `mode & 0o022` and finds
/// nothing. That is the operator's own setting and is left as it is; the claim is that the
/// umask is no longer a source of a group- or other-write bit, not that the mode is `0o700`.
fn index_dir() -> TempDir {
    let mut b = tempfile::Builder::new();
    b.permissions(perm(0o700)).tempdir().unwrap()
}

fn perm(mode: u32) -> fs::Permissions {
    use std::os::unix::fs::PermissionsExt;
    fs::Permissions::from_mode(mode)
}

/// Run `body` in a child process whose umask is `mask`, and return its stdout.
///
/// A process-wide `umask` is not safe to set in a test binary that runs tests in
/// parallel threads, so the umask-dependent half of this row runs in a child. The child is
/// this same test binary re-invoked with `XMUSTARD_UMASK_CHILD`, so it needs no second
/// binary and no shell: the umask is set before the body runs, inside the child only.
fn under_umask(mask: u32, body: &str) -> String {
    let child = format!("umask_child_reports_the_mode_of_a_{body}");
    let out = Command::new(std::env::current_exe().unwrap())
        .arg("--exact")
        .arg(&child)
        .arg("--nocapture")
        .env("XMUSTARD_UMASK_CHILD", &child)
        .env("XMUSTARD_UMASK_OCTAL", format!("{mask:o}"))
        .env("GIT_CONFIG_NOSYSTEM", "1")
        .env("GIT_CONFIG_GLOBAL", "/dev/null")
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "umask child {child} failed: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    String::from_utf8_lossy(&out.stdout).into_owned()
}

/// Set this process's umask to `XMUSTARD_UMASK_OCTAL`, or leave it alone when that variable
/// is unset, which is how the parent run of this binary reaches this code: as a no-op.
fn adopt_umask_from_env() {
    if let Ok(octal) = std::env::var("XMUSTARD_UMASK_OCTAL") {
        let mask = u32::from_str_radix(&octal, 8).unwrap();
        // SAFETY: a single-threaded child of this test binary, before any other test thread
        // exists, so the process-global umask has no concurrent reader. `mode_t` is u16 on
        // macOS and u32 on Linux; a umask fits in 9 bits, so the narrowing is always exact.
        let mode = mask as libc::mode_t;
        unsafe {
            libc::umask(mode);
        }
    }
}

fn mode_of_dir(d: &TempDir) -> u32 {
    use std::os::unix::fs::PermissionsExt;
    fs::symlink_metadata(d.path()).unwrap().permissions().mode() & 0o777
}

/// Child of `under_umask`: the mode `index_dir` creates under the given umask.
#[test]
fn umask_child_reports_the_mode_of_a_index_dir() {
    if std::env::var("XMUSTARD_UMASK_CHILD").as_deref()
        != Ok("umask_child_reports_the_mode_of_a_index_dir")
    {
        return;
    }
    adopt_umask_from_env();
    println!("UMASK_MODE={:04o}", mode_of_dir(&index_dir()));
}

/// Child of `under_umask`: the mode a plain `TempDir` creates under the same umask. This is
/// the control: if it does not come out group-writable, the pair cannot tell an explicit
/// mode from the umask and the parent assertion proves nothing.
#[test]
fn umask_child_reports_the_mode_of_a_plain_tempdir() {
    if std::env::var("XMUSTARD_UMASK_CHILD").as_deref()
        != Ok("umask_child_reports_the_mode_of_a_plain_tempdir")
    {
        return;
    }
    adopt_umask_from_env();
    println!("UMASK_MODE={:04o}", mode_of_dir(&TempDir::new().unwrap()));
}

/// The mode `index_dir` creates at, under the umask that exposed the defect.
///
/// Both children run under the same `0o002`, the login umask that produced the failure this
/// row exists for: a plain `TempDir` lands at `0775` there and only the explicit mode keeps
/// `index_dir` at `0700`. Expected values are literals, never the result of calling the code
/// under test. Running both under one umask is what makes the pair meaningful — under `0077` a
/// plain `TempDir` is already `0700`, so `index_dir` could be a no-op without this noticing.
#[test]
fn an_index_fixture_dir_is_owner_only_whatever_the_process_umask() {
    assert_eq!(
        mode_of_dir_under(0o002, "index_dir"),
        0o700,
        "index_dir did not create 0700 under umask 0002, so a fixture's mode comes from \
         whoever logged in and WS-FIX-11's refusal is umask-dependent"
    );
    assert_eq!(
        mode_of_dir_under(0o002, "plain_tempdir"),
        0o775,
        "a plain TempDir must land at 0775 under umask 0002, otherwise this test cannot \
         tell the explicit mode from the umask and proves nothing"
    );
    // A umask that clears owner bits narrows the request too: `0o700 & ~0o177` is `0o600`,
    // and the owner can no longer traverse the directory, so a fixture using it would fail.
    // `classify_dir` does not notice — it reads `mode & 0o022` and finds nothing — so this is
    // NOT a result-independent case, and the test says so rather than implying otherwise.
    assert_eq!(
        mode_of_dir_under(0o177, "index_dir"),
        0o600,
        "umask 0177 must narrow index_dir to 0600, since mkdir applies the umask to the \
         requested mode rather than replacing it"
    );
}

/// The mode `body` creates under umask `mask`, by way of the same child helper.
fn mode_of_dir_under(mask: u32, body: &str) -> u32 {
    let out = under_umask(mask, body);
    let line = out
        .lines()
        .find_map(|l| l.trim().strip_prefix("UMASK_MODE="))
        .unwrap_or_else(|| panic!("no UMASK_MODE line in child output: {out:?}"));
    u32::from_str_radix(line.trim(), 8).unwrap()
}

/// Several languages, imports, calls, inheritance, a test file and an isolated file.
fn fixture() -> TempDir {
    repo(&[
        (
            "web/src/total.ts",
            "import { helperValue } from './helper';\nexport function computeTotal(x: number): number { return helperValue(x) + 1; }\nexport class BaseWidget { render(): number { return computeTotal(1); } }\n",
        ),
        (
            "web/src/helper.ts",
            "export function helperValue(x: number): number { return x * 2; }\nexport const unusedThing = 3;\n",
        ),
        (
            "web/src/view.ts",
            "import { BaseWidget } from './total';\nexport class FancyWidget extends BaseWidget { draw(): number { return this.render(); } }\n",
        ),
        (
            "web/src/handler.ts",
            "import { computeTotal } from './total';\nexport function handleRequest(): number { return computeTotal(2); }\n",
        ),
        (
            "web/src/total.test.ts",
            "import { computeTotal } from './total';\nexport function checkTotal(): boolean { return computeTotal(1) === 3; }\n",
        ),
        (
            "svc/engine.go",
            "package svc\n\nfunc EngineStart() int { return EngineHelper(1) }\n\nfunc EngineHelper(a int) int { return a + 1 }\n",
        ),
        (
            "svc/server.go",
            "package svc\n\nfunc ServeRequests() int { return EngineStart() }\n",
        ),
        (
            "core/src/lib.rs",
            "pub fn parse_input(s: &str) -> usize { s.len() }\npub struct InputParser {}\n",
        ),
        (
            "core/src/main.rs",
            "fn run_parser() -> usize { parse_input(\"x\") }\n",
        ),
        (
            "lonely/alone.go",
            "package lonely\n\nfunc LonelyFunction() {}\n",
        ),
    ])
}

fn cfg_at(dir: &Path) -> IndexConfig {
    IndexConfig {
        index_dir: Some(dir.to_path_buf()),
        ..IndexConfig::default()
    }
}

/// Build the index of `root` into a fresh temporary directory; returns the store path.
fn build(root: &Path, dir: &Path) -> PathBuf {
    let r = index::build(root, &cfg_at(dir)).unwrap();
    PathBuf::from(r.index_path)
}

fn ro(db: &Path) -> Connection {
    Connection::open_with_flags(db, OpenFlags::SQLITE_OPEN_READ_ONLY).unwrap()
}

// ---------------------------------------------------------------------------
// CSR equals the edges table
// ---------------------------------------------------------------------------

/// (from, to, kind, layer, weight, provenance, confidence, reason, access): the
/// segment keeps weight to u16 and reason and access in footer tables (format 2).
type EdgeKey = (u32, u32, String, String, u32, String, u8, String, String);

/// Every edge of the store, keyed by segment node ids (files by path rank, symbols by
/// id rank after the files), from SQL alone.
fn db_edges(conn: &Connection) -> Vec<EdgeKey> {
    let files: Vec<i64> = conn
        .prepare(&format!(
            "SELECT id FROM files WHERE parse_status IN ({INDEXED}) ORDER BY path"
        ))
        .unwrap()
        .query_map([], |r| r.get(0))
        .unwrap()
        .map(Result::unwrap)
        .collect();
    let file_node: BTreeMap<i64, u32> = files
        .iter()
        .enumerate()
        .map(|(i, id)| (*id, i as u32))
        .collect();
    let syms: Vec<i64> = conn
        .prepare(&format!(
            "SELECT s.id FROM symbols s JOIN files f ON f.id = s.file_id
             WHERE f.parse_status IN ({INDEXED}) ORDER BY s.id"
        ))
        .unwrap()
        .query_map([], |r| r.get(0))
        .unwrap()
        .map(Result::unwrap)
        .collect();
    let sym_node: BTreeMap<i64, u32> = syms
        .iter()
        .enumerate()
        .map(|(i, id)| (*id, files.len() as u32 + i as u32))
        .collect();
    let node = |f: i64, s: Option<i64>| match s {
        Some(s) => sym_node[&s],
        None => file_node[&f],
    };
    let mut st = conn
        .prepare(
            "SELECT src_file, src_symbol, dst_file, dst_symbol, kind, layer, weight, provenance, confidence,
               reason, coalesce(access, '') FROM edges",
        )
        .unwrap();
    let mut out: Vec<EdgeKey> = st
        .query_map([], |r| {
            Ok((
                node(r.get(0)?, r.get(1)?),
                node(r.get(2)?, r.get(3)?),
                r.get::<_, String>(4)?,
                r.get::<_, String>(5)?,
                r.get::<_, i64>(6)?.min(u16::MAX as i64) as u32,
                r.get::<_, String>(7)?,
                csr::quantize_confidence(r.get(8)?),
                r.get::<_, String>(9)?,
                r.get::<_, String>(10)?,
            ))
        })
        .unwrap()
        .map(Result::unwrap)
        .collect();
    out.sort();
    out
}

fn seg_edges(seg: &Segment, forward: bool) -> Vec<EdgeKey> {
    let adj = if forward { OUT } else { IN };
    let mut out = Vec::new();
    for (n, edges) in csr::all_edges(seg, adj).unwrap() {
        for e in edges {
            let (a, b) = if forward { (n, e.node) } else { (e.node, n) };
            out.push(key(seg, a, b, &e));
        }
    }
    out.sort();
    out
}

fn key(seg: &Segment, a: u32, b: u32, e: &Edge) -> EdgeKey {
    (
        a,
        b,
        seg.edge_kind(e.kind).to_string(),
        seg.layer(e.layer).to_string(),
        u32::from(e.weight),
        seg.provenance(e.provenance).to_string(),
        e.confidence,
        seg.reason(e.reason).to_string(),
        seg.access(e.access).to_string(),
    )
}

#[test]
fn csr_equals_the_edges_table_and_reverse_edges_mirror_it() {
    let r = fixture();
    let dir = index_dir();
    let db = build(r.path(), dir.path());
    // add typed symbol-level edges (what the resolver will write) next to the lexical
    // ones, so both node kinds are exercised
    {
        let conn = Connection::open(&db).unwrap();
        let syms: Vec<(i64, i64)> = conn
            .prepare("SELECT id, file_id FROM symbols ORDER BY id")
            .unwrap()
            .query_map([], |r| Ok((r.get(0)?, r.get(1)?)))
            .unwrap()
            .map(Result::unwrap)
            .collect();
        assert!(syms.len() > 10, "fixture has symbols");
        for (i, (s, f)) in syms.iter().enumerate() {
            for k in 1..=5 {
                let (t, tf) = syms[(i * 7 + k * 3) % syms.len()];
                conn.execute(
                    "INSERT INTO edges(src_file, dst_file, src_symbol, dst_symbol, kind, layer, weight,
                     confidence, provenance, via, reason, access)
                     VALUES (?1, ?2, ?3, ?4, ?5, 'structure', ?6, 0.93, 'resolved', '[]', ?7, ?8)",
                    params![
                        f,
                        tf,
                        s,
                        t,
                        ["calls", "accesses", "has_method"][k % 3],
                        k as i64,
                        ["import", "declaration"][k % 2],
                        (k % 3 == 1).then_some(["read", "write"][k % 2]),
                    ],
                )
                .unwrap();
            }
        }
        conn.execute(
            "UPDATE meta SET value = CAST(value AS INTEGER) + 1 WHERE key = 'generation'",
            [],
        )
        .unwrap();
    }
    index::ensure_graph_segment(&db).unwrap();
    let conn = ro(&db);
    for storage in [GraphStorage::Mem, GraphStorage::File] {
        let (seg, m) = reader::load_segment(&db, storage).unwrap();
        assert_eq!(seg.footer.generation, m.generation);
        let want = db_edges(&conn);
        assert!(want.len() > 50);
        assert_eq!(seg_edges(&seg, true), want, "forward CSR = edges table");
        assert_eq!(seg_edges(&seg, false), want, "reverse CSR mirrors it");
        assert_eq!(seg.counts().edges as usize, want.len());

        // the file projection: structure layer, self pairs dropped, weights summed
        let mut proj: BTreeMap<(u32, u32), u32> = BTreeMap::new();
        let nf = seg.counts().files;
        let file_of = |n: u32| {
            if n < nf {
                n
            } else {
                seg.symbol(n - nf).unwrap().file
            }
        };
        for (a, b, _, layer, w, _, _, _, _) in &want {
            let (fa, fb) = (file_of(*a), file_of(*b));
            if layer == "structure" && fa != fb {
                *proj.entry((fa, fb)).or_default() += w;
            }
        }
        let mut fwd = BTreeMap::new();
        let mut rev = BTreeMap::new();
        for f in 0..nf {
            for e in seg.neighbours::<FileEdge>(FILE_OUT, f).unwrap() {
                fwd.insert((f, e.file), e.weight);
            }
            for e in seg.neighbours::<FileEdge>(FILE_IN, f).unwrap() {
                rev.insert((e.file, f), e.weight);
            }
        }
        assert_eq!(fwd, proj);
        assert_eq!(rev, proj);

        // name index: every non-local symbol is found by its name
        let names: Vec<(String, String)> = conn
            .prepare(&format!(
                "SELECT n.name, f.path FROM symbols s JOIN names n ON n.id = s.name_id
                 JOIN files f ON f.id = s.file_id WHERE f.parse_status IN ({INDEXED})"
            ))
            .unwrap()
            .query_map([], |r| Ok((r.get(0)?, r.get(1)?)))
            .unwrap()
            .map(Result::unwrap)
            .collect();
        for (name, path) in names {
            let n = seg.name_id(&name).unwrap().expect("name interned");
            let files: BTreeSet<String> = seg
                .symbols_named(n)
                .unwrap()
                .into_iter()
                .map(|s| seg.file_path(seg.symbol(s).unwrap().file).unwrap())
                .collect();
            assert!(files.contains(&path), "{name} in {path}");
            assert_eq!(
                seg.file_id(&path)
                    .unwrap()
                    .map(|f| seg.file_path(f).unwrap()),
                Some(path)
            );
        }
        assert_eq!(seg.name_id("no_such_name_anywhere").unwrap(), None);
    }
}

// ---------------------------------------------------------------------------
// Queries equal the legacy algorithms on the same edges
// ---------------------------------------------------------------------------

/// The legacy graph over the store's own rows: indexed files, non-local symbols and
/// the structure-layer edges.
fn legacy_graph(conn: &Connection) -> SymbolGraph {
    let files: Vec<GraphFileNode> = conn
        .prepare(&format!(
            "SELECT path FROM files WHERE parse_status IN ({INDEXED}) ORDER BY path"
        ))
        .unwrap()
        .query_map([], |r| {
            Ok(GraphFileNode {
                path: r.get(0)?,
                symbol_count: 0,
                authority: 0,
            })
        })
        .unwrap()
        .map(Result::unwrap)
        .collect();
    let symbols: Vec<GraphSymbolNode> = conn
        .prepare(&format!(
            "SELECT n.name, s.kind, f.path, s.name_line FROM symbols s JOIN names n ON n.id = s.name_id
             JOIN files f ON f.id = s.file_id WHERE s.local = 0 AND f.parse_status IN ({INDEXED})
             ORDER BY f.path, s.ord"
        ))
        .unwrap()
        .query_map([], |r| {
            Ok(GraphSymbolNode {
                name: r.get(0)?,
                kind: r.get(1)?,
                path: r.get(2)?,
                line_start: Some(r.get::<_, i64>(3)? as usize),
            })
        })
        .unwrap()
        .map(Result::unwrap)
        .collect();
    let edges: Vec<GraphEdge> = conn
        .prepare(
            "SELECT a.path, b.path, e.kind, e.weight FROM edges e JOIN files a ON a.id = e.src_file
             JOIN files b ON b.id = e.dst_file WHERE e.layer = 'structure'",
        )
        .unwrap()
        .query_map([], |r| {
            Ok(GraphEdge {
                from_path: r.get(0)?,
                to_path: r.get(1)?,
                kind: r.get(2)?,
                weight: r.get::<_, i64>(3)? as usize,
                via_symbols: Vec::new(),
                resolution: "lexical".into(),
            })
        })
        .unwrap()
        .map(Result::unwrap)
        .collect();
    SymbolGraph {
        workspace_id: "ws".into(),
        file_count: files.len(),
        symbol_count: symbols.len(),
        edge_count: edges.len(),
        files,
        symbols,
        edges,
        flow_edges: Vec::new(),
        flow_edge_count: 0,
        coverage: Default::default(),
        generated_at: String::new(),
    }
}

fn plain<T: serde::Serialize>(v: &T) -> Value {
    let mut v = serde_json::to_value(v).unwrap();
    if let Value::Object(m) = &mut v {
        m.remove("generated_at");
    }
    v
}

/// Compare impact, trace, hotspots and clusters of the index snapshot with the legacy
/// functions over the same store. `max_names` bounds the symbols checked.
fn assert_legacy_equal(root: &Path, db: &Path, max_names: usize) -> usize {
    let conn = ro(db);
    let legacy = legacy_graph(&conn);
    let opened = reader::open_at(root, db, GraphStorage::File).unwrap();
    let snap = opened.snapshot.as_ref();
    let mut names: Vec<String> = legacy.symbols.iter().map(|s| s.name.clone()).collect();
    names.sort();
    names.dedup();
    // spread the sample over the sorted names
    let step = (names.len() / max_names.max(1)).max(1);
    let sample: Vec<&String> = names.iter().step_by(step).take(max_names).collect();
    for name in &sample {
        for depth in [1, 2, 4] {
            assert_eq!(
                plain(&snap.impact(name, depth).unwrap()),
                plain(&sg::symbol_impact(&legacy, name, depth)),
                "impact {name} depth {depth}"
            );
        }
    }
    for pair in sample.windows(2).take(60) {
        assert_eq!(
            plain(&snap.trace(pair[0], pair[1]).unwrap()),
            plain(&sg::trace_symbols(&legacy, pair[0], pair[1])),
            "trace {} -> {}",
            pair[0],
            pair[1]
        );
    }
    assert_eq!(
        plain(&snap.hotspots(50).unwrap()),
        plain(&sg::compute_hotspots(&legacy, 50))
    );
    assert_eq!(
        plain(&snap.clusters().unwrap()),
        plain(&sg::compute_clusters(&legacy))
    );
    for c in sg::compute_clusters(&legacy).iter().take(20) {
        let got = snap.cluster_of(&c.files[0]).unwrap().unwrap();
        assert_eq!(plain(&got), plain(c));
    }
    // search's inputs: the same symbols and per-file inbound weight
    let mut from_snap = Vec::new();
    snap.for_each_symbol(&mut |s| {
        from_snap.push((
            s.name.to_string(),
            s.path.to_string(),
            s.line,
            s.file_inbound,
        ))
    })
    .unwrap();
    let mut from_legacy = Vec::new();
    legacy
        .for_each_symbol(&mut |s| {
            from_legacy.push((
                s.name.to_string(),
                s.path.to_string(),
                s.line,
                s.file_inbound,
            ))
        })
        .unwrap();
    from_snap.sort();
    from_legacy.sort();
    assert_eq!(from_snap, from_legacy);
    assert_eq!(snap.symbol_count(), legacy.symbol_count());
    sample.len()
}

#[test]
fn bfs_trace_and_blast_radius_equal_the_legacy_graph_on_the_same_edges() {
    let r = fixture();
    let dir = index_dir();
    let db = build(r.path(), dir.path());
    let checked = assert_legacy_equal(r.path(), &db, 1000);
    assert!(checked > 10);
    // spot checks that the fixture exercises real paths, not empty answers
    let opened = reader::open_at(r.path(), &db, GraphStorage::File).unwrap();
    let impact = opened.snapshot.impact("helperValue", 4).unwrap();
    assert_eq!(impact.defined_in, vec!["web/src/helper.ts"]);
    let impacted: Vec<(&str, usize)> = impact
        .impacted
        .iter()
        .map(|i| (i.path.as_str(), i.distance))
        .collect();
    assert!(impacted.contains(&("web/src/total.ts", 1)), "{impacted:?}");
    assert!(
        impacted.contains(&("web/src/handler.ts", 2)),
        "{impacted:?}"
    );
    let trace = opened
        .snapshot
        .trace("ServeRequests", "EngineHelper")
        .unwrap();
    assert!(trace.found, "{trace:?}");
    assert_eq!(trace.path, vec!["svc/server.go", "svc/engine.go"]);
}

/// The same equality on the pinned Apache/MIT fixtures, when present.
#[test]
fn legacy_equality_holds_on_parity_fixtures() {
    let Some(base) = std::env::var_os("XMUSTARD_PARITY_FIXTURES").map(PathBuf::from) else {
        eprintln!("XMUSTARD_PARITY_FIXTURES unset; skipping the cline/pi-mono check");
        return;
    };
    for name in ["cline", "pi-mono"] {
        let root = base.join(name);
        if !root.join(".git").exists() {
            eprintln!("{} missing; skipped", root.display());
            continue;
        }
        let dir = index_dir();
        let db = build(&root, dir.path());
        let n = assert_legacy_equal(&root, &db, 400);
        eprintln!("{name}: legacy-equal on {n} sampled symbols");
    }
}

// ---------------------------------------------------------------------------
// Snapshot swap under concurrent readers
// ---------------------------------------------------------------------------

#[test]
fn snapshot_swap_under_concurrent_readers_never_tears_a_read() {
    let r = fixture();
    let root = fs::canonicalize(r.path()).unwrap();
    // the default location (inside this repository's .git), as the service finds it
    index::build(&root, &IndexConfig::default()).unwrap();
    let snaps = Arc::new(reader::Snapshots::new(2, GraphStorage::File));
    let stop = Arc::new(AtomicBool::new(false));
    // generation -> files the store held when it committed that generation
    let expected: Arc<Mutex<BTreeMap<i64, u32>>> = Arc::default();
    let observed: Arc<Mutex<Vec<(i64, u32)>>> = Arc::default();
    let readers: Vec<_> = (0..4)
        .map(|_| {
            let (snaps, stop, observed, root) =
                (snaps.clone(), stop.clone(), observed.clone(), root.clone());
            std::thread::spawn(move || {
                while !stop.load(Ordering::Relaxed) {
                    let o = snaps.open(&root).expect("resident snapshot");
                    let s = o.snapshot.as_ref();
                    let seg = &s.seg;
                    assert_eq!(
                        seg.footer.generation, s.generation,
                        "one generation per snapshot"
                    );
                    // forward and reverse agree within the snapshot
                    let (mut out_w, mut in_w) = (0u64, 0u64);
                    for f in 0..seg.counts().files {
                        out_w += seg
                            .neighbours::<FileEdge>(FILE_OUT, f)
                            .unwrap()
                            .iter()
                            .map(|e| e.weight as u64)
                            .sum::<u64>();
                        in_w += seg
                            .neighbours::<FileEdge>(FILE_IN, f)
                            .unwrap()
                            .iter()
                            .map(|e| e.weight as u64)
                            .sum::<u64>();
                    }
                    assert_eq!(out_w, in_w, "torn projection");
                    // a query runs to completion on the snapshot it started with
                    let (_, offsets) = seg.path_heap().unwrap();
                    assert_eq!(offsets.len() as u32, seg.counts().files + 1);
                    let impact = s.impact("computeTotal", 4).unwrap();
                    let fresh = o.freshness(impact.impacted.iter().map(|i| i.path.as_str()));
                    assert_eq!(fresh.snapshot_generation, Some(s.generation));
                    observed
                        .lock()
                        .unwrap()
                        .push((s.generation, seg.counts().files));
                }
            })
        })
        .collect();
    let db_gen = |root: &Path| {
        let o = reader::open_at(root, &locate_db(root), GraphStorage::File).unwrap();
        (o.snapshot.generation, o.snapshot.seg.counts().files)
    };
    let (g0, f0) = db_gen(&root);
    expected.lock().unwrap().insert(g0, f0);
    for i in 0..6 {
        // each generation adds one file that calls into the previous one
        write(
            &root,
            &format!("web/src/gen{i}.ts"),
            &format!(
                "import {{ computeTotal }} from './total';\nexport function generation{i}(): number {{ return computeTotal({i}); }}\n"
            ),
        );
        commit(&root, &format!("gen {i}"));
        index::update(&root, &IndexConfig::default(), None).unwrap();
        let (g, f) = db_gen(&root);
        expected.lock().unwrap().insert(g, f);
        std::thread::sleep(Duration::from_millis(30));
    }
    std::thread::sleep(Duration::from_millis(100));
    stop.store(true, Ordering::Relaxed);
    for t in readers {
        t.join().expect("a reader panicked");
    }
    let expected = expected.lock().unwrap();
    let observed = observed.lock().unwrap();
    let gens: BTreeSet<i64> = observed.iter().map(|(g, _)| *g).collect();
    assert!(gens.len() >= 2, "readers saw swaps: {gens:?}");
    for (g, files) in observed.iter() {
        assert_eq!(expected.get(g), Some(files), "generation {g} read whole");
    }
    let stats = snaps.stats();
    assert!(stats["swaps"].as_u64().unwrap() >= 1, "{stats}");
}

fn locate_db(root: &Path) -> PathBuf {
    let root = fs::canonicalize(root).unwrap();
    let git_dir = PathBuf::from(git(&root, &["rev-parse", "--absolute-git-dir"]));
    index::index_dir(&root, Some(&git_dir), &IndexConfig::default()).join(index::DB_FILE)
}

// ---------------------------------------------------------------------------
// Freshness and coverage on the tool paths
// ---------------------------------------------------------------------------

fn run_json(args: &[&str]) -> Value {
    let out = Command::new(BIN).args(args).output().unwrap();
    assert!(
        out.status.success(),
        "{args:?}: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    serde_json::from_slice(&out.stdout).unwrap()
}

fn tool_results(root: &str) -> Vec<(&'static str, Value)> {
    vec![
        (
            "search",
            run_json(&["search", root, "ws", "computeTotal", "10"]),
        ),
        (
            "impact",
            run_json(&["symbolgraph", "impact", root, "ws", "computeTotal", "4"]),
        ),
        (
            "impact-file",
            run_json(&[
                "symbolgraph",
                "impact-file",
                root,
                "ws",
                "web/src/total.ts",
                "4",
            ]),
        ),
        (
            "trace",
            run_json(&[
                "symbolgraph",
                "trace",
                root,
                "ws",
                "handleRequest",
                "helperValue",
            ]),
        ),
        (
            "explain",
            run_json(&["symbolgraph", "cluster-of", root, "ws", "web/src/total.ts"]),
        ),
    ]
}

fn statuses(root: &str) -> Vec<(&'static str, Value)> {
    tool_results(root)
        .into_iter()
        .map(|(tool, v)| (tool, v["freshness"].clone()))
        .collect()
}

#[test]
fn freshness_envelope_on_search_explain_and_impact_reports_the_commit_relation() {
    let r = fixture();
    let root = r.path().to_str().unwrap();
    // no index yet: the legacy graph answers and says so
    for (tool, f) in statuses(root) {
        assert_eq!(f["source"], "legacy_graph", "{tool}: {f}");
        assert_eq!(f["status"], "current", "{tool}: {f}");
        assert!(f.get("snapshot_generation").is_none(), "{tool}: {f}");
    }
    run_json(&["index", "build", root]);
    let indexed = git(r.path(), &["rev-parse", "HEAD"]);
    for (tool, f) in statuses(root) {
        assert_eq!(f["source"], "index", "{tool}: {f}");
        assert_eq!(f["status"], "current", "{tool}: {f}");
        assert_eq!(f["indexed_commit"], indexed.as_str());
        assert_eq!(f["head"], indexed.as_str());
        assert_eq!(f["watcher_state"], "absent");
        assert!(
            f["snapshot_generation"].as_i64().unwrap() >= 1,
            "{tool}: {f}"
        );
        assert!(f["index_version"].as_str().unwrap().starts_with("schema-"));
        assert!(f["identity_age_ms"].is_u64());
    }

    // an edit to an indexed file touches the results that list it
    fs::OpenOptions::new()
        .append(true)
        .open(r.path().join("web/src/total.ts"))
        .and_then(|mut f| std::io::Write::write_all(&mut f, b"\nexport const extra = 1;\n"))
        .unwrap();
    for (tool, f) in statuses(root) {
        let dirty: Vec<&str> = f["dirty_paths_touching_result"]
            .as_array()
            .unwrap()
            .iter()
            .map(|v| v.as_str().unwrap())
            .collect();
        assert!(dirty.contains(&"web/src/total.ts"), "{tool}: {f}");
    }

    // two commits past the index: behind by two
    commit(r.path(), "one");
    write(r.path(), "web/src/more.ts", "export const more = 1;\n");
    commit(r.path(), "two");
    for (tool, f) in statuses(root) {
        assert_eq!(f["status"], "behind", "{tool}: {f}");
        assert_eq!(f["behind_by"], 2, "{tool}: {f}");
    }

    // index the tip, then look from a branch that forked before it: diverged
    run_json(&["index", "update", root]);
    for (tool, f) in statuses(root) {
        assert_eq!(f["status"], "current", "{tool}: {f}");
    }
    git(r.path(), &["checkout", "-q", "-b", "side", &indexed]);
    write(r.path(), "web/src/side.ts", "export const side = 1;\n");
    commit(r.path(), "side");
    for (tool, f) in statuses(root) {
        assert_eq!(f["status"], "diverged", "{tool}: {f}");
        assert!(f.get("behind_by").is_none(), "{tool}: {f}");
    }

    // an indexed commit Git does not know: unknown, never an error
    let db = locate_db(r.path());
    Connection::open(&db)
        .unwrap()
        .execute(
            "UPDATE meta SET value = 'deadbeefdeadbeefdeadbeefdeadbeefdeadbeef' WHERE key = 'last_commit'",
            [],
        )
        .unwrap();
    for (tool, f) in statuses(root) {
        assert_eq!(f["status"], "unknown", "{tool}: {f}");
    }
}

// WS-N2: a reset back to an ancestor of the indexed commit is the index moving ahead of
// the branch, not another line of history. The legacy `status` field keeps `diverged`
// for it (OQ-N2 preserves the old field), and the versioned `status_v2` names it
// `regressed`; a true divergence stays `diverged` in both.
#[test]
fn freshness_reports_a_reset_to_an_ancestor_as_regressed() {
    let r = fixture();
    let root = r.path().to_str().unwrap();
    run_json(&["index", "build", root]);
    let indexed = git(r.path(), &["rev-parse", "HEAD"]);
    // a commit past the index, indexed, then the branch moves back below it
    write(r.path(), "web/src/later.ts", "export const later = 1;\n");
    commit(r.path(), "later");
    run_json(&["index", "update", root]);
    for (tool, f) in statuses(root) {
        assert_eq!(f["status"], "current", "{tool}: {f}");
        assert_eq!(f["status_v2"], "current", "{tool}: {f}");
    }
    git(r.path(), &["reset", "-q", "--hard", &indexed]);
    for (tool, f) in statuses(root) {
        assert_eq!(f["head"], indexed.as_str(), "{tool}: {f}");
        assert!(f.get("behind_by").is_none(), "{tool}: {f}");
        assert_eq!(f["status"], "diverged", "legacy field {tool}: {f}");
        assert_eq!(f["status_v2"], "regressed", "{tool}: {f}");
    }
    // a commit of another line of history (neither ancestor) is diverged, not regressed
    git(r.path(), &["checkout", "-q", "-b", "side"]);
    write(r.path(), "web/src/side.ts", "export const side = 1;\n");
    commit(r.path(), "side");
    for (tool, f) in statuses(root) {
        assert_eq!(f["status"], "diverged", "{tool}: {f}");
        assert_eq!(f["status_v2"], "diverged", "{tool}: {f}");
    }
}

// impact(path=) walks the file-level reference graph from the file itself (the walk
// impact(symbol=) made from a symbol's defining files before impact v2, WS-35): the same
// answer from the legacy graph and the index, bounded by max_depth, and found=false
// (nothing impacted) for a path the graph does not hold.
#[test]
fn impact_file_walks_from_the_file_on_both_sources() {
    let r = fixture();
    let root = r.path().to_str().unwrap();
    let file = |path: &str, depth: &str| {
        run_json(&["symbolgraph", "impact-file", root, "ws", path, depth])
    };
    let answers = || {
        let total = file("web/src/total.ts", "4");
        // the file the symbol form resolves computeTotal to; its answer is impact v2's
        // (depth tiers over typed edges), no longer this file walk
        let symbol = run_json(&["symbolgraph", "impact", root, "ws", "computeTotal", "4"]);
        assert_eq!(
            symbol["defined_in"],
            json!(["web/src/total.ts"]),
            "{symbol}"
        );
        assert_eq!(total["found"], true, "{total}");
        assert_eq!(total["path"], "web/src/total.ts");
        let direct: Vec<&str> = total["impacted"]
            .as_array()
            .unwrap()
            .iter()
            .filter(|i| i["distance"] == 1)
            .map(|i| i["path"].as_str().unwrap())
            .collect();
        for dep in [
            "web/src/handler.ts",
            "web/src/total.test.ts",
            "web/src/view.ts",
        ] {
            assert!(direct.contains(&dep), "{dep} references total.ts: {total}");
        }
        // helper.ts is one hop from total.ts, so total's dependents are two hops away
        let near = file("web/src/helper.ts", "1");
        let far = file("web/src/helper.ts", "2");
        assert_eq!(
            near["impacted"],
            json!([{"path": "web/src/total.ts", "distance": 1}]),
            "{near}"
        );
        assert!(far["impacted_count"].as_u64().unwrap() > 1, "{far}");
        assert!(
            far["impacted"]
                .as_array()
                .unwrap()
                .iter()
                .all(|i| i["distance"].as_u64().unwrap() <= 2)
        );
        for missing in ["web/src/nope.ts", "web/src", "../outside.ts"] {
            let v = file(missing, "4");
            assert_eq!(v["found"], false, "{v}");
            assert_eq!(v["impacted_count"], 0, "{v}");
            assert!(
                v["freshness"].is_object() && v["coverage"].is_object(),
                "{v}"
            );
        }
        (total, far)
    };
    let (legacy, legacy_far) = answers();
    assert_eq!(legacy["freshness"]["source"], "legacy_graph", "{legacy}");
    run_json(&["index", "build", root]);
    let (indexed, indexed_far) = answers();
    assert_eq!(indexed["freshness"]["source"], "index", "{indexed}");
    assert_eq!(legacy["impacted"], indexed["impacted"]);
    assert_eq!(legacy_far["impacted"], indexed_far["impacted"]);
}

// A read that observed another repository identity than the index was brought to (its
// refresh was refused, failed or is still running) is answered by the graph for the
// current tree, so an edit is searchable before the index catches up.
#[test]
fn an_index_behind_the_reads_identity_falls_back_so_edits_stay_visible() {
    let r = fixture();
    let root = r.path().to_str().unwrap();
    run_json(&["index", "update", root, "--identity-key", "key-a"]);
    fs::OpenOptions::new()
        .append(true)
        .open(r.path().join("web/src/total.ts"))
        .and_then(|mut f| {
            std::io::Write::write_all(
                &mut f,
                b"\nexport function brandNewWidgetTotal() { return 1; }\n",
            )
        })
        .unwrap();
    let found = |v: &Value| {
        v["hits"]
            .as_array()
            .unwrap()
            .iter()
            .any(|h| h["name"] == "brandNewWidgetTotal")
    };
    let search = |key: &str| {
        run_json(&[
            "search",
            &format!("--identity-key={key}"),
            root,
            "ws",
            "brandNewWidgetTotal",
            "10",
        ])
    };

    // the index is at this read's identity: it answers (and lacks the edit)
    let at_index = search("key-a");
    assert_eq!(at_index["freshness"]["source"], "index", "{at_index}");
    assert!(!found(&at_index), "{at_index}");

    // the tree moved on (key-b) and the index did not: the current graph answers
    let behind = search("key-b");
    assert_eq!(behind["freshness"]["source"], "legacy_graph", "{behind}");
    assert!(found(&behind), "the edit is searchable: {behind}");
    let detail = behind["coverage"]["work"]["graph_cache_detail"]
        .as_str()
        .unwrap();
    assert!(detail.contains("behind this read"), "{detail}");

    // impact and explain take the same flag, after the subcommand
    let impact = run_json(&[
        "symbolgraph",
        "impact",
        "--identity-key=key-b",
        root,
        "ws",
        "brandNewWidgetTotal",
        "4",
    ]);
    assert_eq!(impact["freshness"]["source"], "legacy_graph", "{impact}");
    assert_eq!(
        impact["defined_in"],
        json!(["web/src/total.ts"]),
        "{impact}"
    );
    let explain = run_json(&[
        "symbolgraph",
        "cluster-of",
        "--identity-key=key-a",
        root,
        "ws",
        "web/src/total.ts",
    ]);
    assert_eq!(explain["freshness"]["source"], "index", "{explain}");

    // once the index is brought to key-b, it answers again, edit included
    run_json(&["index", "update", root, "--identity-key", "key-b"]);
    let caught_up = search("key-b");
    assert_eq!(caught_up["freshness"]["source"], "index", "{caught_up}");
    assert!(found(&caught_up), "{caught_up}");
}

#[test]
fn coverage_reports_envelope_losses_instead_of_silent_capping() {
    let r = fixture();
    // the repository may lower the envelope: 4 of the 10 source files fit
    write(r.path(), ".xmustard.json", r#"{"index":{"max_files":4}}"#);
    commit(r.path(), "narrow");
    let root = r.path().to_str().unwrap();
    let check = |cov: &Value, what: &str| {
        assert_eq!(cov["truncated"], true, "{what}: {cov}");
        assert_eq!(cov["max_files"], 4, "{what}: {cov}");
        assert_eq!(cov["complete"], false, "{what}: {cov}");
        assert!(
            cov["eligible_files"].as_u64().unwrap() >= 10,
            "{what}: {cov}"
        );
        let lost = cov["loss_counts"]["envelope_files"].as_u64().unwrap_or(0);
        assert!(lost >= 6, "{what}: losses counted, not dropped: {cov}");
        assert!(
            cov["loss_counts"].get("file_cap").is_none(),
            "{what}: no fixed cap: {cov}"
        );
    };
    // legacy graph (no index) honours the same envelope
    let search = run_json(&["search", root, "ws", "computeTotal", "10"]);
    check(&search["coverage"], "legacy search");
    run_json(&["index", "build", root]);
    for (tool, v) in tool_results(root) {
        check(&v["coverage"], tool);
        let exceeded = &v["coverage"]["envelope"]["exceeded"];
        assert_eq!(exceeded, &json!(["files"]), "{tool}: {v}");
    }
    let search = run_json(&["search", root, "ws", "computeTotal", "10"]);
    let losses = search["coverage"]["losses"].as_array().unwrap();
    assert!(
        losses.iter().any(|l| l["reason"] == "envelope_files"),
        "{search}"
    );
}

// ---------------------------------------------------------------------------
// Resident memory on a 100k-symbol resolved graph
// ---------------------------------------------------------------------------

const FILES: usize = 10_000;
const VERBS: &[&str] = &[
    "parse", "build", "load", "store", "fetch", "render", "handle", "resolve", "create", "update",
    "delete", "compute", "format", "validate", "merge", "split", "encode", "decode", "open",
    "close", "read", "write", "send", "receive", "track", "index", "search", "match", "apply",
    "check", "emit", "watch", "queue", "drain", "flush", "scan", "hash", "sign", "verify",
    "report",
];
const NOUNS: &[&str] = &[
    "User", "Config", "Request", "Response", "Session", "Token", "Cache", "Index", "Graph", "Node",
    "Edge", "Symbol", "File", "Path", "Buffer", "Stream", "Queue", "Event", "Message", "Channel",
    "Worker", "Task", "Job", "Plan", "Run", "Report", "Memory", "Record", "Entry", "Table", "Row",
    "Column", "Schema", "Query", "Result", "Error", "Status", "State", "Store", "Model", "View",
    "Widget", "Layout", "Theme", "Style", "Color", "Font", "Image", "Frame", "Window", "Panel",
    "Button", "Input", "Output", "Handler", "Router", "Client", "Server", "Socket", "Header",
];
const SUFFIXES: &[&str] = &[
    "", "Async", "Sync", "Once", "All", "Many", "Batch", "Safe", "Fast", "Lazy", "Local", "Remote",
    "Internal", "External", "Default", "Legacy", "Next", "Prev", "First", "Last", "Inner", "Outer",
    "Raw", "Typed", "Bound",
];

/// Distinct camelCase names from a small vocabulary, so a query matches the few
/// percent of symbols sharing a word, as in real code.
fn synthetic_name(i: usize) -> String {
    let (v, n, s) = (
        i % VERBS.len(),
        (i / VERBS.len()) % NOUNS.len(),
        i / (VERBS.len() * NOUNS.len()),
    );
    format!("{}{}{}", VERBS[v], NOUNS[n], SUFFIXES[s % SUFFIXES.len()])
}
const SYMS_PER_FILE: usize = 10;
const EDGES_PER_SYM: usize = 5;

/// The synthetic store's size and language mix.
#[derive(Clone, Copy)]
struct Shape {
    files: usize,
    /// Files at or past this index are shell scripts (`bash`, a language with no scope
    /// resolver); the ones before it are TypeScript, which has one.
    resolved_files: usize,
    /// How many of each symbol's five edges are calls, 2 to 5 (C-FLOWS measures the flows
    /// build at more than the two the resident store has).
    calls: usize,
}

/// The resident service's 100k-symbol store: every file resolver-backed.
const RESIDENT: Shape = Shape {
    files: FILES,
    resolved_files: FILES,
    calls: 2,
};

/// A resolved-graph store (five edges per symbol, mostly within a package as real call
/// graphs are) written straight into `index.db`: [`RESIDENT`]'s shape.
fn synthetic_store(db: &Path, head: &str, generation: i64) {
    synthetic_store_of(db, head, generation, RESIDENT);
}

/// [`synthetic_store`] of any shape. Two of each symbol's five edges are calls (or
/// `shape.calls` of them): between
/// two resolver-backed files a call is a resolved `symbol`-layer `CALLS` edge, as the
/// resolver writes it, so the call graph the flows build and the areas projection read is
/// call-dense (C-FLOWS: two resolved calls per symbol, 200k on the resident store); a call
/// that touches a shell script stays a lexical `structure` edge. The other three kinds are
/// lexical `structure` edges either way.
fn synthetic_store_of(db: &Path, head: &str, generation: i64, shape: Shape) {
    let conn = Connection::open(db).unwrap();
    schema::configure_bulk(&conn).unwrap();
    schema::create(&conn).unwrap();
    let cfg = IndexConfig::default();
    conn.execute_batch("BEGIN").unwrap();
    let files = shape.files;
    let resolved = |f: usize| f < shape.resolved_files;
    let n_syms = files * SYMS_PER_FILE;
    let distinct_names = n_syms * 6 / 10;
    {
        let mut name = conn
            .prepare("INSERT INTO names(id, name) VALUES (?1, ?2)")
            .unwrap();
        for i in 0..distinct_names {
            name.execute(params![i as i64 + 1, synthetic_name(i)])
                .unwrap();
        }
        let mut file = conn
            .prepare(
                "INSERT INTO files VALUES (?1, ?2, ?4, 'code', 2048, 1, 'k', 'h', 'tree_sitter', 0, ?3, 100, ?3)",
            )
            .unwrap();
        let mut sym = conn
            .prepare(
                // the packed complexity (cyclomatic 3, cognitive 2, nesting 1) a real
                // callable carries, then the test class (0, production)
                "INSERT INTO symbols VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, NULL, NULL, 0, 10, ?8, ?8, ?8, 0, NULL, 1, 0, 0, 3146241, 0)",
            )
            .unwrap();
        for f in 0..files {
            let (lang, ext) = if resolved(f) {
                ("typescript", "ts")
            } else {
                ("bash", "sh")
            };
            file.execute(params![
                f as i64 + 1,
                // No path word is a word of the names' vocabulary, so a query still
                // matches the few percent of symbols sharing a word: the name lane splits
                // at digit boundaries (R-PLAN.1), and a `file{f:05}` stem would make the
                // noun `File` a path match for every symbol.
                format!(
                    "pkg{:03}/module{:02}/unit{f:05}.{ext}",
                    f / 100,
                    (f / 10) % 10
                ),
                SYMS_PER_FILE as i64,
                lang
            ])
            .unwrap();
            for k in 0..SYMS_PER_FILE {
                let s = f * SYMS_PER_FILE + k;
                sym.execute(params![
                    s as i64 + 1,
                    f as i64 + 1,
                    k as i64,
                    format!("uid{s}"),
                    (s * 7 % distinct_names) as i64 + 1,
                    format!("q{s}"),
                    ["Function", "Method", "Class", "Interface"][k % 4],
                    (k * 10 + 1) as i64
                ])
                .unwrap();
            }
        }
        let mut edge = conn
            .prepare(
                "INSERT INTO edges(src_file, dst_file, src_symbol, dst_symbol, kind, layer, weight,
                 confidence, provenance, via, reason, access)
                 VALUES (?1, ?2, ?3, ?4, ?5, ?6, 1, 0.9, 'resolved', '[]', 'test', NULL)",
            )
            .unwrap();
        for s in 0..n_syms {
            let f = s / SYMS_PER_FILE;
            for k in 0..EDGES_PER_SYM {
                // 3 of 5 edges stay in the package (100 files), 2 go anywhere
                let t = if k < 3 {
                    (f / 100 * 100 + (s * 31 + k * 17) % 100) * SYMS_PER_FILE
                        + (s + k) % SYMS_PER_FILE
                } else {
                    (s * 7919 + k * 104_729 + generation as usize) % n_syms
                };
                // edges 0 and 4 are calls; `calls` past two turns edges 1, 2, 3 into calls
                let kind = if k + 2 <= shape.calls {
                    "calls"
                } else {
                    ["calls", "accesses", "has_method", "imports", "calls"][k]
                };
                let (kind, layer) = if kind == "calls" && resolved(f) && resolved(t / SYMS_PER_FILE)
                {
                    ("CALLS", "symbol")
                } else {
                    (kind, "structure")
                };
                edge.execute(params![
                    f as i64 + 1,
                    (t / SYMS_PER_FILE) as i64 + 1,
                    s as i64 + 1,
                    t as i64 + 1,
                    kind,
                    layer
                ])
                .unwrap();
            }
        }
    }
    let coverage = json!({"eligible_files": files, "indexed_files": files, "complete": true,
        "symbols": n_syms, "edges": n_syms * EDGES_PER_SYM,
        "envelope": {"max_files": cfg.max_files, "max_symbols": cfg.max_symbols,
                     "max_total_bytes": cfg.max_total_bytes, "max_file_size": cfg.max_file_size, "exceeded": []}});
    for (k, v) in [
        ("schema_version", schema::SCHEMA_VERSION.to_string()),
        (
            "schema_fingerprint",
            schema::fingerprint(cfg.content_retention),
        ),
        ("analyzer_version", index::analyzer_version()),
        ("content_retention", "symbol".to_string()),
        ("config", cfg.eligibility_fingerprint()),
        ("repo_mode", "git".to_string()),
        ("generation", generation.to_string()),
        ("last_commit", head.to_string()),
        (meta::DIRTY_FLAG, "0".to_string()),
        ("coverage", coverage.to_string()),
    ] {
        meta::set(&conn, k, &v).unwrap();
    }
    conn.execute_batch("COMMIT").unwrap();
    schema::create_indexes(&conn).unwrap();
}

struct Serve {
    child: Child,
    stdin: ChildStdin,
    stdout: BufReader<ChildStdout>,
    next: i64,
}

impl Serve {
    fn start(index_dir: &Path, storage: &str) -> Serve {
        let mut child = Command::new(BIN)
            .args(["serve", "--max-inflight=4", "--trim-idle-ms=0"])
            .env("XMUSTARD_INDEX_DIR", index_dir)
            .env("XMUSTARD_GRAPH_STORAGE", storage)
            // as the Go supervisor starts the resident worker (rustcore.coreChildEnv):
            // one glibc arena on Linux, no effect elsewhere
            .env("MALLOC_ARENA_MAX", "1")
            // and the fixed mmap threshold (rustcore.serveMmapThreshold), as production does
            .env("MALLOC_MMAP_THRESHOLD_", "131072")
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::inherit())
            .spawn()
            .unwrap();
        let stdin = child.stdin.take().unwrap();
        let stdout = BufReader::new(child.stdout.take().unwrap());
        let mut s = Serve {
            child,
            stdin,
            stdout,
            next: 0,
        };
        s.call("initialize", &[]);
        s
    }

    fn call(&mut self, method: &str, args: &[&str]) -> Value {
        let args = args.iter().map(|a| a.to_string()).collect();
        self.pipelined(&[(method, args)]).remove(0)
    }

    /// Send every call before reading any answer, so up to `--max-inflight` of them
    /// run in the service at once. Answers arrive in completion order and are matched
    /// by id. The requests are small enough to sit in the pipe while answers queue.
    fn pipelined(&mut self, calls: &[(&str, Vec<String>)]) -> Vec<Value> {
        let first = self.next + 1;
        for (method, args) in calls {
            self.next += 1;
            let body = json!({"jsonrpc": "2.0", "id": self.next, "method": method, "params": {"args": args}});
            write_frame(
                &mut self.stdin,
                Some(self.next),
                &[body.to_string().as_bytes()],
            )
            .unwrap();
        }
        let mut out = vec![Value::Null; calls.len()];
        for _ in calls {
            let header = read_header(&mut self.stdout).unwrap();
            let mut buf = vec![0; header.len];
            self.stdout.read_exact(&mut buf).unwrap();
            let v: Value = serde_json::from_slice(&buf).unwrap();
            assert!(v.get("error").is_none(), "{v}");
            out[(v["id"].as_i64().unwrap() - first) as usize] = v["result"].clone();
        }
        out
    }

    fn mem(&self) -> memprobe::Mem {
        memprobe::sample(self.child.id()).expect("a memory sample of the service")
    }

    /// One reading of the service once it has settled: samples until two consecutive
    /// readings agree to within `SETTLE_STABLE_MIB` and the window is at least
    /// `settle_ms` long, and the reading is the **peak** of the samples after the
    /// first one. Waiting for the readings to stop moving is what makes the name
    /// true — a fixed delay does not establish that anything settled, and a bound
    /// read before the service has finished releasing the round it just ran
    /// compares against a service that is still working. Keeping the peak of the
    /// settled samples means a genuine regression inside the window is still
    /// caught; only the samples before it are discarded.
    ///
    /// The single instantaneous sample this replaced was the cause of WS-FLK-01:
    /// `steady` and `after swap` name a settled service and neither delivered one,
    /// so the two figures the bound checked depended on which instant the sample
    /// landed on. `swap peak` was already a peak, taken while the swap ran.
    fn mem_settled(&self, settle_ms: u64) -> memprobe::Mem {
        let within = (SETTLE_STABLE_MIB * memprobe::MIB) as u64;
        let started = std::time::Instant::now();
        // The pre-settlement instant: read once, and not part of the figure. A
        // round the service has just finished can still be holding its
        // allocations, and seeding the peak with this sample is what kept that
        // transient in the reading through rounds 1 and 2 of this row.
        let mut previous = self.mem();
        let mut peak = memprobe::Mem::default();
        let mut settled_samples = 0usize;
        loop {
            std::thread::sleep(Duration::from_millis(5));
            let Some(m) = memprobe::sample(self.child.id()) else {
                // the child is gone or unreadable, so no bound can be read and
                // waiting for it to come back would hang the suite
                panic!("the service stopped answering memory samples");
            };
            // the first sample inside the loop is the second reading, so `peak` is
            // never seeded with `previous` and the transient cannot return
            if settled_samples == 0 {
                peak = m;
                settled_samples = 1;
            } else {
                peak.rss = peak.rss.max(m.rss);
                peak.dirty = peak.dirty.max(m.dirty);
            }
            let settled = started.elapsed() >= Duration::from_millis(settle_ms)
                && m.dirty.abs_diff(previous.dirty) <= within;
            previous = m;
            if settled {
                return peak;
            }
        }
    }
}

impl Drop for Serve {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

/// The one real file of the synthetic repository. explain symbol= on its first
/// callable (`uid0`) re-parses it in the service to recompute the complexity breakdown
/// (H-COMPLEX), so every round holds a tree of a file near the parse bound.
const EXPLAINED: &str = "pkg000/module00/unit00000.ts";

/// About 60 KB of TypeScript under the parse bounds (64 KiB, 24,000 tokens). Its first
/// callable, `first`, is two ifs: cyclomatic 3, cognitive 2, nesting 1, the packed value
/// the synthetic store gives every symbol, so the breakdown matches the index.
fn explained_source() -> String {
    let mut s = String::from(
        "function first(a: boolean, b: boolean): number {\n  if (a) {\n    return 1;\n  }\n  if (b) {\n    return 2;\n  }\n  return 0;\n}\n",
    );
    let mut i = 0;
    while s.len() < 60_000 {
        s.push_str(&format!(
            "// {i}: a filler callable with a long comment, so the file nears the byte bound well inside the token bound\nexport function filler{i}(x: number): number {{\n  if (x > {i} && x < {i} * 2) {{\n    for (let k = 0; k < x; k++) {{\n      x = x > k ? x - k : x + k;\n    }}\n  }}\n  return x;\n}}\n"
        ));
        i += 1;
    }
    s
}

/// Point the synthetic store's file 1 and its symbol 1 (`uid0`, a Function) at the
/// real `first` of `text`.
fn point_at_explained(db: &Path, text: &str) {
    let conn = Connection::open(db).unwrap();
    conn.execute(
        "UPDATE files SET content_hash = ?1, size = ?2, line_count = ?3 WHERE id = 1",
        params![
            index::scan::blob_id(text.as_bytes()),
            text.len() as i64,
            text.lines().count() as i64
        ],
    )
    .unwrap();
    let end = text.find("\n}\n").unwrap() + 2;
    conn.execute(
        "UPDATE symbols SET start_byte = 0, end_byte = ?1, start_line = 1, end_line = 9, \
         name_line = 1, name_col = 9 WHERE id = 1",
        params![end as i64],
    )
    .unwrap();
}

/// Queries every tool path runs, several times over.
/// One agent's query round: search, impact, trace, explain path (cluster-of) and explain
/// symbol= (context, which re-parses a file for the complexity breakdown).
fn round_calls(root: &str, i: usize) -> Vec<(&'static str, Vec<String>)> {
    let name = synthetic_name(i * 37 % 60_000);
    let other = synthetic_name(i * 53 % 60_000 + 1);
    let v = |a: &[&str]| a.iter().map(|s| s.to_string()).collect::<Vec<_>>();
    vec![
        ("search", v(&[root, "ws", &name, "10"])),
        ("symbolgraph", v(&["impact", root, "ws", &name, "4"])),
        ("symbolgraph", v(&["trace", root, "ws", &name, &other])),
        (
            "symbolgraph",
            v(&["cluster-of", root, "ws", "pkg001/module02/unit00120.ts"]),
        ),
        ("symbolgraph", v(&["context", root, "ws", "uid0"])),
    ]
}

/// How the clients' requests reach the service.
#[derive(Clone, Copy, Debug)]
enum Load {
    /// One request in flight at a time, the clients' rounds interleaved.
    Sequential,
    /// Every client's round sent at once, so up to `--max-inflight=4` run together.
    Overlapping,
}

/// One round per client; returns each client's search result.
fn client_rounds(s: &mut Serve, root: &str, load: Load, i: usize) -> Vec<Value> {
    let calls: Vec<_> = (0..CLIENTS)
        .flat_map(|c| round_calls(root, c * 100 + i))
        .collect();
    let answers: Vec<Value> = match load {
        Load::Overlapping => s.pipelined(&calls),
        Load::Sequential => calls
            .iter()
            .flat_map(|c| s.pipelined(std::slice::from_ref(c)))
            .collect(),
    };
    answers.into_iter().step_by(calls.len() / CLIENTS).collect()
}

/// MiB above the service's base, on both readings (see `memprobe`).
#[derive(Clone, Copy, Debug)]
struct Above {
    rss: f64,
    dirty: f64,
    /// The file-backed part of `rss` (the binary's and the libraries' pages), reported
    /// and not bounded.
    file: f64,
}

struct Measured {
    /// After the first query rounds, once the service has settled (`SETTLE_MS`).
    steady: Above,
    /// The highest sampled while the swap happened under load.
    swap_peak: Above,
    /// After the swap settled (`SETTLE_MS`).
    after_swap: Above,
    generations: BTreeSet<i64>,
}

/// Agents querying the service at once.
const CLIENTS: usize = 4;

/// Bounds above the service's base, in MiB: `dirty` on its own memory (Linux
/// `RssAnon + RssShmem`), `rss` on its resident set (see `memprobe`).
struct Lines {
    dirty: f64,
    rss: f64,
}

/// Queries arriving one at a time. Measured on the Linux build box (WS-FIX-06, load
/// average 5-12, one run beside another index test binary), steady to after the swap:
/// dirty +9.4 to +10.0 MiB in four debug and two release runs; RSS +13.4 to +15.6 in
/// six debug runs and +12.9 to +13.4 in the release ones. The dirty bound is the
/// strict one. The RSS bound is the 15 MiB acceptance line in a release build and
/// looser in a debug build, whose code pages count in RSS (about 5 MiB of the debug
/// delta is file-backed).
const SEQUENTIAL: Lines = Lines {
    dirty: 12.0,
    rss: memprobe::rss_line(15.0, 20.0),
};
/// Queries in flight together (the same runs): dirty +10.2 to +14.8 MiB and RSS +13.5
/// to +19.2 in both builds. A regression guard, not the acceptance line.
const OVERLAPPING: Lines = Lines {
    dirty: 18.0,
    rss: 32.0,
};

/// The shortest settle window `steady` and `after swap` wait out, in milliseconds.
/// The window is a floor, not the settling rule: `mem_settled` also waits for two
/// consecutive readings to agree, so a slower cleanup extends the wait instead of
/// being read mid-flight. Measured on the Linux build box at load 3.3-8.6 over 26
/// runs, `steady` and `after swap` stop moving inside 500 ms, so this is the floor
/// every one of those runs cleared rather than a fitted constant. The swap already
/// waits 3 s for the new generation to land.
const SETTLE_MS: u64 = 500;

/// How close two consecutive dirty readings must be for the service to count as
/// settled, in MiB. `/proc/<pid>/status` is reported in whole pages, so two readings
/// of a service that has stopped allocating differ by at most a page or two plus
/// whatever the kernel has accounted; a quarter of a MiB is well inside the noise a
/// settling allocator makes and well under the 0.3-0.5 MiB spread this row measured
/// on the instantaneous reading.
const SETTLE_STABLE_MIB: f64 = 0.25;

/// Measure the service on the synthetic store: base after the handshake, then after
/// queries, then during and after a snapshot swap with queries in flight.
fn measure(storage: &str, load: Load) -> Measured {
    let explained = explained_source();
    let r = repo(&[("README.md", "synthetic\n"), (EXPLAINED, &explained)]);
    let root = r.path().to_str().unwrap().to_string();
    let head = git(r.path(), &["rev-parse", "HEAD"]);
    let dir = index_dir();
    let db = dir.path().join(index::DB_FILE);
    synthetic_store(&db, &head, 1);
    point_at_explained(&db, &explained);
    // the index worker writes the segment; the service only reads it
    index::ensure_graph_segment(&db).unwrap();
    let flows = flows_of_the_store(r.path(), &db);
    eprintln!(
        "{storage}, {load:?}: flows of generation 1: {} flows, {} membership rows, {} build \
         steps of the default {} ({:.1}%), built in {:?} in the test process",
        flows.flows,
        flows.members,
        flows.build_steps,
        index::flows::FLOW_BUILD_STEPS,
        flows.build_steps as f64 * 100.0 / index::flows::FLOW_BUILD_STEPS as f64,
        flows.took,
    );

    let mut s = Serve::start(dir.path(), storage);
    let base = s.mem();
    let mut gens = BTreeSet::new();
    for i in 0..4 {
        for v in client_rounds(&mut s, &root, load, i) {
            gens.insert(v["freshness"]["snapshot_generation"].as_i64().unwrap());
            assert_eq!(
                v["freshness"]["source"], "resident_index",
                "{}",
                v["freshness"]
            );
        }
    }
    // C-FLOWS: the rounds' upstream impacts answered that the generation's flows are
    // pending; the supervisor then runs `index flow-index` one-shot under its heavy slot,
    // which this does in its place, sampling the service and the build together. So the
    // steady reading below is taken after a flows build over the store's 200k resolved
    // calls, with the stored index the service read back resident. An impact of a flow's
    // entry naming that flow shows the build ran, succeeded and stored a non-empty index.
    let pid = s.child.id();
    let (asked, first_tree) = flow_index_sampled(dir.path(), &root, pid);
    assert!(
        flow_build_ok(&asked),
        "{load:?}: generation 1's flows were built: {asked}"
    );
    let built = s.call("symbolgraph", &["impact", &root, "ws", &flows.entry, "4"]);
    assert!(
        flows_built(&built, true),
        "{load:?}: the resident service read a non-empty flow index: {} {}",
        built["affected_flows"],
        built["epistemic"]
    );
    let steady = s.mem_settled(SETTLE_MS);
    // the rounds' explain symbol= re-parsed the file: its breakdown is listed
    let ctx = s.call("symbolgraph", &["context", &root, "ws", "uid0"]);
    assert!(
        ctx["complexity"]["contributions"].is_array(),
        "explain symbol= did not re-parse {EXPLAINED}: {ctx}"
    );

    // swap: a new generation lands while four clients keep querying
    let stop = Arc::new(AtomicBool::new(false));
    // the flows build of generation 2, while it runs: the sampler adds it to the tree
    let building = Arc::new(AtomicU32::new(0));
    let sampler = {
        let (stop, building) = (stop.clone(), building.clone());
        std::thread::spawn(move || {
            let mut peak = memprobe::Mem::default();
            let mut tree = TreePeak::default();
            while !stop.load(Ordering::Relaxed) {
                if let Some(m) = memprobe::sample(pid) {
                    peak.rss = peak.rss.max(m.rss);
                    peak.dirty = peak.dirty.max(m.dirty);
                    peak.file = peak.file.max(m.file);
                }
                tree.sample(pid, building.load(Ordering::Relaxed));
                std::thread::sleep(Duration::from_millis(5));
            }
            (peak, tree)
        })
    };
    let clients = {
        let (stop, root, building) = (stop.clone(), root.clone(), building.clone());
        let index_dir = dir.path().to_path_buf();
        std::thread::spawn(move || {
            let mut seen = BTreeSet::new();
            let mut i = 10;
            // the supervisor builds generation 2's flows when its first query answers
            // pending, while the clients keep querying: inside the swap's sampling window
            let mut rebuild = None;
            while !stop.load(Ordering::Relaxed) {
                for v in client_rounds(&mut s, &root, load, i) {
                    seen.insert(v["freshness"]["snapshot_generation"].as_i64().unwrap());
                }
                if rebuild.is_none() && seen.contains(&2) {
                    let child = flow_index_command(&index_dir, &root).spawn().unwrap();
                    building.store(child.id(), Ordering::Relaxed);
                    let out = child.wait_with_output().unwrap();
                    building.store(0, Ordering::Relaxed);
                    rebuild = Some(flow_index_answer(out));
                }
                i += 1;
            }
            (s, seen, rebuild)
        })
    };
    let next = dir.path().join("next.db");
    synthetic_store(&next, &head, 2);
    point_at_explained(&next, &explained);
    {
        let conn = Connection::open(&next).unwrap();
        conn.execute_batch("PRAGMA journal_mode=WAL;").unwrap();
    }
    index::ensure_graph_segment(&next).unwrap();
    fs::rename(&next, &db).unwrap();
    std::thread::sleep(Duration::from_secs(3));
    stop.store(true, Ordering::Relaxed);
    let (mut s, seen, rebuild) = clients.join().unwrap();
    gens.extend(seen);
    let (peak, swap_tree) = sampler.join().unwrap();
    // `peak` starts at `Mem::default()` and only moves when `sample` returns `Some`, so
    // a sampler that observed nothing leaves both fields at 0 and `above`'s
    // `saturating_sub` turns that into a 0.0 MiB delta that passes every bound below.
    assert!(
        peak.rss > 0 && peak.dirty > 0,
        "{load:?}: the sampler observed no reading of the service (rss {}, dirty {}), so \
         `swap peak` below would bound a figure that was never taken",
        peak.rss,
        peak.dirty
    );
    for i in 0..4 {
        for v in client_rounds(&mut s, &root, load, i + 500) {
            gens.insert(v["freshness"]["snapshot_generation"].as_i64().unwrap());
        }
    }
    // The new generation built its own flows under the same budget while the swap ran
    // (or now, when the clients' rounds had not yet reached it): its answer is a list
    // (possibly empty for this name), not a flows_unavailable cause.
    let rebuild = rebuild.unwrap_or_else(|| {
        flow_index_answer(flow_index_command(dir.path(), &root).output().unwrap())
    });
    assert!(
        flow_build_ok(&rebuild),
        "{load:?}: generation 2's flows were built: {rebuild}"
    );
    assert_eq!(rebuild["generation"], 2, "{rebuild}");
    let rebuilt = s.call("symbolgraph", &["impact", &root, "ws", &flows.entry, "4"]);
    assert_eq!(rebuilt["freshness"]["snapshot_generation"], 2, "{rebuilt}");
    assert!(
        flows_built(&rebuilt, false),
        "{load:?}: the service read generation 2's flow index: {}",
        rebuilt["epistemic"]
    );
    let swapped = s.mem_settled(SETTLE_MS);
    let stats = s.call("$/stats", &[]);
    let above = |m: memprobe::Mem| Above {
        rss: memprobe::mib(m.rss.saturating_sub(base.rss)),
        dirty: memprobe::mib(m.dirty.saturating_sub(base.dirty)),
        file: memprobe::mib(m.file.saturating_sub(base.file)),
    };
    let m = Measured {
        steady: above(steady),
        swap_peak: above(peak),
        after_swap: above(swapped),
        generations: gens,
    };
    let row = |a: Above| format!("+{:.1} (dirty +{:.1}, file +{:.1})", a.rss, a.dirty, a.file);
    eprintln!(
        "{storage}, {load:?}: base {:.1} MiB (dirty {:.1}), steady {}, swap peak {}, after swap {}; index {}",
        memprobe::mib(base.rss),
        memprobe::mib(base.dirty),
        row(m.steady),
        row(m.swap_peak),
        row(m.after_swap),
        stats["index"]
    );
    eprintln!(
        "{storage}, {load:?}: the entry {:?} is in {} flows",
        flows.entry, built["affected_flows_total"]
    );
    eprintln!(
        "{storage}, {load:?}: flows build of generation 1 ({} in {} ms): {}; the swap with \
         generation 2's build ({} in {} ms): {}",
        asked["outcome"],
        asked["took_ms"],
        first_tree.row(),
        rebuild["outcome"],
        rebuild["took_ms"],
        swap_tree.row()
    );
    if !cfg!(debug_assertions) && cfg!(target_os = "linux") {
        // a release build runs for long enough that the 5 ms sampler sees it (the
        // sampler reads /proc, so only on Linux)
        assert!(
            first_tree.child.rss > 0,
            "{load:?}: the sampler saw the flows build"
        );
    }
    m
}

/// Whether an `index flow-index` answer built the index. A debug binary may run past the
/// 5 s net instead (see [`flows_built`]).
fn flow_build_ok(v: &Value) -> bool {
    v["outcome"] == "built" || (cfg!(debug_assertions) && v["outcome"] == "flows_unavailable:time")
}

/// The service and the flows build beside it, sampled together.
#[derive(Clone, Copy, Debug, Default)]
struct TreePeak {
    /// The highest service-plus-build sum.
    tree: memprobe::Mem,
    /// The highest reading of the build alone.
    child: memprobe::Mem,
}

impl TreePeak {
    /// Sample the service `pid` and, when nonzero, the build `child`.
    fn sample(&mut self, pid: u32, child: u32) {
        let Some(own) = memprobe::sample(pid) else {
            return;
        };
        let kid = (child != 0)
            .then(|| memprobe::sample(child))
            .flatten()
            .unwrap_or_default();
        self.child.rss = self.child.rss.max(kid.rss);
        self.child.dirty = self.child.dirty.max(kid.dirty);
        self.tree.rss = self.tree.rss.max(own.rss + kid.rss);
        self.tree.dirty = self.tree.dirty.max(own.dirty + kid.dirty);
    }

    fn row(&self) -> String {
        format!(
            "service plus build peak {:.1} MiB RSS (dirty {:.1}), build peak {:.1} MiB RSS \
             (dirty {:.1})",
            memprobe::mib(self.tree.rss),
            memprobe::mib(self.tree.dirty),
            memprobe::mib(self.child.rss),
            memprobe::mib(self.child.dirty)
        )
    }
}

/// `index flow-index <root>` on the store in `index_dir`, as the Go supervisor runs it:
/// one-shot, with a one-shot core's allocator environment (rustcore.coreChildEnv: the
/// default cap of two glibc arenas on Linux).
fn flow_index_command(index_dir: &Path, root: &str) -> Command {
    let mut cmd = Command::new(BIN);
    cmd.args(["index", "flow-index", root])
        .env("XMUSTARD_INDEX_DIR", index_dir)
        .env("MALLOC_ARENA_MAX", "2")
        .env_remove("MALLOC_MMAP_THRESHOLD_")
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::inherit());
    cmd
}

/// The JSON answer of a finished `index flow-index`.
fn flow_index_answer(out: std::process::Output) -> Value {
    assert!(out.status.success(), "index flow-index: {:?}", out.status);
    serde_json::from_slice(&out.stdout).unwrap()
}

/// Run the flows build of the store in `index_dir`, sampling the service `pid` and the
/// build every 5 ms while it runs.
fn flow_index_sampled(index_dir: &Path, root: &str, pid: u32) -> (Value, TreePeak) {
    let child = flow_index_command(index_dir, root).spawn().unwrap();
    let kid = child.id();
    let stop = Arc::new(AtomicBool::new(false));
    let sampler = {
        let stop = stop.clone();
        std::thread::spawn(move || {
            let mut tree = TreePeak::default();
            while !stop.load(Ordering::Relaxed) {
                tree.sample(pid, kid);
                std::thread::sleep(Duration::from_millis(5));
            }
            tree
        })
    };
    let out = child.wait_with_output().unwrap();
    stop.store(true, Ordering::Relaxed);
    (flow_index_answer(out), sampler.join().unwrap())
}

/// Whether an impact answer shows its generation's flows were built: a list (non-empty
/// when `listed`), not a flows_unavailable cause. A debug binary is the exception it may
/// time out on: its 100k-symbol build runs past the 5 s net that the release binary clears
/// several times over (`make check-rss-lines` runs this test in release, where it must
/// build), and the RSS lines here are the release binary's.
fn flows_built(v: &Value, listed: bool) -> bool {
    let built = match v["affected_flows"].as_array() {
        Some(list) => !listed || !list.is_empty(),
        None => false,
    };
    built || (cfg!(debug_assertions) && v["epistemic"]["causes"]["flows_unavailable:time"] == 1)
}

/// What the flows build makes of one store generation (C-FLOWS).
struct StoreFlows {
    /// The best entry point of the first flow, by name: an impact of it lists that flow.
    entry: String,
    flows: usize,
    members: usize,
    build_steps: u64,
    took: Duration,
}

/// Build the flows of `db` in this process, with no budget and without storing them, to
/// name a target the stored build must place in a flow and to read the step count the build
/// spends against the default budget. The service never sees this build.
fn flows_of_the_store(root: &Path, db: &Path) -> StoreFlows {
    let opened = reader::open_at(root, db, GraphStorage::File).unwrap();
    let started = std::time::Instant::now();
    let built =
        index::flows::FlowIndex::build(&opened.snapshot, index::flows::BuildBudget::unlimited())
            .unwrap();
    let took = started.elapsed();
    let first = built
        .headers()
        .first()
        .expect("the call-dense store has flows");
    assert!(built.member_count() > 0);
    assert!(
        built.build_steps < index::flows::FLOW_BUILD_STEPS,
        "the 100k-symbol call-dense store builds inside the default step budget: {} steps",
        built.build_steps
    );
    StoreFlows {
        entry: first.entry.name.clone(),
        flows: built.headers().len(),
        members: built.member_count(),
        build_steps: built.build_steps,
        took,
    }
}

/// PAR-IMP-02 / WS-14 acceptance: with file-backed segments (the default), the
/// service's RSS on a 100k-symbol graph at five resolved edges per symbol stays within
/// 15 MiB of its base while four clients' queries arrive one at a time, including a
/// snapshot swap under that load.
///
/// With the four clients' queries in flight together, each pool thread holds its own
/// query transients (impact's file list, search's candidate pool): +13.4 to +15.2 MiB
/// on Linux with one glibc arena, +22 to +27 MiB on macOS. That reaches or passes the
/// line and is recorded as open in the benchmark note; the bound here only guards
/// against regressions past it.
/// The in-memory layout is measured for the record (see the benchmark note).
///
/// Both readings come from the service's own `/proc/<pid>/status`, sampled from this
/// process, so other processes' load moves neither. The strict bounds are on its dirty
/// memory: on a loaded box the file-backed part of RSS moved by more than a MiB
/// between runs (debug, sequential: +13.4 to +15.6 MiB against the 15 MiB line), while
/// the dirty delta stayed within 0.6 MiB. See `SEQUENTIAL` and `OVERLAPPING`.
///
/// Linux is the reference platform for these lines. Elsewhere the test is ignored,
/// since macOS's allocator measures above them; `--ignored` still runs it there.
#[test]
#[cfg_attr(
    not(target_os = "linux"),
    ignore = "RSS lines are set on Linux; macOS's allocator measures above them"
)]
fn resident_rss_on_a_100k_symbol_resolved_graph_stays_within_the_line() {
    for (load, lines) in [
        (Load::Sequential, SEQUENTIAL),
        (Load::Overlapping, OVERLAPPING),
    ] {
        let m = measure("file", load);
        assert!(
            m.generations.contains(&1) && m.generations.contains(&2),
            "{load:?}: the service swapped snapshots under load: {:?}",
            m.generations
        );
        for (what, above) in [
            ("steady", m.steady),
            ("swap peak", m.swap_peak),
            ("after swap", m.after_swap),
        ] {
            assert!(
                above.dirty <= lines.dirty,
                "{load:?}: {what} dirty +{:.1} MiB over {} MiB",
                above.dirty,
                lines.dirty
            );
            assert!(
                above.rss <= lines.rss,
                "{load:?}: {what} RSS +{:.1} MiB over {} MiB",
                above.rss,
                lines.rss
            );
        }
    }
    if std::env::var_os("XMUSTARD_MEASURE_MEM_STORAGE").is_some() {
        measure("mem", Load::Sequential);
    }
}

/// C-FLOWS: the flows build charges the areas projection for the passes the projection
/// will actually run. The mode follows the global symbols of resolver-backed files, not
/// every global symbol: on a store with 12k global symbols of which 6k are in resolved
/// files the projection runs the standard mode (up to 20 passes), and a charge read off
/// the 12k would have assumed the large mode's 3 and under-charged it about five times.
#[test]
fn the_flows_build_charges_the_areas_projection_by_the_projections_own_mode() {
    let r = repo(&[("README.md", "synthetic\n")]);
    let head = git(r.path(), &["rev-parse", "HEAD"]);
    let dir = index_dir();
    let db = dir.path().join(index::DB_FILE);
    synthetic_store_of(
        &db,
        &head,
        1,
        Shape {
            files: 1_200,
            resolved_files: 600,
            calls: 2,
        },
    );
    index::ensure_graph_segment(&db).unwrap();
    let opened = reader::open_at(r.path(), &db, GraphStorage::File).unwrap();
    let snap = &opened.snapshot;
    let c = snap.seg.counts();
    assert!(
        u64::from(c.global_symbols) > index::areas::LARGE_GRAPH_SYMBOLS,
        "every global symbol counts past the large line: {}",
        c.global_symbols
    );
    let areas = index::areas::areas_for(snap, index::areas::DEFAULT_SEED).unwrap();
    assert_eq!(areas.mode, "standard", "6k resolved global symbols");
    assert!(!index::areas::is_large(&snap.seg, snap.resolved_files()));
    let bound = index::areas::projection_bound(&snap.seg, snap.resolved_files()).unwrap();
    assert_eq!(
        bound.passes,
        index::areas::STANDARD_MAX_ITERATIONS,
        "the standard mode's"
    );
    assert_eq!(
        bound.admitted, 6_000,
        "the global symbols of the resolved files"
    );
    assert_eq!(bound.scanned, u64::from(c.symbols));
    assert_eq!(
        index::flows::areas_cost(&snap.seg, snap.resolved_files()).unwrap(),
        bound.scanned
            + bound.admitted
            + bound.read
            + u64::from(bound.passes) * (bound.admitted + 2 * bound.projected),
        "the charge is the read pass, then the standard mode's passes over the projection"
    );
    assert!(
        index::flows::FlowIndex::build(snap, index::flows::BuildBudget::DEFAULT).is_ok(),
        "the mixed store builds its flows"
    );
}

/// C-FLOWS: the areas charge is the projection's, not the segment's. A store that is mostly
/// an unresolved language (lexical edges) with a small resolver-backed part runs the
/// standard mode's 20 passes over that part alone; charging every symbol and edge of the
/// segment 21 times would refuse its flows (`flows_unavailable:steps`) for a graph the
/// build handles easily. Here the budget is exactly that whole-segment charge: the old
/// charge alone used it all, and the build must now be admitted well within it.
#[test]
fn the_flows_build_charges_the_projection_not_the_whole_segment() {
    let r = repo(&[("README.md", "synthetic\n")]);
    let head = git(r.path(), &["rev-parse", "HEAD"]);
    let dir = index_dir();
    let db = dir.path().join(index::DB_FILE);
    synthetic_store_of(
        &db,
        &head,
        1,
        Shape {
            files: 1_200,
            resolved_files: 100,
            calls: 2,
        },
    );
    index::ensure_graph_segment(&db).unwrap();
    let opened = reader::open_at(r.path(), &db, GraphStorage::File).unwrap();
    let snap = &opened.snapshot;
    let c = snap.seg.counts();
    let bound = index::areas::projection_bound(&snap.seg, snap.resolved_files()).unwrap();
    assert_eq!(bound.admitted, 1_000, "{bound:?}");
    assert_eq!(bound.passes, index::areas::STANDARD_MAX_ITERATIONS);
    let whole_segment = (u64::from(c.symbols) + u64::from(c.edges))
        * (u64::from(index::areas::STANDARD_MAX_ITERATIONS) + 1);
    let charge = index::flows::areas_cost(&snap.seg, snap.resolved_files()).unwrap();
    assert!(
        charge * 4 < whole_segment,
        "lexical edges dominate, so the projection's charge is a fraction of the segment's: \
         {charge} against {whole_segment}"
    );
    let built = index::flows::FlowIndex::build(
        snap,
        index::flows::BuildBudget {
            steps: whole_segment,
            time: None,
        },
    )
    .unwrap_or_else(|e| panic!("admitted under the whole-segment charge: {e:?}"));
    assert!(
        built.build_steps < whole_segment,
        "{} steps",
        built.build_steps
    );
}

/// C-FLOWS: a propagation pass visits the projection's pairs, not every record of an
/// admitted symbol, so the records the read pass skips (lexical `structure`, imports,
/// accesses) are charged once. Charging them once per pass as well (the bound before this)
/// spent the budget on visits the build never makes: a repository whose admitted symbols
/// carry many lexical records would answer `flows_unavailable:steps` in every generation.
/// Here every symbol of a standard-mode store (10k symbols, 21 charged passes before) has
/// three lexical records of five, and the budget is exactly that old charge for the areas
/// pass alone: the old bound refused the build at its start, the new one builds within it.
#[test]
fn the_areas_charge_reads_the_lexical_records_once_not_once_per_pass() {
    let r = repo(&[("README.md", "synthetic\n")]);
    let head = git(r.path(), &["rev-parse", "HEAD"]);
    let dir = index_dir();
    let db = dir.path().join(index::DB_FILE);
    synthetic_store_of(
        &db,
        &head,
        1,
        Shape {
            files: 1_000,
            resolved_files: 1_000,
            calls: 2,
        },
    );
    index::ensure_graph_segment(&db).unwrap();
    let opened = reader::open_at(r.path(), &db, GraphStorage::File).unwrap();
    let snap = &opened.snapshot;
    let bound = index::areas::projection_bound(&snap.seg, snap.resolved_files()).unwrap();
    assert_eq!(bound.admitted, 10_000, "{bound:?}");
    assert_eq!(bound.passes, index::areas::STANDARD_MAX_ITERATIONS);
    assert_eq!(
        bound.read, 50_000,
        "five downstream records each: {bound:?}"
    );
    assert!(
        bound.projected > 0 && bound.projected <= 20_000,
        "at most two resolved calls each: {bound:?}"
    );
    // the old charge: every record of an admitted symbol, both directions, in the read
    // pass and in each of the 20 passes
    let incident = 2 * bound.read;
    let old_charge = bound.scanned + (u64::from(bound.passes) + 1) * (bound.admitted + incident);
    let charge = index::flows::areas_cost(&snap.seg, snap.resolved_files()).unwrap();
    assert!(
        charge * 2 < old_charge,
        "lexical records are read once: {charge} against {old_charge}"
    );
    let built = index::flows::FlowIndex::build(
        snap,
        index::flows::BuildBudget {
            steps: old_charge,
            time: None,
        },
    )
    .unwrap_or_else(|e| panic!("built within the old areas charge alone: {e:?}"));
    assert!(built.build_steps < old_charge, "{}", built.build_steps);
}

/// The flows build of a 100k-symbol synthetic store of `shape`, run as the supervisor runs
/// it (a one-shot core's allocator environment, the default budget) and sampled: its answer
/// and its dirty and RSS peaks in MiB.
fn flows_build_peaks(shape: Shape) -> (Value, f64, f64) {
    let r = repo(&[("README.md", "synthetic\n")]);
    let head = git(r.path(), &["rev-parse", "HEAD"]);
    let dir = index_dir();
    let db = dir.path().join(index::DB_FILE);
    synthetic_store_of(&db, &head, 1, shape);
    index::ensure_graph_segment(&db).unwrap();
    let out_path = dir.path().join("flow-index.json");
    let mut cmd = flow_index_command(dir.path(), r.path().to_str().unwrap());
    if cfg!(debug_assertions) {
        // a debug build runs past the 5 s net; give it room so the reading covers a
        // whole build
        cmd.arg("--time-ms=120000");
    }
    let peaks =
        memprobe::child_peaks(cmd.stdout(Stdio::from(fs::File::create(&out_path).unwrap())));
    assert!(peaks.status.success(), "{:?}", peaks.status);
    let answer: Value = serde_json::from_slice(&fs::read(&out_path).unwrap()).unwrap();
    peaks.assert_sampled_dirty("flows build of 100k symbols");
    let (dirty, rss, tree) = (
        memprobe::mib(peaks.dirty),
        memprobe::mib(peaks.rss),
        memprobe::mib(peaks.tree_rss),
    );
    eprintln!(
        "flows build of 100k symbols at {} calls each: dirty peak {dirty:.1} MiB, RSS peak \
         {rss:.1} MiB (wait4 {tree:.1}); {answer}",
        shape.calls
    );
    if answer["outcome"] == "built" {
        let stored = index::flows::stored_path(dir.path(), answer["segment"].as_str().unwrap());
        let stored_bytes = fs::metadata(&stored).unwrap().len();
        eprintln!("stored flow index: {stored_bytes} bytes");
        assert!(
            stored_bytes < 1 << 20,
            "the stored index is small: {stored_bytes}"
        );
    }
    (answer, dirty, rss)
}

/// C-FLOWS: the flows build runs one-shot (`index flow-index`) inside the supervisor's heavy
/// slot, declared at the release binary's measured peak (`heavyFlowsBytes`, api-go
/// internal/rustcore/flows.go). This runs it on the 100k-symbol call-dense store and holds
/// its RSS to that declaration (the debug build to its own measured line) and its dirty
/// peak to a strict bound of its own.
#[test]
#[cfg_attr(
    not(target_os = "linux"),
    ignore = "RSS lines are set on Linux; macOS's allocator measures above them"
)]
fn flows_build_on_a_100k_symbol_store_stays_within_its_line() {
    let (answer, dirty, rss) = flows_build_peaks(RESIDENT);
    assert_eq!(answer["outcome"], "built", "{answer}");
    assert!(answer["flows"].as_u64().unwrap() > 0, "{answer}");
    let line = memprobe::rss_line(FLOWS_BUILD_RSS_LINE_MIB, FLOWS_BUILD_DEBUG_RSS_MIB);
    assert!(
        rss <= line,
        "flows build RSS peak {rss:.1} MiB over the {line} MiB line"
    );
    assert!(
        dirty <= FLOWS_BUILD_DIRTY_MIB,
        "flows build dirty peak {dirty:.1} MiB over its {FLOWS_BUILD_DIRTY_MIB} MiB bound"
    );
}

/// C-FLOWS: the declaration holds at denser call graphs than the resident store's two
/// resolved calls per symbol. Three per symbol (300k, `MAX_PROJECTED_RECORDS`) is the
/// densest graph the build takes on at the envelope's 100k symbols, and builds within the
/// line; five per symbol is refused for its size before the projection is allocated, so
/// it stays far under the line instead of passing it before the step budget runs out.
#[test]
#[cfg_attr(
    not(target_os = "linux"),
    ignore = "RSS lines are set on Linux; macOS's allocator measures above them"
)]
fn flows_build_on_a_call_denser_100k_symbol_store_stays_within_its_line() {
    let line = memprobe::rss_line(FLOWS_BUILD_RSS_LINE_MIB, FLOWS_BUILD_DEBUG_RSS_MIB);
    let (answer, dirty, rss) = flows_build_peaks(Shape {
        calls: 3,
        ..RESIDENT
    });
    assert_eq!(answer["outcome"], "built", "{answer}");
    assert!(
        rss <= line,
        "three calls per symbol: RSS peak {rss:.1} MiB over the {line} MiB line"
    );
    assert!(
        dirty <= FLOWS_DENSE_BUILD_DIRTY_MIB,
        "three calls per symbol: dirty peak {dirty:.1} MiB over {FLOWS_DENSE_BUILD_DIRTY_MIB} MiB"
    );
    let (answer, dirty, rss) = flows_build_peaks(Shape {
        calls: 5,
        ..RESIDENT
    });
    assert_eq!(answer["outcome"], "flows_unavailable:size", "{answer}");
    assert!(
        rss <= line && dirty <= FLOWS_BUILD_DIRTY_MIB,
        "five calls per symbol, refused: RSS {rss:.1} MiB, dirty {dirty:.1} MiB"
    );
}

/// The flows build's line: the heavy slot's declaration for it (api-go
/// internal/rustcore/flows.go `heavyFlowsBytes`, 36 MiB), which must not be lower. Measured
/// on the Linux build box (release, three runs each, 2026-12-15): 32.2-32.6 MiB RSS at two
/// resolved calls per symbol, 34.0-34.3 MiB at three (`MAX_PROJECTED_RECORDS`), 12.6-12.7
/// MiB for five, refused for size.
const FLOWS_BUILD_RSS_LINE_MIB: f64 = 36.0;

/// The debug build's RSS line for the same builds: the debug binary's larger text pages in
/// at 42.6-42.7 MiB RSS at two calls per symbol and 44.3-44.7 MiB at three (three runs
/// each, 2026-12-15), with about the release build's dirty peak.
const FLOWS_BUILD_DEBUG_RSS_MIB: f64 = 48.0;

/// The build's own dirty memory at two calls per symbol, strictly, in either profile:
/// 21.6 MiB in release and 22.2 MiB in debug (three runs each, 2026-12-15), so a growth of
/// about 3 MiB fails here while the RSS line still has room.
const FLOWS_BUILD_DIRTY_MIB: f64 = 25.0;

/// The same at three calls per symbol: 23.5 MiB in release, 24.0 MiB in debug.
const FLOWS_DENSE_BUILD_DIRTY_MIB: f64 = 27.0;
