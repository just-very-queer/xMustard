//! The query side of the code index (PAR-RT-01, WS-14): snapshots of the graph segment,
//! kept resident by `xmustard-core serve`, and the graph queries search, explain and
//! impact run on them.
//!
//! A [`Snapshot`] is one generation's segment plus its coverage. Inside `serve`,
//! [`Snapshots`] keeps one per repository root (LRU-bounded, dropped by the idle trim).
//! Each read stats `index.db` and its WAL: when neither changed and the commit relation
//! is younger than `envelope::TTL`, the resident snapshot answers without opening the
//! store or running Git. When the store changed, the reader rereads its meta and swaps
//! in the segment meta names, which the index writer wrote before committing the
//! generation; readers never write. Readers of the old snapshot keep it through their
//! `Arc` and its open descriptor, so a swap never tears a read. Concurrent readers of
//! one root wait for one reload (in-flight dedupe).
//!
//! Outside `serve` every call opens the store and the segment once.
//!
//! Queries walk the file projection of the `structure` layer with the legacy graph's
//! rules and orderings (files sorted by path, ties by path), so while edges are lexical
//! the answers equal the legacy graph's on the same edges (`tests/index_query.rs`).

use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet, VecDeque};
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, OnceLock};

use rusqlite::{Connection, OpenFlags, OptionalExtension, params};
use serde_json::{Value, json};

use super::config::IndexConfig;
use super::csr::{self, FILE_IN, FILE_OUT, FileEdge, GraphStorage, Segment};
use super::envelope::{self, Freshness, Relation};
use super::impact;
use super::testkind::TestClass;
use super::{DB_FILE, meta, scan, schema};
use crate::symbolgraph::{
    CoverageLoss, FileCluster, FileImpact, FileRef, Hotspot, ImpactedFile, IndexCoverage,
    IndexWork, QueryGraph, SourceIdentitySummary, SymbolImpact, SymbolRef, SymbolTrace,
    dominant_directory,
};

fn sql(e: rusqlite::Error) -> String {
    format!("index store: {e}")
}

/// Where a root's index lives.
#[derive(Debug, Clone)]
struct Location {
    db: PathBuf,
}

/// The index of `root`, when the root is indexable and has a store. None when the
/// directory is one a reader must not trust, so a poisoned store is never opened
/// (WS-FIX-11).
fn locate(root: &Path) -> Option<Location> {
    let cfg = IndexConfig::load(root).ok()?;
    let layout = scan::layout(root, &cfg).ok()?;
    let dir = super::index_dir(&layout.root, layout.git_dir.as_deref(), &cfg);
    let db = dir.join(DB_FILE);
    if !db.exists() {
        return None;
    }
    super::check_index_dir(&dir, cfg.index_dir.is_some())
        .inspect_err(|e| {
            record_refusal(root, e);
            eprintln!("index: {e}")
        })
        .ok()?;
    Some(Location { db })
}

/// Why the index directory was refused, per root, for the call that follows.
///
/// A refusal and a repository that was never indexed both reach the caller as `None`,
/// and the two need different answers: the first is a security decision the operator
/// must be told about, the second is ordinary. One slot per root, overwritten by the
/// next read of that root and cleared by [`take_last_refusal`], which the caller
/// drains on the same call that saw the `None`. Bounded by the number of roots a
/// process serves, which the resident snapshot table already bounds.
static REFUSALS: OnceLock<Mutex<HashMap<PathBuf, String>>> = OnceLock::new();

fn refusals() -> &'static Mutex<HashMap<PathBuf, String>> {
    REFUSALS.get_or_init(|| Mutex::new(HashMap::new()))
}

fn record_refusal(root: &Path, why: &str) {
    lock(refusals()).insert(refusal_key(root), why.to_string());
}

/// The key a root's refusal is filed under.
///
/// The same root reaches the reader spelled two ways: the caller may pass it
/// relative and the reader may reach it canonical (a temporary directory is a
/// symlink on macOS, so `/tmp/x` and `/private/tmp/x` are one root). Both sides
/// of the slot file under the canonical form, or the operator never learns that
/// the index was refused (WS-FIX-11).
fn refusal_key(root: &Path) -> PathBuf {
    fs::canonicalize(root).unwrap_or_else(|_| root.to_path_buf())
}

/// The refusal recorded for `root` by the read that just failed, if any. Taking it
/// clears it, so a later successful read reports nothing.
pub fn take_last_refusal(root: &Path) -> Option<String> {
    lock(refusals()).remove(&refusal_key(root))
}

/// Stat of the store and its WAL: a commit or a swap changes it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct Stamp([(u64, u64, i64); 2]);

fn stamp(db: &Path) -> Option<Stamp> {
    let key = |p: &Path| {
        fs::metadata(p).ok().map(|m| {
            let k = scan::StatKey::of(&m);
            (k.ino, k.size, k.mtime_ns)
        })
    };
    let wal = PathBuf::from(format!("{}-wal", db.display()));
    Some(Stamp([key(db)?, key(&wal).unwrap_or_default()]))
}

/// The meta a reader needs, read in one statement (one consistent snapshot).
#[derive(Debug, Clone, Default)]
pub struct StoreMeta {
    pub generation: i64,
    /// File name of the generation's graph segment.
    pub graph_segment: String,
    pub last_commit: String,
    pub repo_mode: String,
    pub schema_version: String,
    pub analyzer_version: String,
    /// The repository identity key the last update was run for (`index update
    /// --identity-key`, stamped by the Go orchestrator), or empty.
    pub identity_key: String,
    /// The limitation count stamped with that key, None when none was given.
    pub identity_limitations: Option<usize>,
    /// The last run's counters (meta `last_run`).
    pub last_run: Option<envelope::RefreshCounters>,
    /// Coverage as of the generation; taken by the snapshot at load.
    pub coverage: Option<meta::Coverage>,
    /// The parse bounds the store was built under (meta `config`), so a query that
    /// re-parses a file reads it as the index did; None for a store that does not record
    /// them.
    pub parse_bounds: Option<super::extract::ParseBounds>,
}

fn read_meta(conn: &Connection) -> Result<StoreMeta, String> {
    let mut st = conn.prepare("SELECT key, value FROM meta").map_err(sql)?;
    let rows = st
        .query_map([], |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)))
        .map_err(sql)?;
    let mut m = StoreMeta::default();
    for row in rows {
        let (k, v) = row.map_err(sql)?;
        match k.as_str() {
            "generation" => m.generation = v.parse().unwrap_or(0),
            meta::GRAPH_SEGMENT => m.graph_segment = v,
            "last_commit" => m.last_commit = v,
            "repo_mode" => m.repo_mode = v,
            "schema_version" => m.schema_version = v,
            "analyzer_version" => m.analyzer_version = v,
            meta::IDENTITY_KEY => m.identity_key = v,
            meta::IDENTITY_LIMITATIONS => m.identity_limitations = v.parse().ok(),
            "last_run" => m.last_run = serde_json::from_str(&v).ok(),
            "coverage" => m.coverage = serde_json::from_str(&v).ok(),
            "config" => m.parse_bounds = super::config::parse_bounds_of_fingerprint(&v),
            _ => {}
        }
    }
    Ok(m)
}

fn open_store(db: &Path) -> Result<Connection, String> {
    let conn = Connection::open_with_flags(db, OpenFlags::SQLITE_OPEN_READ_ONLY).map_err(sql)?;
    schema::configure(&conn).map_err(sql)?;
    Ok(conn)
}

/// The file name of the store's current graph segment, read from its meta (empty before
/// the first segment is written).
pub fn current_segment(db: &Path) -> Result<String, String> {
    Ok(read_meta(&open_store(db)?)?.graph_segment)
}

/// The graph segment of the store's current generation, opened, and that generation's
/// meta. Readers never write: a store without a segment (built before WS-14) is an
/// error until its next update writes one. A segment removed by a newer update between
/// the meta read and the open sends the reader back to meta.
pub fn load_segment(db: &Path, storage: GraphStorage) -> Result<(Segment, StoreMeta), String> {
    let dir = db.parent().ok_or("index store has no directory")?;
    let conn = open_store(db)?;
    for _ in 0..3 {
        let m = read_meta(&conn)?;
        if m.graph_segment.is_empty() {
            return Err(
                "the store has no graph segment yet; the next index update writes it".into(),
            );
        }
        let Ok(seg) = Segment::open(&dir.join(&m.graph_segment), storage) else {
            continue;
        };
        if seg.footer.generation != m.generation {
            return Err(format!(
                "graph segment {} is generation {}, meta says {}",
                m.graph_segment, seg.footer.generation, m.generation
            ));
        }
        return Ok((seg, m));
    }
    Err("the store kept changing while its graph segment was opened".into())
}

/// The per-file table every query touches, resident with its snapshot (about 50 bytes
/// per file, so at most ~0.5 MiB inside the envelope): paths as one string heap, the
/// structure stats of the file rows, whether the resolver owns the file's language
/// (impact's layer rule), and the file's test class as the index stored it (impact's
/// and trace's test filter for file nodes).
struct Files {
    heap: String,
    off: Vec<u32>,
    inbound: Vec<u32>,
    dependents: Vec<u32>,
    symbols: Vec<u32>,
    resolved: Vec<bool>,
    /// `testkind::TestClass` per file, from the segment's `FileClass` section.
    class: Vec<u8>,
}

