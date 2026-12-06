//! Retained-heap proof for the index's serialization path (WS-N17).
//!
//! The build streams one file at a time and drops each file's parse tree and facts
//! before the next; only after the file loop, the edge phase and the connection's
//! close does it write the graph segment. The shared symbol-graph cache likewise stores
//! its per-file features before streaming the graph. These tests prove, by measurement,
//! that at the moment those serialized bytes are written no parse tree is alive and the
//! live Rust heap has not grown past the level it read once the file loop's own state
//! was freed, while the bytes exist on disk.
//!
//! The tests run with `--test-threads=1` (or the SERIAL lock below): the library's probe
//! keeps one run per process.
//!
//! The counting allocator is test code only (the library keeps `#![forbid(unsafe_code)]`),
//! as in `tests/exactscan_memory.rs`. The library's `index::retained` hooks are what
//! turns that allocator into a record: this file is the only test in its binary, so no
//! other test's allocations reach these readings.
//!
//! The tree-sitter parse trees and the bundled SQLite page cache are C allocations that
//! the Rust allocator cannot see. Tree liveness is therefore tracked by the parse sites
//! themselves (`retained::TreeGuard`), and the Rust heap figures are stated as such: the
//! row's subject is the parsed, tree-heavy Rust structures, not SQLite's own buffers.

use std::alloc::{GlobalAlloc, Layout, System};
use std::fs;
use std::path::Path;
use std::process::Command;

use xmustard_core::index::retained;
use xmustard_core::index::{self, config::IndexConfig};

struct Counting;

unsafe impl GlobalAlloc for Counting {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        let ptr = unsafe { System.alloc(layout) };
        if !ptr.is_null() {
            retained::note_alloc(ptr as usize, layout.size() as u64);
        }
        ptr
    }

    unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
        retained::note_dealloc(ptr as usize, layout.size() as u64);
        unsafe { System.dealloc(ptr, layout) };
    }

    unsafe fn realloc(&self, ptr: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
        let out = unsafe { System.realloc(ptr, layout, new_size) };
        if !out.is_null() {
            // the old address is gone; the new one becomes live at its new size.
            retained::note_dealloc(ptr as usize, layout.size() as u64);
            retained::note_alloc(out as usize, new_size as u64);
        }
        out
    }
}

#[global_allocator]
static ALLOCATOR: Counting = Counting;

/// Serialize the tests: the library's probe keeps one run per process, and two
/// concurrent builds would write into the same record (the default test harness runs
/// tests on separate threads).
static SERIAL: std::sync::Mutex<()> = std::sync::Mutex::new(());

fn serial() -> std::sync::MutexGuard<'static, ()> {
    SERIAL.lock().unwrap_or_else(|e| e.into_inner())
}

fn git(root: &Path, args: &[&str]) {
    let out = Command::new("git")
        .arg("-C")
        .arg(root)
        .args(args)
        .output()
        .unwrap();
    assert!(out.status.success(), "git {args:?}");
}

fn write(root: &Path, rel: &str, content: &str) {
    let p = root.join(rel);
    fs::create_dir_all(p.parent().unwrap()).unwrap();
    fs::write(p, content).unwrap();
}

/// A Git repo of `n` small TypeScript files, each with two functions and a reference,
/// so the build parses every file with tree-sitter.
fn repo(n: usize, dir: tempfile::TempDir) -> tempfile::TempDir {
    for i in 0..n {
        write(
            dir.path(),
            &format!("src/m{i:03}.ts"),
            &format!(
                "import {{ shared }} from './shared';\nexport function worker{i:03}(x: number) {{\n  return shared() + x + {i};\n}}\nexport function helper{i:03}(): number {{ return worker{i:03}(1); }}\n"
            ),
        );
    }
    write(
        dir.path(),
        "src/shared.ts",
        "export function shared(): number { return 1; }\n",
    );
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    dir
}

fn fresh(n: usize) -> tempfile::TempDir {
    repo(n, tempfile::TempDir::new().unwrap())
}

/// Slack over the post-release heap for the pre-segment reading, in bytes. The edge/FTS
/// phases and the writer's own read buffers are small and constant; a repository's worth
/// of per-file state would be far above this.
const PRE_SERIALIZE_SLACK: u64 = 8 << 10;

/// The parse-then-drop proof shared by the paths below.
fn assert_source_tree_released(probe: &retained::RetainedProbe, who: &str) {
    assert!(
        probe.tree_parses > 0 && probe.tree_drops > 0,
        "{who}: no tree was parsed, so the proof would be vacuous: {probe:#?}"
    );
    assert_eq!(
        probe.tree_parses, probe.tree_drops,
        "{who}: a tree was parsed and never dropped: {probe:#?}"
    );
}

