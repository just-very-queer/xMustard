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
//! themselves (`retained::TrackedTree`, which owns the tree and registers it in its
//! constructor), and the Rust heap figures are stated as such: the row's subject is the
//! parsed, tree-heavy Rust structures, not SQLite's own buffers.
//!
//! The heap bound compares the pre-serialize reading against the lower of the pre-loop
//! baseline and the post-release reading, plus slack, and separately requires the
//! post-release reading not to exceed the baseline. The baseline arm is what catches
//! per-file retention: a fact set the file loop leaked into a longer-lived owner is live at
//! the post-loop checkpoints *and* at the pre-serialize one, so a bound between those two
//! readings alone passes. The `a_simulated_per_file_leak_fails_the_retained_bound` and
//! `a_tree_moved_into_a_longer_lived_owner_stays_registered` tests prove the two bounds
//! bite by deliberately retaining a small allocation and a parsed tree.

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

/// Slack over `min(baseline, retained_after_scan_release)` for the pre-segment reading, in
/// bytes. It covers the edge/FTS phases' residual state and the writer's read buffers.
/// Per-file retention is detected once it exceeds the scan candidates' freed bytes plus
/// this slack (about 45 KiB on the 401-file fixture); a smaller per-file leak is below
/// this bound's resolution.
const PRE_SERIALIZE_SLACK: u64 = 8 << 10;

/// Bytes the negative test's simulated per-file leak holds: ~160 B for each of the 401
/// files, the shape of one small structure retained per file.
const SIMULATED_LEAK_BYTES: u64 = 64 << 10;

/// The parsed-tree-then-drop proof shared by the paths below.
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

/// The retained-heap bound. Two readings are compared because each alone has a hole: a
/// per-file leak the loop leaves in a longer-lived owner is live when the `AfterScanRelease`
/// checkpoint is read *and* just before the segment write, so a bound between those two
/// readings passes; the pre-loop baseline is read before the loop, so it does not rise with
/// the leak and the `<= baseline` arm catches it. The post-release arm keeps the allowance
/// from counting the scan's freed candidates as retention, and the `AfterScanRelease <=
/// baseline` arm rejects a loop that ends higher than it started.
fn check_pre_serialize_bound(probe: &retained::RetainedProbe) -> Result<(), String> {
    if probe.baseline == 0 || probe.retained_after_scan_release == 0 {
        return Err(format!("a heap checkpoint was never reached: {probe:#?}"));
    }
    if probe.retained_after_scan_release > probe.baseline + PRE_SERIALIZE_SLACK {
        return Err(format!(
            "the post-release heap {} rose above the pre-loop baseline {} plus \
             {PRE_SERIALIZE_SLACK} B of slack: the file loop retained per-file state: {probe:#?}",
            probe.retained_after_scan_release, probe.baseline
        ));
    }
    let allowed = probe.baseline.min(probe.retained_after_scan_release) + PRE_SERIALIZE_SLACK;
    if probe.retained_before_serialize > allowed {
        return Err(format!(
            "the pre-serialize heap {} exceeds min(baseline {}, post-release {}) plus \
             {PRE_SERIALIZE_SLACK} B of slack: per-file state outlived the file loop: {probe:#?}",
            probe.retained_before_serialize, probe.baseline, probe.retained_after_scan_release
        ));
    }
    Ok(())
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
    // reachability answer for the trees the parse sites handed out) and the live Rust
    // heap did not grow past the lower of the pre-loop baseline and the post-release
    // reading.
    assert_eq!(
        probe.trees_live_at_checkpoint, 0,
        "parsed trees were still reachable when the segment was written: {probe:#?}"
    );
    // The file loop holds one file's facts at a time; the graph segment is written from a
    // fresh connection after that loop. `check_pre_serialize_bound` explains which two
    // readings it compares and why.
    check_pre_serialize_bound(&probe).unwrap_or_else(|e| panic!("{e}"));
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

/// Negative check: the retained-heap bound must bite. A simulated per-file leak -- 64 KiB
/// held from the edge phase, a stand-in for one small structure retained for each of the
/// 401 files -- is live at the post-release checkpoint and just before the segment write,
/// while the pre-loop baseline never saw it. The bound must reject it.
#[test]
#[cfg_attr(
    not(target_os = "linux"),
    ignore = "WS-N17's proof is a Linux measurement; the row says not to infer it from macOS"
)]
fn a_simulated_per_file_leak_fails_the_retained_bound() {
    let _serial = serial();
    retained::begin();
    let r = fresh(400);
    let cfg = IndexConfig {
        use_fact_cache: false,
        ..IndexConfig::default()
    };
    // Armed before the build: the hook allocates at the edge phase, after the baseline.
    retained::arm_simulated_leak(SIMULATED_LEAK_BYTES);
    let report = index::build(r.path(), &cfg).expect("the build runs");
    assert_eq!(report.mode, "full");

    let probe = retained::last_probe().expect("the build left a retained-heap record");
    eprintln!("simulated-leak probe: {probe:#?}");
    // The leak was live at the pre-serialize checkpoint: the reading rose above the
    // leak-free build's.
    assert!(
        probe.retained_before_serialize > probe.baseline,
        "the simulated leak was not held at the checkpoint, so this test proves nothing: {probe:#?}"
    );
    // The old bound (pre-serialize against post-release only) would have accepted it:
    // both readings include the leak. That is the hole the baseline arm closes.
    let post_release_only = probe.retained_after_scan_release + PRE_SERIALIZE_SLACK;
    assert!(
        probe.retained_before_serialize <= post_release_only,
        "the simulated leak also exceeded the post-release-only bound, so it does not isolate \
         the baseline arm: {probe:#?}"
    );
    // ...and the shipped bound rejects it.
    let err = check_pre_serialize_bound(&probe)
        .expect_err("a 64 KiB per-file leak must fail the retained-heap bound");
    eprintln!("retained bound rejected the simulated leak: {err}");
    // The simulated leak is a byte buffer, not a tree: this only checks that arming it
    // did not disturb the tree registry.
    assert_eq!(
        retained::live_trees(),
        0,
        "the simulated leak must not leave a tree registered: {probe:#?}"
    );
}