impl Files {
    fn load(seg: &Segment) -> Result<Files, String> {
        let (heap, off) = seg.path_heap()?;
        let rows = seg.file_rows()?;
        crate::passcount::note(crate::passcount::Pass::RowsLoaded, rows.len() as u64);
        let mut files = Files {
            heap,
            off,
            inbound: rows.iter().map(|r| r.inbound).collect(),
            dependents: rows.iter().map(|r| r.dependents).collect(),
            symbols: rows.iter().map(|r| r.symbols).collect(),
            resolved: Vec::with_capacity(rows.len()),
            class: seg.file_classes()?,
        };
        for f in 0..rows.len() as u32 {
            let path = files.path(f);
            let resolved = super::lang::Lang::for_path(path)
                .is_some_and(|l| super::resolve::resolves(l.name()));
            files.resolved.push(resolved);
        }
        Ok(files)
    }

    fn path(&self, f: u32) -> &str {
        let f = f as usize;
        &self.heap[self.off[f] as usize..self.off[f + 1] as usize]
    }
}

/// The file/chunk/symbol counts one generation reports about itself (WS-N20), read
/// from the coverage meta that generation wrote. They are never combined with a newer
/// store's rows: a resident snapshot that trails the store reports its own counts.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct StatusCounts {
    pub eligible_files: usize,
    pub indexed_files: usize,
    pub chunks: usize,
    pub symbols: usize,
    pub references: usize,
    pub edges: usize,
    pub complete: bool,
}

impl StatusCounts {
    pub fn of(c: &meta::Coverage) -> StatusCounts {
        StatusCounts {
            eligible_files: c.eligible_files,
            indexed_files: c.indexed_files,
            chunks: c.chunks,
            symbols: c.symbols,
            references: c.references,
            edges: c.edges,
            complete: c.complete,
        }
    }
}

/// One generation of the index, as queries read it.
pub struct Snapshot {
    pub seg: Segment,
    pub generation: i64,
    pub index_version: String,
    pub coverage: IndexCoverage,
    /// The generation's own counts for the index-status payload (WS-N20); None when the
    /// store's meta carried no coverage (a store from before it existed), so a count is
    /// unknown rather than zero.
    pub status: Option<StatusCounts>,
    files: Files,
    root: PathBuf,
    clusters: OnceLock<Result<Communities, String>>,
    /// The `exported` flag of every symbol, in dense symbol order (WS-38c).
    exported: OnceLock<Result<Vec<bool>, String>>,
    /// The import-cycle report (PAR-IMP-08), computed on first use.
    cycles: OnceLock<Result<super::cycles::CycleReport, String>>,
    /// The flow index impact reads (C-FLOWS): the outcome `index flow-index` stored for
    /// this generation's segment, read on first use once stored and kept until a newer
    /// generation replaces the snapshot. A build that ran out is kept as such: there is no
    /// retry within a generation.
    flows: OnceLock<Result<super::flows::FlowIndex, super::flows::Unavailable>>,
    /// The file name of this generation's graph segment, which names its stored flows.
    segment: String,
    /// Measured callables per language and cognitive value (H-COMPLEX's percentile),
    /// read on the first explain that needs it.
    cognitive: super::context::CognitiveCache,
    /// The store this generation was read from.
    db: PathBuf,
    /// The text lanes' read-only connection (`fts`), opened on first use.
    text: Mutex<Option<Connection>>,
}

/// Read exported flags from the segment's stored generation. `after_generation` is a
/// deterministic test seam for a concurrent writer committing after the snapshot is pinned
/// but before the flags query runs.
fn read_exported_flags(
    conn: &Connection,
    generation: i64,
    symbol_count: usize,
    after_generation: impl FnOnce(),
) -> rusqlite::Result<Result<Vec<bool>, String>> {
    conn.execute_batch("BEGIN DEFERRED")?;
    let result = (|| {
        // This first read pins the SQLite snapshot used by both the check and the flags query.
        let read_generation: String =
            conn.query_row("SELECT value FROM meta WHERE key = 'generation'", [], |r| {
                r.get(0)
            })?;
        if read_generation != generation.to_string() {
            return Ok(Err(format!(
                "store generation {read_generation} does not match the snapshot's {generation}"
            )));
        }
        after_generation();
        // Match csr::load_dense_tables: only admitted files, with symbols in id order. The
        // segment can omit store rows, so checking the final count prevents positional drift.
        let statuses = super::csr::indexed_status_list();
        let mut out = vec![false; symbol_count];
        let mut st = conn.prepare(&format!(
            "SELECT s.exported FROM symbols s
             JOIN files f ON f.id = s.file_id
             WHERE f.parse_status IN ({statuses})
             ORDER BY s.id"
        ))?;
        let mut rows = st.query([])?;
        let mut i = 0usize;
        let mut surplus = false;
        while let Some(row) = rows.next()? {
            if let Some(slot) = out.get_mut(i) {
                *slot = row.get(0)?;
            } else {
                surplus = true;
            }
            i += 1;
        }
        drop(rows);
        drop(st);
        if surplus || i != out.len() {
            return Ok(Err(format!(
                "exported flags: store has {i} rows, segment {} symbols",
                out.len()
            )));
        }
        conn.execute_batch("COMMIT")?;
        Ok(Ok(out))
    })();
    if !matches!(&result, Ok(Ok(_))) {
        let _ = conn.execute_batch("ROLLBACK");
    }
    result
}

/// The module stem a Python file is imported by: its file stem, or its directory's name
/// for a package's `__init__.py`.
fn python_stem(path: &str) -> &str {
    let (dir, file) = path.rsplit_once('/').unwrap_or(("", path));
    match file.rsplit_once('.').map_or(file, |(s, _)| s) {
        "__init__" => dir.rsplit('/').next().unwrap_or(dir),
        s => s,
    }
}

/// The eager import row of `from` behind its Python module-level IMPORTS edge to `to`,
/// for each pair. The edge's `via` is the module of the row that bound it, which several
/// rows can share (`from . import c` and `from . import b`), so among them a row naming
/// the target comes first: its module stem or a symbol an edge of the pair points at,
/// then a row naming no item (`import a.b`, a wildcard), then any other; the earliest
/// line breaks ties. Read in one transaction pinned to `generation`; None when the store
/// holds another one (the lines would be a newer generation's).
fn read_python_import_sites<'p>(
    conn: &Connection,
    generation: i64,
    pairs: &[(u32, u32)],
    path: impl Fn(u32) -> &'p str,
) -> rusqlite::Result<Option<Vec<impact::ImportSite>>> {
    conn.execute_batch("BEGIN DEFERRED")?;
    let result = (|| {
        let read_generation: String =
            conn.query_row("SELECT value FROM meta WHERE key = 'generation'", [], |r| {
                r.get(0)
            })?;
        if read_generation != generation.to_string() {
            return Ok(None);
        }
        let mut id = conn.prepare_cached("SELECT id FROM files WHERE path = ?1")?;
        let mut site = conn.prepare_cached(
            "SELECT i.line, i.module FROM imports i
             WHERE i.file_id = ?1 AND i.kind IN ('import', 'wildcard')
               AND i.module IN (
                   SELECT json_extract(e.via, '$[0]') FROM edges e
                   WHERE e.src_file = ?1 AND e.dst_file = ?2 AND e.kind = 'IMPORTS'
                     AND e.layer = 'symbol' AND e.reason = 'py-import')
             ORDER BY CASE
                 WHEN i.name = ?3 OR i.name IN (
                     SELECT n.name FROM edges e
                     JOIN symbols s ON s.id = e.dst_symbol JOIN names n ON n.id = s.name_id
                     WHERE e.src_file = ?1 AND e.dst_file = ?2 AND e.kind = 'IMPORTS'
                       AND e.layer = 'symbol' AND e.reason = 'py-import') THEN 0
                 WHEN i.name IS NULL OR i.name = '*' THEN 1
                 ELSE 2 END,
               i.line, i.ord
             LIMIT 1",
        )?;
        let mut out = Vec::with_capacity(pairs.len());
        for &(from, to) in pairs {
            let src: Option<i64> = id.query_row([path(from)], |r| r.get(0)).optional()?;
            let dst: Option<i64> = id.query_row([path(to)], |r| r.get(0)).optional()?;
            out.push(match (src, dst) {
                (Some(s), Some(d)) => site
                    .query_row(params![s, d, python_stem(path(to))], |r| {
                        Ok((r.get(0)?, r.get(1)?))
                    })
                    .optional()?,
                _ => None,
            });
        }
        Ok(Some(out))
    })();
    let _ = conn.execute_batch(if result.is_ok() { "COMMIT" } else { "ROLLBACK" });
    result
}

impl Snapshot {
    fn load(
        root: &Path,
        loc: &Location,
        storage: GraphStorage,
    ) -> Result<(Snapshot, Arc<StoreMeta>), String> {
        let (seg, mut m) = load_segment(&loc.db, storage)?;
        let coverage = legacy_coverage(&m, seg.counts().global_symbols as usize);
        // the generation's own counts, before `coverage` is taken off the meta
        let status = m.coverage.as_ref().map(StatusCounts::of);
        m.coverage = None;
        Ok((
            Snapshot {
                files: Files::load(&seg)?,
                generation: m.generation,
                index_version: format!("schema-{}.csr-{}", m.schema_version, csr::FORMAT_VERSION),
                coverage,
                status,
                root: root.to_path_buf(),
                seg,
                clusters: OnceLock::new(),
                exported: OnceLock::new(),
                cycles: OnceLock::new(),
                flows: OnceLock::new(),
                segment: m.graph_segment.clone(),
                cognitive: OnceLock::new(),
                db: loc.db.clone(),
                text: Mutex::new(None),
            },
            Arc::new(m),
        ))
    }

