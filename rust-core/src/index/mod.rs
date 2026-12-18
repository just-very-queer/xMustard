//! Per-workspace code index store (PAR-STORE-03) and its transient worker
//! (`xmustard-core index build|update|stats|path-status|impact`, PAR-RT-02).
//!
//! One SQLite file, `<git-dir>/xmustard-cache/index-v3/<scope>/index.db`, holds files,
//! symbols with nested qualified names and stable UIDs, references (never from comments
//! or string literals), imports, function-aligned chunks with contentless FTS5 postings,
//! lexical file edges, resolved Go and TS/JS symbol edges with their drop counters (see
//! `resolve`), the content-addressed per-file fact cache and meta.
//!
//! The worker takes the index lock, then scans and streams one file at a time on one
//! thread: read, parse, extract, drop the tree, write the rows in batched transactions.
//! A full build writes a fresh file, fsyncs it and swaps it in; an incremental update
//! rewrites only changed files in place under the `incremental_in_progress` dirty flag
//! and re-resolves edges only for changed files and the dependents of changed exports:
//! files naming an added, removed or changed declaration, importers of changed
//! re-exports, and files whose edges pointed at a symbol that is gone (PAR-FRESH-04).
//! Symbol edges into a rewritten file are carried over by UID. A leftover dirty flag, a
//! schema, analyzer or configuration change, a corrupt store, or a write set above 50%
//! of the files and at least 50 files forces a full rebuild.
//!
//! The declared scale envelope (PAR-RT-09) bounds files, bytes and symbols; beyond it
//! the index is partial and says so in `coverage`, never by growing the worker. Which
//! files and symbols are kept is a pure function of the tree in path order (see
//! `scan` for files and bytes, `plan_symbol_budget` for symbols), so an index past the
//! envelope still exits early when nothing changed and updates the rest incrementally.
//!
//! Readers: the full build renames a new file over `index.db` (after removing the old
//! WAL and SHM by name). A reader that keeps a connection open across a rebuild keeps
//! reading the old, unlinked file; long-lived readers must reopen when `meta`
//! `generation` changes, and must never write. Every writer holds the index lock.
//!
//! The query side (WS-14) reads the graph segment (`csr`), which every build and update
//! writes for its generation before the generation becomes visible (meta
//! `graph_segment` names it); `reader` holds segments as snapshots and `envelope`
//! reports their freshness.
//!
//! Inside `serve`, `watch` keeps registered roots under a native watcher and feeds
//! `refresh_queue`, whose debounced batches the orchestrator turns into `index update
//! --paths ...` runs (WS-15, PAR-FRESH-03).

pub mod areas;
pub mod changeset;
pub mod chunks;
pub mod config;
pub mod context;
pub mod csr;
pub mod cycles;
pub mod deadguard;
pub mod detect_changes;
pub mod docs;
pub mod edges;
pub mod editloc;
pub mod envelope;
pub mod extract;
pub mod facts;
pub mod flows;
pub mod fts;
pub mod ignore;
pub mod impact;
pub mod impact_weights;
pub mod lang;
pub mod lexical;
pub mod meta;
pub mod metrics;
pub mod namepath;
pub mod names;
pub mod occurrences;
pub mod overview;
pub mod paths_scope;
pub mod plan;
pub mod reader;
pub mod refresh_queue;
pub mod rerank;
pub mod resolve;
pub mod retained;
pub mod revision;
pub mod scan;
pub mod schema;
pub mod scip;
pub mod status;
pub mod testkind;
pub mod trace;
pub mod uid;
pub mod watch;
pub mod writer;

use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::fs;
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant, SystemTime};

use rusqlite::{Connection, OpenFlags, OptionalExtension, params};
use serde::Serialize;
use sha2::{Digest, Sha256};

use config::{ContentRetention, IndexConfig};
use facts::{FileFacts, file_flag};
use paths_scope::{Listing, ListingReason};
use resolve::ts_config::{self, TsModules};
use scan::{Candidate, Layout, Scan};
use writer::{FileRecord, Writer};

pub const INDEX_DIR_NAME: &str = "index-v3";
pub const DB_FILE: &str = "index.db";
/// Files per write transaction.
const BATCH_FILES: usize = 256;
/// Escalation gate: an update whose write set exceeds half of the files and has at
/// least this many files becomes a full rebuild.
pub const ESCALATE_MIN_FILES: usize = 50;
/// Unreferenced fact-cache entries kept at least (superseded versions, for reverts and
/// branch switches).
const FACT_CACHE_KEEP_MIN: i64 = 256;
/// Prefix of stored stat keys taken inside the racy window (see `stat_key_for`).
const RACY_PREFIX: &str = "racy:";
/// The loss status of a readable file the byte budget left out.
const ENVELOPE_BYTES: &str = "envelope_bytes";
/// Prefix of store errors that mean the file is damaged (a full rebuild replaces it).
const CORRUPT_ERROR: &str = "index store corrupt";

/// Analyzer identity: extraction rules and grammar versions. A change forces a full
/// rebuild and invalidates the fact cache.
pub fn analyzer_version() -> String {
    format!(
        "xm-analyzer-2;{};resolver-{}",
        extract::grammar_versions(),
        resolve::RESOLVER_REVISION
    )
}

#[derive(Debug, Clone, Serialize, Default)]
pub struct Counters {
    /// Eligible files considered by this run.
    pub files_scanned: usize,
    /// Files skipped because their content key matched the stored one.
    pub unchanged: usize,
    /// Files parsed and extracted this run.
    pub reparsed: usize,
    /// Files whose facts came from the content-addressed cache (no parse).
    pub reused_from_cache: usize,
    /// Files whose rows were (re)written.
    pub written: usize,
    pub deleted: usize,
    /// Unchanged files rewritten because the symbol-budget boundary moved over them.
    pub rebudgeted: usize,
    /// Files whose outgoing edges were recomputed.
    pub reresolved: usize,
    /// The update's write set crossed the escalation gate and ran as a full rebuild.
    pub escalated: bool,
    /// The update read the TS/JS module configs again (G-TSMOD): it listed the tree,
    /// or its batch named a config file (a usual config name, or an `extends` target
    /// the last run followed).
    pub module_configs_reread: bool,
    pub bytes_read: u64,
    pub edges_written: usize,
    /// Scope resolver totals: symbol edges by tier and drops by cause.
    pub resolve: resolve::counters::ResolveCounters,
    /// The docs lane's files (WS-18).
    pub docs: docs::DocCounters,
}

#[derive(Debug, Clone, Serialize, Default)]
pub struct Timing {
    pub elapsed_ms: u64,
    pub scan_ms: u64,
    pub edges_ms: u64,
    /// Writing the graph segment the resident service reads (WS-14).
    pub segment_ms: u64,
}

#[derive(Debug, Clone, Serialize)]
pub struct IndexReport {
    /// `build` | `update`
    pub command: String,
    /// `full` | `incremental` | `noop`
    pub mode: String,
    /// Why this mode ran: `requested`, `no_index`, `schema_changed`, `analyzer_changed`,
    /// `retention_changed`, `config_changed`, `dirty_flag`, `escalated`,
    /// `manifests_changed`, `unreadable_index`, `corrupt_index`, `changes` or
    /// `unchanged`.
    pub reason: String,
    pub root: String,
    pub index_path: String,
    pub repo_mode: String,
    pub last_commit: String,
    pub schema_version: u32,
    pub schema_fingerprint: String,
    pub analyzer_version: String,
    pub content_retention: String,
    pub counters: Counters,
    pub coverage: meta::Coverage,
    /// Whether the run listed the tree or decided a batch from its paths, and why
    /// (WS-RT6).
    pub listing: Listing,
    /// Wall-clock timings; the only nondeterministic fields of the report.
    pub timing: Timing,
}

/// Per-user cache directory for indexes of non-Git directories: `$XDG_CACHE_HOME`,
/// `~/Library/Caches` (macOS) or `~/.cache`; never the shared temp directory unless no
/// home is known, and then a per-user subdirectory of it.
fn user_cache_dir() -> PathBuf {
    let env = |k: &str| {
        std::env::var_os(k)
            .map(PathBuf::from)
            .filter(|p| p.is_absolute())
    };
    if let Some(x) = env("XDG_CACHE_HOME") {
        return x;
    }
    if let Some(home) = env("HOME") {
        return if cfg!(target_os = "macos") {
            home.join("Library").join("Caches")
        } else {
            home.join(".cache")
        };
    }
    #[cfg(unix)]
    let who = rustix::process::geteuid().as_raw().to_string();
    #[cfg(not(unix))]
    let who = "user".to_string();
    std::env::temp_dir().join(format!("xmustard-{who}"))
}

/// The directory holding `index.db` for an index root.
pub fn index_dir(root: &Path, git_dir: Option<&Path>, cfg: &IndexConfig) -> PathBuf {
    if let Some(d) = &cfg.index_dir {
        return d.clone();
    }
    let mut h = Sha256::new();
    h.update(root.to_string_lossy().as_bytes());
    h.update([0]);
    h.update(crate::indexcache::trust_scope().as_bytes());
    let scope = format!("{:x}", h.finalize())[..32].to_string();
    match git_dir {
        Some(g) => g.join("xmustard-cache").join(INDEX_DIR_NAME).join(scope),
        None => user_cache_dir()
            .join("xmustard")
            .join(INDEX_DIR_NAME)
            .join(scope),
    }
}

/// Classify an existing index directory: is it a plain directory ours to use, and does
/// it carry a group- or other-write bit?
///
/// An existing directory the operator named (`operator_named`: `--index-dir`,
/// `XMUSTARD_INDEX_DIR`) keeps its read and execute bits, because those leak only the
/// directory listing and the operator chose them; a group- or other-**write** bit is a
/// hole, since any other local user could replace `index.db` and poison what the index
/// answers, and the owner-only mode of the files inside it does not stop that. The
/// default per-scope directory is ours and is tightened instead.
#[derive(Clone, Copy, PartialEq, Eq)]
enum DirTrust {
    /// Ours to tighten to `0o700`: created by us, or the default per-scope directory.
    Managed,
    /// The operator's own directory, safe to use as it stands.
    OperatorKept,
}

#[cfg(unix)]
fn classify_dir(dir: &Path, meta: &fs::Metadata, operator_named: bool) -> Result<DirTrust, String> {
    use std::os::unix::fs::MetadataExt;
    if meta.uid() != rustix::process::geteuid().as_raw() {
        return Err(format!(
            "{}: index directory belongs to another user",
            dir.display()
        ));
    }
    let mode = meta.mode() & 0o777;
    // 0o022, not 0o077: only the write bits are a hole.
    if !operator_named {
        return Ok(DirTrust::Managed);
    }
    if mode & 0o022 != 0 {
        return Err(format!(
            "{}: index directory is writable by other users (mode 0o{mode:03o}); another \
             local user could replace {DB_FILE}. Run `chmod 700 {}`",
            dir.display(),
            dir.display()
        ));
    }
    Ok(DirTrust::OperatorKept)
}

#[cfg(not(unix))]
fn classify_dir(
    dir: &Path,
    _meta: &fs::Metadata,
    operator_named: bool,
) -> Result<DirTrust, String> {
    Ok(if operator_named {
        DirTrust::OperatorKept
    } else {
        DirTrust::Managed
    })
}

/// Refuse an index directory a reader must not trust, without creating or tightening
/// anything: a reader that found the directory unacceptable has to say so rather than
/// fall back to an unindexed answer, because the alternative is answering from a store
/// another local user planted. Ok when `dir` does not exist, since there is then nothing
/// to read.
pub(super) fn check_index_dir(dir: &Path, operator_named: bool) -> Result<(), String> {
    let err = |e: std::io::Error| format!("{}: {e}", dir.display());
    let meta = match fs::symlink_metadata(dir) {
        Ok(m) => m,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        Err(e) => return Err(err(e)),
    };
    if meta.file_type().is_symlink() || !meta.is_dir() {
        return Err(format!(
            "{}: index directory is not a plain directory",
            dir.display()
        ));
    }
    let _ = classify_dir(dir, &meta, operator_named)?;
    Ok(())
}

/// Create `dir` (and missing parents) readable by its owner only, and refuse a
/// directory that is a symlink, belongs to another user, or that another local user can
/// write: the index holds identifiers and postings of the source, and with `full`
/// retention the source itself.
fn ensure_private_dir(dir: &Path, operator_named: bool) -> Result<(), String> {
    let err = |e: std::io::Error| format!("{}: {e}", dir.display());
    let mut b = fs::DirBuilder::new();
    b.recursive(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::DirBuilderExt;
        b.mode(0o700);
    }
    b.create(dir).map_err(err)?;
    let meta = fs::symlink_metadata(dir).map_err(err)?;
    if meta.file_type().is_symlink() || !meta.is_dir() {
        return Err(format!(
            "{}: index directory is not a plain directory",
            dir.display()
        ));
    }
    let trust = classify_dir(dir, &meta, operator_named)?;
    // Tighten every directory we manage, created or not: the default per-scope directory
    // is ours at any mode, and narrowing this to freshly created ones left an existing
    // permissive one exactly as wide as it was (WS-FIX-11).
    #[cfg(unix)]
    if trust == DirTrust::Managed {
        use std::os::unix::fs::PermissionsExt;
        fs::set_permissions(dir, fs::Permissions::from_mode(0o700)).map_err(err)?;
    }
    Ok(())
}

/// Open (creating when missing) a file of the index directory with owner-only access.
fn open_private_file(path: &Path, truncate: bool) -> Result<fs::File, String> {
    let mut o = fs::OpenOptions::new();
    o.create(true).write(true).truncate(truncate);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        o.mode(0o600);
    }
    o.open(path).map_err(|e| format!("{}: {e}", path.display()))
}