/// After the build's serialization, the parsed trees and per-file facts are gone: no
/// tree is alive at the checkpoint, the live Rust heap has not grown past the heap read
/// once the scan's candidates were freed, and the serialized store is on disk.
#[test]
#[cfg_attr(
    not(target_os = "linux"),
    ignore = "WS-N17's proof is a Linux measurement; the row says not to infer it from macOS"
)]
fn no_parsed_tree_or_fact_set_survives_the_segment_write() {
    let _serial = serial();
    retained::begin();
    let r = fresh(400);

    let cfg = IndexConfig {
        // cold: nothing is served from the previous store's fact cache.
        use_fact_cache: false,
        ..IndexConfig::default()
    };
    let report = index::build(r.path(), &cfg).expect("the build runs");
    assert_eq!(report.mode, "full");

    let probe = retained::last_probe().expect("the build left a retained-heap record");
    eprintln!("retained-heap probe: {probe:#?}");

    // The proof, part 1: the parse sites ran and registered every tree they dropped.
    assert_source_tree_released(&probe, "index build");

    // The proof, part 2: at the segment write, no tree is alive (the direct
    // reachability answer) and the live Rust heap has not grown past the post-release
    // reading taken once the scan's candidates were freed.
    assert_eq!(
        probe.trees_live_at_checkpoint, 0,
        "parsed trees were still reachable when the segment was written: {probe:#?}"
    );
    // The file loop holds one file's facts at a time; the graph segment is written from a
    // fresh connection after that loop. The comparison point is the `AfterScanRelease`
    // reading, taken once the file loop's writer and the scan's candidates were freed: the
    // baseline is read at the start of the parse phase, when those candidates are still
    // live, so bounding against it would allow their bytes back as per-file retention.
    // A little slack is allowed for the edge/FTS phases' own state and the segment
    // writer's read buffers (SQLite's page cache is C and is not counted here).
    assert!(
        probe.retained_after_scan_release > 0,
        "the post-release checkpoint was never reached: {probe:#?}"
    );
    let allowed = probe.retained_after_scan_release + PRE_SERIALIZE_SLACK;
    assert!(
        probe.retained_before_serialize <= allowed,
        "the pre-serialize heap {} exceeds the post-release heap {} plus {PRE_SERIALIZE_SLACK} B \
         of slack: per-file state outlived the file loop: {probe:#?}",
        probe.retained_before_serialize,
        probe.retained_after_scan_release
    );
    // The proof, part 3: the build really did serialize, and the segment holds the
    // graph (empty output would make the rest vacuous).
    assert!(
        probe.segment_bytes > 400,
        "the segment is too small to be the 401-file graph: {probe:#?}"
    );
    assert!(
        probe.parse_peak > probe.retained_before_serialize,
        "the parse phase never rose above the serialization point, so nothing was \
         measured: {probe:#?}"
    );

    // The store stats agree: every file was parsed and indexed.
    let stats = index::stats(r.path(), &cfg, false).expect("stats");
    assert_eq!(stats["exists"], true, "{stats:#}");
    assert_eq!(stats["coverage"]["indexed_files"], 401, "{stats:#}");
}

/// The same proof on the incremental path: a one-file update serializes a new segment,
/// and still holds no parse tree at that point.
#[test]
#[cfg_attr(
    not(target_os = "linux"),
    ignore = "WS-N17's proof is a Linux measurement; the row says not to infer it from macOS"
)]
fn an_incremental_update_holds_no_tree_when_it_serializes() {
    let _serial = serial();
    retained::begin();
    let r = fresh(120);
    let cfg = IndexConfig {
        use_fact_cache: false,
        ..IndexConfig::default()
    };
    index::build(r.path(), &cfg).expect("the initial build runs");

    // one edit, a fresh history: the update rewrites the one file and writes a segment.
    fs::write(
        r.path().join("src/m000.ts"),
        "export function renamed(): number { return 7; }\n",
    )
    .unwrap();
    git(r.path(), &["add", "-A"]);
    git(r.path(), &["commit", "-qm", "edit"]);

    let up = index::update(r.path(), &cfg, None).expect("the update runs");
    assert_eq!(up.mode, "incremental", "{}", up.reason);

    let probe = retained::last_probe().expect("the update left a retained-heap record");
    eprintln!("incremental retained-heap probe: {probe:#?}");
    assert_source_tree_released(&probe, "index update");
    assert_eq!(
        probe.trees_live_at_checkpoint, 0,
        "the update kept a parsed tree alive through serialization: {probe:#?}"
    );
    assert!(probe.segment_bytes > 0, "{probe:#?}");
}

/// Path 2: the shared symbol-graph cache. When the graph snapshot is stored, the
/// per-file features are already in their cache and every parsed tree is gone.
#[test]
#[cfg_attr(
    not(target_os = "linux"),
    ignore = "WS-N17's proof is a Linux measurement; the row says not to infer it from macOS"
)]
fn the_symbol_graph_cache_holds_no_parsed_tree_when_it_stores_the_graph() {
    let _serial = serial();
    retained::begin();
    let r = fresh(300);

    // `build_symbol_graph_cached` consults the shared cache: a clean tree yields a
    // cacheable identity, so the build stores its features and then the graph.
    let graph = xmustard_core::symbolgraph::build_symbol_graph_cached(r.path(), "ws");
    assert_eq!(graph.file_count, 301, "{}", graph.file_count);

    let probe = retained::last_probe().expect("the graph build left a retained-heap record");
    eprintln!("symbol graph cache retained-heap probe: {probe:#?}");
    assert_source_tree_released(&probe, "symbol graph cache");
    assert_eq!(
        probe.trees_live_at_graph_cache, 0,
        "parsed trees were still reachable when the graph snapshot was stored: {probe:#?}"
    );
    assert!(
        probe.graph_cache_retained > 0,
        "the cache store checkpoint was never reached: {probe:#?}"
    );
}