    pub fn root(&self) -> &Path {
        &self.root
    }

    /// Which files have a scope resolver, so their symbols have resolved symbol edges
    /// (WS-38b's `areas` projects over exactly those).
    pub fn resolved_files(&self) -> &[bool] {
        &self.files.resolved
    }

    /// The store this generation was read from.
    pub fn db_path(&self) -> &Path {
        &self.db
    }

    /// The file name of this generation's graph segment.
    pub fn segment_name(&self) -> &str {
        &self.segment
    }

    /// The flow index of this generation: the outcome `index flow-index` stored for its
    /// segment ([`super::flows::load_stored`]), read once and kept beside the snapshot.
    ///
    /// No query builds it. Until it is stored the answer is [`super::flows::PENDING`],
    /// which is not cached, so the first call after the build reads the stored index; the
    /// supervisor starts the build (under its heavy slot) when an answer carries that cause.
    pub fn flow_index(&self) -> Result<&super::flows::FlowIndex, &super::flows::Unavailable> {
        if let Some(done) = self.flows.get() {
            return done.as_ref();
        }
        let dir = self.db.parent().unwrap_or(Path::new("."));
        match super::flows::load_stored(dir, &self.segment, self.generation) {
            Ok(outcome) => self.flows.get_or_init(|| outcome).as_ref(),
            Err(_) => Err(&super::flows::PENDING),
        }
    }

    /// The import-cycle report of this generation, computed once.
    pub fn cycles(&self) -> Result<&super::cycles::CycleReport, String> {
        self.cycles
            .get_or_init(|| super::cycles::compute(self))
            .as_ref()
            .map_err(Clone::clone)
    }

    /// The cache of the cognitive counts explain ranks a callable against.
    pub fn cognitive_cache(&self) -> &super::context::CognitiveCache {
        &self.cognitive
    }

    /// The `exported` flag of every symbol, in dense symbol order.
    ///
    /// The segment does not carry the flag — [`super::csr::SymRow`] holds name, file,
    /// line, kind and local only — so a reader that needs it (WS-38c's entry-point
    /// doubling) reads the one column out of `symbols`. The dense order is `symbols.id`
    /// order, which is how the segment numbers symbols, so the row lines up with
    /// `SymRow` indices. Read once and cached beside the other lazily computed views.
    ///
    /// The read is pinned to the snapshot's own generation (WS-38c-b, decision r4-3). The
    /// segment in `self.seg` was loaded when the snapshot was taken, while this connection
    /// is opened lazily on first use, so a build that committed in between has replaced the
    /// `symbols` rows the flags are read from: the flags would then be a NEWER generation's,
    /// and ordering them by id cannot repair a row that was changed or deleted. Both reads
    /// therefore happen inside ONE deferred read transaction, and the transaction re-reads
    /// `meta.generation` and refuses if it is not the generation the segment was loaded
    /// from. A deferred transaction starts with the read snapshot at its first statement, so
    /// the generation check and the flag query see the same store.
    pub fn exported_by_symbol(&self) -> Result<&[bool], String> {
        self.exported
            .get_or_init(|| {
                // `with_text` takes a closure over `rusqlite::Result`, so the refusal below
                // cannot be a `String` error of its own without every statement in the closure
                // losing its `?`. It is carried as a NESTED `Result` instead: the closure's
                // `R` is `Result<Vec<bool>, String>`, so `with_text` reports a real SQLite
                // failure through its own `index store: {e}` prefix, while a generation
                // mismatch arrives here as the operator-facing message, unhijacked by a
                // variant name that describes a SQLite condition this is not.
                // The outer `Result` is this function's own error type already (that is what
                // `with_text` returns), so the SQLite layer is what is flattened here, and
                // only it.
                self.with_text(|conn: &rusqlite::Connection| {
                    read_exported_flags(
                        conn,
                        self.generation,
                        self.seg.counts().symbols as usize,
                        || {},
                    )
                })
                .and_then(|inner| inner)
            })
            .as_deref()
            .map_err(Clone::clone)
    }

    /// [`Self::exported_by_symbol`]'s flags, read under the same generation pin but on a
    /// query-local connection and not cached: the flows build reads them once per
    /// generation and keeps only its own index, so neither the flag vector nor the pages
    /// the read pulled stay resident (C-FLOWS).
    ///
    /// The two failures are kept apart, because the flows build stores one and not the
    /// other: the outer Err is a read that failed (the store did not open, SQLite I/O or
    /// busy), which may succeed on the next try; the inner Err is a store that disagrees
    /// with the segment (another generation, or rows the segment does not number), which
    /// fails the same way on every try.
    pub fn exported_flags_uncached(&self) -> Result<Result<Vec<bool>, String>, String> {
        self.with_unshared_text(|conn: &rusqlite::Connection| {
            read_exported_flags(
                conn,
                self.generation,
                self.seg.counts().symbols as usize,
                || {},
            )
        })
    }

    /// Run `f` on this snapshot's text connection (the BM25 lanes and chunk rows of
    /// `index.db`), opened read-only on first use and kept with the snapshot: its page
    /// cache (`fts::TEXT_CACHE_KIB`, no mmap) is the resident BM25 cache, and it goes
    /// when a newer generation replaces the snapshot. Readers of one snapshot take turns.
    pub fn with_text<R>(
        &self,
        f: impl FnOnce(&Connection) -> rusqlite::Result<R>,
    ) -> Result<R, String> {
        let mut text = lock(&self.text);
        if text.is_none() {
            *text = Some(super::fts::open(&self.db).map_err(sql)?);
        }
        let conn = text.as_ref().ok_or("index text connection unavailable")?;
        f(conn).map_err(sql)
    }

    #[cfg(test)]
    pub(crate) fn shared_text_lock_available(&self) -> bool {
        self.text.try_lock().is_ok()
    }

    /// Open a query-local text connection for work that may call an external classifier.
    /// The shared snapshot text mutex must never be held across provider execution.
    pub fn with_unshared_text<R>(
        &self,
        f: impl FnOnce(&Connection) -> rusqlite::Result<R>,
    ) -> Result<R, String> {
        let conn = super::fts::open(&self.db).map_err(sql)?;
        f(&conn).map_err(sql)
    }

    /// Files declaring `symbol` (non-local declarations), in path order.
    fn defining_files(&self, symbol: &str) -> Result<BTreeSet<u32>, String> {
        let Some(n) = self.seg.name_id(symbol)? else {
            return Ok(BTreeSet::new());
        };
        let mut out = BTreeSet::new();
        for s in self.seg.symbols_named(n)? {
            let row = self.seg.symbol(s)?;
            if !row.local {
                out.insert(row.file);
            }
        }
        Ok(out)
    }

    /// Distinct neighbours over both directions of the file projection, in path order.
    fn undirected(&self, f: u32) -> Result<BTreeSet<u32>, String> {
        let mut out = BTreeSet::new();
        for adj in [FILE_OUT, FILE_IN] {
            out.extend(
                self.seg
                    .neighbours::<FileEdge>(adj, f)?
                    .iter()
                    .map(|e| e.file),
            );
        }
        Ok(out)
    }

    /// The files that reference `start`, transitively up to `max_depth` hops, each with
    /// its distance, nearest first and in path order within a distance (the legacy
    /// graph's `dependents` over the file projection).
    fn dependents(
        &self,
        start: impl IntoIterator<Item = u32>,
        max_depth: usize,
    ) -> Result<Vec<ImpactedFile>, String> {
        let mut frontier: Vec<u32> = start.into_iter().collect();
        let mut visited: HashSet<u32> = frontier.iter().copied().collect();
        let mut impacted = Vec::new();
        let mut depth = 1;
        while !frontier.is_empty() && depth <= max_depth {
            let mut next = BTreeSet::new();
            for f in &frontier {
                for e in self.seg.neighbours::<FileEdge>(FILE_IN, *f)? {
                    if visited.insert(e.file) {
                        next.insert(e.file);
                    }
                }
            }
            for f in &next {
                impacted.push(ImpactedFile {
                    path: self.files.path(*f).to_string(),
                    distance: depth,
                });
            }
            frontier = next.into_iter().collect();
            depth += 1;
        }
        Ok(impacted)
    }

    fn paths(&self, ids: impl IntoIterator<Item = u32>) -> Vec<String> {
        ids.into_iter()
            .map(|f| self.files.path(f).to_string())
            .collect()
    }

    fn communities(&self) -> Result<&Communities, String> {
        self.clusters
            .get_or_init(|| Communities::compute(&self.seg))
            .as_ref()
            .map_err(Clone::clone)
    }

    fn cluster(&self, c: &Communities, rank: usize) -> Result<FileCluster, String> {
        let files = self.paths(c.members[rank].iter().copied());
        Ok(FileCluster {
            cluster_id: rank,
            label: dominant_directory(&files),
            size: files.len(),
            files,
        })
    }
}