/// Advisory lock serializing index writers of one directory across processes.
struct IndexLock {
    _file: fs::File,
}

fn lock(dir: &Path, operator_named: bool) -> Result<IndexLock, String> {
    ensure_private_dir(dir, operator_named)?;
    let path = dir.join("index.lock");
    let file = open_private_file(&path, false)?;
    let start = Instant::now();
    let timeout = crate::indexcache::lock_timeout();
    loop {
        match file.try_lock() {
            Ok(()) => return Ok(IndexLock { _file: file }),
            Err(fs::TryLockError::WouldBlock) => {
                if start.elapsed() >= timeout {
                    return Err(format!(
                        "another index writer holds {} (waited {} ms)",
                        path.display(),
                        start.elapsed().as_millis()
                    ));
                }
                std::thread::sleep(Duration::from_millis(25));
            }
            Err(fs::TryLockError::Error(e)) => return Err(format!("{}: {e}", path.display())),
        }
    }
}

fn is_corrupt(e: &rusqlite::Error) -> bool {
    matches!(
        e,
        rusqlite::Error::SqliteFailure(f, _)
            if matches!(
                f.code,
                rusqlite::ErrorCode::DatabaseCorrupt | rusqlite::ErrorCode::NotADatabase
            )
    )
}

fn sql_err(e: rusqlite::Error) -> String {
    if is_corrupt(&e) {
        format!("{CORRUPT_ERROR}: {e}")
    } else {
        format!("index store: {e}")
    }
}

/// Facts by content key: the new store first, then (full builds) the previous index.
struct FactCache<'c> {
    conn: &'c Connection,
    old: Option<&'c Connection>,
    generation: i64,
    reuse: bool,
}

impl FactCache<'_> {
    fn get(&self, key: &str) -> rusqlite::Result<Option<FileFacts>> {
        if !self.reuse {
            return Ok(None);
        }
        let hit: Option<Vec<u8>> = self
            .conn
            .prepare_cached("SELECT facts FROM fact_cache WHERE content_key = ?1")?
            .query_row([key], |r| r.get(0))
            .optional()?;
        if let Some(bytes) = hit {
            self.conn
                .prepare_cached("UPDATE fact_cache SET last_used = ?2 WHERE content_key = ?1")?
                .execute(params![key, self.generation])?;
            return Ok(FileFacts::decode(&bytes));
        }
        let Some(old) = self.old else { return Ok(None) };
        let prev: Option<Vec<u8>> = old
            .prepare_cached("SELECT facts FROM fact_cache WHERE content_key = ?1")?
            .query_row([key], |r| r.get(0))
            .optional()?;
        match prev.as_deref().and_then(FileFacts::decode) {
            Some(f) => {
                self.put_raw(key, prev.as_deref().unwrap_or_default())?;
                Ok(Some(f))
            }
            None => Ok(None),
        }
    }

    fn put_raw(&self, key: &str, bytes: &[u8]) -> rusqlite::Result<()> {
        self.conn
            .prepare_cached(
                "INSERT INTO fact_cache(content_key, facts, last_used) VALUES (?1, ?2, ?3)
                 ON CONFLICT(content_key) DO UPDATE SET facts = excluded.facts, last_used = excluded.last_used",
            )?
            .execute(params![key, bytes, self.generation])?;
        Ok(())
    }

    fn put(&self, key: &str, facts: &FileFacts) -> rusqlite::Result<()> {
        self.put_raw(key, &facts.encode())
    }
}

struct Processed {
    rec: FileRecord,
    facts: Option<FileFacts>,
    bytes: Option<Vec<u8>>,
}

/// The stat key stored for a file scanned at `started_ns`. A file modified shortly
/// before the scan may be modified again without changing its timestamp on a coarse
/// filesystem (Git's "racily clean" case), so its key is marked racy and is never
/// trusted: the next update hashes the file, and stores a trusted key once its mtime is
/// safely in the past. The window covers the coarsest common timestamp granularity
/// (FAT's 2 s: a stored mtime of `m` hides rewrites until `m + 2 s`, and the file was
/// read after `started_ns`) with a second of margin.
fn stat_key_for(stat: &scan::StatKey, started_ns: i64) -> String {
    if stat.mtime_ns >= started_ns - RACY_WINDOW_NS {
        format!("{RACY_PREFIX}{}", stat.encode())
    } else {
        stat.encode()
    }
}

/// How long before a scan a modification makes a stat key racy (see `stat_key_for`).
const RACY_WINDOW_NS: i64 = 3_000_000_000;

fn record_for(cand: &Candidate, started_ns: i64) -> FileRecord {
    FileRecord {
        path: cand.path.clone(),
        lang: cand.lang.name().to_string(),
        role: testkind::classify_path(&cand.path, Some(cand.lang))
            .file_role()
            .into(),
        size: cand.stat.size as i64,
        mtime_ns: cand.stat.mtime_ns,
        stat_key: stat_key_for(&cand.stat, started_ns),
        content_hash: String::new(),
        parse_status: String::new(),
        flags: 0,
        fact_symbols: 0,
    }
}

fn strip_symbols(f: &mut FileFacts) {
    f.symbols.clear();
    for r in f.refs.iter_mut() {
        r.4 = -1;
    }
    for c in f.chunks.iter_mut() {
        c.symbol = None;
    }
}

/// Apply the symbol-budget decision to a processed file.
fn apply_budget(p: &mut Processed, keep: bool) {
    if let Some(f) = p.facts.as_mut()
        && !keep
    {
        strip_symbols(f);
        p.rec.flags |= file_flag::SYMBOL_BUDGET;
    }
}

/// Read, identify and extract one candidate. The file's tree and text are dropped
/// before this returns; only its facts and bytes go to the writer. `rec.fact_symbols`
/// is the extracted symbol count (the budget is applied by the caller).
fn process(
    root: &Path,
    started_ns: i64,
    cand: &Candidate,
    cfg: &IndexConfig,
    cache: &FactCache<'_>,
    counters: &mut Counters,
) -> Result<Processed, String> {
    let mut rec = record_for(cand, started_ns);
    let none = |rec: FileRecord| Processed {
        rec,
        facts: None,
        bytes: None,
    };
    if let Some(loss) = cand.loss {
        rec.parse_status = loss.into();
        return Ok(none(rec));
    }
    let bytes = match crate::symbolgraph::read_source_beneath(
        root,
        Path::new(&cand.path),
        cfg.max_file_size,
    ) {
        Ok(b) => b,
        Err(f) => {
            rec.parse_status = f.reason().into();
            return Ok(none(rec));
        }
    };
    counters.bytes_read += bytes.len() as u64;
    rec.content_hash = scan::blob_id(&bytes);
    // Facts, chunk ranges and postings all refer to the decoded text: for invalid UTF-8
    // that is the lossy decoding, so the writer slices the same bytes extraction saw.
    let (text, invalid) = match String::from_utf8(bytes) {
        Ok(t) => (t, false),
        Err(e) => (String::from_utf8_lossy(e.as_bytes()).into_owned(), true),
    };
    let mode = extract::extraction_mode(cand.lang, text.as_bytes(), cfg.parse_bounds());
    let key = format!("{}:{}:{mode}", rec.content_hash, cand.lang.name());
    let facts = match cache.get(&key).map_err(sql_err)? {
        Some(f) => {
            counters.reused_from_cache += 1;
            f
        }
        None => {
            let f = extract::extract_with_bounds(cand.lang, &text, invalid, cfg.parse_bounds());
            counters.reparsed += 1;
            cache.put(&key, &f).map_err(sql_err)?;
            f
        }
    };
    rec.parse_status = facts.engine.clone();
    rec.fact_symbols = facts.symbols.len() as i64;
    Ok(Processed {
        rec,
        facts: Some(facts),
        bytes: Some(text.into_bytes()),
    })
}

fn set_meta_common(
    conn: &Connection,
    scan: &Scan,
    cfg: &IndexConfig,
    generation: i64,
) -> rusqlite::Result<()> {
    meta::set(conn, "schema_version", &schema::SCHEMA_VERSION.to_string())?;
    meta::set(
        conn,
        "schema_fingerprint",
        &schema::fingerprint(cfg.content_retention),
    )?;
    meta::set(conn, "analyzer_version", &analyzer_version())?;
    meta::set(conn, "content_retention", cfg.content_retention.as_str())?;
    meta::set(conn, "config", &cfg.eligibility_fingerprint())?;
    meta::set(conn, "repo_mode", scan.repo_mode)?;
    meta::set(conn, "root", &scan.root.to_string_lossy())?;
    meta::set(conn, "generation", &generation.to_string())?;
    set_scan_meta(conn, scan)?;
    Ok(())
}

/// Meta derived from the scan alone (files without rows, the ignore outcome, HEAD).
/// Written only when it differs, so a no-change update writes nothing.
fn set_scan_meta(conn: &Connection, scan: &Scan) -> rusqlite::Result<()> {
    let beyond = serde_json::to_string(&scan.beyond).unwrap_or_default();
    let sample = serde_json::to_string(&scan.beyond_sample).unwrap_or_default();
    let nested = serde_json::to_string(&scan.nested_repos).unwrap_or_default();
    if let Some(state) = &scan.listing_state {
        let state = serde_json::to_string(state).unwrap_or_default();
        if meta::get(conn, meta::LISTING_STATE)?.as_deref() != Some(state.as_str()) {
            meta::set(conn, meta::LISTING_STATE, &state)?;
        }
    }
    for (k, v) in [
        ("last_commit", scan.head.clone()),
        ("ignored_files", scan.ignored.to_string()),
        (
            "ignore_rules_dropped",
            scan.ignore_rules_dropped.to_string(),
        ),
        ("invalid_paths", scan.invalid_paths.to_string()),
        ("worktree_deleted", scan.worktree_deleted.to_string()),
        (meta::BEYOND, beyond),
        (meta::BEYOND_SAMPLE, sample),
        (meta::NESTED_REPOS, nested),
    ] {
        if meta::get(conn, k)?.as_deref() != Some(v.as_str()) {
            meta::set(conn, k, &v)?;
        }
    }
    Ok(())
}

/// Open the previous index read-only when its facts are reusable (same analyzer and
/// schema); a dirty flag does not matter here because cache entries are keyed by content
/// and written whole.
fn open_compatible(path: &Path, cfg: &IndexConfig) -> Option<Connection> {
    if !path.exists() {
        return None;
    }
    let conn = Connection::open_with_flags(path, OpenFlags::SQLITE_OPEN_READ_ONLY).ok()?;
    schema::configure(&conn).ok()?;
    let ok = meta::get(&conn, "analyzer_version").ok()?? == analyzer_version()
        && meta::get(&conn, "schema_fingerprint").ok()??
            == schema::fingerprint(cfg.content_retention);
    ok.then_some(conn)
}

/// `(command, mode, reason)` of a finished run.
type RunKind<'a> = (&'a str, &'a str, &'a str);

fn report(
    (command, mode, reason): RunKind<'_>,
    scan: &Scan,
    dir: &Path,
    cfg: &IndexConfig,
    counters: Counters,
    coverage: meta::Coverage,
    timing: Timing,
) -> IndexReport {
    IndexReport {
        command: command.into(),
        mode: mode.into(),
        reason: reason.into(),
        root: scan.root.to_string_lossy().into_owned(),
        index_path: dir.join(DB_FILE).to_string_lossy().into_owned(),
        repo_mode: scan.repo_mode.into(),
        last_commit: scan.head.clone(),
        schema_version: schema::SCHEMA_VERSION,
        schema_fingerprint: schema::fingerprint(cfg.content_retention),
        analyzer_version: analyzer_version(),
        content_retention: cfg.content_retention.as_str().into(),
        counters,
        coverage,
        listing: Listing::tree(ListingReason::Rebuild),
        timing,
    }
}

/// Resolve the index directory and take its lock, then scan: a writer that waited for
/// the lock scans the tree as it is after the previous writer finished.
fn locked_scan(root: &Path, cfg: &IndexConfig) -> Result<(Scan, PathBuf, IndexLock, u64), String> {
    let layout = scan::layout(root, cfg)?;
    let dir = index_dir(&layout.root, layout.git_dir.as_deref(), cfg);
    let lock = lock(&dir, cfg.index_dir.is_some())?;
    let t = Instant::now();
    let scan = scan::scan(&layout, cfg)?;
    Ok((scan, dir, lock, t.elapsed().as_millis() as u64))
}

/// `index build`: a full rebuild into a fresh file, swapped in atomically.
pub fn build(root: &Path, cfg: &IndexConfig) -> Result<IndexReport, String> {
    // Retained-heap probe (WS-N17): inert outside a test. The guard records the run
    // however this function returns; `full_build` opens nothing of its own.
    let _probe = retained::RunScope::open();
    let t0 = Instant::now();
    let (scan, dir, _lock, scan_ms) = locked_scan(root, cfg)?;
    full_build(
        scan,
        cfg,
        &dir,
        "build",
        "requested",
        Counters::default(),
        t0,
        scan_ms,
    )
}

fn sweep_stale_builds(dir: &Path) {
    let Ok(rd) = fs::read_dir(dir) else { return };
    let now = SystemTime::now();
    for e in rd.flatten() {
        let name = e.file_name().to_string_lossy().into_owned();
        if !name.starts_with(&format!("{DB_FILE}.building-")) {
            continue;
        }
        let old = e
            .metadata()
            .ok()
            .and_then(|m| m.modified().ok())
            .and_then(|m| now.duration_since(m).ok())
            .is_some_and(|age| age > Duration::from_secs(600));
        if old {
            let _ = fs::remove_file(e.path());
        }
    }
}

