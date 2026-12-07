//! Retained-heap proof for the index's serialization path (WS-N17).
//!
//! The build streams one file at a time: read, parse, extract, write the rows, drop the
//! tree and the facts, and only then write the graph segment (see [`super::process`]
//! and [`super::full_build`]). That drop discipline predates this row; what was missing
//! was evidence that the parsed, tree-heavy structures are truly unreachable once the
//! store's serialized output is published. This module is that evidence.
//!
//! # How it measures
//!
//! The library cannot own a `#[global_allocator]` (the crate is
//! `#![forbid(unsafe_code)]`), so the counting allocator lives in the test
//! (`tests/retained_heap.rs`), exactly as `tests/exactscan_memory.rs` does for the exact
//! scan. It forwards every request to the system allocator and calls [`note_alloc`] and
//! [`note_dealloc`], so this module knows which bytes are live. Two further hooks cover
//! what the Rust allocator cannot see:
//!
//! - the tree-sitter parse sites own each parsed tree in a [`TrackedTree`]: a newtype that
//!   registers the tree's root-node id in `new` and deregisters it in its own `Drop`, so the
//!   registry follows the tree's ownership rather than a separate guard's scope. A tree
//!   moved into a longer-lived owner (or a collection) keeps its entry and is reported live
//!   at the serialization checkpoint. tree-sitter allocates trees through C `malloc`, which
//!   is why liveness rather than bytes is what the newtype records. This is not a general
//!   reachability proof: a `tree_sitter::Tree` cloned through `Deref` is a second handle to
//!   the same tree that this module never registered, so only trees built by
//!   [`TrackedTree::new`] are counted.
//! - the segment write ([`super::write_graph_segment`]) is bracketed by a phase and a
//!   checkpoint, so the live heap just before it is known.
//!
//! The hooks are inert unless a test turns them on with [`begin`]; with them off each
//! hook is a couple of relaxed atomic loads with no allocation and no syscall, and the
//! segment-size `stat` is skipped entirely.
//! With them on, the index entry points ([`super::build`], [`super::update`]) and the
//! symbol-graph build hold a [`RunScope`], which opens a run at the start and records it
//! on drop (wherever the scope returns). A run reports, in bytes:
//!
//! - `baseline`: the live Rust heap at the start of the file loop (the scan and the
//!   fixture state that legitimately outlive the build), so per-file retention is what
//!   the reading above it measures;
//! - `parse_peak`: the high-water mark while files were parsed -- one file's facts and
//!   text, the Rust-side part of the build's own peak;
//! - `retained_before_serialize`: the live heap just before the graph segment is
//!   written, after the file loop, the edge phase and the connection's close;
//! - `retained_after_scan_release`: the live heap just after the file loop's writer and
//!   the scan's candidates were freed, before the edge/FTS phases allocate. The proof has
//!   two arms: `retained_after_scan_release <= baseline + slack`, and the pre-serialize
//!   reading `<= min(baseline, retained_after_scan_release) + slack`. A per-file leak
//!   raises this reading and the pre-serialize one together (but not the pre-loop
//!   baseline), so the baseline arms are what catch it, while the post-release term keeps
//!   the allowance from counting the freed candidates' bytes as retention;
//! - `serialize_peak`: the high-water mark while the segment was written;
//! - `segment_bytes`: the segment's size on disk (it streams, so it is never held whole);
//! - `graph_cache_retained` / `trees_live_at_graph_cache`: the same two readings just
//!   before the shared symbol-graph cache stores its snapshot (`store_graph`);
//! - `tree_parses` / `tree_drops`: parse trees registered and released by [`TrackedTree`];
//! - `trees_live_at_checkpoint`: trees still registered at `BeforeSerialize` -- zero unless
//!   a tree handed out by a parse site is still owned somewhere, and it must be 0.
//!
//! The post-release reading not rising above the baseline, the pre-serialize reading not
//! rising above `min(baseline, retained_after_scan_release)` (each within the slack),
//! `trees_live_at_checkpoint` 0 and `tree_drops == tree_parses` together are the evidence:
//! with the probe on, the serialized store is published while the per-file facts and the
//! trees the parse sites handed out are gone.
//!
//! Only the Rust allocator is counted. SQLite's own `malloc` (bundled C) is not, so the
//! numbers describe the Rust-side structures this row is about; the registry's own
//! bookkeeping is deliberately untracked (see [`note_alloc`]).