/// Label-propagation communities over the undirected, weighted file projection (the
/// legacy `compute_clusters` rules), grouped and ranked by size.
struct Communities {
    /// Rank of each file's cluster.
    rank_of: Vec<u32>,
    /// Members per rank, in path order.
    members: Vec<Vec<u32>>,
}

impl Communities {
    /// Adjacency is read from the segment on every pass rather than held: memory stays
    /// one label per file whatever the edge count.
    fn compute(seg: &Segment) -> Result<Communities, String> {
        let n = seg.counts().files;
        let mut community: Vec<u32> = (0..n).collect();
        // (community, weight) of one file's neighbours, reused across files
        let mut near: Vec<(u32, u64)> = Vec::new();
        for _ in 0..20 {
            let mut changed = false;
            for f in 0..n as usize {
                near.clear();
                for dir in [FILE_OUT, FILE_IN] {
                    for e in seg.neighbours::<FileEdge>(dir, f as u32)? {
                        near.push((community[e.file as usize], u64::from(e.weight)));
                    }
                }
                near.sort_unstable();
                // heaviest community; ties go to the smallest id (earliest path)
                if let Some((best, _)) = near
                    .chunk_by(|a, b| a.0 == b.0)
                    .map(|c| (c[0].0, c.iter().map(|(_, w)| w).sum::<u64>()))
                    .max_by(|a, b| a.1.cmp(&b.1).then_with(|| b.0.cmp(&a.0)))
                    && community[f] != best
                {
                    community[f] = best;
                    changed = true;
                }
            }
            if !changed {
                break;
            }
        }
        let mut groups: BTreeMap<u32, Vec<u32>> = BTreeMap::new();
        for (f, c) in community.iter().enumerate() {
            groups.entry(*c).or_default().push(f as u32);
        }
        let mut members: Vec<Vec<u32>> = groups.into_values().collect();
        members.sort_by(|a, b| b.len().cmp(&a.len()).then_with(|| a[0].cmp(&b[0])));
        let mut rank_of = vec![0u32; n as usize];
        for (r, m) in members.iter().enumerate() {
            for f in m {
                rank_of[*f as usize] = r as u32;
            }
        }
        Ok(Communities { rank_of, members })
    }
}

fn now() -> String {
    chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Secs, true)
}

impl QueryGraph for Snapshot {
    fn symbol_count(&self) -> usize {
        self.seg.counts().global_symbols as usize
    }