#[allow(clippy::too_many_arguments)]
fn full_build(
    mut scan: Scan,
    cfg: &IndexConfig,
    dir: &Path,
    command: &str,
    reason: &str,
    mut counters: Counters,
    t0: Instant,
    scan_ms: u64,
) -> Result<IndexReport, String> {
    sweep_stale_builds(dir);
    let final_path = dir.join(DB_FILE);
    let tmp_path = dir.join(format!("{DB_FILE}.building-{}", std::process::id()));
    let _ = fs::remove_file(&tmp_path);
    // owner-only from the start: SQLite gives the WAL and SHM the database file's mode.
    drop(open_private_file(&tmp_path, true)?);
    let old = if cfg.use_fact_cache {
        open_compatible(&final_path, cfg)
    } else {
        None
    };
    let generation = previous_generation(&final_path) + 1;
    let coverage;
    let edges_ms;
    {
        let conn = Connection::open(&tmp_path).map_err(sql_err)?;
        schema::configure_bulk(&conn).map_err(sql_err)?;
        schema::create(&conn).map_err(sql_err)?;
        let cache = FactCache {
            conn: &conn,
            old: old.as_ref(),
            generation,
            reuse: cfg.use_fact_cache,
        };
        let mut w = Writer::new(&conn, cfg.content_retention).map_err(sql_err)?;
        // the symbol budget in path order (the same rule as `plan_symbol_budget`).
        let mut symbols = 0usize;
        retained::note_phase(retained::Phase::Parse);
        conn.execute_batch("BEGIN").map_err(sql_err)?;
        for (i, cand) in scan.candidates.iter().enumerate() {
            counters.files_scanned += 1;
            let mut p = process(
                &scan.root,
                scan.started_ns,
                cand,
                cfg,
                &cache,
                &mut counters,
            )?;
            if p.facts.is_some() {
                let n = p.rec.fact_symbols as usize;
                let keep = symbols + n <= cfg.max_symbols;
                if keep {
                    symbols += n;
                }
                apply_budget(&mut p, keep);
            }
            w.write_file(None, &p.rec, p.facts.as_ref(), p.bytes.as_deref())
                .map_err(sql_err)?;
            counters.written += 1;
            drop(p);
            if (i + 1) % BATCH_FILES == 0 {
                conn.execute_batch("COMMIT; BEGIN").map_err(sql_err)?;
            }
        }
        conn.execute_batch("COMMIT").map_err(sql_err)?;
        // The manifests the import schemes read (G-PLACE), digested from the file rows
        // before anything resolves: the schemes read them later, so a manifest edited
        // meanwhile leaves a digest of the older text, which the next update that names
        // it finds different (one extra rebuild, never a missed one). Nothing of it is
        // held into the edge phase.
        let manifests_digest =
            resolve::manifests::stored_digest(&conn, &scan.root).map_err(sql_err)?;
        // the edge and FTS merge phases set the build's peak: free what the file loop
        // no longer needs first.
        retained::note_phase(retained::Phase::Edges);
        drop(old);
        drop(w);
        scan.candidates = Vec::new();
        // WS-N17: the file loop's writer and the scan's candidates are gone here; read
        // the heap now so the pre-serialize assertion is measured against a heap that
        // never held them, not against the parse-phase start.
        retained::note_checkpoint(retained::Checkpoint::AfterScanRelease);
        counters.docs = docs::sync(&conn, &scan, cfg.content_retention).map_err(sql_err)?;
        schema::create_indexes(&conn).map_err(sql_err)?;
        let te = Instant::now();
        conn.execute_batch("BEGIN").map_err(sql_err)?;
        // TS/JS module configs: read once for the run, their fingerprint kept so an
        // update can tell when an edit moved an alias (G-TSMOD).
        let mut ts = TsModules::new(&scan.root);
        let ts_fingerprint = ts.fingerprint(&conn).map_err(sql_err)?;
        ts_config::save(&conn, &ts_fingerprint, &ts.triggers()).map_err(sql_err)?;
        writer::resolve_imports(&conn, None, &mut ts).map_err(sql_err)?;
        drop(ts);
        let defs = edges::Definers::load(&conn).map_err(sql_err)?;
        let files = indexed_files(&conn).map_err(sql_err)?;
        let mut resolver = resolve::Resolver::new(&conn, &scan.root);
        for (i, (fid, path)) in files.iter().enumerate() {
            counters.edges_written +=
                edges::rebuild_file_edges(&conn, &defs, *fid, path).map_err(sql_err)?;
            counters.edges_written += resolver.resolve_file(*fid).map_err(sql_err)?;
            if (i + 1) % BATCH_FILES == 0 {
                conn.execute_batch("COMMIT; BEGIN").map_err(sql_err)?;
            }
        }
        counters.reresolved = files.len();
        counters.resolve = std::mem::take(&mut resolver.counters);
        drop(resolver);
        drop(defs);
        edges_ms = te.elapsed().as_millis() as u64;
        set_meta_common(&conn, &scan, cfg, generation).map_err(sql_err)?;
        meta::set(&conn, resolve::manifests::META_KEY, &manifests_digest).map_err(sql_err)?;
        meta::set(&conn, meta::DIRTY_FLAG, "0").map_err(sql_err)?;
        coverage = meta::coverage(&conn, cfg).map_err(sql_err)?;
        meta::set(
            &conn,
            "coverage",
            &serde_json::to_string(&coverage).unwrap_or_default(),
        )
        .map_err(sql_err)?;
        meta::set(
            &conn,
            "last_run",
            &serde_json::to_string(&counters).unwrap_or_default(),
        )
        .map_err(sql_err)?;
        conn.execute_batch("COMMIT").map_err(sql_err)?;
        conn.execute_batch(
            "INSERT INTO chunk_fts(chunk_fts) VALUES('optimize');
             INSERT INTO doc_fts(doc_fts) VALUES('optimize');",
        )
        .map_err(sql_err)?;
        conn.close().map_err(|(_, e)| sql_err(e))?;
    }
    // The graph segment goes in before the file is published, from a fresh connection:
    // the build's connection memory is free by then, so the two phases do not stack.
    // WS-N17: this is the measured hot serialization path. The file loop's parsed trees
    // and facts are gone by now (per-file drop, then the connection's close); the probe
    // checkpoints the live heap here so a test can prove it.
    retained::note_phase(retained::Phase::Serialize);
    retained::note_checkpoint(retained::Checkpoint::BeforeSerialize);
    let (segment, segment_ms) = {
        let conn = Connection::open(&tmp_path).map_err(sql_err)?;
        schema::configure_bulk(&conn).map_err(sql_err)?;
        let written = write_graph_segment(&conn, dir)?;
        // the finished file runs in WAL mode so readers keep a snapshot during updates.
        conn.execute_batch("PRAGMA journal_mode=WAL;")
            .map_err(sql_err)?;
        conn.close().map_err(|(_, e)| sql_err(e))?;
        written
    };
    retained::note_segment_written(segment_bytes(dir, &segment));
    // The bulk load ran without journal or fsync: make the file durable before the
    // rename can publish it (sync_all is F_FULLFSYNC on macOS).
    fs::File::open(&tmp_path)
        .and_then(|f| f.sync_all())
        .map_err(|e| format!("sync {}: {e}", tmp_path.display()))?;
    swap_into_place(&tmp_path, &final_path)?;
    csr::sweep_segments(dir, &segment);
    let timing = Timing {
        elapsed_ms: t0.elapsed().as_millis() as u64,
        scan_ms,
        edges_ms,
        segment_ms,
    };
    Ok(report(
        (command, "full", reason),
        &scan,
        dir,
        cfg,
        counters,
        coverage,
        timing,
    ))
}

/// The stored generation of an existing store, compatible or not: generations only grow
/// within one store directory, so a reader never takes a rebuilt store's state for an
/// older one it has seen.
fn previous_generation(path: &Path) -> i64 {
    if !path.exists() {
        return 0;
    }
    Connection::open_with_flags(path, OpenFlags::SQLITE_OPEN_READ_ONLY)
        .ok()
        .and_then(|c| meta::get(&c, "generation").ok().flatten())
        .and_then(|g| g.parse().ok())
        .unwrap_or(0)
}

/// Write the graph segment of the state `conn` sees (inside its open transaction, if
/// any) and point meta at it. Returns the segment's name and the milliseconds taken.
fn write_graph_segment(conn: &Connection, dir: &Path) -> Result<(String, u64), String> {
    let t = Instant::now();
    let name = csr::write_segment(conn, dir)?;
    meta::set(conn, meta::GRAPH_SEGMENT, &name).map_err(sql_err)?;
    Ok((name, t.elapsed().as_millis() as u64))
}

/// The on-disk size of a just-written segment (0 when it cannot be read, or when the
/// retained-heap probe is off, which is every shipped build; the `stat` is only the
/// probe's reading).
fn segment_bytes(dir: &Path, name: &str) -> u64 {
    if !retained::active() {
        return 0;
    }
    fs::metadata(dir.join(name)).map(|m| m.len()).unwrap_or(0)
}

/// Write the stored generation's segment when meta names none or it no longer opens (a
/// store from before WS-14, a removed file). The caller holds the writer lock.
fn ensure_segment_locked(conn: &Connection, dir: &Path) -> Result<u64, String> {
    let generation: i64 = meta::get(conn, "generation")
        .map_err(sql_err)?
        .and_then(|g| g.parse().ok())
        .unwrap_or(0);
    let current = meta::get(conn, meta::GRAPH_SEGMENT)
        .map_err(sql_err)?
        .and_then(|n| csr::Segment::open(&dir.join(n), csr::GraphStorage::File).ok())
        .is_some_and(|seg| seg.footer.generation == generation);
    if current {
        return Ok(0);
    }
    let (name, ms) = write_graph_segment(conn, dir)?;
    csr::sweep_segments(dir, &name);
    Ok(ms)
}

/// Make sure the store at `db` has the graph segment of its generation (the writer
/// side of `reader::load_segment`), under the writer lock.
pub fn ensure_graph_segment(db: &Path) -> Result<(), String> {
    let dir = db.parent().ok_or("index store has no directory")?;
    let _lock = lock(dir, true)?;
    let conn = Connection::open(db).map_err(sql_err)?;
    schema::configure(&conn).map_err(sql_err)?;
    ensure_segment_locked(&conn, dir).map(drop)
}

/// Replace `final_path` with the finished (fsynced) build. The previous file is
/// checkpointed and its WAL/SHM removed first, so the new file never meets a stale WAL;
/// the directory is fsynced after the rename.
fn swap_into_place(tmp: &Path, final_path: &Path) -> Result<(), String> {
    let wal = PathBuf::from(format!("{}-wal", final_path.display()));
    let shm = PathBuf::from(format!("{}-shm", final_path.display()));
    if final_path.exists()
        && let Ok(c) = Connection::open(final_path)
    {
        let _ = c.execute_batch("PRAGMA wal_checkpoint(TRUNCATE);");
        let _ = c.close();
    }
    let _ = fs::remove_file(&wal);
    let _ = fs::remove_file(&shm);
    fs::rename(tmp, final_path).map_err(|e| format!("swap {}: {e}", final_path.display()))?;
    if let Some(dir) = final_path.parent() {
        fs::File::open(dir)
            .and_then(|d| d.sync_all())
            .map_err(|e| format!("sync {}: {e}", dir.display()))?;
    }
    Ok(())
}

fn indexed_files(conn: &Connection) -> rusqlite::Result<Vec<(i64, String)>> {
    let statuses = meta::INDEXED_STATUSES
        .iter()
        .map(|s| format!("'{s}'"))
        .collect::<Vec<_>>()
        .join(",");
    let mut st = conn.prepare(&format!(
        "SELECT id, path FROM files WHERE parse_status IN ({statuses}) ORDER BY id"
    ))?;
    let rows = st.query_map([], |r| Ok((r.get(0)?, r.get(1)?)))?;
    rows.collect()
}

/// Why the stored index cannot be updated in place, if it cannot.
fn full_rebuild_reason(
    conn: &Connection,
    cfg: &IndexConfig,
) -> rusqlite::Result<Option<&'static str>> {
    let get = |k: &str| meta::get(conn, k);
    if get("schema_version")?.as_deref() != Some(&schema::SCHEMA_VERSION.to_string()) {
        return Ok(Some("schema_changed"));
    }
    if get("content_retention")?.as_deref() != Some(cfg.content_retention.as_str()) {
        return Ok(Some("retention_changed"));
    }
    if get("schema_fingerprint")?.as_deref()
        != Some(schema::fingerprint(cfg.content_retention).as_str())
    {
        return Ok(Some("schema_changed"));
    }
    if get("analyzer_version")?.as_deref() != Some(analyzer_version().as_str()) {
        return Ok(Some("analyzer_changed"));
    }
    if get("config")?.as_deref() != Some(cfg.eligibility_fingerprint().as_str()) {
        return Ok(Some("config_changed"));
    }
    if get(meta::DIRTY_FLAG)?.as_deref() != Some("0") {
        return Ok(Some("dirty_flag"));
    }
    Ok(None)
}

struct Existing {
    id: i64,
    stat_key: String,
    content_hash: String,
    parse_status: String,
    lang: String,
    flags: i64,
    fact_symbols: i64,
}