use std::cell::Cell;
use std::collections::HashMap;
use std::sync::Mutex;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};

use serde::Serialize;

/// Where a build is, for the per-phase high-water marks.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Phase {
    /// Before the file loop.
    Setup,
    /// The per-file read/parse/extract/write loop.
    Parse,
    /// The edge and FTS phases between the file loop and the segment write.
    Edges,
    /// Writing the graph segment.
    Serialize,
}

/// A point in the build whose live-heap reading is kept.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Checkpoint {
    /// The build's parse state is gone and the graph segment is about to be written.
    BeforeSerialize,
    /// The file loop's writer and the scan's candidates have just been freed, before
    /// the edge/FTS phases allocate. On its own this reading proves nothing about
    /// per-file retention, because a per-file leak is live here too. It is the lower of
    /// the two comparison points for the serialization reading (the scan's candidates
    /// are gone here); per-file retention is caught by the separate bound of this
    /// reading against the pre-loop baseline.
    AfterScanRelease,
    /// The per-file features are stored and the graph snapshot is about to be stored
    /// (the shared graph cache, `indexcache::store_graph`).
    BeforeGraphCacheStore,
}

/// One build's retained-heap record, in bytes.
#[derive(Debug, Clone, Default, Serialize)]
pub struct RetainedProbe {
    /// Live Rust heap when the build started.
    pub baseline: u64,
    /// High-water mark of the parse phase.
    pub parse_peak: u64,
    /// Live Rust heap just before the graph segment was written.
    pub retained_before_serialize: u64,
    /// Live Rust heap just after the file loop's writer and the scan's candidates were
    /// freed, before the edge/FTS phases allocate. On the full build (where this
    /// checkpoint is taken) the proven bound is
    /// `retained_before_serialize <= min(baseline, this) + slack`.
    pub retained_after_scan_release: u64,
    /// High-water mark of the segment write.
    pub serialize_peak: u64,
    /// The written segment's size on disk.
    pub segment_bytes: u64,
    /// Live Rust heap just before the graph snapshot was stored to the shared cache.
    pub graph_cache_retained: u64,
    /// Live parse trees at that same point.
    pub trees_live_at_graph_cache: u64,
    /// Parse trees registered by the extraction sites.
    pub tree_parses: u64,
    /// Parse trees released by them.
    pub tree_drops: u64,
    /// Trees still registered at the `BeforeSerialize` checkpoint.
    pub trees_live_at_checkpoint: u64,
}

struct Run {
    /// Live heap at the start of the file loop; set when the phase first becomes
    /// `Parse`, so the scan and setup that legitimately outlive the build are included
    /// and only per-file state is measured against it.
    baseline: Option<u64>,
    phase: Phase,
    live: u64,
    parse_peak: u64,
    serialize_peak: u64,
    retained_before_serialize: u64,
    retained_after_scan_release: u64,
    segment_bytes: u64,
    graph_cache_retained: u64,
    trees_live_at_graph_cache: u64,
    tree_parses: u64,
    tree_drops: u64,
    trees_live_at_checkpoint: u64,
}

#[derive(Default)]
struct Inner {
    live: HashMap<usize, u64>,
    /// Live trees, with whether the run that opened when they were parsed is theirs to
    /// count. A tree parsed before [`mark`] is not.
    trees: HashMap<usize, bool>,
    run: Option<Run>,
}

static ACTIVE: AtomicBool = AtomicBool::new(false);
thread_local! {
    /// Depth of `note_*` calls on this thread; a nested allocation (the registry's own
    /// growth) is ignored rather than re-entering the registry lock. It must be per
    /// thread: a process-wide counter made every other thread's hooks skip while one
    /// thread was inside a hook, so allocations and tree registrations were dropped at
    /// random whenever two threads allocated at once (the parallel test harness did).
    /// The `const` initializer and a `Cell` with no destructor keep the access free of
    /// allocation and of thread-exit registration, so the global allocator can call it.
    static IN_HOOK: Cell<usize> = const { Cell::new(0) };
}