    fn for_each_symbol(&self, f: &mut dyn FnMut(SymbolRef<'_>)) -> Result<(), String> {
        self.seg.for_each_name(&mut |name, syms| {
            for &s in syms {
                let row = self.seg.symbol(s)?;
                if row.local {
                    continue;
                }
                f(SymbolRef {
                    name,
                    path: self.files.path(row.file),
                    line: Some(row.line as usize),
                    file_inbound: self.files.inbound[row.file as usize] as usize,
                });
            }
            Ok(())
        })
    }

    fn for_each_file(&self, f: &mut dyn FnMut(FileRef<'_>)) -> Result<(), String> {
        for (i, inbound) in self.files.inbound.iter().enumerate() {
            f(FileRef {
                path: self.files.path(i as u32),
                inbound: *inbound as usize,
                symbols: self.files.symbols[i] as usize,
            });
        }
        Ok(())
    }

    fn for_each_edge(&self, f: &mut dyn FnMut(&str, &str)) -> Result<(), String> {
        let seg = &self.seg;
        let Some(structure) = seg.footer.layers.iter().position(|l| l == "structure") else {
            return Ok(());
        };
        let files = seg.counts().files;
        let file_of = |n: u32| -> Result<u32, String> {
            match n.checked_sub(files) {
                Some(s) => Ok(seg.symbol(s)?.file),
                None => Ok(n),
            }
        };
        for n in 0..seg.node_count() {
            let from = file_of(n)?;
            for e in seg.neighbours::<csr::Edge>(csr::OUT, n)? {
                let to = file_of(e.node)?;
                if e.layer as usize == structure && from != to {
                    f(self.files.path(from), self.files.path(to));
                }
            }
        }
        Ok(())
    }

    fn hotspots(&self, limit: usize) -> Result<Vec<Hotspot>, String> {
        let fs = &self.files;
        let mut hot: Vec<u32> = (0..fs.inbound.len() as u32)
            .filter(|f| fs.dependents[*f as usize] > 0)
            .collect();
        // ids are path order, so the id breaks weight ties like the legacy path order
        hot.sort_by(|a, b| {
            fs.inbound[*b as usize]
                .cmp(&fs.inbound[*a as usize])
                .then(a.cmp(b))
        });
        hot.truncate(limit);
        Ok(hot
            .into_iter()
            .map(|f| Hotspot {
                path: fs.path(f).to_string(),
                inbound_weight: fs.inbound[f as usize] as usize,
                dependent_count: fs.dependents[f as usize] as usize,
            })
            .collect())
    }

    fn impact(&self, symbol: &str, max_depth: usize) -> Result<SymbolImpact, String> {
        let defined = self.defining_files(symbol)?;
        let impacted = self.dependents(defined.iter().copied(), max_depth)?;
        Ok(SymbolImpact {
            symbol: symbol.to_string(),
            defined_in: self.paths(defined),
            impacted_count: impacted.len(),
            impacted,
            max_depth,
            generated_at: now(),
            ..Default::default()
        })
    }

    fn file_impact(&self, path: &str, max_depth: usize) -> Result<FileImpact, String> {
        let start = self.seg.file_id(path)?;
        let impacted = self.dependents(start, max_depth)?;
        Ok(FileImpact::new(path, start.is_some(), impacted, max_depth))
    }

    fn trace(&self, from: &str, to: &str) -> Result<SymbolTrace, String> {
        let from_files = self.defining_files(from)?;
        let to_files = self.defining_files(to)?;
        let mut prev: HashMap<u32, u32> = HashMap::new();
        let mut visited: HashSet<u32> = from_files.iter().copied().collect();
        let mut queue: VecDeque<u32> = from_files.iter().copied().collect();
        let mut hit = None;
        while let Some(f) = queue.pop_front() {
            if to_files.contains(&f) {
                hit = Some(f);
                break;
            }
            for n in self.undirected(f)? {
                if visited.insert(n) {
                    prev.insert(n, f);
                    queue.push_back(n);
                }
            }
        }
        let mut ids = Vec::new();
        let mut cur = hit;
        while let Some(c) = cur {
            ids.push(c);
            cur = prev.get(&c).copied();
        }
        ids.reverse();
        let path = self.paths(ids);
        Ok(SymbolTrace {
            from: from.to_string(),
            to: to.to_string(),
            length: path.len().saturating_sub(1),
            found: !path.is_empty(),
            path,
            generated_at: now(),
            ..Default::default()
        })
    }

    fn clusters(&self) -> Result<Vec<FileCluster>, String> {
        let c = self.communities()?;
        (0..c.members.len()).map(|r| self.cluster(c, r)).collect()
    }

    fn cluster_of(&self, path: &str) -> Result<Option<FileCluster>, String> {
        let Some(f) = self.seg.file_id(path)? else {
            return Ok(None);
        };
        let c = self.communities()?;
        self.cluster(c, c.rank_of[f as usize] as usize).map(Some)
    }

    fn indexed_stat(&self, path: &str) -> Option<(u64, i64)> {
        let f = self.seg.file_id(path).ok()??;
        let row = self.seg.file_row(f).ok()?;
        Some((row.size, row.mtime_ns))
    }

    fn with_walk_graph(&self, f: &mut dyn FnMut(&dyn impact::Graph)) {
        f(self);
    }
}

impl Snapshot {
    /// A file's stored test class (`testkind`), from the segment's `FileClass` section.
    fn file_class(&self, file: u32) -> u8 {
        self.files.class.get(file as usize).copied().unwrap_or(0)
    }

    /// The symbols a UID names (`Label:path:Container.name#arity~suffix`).
    fn lookup_uid(&self, uid: &str) -> Result<Vec<u32>, String> {
        let Some((label, rest)) = uid.split_once(':') else {
            return Ok(Vec::new());
        };
        let Some((path, qualified)) = rest.rsplit_once(':') else {
            return Ok(Vec::new());
        };
        let Some(f) = self.seg.file_id(path)? else {
            return Ok(Vec::new());
        };
        let qualified = qualified.split(['#', '~']).next().unwrap_or(qualified);
        let (container, name) = match qualified.rsplit_once('.') {
            Some((c, n)) => (c.rsplit('.').next(), n),
            None => (None, qualified),
        };
        let mut out = Vec::new();
        for s in self.seg.file_symbols(f)? {
            let node = self.seg.symbol_node(s);
            let row = self.seg.symbol(s)?;
            if self.seg.symbol_kind(row.kind) == label
                && self.seg.name(row.name)? == name
                && self.container_is(node, container)?
            {
                out.push(node);
            }
        }
        Ok(out)
    }

    /// Whether `node`'s container (the type declaring it) is named `want` (None: no
    /// container is required).
    fn container_is(&self, node: u32, want: Option<&str>) -> Result<bool, String> {
        let Some(want) = want else { return Ok(true) };
        for e in self.seg.neighbours::<csr::Edge>(csr::IN, node)? {
            let kind = self.seg.edge_kind(e.kind);
            if matches!(kind, "HAS_METHOD" | "HAS_PROPERTY")
                && let Some(s) = e.node.checked_sub(self.seg.counts().files)
                && self.seg.name(self.seg.symbol(s)?.name)? == want
            {
                return Ok(true);
            }
        }
        Ok(false)
    }

    /// Non-local symbols named `name` (and declared in `container`, when given).
    fn lookup_name(&self, name: &str, container: Option<&str>) -> Result<Vec<u32>, String> {
        let Some(n) = self.seg.name_id(name)? else {
            return Ok(Vec::new());
        };
        let mut out = Vec::new();
        for s in self.seg.symbols_named(n)? {
            let node = self.seg.symbol_node(s);
            if !self.seg.symbol(s)?.local && self.container_is(node, container)? {
                out.push(node);
            }
        }
        Ok(out)
    }
}

impl impact::Graph for Snapshot {
    fn file_count(&self) -> u32 {
        self.seg.counts().files
    }

    fn path(&self, file: u32) -> &str {
        self.files.path(file)
    }

    fn file_of(&self, node: u32) -> Result<u32, String> {
        match node.checked_sub(self.seg.counts().files) {
            Some(s) => Ok(self.seg.symbol(s)?.file),
            None => Ok(node),
        }
    }

    fn key(&self, node: u32) -> Result<impact::NodeKey, String> {
        Ok(self.key_and_test(node)?.0)
    }

    /// One symbol-row read answers both: the row carries the symbol's test class.
    fn key_and_test(&self, node: u32) -> Result<(impact::NodeKey, bool), String> {
        let (key, class) = match node.checked_sub(self.seg.counts().files) {
            Some(s) => {
                let row = self.seg.symbol(s)?;
                let key = impact::NodeKey {
                    file: row.file,
                    line: row.line,
                    name: Some(row.name),
                };
                (key, row.test)
            }
            None => {
                let key = impact::NodeKey {
                    file: node,
                    line: 0,
                    name: None,
                };
                (key, self.file_class(node))
            }
        };
        Ok((key, TestClass::from_u8(class).is_test_like()))
    }

    fn symbol(&self, node: u32) -> Result<Option<impact::SymbolFacts>, String> {
        let Some(s) = node.checked_sub(self.seg.counts().files) else {
            return Ok(None);
        };
        let row = self.seg.symbol(s)?;
        Ok(Some(impact::SymbolFacts {
            name: self.seg.name(row.name)?,
            name_id: row.name,
            kind: self.seg.symbol_kind(row.kind).to_string(),
            line: row.line,
        }))
    }

    fn edges(&self, node: u32, dir: impact::Direction) -> Result<Vec<csr::Edge>, String> {
        self.seg.neighbours(dir.adjacency(), node)
    }

    fn labels(&self, e: &csr::Edge) -> impact::Labels<'_> {
        impact::Labels {
            kind: self.seg.edge_kind(e.kind),
            layer: self.seg.layer(e.layer),
            provenance: self.seg.provenance(e.provenance),
            reason: self.seg.reason(e.reason),
            access: self.seg.access(e.access),
        }
    }

    fn resolved(&self, file: u32) -> bool {
        self.files
            .resolved
            .get(file as usize)
            .copied()
            .unwrap_or(false)
    }

    fn is_test_node(&self, node: u32) -> Result<bool, String> {
        let class = match node.checked_sub(self.seg.counts().files) {
            Some(s) => self.seg.symbol(s)?.test,
            None => self.file_class(node),
        };
        Ok(TestClass::from_u8(class).is_test_like())
    }

    /// A UID, a file path, `Container.name`, or a plain name, tried in that order.
    fn lookup(&self, target: &str) -> Result<impact::Lookup, String> {
        let qualified = target
            .rsplit_once('.')
            .filter(|(c, n)| !c.is_empty() && !n.is_empty());
        let tries: [(&'static str, Option<Vec<u32>>); 4] = [
            (
                "uid",
                target
                    .contains(':')
                    .then(|| self.lookup_uid(target))
                    .transpose()?,
            ),
            ("path", self.seg.file_id(target)?.map(|f| vec![f])),
            (
                "qualified",
                qualified
                    .map(|(c, n)| self.lookup_name(n, c.rsplit('.').next()))
                    .transpose()?,
            ),
            ("name", Some(self.lookup_name(target, None)?)),
        ];
        for (matched, found) in tries {
            if let Some(mut nodes) = found.filter(|n| !n.is_empty()) {
                let truncated = nodes.len() > impact::MAX_TARGETS;
                nodes.truncate(impact::MAX_TARGETS);
                return Ok(impact::Lookup {
                    nodes,
                    matched,
                    truncated,
                });
            }
        }
        Ok(impact::Lookup::default())
    }

    fn file_node(&self, path: &str) -> Result<Option<u32>, String> {
        self.seg.file_id(path)
    }

    fn file_symbols(&self, file: u32) -> Result<Vec<u32>, String> {
        let mut out = Vec::new();
        for s in self.seg.file_symbols(file)? {
            if !self.seg.symbol(s)?.local {
                out.push(self.seg.symbol_node(s));
            }
        }
        Ok(out)
    }

    fn drops(
        &self,
        names: &BTreeSet<u32>,
        files: &BTreeSet<u32>,
        dir: impact::Direction,
    ) -> Result<Vec<impact::Boundary>, String> {
        let mut out = Vec::new();
        match dir {
            impact::Direction::Upstream => {
                for &n in names {
                    let name = self.seg.name(n)?;
                    for d in self.seg.name_drops(n)? {
                        out.push(impact::Boundary {
                            cause: self.seg.drop_cause(d.cause).to_string(),
                            name: name.clone(),
                            path: self.files.path(d.at).to_string(),
                            count: u32::from(d.count),
                        });
                    }
                }
            }
            impact::Direction::Downstream => {
                for &f in files {
                    for d in self.seg.file_drops(f)? {
                        out.push(impact::Boundary {
                            cause: self.seg.drop_cause(d.cause).to_string(),
                            name: String::new(),
                            path: self.files.path(f).to_string(),
                            count: u32::from(d.count),
                        });
                    }
                }
            }
        }
        Ok(out)
    }

    fn import_cycles(&self) -> Option<&super::cycles::CycleReport> {
        self.cycles()
            .inspect_err(|e| eprintln!("index: import cycles: {e}"))
            .ok()
    }

    fn python_import_sites(&self, pairs: &[(u32, u32)]) -> Option<Vec<impact::ImportSite>> {
        if pairs.is_empty() {
            return Some(Vec::new());
        }
        // a query-local connection, so the resident text cache keeps only BM25 pages
        self.with_unshared_text(|conn| {
            read_python_import_sites(conn, self.generation, pairs, |f| self.files.path(f))
        })
        .inspect_err(|e| eprintln!("index: import cycle lines: {e}"))
        .ok()
        .flatten()
    }

    fn flow_index(&self) -> Option<Result<&super::flows::FlowIndex, &super::flows::Unavailable>> {
        Some(Snapshot::flow_index(self).inspect_err(|e| {
            if let super::flows::Unavailable::Failed(e) = e {
                eprintln!("index: flows: {e}");
            }
        }))
    }

    /// JS/TS: the rows whose relative target key resolves to `path`; Rust, Python and
    /// Java: the rows naming its module stem, and a Java package directory only through
    /// a wildcard import (`resolve::importers_of` with `ImporterRule::NamedOnly`, the
    /// rule `detect_changes`' `import_use` mirrors; not the update's wider rule); Go: the
    /// rows importing its directory's package. Other languages have no module-path rule.
    fn importers_of_path(&self, path: &str) -> Result<Option<Vec<String>>, String> {
        use super::lang::Lang;
        let Some(lang) = Lang::for_path(path) else {
            return Ok(None);
        };
        let dir = path.rsplit_once('/').map_or("", |(d, _)| d);
        if lang == Lang::Go && dir.is_empty() {
            return Ok(None); // the module root's package: its import path is not the path
        }
        if !(lang.is_js_family()
            || matches!(lang, Lang::Rust | Lang::Python | Lang::Java | Lang::Go))
        {
            return Ok(None);
        }
        self.with_text(|conn| {
            let mut ids: BTreeSet<i64> = BTreeSet::new();
            if lang.is_js_family() {
                let mut st = conn
                    .prepare_cached("SELECT DISTINCT file_id FROM imports WHERE target_key = ?1")?;
                for key in super::writer::keys_resolving_to(path) {
                    for id in st.query_map([&key], |r| r.get::<_, i64>(0))? {
                        ids.insert(id?);
                    }
                }
            } else if lang == Lang::Go {
                // the import path is the directory or ends in `/` and the directory, compared
                // exactly (LIKE would fold case and read `_` and `%` as wildcards)
                let mut st = conn.prepare_cached(
                    "SELECT DISTINCT i.file_id FROM imports i JOIN files f ON f.id = i.file_id
                     WHERE f.lang = 'go' AND (i.module = ?1
                       OR (length(i.module) > length(?1)
                           AND substr(i.module, -length(?1) - 1) = '/' || ?1))",
                )?;
                for id in st.query_map([dir], |r| r.get::<_, i64>(0))? {
                    ids.insert(id?);
                }
            } else {
                // name-only, as `import_use` reads the imports: the update's leading-segment
                // and Java package rules would count importers of a sibling module
                ids = super::resolve::importers_of(
                    conn,
                    path,
                    super::resolve::ImporterRule::NamedOnly,
                )?;
            }
            let mut name = conn.prepare_cached("SELECT path FROM files WHERE id = ?1")?;
            let mut paths = Vec::new();
            for id in ids {
                let p: String = name.query_row([id], |r| r.get(0))?;
                if p != path {
                    paths.push(p);
                }
            }
            paths.sort();
            Ok(Some(paths))
        })
    }

    fn visit_unresolved_imports(
        &self,
        visit: &mut dyn FnMut(&str, &super::facts::ImportFact),
    ) -> Result<bool, String> {
        use super::lang::Lang;
        self.with_text(|conn| {
            // a relative specifier has a target key; the rest name no file
            let mut st = conn.prepare_cached(
                "SELECT f.path, i.line, i.kind, i.module, i.name, i.alias
                 FROM imports i JOIN files f ON f.id = i.file_id
                 WHERE i.target_key IS NULL",
            )?;
            let mut rows = st.query([])?;
            while let Some(r) = rows.next()? {
                let path: String = r.get(0)?;
                if !Lang::for_path(&path).is_some_and(Lang::is_js_family) {
                    continue;
                }
                let imp = super::facts::ImportFact {
                    line: r.get(1)?,
                    kind: r.get(2)?,
                    module: r.get(3)?,
                    name: r.get(4)?,
                    alias: r.get(5)?,
                };
                visit(&path, &imp);
            }
            Ok(true)
        })
    }

    fn visit_name_refs(
        &self,
        name: &str,
        limit: usize,
        visit: &mut dyn FnMut(impact::NameRef<'_>),
    ) -> Result<Option<bool>, String> {
        let kinds: Vec<String> = super::occurrences::USE_KINDS
            .iter()
            .map(u8::to_string)
            .collect();
        // one indexed read (refs_name), bounded; the drop causes by the resolve_drops
        // primary key of the reference's file and name
        let sql = format!(
            "SELECT f.path, r.line, s.qualified_name, s.kind,
                    (SELECT group_concat(cause, ',') FROM
                       (SELECT d.cause FROM resolve_drops d
                        WHERE d.file_id = r.file_id AND d.name_id = r.name_id ORDER BY d.cause))
             FROM names n JOIN refs r ON r.name_id = n.id JOIN files f ON f.id = r.file_id
             LEFT JOIN symbols s ON s.id = r.symbol_id
             WHERE n.name = ?1 AND r.kind IN ({})
             ORDER BY f.path, r.line, r.col, r.start_byte LIMIT {}",
            kinds.join(","),
            limit.saturating_add(1)
        );
        self.with_text(|conn| {
            let mut st = conn.prepare_cached(&sql)?;
            let mut rows = st.query([name])?;
            let mut seen = 0usize;
            while let Some(r) = rows.next()? {
                if seen == limit {
                    return Ok(Some(true));
                }
                seen += 1;
                let path: String = r.get(0)?;
                let qualified: Option<String> = r.get(2)?;
                let kind: Option<String> = r.get(3)?;
                let cause: Option<String> = r.get(4)?;
                visit(impact::NameRef {
                    path: &path,
                    line: r.get(1)?,
                    caller: qualified
                        .as_deref()
                        .map(|q| (q, kind.as_deref().unwrap_or_default())),
                    drop_cause: cause.as_deref().filter(|c| !c.is_empty()),
                });
            }
            Ok(Some(false))
        })
    }
}

/// The index's coverage in the shape search has always reported, plus the envelope.
fn legacy_coverage(m: &StoreMeta, symbols: usize) -> IndexCoverage {
    let c = m.coverage.clone().unwrap_or_default();
    let symbols_truncated = c.loss_counts.get("symbols_truncated").copied().unwrap_or(0);
    let truncated = !c.envelope.exceeded.is_empty() || symbols_truncated > 0;
    let degraded: Vec<String> = c
        .loss_counts
        .iter()
        .map(|(r, n)| format!("{r}={n}"))
        .collect();
    IndexCoverage {
        repo_mode: m.repo_mode.clone(),
        eligible_files: c.eligible_files,
        indexed_files: c.indexed_files,
        truncated,
        max_files: c.envelope.max_files,
        degraded_reason: (!degraded.is_empty())
            .then(|| format!("coverage losses: {}", degraded.join(", "))),
        selected_files: c
            .eligible_files
            .saturating_sub(c.loss_counts.get("envelope_files").copied().unwrap_or(0)),
        complete: c.complete,
        worktree_deleted_files: c.worktree_deleted_files,
        symbols_truncated_files: symbols_truncated,
        losses: c
            .losses
            .iter()
            .map(|l| CoverageLoss {
                path: l.path.clone(),
                reason: l.reason.clone(),
                detail: String::new(),
                content_indexed: l.content_indexed,
            })
            .collect(),
        loss_counts: c.loss_counts.clone(),
        losses_truncated: c.losses_truncated,
        extraction: c.extraction.clone(),
        // per-language support (WS-16): the index's own counts, where `failed` is a
        // parse with errors, `bound_exceeded` a lexical fallback past the parse bounds,
        // and `segmented_parse` / `partial_lexical` a file parsed in windows (G-SEGPARSE)
        languages: c.language_support.clone(),
        work: IndexWork {
            graph_cache: "hit".into(),
            graph_cache_detail: format!("code index generation {}", m.generation),
            lock: "not_used".into(),
            symbols_indexed: symbols,
            coverage_losses: c.loss_counts.values().sum(),
            ..Default::default()
        },
        envelope: Some(c.envelope),
        ..Default::default()
    }
}

/// A snapshot opened for one read, with the store meta and the commit relation it is
/// judged against.
pub struct Opened {
    pub snapshot: Arc<Snapshot>,
    pub meta: Arc<StoreMeta>,
    pub relation: Relation,
    /// `resident_index` or `index`.
    pub source: &'static str,
}

impl Opened {
    /// The snapshot's coverage with the identity the store was last brought to. The
    /// read itself parses nothing: index work happens in the index worker, and the
    /// orchestrator reports the refresh it ran for the call. `stable` holds when `HEAD`
    /// is still the indexed commit; working-tree edits since the generation are listed
    /// per result path by the freshness envelope.
    pub fn coverage(&self) -> IndexCoverage {
        let mut c = self.snapshot.coverage.clone();
        c.source_identity = SourceIdentitySummary {
            key: self.meta.identity_key.clone(),
            head: self.meta.last_commit.clone(),
            parser_version: self.meta.analyzer_version.clone(),
            identity_complete: !self.meta.identity_key.is_empty()
                && self.meta.identity_limitations == Some(0),
            stable: self.relation.status == envelope::Status::Current,
            limitations: self.meta.identity_limitations.unwrap_or(0),
        };
        c
    }

    /// The freshness envelope for a result touching `paths`.
    pub fn freshness<'a>(&self, paths: impl IntoIterator<Item = &'a str>) -> Freshness {
        let s = &self.snapshot;
        let mut f = Freshness::from_relation(
            self.source,
            &s.root,
            &self.relation,
            s.index_version.clone(),
            Some(s.generation),
        );
        f.refresh = self.meta.last_run.clone();
        f.check_paths(&s.root, paths, |p| s.indexed_stat(p));
        f
    }
}

/// Whether `root` has an index store a read would open, without loading it.
pub fn exists(root: &Path) -> bool {
    fs::canonicalize(root)
        .ok()
        .and_then(|r| locate(&r))
        .is_some()
}

/// The index snapshot for `root`: resident inside `serve`, opened for this call
/// otherwise. None when the root has no usable index (the caller falls back).
pub fn open(root: &Path) -> Option<Opened> {
    let root = fs::canonicalize(root).ok()?;
    match RESIDENT.get() {
        Some(r) => r.open(&root),
        None => {
            let loc = locate(&root)?;
            open_at(&root, &loc.db, GraphStorage::from_env())
                .inspect_err(|e| eprintln!("index: {}: {e}", root.display()))
                .ok()
        }
    }
}

/// Open the store at `db` (the index of `root`) for one read. Refuses a directory a
/// reader must not trust, so a store another local user could have replaced is never
/// opened on the read path either (WS-FIX-11).
pub fn open_at(root: &Path, db: &Path, storage: GraphStorage) -> Result<Opened, String> {
    if let Some(dir) = db.parent() {
        super::check_index_dir(dir, operator_named(root))?;
    }
    let loc = Location {
        db: db.to_path_buf(),
    };
    let (snap, meta) = Snapshot::load(root, &loc, storage)?;
    Ok(Opened {
        relation: envelope::relate(root, &meta.last_commit),
        snapshot: Arc::new(snap),
        meta,
        source: "index",
    })
}

/// Whether the index directory for `root` is one the operator named. A caller that
/// already holds an explicit store path still needs the operator's own answer, because
/// the refusal applies to a directory the operator chose, whatever opened it.
fn operator_named(root: &Path) -> bool {
    IndexConfig::load(root)
        .map(|c| c.index_dir.is_some())
        .unwrap_or(false)
}

// ---------------------------------------------------------------------------
// Resident snapshots
// ---------------------------------------------------------------------------

struct Entry {
    loc: Location,
    stamp: Stamp,
    snapshot: Arc<Snapshot>,
    meta: Arc<StoreMeta>,
    relation: Relation,
}

struct Slot {
    root: PathBuf,
    trust: String,
    state: Mutex<Option<Entry>>,
}

/// Index snapshots kept by `serve`, one per repository root and trust scope,
/// least-recently-used first out past `max_roots`.
pub struct Snapshots {
    max_roots: usize,
    storage: GraphStorage,
    slots: Mutex<Vec<Arc<Slot>>>,
    loads: AtomicU64,
    swaps: AtomicU64,
    hits: AtomicU64,
}

fn lock<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(|e| e.into_inner())
}

impl Snapshots {
    pub fn new(max_roots: usize, storage: GraphStorage) -> Self {
        Snapshots {
            max_roots,
            storage,
            slots: Mutex::new(Vec::new()),
            loads: AtomicU64::new(0),
            swaps: AtomicU64::new(0),
            hits: AtomicU64::new(0),
        }
    }