/// `index update [--paths ...]`: bring the index to the working tree, incrementally
/// when possible. With `paths` (a watcher's batch), only those files are read for
/// changes, and the result equals a full build whenever the batch names every changed
/// file. A batch is decided from its paths and their stored rows alone when
/// `paths_scope` proves that equality (WS-RT6); otherwise the tree is listed, files the
/// envelope admits or drops and rows the listing no longer has are handled whatever the
/// batch names, and `listing` says why.
pub fn update(
    root: &Path,
    cfg: &IndexConfig,
    paths: Option<&[String]>,
) -> Result<IndexReport, String> {
    let t0 = Instant::now();
    let layout = scan::layout(root, cfg)?;
    let dir = index_dir(&layout.root, layout.git_dir.as_deref(), cfg);
    // a writer that waited for the lock reads the tree as the previous writer left it
    let _lock = lock(&dir, cfg.index_dir.is_some())?;
    // Retained-heap probe (WS-N17): inert outside a test. The guard records the run on
    // every return; a full rebuild this update escalates to keeps this run open rather
    // than opening its own (see `retained::mark`).
    let _probe = retained::RunScope::open();
    let list = || -> Result<(Scan, u64), String> {
        let t = Instant::now();
        let scan = scan::scan(&layout, cfg)?;
        Ok((scan, t.elapsed().as_millis() as u64))
    };
    let rebuild = |reason: &str, counters: Counters| {
        let (scan, scan_ms) = list()?;
        full_build(scan, cfg, &dir, "update", reason, counters, t0, scan_ms)
    };
    let final_path = dir.join(DB_FILE);
    if !final_path.exists() {
        return rebuild("no_index", Counters::default());
    }
    let conn = match Connection::open(&final_path) {
        Ok(c) => c,
        Err(_) => return rebuild("unreadable_index", Counters::default()),
    };
    let reason =
        match schema::configure_durable(&conn).and_then(|_| full_rebuild_reason(&conn, cfg)) {
            Ok(r) => r,
            Err(e) if is_corrupt(&e) => Some("corrupt_index"),
            Err(_) => Some("unreadable_index"),
        };
    if let Some(reason) = reason {
        drop(conn);
        return rebuild(reason, Counters::default());
    }
    let mut decided = match paths {
        Some(p) => scoped_or_listing(&conn, &layout, cfg, p)?,
        None => Err(ListingReason::NoPaths),
    };
    loop {
        let (scan, scan_ms, rows, listing) = match decided {
            Ok((scoped, scan_ms)) => (scoped.scan, scan_ms, Some(scoped.rows), Listing::paths()),
            Err(reason) => {
                let (scan, scan_ms) = list()?;
                (scan, scan_ms, None, Listing::tree(reason))
            }
        };
        // a damaged page found mid-update (the dirty flag is still set) is replaced by a
        // full rebuild rather than failing every later update.
        match incremental(&conn, &scan, cfg, &dir, paths, rows, t0, scan_ms) {
            Ok(Step::Done(mut r)) => {
                r.listing = listing;
                return Ok(*r);
            }
            Ok(Step::Relist(reason)) => decided = Err(reason),
            Ok(Step::Rebuild(reason, counters)) => {
                drop(conn);
                return match scan.only {
                    None => full_build(scan, cfg, &dir, "update", reason, *counters, t0, scan_ms),
                    Some(_) => rebuild(reason, *counters),
                };
            }
            Err(e) if e.starts_with(CORRUPT_ERROR) => {
                drop(conn);
                return rebuild("corrupt_index", Counters::default());
            }
            Err(e) => return Err(e),
        }
    }
}

/// A batch decided from its paths (with the time that took), or why the tree must be
/// listed (WS-RT6).
fn scoped_or_listing(
    conn: &Connection,
    layout: &Layout,
    cfg: &IndexConfig,
    paths: &[String],
) -> Result<Result<(paths_scope::Scoped, u64), ListingReason>, String> {
    let t = Instant::now();
    let scoped = paths_scope::scope(conn, layout, cfg, paths)?;
    Ok(scoped.map(|s| (s, t.elapsed().as_millis() as u64)))
}

fn normalize_paths(root: &Path, paths: &[String]) -> HashSet<String> {
    paths
        .iter()
        .map(|p| {
            let pb = Path::new(p);
            let rel = if pb.is_absolute() {
                pb.strip_prefix(root).unwrap_or(pb).to_path_buf()
            } else {
                pb.to_path_buf()
            };
            rel.to_string_lossy()
                .trim_start_matches("./")
                .replace('\\', "/")
        })
        .collect()
}

/// Outcome of the in-place path: finished, a full rebuild is needed, or a batch decided
/// from its paths turned out to need the tree listed (nothing was written for it).
enum Step {
    Done(Box<IndexReport>),
    Rebuild(&'static str, Box<Counters>),
    Relist(ListingReason),
}

/// One file in the symbol-budget plan.
struct PlanEntry {
    /// Symbols extraction found (before the budget).
    symbols: usize,
    /// The file's content is indexed (it can hold symbols at all).
    indexed: bool,
    /// Stored decision for a file not being rewritten: kept its symbols.
    stored_keep: Option<bool>,
}

/// The symbol budget in path order: a file keeps its symbols when they fit the budget
/// left by the files before it, otherwise its symbols are dropped (`symbol_budget`).
/// Returns the keep decision per path. Full builds apply the same rule inline.
fn plan_symbol_budget<'p>(
    entries: &BTreeMap<&'p str, PlanEntry>,
    max_symbols: usize,
) -> HashMap<&'p str, bool> {
    let mut total = 0usize;
    let mut out = HashMap::with_capacity(entries.len());
    for (path, e) in entries {
        if !e.indexed {
            continue;
        }
        let keep = total + e.symbols <= max_symbols;
        if keep {
            total += e.symbols;
        }
        out.insert(*path, keep);
    }
    out
}

/// Read and extract `cand` (or take its facts from the cache) for its symbol count only;
/// None when it cannot be indexed. The facts go to the cache, so writing the file later
/// costs a read but no second parse (unless `--no-cache` disabled reuse).
fn symbol_count(
    root: &Path,
    cand: &Candidate,
    cfg: &IndexConfig,
    cache: &FactCache<'_>,
    counters: &mut Counters,
) -> Result<Option<usize>, String> {
    if cand.loss.is_some() {
        return Ok(None);
    }
    let Ok(bytes) =
        crate::symbolgraph::read_source_beneath(root, Path::new(&cand.path), cfg.max_file_size)
    else {
        return Ok(None);
    };
    counters.bytes_read += bytes.len() as u64;
    let blob = scan::blob_id(&bytes);
    let (text, invalid) = match String::from_utf8(bytes) {
        Ok(t) => (t, false),
        Err(e) => (String::from_utf8_lossy(e.as_bytes()).into_owned(), true),
    };
    let mode = extract::extraction_mode(cand.lang, text.as_bytes(), cfg.parse_bounds());
    let key = format!("{blob}:{}:{mode}", cand.lang.name());
    if let Some(f) = cache.get(&key).map_err(sql_err)? {
        counters.reused_from_cache += 1;
        return Ok(Some(f.symbols.len()));
    }
    let f = extract::extract_with_bounds(cand.lang, &text, invalid, cfg.parse_bounds());
    counters.reparsed += 1;
    cache.put(&key, &f).map_err(sql_err)?;
    Ok(Some(f.symbols.len()))
}