/// Test-only negative-check switch: bytes a simulated per-file leak holds from the edge
/// phase until the run records. Zero (every shipped build's value) disables the hook.
static SIMULATED_LEAK: AtomicUsize = AtomicUsize::new(0);

fn simulated_leak_buffer() -> &'static Mutex<Vec<u8>> {
    static BUFFER: Mutex<Vec<u8>> = Mutex::new(Vec::new());
    &BUFFER
}

/// Test-only: arm a one-shot simulated per-file leak of `bytes`. The next run allocates
/// that many bytes at its edge phase and holds them until it records, so both the
/// post-release and the pre-serialize readings rise while the pre-loop baseline does not --
/// the shape of a real per-file leak. A negative test asserts the retained-heap bound
/// rejects it. Nothing in a shipped build calls this; with it zero the hook is one relaxed
/// load and allocates nothing.
#[doc(hidden)]
pub fn arm_simulated_leak(bytes: u64) {
    SIMULATED_LEAK.store(bytes as usize, Ordering::Relaxed);
}

/// Test-only: disarm the simulated leak. A run that records also disarms it, so an armed
/// switch never reaches the next test.
#[doc(hidden)]
pub fn disarm_simulated_leak() {
    SIMULATED_LEAK.store(0, Ordering::Relaxed);
}

/// Hold the simulated leak, if armed. Called at the edge phase, after the pre-loop baseline
/// was read, so the allocation is live at both post-loop readings and absent from the
/// baseline. Allocates outside the registry lock so the counting allocator records it.
fn hold_simulated_leak() {
    let bytes = SIMULATED_LEAK.load(Ordering::Relaxed);
    if bytes == 0 {
        return;
    }
    let buffer = vec![0u8; bytes];
    *simulated_leak_buffer()
        .lock()
        .unwrap_or_else(|e| e.into_inner()) = buffer;
}

/// Free the simulated leak (if any) and disarm it.
fn release_simulated_leak() {
    if SIMULATED_LEAK.load(Ordering::Relaxed) == 0 {
        return;
    }
    *simulated_leak_buffer()
        .lock()
        .unwrap_or_else(|e| e.into_inner()) = Vec::new();
    SIMULATED_LEAK.store(0, Ordering::Relaxed);
}

fn registry() -> &'static Mutex<Inner> {
    static REGISTRY: std::sync::LazyLock<Mutex<Inner>> =
        std::sync::LazyLock::new(|| Mutex::new(Inner::default()));
    &REGISTRY
}

/// Turn the hooks on for this process (an integration test's first act).
pub fn begin() {
    ACTIVE.store(true, Ordering::SeqCst);
}

/// Whether the hooks are on in this process. A shipped build can test this before doing
/// work that only feeds a reading (for example the segment size's `stat`).
pub fn active() -> bool {
    ACTIVE.load(Ordering::Relaxed)
}

fn busy() -> bool {
    !ACTIVE.load(Ordering::Relaxed) || IN_HOOK.with(|d| d.get() > 0)
}

fn enter() -> std::sync::MutexGuard<'static, Inner> {
    IN_HOOK.with(|d| d.set(d.get() + 1));
    match registry().lock() {
        Ok(g) => g,
        Err(e) => e.into_inner(),
    }
}

fn leave() {
    IN_HOOK.with(|d| d.set(d.get() - 1));
}

fn live_bytes(live: &HashMap<usize, u64>) -> u64 {
    live.values().copied().sum()
}

impl Run {
    fn new(live: u64) -> Self {
        Run {
            baseline: None,
            phase: Phase::Setup,
            live,
            parse_peak: live,
            serialize_peak: 0,
            retained_before_serialize: 0,
            retained_after_scan_release: 0,
            segment_bytes: 0,
            graph_cache_retained: 0,
            trees_live_at_graph_cache: 0,
            tree_parses: 0,
            tree_drops: 0,
            trees_live_at_checkpoint: 0,
        }
    }

    fn observe(&mut self, phase: Phase) {
        match phase {
            Phase::Parse => {
                self.parse_peak = self.parse_peak.max(self.live);
            }
            Phase::Serialize => self.serialize_peak = self.serialize_peak.max(self.live),
            Phase::Setup | Phase::Edges => {}
        }
    }
}