/// Negative check: a tree moved into a longer-lived owner keeps its registry entry, so
/// `trees_live_at_checkpoint` (the registry count) would report it live. This is what the
/// scope-guard version could not see: its lifetime ended with the parse function, not with
/// the tree.
#[test]
#[cfg_attr(
    not(target_os = "linux"),
    ignore = "WS-N17's proof is a Linux measurement; the row says not to infer it from macOS"
)]
fn a_tree_moved_into_a_longer_lived_owner_stays_registered() {
    let _serial = serial();
    retained::begin();
    retained::disarm_simulated_leak();
    let base = retained::live_trees();

    let mut parser = tree_sitter::Parser::new();
    let grammar: tree_sitter::Language = tree_sitter_typescript::LANGUAGE_TYPESCRIPT.into();
    parser
        .set_language(&grammar)
        .expect("the TypeScript grammar loads");
    let parsed = parser
        .parse("export function worker(x: number) { return x; }\n", None)
        .expect("the source parses");
    let tree = retained::TrackedTree::new(parsed);
    assert_eq!(
        retained::live_trees(),
        base + 1,
        "the probe owns the tree as soon as it is built"
    );

    // Move the tree into a longer-lived owner: the entry follows the tree, so a
    // checkpoint taken now reports it live (this is the assertion that would fail).
    let owner: Vec<retained::TrackedTree> = vec![tree];
    assert_eq!(
        retained::live_trees(),
        base + 1,
        "moving a tree into a longer-lived owner must keep its registry entry, so \
         trees_live_at_checkpoint would be nonzero"
    );
    assert!(
        retained::live_trees() > 0,
        "the checkpoint predicate (trees_live_at_checkpoint == 0) must reject this state"
    );

    // Dropping the owner is what deregisters it.
    drop(owner);
    assert_eq!(
        retained::live_trees(),
        base,
        "dropping the owner must deregister the tree"
    );
}