#[allow(clippy::too_many_arguments)]
fn incremental(
    conn: &Connection,
    scan: &Scan,
    cfg: &IndexConfig,
    dir: &Path,
    paths: Option<&[String]>,
    rows: Option<HashMap<String, Existing>>,
    t0: Instant,
    scan_ms: u64,
) -> Result<Step, String> {
    let mut counters = Counters::default();
    let filter = paths.map(|p| normalize_paths(&scan.root, p));
    let considered = |p: &str| filter.as_ref().is_none_or(|f| f.contains(p));

    // a listed tree compares every stored row (bounded by the scan's row bound,
    // max_files + MAX_LOSS_ROWS); a batch decided alone brings its own rows.
    let partial = scan.only.is_some();
    let existing = match rows {
        Some(rows) => rows,
        None => load_rows(conn)?,
    };
    let db_total = if partial {
        conn.query_row("SELECT count(*) FROM files", [], |r| r.get::<_, i64>(0))
            .map_err(sql_err)? as usize
    } else {
        existing.len()
    };

    // ---- classify without extracting: trusted unchanged stat keys skip the read; other
    // files are identified by hashing (or by the same read failure as before). Envelope
    // decisions depend on the files before this one, not on its own stat, so a file that
    // enters or leaves the kept set, or the byte budget, is re-evaluated even outside a
    // watcher batch. ----
    let mut changed: Vec<&Candidate> = Vec::new();
    // same bytes under a new stat key (touched, checked out again): refresh the key.
    let mut restat: Vec<(i64, String)> = Vec::new();
    let mut seen: HashSet<&str> = HashSet::with_capacity(scan.candidates.len());
    for cand in &scan.candidates {
        seen.insert(cand.path.as_str());
        let ex = existing.get(&cand.path);
        let envelope_moved = ex.is_none_or(|e| {
            (e.parse_status == ENVELOPE_BYTES) != (cand.loss == Some(ENVELOPE_BYTES))
        });
        if !envelope_moved && !considered(&cand.path) {
            continue;
        }
        counters.files_scanned += 1;
        let Some(ex) = ex else {
            changed.push(cand);
            continue;
        };
        if ex.lang != cand.lang.name() {
            changed.push(cand);
            continue;
        }
        if let Some(loss) = cand.loss {
            if ex.parse_status == loss {
                counters.unchanged += 1;
            } else {
                changed.push(cand);
            }
            continue;
        }
        if ex.parse_status == ENVELOPE_BYTES {
            // back inside the byte budget with the same stat key (the other pre-read
            // losses follow the file's own stat, and read failures share their names)
            changed.push(cand);
            continue;
        }
        let key = stat_key_for(&cand.stat, scan.started_ns);
        if !ex.stat_key.starts_with(RACY_PREFIX) && key == ex.stat_key {
            counters.unchanged += 1;
            continue;
        }
        // stat changed or racy: identify by content, or by the same read failure
        let indexed = meta::INDEXED_STATUSES.contains(&ex.parse_status.as_str());
        let same = match crate::symbolgraph::read_source_beneath(
            &scan.root,
            Path::new(&cand.path),
            cfg.max_file_size,
        ) {
            Ok(b) => {
                counters.bytes_read += b.len() as u64;
                indexed && scan::blob_id(&b) == ex.content_hash
            }
            Err(f) => !indexed && f.reason() == ex.parse_status,
        };
        if same {
            counters.unchanged += 1;
            if key != ex.stat_key {
                restat.push((ex.id, key));
            }
        } else {
            changed.push(cand);
        }
    }
    if !restat.is_empty() {
        let mut st = conn
            .prepare_cached("UPDATE files SET stat_key = ?2 WHERE id = ?1")
            .map_err(sql_err)?;
        for (id, key) in &restat {
            st.execute(params![id, key]).map_err(sql_err)?;
        }
    }
    // docs are compared by stat key whatever the batch names: they have no edges, so a
    // doc change rewrites only its own rows and never needs a new generation.
    counters.docs = docs::sync(conn, scan, cfg.content_retention).map_err(sql_err)?;
    // a row the scan no longer lists is gone from the tree or past the envelope; either
    // way it goes, batch or not.
    let mut deleted: Vec<(String, i64)> = existing
        .iter()
        .filter(|(p, _)| !seen.contains(p.as_str()))
        .map(|(p, e)| (p.clone(), e.id))
        .collect();
    deleted.sort();

    // The manifests the import schemes read (G-PLACE) are no indexed files: when this
    // update may have changed one, or the set of files they are read for, the stored
    // digest is compared, and a changed digest rebuilds.
    let deleted_paths: HashSet<&str> = deleted.iter().map(|(p, _)| p.as_str()).collect();
    let added_of = |lang: fn(&str) -> bool| {
        deleted
            .iter()
            .any(|(p, _)| existing.get(p).is_some_and(|e| lang(&e.lang)))
            || changed
                .iter()
                .any(|c| !existing.contains_key(&c.path) && lang(c.lang.name()))
    };
    let check_manifests = paths.is_none()
        || filter
            .as_ref()
            .is_some_and(|f| f.iter().any(|p| resolve::manifests::is_manifest(p)))
        || added_of(resolve::manifests::reads_manifests);
    if check_manifests {
        let mut wanted = resolve::manifests::Wanted::default();
        match partial {
            // a batch decided alone loaded only its own rows
            true => wanted
                .add_stored(conn, |p| deleted_paths.contains(p))
                .map_err(sql_err)?,
            false => {
                for (p, e) in existing
                    .iter()
                    .filter(|(p, _)| !deleted_paths.contains(p.as_str()))
                {
                    wanted.add(&e.lang, p);
                }
            }
        }
        for c in &changed {
            wanted.add(c.lang.name(), &c.path);
        }
        let now = wanted.digest(&scan.root);
        let stored = meta::get(conn, resolve::manifests::META_KEY).map_err(sql_err)?;
        if stored.as_deref() != Some(now.as_str()) {
            return Ok(Step::Rebuild("manifests_changed", Box::default()));
        }
    }

    // ---- TS/JS module configs (G-TSMOD): a listed tree, or a batch naming a config
    // file (a usual config name, or an `extends` target the last run stored), re-reads
    // them. When what they say moved, every import whose alias key moves re-resolves;
    // that set is sized here, against the file table before anything is written, so
    // the escalation gate sees it. These configs serve only the sizing: which
    // workspace packages exist follows the indexed files, so the keys are computed
    // again after the writes. ----
    let stored_ts = meta::get(conn, ts_config::META_KEY).map_err(sql_err)?;
    let stored_triggers = meta::get(conn, ts_config::TRIGGERS_KEY).map_err(sql_err)?;
    let mut config_moved: Vec<i64> = Vec::new();
    let config_named = filter.as_ref().is_none_or(|f| {
        f.iter()
            .any(|p| ts_config::is_config_path(p, stored_triggers.as_deref()))
    });
    let mut sized_fingerprint: Option<(String, String)> = None;
    counters.module_configs_reread = config_named;
    if config_named {
        let mut sizing = TsModules::new(&scan.root);
        let fp = sizing.fingerprint(conn).map_err(sql_err)?;
        if stored_ts.as_deref() != Some(fp.as_str()) {
            // the files whose keys move, and the files binding through their moved
            // re-exports (read from the resolution before the update)
            let moved = writer::alias_keys(conn, None, &mut sizing, false).map_err(sql_err)?;
            let mut sized: BTreeSet<i64> = moved.files.iter().copied().collect();
            sized.extend(resolve::forwarding_importers(conn, &moved.forwarding).map_err(sql_err)?);
            config_moved = sized.into_iter().collect();
            sized_fingerprint = Some((fp, sizing.triggers()));
        }
    }

    if changed.is_empty() && deleted.is_empty() && config_moved.is_empty() {
        // a config edit that moved no key (a comment, a version) needs no generation;
        // nothing was written, so the fingerprint read above is the tree's
        if let Some((fp, triggers)) = &sized_fingerprint {
            ts_config::save(conn, fp, triggers).map_err(sql_err)?;
        }
        set_scan_meta(conn, scan).map_err(sql_err)?;
        let segment_ms = ensure_segment_locked(conn, dir)?;
        let coverage = meta::coverage(conn, cfg).map_err(sql_err)?;
        let timing = Timing {
            elapsed_ms: t0.elapsed().as_millis() as u64,
            scan_ms,
            edges_ms: 0,
            segment_ms,
        };
        return Ok(Step::Done(Box::new(report(
            ("update", "noop", "unchanged"),
            scan,
            dir,
            cfg,
            counters,
            coverage,
            timing,
        ))));
    }

    let generation = meta::get(conn, "generation")
        .map_err(sql_err)?
        .and_then(|g| g.parse::<i64>().ok())
        .unwrap_or(0)
        + 1;
    let cache = FactCache {
        conn,
        old: None,
        generation,
        reuse: cfg.use_fact_cache,
    };
    // files the budget plan already read and extracted (counted there, not again).
    let mut precounted: HashSet<&str> = HashSet::new();

    // ---- symbol budget: which files keep their symbols after this change. Needed only
    // when the budget can bind: some file is already over it, or the changed files could
    // push the total past it. ----
    let changed_paths: HashSet<&str> = changed.iter().map(|c| c.path.as_str()).collect();
    let rewritten = |p: &str| changed_paths.contains(p) || deleted_paths.contains(p);
    let symbols_of = |e: &Existing| {
        let indexed = meta::INDEXED_STATUSES.contains(&e.parse_status.as_str());
        (
            if indexed {
                e.fact_symbols.max(0) as usize
            } else {
                0
            },
            indexed && e.flags & file_flag::SYMBOL_BUDGET != 0,
        )
    };
    // the retained rows' symbols: every row's (from SQL when only the batch's rows are
    // loaded) less the rewritten ones. A rewritten row's strip flag still counts in the
    // partial case, which only makes the exact plan below run.
    let (mut stored_total, mut any_stripped) = if partial {
        stored_symbol_totals(conn).map_err(sql_err)?
    } else {
        (0, false)
    };
    for (p, e) in &existing {
        let (n, stripped) = symbols_of(e);
        match (partial, rewritten(p)) {
            (true, true) => stored_total = stored_total.saturating_sub(n),
            (false, false) => {
                stored_total += n;
                any_stripped |= stripped;
            }
            _ => {}
        }
    }
    let worst_case = changed
        .len()
        .saturating_mul(extract::MAX_SYMBOLS_PER_FILE)
        .saturating_add(stored_total);
    let mut keep_of: HashMap<String, bool> = HashMap::new();
    let mut rebudget: Vec<&Candidate> = Vec::new();
    let all_rows;
    if any_stripped || worst_case > cfg.max_symbols {
        let every = if partial {
            all_rows = load_rows(conn)?;
            &all_rows
        } else {
            &existing
        };
        let retained = every.iter().filter(|(p, _)| !rewritten(p));
        let mut entries: BTreeMap<&str, PlanEntry> = BTreeMap::new();
        for (p, e) in retained {
            entries.insert(
                p.as_str(),
                PlanEntry {
                    symbols: e.fact_symbols.max(0) as usize,
                    indexed: meta::INDEXED_STATUSES.contains(&e.parse_status.as_str()),
                    stored_keep: Some(e.flags & file_flag::SYMBOL_BUDGET == 0),
                },
            );
        }
        for cand in &changed {
            let n = symbol_count(&scan.root, cand, cfg, &cache, &mut counters)?;
            precounted.insert(cand.path.as_str());
            entries.insert(
                cand.path.as_str(),
                PlanEntry {
                    symbols: n.unwrap_or(0),
                    indexed: n.is_some(),
                    stored_keep: None,
                },
            );
        }
        let plan = plan_symbol_budget(&entries, cfg.max_symbols);
        let cand_of: HashMap<&str, &Candidate> = scan
            .candidates
            .iter()
            .map(|c| (c.path.as_str(), c))
            .collect();
        for (path, e) in &entries {
            let keep = plan.get(path).copied().unwrap_or(true);
            match e.stored_keep {
                None => {
                    keep_of.insert(path.to_string(), keep);
                }
                Some(stored) if stored != keep && e.symbols > 0 => {
                    // the boundary moved over an unchanged file: rewrite it too (a batch
                    // decided alone has no candidate for it, so the tree is listed).
                    match cand_of.get(path) {
                        Some(c) => {
                            keep_of.insert(path.to_string(), keep);
                            rebudget.push(c);
                        }
                        None if partial => return Ok(Step::Relist(ListingReason::SymbolBudget)),
                        None => {}
                    }
                }
                Some(_) => {}
            }
        }
    }

    // ---- escalation gate ----
    let write_set = changed.len() + rebudget.len() + deleted.len() + config_moved.len();
    let total = db_total.max(scan.candidates.len());
    if write_set * 2 > total && write_set >= ESCALATE_MIN_FILES {
        let c = Counters {
            escalated: true,
            ..Default::default()
        };
        return Ok(Step::Rebuild("escalated", Box::new(c)));
    }

    // ---- apply in place under the dirty flag ----
    // Python package roots and Java package directories follow the set of paths of
    // their language (G-PLACE): an added or deleted file (`.py` or `.pyi`, `.java`) may
    // move a top-level package or make a package directory, so the placement is compared
    // around the writes and the importers of whatever moved re-resolve.
    let places_before = match added_of(|l| l == "python") {
        true => Some(resolve::imports_python::Places::load(conn, &scan.root).map_err(sql_err)?),
        false => None,
    };
    let java_dirs_before = match added_of(|l| l == "java") {
        true => Some(resolve::imports_java::dirs(conn).map_err(sql_err)?),
        false => None,
    };
    meta::set(conn, meta::DIRTY_FLAG, "1").map_err(sql_err)?;
    // what other files' edges read from the rewritten files: export signatures (their
    // difference names the dependents) and symbol ids (remapped by UID).
    let mut deps = resolve::Dependents::default();
    let mut orphaned: BTreeSet<i64> = BTreeSet::new();
    let mut touched_paths: Vec<String> = Vec::new();
    let mut changed_ids: Vec<i64> = Vec::new();
    counters.rebudgeted = rebudget.len();
    let mut writes: Vec<&Candidate> = changed.iter().chain(rebudget.iter()).copied().collect();
    writes.sort_by(|a, b| a.path.cmp(&b.path));
    {
        let mut w = Writer::new(conn, cfg.content_retention).map_err(sql_err)?;
        retained::note_phase(retained::Phase::Parse);
        conn.execute_batch("BEGIN").map_err(sql_err)?;
        let mut into_file = conn
            .prepare_cached(
                "SELECT DISTINCT src_file FROM edges WHERE dst_file = ?1 AND src_file != ?1",
            )
            .map_err(sql_err)?;
        for (path, id) in &deleted {
            let before = resolve::signature(conn, *id).map_err(sql_err)?;
            deps.note_change(conn, *id, path, &before, &resolve::Signature::new())
                .map_err(sql_err)?;
            for f in into_file
                .query_map([id], |r| r.get::<_, i64>(0))
                .map_err(sql_err)?
            {
                orphaned.insert(f.map_err(sql_err)?);
            }
            writer::delete_file_rows(conn, *id, false).map_err(sql_err)?;
            counters.deleted += 1;
            touched_paths.push(path.clone());
        }
        drop(into_file);
        for (i, cand) in writes.iter().enumerate() {
            let prior = existing.get(&cand.path).map(|e| e.id);
            let (before, old_ids) = match prior {
                Some(id) => {
                    let before = resolve::signature(conn, id).map_err(sql_err)?;
                    let old_ids = resolve::symbol_ids(conn, id).map_err(sql_err)?;
                    writer::delete_file_rows(conn, id, true).map_err(sql_err)?;
                    (before, old_ids)
                }
                None => {
                    touched_paths.push(cand.path.clone());
                    (resolve::Signature::new(), Vec::new())
                }
            };
            let mut uncounted = Counters::default();
            let tally = if precounted.contains(cand.path.as_str()) {
                &mut uncounted
            } else {
                &mut counters
            };
            let mut p = process(&scan.root, scan.started_ns, cand, cfg, &cache, tally)?;
            if p.facts.is_some() {
                apply_budget(&mut p, keep_of.get(&cand.path).copied().unwrap_or(true));
            }
            let fid = w
                .write_file(prior, &p.rec, p.facts.as_ref(), p.bytes.as_deref())
                .map_err(sql_err)?;
            counters.written += 1;
            changed_ids.push(fid);
            let after = resolve::signature(conn, fid).map_err(sql_err)?;
            deps.note_change(conn, fid, &cand.path, &before, &after)
                .map_err(sql_err)?;
            orphaned.extend(resolve::remap_symbol_ids(conn, fid, &old_ids).map_err(sql_err)?);
            if (i + 1) % BATCH_FILES == 0 {
                conn.execute_batch("COMMIT; BEGIN").map_err(sql_err)?;
            }
        }
    }

    // ---- re-resolve only the dependents of changed exports: the changed files,
    // importers of added/removed paths, files naming a changed export, files bound
    // through a changed re-export or owning a Go type whose methods changed, and files
    // whose edges pointed at a symbol that is gone ----
    let te = Instant::now();
    let mut affected: BTreeSet<i64> = changed_ids.iter().copied().collect();
    {
        let mut st = conn
            .prepare_cached("SELECT DISTINCT file_id FROM imports WHERE target_key = ?1")
            .map_err(sql_err)?;
        for p in &touched_paths {
            for key in writer::keys_resolving_to(p) {
                for f in st
                    .query_map([&key], |r| r.get::<_, i64>(0))
                    .map_err(sql_err)?
                {
                    affected.insert(f.map_err(sql_err)?);
                }
            }
        }
    }
    // Go module roots, discovered once for the update's Go paths
    let mut go_modules = resolve::imports_go::Modules::new(&scan.root);
    for p in &touched_paths {
        affected.extend(
            resolve::importers_of(
                conn,
                p,
                resolve::ImporterRule::Update {
                    added_or_removed: true,
                },
            )
            .map_err(sql_err)?,
        );
        affected.extend(resolve::mount_importers(conn, p).map_err(sql_err)?);
        if p.ends_with(".go") {
            affected.extend(resolve::go_importers_of(conn, &mut go_modules, p).map_err(sql_err)?);
        }
    }
    if let Some(before) = &places_before {
        let after = resolve::imports_python::Places::load(conn, &scan.root).map_err(sql_err)?;
        for seg in before.changed(&after) {
            affected.extend(
                resolve::imports_python::importers_of_segment(conn, &seg).map_err(sql_err)?,
            );
        }
    }
    // a Go package directory that gains its first Go file or loses its last turns a
    // binding through it between a placed package, `unresolved` and `unplaced_module`
    // (G-PLACE), with no export named: the importers of every directory with an added
    // or deleted Go file re-resolve, by every module path and replacement naming it
    let go_dirs: BTreeSet<&str> = touched_paths
        .iter()
        .filter(|p| p.ends_with(".go"))
        .map(|p| p.rsplit_once('/').map_or("", |(d, _)| d))
        .collect();
    for dir in go_dirs {
        affected.extend(go_modules.importers_of_dir(conn, dir).map_err(sql_err)?);
    }
    if let Some(before) = &java_dirs_before {
        let after = resolve::imports_java::dirs(conn).map_err(sql_err)?;
        for dir in before.symmetric_difference(&after) {
            affected.extend(resolve::imports_java::importers_of_dir(conn, dir).map_err(sql_err)?);
        }
    }
    // alias keys move with the configs, and, where a key depends on which files exist
    // (`baseUrl`, several or fall-through `paths` targets, workspace packages), with an
    // added or removed file. The configs are read afresh against the written file
    // table, as a full build reads them: an added or removed module can add or drop a
    // workspace package or a directory's config. When the fingerprint moved, every key
    // is recomputed (a config edit can move any of them); when only which files exist
    // changed, the keys that test an added or removed path are. The files whose keys
    // moved re-resolve, and so, once the imports are resolved, do the files binding
    // through a moved re-export; the fingerprint stored is this one.
    let mut ts = TsModules::new(&scan.root);
    let mut ts_fingerprint: Option<(String, String)> = None;
    let mut forwards_moved: Vec<i64> = Vec::new();
    let module_touched = touched_paths.iter().any(|p| writer::is_module_path(p));
    let existence_fp = if config_named || module_touched {
        let fp = ts.fingerprint(conn).map_err(sql_err)?;
        if stored_ts.as_deref() != Some(fp.as_str()) {
            let moved = writer::alias_keys(conn, None, &mut ts, true).map_err(sql_err)?;
            affected.extend(&moved.files);
            forwards_moved.extend(moved.forwarding);
            ts_fingerprint = Some((fp, ts.triggers()));
            None
        } else {
            Some(fp)
        }
    } else {
        // the configs are as stored; a run that met more of them than the bound reads
        // them in a full build's order, so it drops the same ones
        if stored_ts
            .as_deref()
            .is_some_and(ts_config::fingerprint_is_capped)
        {
            ts.prime(conn).map_err(sql_err)?;
        }
        stored_ts.clone()
    };
    if !touched_paths.is_empty()
        && existence_fp
            .as_deref()
            .is_some_and(ts_config::fingerprint_is_existence_dependent)
    {
        let moved = writer::alias_keys_touching(conn, &mut ts, &touched_paths).map_err(sql_err)?;
        affected.extend(&moved.files);
        forwards_moved.extend(moved.forwarding);
    }
    let resolve_ids: Vec<i64> = affected.iter().copied().collect();
    writer::resolve_imports(conn, Some(&resolve_ids), &mut ts).map_err(sql_err)?;
    drop(ts);
    // walked over the resolution this update leaves, where every barrel the batch
    // rewrote is resolved again
    affected.extend(resolve::forwarding_importers(conn, &forwards_moved).map_err(sql_err)?);
    deps.after_resolve(conn).map_err(sql_err)?;
    deps.finish(conn).map_err(sql_err)?;
    deps.names
        .extend(resolve::package_names(conn, &touched_paths).map_err(sql_err)?);
    affected.extend(edges::files_referencing(conn, &deps.names).map_err(sql_err)?);
    affected.extend(&deps.files);
    affected.extend(&orphaned);
    let defs_after = edges::Definers::load(conn).map_err(sql_err)?;
    let mut resolver = resolve::Resolver::new(conn, &scan.root);
    let mut path_of = conn
        .prepare_cached("SELECT path, parse_status FROM files WHERE id = ?1")
        .map_err(sql_err)?;
    for fid in &affected {
        let Some((path, status)) = path_of
            .query_row([fid], |r| {
                Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?))
            })
            .optional()
            .map_err(sql_err)?
        else {
            continue;
        };
        if !meta::INDEXED_STATUSES.contains(&status.as_str()) {
            continue;
        }
        counters.edges_written +=
            edges::rebuild_file_edges(conn, &defs_after, *fid, &path).map_err(sql_err)?;
        counters.edges_written += resolver.resolve_file(*fid).map_err(sql_err)?;
        counters.reresolved += 1;
    }
    counters.resolve = std::mem::take(&mut resolver.counters);
    drop(resolver);
    drop(path_of);
    let edges_ms = te.elapsed().as_millis() as u64;

    set_meta_common(conn, scan, cfg, generation).map_err(sql_err)?;
    if let Some((fp, triggers)) = &ts_fingerprint {
        ts_config::save(conn, fp, triggers).map_err(sql_err)?;
    }
    let coverage = meta::coverage(conn, cfg).map_err(sql_err)?;
    meta::set(
        conn,
        "coverage",
        &serde_json::to_string(&coverage).unwrap_or_default(),
    )
    .map_err(sql_err)?;
    meta::set(
        conn,
        "last_run",
        &serde_json::to_string(&counters).unwrap_or_default(),
    )
    .map_err(sql_err)?;
    meta::set(conn, meta::DIRTY_FLAG, "0").map_err(sql_err)?;
    // the new generation's segment exists before the generation commits. WS-N17: this
    // is the update's hot serialization path; the probe reads the live heap here.
    retained::note_phase(retained::Phase::Serialize);
    retained::note_checkpoint(retained::Checkpoint::BeforeSerialize);
    let (segment, segment_ms) = write_graph_segment(conn, dir)?;
    retained::note_segment_written(segment_bytes(dir, &segment));
    conn.execute_batch("COMMIT").map_err(sql_err)?;
    csr::sweep_segments(dir, &segment);
    gc_fact_cache(conn, cfg.parse_bounds()).map_err(sql_err)?;
    let timing = Timing {
        elapsed_ms: t0.elapsed().as_millis() as u64,
        scan_ms,
        edges_ms,
        segment_ms,
    };
    Ok(Step::Done(Box::new(report(
        ("update", "incremental", "changes"),
        scan,
        dir,
        cfg,
        counters,
        coverage,
        timing,
    ))))
}