/// A successfully returned allocation became live.
pub fn note_alloc(addr: usize, size: u64) {
    if busy() {
        return;
    }
    let mut inner = enter();
    // Liveness is tracked from [`begin`] on, not only inside a run: the run's baseline
    // is the heap that already exists when it opens.
    let prior = inner.live.insert(addr, size).unwrap_or(0);
    if let Some(run) = inner.run.as_mut() {
        // replace any prior size at this address; a saturating subtract keeps a missed
        // free from making the live reading wrap (it only overstates, never underflows).
        run.live = run.live.saturating_sub(prior).saturating_add(size);
        let phase = run.phase;
        run.observe(phase);
    }
    leave();
}

/// A live allocation was returned to the allocator.
///
/// An address this module never saw allocated (an allocation made before [`begin`], or
/// by the C side) is ignored: subtracting it would push the live reading below the
/// baseline and make the retained-heap assertion easier to satisfy, so the reading is
/// deliberately allowed only to overstate what is live.
pub fn note_dealloc(addr: usize, _size: u64) {
    if busy() {
        return;
    }
    let mut inner = enter();
    if let Some(freed) = inner.live.remove(&addr)
        && let Some(run) = inner.run.as_mut()
    {
        run.live = run.live.saturating_sub(freed);
    }
    leave();
}

/// A parse tree was registered at `addr`; `in_run` says a run was open, so its drop is
/// counted in this run (a tree parsed before [`mark`] is not).
pub(crate) fn note_tree_parsed(addr: usize) {
    if busy() {
        return;
    }
    let mut inner = enter();
    let in_run = inner.run.is_some();
    inner.trees.insert(addr, in_run);
    if let Some(run) = inner.run.as_mut() {
        run.tree_parses += 1;
    }
    leave();
}

/// The tree registered by [`note_tree_parsed`] was released.
pub(crate) fn note_tree_dropped(addr: usize) {
    if busy() {
        return;
    }
    let mut inner = enter();
    let counted = inner.trees.remove(&addr).unwrap_or(false);
    if counted && let Some(run) = inner.run.as_mut() {
        run.tree_drops += 1;
    }
    leave();
}

/// A parsed tree the probe can see. It owns the tree, so registration follows the tree's
/// ownership: `new` registers the root-node id and this newtype's `Drop` deregisters it.
/// Moving the value into a longer-lived owner (a `Vec`, a struct field, a cache) moves the
/// tree and its registration together, so the checkpoint reports it live; dropping the
/// owner does both. When the probe is off `new` and `Drop` each read [`active`] and the
/// newtype is otherwise a plain wrapper over `tree_sitter::Tree`.
///
/// Limit: this is not a general reachability proof. A `tree_sitter::Tree` cloned through
/// `Deref` (or taken out of the wrapper some other way) is a second handle to the same
/// tree that this module never registered; liveness is known only for the newtypes the
/// parse sites created.
pub struct TrackedTree(tree_sitter::Tree);

impl TrackedTree {
    /// Take ownership of a parsed tree for the probe. The `active` load is the whole cost
    /// when the probe is off, which is every shipped build.
    pub fn new(tree: tree_sitter::Tree) -> Self {
        if active() {
            note_tree_parsed(tree.root_node().id());
        }
        TrackedTree(tree)
    }
}

impl std::ops::Deref for TrackedTree {
    type Target = tree_sitter::Tree;

    fn deref(&self) -> &tree_sitter::Tree {
        &self.0
    }
}

impl std::ops::DerefMut for TrackedTree {
    fn deref_mut(&mut self) -> &mut tree_sitter::Tree {
        &mut self.0
    }
}

impl Drop for TrackedTree {
    fn drop(&mut self) {
        if active() {
            note_tree_dropped(self.0.root_node().id());
        }
    }
}

/// How many trees [`TrackedTree`] currently holds registered (0 unless the hooks are on).
/// `trees_live_at_checkpoint` is this same count read at the checkpoint.
pub fn live_trees() -> u64 {
    let inner = registry().lock().unwrap_or_else(|e| e.into_inner());
    inner.trees.len() as u64
}