    fn slot(&self, root: &Path) -> Arc<Slot> {
        let trust = crate::indexcache::trust_scope();
        let mut slots = lock(&self.slots);
        let slot = match slots
            .iter()
            .position(|s| s.root == root && s.trust == trust)
        {
            Some(i) => slots.remove(i),
            None => Arc::new(Slot {
                root: root.to_path_buf(),
                trust,
                state: Mutex::new(None),
            }),
        };
        slots.push(slot.clone());
        let excess = slots.len().saturating_sub(self.max_roots.max(1));
        slots.drain(..excess);
        slot
    }

    /// The snapshot for the canonical `root`, reloaded when its store changed. When the
    /// store changed but its new state cannot be read yet, the previous snapshot keeps
    /// answering and the next read looks again.
    pub fn open(&self, root: &Path) -> Option<Opened> {
        let slot = self.slot(root);
        let mut state = lock(&slot.state);
        let now_stamp = state.as_ref().and_then(|e| stamp(&e.loc.db));
        if let Some(e) = state.as_mut()
            && Some(e.stamp) == now_stamp
        {
            // The same rule the reload below applies, needed here because this arm
            // returns before reaching it: a cached snapshot outlives a directory the
            // operator has since widened (WS-FIX-11).
            if let Some(dir) = e.loc.db.parent()
                && let Err(why) = super::check_index_dir(dir, operator_named(root))
            {
                record_refusal(root, &why);
                *state = None;
                return None;
            }
            if !e.relation.fresh(root) {
                e.relation = envelope::relate(root, &e.relation.indexed_commit);
            }
            self.hits.fetch_add(1, Ordering::Relaxed);
            return Some(e.opened());
        }
        // the store changed, or is new to this process: reread it
        let loc = match (state.as_ref(), now_stamp) {
            (Some(e), Some(_)) => e.loc.clone(),
            _ => match locate(root) {
                Some(l) => l,
                None => {
                    *state = None;
                    return None;
                }
            },
        };
        // A cached snapshot is served only while its directory is still one a reader may
        // trust. The store's own stamp does not notice a directory that was widened
        // after the snapshot was loaded, and a read-only connection creates the WAL on
        // its first use, so the stamp is not even stable between two reads of an
        // unchanged store. The check therefore runs on the way into the reload too, not
        // only on a cache hit (WS-FIX-11).
        if let Some(dir) = loc.db.parent()
            && let Err(why) = super::check_index_dir(dir, operator_named(root))
        {
            record_refusal(root, &why);
            *state = None;
            return None;
        }
        let Some(st) = stamp(&loc.db) else {
            *state = None;
            return None;
        };
        let (snapshot, meta) = match (state.as_ref(), read_meta_at(&loc.db)) {
            // same segment (a no-op update rewrote meta): keep the snapshot
            (Some(p), Some(mut m)) if m.graph_segment == p.meta.graph_segment => {
                m.coverage = None;
                (p.snapshot.clone(), Arc::new(m))
            }
            _ => match self.load(root, &loc) {
                Some(loaded) => loaded,
                None => return state.as_ref().map(Entry::opened),
            },
        };
        let prev = state.take();
        if prev
            .as_ref()
            .is_some_and(|p| p.snapshot.generation != snapshot.generation)
        {
            self.swaps.fetch_add(1, Ordering::Relaxed);
        }
        let relation = match prev {
            Some(p) if p.relation.indexed_commit == meta.last_commit && p.relation.fresh(root) => {
                p.relation
            }
            _ => envelope::relate(root, &meta.last_commit),
        };
        let e = Entry {
            loc,
            stamp: st,
            snapshot,
            meta,
            relation,
        };
        let opened = e.opened();
        *state = Some(e);
        Some(opened)
    }