/// Every stored `files` row by path (bounded by the scan's row bound).
fn load_rows(conn: &Connection) -> Result<HashMap<String, Existing>, String> {
    let mut st = conn
        .prepare(
            "SELECT id, path, content_hash, parse_status, lang, stat_key, flags, fact_symbols
             FROM files",
        )
        .map_err(sql_err)?;
    let rows = st
        .query_map([], |r| {
            Ok((
                r.get::<_, String>(1)?,
                Existing {
                    id: r.get(0)?,
                    content_hash: r.get(2)?,
                    parse_status: r.get(3)?,
                    lang: r.get(4)?,
                    stat_key: r.get(5)?,
                    flags: r.get(6)?,
                    fact_symbols: r.get(7)?,
                },
            ))
        })
        .map_err(sql_err)?;
    let existing = rows
        .collect::<rusqlite::Result<HashMap<_, _>>>()
        .map_err(sql_err)?;
    crate::passcount::note(crate::passcount::Pass::RowsLoaded, existing.len() as u64);
    Ok(existing)
}

/// Symbols the indexed rows hold, and whether any had them dropped by the budget.
fn stored_symbol_totals(conn: &Connection) -> rusqlite::Result<(usize, bool)> {
    let statuses = meta::INDEXED_STATUSES
        .iter()
        .map(|s| format!("'{s}'"))
        .collect::<Vec<_>>()
        .join(",");
    conn.query_row(
        &format!(
            "SELECT coalesce(sum(max(fact_symbols, 0)), 0), coalesce(max(flags & ?1 != 0), 0)
             FROM files WHERE parse_status IN ({statuses})"
        ),
        [file_flag::SYMBOL_BUDGET],
        |r| Ok((r.get::<_, i64>(0)? as usize, r.get::<_, bool>(1)?)),
    )
}

/// Drop fact-cache entries no file uses, keeping the most recently used superseded ones.
fn gc_fact_cache(conn: &Connection, bounds: extract::ParseBounds) -> rusqlite::Result<usize> {
    let files: i64 = conn.query_row("SELECT count(*) FROM files", [], |r| r.get(0))?;
    let keep = FACT_CACHE_KEEP_MIN.max(files / 4);
    // live keys are `<blob>:<lang>:<mode>` for every extraction mode; the windowed mode
    // names the run's `max_parse_bytes` (`ParseBounds::seg_mode`) and is live only for a
    // file this run parses in windows (none while segmentation is off), so the windowed
    // facts of an earlier opt-in run are not kept for files that no longer use them
    conn.execute(
        "DELETE FROM fact_cache
         WHERE content_key NOT IN (
                 SELECT content_hash || ':' || lang || ':ts' FROM files WHERE content_hash != ''
                 UNION ALL
                 SELECT content_hash || ':' || lang || ':' || ?2 FROM files
                  WHERE content_hash != '' AND size > ?3 AND size <= ?4
                 UNION ALL
                 SELECT content_hash || ':' || lang || ':lex' FROM files WHERE content_hash != '')
           AND content_key NOT IN (SELECT content_key FROM fact_cache ORDER BY last_used DESC, content_key LIMIT ?1)",
        rusqlite::params![
            keep,
            bounds.seg_mode(),
            bounds.max_parse_bytes as i64,
            bounds.max_segmented_bytes as i64
        ],
    )
}

/// The stored index of `root`, opened read-only (never locked, never written):
/// (canonical root, index path, connection when the file exists).
fn open_read_only(
    root: &Path,
    cfg: &IndexConfig,
) -> Result<(PathBuf, PathBuf, Option<Connection>), String> {
    let root = fs::canonicalize(root).map_err(|e| format!("{}: {e}", root.display()))?;
    let git_dir = crate::indexcache::run_git_bounded(
        &root,
        &["rev-parse", "--absolute-git-dir"],
        64 << 10,
        crate::indexcache::git_timeout(),
    )
    .ok()
    .and_then(|b| String::from_utf8(b).ok())
    .map(|s| PathBuf::from(s.trim()));
    let path = index_dir(&root, git_dir.as_deref(), cfg).join(DB_FILE);
    if !path.exists() {
        return Ok((root, path, None));
    }
    // A reader that found the directory unacceptable must refuse rather than answer
    // from a store another local user could have replaced (WS-FIX-11).
    check_index_dir(path.parent().unwrap_or(&root), cfg.index_dir.is_some())?;
    let conn =
        Connection::open_with_flags(&path, OpenFlags::SQLITE_OPEN_READ_ONLY).map_err(sql_err)?;
    schema::configure(&conn).map_err(sql_err)?;
    Ok((root, path, Some(conn)))
}

/// `index flow-index`: build the flow index of the store's current graph segment under
/// `budget` and store it beside the segment ([`flows::Stored`]) for every reader of that
/// segment, resident or one-shot (C-FLOWS). Whole-repository work (the call graph and the
/// areas propagation over it): the supervisor runs it one-shot inside its heavy slot when a
/// query answered `flows_unavailable:pending`, so its transient leaves with this process.
///
/// A segment whose outcome is already stored is not built again (`reused`): one build per
/// generation, and a build that ran into a bound, or failed in a way that repeats on the
/// segment (its store disagrees with it), keeps that outcome for the generation
/// (`flows_unavailable:steps|time|size|error`). A read that failed (the store did not open,
/// I/O, a busy store) and a file that was not written are errors here, with nothing stored:
/// a later build may succeed.
///
/// An index update that replaced the segment while this built it has swept the store
/// already (`csr::sweep_segments`), so the file stored here would be left behind until the
/// next update. After storing, the store's meta is read again, and a file whose segment is
/// no longer current is removed (`superseded`); an update that commits after that read
/// sweeps it itself.
pub fn flow_index(
    root: &Path,
    cfg: &IndexConfig,
    budget: flows::BuildBudget,
) -> Result<serde_json::Value, String> {
    let started = Instant::now();
    let (root, path, conn) = open_read_only(root, cfg)?;
    if conn.is_none() {
        return Err(format!(
            "no index at {} (run `index build` first)",
            path.display()
        ));
    }
    drop(conn);
    let dir = path.parent().ok_or("index store has no directory")?;
    let opened = reader::open_at(&root, &path, csr::GraphStorage::from_env())?;
    let snapshot = &opened.snapshot;
    let segment = snapshot.segment_name();
    let mut superseded = false;
    let (outcome, reused) = match flows::load_stored(dir, segment, snapshot.generation) {
        Ok(stored) => (stored, true),
        Err(_) => {
            let built = flows::FlowIndex::build(snapshot, budget);
            let stored = flows::Stored::of(segment, snapshot.generation, built)?;
            let file = flows::store(dir, &stored)?;
            superseded = drop_if_superseded(&path, segment, &file);
            (stored.into_outcome(segment, snapshot.generation)?, false)
        }
    };
    let mut v = serde_json::json!({
        "command": "flow-index",
        "generation": snapshot.generation,
        "segment": segment,
        "reused": reused,
        "took_ms": started.elapsed().as_millis() as u64,
    });
    if superseded {
        v["superseded"] = true.into();
    }
    match outcome {
        Ok(index) => {
            v["outcome"] = "built".into();
            v["flows"] = index.headers().len().into();
            v["members"] = index.member_count().into();
            v["build_steps"] = index.build_steps.into();
        }
        Err(why) => {
            v["outcome"] = why.cause().into();
            if let flows::Unavailable::Failed(e) = why {
                v["error"] = e.into();
            }
        }
    }
    Ok(v)
}

/// Remove the flow index `file` stored for `segment` when the store `db` has moved to
/// another segment since (see [`flow_index`]). Returns whether it was removed. A meta that
/// cannot be read leaves the file: the next update's sweep takes it if it is stale.
pub fn drop_if_superseded(db: &Path, segment: &str, file: &Path) -> bool {
    match reader::current_segment(db) {
        Ok(current) if current != segment => fs::remove_file(file).is_ok(),
        _ => false,
    }
}