/// Open a run for a build about to start. No-op unless the hooks are on, and a no-op
/// when a run is already open (a full rebuild reached through `update` must not reset
/// the baseline of the run `update` opened).
pub(crate) fn mark() {
    if !ACTIVE.load(Ordering::Relaxed) {
        return;
    }
    let mut inner = enter();
    if inner.run.is_none() {
        let live = live_bytes(&inner.live);
        inner.run = Some(Run::new(live));
    }
    leave();
}

/// Move the run to `phase` (no-op outside a run).
pub(crate) fn note_phase(phase: Phase) {
    if busy() {
        return;
    }
    if phase == Phase::Edges {
        hold_simulated_leak();
    }
    let mut inner = enter();
    let live = live_bytes(&inner.live);
    if let Some(run) = inner.run.as_mut() {
        if phase == Phase::Parse && run.baseline.is_none() {
            run.baseline = Some(live);
            run.live = live;
        }
        run.phase = phase;
        run.observe(phase);
    }
    leave();
}

/// Record the live heap at `checkpoint` (no-op outside a run).
pub(crate) fn note_checkpoint(checkpoint: Checkpoint) {
    if busy() {
        return;
    }
    let mut inner = enter();
    let live = live_bytes(&inner.live);
    let trees = inner.trees.len() as u64;
    if let Some(run) = inner.run.as_mut() {
        match checkpoint {
            Checkpoint::BeforeSerialize => {
                run.retained_before_serialize = live;
                run.trees_live_at_checkpoint = trees;
            }
            Checkpoint::AfterScanRelease => run.retained_after_scan_release = live,
            Checkpoint::BeforeGraphCacheStore => {
                run.graph_cache_retained = live;
                run.trees_live_at_graph_cache = trees;
            }
        }
    }
    leave();
}

/// Record the written segment's size (no-op outside a run).
pub(crate) fn note_segment_written(size: u64) {
    if busy() {
        return;
    }
    let mut inner = enter();
    if let Some(run) = inner.run.as_mut() {
        run.segment_bytes = size;
    }
    leave();
}

/// Close the run and return its record; None when the hooks are off or no run is open.
/// The record is also kept as [`last_probe`], so a build called through the library
/// leaves its reading where a test can read it.
pub(crate) fn record_build() -> Option<RetainedProbe> {
    if busy() {
        return None;
    }
    release_simulated_leak();
    let mut inner = enter();
    let record = inner.run.take().map(|run| RetainedProbe {
        baseline: run.baseline.unwrap_or(0),
        parse_peak: run.parse_peak,
        retained_before_serialize: run.retained_before_serialize,
        retained_after_scan_release: run.retained_after_scan_release,
        serialize_peak: run.serialize_peak,
        segment_bytes: run.segment_bytes,
        graph_cache_retained: run.graph_cache_retained,
        trees_live_at_graph_cache: run.trees_live_at_graph_cache,
        tree_parses: run.tree_parses,
        tree_drops: run.tree_drops,
        trees_live_at_checkpoint: run.trees_live_at_checkpoint,
    });
    leave();
    if let Some(record) = &record {
        *last().lock().unwrap_or_else(|e| e.into_inner()) = Some(record.clone());
    }
    record
}

fn last() -> &'static Mutex<Option<RetainedProbe>> {
    static LAST: Mutex<Option<RetainedProbe>> = Mutex::new(None);
    &LAST
}

/// The most recent build's record (`record_build` keeps it), if any.
pub fn last_probe() -> Option<RetainedProbe> {
    last().lock().unwrap_or_else(|e| e.into_inner()).clone()
}

/// Opens a run for a scope and records it when the scope ends, whatever path the scope
/// takes out (an early error return records the run it did). Every build entry point
/// (`index::build`, `index::update`, `symbolgraph::build_graph`) opens one; `mark` is a
/// no-op while a run is open, so a full rebuild an update escalates to shares the run
/// the update opened.
pub(crate) struct RunScope;

impl RunScope {
    pub(crate) fn open() -> Self {
        mark();
        RunScope
    }
}

impl Drop for RunScope {
    fn drop(&mut self) {
        record_build();
    }
}