    /// Reload `root`'s snapshot when one is resident, so the next read finds the new
    /// generation loaded (the watcher calls this after its refresh). A root with no
    /// resident snapshot is left alone: loading it could evict another root's.
    pub fn reload_if_resident(&self, root: &Path) {
        let trust = crate::indexcache::trust_scope();
        // the slot list is released before the slot's state is locked: a load in
        // progress holds the state, and other roots' reads must not wait for it
        let slot = lock(&self.slots)
            .iter()
            .find(|s| s.root == root && s.trust == trust)
            .cloned();
        if slot.is_some_and(|s| lock(&s.state).is_some()) {
            self.open(root);
        }
    }

    fn load(&self, root: &Path, loc: &Location) -> Option<(Arc<Snapshot>, Arc<StoreMeta>)> {
        self.loads.fetch_add(1, Ordering::Relaxed);
        Snapshot::load(root, loc, self.storage)
            .inspect_err(|e| eprintln!("index: {}: {e}", root.display()))
            .ok()
            .map(|(s, m)| (Arc::new(s), m))
    }

    /// Drop every snapshot; returns how many roots were resident.
    pub fn clear(&self) -> usize {
        let mut slots = lock(&self.slots);
        let n = slots.len();
        slots.clear();
        n
    }

    pub fn is_empty(&self) -> bool {
        lock(&self.slots).is_empty()
    }

    pub fn stats(&self) -> Value {
        let slots = lock(&self.slots).clone();
        let resident: Vec<Value> = slots
            .iter()
            .filter_map(|s| {
                let st = lock(&s.state);
                st.as_ref().map(|e| {
                    json!({
                        "generation": e.snapshot.generation,
                        "storage": format!("{:?}", e.snapshot.seg.storage).to_lowercase(),
                        "segment_heap_bytes": e.snapshot.seg.resident_bytes(),
                        "counts": e.snapshot.seg.counts(),
                    })
                })
            })
            .collect();
        json!({
            "resident": resident,
            "max_roots": self.max_roots,
            "loads": self.loads.load(Ordering::Relaxed),
            "swaps": self.swaps.load(Ordering::Relaxed),
            "hits": self.hits.load(Ordering::Relaxed),
            "block_cache": csr::block_cache().stats(),
        })
    }
}

fn read_meta_at(db: &Path) -> Option<StoreMeta> {
    read_meta(&open_store(db).ok()?).ok()
}

impl Entry {
    fn opened(&self) -> Opened {
        Opened {
            snapshot: self.snapshot.clone(),
            meta: self.meta.clone(),
            relation: self.relation.clone(),
            source: "resident_index",
        }
    }
}

static RESIDENT: OnceLock<Snapshots> = OnceLock::new();

/// Keep index snapshots resident in this process (`serve` only).
pub fn enable_resident(max_roots: usize) -> &'static Snapshots {
    RESIDENT.get_or_init(|| Snapshots::new(max_roots, GraphStorage::from_env()))
}