/// `index flows`: execution flows of one stored generation (WS-38c, PAR-SYM-09) — the
/// scored entry points and the bounded reachability sets seeded from them, over the
/// resolved CALLS projection. Read-only, like `impact`.
pub fn flows(
    root: &Path,
    cfg: &IndexConfig,
    max_candidates: usize,
) -> Result<serde_json::Value, String> {
    let (root, path, conn) = open_read_only(root, cfg)?;
    if conn.is_none() {
        return Err(format!(
            "no index at {} (run `index build` first)",
            path.display()
        ));
    }
    drop(conn);
    let opened = reader::open_at(&root, &path, csr::GraphStorage::from_env())?;
    let limits = flows::Limits {
        max_candidates,
        ..Default::default()
    };
    let result = flows::flows_for(&opened.snapshot, limits)?;
    // EVERY path that shaped the answer, in ranking order so the first named dirty paths
    // are the ones a reader is likeliest to care about: the seeds, then each flow's listed
    // steps, then the candidate envelope (every scored candidate and its callers and
    // callees). The freshness check compares all of them, so a dependency sitting past the
    // named-list bound still marks the answer stale; the envelope names at most
    // MAX_DIRTY_PATHS dirty paths, counts the rest and sets dirty_paths_complete=false.
    // Ordering only decides which dirty paths get NAMED, never which are compared.
    let mut paths = Vec::new();
    let mut seen = BTreeSet::new();
    for seed in &result.entry_points {
        if seen.insert(seed.path.clone()) {
            paths.push(seed.path.clone());
        }
    }
    for flow in &result.flows {
        for step in &flow.steps {
            if seen.insert(step.path.clone()) {
                paths.push(step.path.clone());
            }
        }
    }
    for path in &result.candidate_paths {
        if seen.insert(path.clone()) {
            paths.push(path.clone());
        }
    }
    let mut v = serde_json::to_value(result).map_err(|e| e.to_string())?;
    v["freshness"] = serde_json::to_value(opened.freshness(paths.iter().map(String::as_str)))
        .map_err(|e| e.to_string())?;
    v["root"] = root.to_string_lossy().into();
    Ok(v)
}

/// `index impact`: impact v2 (WS-35) on the stored generation's graph segment, opened
/// for this call, with its freshness. Read-only.
pub fn impact(
    root: &Path,
    cfg: &IndexConfig,
    q: &impact::Query,
) -> Result<serde_json::Value, String> {
    let (root, path, conn) = open_read_only(root, cfg)?;
    if conn.is_none() {
        return Err(format!(
            "no index at {} (run `index build` first)",
            path.display()
        ));
    }
    drop(conn);
    let opened = reader::open_at(&root, &path, csr::GraphStorage::from_env())?;
    let result = impact::run(&*opened.snapshot, q, &opened.coverage().loss_counts)?;
    let paths: Vec<String> = result
        .defined_in
        .iter()
        .cloned()
        .chain(
            result
                .by_depth
                .iter()
                .flat_map(|t| t.items.iter().flatten().map(|i| i.path.clone())),
        )
        // every affected flow's entry, listed or past the cut, shaped the flow risk
        // threshold
        .chain(result.affected_flow_entry_paths.iter().cloned())
        .collect();
    let mut v = serde_json::to_value(result).map_err(|e| e.to_string())?;
    v["freshness"] = serde_json::to_value(opened.freshness(paths.iter().map(String::as_str)))
        .map_err(|e| e.to_string())?;
    v["command"] = "impact".into();
    v["root"] = root.to_string_lossy().into();
    Ok(v)
}

/// `index areas`: the functional areas of one stored generation (WS-38b, PAR-SYM-08) —
/// seeded deterministic communities at symbol granularity over the resolved
/// CALLS/EXTENDS/IMPLEMENTS projection. Read-only, like `impact`.
pub fn areas(root: &Path, cfg: &IndexConfig, seed: u64) -> Result<serde_json::Value, String> {
    let (root, path, conn) = open_read_only(root, cfg)?;
    if conn.is_none() {
        return Err(format!(
            "no index at {} (run `index build` first)",
            path.display()
        ));
    }
    drop(conn);
    let opened = reader::open_at(&root, &path, csr::GraphStorage::from_env())?;
    let result = areas::areas_for(&opened.snapshot, seed)?;
    // Every contributing path, not just the listed members: an area caps its member list at
    // MAX_MEMBERS, so freshness computed from the listed rows alone would miss a change in
    // a file that only omitted members live in, and `dirty_paths_touching_result` would
    // understate the staleness of the answer.
    let paths: Vec<String> = result
        .areas
        .iter()
        .flat_map(|a| {
            a.total_paths
                .iter()
                .cloned()
                .chain(a.members.iter().map(|m| m.path.clone()))
        })
        .collect();
    let mut v = serde_json::to_value(result).map_err(|e| e.to_string())?;
    v["freshness"] = serde_json::to_value(opened.freshness(paths.iter().map(String::as_str)))
        .map_err(|e| e.to_string())?;
    v["root"] = root.to_string_lossy().into();
    Ok(v)
}

/// Inspect one path using the indexer's current scan and ignore decisions.
pub fn path_status(
    root: &Path,
    cfg: &IndexConfig,
    path: &str,
) -> Result<serde_json::Value, String> {
    use std::path::Component;

    let rel = Path::new(path);
    if rel.as_os_str().is_empty()
        || rel.is_absolute()
        || rel
            .components()
            .any(|part| !matches!(part, Component::Normal(_)))
    {
        return Err("path must be a repository-relative file path".into());
    }
    let path = rel
        .components()
        .map(|part| part.as_os_str().to_string_lossy())
        .collect::<Vec<_>>()
        .join("/");
    let layout = scan::layout(root, cfg)?;
    let tracked = if layout.git_dir.is_some() {
        let pathspec = format!(":(literal){path}");
        let output = crate::indexcache::run_git_bounded(
            &layout.root,
            &["ls-files", "-z", "--", pathspec.as_str()],
            64 << 10,
            crate::indexcache::git_timeout(),
        )
        .map_err(|error| error.to_string())?;
        output
            .split(|byte| *byte == 0)
            .any(|entry| entry == path.as_bytes())
    } else {
        false
    };
    let scan = scan::scan(&layout, cfg)?;
    path_status_from_scan(&layout, cfg, &path, tracked, scan)
}

fn path_status_from_scan(
    layout: &Layout,
    cfg: &IndexConfig,
    path: &str,
    tracked: bool,
    scan: Scan,
) -> Result<serde_json::Value, String> {
    let path_loss = scan
        .beyond_sample
        .iter()
        .find(|(sample, _)| sample == path)
        .map(|(_, loss)| loss.clone());
    let ignored_by = if path_loss.as_deref() == Some("ignore_budget") {
        None
    } else {
        scan::ignored_by(layout, cfg, path, tracked)?
    };
    let candidate = scan
        .candidates
        .iter()
        .find(|candidate| candidate.path == path);
    let doc = scan.docs.iter().find(|doc| doc.path == path);
    let ignore_budget_exhausted = scan.beyond.get("ignore_budget").copied().unwrap_or(0) > 0
        && candidate.is_none()
        && doc.is_none()
        && path_loss.is_none();
    let (state, reason, indexed) = if let Some(rule) = &ignored_by {
        let reason = format!("{}:{}: {}", rule.file, rule.line, rule.pattern);
        let reason = if ignore_budget_exhausted {
            format!(
                "{reason} (the scan's ignore budget ran out; the indexer's own decision for this path was not retained)"
            )
        } else {
            reason
        };
        ("ignored", Some(reason), false)
    } else if let Some(candidate) = candidate {
        match candidate.loss {
            Some(loss) => ("not-indexed", Some(loss.to_string()), false),
            None => ("indexed", None, true),
        }
    } else if let Some(doc) = doc {
        match doc.loss {
            Some(loss) => ("not-indexed", Some(loss.to_string()), false),
            None => ("indexed", None, true),
        }
    } else if ignore_budget_exhausted {
        ("not-indexed", Some("ignore_budget".into()), false)
    } else if let Some(loss) = path_loss {
        ("not-indexed", Some(loss), false)
    } else if layout.git_dir.is_some() && !tracked {
        (
            "untracked",
            Some("not listed as a tracked or eligible untracked path".into()),
            false,
        )
    } else if !layout.root.join(path).is_file() {
        (
            "not-indexed",
            Some("path is not a regular file in the worktree".into()),
            false,
        )
    } else {
        (
            "not-indexed",
            Some("not eligible or outside the index envelope".into()),
            false,
        )
    };
    Ok(serde_json::json!({
        "command": "path-status",
        "path": path,
        "state": state,
        "indexed": indexed,
        "ignored": ignored_by.is_some(),
        "tracked": tracked,
        "reason": reason,
        "ignore_rule": ignored_by,
    }))
}

/// `index stats`: the stored index's identity, freshness inputs and coverage; with
/// `digest`, its content digest. Read-only: it never takes the writer lock and never
/// opens the store for writing.
pub fn stats(root: &Path, cfg: &IndexConfig, digest: bool) -> Result<serde_json::Value, String> {
    let (root, path, conn) = open_read_only(root, cfg)?;
    let Some(conn) = conn else {
        return Ok(serde_json::json!({
            "command": "stats",
            "exists": false,
            "root": root.to_string_lossy(),
            "index_path": path.to_string_lossy(),
            // no index answered: unknown counts, never zeros (WS-N20)
            "status": status::advisory(),
        }));
    };
    // One deferred read transaction: `meta::coverage` runs several statements over
    // `files`, `symbols`, `refs`, `imports`, `chunks` and `edges`, and an incremental
    // update commits them in batches under the dirty flag before it bumps `generation`
    // in its final transaction. Reading the generation and then the counts in autocommit
    // would mix two commits of an update that is still producing the next generation, and
    // would pair the payload's `incremental_in_progress` with a different commit than the
    // counts, so every read below — the rebuild check, the counts and the meta strings —
    // goes through this one pinned snapshot. A deferred transaction takes no lock until
    // its first read and this connection is read-only, so nothing is ever written.
    let tx = conn.unchecked_transaction().map_err(sql_err)?;
    let get = |k: &str| meta::get(&tx, k).ok().flatten().unwrap_or_default();
    let stored_retention =
        ContentRetention::parse(&get("content_retention")).unwrap_or(cfg.content_retention);
    let mut eff = cfg.clone();
    eff.content_retention = stored_retention;
    let rebuild_reason = full_rebuild_reason(&tx, &eff).map_err(sql_err)?;
    let coverage = meta::coverage(&tx, &eff).map_err(sql_err)?;
    let in_progress = meta::get(&tx, meta::DIRTY_FLAG)
        .map_err(sql_err)?
        .as_deref()
        == Some("1");
    let generation: Option<i64> = meta::get(&tx, "generation")
        .map_err(sql_err)?
        .and_then(|g| g.parse().ok());
    let db_bytes = fs::metadata(&path).map(|m| m.len()).unwrap_or(0);
    let fact_cache_entries: i64 = tx
        .query_row("SELECT count(*) FROM fact_cache", [], |r| r.get(0))
        .map_err(sql_err)?;
    let last_run = tx
        .query_row("SELECT value FROM meta WHERE key = 'last_run'", [], |r| {
            r.get::<_, String>(0)
        })
        .optional()
        .map_err(sql_err)?;
    let mut v = serde_json::json!({
        "command": "stats",
        "exists": true,
        "root": root.to_string_lossy(),
        "index_path": path.to_string_lossy(),
        "db_bytes": db_bytes,
        "repo_mode": get("repo_mode"),
        "last_commit": get("last_commit"),
        "generation": get("generation"),
        "schema_version": get("schema_version"),
        "schema_fingerprint": get("schema_fingerprint"),
        "analyzer_version": get("analyzer_version"),
        "analyzer_current": get("analyzer_version") == analyzer_version(),
        "content_retention": get("content_retention"),
        "incremental_in_progress": in_progress,
        "needs_full_rebuild": rebuild_reason,
        "fact_cache_entries": fact_cache_entries,
        "last_run": last_run
            .and_then(|s| serde_json::from_str::<serde_json::Value>(&s).ok())
            .unwrap_or(serde_json::Value::Null),
        "coverage": coverage,
        // one status payload (WS-N20). The counts come from `coverage`, read above in the
        // same pinned snapshot as `generation`, so the two describe one generation — the
        // current one, since a committed update bumps `generation` with its final
        // coverage write. While an update is in flight (`incremental_in_progress`) the
        // store already holds that update's batched rows but still names the PREVIOUS
        // generation, so no pair of counts and generation is truthful: the counts are
        // nulled, never reported as a mix.
        "status": status::payload(
            status::LIVE,
            generation,
            (!in_progress).then(|| reader::StatusCounts::of(&coverage)).as_ref(),
        ),
    });
    tx.commit().map_err(sql_err)?;
    if digest {
        // the FTS5 vocabulary table lives in the connection's temp schema, which a
        // read-only connection may create.
        let d = meta::content_digest(&conn).map_err(sql_err)?;
        v["content_digest"] = serde_json::Value::String(d);
    }
    Ok(v)
}

const USAGE: &str = "xmustard-core index <build|update|stats|path-status|impact|areas|flows|flow-index|scip-scan> <root> \
    [--path RELATIVE_PATH] [--scip FILE] [--content-retention full|symbol|none] [--max-file-size N] [--max-files N] \
    [--max-symbols N] [--max-total-bytes N] [--max-parse-bytes N] [--max-segmented-bytes N] [--index-dir DIR] \
    [--allow-non-git] [--include-untracked] [--no-cache] [--paths P ...] [--digest] \
    [--identity-key KEY [--identity-limitations N]] [--symbol NAME|QUALIFIED|UID|PATH] [--depth N] [--direction=D] \
    [--relation-types=A,B] [--min-confidence=C] [--include-tests=B] [--limit=N] [--offset=N] \
    [--summary-only=B] [--timeout-ms=N] [--order=path|score] [--seed=N] [--steps=N] [--time-ms=N]\n\
    index flows takes --limit; index areas takes --seed. Neither takes the other's. \
    index flow-index takes --steps and --time-ms. index scip-scan takes --scip.";

/// The repository identity a build or update was run for: its key and, when the
/// caller says, how many limitations it carried.
struct IdentityStamp {
    key: String,
    limitations: Option<usize>,
}

/// Record the identity a build or update was run for (`meta::IDENTITY_KEY` and
/// `meta::IDENTITY_LIMITATIONS`, removed when the caller gave no count), under the
/// writer lock; each written only when it changed.
fn stamp_identity(
    report: &IndexReport,
    id: &IdentityStamp,
    cfg: &IndexConfig,
) -> Result<(), String> {
    let db = Path::new(&report.index_path);
    let dir = db.parent().ok_or("index store has no directory")?;
    let _lock = lock(dir, cfg.index_dir.is_some())?;
    let conn = Connection::open(db).map_err(sql_err)?;
    schema::configure(&conn).map_err(sql_err)?;
    let count = id.limitations.map(|n| n.to_string());
    // one transaction: a reader never sees a new key beside the previous count
    let tx = conn.unchecked_transaction().map_err(sql_err)?;
    for (k, v) in [
        (meta::IDENTITY_KEY, Some(id.key.clone())),
        (meta::IDENTITY_LIMITATIONS, count),
    ] {
        let stored = meta::get(&tx, k).map_err(sql_err)?;
        match v {
            Some(v) if stored.as_deref() != Some(v.as_str()) => {
                meta::set(&tx, k, &v).map_err(sql_err)?
            }
            None if stored.is_some() => {
                tx.execute("DELETE FROM meta WHERE key = ?1", [k])
                    .map_err(sql_err)?;
            }
            _ => {}
        }
    }
    tx.commit().map_err(sql_err)
}

/// `xmustard-core index <build|update|stats> <root> [flags]`: the subcommand-table
/// handler. It returns its JSON or error as a value and never prints.
pub fn run(args: crate::dispatch::Args) -> crate::dispatch::CmdResult {
    use crate::dispatch::{CmdError, Output};

    let args: Vec<String> = args.collect();
    let (Some(sub), Some(root)) = (args.first(), args.get(1)) else {
        return Err(CmdError::usage(USAGE));
    };
    let root = PathBuf::from(root);
    let mut cfg =
        IndexConfig::load(&root).map_err(|e| CmdError::new(2, format!("index: config: {e}")))?;
    let mut paths: Option<Vec<String>> = None;
    let mut digest = false;
    let mut identity: Option<String> = None;
    let mut limitations: Option<usize> = None;
    let mut symbol: Option<String> = None;
    let mut path: Option<String> = None;
    let mut impact_flags: Vec<String> = Vec::new();
    let mut flow_limit = flows::MAX_CANDIDATES;
    let mut seed: u64 = areas::DEFAULT_SEED;
    // flow-index: the stored flows build (C-FLOWS); the bounds are for tests
    let mut flow_budget = flows::BuildBudget::DEFAULT;
    // scip-scan: the .scip file to decode (I-SCIPWIRE)
    let mut scip_file: Option<PathBuf> = None;
    let mut i = 2;
    while i < args.len() {
        let a = args[i].as_str();
        i += match a {
            "--paths" => {
                let list: Vec<String> = args[i + 1..]
                    .iter()
                    .take_while(|p| !p.starts_with("--"))
                    .cloned()
                    .collect();
                let taken = list.len();
                paths = Some(list);
                1 + taken
            }
            "--digest" => {
                digest = true;
                1
            }
            "--identity-key" => {
                identity = args.get(i + 1).cloned();
                2
            }
            "--identity-limitations" if identity.is_none() => {
                return Err(CmdError::new(
                    2,
                    "index: --identity-limitations needs --identity-key before it",
                ));
            }
            "--identity-limitations" => {
                let n = args
                    .get(i + 1)
                    .and_then(|n| n.parse().ok())
                    .ok_or_else(|| {
                        CmdError::new(2, "index: --identity-limitations needs a count")
                    })?;
                limitations = Some(n);
                2
            }
            "--symbol" => {
                symbol = args.get(i + 1).cloned();
                2
            }
            "--scip" if sub == "scip-scan" => {
                scip_file = args.get(i + 1).map(PathBuf::from);
                2
            }
            "--path" if sub == "path-status" => {
                path = args.get(i + 1).cloned();
                2
            }
            "--depth" => {
                let d = args
                    .get(i + 1)
                    .ok_or_else(|| CmdError::new(2, "index: --depth needs a number"))?;
                impact_flags.push(format!("--max-depth={d}"));
                2
            }
            // flows' seed cap: PAR-SYM-09's top 200, lowered by a caller that wants a
            // shorter answer. Parsed here so a non-numeric value is refused before any
            // work, and bounded so `--limit=0` cannot turn the answer into nothing.
            a if sub.as_str() == "flows" && a.starts_with("--limit=") => {
                let n = impact::bounded(&a["--limit=".len()..], 1, flows::MAX_CANDIDATES as u64)
                    .map_err(|e| CmdError::new(2, format!("index flows: --limit {e}")))?;
                flow_limit = n as usize;
                1
            }
            // areas' seed: the one arbitrary choice in the propagation, so a caller can
            // vary it; parsed here so a non-numeric value is refused before any work.
            a if sub.as_str() == "areas" && a.starts_with("--seed=") => {
                seed = a["--seed=".len()..]
                    .parse()
                    .map_err(|_| CmdError::new(2, "index areas: --seed needs a number"))?;
                1
            }
            a if sub.as_str() == "flow-index" && a.starts_with("--steps=") => {
                flow_budget.steps = a["--steps=".len()..]
                    .parse()
                    .map_err(|_| CmdError::new(2, "index flow-index: --steps needs a number"))?;
                1
            }
            a if sub.as_str() == "flow-index" && a.starts_with("--time-ms=") => {
                let ms: u64 = a["--time-ms=".len()..]
                    .parse()
                    .map_err(|_| CmdError::new(2, "index flow-index: --time-ms needs a number"))?;
                flow_budget.time = Some(std::time::Duration::from_millis(ms));
                1
            }
            // impact v2's `--name=value` flags (validated by impact::Query)
            _ if sub.as_str() == "impact" && a.starts_with("--") && a.contains('=') => {
                impact_flags.push(a.to_string());
                1
            }
            _ if cfg.apply_switch(a) => 1,
            _ => match cfg.apply_flag(a, args.get(i + 1).map(String::as_str)) {
                Ok(true) => 2,
                Ok(false) => {
                    return Err(CmdError::new(
                        2,
                        format!("index: unknown flag {a}\nusage: {USAGE}"),
                    ));
                }
                Err(e) => return Err(CmdError::new(2, format!("index: {e}"))),
            },
        };
    }
    let to_value = |r: Result<IndexReport, String>| {
        r.and_then(|r| serde_json::to_value(r).map_err(|e| e.to_string()))
    };
    let stamp = identity.map(|key| IdentityStamp { key, limitations });
    let stamped = |r: Result<IndexReport, String>| match &stamp {
        Some(id) => r.and_then(|r| stamp_identity(&r, id, &cfg).map(|()| r)),
        None => r,
    };
    let out = match sub.as_str() {
        "build" => to_value(stamped(build(&root, &cfg))),
        "update" => to_value(stamped(update(&root, &cfg, paths.as_deref()))),
        "stats" => stats(&root, &cfg, digest),
        "path-status" => {
            let Some(path) = path.as_deref() else {
                return Err(CmdError::usage(USAGE));
            };
            path_status(&root, &cfg, path)
        }
        "impact" => {
            let Some(sym) = symbol.as_deref() else {
                return Err(CmdError::usage(USAGE));
            };
            let mut q = impact::Query::new(sym);
            q.apply_flags(impact_flags)
                .map_err(|e| CmdError::new(2, format!("index impact: {e}")))?;
            impact(&root, &cfg, &q)
        }
        "areas" => areas(&root, &cfg, seed),
        "flows" => flows(&root, &cfg, flow_limit),
        "flow-index" => flow_index(&root, &cfg, flow_budget),
        "scip-scan" => {
            let Some(file) = scip_file.as_deref() else {
                return Err(CmdError::usage(USAGE));
            };
            scip::scan(&root, file, cfg.max_file_size)
        }
        _ => return Err(CmdError::usage(USAGE)),
    };
    out.map(|v| Output::Json(v.to_string()))
        .map_err(|e| CmdError::failed(format!("index {sub} failed: {e}")))
}

#[cfg(test)]
mod tests {
    use super::*;

    // The windowed facts of a file are live only while this run's bounds parse it in
    // windows: with segmentation off (the default) an earlier opt-in run's `:seg` entry is
    // collected like any other unused one, its `:ts` and `:lex` neighbours kept.
    #[test]
    fn windowed_facts_are_live_only_under_bounds_that_segment_the_file() {
        let conn = Connection::open_in_memory().unwrap();
        schema::create(&conn).unwrap();
        conn.execute(
            "INSERT INTO files(id, path, lang, role, size, mtime_ns, stat_key, content_hash,
                               parse_status, flags, symbol_count, line_count, fact_symbols)
             VALUES(1, 'big.go', 'go', 'source', 200000, 0, '', 'h', 'tree_sitter', 0, 0, 0, 0)",
            [],
        )
        .unwrap();
        let fill = |conn: &Connection| {
            conn.execute("DELETE FROM fact_cache", []).unwrap();
            for key in ["h:go:ts", "h:go:lex", "h:go:seg65536"] {
                conn.execute(
                    "INSERT INTO fact_cache(content_key, facts, last_used) VALUES(?1, x'', 0)",
                    [key],
                )
                .unwrap();
            }
            // newer unused entries, so the most-recently-used floor keeps none of the three
            for i in 0..FACT_CACHE_KEEP_MIN {
                conn.execute(
                    "INSERT INTO fact_cache(content_key, facts, last_used) VALUES(?1, x'', 1)",
                    [format!("other{i}:go:ts")],
                )
                .unwrap();
            }
        };
        let left = |conn: &Connection| -> Vec<String> {
            let mut st = conn
                .prepare(
                    "SELECT content_key FROM fact_cache WHERE content_key LIKE 'h:%' ORDER BY 1",
                )
                .unwrap();
            st.query_map([], |r| r.get(0))
                .unwrap()
                .collect::<rusqlite::Result<_>>()
                .unwrap()
        };
        fill(&conn);
        gc_fact_cache(&conn, extract::ParseBounds::segmented()).unwrap();
        assert_eq!(left(&conn), ["h:go:lex", "h:go:seg65536", "h:go:ts"]);
        fill(&conn);
        gc_fact_cache(&conn, extract::ParseBounds::default()).unwrap();
        assert_eq!(left(&conn), ["h:go:lex", "h:go:ts"]);
    }

    #[test]
    fn undecided_paths_beyond_the_sample_report_ignore_budget() {
        use std::process::Command;

        let root = tempfile::TempDir::new().unwrap();
        let count = meta::MAX_LOSS_ENTRIES + 1;
        let target = format!("z{:03}.ts", count - 1);
        for i in 0..count {
            fs::write(
                root.path().join(format!("z{i:03}.ts")),
                "export const value = 1;\n",
            )
            .unwrap();
        }
        fs::write(
            root.path().join("zz-ignore.ts"),
            "export const ignored = 1;\n",
        )
        .unwrap();
        fs::write(root.path().join(".xmustardignore"), "zz-ignore.ts\n").unwrap();
        for args in [["init", "-q"], ["add", "-A"]] {
            let out = Command::new("git")
                .arg("-C")
                .arg(root.path())
                .args(args)
                .output()
                .unwrap();
            assert!(
                out.status.success(),
                "git {args:?}: {}",
                String::from_utf8_lossy(&out.stderr)
            );
        }
        let cfg = IndexConfig::default();
        let layout = scan::layout(root.path(), &cfg).unwrap();
        let scan = scan::scan_with_ignore_budget(&layout, &cfg, 0, 0).unwrap();
        assert!(scan.beyond.get("ignore_budget").copied().unwrap_or(0) > 0);
        assert!(!scan.beyond_sample.iter().any(|(path, _)| path == &target));

        let status = path_status_from_scan(&layout, &cfg, &target, true, scan).unwrap();
        assert_eq!(status["state"], "not-indexed", "{status}");
        assert_eq!(status["reason"], "ignore_budget", "{status}");
        assert_eq!(status["indexed"], false, "{status}");

        let scan = scan::scan_with_ignore_budget(&layout, &cfg, 0, 0).unwrap();
        assert!(
            !scan
                .beyond_sample
                .iter()
                .any(|(path, _)| path == "zz-ignore.ts")
        );
        let ignored = path_status_from_scan(&layout, &cfg, "zz-ignore.ts", true, scan).unwrap();
        assert_eq!(ignored["state"], "ignored", "{ignored}");
        assert!(ignored["reason"]
            .as_str()
            .unwrap()
            .contains("the scan's ignore budget ran out; the indexer's own decision for this path was not retained"));
    }

    #[test]
    fn a_stat_key_inside_fat_timestamp_granularity_is_racy() {
        let started = 1_000_000_000_000_000_000i64;
        let key = |mtime_ns: i64| {
            stat_key_for(
                &scan::StatKey {
                    size: 1,
                    mtime_ns,
                    ..Default::default()
                },
                started,
            )
        };
        // FAT stores even seconds: a file written at an even second and scanned 1.2 s
        // later can be rewritten at +1.3 s without its mtime changing.
        assert!(key(started - 1_200_000_000).starts_with(RACY_PREFIX));
        assert!(key(started - 2_000_000_000).starts_with(RACY_PREFIX));
        assert!(key(started + 5_000_000_000).starts_with(RACY_PREFIX));
        assert!(!key(started - 3_500_000_000).starts_with(RACY_PREFIX));
    }
}