pub fn resident() -> Option<&'static Snapshots> {
    RESIDENT.get()
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A committed Go repository with two flows through `Shared`, indexed.
    fn flows_repo() -> (tempfile::TempDir, PathBuf) {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path();
        fs::write(root.join("go.mod"), "module example\n\ngo 1.21\n").unwrap();
        fs::create_dir(root.join("pkg")).unwrap();
        fs::write(
            root.join("pkg/flows.go"),
            "package pkg\n\nfunc EntryA() { StepA1() }\nfunc StepA1() { StepA2() }\n\
             func StepA2() { Shared() }\nfunc EntryB() { StepB1() }\nfunc StepB1() { StepB2() }\n\
             func StepB2() { Shared() }\nfunc Shared() {}\n",
        )
        .unwrap();
        for args in [
            &["init", "-q"][..],
            &["config", "user.email", "t@t"],
            &["config", "user.name", "t"],
            &["add", "-A"],
            &["commit", "-qm", "c"],
        ] {
            let ok = std::process::Command::new("git")
                .arg("-C")
                .arg(root)
                .args(args)
                .status()
                .unwrap()
                .success();
            assert!(ok, "git {args:?}");
        }
        let cfg = IndexConfig::default();
        super::super::build(root, &cfg).unwrap();
        let db = super::super::stats(root, &cfg, false).unwrap()["index_path"]
            .as_str()
            .unwrap()
            .into();
        (dir, db)
    }

    /// C-FLOWS: no query builds the flow index. Before `index flow-index` has stored it a
    /// call answers pending, which is not cached, so the first call after the build reads
    /// the stored index; a stored index is read once and kept for the generation.
    #[test]
    fn flows_are_pending_until_stored_and_then_read_once() {
        let (dir, db) = flows_repo();
        let snapshot = open_at(dir.path(), &db, GraphStorage::from_env())
            .unwrap()
            .snapshot;
        let err = snapshot.flow_index().unwrap_err();
        assert_eq!(*err, super::super::flows::Unavailable::Pending);
        assert_eq!(err.cause(), "flows_unavailable:pending");
        let stored = super::super::flow_index(
            dir.path(),
            &IndexConfig::default(),
            super::super::flows::BuildBudget::DEFAULT,
        )
        .unwrap();
        assert_eq!(stored["outcome"], "built", "{stored}");
        assert_eq!(stored["reused"], false, "{stored}");
        assert_eq!(stored["segment"], snapshot.segment_name(), "{stored}");
        let index = snapshot
            .flow_index()
            .expect("the next call reads it: pending was not cached");
        assert_eq!(index.headers().len(), 2);
        // read once: the stored file going away does not take the kept index with it
        let path = super::super::flows::stored_path(db.parent().unwrap(), snapshot.segment_name());
        fs::remove_file(&path).unwrap();
        let again: *const super::super::flows::FlowIndex = snapshot.flow_index().unwrap();
        assert!(std::ptr::eq(index, again));
    }

    /// C-FLOWS: the flows path retains no communities on the snapshot. The build's
    /// community layer (the symbol areas) is computed inside the build and freed with it,
    /// in the one-shot `index flow-index` process the supervisor runs, and the snapshot
    /// keeps only the stored headers and membership. Neither the build, nor reading the
    /// stored index, nor an upstream impact that lists flows fills the file-level
    /// `clusters` cache: only `clusters` and `cluster_of` answers do, as before.
    #[test]
    fn the_flows_path_retains_no_clusters_on_the_snapshot() {
        let (dir, db) = flows_repo();
        let snapshot = open_at(dir.path(), &db, GraphStorage::from_env())
            .unwrap()
            .snapshot;
        let built = super::super::flows::FlowIndex::build(
            &snapshot,
            super::super::flows::BuildBudget::DEFAULT,
        )
        .unwrap();
        assert_eq!(built.headers().len(), 2);
        assert!(snapshot.clusters.get().is_none(), "the build kept clusters");
        let stored = super::super::flow_index(
            dir.path(),
            &IndexConfig::default(),
            super::super::flows::BuildBudget::DEFAULT,
        )
        .unwrap();
        assert_eq!(stored["outcome"], "built", "{stored}");
        let out = impact::run(&*snapshot, &impact::Query::new("Shared"), &BTreeMap::new()).unwrap();
        assert_eq!(
            out.affected_flows_total,
            Some(2),
            "the impact read the flows"
        );
        assert!(
            snapshot.clusters.get().is_none(),
            "reading the flows kept clusters on the snapshot"
        );
        // the cache is still the clusters answers' own
        assert!(!snapshot.clusters().unwrap().is_empty());
        assert!(snapshot.clusters.get().is_some());
    }

    #[test]
    fn refusal_recorded_for_a_root_is_taken_through_its_symlink() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().join("root");
        let alias = dir.path().join("alias");
        fs::create_dir(&root).unwrap();
        std::os::unix::fs::symlink(&root, &alias).unwrap();

        record_refusal(&root, "index was refused");
        assert_eq!(
            take_last_refusal(&alias).as_deref(),
            Some("index was refused")
        );
    }

    // Coverage comes from meta JSON with defaulted fields, so its counts need not agree:
    // more envelope losses than eligible files must not underflow.
    #[test]
    fn legacy_coverage_survives_inconsistent_counts() {
        let mut c = meta::Coverage {
            eligible_files: 3,
            ..Default::default()
        };
        c.loss_counts.insert("envelope_files".into(), 7);
        let m = StoreMeta {
            coverage: Some(c),
            ..Default::default()
        };
        assert_eq!(legacy_coverage(&m, 0).selected_files, 0);
    }

    // Search, explain and impact answered from the index report the index's
    // per-language support counts (WS-16, PAR-SYM-05), as the legacy graph does.
    #[test]
    fn index_coverage_carries_per_language_support() {
        use crate::index::lang::{LanguageCoverage, Support};
        let mut python = LanguageCoverage::default();
        python.add(Support::Supported);
        python.add(Support::Failed);
        python.add(Support::BoundExceeded);
        python.add(Support::SegmentedParse);
        python.add(Support::SegmentedParse);
        python.add(Support::PartialLexical);
        // the six keys are always serialized (G-SEGPARSE): the shape clients read
        assert_eq!(
            serde_json::to_value(&python).unwrap(),
            serde_json::json!({
                "supported": 1, "unsupported": 0, "failed": 1,
                "bound_exceeded": 1, "segmented_parse": 2, "partial_lexical": 1
            })
        );
        // a stored row without the new keys reads them as 0
        let old: LanguageCoverage =
            serde_json::from_str(r#"{"supported":2,"unsupported":1,"failed":3}"#).unwrap();
        assert_eq!(
            (old.failed, old.bound_exceeded, old.segmented_parse),
            (3, 0, 0)
        );
        let mut c = meta::Coverage::default();
        c.language_support.insert("python".into(), python.clone());
        let m = StoreMeta {
            coverage: Some(c),
            ..Default::default()
        };
        let cov = legacy_coverage(&m, 0);
        assert_eq!(cov.languages.get("python"), Some(&python));
        let summary = crate::symbolgraph::CoverageSummary::from(&cov);
        assert_eq!(summary.languages.get("python"), Some(&python));
    }

    #[test]
    fn deferred_transaction_pins_flags_across_an_in_place_update() {
        use crate::index::{self, config::IndexConfig};
        use std::path::Path;
        use std::process::Command;

        fn git(root: &Path, args: &[&str]) {
            let output = Command::new("git")
                .arg("-C")
                .arg(root)
                .args(args)
                .env("GIT_CONFIG_NOSYSTEM", "1")
                .env("GIT_CONFIG_GLOBAL", "/dev/null")
                .output()
                .unwrap();
            assert!(
                output.status.success(),
                "git {args:?}: {}",
                String::from_utf8_lossy(&output.stderr)
            );
        }

        let root = tempfile::tempdir().unwrap();
        fs::write(root.path().join("go.mod"), "module example\n\ngo 1.21\n").unwrap();
        fs::create_dir_all(root.path().join("pkg")).unwrap();
        fs::write(
            root.path().join("pkg/main.go"),
            "package pkg\n\nfunc Run() { Leaf() }\nfunc Leaf() {}\n",
        )
        .unwrap();
        for i in 0..60 {
            fs::write(
                root.path().join(format!("pkg/extra{i:02}.go")),
                format!("package pkg\n"),
            )
            .unwrap();
        }
        git(root.path(), &["init", "-q"]);
        git(root.path(), &["config", "user.email", "t@t"]);
        git(root.path(), &["config", "user.name", "t"]);
        git(root.path(), &["add", "-A"]);
        git(root.path(), &["commit", "-qm", "fixture"]);
        index::build(root.path(), &IndexConfig::default()).unwrap();

        let opened = open(root.path()).unwrap();
        let snapshot = &opened.snapshot;
        let current = Connection::open(&snapshot.db).unwrap();
        let run_index: usize = current
            .query_row(
                "SELECT COUNT(*) FROM symbols s WHERE s.id < (SELECT s2.id FROM symbols s2 JOIN names n2 ON n2.id = s2.name_id WHERE n2.name = 'Run')",
                [],
                |row| row.get(0),
            )
            .unwrap();
        let initial_run_flag: i64 = current
            .query_row(
                "SELECT s.exported FROM symbols s JOIN names n ON n.id = s.name_id WHERE n.name = 'Run'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(initial_run_flag, 1, "fixture starts with Run exported");
        let flags = snapshot
            .with_text(|conn| {
                read_exported_flags(
                    conn,
                    snapshot.generation,
                    snapshot.seg.counts().symbols as usize,
                    || {
                        fs::write(
                            root.path().join("pkg/main.go"),
                            "package pkg\n\nfunc Run() { Leaf(); _ = 1 }\nfunc Leaf() {}\n",
                        )
                        .unwrap();
                        let report = index::update(root.path(), &IndexConfig::default(), None).unwrap();
                        assert_eq!(report.mode, "incremental", "fixture uses the in-place writer: {report:?}");
                        let writer = Connection::open(&snapshot.db).unwrap();
                        writer.execute_batch(
                            "UPDATE symbols SET exported = 0 WHERE name_id = (SELECT id FROM names WHERE name = 'Run');\n\
                             UPDATE meta SET value = CAST(value AS INTEGER) + 1 WHERE key = 'generation';",
                        ).unwrap();
                    },
                )
            })
            .unwrap()
            .unwrap();

        assert_eq!(flags.len(), snapshot.seg.counts().symbols as usize);
        let run_flag: i64 = current
            .query_row(
                "SELECT s.exported FROM symbols s JOIN names n ON n.id = s.name_id WHERE n.name = 'Run'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(
            flags.get(run_index),
            Some(&true),
            "pinned flags preserve Run's exported status: index={run_index}, flags={flags:?}, current={run_flag}"
        );
        assert_eq!(run_flag, 0, "writer committed the flipped status");
    }
}
