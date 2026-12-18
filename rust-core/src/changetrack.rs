//! Change tracking (gitnexus-style): per-file content hashing, a repo
//! fingerprint (head SHA + remote + content hash), a durable index baseline,
//! stale-index + sibling-clone drift detection, changed-since computation, and
//! dirty *symbols* (not just dirty files). This is the honesty layer the
//! semantic index keys off of — it refuses to give stale answers silently.
//!
//! One identity scheme (PAR-FRESH-01). Drift and the working changes read the
//! repository state `indexcache::repo_state` observes: the source identity (HEAD,
//! `git status`, and the SHA-256 of each dirty or untracked file through its stat
//! cache) with its status entries. While HEAD equals the baseline's, drift compares
//! only the paths `git status` lists (and those an explicit baseline took in) with the
//! baseline's hashes, so an unchanged tree hashes no file; inside `serve`, a watched
//! root's state is reused while the watcher saw no change, with no Git spawn at all.
//! The per-file map over every tracked file (through the stat cache in the Git dir)
//! is kept for a HEAD move, a root below its worktree's top level and a baseline that
//! does not say what it took in; `drift_checked` reports which path ran and what it
//! read.
//!
//! Per-call work is bounded (PAR-RT-11). A change set lists at most
//! `ChangeBounds::listed_files` files and `symbols` dirty symbols, still counting every
//! one, and reads at most `symbol_files` changed source files, each once whatever its
//! symbol count; `truncation` says what was cut. A count it could not determine (a
//! failed Git listing, changed source files left unread, no baseline to compare
//! signatures against) is null and named in `unknown`, never 0.
//!
//! One change model (C-HUNKGROUND). Dirty symbols come from the changeset of the code
//! index (`index::changeset`): both sides of each changed source file parsed by the
//! index's extractor (symbols and signatures only: no complexity metrics or chunks), a
//! side already parsed by an earlier pass read from the workspace's side-facts cache
//! (`side_cache`), and only the innermost symbols a `-U0` hunk touches, each with its
//! change class (`added`, `removed`, `cosmetic`, `body`, `signature`, `moved`) and the
//! index's kind labels (`Function`, `Method`, `Struct`, ...). The changed files are the
//! ones this module already observes (Git's status entries, or the baseline's hash map);
//! the old sides stream, one blob at a time, through a single `git cat-file --batch`
//! and each new side is read from the working tree, and the hunks between them are
//! computed in process ([`crate::linediff`]), so no Git child loads the index (WS-RT18).
//! The working changes compare HEAD with the working tree, contract breaks included
//! (but see [`DirtySymbol::contract_break`] on an explicit baseline's paths), so a
//! signature committed since an older automatic baseline is not a working change.
//! Changed-since an automatic baseline compares the
//! baseline's commit with the working tree, since an automatic baseline is that commit's
//! content.
//! An explicit (admin) baseline, one without a commit, or one whose commit the
//! repository no longer has (rebased away, garbage-collected) has no commit holding its
//! content: changed-since then falls back to the file-granular pass, every symbol of
//! each changed file compared with the baseline's stored signatures, and says so with
//! `granularity: file` and `granularity_cause`. A changed file whose hunks touch no
//! symbol (an import-only or top-level edit) lists every symbol, an untracked file is
//! whole too, and a modified file past a diff bound (a side past 1 MiB, more than 2000
//! hunks) lists every symbol whose text changed; `whole_files` names them with the
//! cause. Removed and added symbols are matched into moves across the whole diff, among
//! at most twice the listing cap of them; past that the rest are listed unmatched and,
//! when a move could have paired them, the dirty-symbol total says it is partial.
//!
//! Contract breaks come only from the extractor's `signature_hash` (the normalized
//! parameter and return text): a `signature` class, or a stored hash that differs.
//! Baselines store that hash per (path, qualified name, kind, arity, ordinal)
//! ([`SIGNATURE_FORMAT`]); a baseline written before stores declaration text instead,
//! and a comparison that needs it reads unknown with the cause `signature format v1`.
//! An explicit baseline that took in uncommitted paths is compared on those paths with
//! its stored hashes, so the changes it accepted are not reported as breaks.
//!
//! Ideas, no code: mapping a diff's hunks onto the innermost symbols they overlap
//! (code-review-graph) and the whole-file fallback for a file whose hunks touch no
//! symbol (codebase-memory-mcp); see NOTICE.

use chrono::{SecondsFormat, Utc};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::cell::Cell;
use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;

use crate::gitdiff::{self, Change};
use crate::index::changeset::{self, Class, Entry, SideFacts, Sides};
use crate::index::config::IndexConfig;
use crate::index::facts::SymbolFact;
use crate::index::lang::Lang;
use crate::repomap;
use crate::symbolgraph::{MAX_REPO_FILE_BYTES, SourceReadFailure, read_source_beneath};

mod side_cache;
use side_cache::SideCache;
pub use side_cache::sides_parsed_on_this_thread;

fn now() -> String {
    Utc::now().to_rfc3339_opts(SecondsFormat::Secs, true)
}

fn git(root: &Path, args: &[&str]) -> Option<String> {
    crate::indexcache::note_git_spawn();
    let out = Command::new("git")
        .arg("-C")
        .arg(root)
        .args(args)
        .output()
        .ok()?;
    if !out.status.success() {
        return None;
    }
    let text = String::from_utf8_lossy(&out.stdout).trim().to_string();
    if text.is_empty() { None } else { Some(text) }
}

/// A result field that could not be determined, and why. It stands in for a count
/// that would otherwise read as 0.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct Unknown {
    pub field: String,
    pub reason: String,
}

impl Unknown {
    fn new(field: &str, reason: impl Into<String>) -> Self {
        Unknown {
            field: field.to_string(),
            reason: reason.into(),
        }
    }
}

/// The tracked paths under `root`, from the index (`ls-files` order, an unmerged path
/// once per stage) as `XMUSTARD_GIT_INDEX_READER` picks the source (WS-RT18). A
/// failure (not a repository, an index the reader refuses, git missing) is an error,
/// never an empty listing. Paths that are not UTF-8 are skipped.
fn tracked_files(root: &Path) -> Result<Vec<String>, String> {
    let mut paths = Vec::new();
    let setting = crate::gitindex::Setting::from_env();
    crate::gitindex::list_using(
        root,
        setting,
        crate::gitindex::Listing::Tracked,
        &mut |p, _| {
            if let Ok(p) = std::str::from_utf8(p) {
                paths.push(p.to_string());
            }
        },
    )
    .map_err(|e| e.to_string())?;
    Ok(paths)
}

/// The uncommitted paths of the worktree as (status code, path), untrimmed: the source
/// identity's listing (tracked changes, each untracked path, submodules compared with
/// `--ignore-submodules=none`), so change tracking and the identity count the same
/// paths (PAR-FRESH-01). The count adds the untracked paths keyed past the identity's
/// bound.
fn dirty_paths(root: &Path) -> Result<(Vec<(String, String)>, usize), String> {
    let (state, _) = crate::indexcache::repo_state(root);
    if let Some(e) = observation_error(&state) {
        return Err(e);
    }
    let listed: Vec<(String, String)> = state
        .status
        .iter()
        .filter(|e| e.xy[0] != b'!')
        .map(|e| {
            (
                String::from_utf8_lossy(&e.xy).trim().to_string(),
                String::from_utf8_lossy(&e.path).into_owned(),
            )
        })
        .collect();
    let count = listed.len() + state.identity.untracked_beyond;
    Ok((listed, count))
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RepoFingerprint {
    pub root: String,
    pub head_sha: Option<String>,
    pub branch: Option<String>,
    pub remote_url: Option<String>,
    pub tracked_file_count: usize,
    pub content_hash: String,
    pub dirty: bool,
    pub dirty_path_count: usize,
    pub generated_at: String,
}

/// Build the file-hash map (path -> sha256) over tracked files. Files are hashed through
/// the no-follow, bounded, regular-file-checked opener; unchanged ones come from the
/// stat cache in the Git dir, so only new, edited or racy files are read.
fn file_hash_map(root: &Path) -> Result<BTreeMap<String, String>, String> {
    file_hash_map_counted(root).map(|(map, _)| map)
}

fn file_hash_map_counted(
    root: &Path,
) -> Result<(BTreeMap<String, String>, crate::hashcache::HashPass), String> {
    // resolve the cache location (one `git rev-parse`) while `git ls-files` runs.
    let call = crate::passcount::current();
    let (rels, cache) = std::thread::scope(|s| {
        let cache =
            s.spawn(|| crate::passcount::within(call, || crate::hashcache::cache_file(root)));
        (tracked_files(root), cache.join().ok().flatten())
    });
    Ok(crate::hashcache::hash_files(root, rels?, cache.as_deref()))
}

fn content_hash_of(map: &BTreeMap<String, String>) -> String {
    let mut hasher = Sha256::new();
    for (path, hash) in map {
        hasher.update(path.as_bytes());
        hasher.update([0u8]);
        hasher.update(hash.as_bytes());
        hasher.update([b'\n']);
    }
    format!("{:x}", hasher.finalize())
}

fn fingerprint_of(
    root: &Path,
    head_sha: Option<String>,
    map: &BTreeMap<String, String>,
    dirty_path_count: usize,
) -> RepoFingerprint {
    RepoFingerprint {
        root: root.display().to_string(),
        head_sha,
        branch: git(root, &["rev-parse", "--abbrev-ref", "HEAD"]),
        remote_url: git(root, &["remote", "get-url", "origin"]),
        tracked_file_count: map.len(),
        content_hash: content_hash_of(map),
        dirty: dirty_path_count > 0,
        dirty_path_count,
        generated_at: now(),
    }
}

/// Compute the current repo fingerprint. A worktree Git cannot list is an error, not
/// the fingerprint of an empty repository.
pub fn compute_fingerprint(root: &Path) -> Result<RepoFingerprint, String> {
    let map = file_hash_map(root)?;
    let (_, dirty) = dirty_paths(root)?;
    let head = git(root, &["rev-parse", "HEAD"]);
    Ok(fingerprint_of(root, head, &map, dirty))
}

/// A tracked path whose index or worktree content differs from HEAD, and HEAD's entry
/// for it: its mode (`000000` when HEAD has no such path) and blob.
struct HeadEntry {
    path: String,
    mode: String,
    oid: String,
}

impl HeadEntry {
    /// HEAD holds a regular file here, not nothing, a symlink or a submodule.
    fn is_regular(&self) -> bool {
        matches!(self.mode.as_str(), "100644" | "100755")
    }
}

/// The tracked paths under `root` with uncommitted changes against commit `head`
/// (`git diff <head> --raw`, a rename split into a deletion and an addition), relative
/// to `root`, from the source `XMUSTARD_GIT_INDEX_READER` picks (WS-RT18). Without a
/// commit every tracked path in `tracked` is uncommitted. A path that is not UTF-8 is
/// skipped, as the tracked listing skips it.
fn changed_from_head(
    root: &Path,
    head: Option<&str>,
    tracked: &BTreeMap<String, String>,
) -> Result<Vec<HeadEntry>, String> {
    let all = || {
        tracked
            .keys()
            .map(|path| HeadEntry {
                path: path.clone(),
                mode: "000000".into(),
                oid: String::new(),
            })
            .collect()
    };
    if head.is_none() {
        return Ok(all());
    }
    let setting = crate::gitindex::Setting::from_env();
    let changes = crate::gitindex::head_changes_using(root, setting).map_err(|e| e.to_string())?;
    let Some(changes) = changes else {
        return Ok(all());
    };
    Ok(changes
        .into_iter()
        .filter_map(|c| {
            Some(HeadEntry {
                path: String::from_utf8(c.path).ok()?,
                mode: format!("{:06o}", c.mode),
                oid: c.oid.map(|o| o.hex()).unwrap_or_default(),
            })
        })
        .collect())
}

/// One `git cat-file` pass over `oids`: `--batch-check` reports each object's size,
/// `--batch` its bytes too, in request order. An object that is missing or not a blob
/// fails the pass.
fn cat_file_blobs(
    root: &Path,
    mode: &str,
    oids: &[&str],
    max_bytes: usize,
) -> Result<Vec<(u64, Vec<u8>)>, String> {
    let input: Vec<u8> = oids.iter().flat_map(|o| o.bytes().chain([b'\n'])).collect();
    let out = crate::indexcache::run_git_bounded_input(
        root,
        &["cat-file", mode],
        input,
        max_bytes,
        crate::indexcache::git_timeout(),
    )
    .map_err(|e| format!("git cat-file: {e}"))?;
    let with_bytes = mode == "--batch";
    let mut rest = out.as_slice();
    let mut blobs = Vec::with_capacity(oids.len());
    for oid in oids {
        let truncated = || format!("git cat-file: output ends before {oid}");
        let nl = rest
            .iter()
            .position(|b| *b == b'\n')
            .ok_or_else(truncated)?;
        let header = String::from_utf8_lossy(&rest[..nl]).into_owned();
        rest = &rest[nl + 1..];
        let size = match header.split(' ').collect::<Vec<_>>()[..] {
            [_, "blob", size] => size.parse::<u64>().ok(),
            _ => None,
        }
        .ok_or_else(|| format!("git cat-file: HEAD blob {oid} unreadable: {header}"))?;
        let mut body = Vec::new();
        if with_bytes {
            let n = usize::try_from(size).map_err(|_| truncated())?;
            body = rest.get(..n).ok_or_else(truncated)?.to_vec();
            rest = rest.get(n + 1..).ok_or_else(truncated)?; // the blob's trailing LF
        }
        blobs.push((size, body));
    }
    Ok(blobs)
}

/// The most HEAD content read in one `git cat-file --batch`; one blob always fits.
const BLOB_BATCH_BYTES: u64 = MAX_REPO_FILE_BYTES;

/// Room per object for its `--batch` header and trailing LF.
const CAT_FILE_RECORD_BYTES: usize = 128;

/// HEAD's content of `entries` (regular files), handed to `each` batch by batch. Sizes
/// come first, so a blob past `MAX_REPO_FILE_BYTES` is never read: hashing leaves such
/// a file out of the baseline too.
fn for_each_head_blob(
    root: &Path,
    entries: Vec<&HeadEntry>,
    mut each: impl FnMut(&HeadEntry, Vec<u8>),
) -> Result<(), String> {
    if entries.is_empty() {
        return Ok(());
    }
    let oids: Vec<&str> = entries.iter().map(|e| e.oid.as_str()).collect();
    let sizes = cat_file_blobs(
        root,
        "--batch-check",
        &oids,
        CAT_FILE_RECORD_BYTES * oids.len(),
    )?;
    let wanted: Vec<(&HeadEntry, u64)> = entries
        .into_iter()
        .zip(sizes)
        .map(|(e, (size, _))| (e, size))
        .filter(|(_, size)| *size <= MAX_REPO_FILE_BYTES)
        .collect();
    let mut start = 0;
    while start < wanted.len() {
        let (mut end, mut total) = (start, 0u64);
        while end < wanted.len() && (end == start || total + wanted[end].1 <= BLOB_BATCH_BYTES) {
            total += wanted[end].1;
            end += 1;
        }
        let batch = &wanted[start..end];
        let oids: Vec<&str> = batch.iter().map(|(e, _)| e.oid.as_str()).collect();
        let cap = usize::try_from(total)
            .unwrap_or(usize::MAX)
            .saturating_add(CAT_FILE_RECORD_BYTES * batch.len());
        let blobs = cat_file_blobs(root, "--batch", &oids, cap)?;
        for ((entry, _), (_, bytes)) in batch.iter().zip(blobs) {
            each(entry, bytes);
        }
        start = end;
    }
    Ok(())
}

/// Why an index baseline was built (PAR-FRESH-06). Only `Admin` is an explicit request
/// (POST /index, which needs the indexer or admin role); the others are automatic.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum BaselineReason {
    /// The workspace was registered.
    Registration,
    /// The first ground found no baseline.
    FirstGround,
    /// HEAD moved while the worktree was clean.
    HeadChanged,
    /// An explicit rebaseline; also every baseline written before reasons were recorded,
    /// when POST /index was the only writer.
    #[default]
    Admin,
}

impl BaselineReason {
    pub const ALL: [BaselineReason; 4] = [
        BaselineReason::Registration,
        BaselineReason::FirstGround,
        BaselineReason::HeadChanged,
        BaselineReason::Admin,
    ];

    pub fn as_str(self) -> &'static str {
        match self {
            BaselineReason::Registration => "registration",
            BaselineReason::FirstGround => "first_ground",
            BaselineReason::HeadChanged => "head_changed",
            BaselineReason::Admin => "admin",
        }
    }

    pub fn parse(s: &str) -> Option<Self> {
        Self::ALL.into_iter().find(|r| r.as_str() == s)
    }

    /// Whether the baseline was built without an explicit request.
    pub fn auto(self) -> bool {
        self != BaselineReason::Admin
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct IndexBaseline {
    pub workspace_id: String,
    /// The fingerprint of the baseline's content. Its `dirty` and `dirty_path_count`
    /// count the tracked paths whose uncommitted content the baseline took in: only an
    /// explicit rebaseline takes the worktree as it is (see `build_baseline`). A
    /// baseline written before that counted every uncommitted path, untracked included.
    pub fingerprint: RepoFingerprint,
    pub file_hashes: BTreeMap<String, String>,
    /// Per-symbol signatures captured at index time. In format 2 ([`SIGNATURE_FORMAT`])
    /// each symbol with a `signature_hash` is keyed by `path \x1f qualified name \x1f
    /// kind \x1f arity \x1f ordinal` (see [`signature_key`]) and holds that hash; format
    /// 1 keyed declaration text by `path \x1f scope \x1f symbol`. Comparing a current
    /// hash with this detects a contract break where no commit holds the baseline's
    /// content. `serde(default)` so pre-R2 baselines still load.
    #[serde(default)]
    pub signatures: BTreeMap<String, String>,
    /// The format of `signatures`: 1 (declaration text) in baselines written before
    /// C-HUNKGROUND, which carry no such field.
    #[serde(default = "signature_format_v1")]
    pub signature_format: u32,
    /// Why this baseline was built; baselines written before WS-22 read as `admin`.
    #[serde(default)]
    pub reason: BaselineReason,
    /// Tracked paths with uncommitted changes that an automatic baseline took as HEAD
    /// has them (their content, or their absence).
    #[serde(default)]
    pub from_head: usize,
    /// The tracked paths whose uncommitted content the baseline took in (only an
    /// explicit rebaseline takes any). None in baselines written before WS-15: drift
    /// then compares every tracked file when the baseline is dirty.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub taken_in: Option<Vec<String>>,
    pub indexed_at: String,
}

/// What `changetrack index` reports: the new baseline's identity, not its per-file maps
/// (those grow with the repository and stay in the baseline file).
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct BaselineSummary {
    pub workspace_id: String,
    pub head: Option<String>,
    pub branch: Option<String>,
    pub indexed_at: String,
    pub auto: bool,
    pub reason: BaselineReason,
    /// The baseline took in uncommitted changes to tracked files: an explicit rebaseline
    /// of a dirty worktree. Contract breaks in those changes are not reported against it.
    pub dirty: bool,
    /// Tracked paths with uncommitted changes that the baseline took as HEAD has them.
    pub from_head: usize,
    pub tracked_files: usize,
    pub signatures: usize,
    /// Whether a baseline file existed before this build, its HEAD, and why it could not
    /// be read when it could not.
    pub replaced: bool,
    pub previous_head: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub previous_error: Option<String>,
}

impl From<&IndexBaseline> for BaselineSummary {
    fn from(b: &IndexBaseline) -> Self {
        BaselineSummary {
            workspace_id: b.workspace_id.clone(),
            head: b.fingerprint.head_sha.clone(),
            branch: b.fingerprint.branch.clone(),
            indexed_at: b.indexed_at.clone(),
            auto: b.reason.auto(),
            reason: b.reason,
            dirty: b.fingerprint.dirty,
            from_head: b.from_head,
            tracked_files: b.file_hashes.len(),
            signatures: b.signatures.len(),
            replaced: false,
            previous_head: None,
            previous_error: None,
        }
    }
}

/// The format of [`IndexBaseline::signatures`] this build writes: each symbol's
/// `signature_hash`, keyed by [`signature_key`].
pub const SIGNATURE_FORMAT: u32 = 2;

fn signature_format_v1() -> u32 {
    1
}

/// Why a stored format 1 signature map cannot be compared with signature hashes.
const SIGNATURE_V1: &str = "signature format v1: the baseline stores declaration text, \
     not signature hashes, so its contracts cannot be compared; a rebaseline stores them";

/// Stable key for a symbol's signature across re-indexes: path, qualified name, kind,
/// arity and the ordinal among the file's symbols with those four (overloads). Line
/// numbers are excluded: they shift when code above changes.
fn signature_key(path: &str, s: &SymbolFact, ordinal: usize) -> String {
    let arity = s.arity.map(|a| a.to_string()).unwrap_or_default();
    format!(
        "{path}\u{1f}{}\u{1f}{}\u{1f}{arity}\u{1f}{ordinal}",
        s.qualified_name, s.kind
    )
}

/// The signature-map entries of one file's symbols: each with a signature hash (the
/// extractor gives one to callables and impl headers).
fn signature_entries(path: &str, symbols: &[SymbolFact]) -> Vec<(String, String)> {
    let mut seen: HashMap<(&str, &str, Option<u32>), usize> = HashMap::new();
    symbols
        .iter()
        .filter(|s| !s.signature_hash.is_empty())
        .map(|s| {
            let n = seen
                .entry((s.qualified_name.as_str(), s.kind.as_str(), s.arity))
                .or_insert(0);
            let key = signature_key(path, s, *n);
            *n += 1;
            (key, s.signature_hash.clone())
        })
        .collect()
}

/// The stored symbols of `path` in a format 2 signature map, as symbol facts that carry
/// only what pairing reads (qualified name, kind, arity, signature hash), in key and
/// ordinal order.
fn stored_symbols(sigs: &BTreeMap<String, String>, path: &str) -> Vec<SymbolFact> {
    let prefix = format!("{path}\u{1f}");
    let mut rows: Vec<(String, String, Option<u32>, usize, String)> = sigs
        .range(prefix.clone()..)
        .take_while(|(k, _)| k.starts_with(&prefix))
        .filter_map(|(k, hash)| {
            let mut parts = k[prefix.len()..].split('\u{1f}');
            let (q, kind, arity, ord) =
                (parts.next()?, parts.next()?, parts.next()?, parts.next()?);
            if parts.next().is_some() {
                return None; // a longer path that shares this one's prefix
            }
            let arity = match arity {
                "" => None,
                a => Some(a.parse().ok()?),
            };
            Some((
                q.into(),
                kind.into(),
                arity,
                ord.parse().ok()?,
                hash.clone(),
            ))
        })
        .collect();
    rows.sort();
    rows.into_iter()
        .map(
            |(qualified_name, kind, arity, _, signature_hash)| SymbolFact {
                name: qualified_name
                    .rsplit('.')
                    .next()
                    .unwrap_or_default()
                    .to_string(),
                qualified_name,
                kind,
                container: None,
                arity,
                start_byte: 0,
                end_byte: 0,
                start_line: 0,
                end_line: 0,
                name_line: 0,
                name_col: 0,
                signature_hash,
                exported: false,
                depth: 0,
                local: false,
                uid_suffix: String::new(),
                metrics: 0,
                test: 0,
            },
        )
        .collect()
}

/// A concise description of a signature change: the parameter count when it moved,
/// else that the parameter or return types changed (the hash covers both).
fn signature_change(old_arity: Option<u32>, new_arity: Option<u32>) -> String {
    match (old_arity, new_arity) {
        (Some(o), Some(n)) if o != n => format!("params {o}→{n}"),
        _ => "parameter or return types changed".to_string(),
    }
}

/// Against a format 2 signature map: for each of `symbols` (one file's current
/// symbols), the signature change when its stored partner's hash differs. Partners are
/// paired as the changeset pairs a file's two sides (`changeset::pair`).
fn stored_breaks(
    sigs: &BTreeMap<String, String>,
    path: &str,
    symbols: &[SymbolFact],
) -> Vec<Option<String>> {
    let old = stored_symbols(sigs, path);
    let mut out = vec![None; symbols.len()];
    for (o, n) in changeset::pair(&old, symbols) {
        if let (Some(o), Some(n)) = (o, n) {
            let (so, sn) = (&old[o], &symbols[n]);
            if !sn.signature_hash.is_empty() && so.signature_hash != sn.signature_hash {
                out[n] = Some(signature_change(so.arity, sn.arity));
            }
        }
    }
    out
}

thread_local! {
    static SOURCE_READS: Cell<u64> = const { Cell::new(0) };
}

/// How many changed or baselined source files this thread has read for symbols and
/// signatures: from the worktree, from HEAD (an automatic baseline's uncommitted
/// paths), or both sides of a diff at once (a hunk pass reads a file's sides together
/// and counts it once). A pass reads each file at most once, whatever its symbol count
/// (PAR-RT-11); tests hold it to that.
pub fn source_reads_on_this_thread() -> u64 {
    SOURCE_READS.with(Cell::get)
}

fn note_source_reads(n: usize) {
    SOURCE_READS.with(|c| c.set(c.get() + n as u64));
}

/// Why a source file contributed no symbols.
enum SourceSkip {
    /// A path or file the extractor never reads: excluded, oversized, a symlink, not a
    /// regular file, gone, or not UTF-8.
    Policy,
    /// A read error.
    Error(String),
}

/// The extraction settings of change tracking: the repository's index configuration,
/// with the file cap change tracking has always read to.
fn change_config(root: &Path) -> IndexConfig {
    let mut cfg = IndexConfig::load(root).unwrap_or_default();
    cfg.max_file_size = MAX_REPO_FILE_BYTES;
    cfg
}

/// Read `rel` once and extract its non-local symbols with the index's extractor.
fn read_file_symbols(
    root: &Path,
    rel: &str,
    cfg: &IndexConfig,
) -> Result<Vec<SymbolFact>, SourceSkip> {
    if !repomap::should_scan_file(rel) {
        return Err(SourceSkip::Policy);
    }
    note_source_reads(1);
    let bytes =
        read_source_beneath(root, Path::new(rel), MAX_REPO_FILE_BYTES).map_err(|f| match f {
            SourceReadFailure::Unreadable(e) => SourceSkip::Error(e),
            _ => SourceSkip::Policy,
        })?;
    symbols_in(rel, bytes, cfg)
}

/// The non-local symbols of `rel` from its content `bytes`, by the index's extractor
/// without the complexity metrics or chunks, which change tracking never reads.
/// Content that is not UTF-8, or of no language pack, has none.
fn symbols_in(rel: &str, bytes: Vec<u8>, cfg: &IndexConfig) -> Result<Vec<SymbolFact>, SourceSkip> {
    let lang = Lang::for_path(rel).ok_or(SourceSkip::Policy)?;
    let text = String::from_utf8(bytes).map_err(|_| SourceSkip::Policy)?;
    let (facts, _) =
        crate::index::extract::extract_symbols(lang, &text, false, cfg.max_parse_bytes, false);
    Ok(facts.symbols.into_iter().filter(|s| !s.local).collect())
}

/// The signature map of the symbols in `paths`' source files, each read once.
fn collect_signatures<'a>(
    root: &Path,
    paths: impl Iterator<Item = &'a String>,
    cfg: &IndexConfig,
) -> BTreeMap<String, String> {
    paths
        .filter(|p| is_symbol_source(p))
        .filter_map(|p| read_file_symbols(root, p, cfg).ok().map(|s| (p, s)))
        .flat_map(|(p, symbols)| signature_entries(p, &symbols))
        .collect()
}

fn baseline_path(data_dir: &Path, workspace_id: &str) -> std::path::PathBuf {
    workspace_dir_ct(data_dir, workspace_id).join("index_baseline.json")
}

/// Where `changetrack index --stage` writes a baseline that replaces nothing yet: the
/// caller records it in the governance history first and then renames it to the
/// baseline path, so no baseline is replaced unrecorded.
pub fn staged_baseline_path(data_dir: &Path, workspace_id: &str) -> std::path::PathBuf {
    workspace_dir_ct(data_dir, workspace_id).join("index_baseline.staged.json")
}

/// Build and persist an explicit (admin) index baseline for the current repo state.
pub fn build_index_baseline(
    data_dir: &Path,
    root: &Path,
    workspace_id: &str,
) -> std::io::Result<IndexBaseline> {
    rebaseline(data_dir, root, workspace_id, BaselineReason::Admin)
}

/// Build an index baseline for the current repo state and replace the stored one
/// atomically. A worktree Git cannot list fails the build: an empty baseline would
/// silently reset every later diff.
pub fn rebaseline(
    data_dir: &Path,
    root: &Path,
    workspace_id: &str,
    reason: BaselineReason,
) -> std::io::Result<IndexBaseline> {
    let baseline = build_baseline(root, workspace_id, reason).map_err(std::io::Error::other)?;
    write_baseline(&baseline_path(data_dir, workspace_id), &baseline)?;
    Ok(baseline)
}

/// The baseline of the current repo state. An automatic baseline is the committed
/// state: a tracked path with uncommitted changes is taken as HEAD has it (HEAD's
/// content, read in `git cat-file` passes, or its absence), so those changes are still
/// compared against it and their contract breaks reported. An explicit rebaseline
/// (`admin`) accepts the worktree as it is, and its fingerprint counts the uncommitted
/// paths it took in. Each source file is read once, from the worktree or from HEAD.
fn build_baseline(
    root: &Path,
    workspace_id: &str,
    reason: BaselineReason,
) -> Result<IndexBaseline, String> {
    let mut file_hashes = file_hash_map(root)?;
    let head = git(root, &["rev-parse", "HEAD"]);
    let uncommitted = changed_from_head(root, head.as_deref(), &file_hashes)?;
    let committed = reason.auto();
    let from_head: BTreeSet<&str> = if committed {
        uncommitted.iter().map(|e| e.path.as_str()).collect()
    } else {
        BTreeSet::new()
    };
    let cfg = change_config(root);
    let mut signatures = collect_signatures(
        root,
        file_hashes
            .keys()
            .filter(|p| !from_head.contains(p.as_str())),
        &cfg,
    );
    if committed {
        for entry in &uncommitted {
            file_hashes.remove(&entry.path);
        }
        let regular = uncommitted.iter().filter(|e| e.is_regular()).collect();
        for_each_head_blob(root, regular, |entry, bytes| {
            crate::passcount::hashed(bytes.len() as u64);
            let digest = Sha256::digest(&bytes);
            file_hashes.insert(entry.path.clone(), crate::symbolgraph::hex_lower(&digest));
            if is_symbol_source(&entry.path) {
                note_source_reads(1);
                if let Ok(symbols) = symbols_in(&entry.path, bytes, &cfg) {
                    signatures.extend(signature_entries(&entry.path, &symbols));
                }
            }
        })?;
    }
    let taken_in: Vec<String> = match committed {
        true => Vec::new(),
        false => uncommitted.iter().map(|e| e.path.clone()).collect(),
    };
    Ok(IndexBaseline {
        workspace_id: workspace_id.to_string(),
        fingerprint: fingerprint_of(root, head, &file_hashes, taken_in.len()),
        file_hashes,
        signatures,
        signature_format: SIGNATURE_FORMAT,
        reason,
        from_head: from_head.len(),
        taken_in: Some(taken_in),
        indexed_at: now(),
    })
}

fn write_baseline(path: &Path, baseline: &IndexBaseline) -> std::io::Result<()> {
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent)?;
    }
    crate::indexcache::atomic_write_with(path, |w| {
        serde_json::to_writer(w, baseline).map_err(std::io::Error::other)
    })
}

/// Build a baseline and report its summary with the baseline file it replaces, if
/// any. With `stage` it is written to `staged_baseline_path` and replaces nothing yet.
pub fn rebaseline_summary(
    data_dir: &Path,
    root: &Path,
    workspace_id: &str,
    reason: BaselineReason,
    stage: bool,
) -> std::io::Result<BaselineSummary> {
    #[derive(Deserialize)]
    struct Head {
        head_sha: Option<String>,
    }
    #[derive(Deserialize)]
    struct Stored {
        fingerprint: Head,
    }
    // only the stored fingerprint's head is decoded, not the per-file maps
    let previous = read_baseline_as::<Stored>(data_dir, workspace_id);
    let baseline = build_baseline(root, workspace_id, reason).map_err(std::io::Error::other)?;
    let target = if stage {
        staged_baseline_path(data_dir, workspace_id)
    } else {
        baseline_path(data_dir, workspace_id)
    };
    write_baseline(&target, &baseline)?;
    Ok(BaselineSummary {
        replaced: !matches!(previous, Ok(None)),
        previous_head: previous
            .as_ref()
            .ok()
            .and_then(|p| p.as_ref()?.fingerprint.head_sha.clone()),
        previous_error: previous.err(),
        ..BaselineSummary::from(&baseline)
    })
}

/// The stored baseline decoded as `T`: Ok(None) when there is none, Err when it cannot
/// be read or decoded.
fn read_baseline_as<T: serde::de::DeserializeOwned>(
    data_dir: &Path,
    workspace_id: &str,
) -> Result<Option<T>, String> {
    let bytes = match fs::read(baseline_path(data_dir, workspace_id)) {
        Ok(bytes) => bytes,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(e) => return Err(format!("index baseline unreadable: {e}")),
    };
    serde_json::from_slice(&bytes)
        .map(Some)
        .map_err(|e| format!("index baseline unreadable: {e}"))
}

/// The stored baseline: Ok(None) when there is none, Err when it cannot be read.
fn read_baseline(data_dir: &Path, workspace_id: &str) -> Result<Option<IndexBaseline>, String> {
    read_baseline_as(data_dir, workspace_id)
}

pub fn load_index_baseline(data_dir: &Path, workspace_id: &str) -> Option<IndexBaseline> {
    read_baseline(data_dir, workspace_id).ok().flatten()
}

/// Why there is no usable baseline: none exists, or it cannot be read.
fn missing_baseline_reason(read: &Result<Option<IndexBaseline>, String>) -> String {
    match read {
        Err(e) => e.clone(),
        _ => "no index baseline exists".to_string(),
    }
}

/// The reasons that are present, joined; None when there are none.
fn join_reasons(parts: impl IntoIterator<Item = Option<String>>) -> Option<String> {
    let parts: Vec<String> = parts.into_iter().flatten().collect();
    (!parts.is_empty()).then(|| parts.join("; "))
}

#[derive(Debug, Clone, Serialize)]
pub struct DriftReport {
    pub workspace_id: String,
    pub has_baseline: bool,
    pub stale: bool,
    pub head_changed: bool,
    pub content_changed: bool,
    pub sibling_clone: bool,
    /// The worktree has uncommitted changes now.
    pub dirty: bool,
    pub baseline_head: Option<String>,
    pub current_head: Option<String>,
    pub baseline_remote: Option<String>,
    pub current_remote: Option<String>,
    /// When the baseline was built and why (null without one); every reason but
    /// `admin` is automatic.
    pub baseline_indexed_at: Option<String>,
    pub baseline_reason: Option<BaselineReason>,
    /// Whether the baseline took in uncommitted changes to tracked files (null without
    /// one); see `BaselineSummary::dirty`.
    pub baseline_dirty: Option<bool>,
    /// Why the stored baseline cannot be read. It is then reported missing but kept: an
    /// automatic build must not replace what it cannot see, so an indexer rebaselines.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub baseline_error: Option<String>,
    pub reasons: Vec<String>,
    /// Why the worktree could not be fingerprinted; the report is then stale and its
    /// comparison flags are not determined.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
    /// How content was compared and what it read (PAR-FRESH-01).
    pub drift_checked: DriftChecked,
    pub generated_at: String,
}

/// How drift decided whether tracked content changed, and what it read.
#[derive(Debug, Clone, Default, Serialize, PartialEq, Eq)]
pub struct DriftChecked {
    /// `watcher`: the watcher's last observation of the root answered, with no Git
    /// spawn and nothing read. `identity`: one observation of the worktree. With either,
    /// HEAD equals the baseline's and only the paths `git status` lists (and those an
    /// explicit baseline took in) are compared. `full`: every tracked file through the
    /// stat cache (HEAD moved, the root is below its worktree's top level, or a listed
    /// path could not be identified). `none`: nothing was compared (no baseline, or the
    /// worktree could not be observed).
    pub mode: &'static str,
    /// Files read and hashed by this check.
    pub hashed: usize,
    /// Files a stat cache vouched for without reading them.
    pub stat_skipped: usize,
    /// Paths compared with the baseline.
    pub compared: usize,
}

impl DriftChecked {
    fn none() -> Self {
        DriftChecked {
            mode: "none",
            ..Default::default()
        }
    }
}

/// Why the worktree could not be observed: Git is missing, the root is not a worktree,
/// `git status` failed, or the index reader refused or failed (WS-RT18).
fn observation_error(state: &crate::indexcache::RepoState) -> Option<String> {
    state
        .identity
        .limitations
        .iter()
        .find(|l| {
            matches!(
                l.reason.as_str(),
                "git_unavailable"
                    | "git_status_failed"
                    | "git_index_unsupported"
                    | "git_index_failed"
                    | "untracked_walk_incomplete"
            )
        })
        .map(|l| {
            format!(
                "git {}: {}",
                l.reason.trim_start_matches("git_").replace('_', " "),
                l.detail
            )
        })
}

/// A listed path's current content in the terms of the baseline's hash map: its
/// SHA-256, or None where the map has no entry (deleted, a symlink, not a regular file,
/// or past the file cap). None overall when the observation could not tell (unreadable,
/// or past the identity's byte budget).
fn comparable_hash(content: &crate::indexcache::DirtyContent) -> Option<Option<String>> {
    use crate::indexcache::DirtyContent as C;
    match content {
        C::Sha256(x) => Some(Some(x.clone())),
        C::Deleted
        | C::Symlink(_)
        | C::NestedRepo { .. }
        | C::Incomplete(SourceReadFailure::NotRegular) => Some(None),
        C::Incomplete(SourceReadFailure::Oversized(n)) if *n > MAX_REPO_FILE_BYTES => Some(None),
        C::Incomplete(_) | C::Unhashed => None,
    }
}

/// The content comparison when HEAD equals the baseline's: a path `git status` does
/// not list holds HEAD's content, which is the baseline's unless the baseline took in
/// an uncommitted version of it. So only the listed tracked paths and the taken-in ones
/// are compared. None when that cannot decide (the root is below its worktree's top
/// level, a legacy dirty baseline, a path that is not UTF-8 or could not be
/// identified); the caller then compares every tracked file. Returns (changed,
/// paths compared).
fn listed_content_changed(
    baseline: &IndexBaseline,
    state: &crate::indexcache::RepoState,
) -> Option<(bool, usize)> {
    let layout = state.identity.layout.as_ref()?;
    if !layout.prefix.is_empty() {
        return None;
    }
    let taken_in: BTreeSet<&str> = match &baseline.taken_in {
        Some(paths) => paths.iter().map(String::as_str).collect(),
        None if !baseline.fingerprint.dirty => BTreeSet::new(),
        None => return None,
    };
    let mut current: BTreeMap<String, Option<String>> = BTreeMap::new();
    for e in state.status.iter().filter(|e| !e.is_untracked()) {
        let path = String::from_utf8(e.path.clone()).ok()?;
        let hash = match e.xy {
            // deleted from the Git index (`git rm --cached`): not tracked, whatever
            // the worktree still holds
            [b'D', b' '] => None,
            _ => comparable_hash(state.identity.dirty.get(&e.path)?)?,
        };
        current.insert(path, hash);
        if e.xy.contains(&b'R')
            && let Some(orig) = &e.orig_path
        {
            // the rename's source left the index
            current
                .entry(String::from_utf8(orig.clone()).ok()?)
                .or_insert(None);
        }
    }
    // a taken-in path that is clean now holds HEAD's content, not what was taken in
    let reverted = taken_in.iter().any(|p| !current.contains_key(*p));
    let changed = reverted
        || current
            .iter()
            .any(|(p, h)| baseline.file_hashes.get(p) != h.as_ref());
    Some((changed, current.len() + taken_in.len()))
}

/// Whether tracked content differs from the baseline, and how that was decided.
fn content_changed(
    root: &Path,
    baseline: &IndexBaseline,
    state: &crate::indexcache::RepoState,
    watched: bool,
    head_changed: bool,
) -> Result<(bool, DriftChecked), String> {
    let listed = (!head_changed)
        .then(|| listed_content_changed(baseline, state))
        .flatten();
    if let Some((changed, compared)) = listed {
        let id = &state.identity;
        let checked = match watched {
            true => DriftChecked {
                mode: "watcher",
                compared,
                ..Default::default()
            },
            false => DriftChecked {
                mode: "identity",
                hashed: id.files_hashed,
                stat_skipped: id.files_reused,
                compared,
            },
        };
        return Ok((changed, checked));
    }
    let (current, pass) = file_hash_map_counted(root)?;
    let checked = DriftChecked {
        mode: "full",
        hashed: pass.hashed,
        stat_skipped: pass.reused,
        compared: current.len(),
    };
    Ok((current != baseline.file_hashes, checked))
}

/// Detect whether the index baseline has drifted from the current worktree.
pub fn detect_drift(data_dir: &Path, root: &Path, workspace_id: &str) -> DriftReport {
    let read = read_baseline(data_dir, workspace_id);
    let missing = missing_baseline_reason(&read);
    let baseline_error = read.as_ref().err().cloned();
    let baseline = read.ok().flatten();
    let meta = baseline.as_ref();
    let mut report = DriftReport {
        workspace_id: workspace_id.to_string(),
        has_baseline: baseline.is_some(),
        stale: true,
        head_changed: false,
        content_changed: false,
        sibling_clone: false,
        dirty: false,
        baseline_head: meta.and_then(|b| b.fingerprint.head_sha.clone()),
        current_head: None,
        baseline_remote: meta.and_then(|b| b.fingerprint.remote_url.clone()),
        current_remote: None,
        baseline_indexed_at: meta.map(|b| b.indexed_at.clone()),
        baseline_reason: meta.map(|b| b.reason),
        baseline_dirty: meta.map(|b| b.fingerprint.dirty),
        baseline_error,
        reasons: Vec::new(),
        error: None,
        drift_checked: DriftChecked::none(),
        generated_at: now(),
    };
    let fail = |mut report: DriftReport, e: String| {
        report
            .reasons
            .push(format!("cannot fingerprint the worktree: {e}"));
        report.error = Some(e);
        report
    };
    let (state, watched) = crate::indexcache::repo_state(root);
    if let Some(e) = observation_error(&state) {
        return fail(report, e);
    }
    let head = Some(state.identity.head.clone()).filter(|h| !h.is_empty());
    let dirty_paths =
        state.status.iter().filter(|e| e.xy[0] != b'!').count() + state.identity.untracked_beyond;
    report.current_head = head.clone();
    report.current_remote = state.remote_url.clone();
    report.dirty = dirty_paths > 0;
    let Some(baseline) = baseline else {
        report
            .reasons
            .push(format!("{missing}; results would be unindexed"));
        return report;
    };
    report.head_changed = baseline.fingerprint.head_sha != head;
    match content_changed(root, &baseline, &state, watched, report.head_changed) {
        Ok((changed, checked)) => {
            report.content_changed = changed;
            report.drift_checked = checked;
        }
        Err(e) => return fail(report, e),
    }
    // sibling clone: same logical repo (remote) but the baseline was built from a
    // different checkout/path, or the remote differs entirely.
    report.sibling_clone = match (&baseline.fingerprint.remote_url, &state.remote_url) {
        (Some(b), Some(c)) => b != c,
        _ => baseline.fingerprint.root != root.display().to_string() && report.head_changed,
    };
    report.stale = report.head_changed || report.content_changed || report.sibling_clone;
    let flagged = [
        (
            report.head_changed,
            format!(
                "HEAD moved {} -> {}",
                baseline.fingerprint.head_sha.as_deref().unwrap_or("?"),
                head.as_deref().unwrap_or("?")
            ),
        ),
        (
            report.content_changed,
            "tracked file content changed since indexing".to_string(),
        ),
        (
            report.sibling_clone,
            "index baseline came from a different clone/remote".to_string(),
        ),
        (
            report.dirty,
            format!("{dirty_paths} uncommitted dirty path(s)"),
        ),
    ];
    report.reasons.extend(
        flagged
            .into_iter()
            .filter_map(|(flag, reason)| flag.then_some(reason)),
    );
    report
}

#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct ChangedFile {
    pub path: String,
    pub change: String, // added | modified | deleted
}

#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct DirtySymbol {
    pub path: String,
    /// The symbol's name, and its dotted container path plus name (the UID's).
    pub symbol: String,
    pub qualified_name: String,
    /// The code index's kind label: Function, Method, Constructor, Class, Struct,
    /// Interface, Trait, Enum, TypeAlias, Impl, Const, Variable, ...
    pub kind: String,
    /// How it changed. At hunk granularity its change class: `added`, `removed`,
    /// `cosmetic` (a comment, docstring or layout edit), `body`, `signature` or `moved`.
    /// A symbol listed with its whole file: the file's change (`added`, `modified`).
    pub change: String,
    /// True when this symbol's signature hash (its normalized parameter and return
    /// text) changed: a downstream-caller-breaking change, distinct from a body-only
    /// edit. In the working changes it is compared with HEAD's, except on the paths an
    /// explicit baseline took in, where it is compared with the baseline's stored hash;
    /// a signature committed since an older automatic baseline is not a working change.
    /// In changed-since it is compared with the baseline's commit, or with the stored
    /// hashes of a baseline no commit holds.
    #[serde(default)]
    pub contract_break: bool,
    /// A concise description of the signature delta, when `contract_break`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub signature_change: Option<String>,
}

/// A changed file whose every symbol is listed, and why.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct WholeFile {
    pub path: String,
    pub cause: String,
}

/// Dirty symbols placed by the hunks of a diff.
pub const GRANULARITY_HUNK: &str = "hunk";
/// Dirty symbols listed for whole changed files.
pub const GRANULARITY_FILE: &str = "file";

/// Caps on one changed-since or working-changes pass (PAR-RT-11).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ChangeBounds {
    /// Changed files listed in `changed_files`; every one is still counted.
    pub listed_files: usize,
    /// Changed source files read for dirty symbols (modified files first).
    pub symbol_files: usize,
    /// Dirty symbols listed; every one is still counted.
    pub symbols: usize,
}

impl ChangeBounds {
    /// The bounds of every changed-since and working-changes call.
    pub const DEFAULT: ChangeBounds = ChangeBounds {
        listed_files: 1000,
        symbol_files: 200,
        symbols: 2000,
    };
}

/// How a change set was cut short.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct Truncation {
    pub reason: String,
    pub files_listed: usize,
    pub files_total: usize,
    /// Changed source files read for symbols, of those that could be.
    pub symbol_files_read: usize,
    pub symbol_files_total: usize,
    /// Dirty symbols listed, of those found in the files read.
    pub symbols_listed: usize,
    pub symbols_total: usize,
}

#[derive(Debug, Clone, Serialize)]
pub struct ChangeSet {
    pub workspace_id: String,
    pub since: String,
    /// Whether an index baseline was compared against. Without one, changed-since
    /// lists tracked files as added (capped, no symbols) and contract breaks are unknown.
    pub has_baseline: bool,
    /// The changed files, at most `ChangeBounds::listed_files`; null when Git could
    /// not list them.
    pub changed_files: Option<Vec<ChangedFile>>,
    /// Every changed file, listed or not; null when Git could not list them.
    pub changed_files_total: Option<usize>,
    /// Symbols of the changed source files read this pass, at most
    /// `ChangeBounds::symbols` (contract breaks first); a partial pass is named in
    /// `unknown`, and null means none could be determined.
    pub dirty_symbols: Option<Vec<DirtySymbol>>,
    /// Every dirty symbol, listed or not; null when the pass was partial.
    pub dirty_symbols_total: Option<usize>,
    /// Count of dirty symbols whose signature broke vs the baseline (surfaced
    /// prominently by `impact`/`ground`); null when the symbol pass left unread a file
    /// that could hold one (a deleted file cannot) or there is no baseline to compare
    /// against.
    pub contract_breaks: Option<usize>,
    /// `hunk`: the dirty symbols are those a diff's hunks touch, innermost first, with
    /// their change class. `file`: every symbol of each changed file is listed, and
    /// `granularity_cause` says why (no commit holds the baseline's content, no
    /// baseline, the changes could not be listed).
    pub granularity: &'static str,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub granularity_cause: Option<String>,
    /// Files of a hunk-granular pass listed whole, each with its cause: untracked ones,
    /// changed ones whose hunks touch no symbol (an import-only or top-level edit, or a
    /// symbol past the file's symbol bound), and modified ones past a diff bound (a side
    /// past 1 MiB, more than 2000 hunks), whose symbols with changed text are listed,
    /// containers included.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub whole_files: Vec<WholeFile>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub truncation: Option<Truncation>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub unknown: Vec<Unknown>,
    /// How tracked content was compared with the baseline and what that read
    /// (PAR-FRESH-01); absent when nothing was compared.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub drift_checked: Option<DriftChecked>,
    pub generated_at: String,
}

impl ChangeSet {
    fn new(workspace_id: &str, since: &str, has_baseline: bool) -> Self {
        ChangeSet {
            workspace_id: workspace_id.to_string(),
            since: since.to_string(),
            has_baseline,
            changed_files: None,
            changed_files_total: None,
            dirty_symbols: None,
            dirty_symbols_total: None,
            contract_breaks: None,
            granularity: GRANULARITY_HUNK,
            granularity_cause: None,
            whole_files: Vec::new(),
            truncation: None,
            unknown: Vec::new(),
            drift_checked: None,
            generated_at: now(),
        }
    }

    /// Git could not list the changes: every count is unknown, for the same reason.
    fn unlisted(mut self, reason: &str) -> Self {
        self.unknown = ["changed_files", "dirty_symbols", "contract_breaks"]
            .into_iter()
            .map(|field| Unknown::new(field, reason))
            .collect();
        self.granularity = GRANULARITY_FILE;
        self.granularity_cause = Some(reason.to_string());
        self
    }
}

// Change-tracking treats the same files the symbol graph does (code + tests) as
// "source", so it delegates to the canonical repo_role classifier rather than
// keeping its own duplicate extension list (XM-PRO-012).
fn is_source(path: &str) -> bool {
    matches!(crate::symbolgraph::repo_role(path), "code" | "test")
}

/// A source file the symbol extractor reads: not under a default-excluded directory
/// (vendor/, node_modules/, ...) or otherwise outside the scan policy.
fn is_symbol_source(path: &str) -> bool {
    is_source(path) && repomap::should_scan_file(path)
}

/// Pure diff of two file-hash maps into added/modified/deleted.
fn diff_hash_maps(
    baseline: &BTreeMap<String, String>,
    current: &BTreeMap<String, String>,
) -> Vec<ChangedFile> {
    let mut out = Vec::new();
    for (path, hash) in current {
        match baseline.get(path) {
            None => out.push(ChangedFile {
                path: path.clone(),
                change: "added".into(),
            }),
            Some(b) if b != hash => out.push(ChangedFile {
                path: path.clone(),
                change: "modified".into(),
            }),
            _ => {}
        }
    }
    for path in baseline.keys() {
        if !current.contains_key(path) {
            out.push(ChangedFile {
                path: path.clone(),
                change: "deleted".into(),
            });
        }
    }
    out.sort_by(|a, b| a.path.cmp(&b.path));
    out
}

/// Where a dirty symbol stands in a pass's discovery order: the phase (a hunk pass
/// lists the classified symbols first, then the files listed whole), the changed file's
/// place in the pass's reading order, and the symbol's place within the file.
type Order = (u8, usize, usize);

/// A dirty symbol kept by a [`Lister`], compared by its order alone.
struct Kept(Order, DirtySymbol);

impl PartialEq for Kept {
    fn eq(&self, other: &Self) -> bool {
        self.0 == other.0
    }
}
impl Eq for Kept {}
impl PartialOrd for Kept {
    fn partial_cmp(&self, other: &Self) -> Option<std::cmp::Ordering> {
        Some(self.cmp(other))
    }
}
impl Ord for Kept {
    fn cmp(&self, other: &Self) -> std::cmp::Ordering {
        self.0.cmp(&other.0)
    }
}

/// The dirty symbols kept within the listing cap: the first ones in discovery order,
/// whatever order they are pushed in. Contract breaks and the rest are capped apart, so
/// a listed contract break is never displaced by a plain symbol, and the counts stay
/// exact past the cap.
struct Lister {
    cap: usize,
    /// max-heaps by order, so the latest kept one is the one displaced
    breaks: std::collections::BinaryHeap<Kept>,
    rest: std::collections::BinaryHeap<Kept>,
    symbols: usize,
    nbreaks: usize,
}

impl Lister {
    fn new(cap: usize) -> Self {
        Lister {
            cap,
            breaks: Default::default(),
            rest: Default::default(),
            symbols: 0,
            nbreaks: 0,
        }
    }

    /// Push the next symbol in discovery order.
    fn push(&mut self, d: DirtySymbol) {
        self.push_at((0, self.symbols, 0), d);
    }

    fn push_at(&mut self, order: Order, d: DirtySymbol) {
        self.symbols += 1;
        self.nbreaks += usize::from(d.contract_break);
        let kept = if d.contract_break {
            &mut self.breaks
        } else {
            &mut self.rest
        };
        if kept.len() < self.cap {
            kept.push(Kept(order, d));
        } else if kept.peek().is_some_and(|last| order < last.0) {
            kept.pop();
            kept.push(Kept(order, d));
        }
    }

    /// The listed symbols in changed-file order, at most the cap, breaks first.
    fn listed(self) -> Vec<DirtySymbol> {
        let room = self.cap - self.breaks.len();
        let mut listed: Vec<Kept> = self.breaks.into_vec();
        listed.extend(self.rest.into_sorted_vec().into_iter().take(room));
        listed.sort_by(|a, b| a.1.path.cmp(&b.1.path).then(a.0.cmp(&b.0)));
        listed.into_iter().map(|k| k.1).collect()
    }
}

/// What the dirty-symbol pass found.
struct SymbolPass {
    /// The listed symbols, at most `ChangeBounds::symbols`, contract breaks first, in
    /// changed-file order.
    listed: Vec<DirtySymbol>,
    /// Every symbol, and every contract break, of the files read.
    symbols: usize,
    breaks: usize,
    files_read: usize,
    files_total: usize,
    /// Why the pass did not read every changed source file, if it did not.
    partial: Option<String>,
    /// Every cause of `partial` is a deleted file left unread or unreadable. Such a file
    /// lists only removed symbols, which are never contract breaks, so the contract-break
    /// count stays exact while the dirty-symbol total does not.
    partial_spares_breaks: bool,
    /// Why contract breaks cannot be determined even from a complete pass (no baseline,
    /// a format 1 baseline).
    breaks_unknown: Option<String>,
    granularity: &'static str,
    granularity_cause: Option<String>,
    whole_files: Vec<WholeFile>,
}

impl SymbolPass {
    /// A pass over no changed source file.
    fn empty(granularity: &'static str, breaks_unknown: Option<String>) -> Self {
        SymbolPass {
            listed: Vec::new(),
            symbols: 0,
            breaks: 0,
            files_read: 0,
            files_total: 0,
            partial: None,
            partial_spares_breaks: false,
            breaks_unknown,
            granularity,
            granularity_cause: None,
            whole_files: Vec::new(),
        }
    }

    fn finish(&mut self, lister: Lister) {
        (self.symbols, self.breaks) = (lister.symbols, lister.nbreaks);
        self.listed = lister.listed();
    }
}

/// Why a pass read fewer changed source files than there were.
fn read_cap_reason(read: usize, total: usize, cap: usize) -> Option<String> {
    (read < total).then(|| {
        format!("symbols were read from {read} of {total} changed source files (cap {cap})")
    })
}

/// Why some changed source files gave no symbols.
fn read_errors_reason(errors: &[String], what: &str) -> Option<String> {
    (!errors.is_empty()).then(|| {
        format!(
            "{} changed source file(s) {what} ({})",
            errors.len(),
            errors[0]
        )
    })
}

/// The file-granular pass over `changed`: every symbol of each changed source file,
/// modified files first, compared on a modified file with the baseline's stored
/// signature hashes. Counts stay exact past the listing cap; only a file left unread
/// makes the pass partial. `baseline` is the baseline compared against, or why there is
/// none.
fn file_pass(
    root: &Path,
    changed: &[ChangedFile],
    baseline: Result<&IndexBaseline, String>,
    bounds: ChangeBounds,
    cause: String,
) -> SymbolPass {
    let cfg = change_config(root);
    // only files the extractor reads count toward the cap and the total
    let mut candidates: Vec<&ChangedFile> = changed
        .iter()
        .filter(|cf| cf.change != "deleted" && is_symbol_source(&cf.path))
        .collect();
    candidates.sort_by_key(|cf| cf.change != "modified"); // stable: modified first
    let (sigs, breaks_unknown) = match baseline {
        Ok(b) if b.signature_format >= SIGNATURE_FORMAT => (Some(&b.signatures), None),
        Ok(_) => (None, Some(SIGNATURE_V1.to_string())),
        Err(e) => (None, Some(e)),
    };
    let mut pass = SymbolPass {
        files_total: candidates.len(),
        granularity_cause: Some(cause),
        ..SymbolPass::empty(GRANULARITY_FILE, breaks_unknown)
    };
    let mut lister = Lister::new(bounds.symbols);
    let mut errors = Vec::new();
    for cf in candidates.iter().take(bounds.symbol_files) {
        pass.files_read += 1;
        let found = match read_file_symbols(root, &cf.path, &cfg) {
            Ok(found) => found,
            Err(SourceSkip::Error(e)) => {
                errors.push(format!("{}: {e}", cf.path));
                continue;
            }
            Err(SourceSkip::Policy) => continue,
        };
        let broke = match sigs {
            Some(sigs) if cf.change == "modified" => stored_breaks(sigs, &cf.path, &found),
            _ => vec![None; found.len()],
        };
        for (s, broke) in found.into_iter().zip(broke) {
            lister.push(DirtySymbol {
                path: cf.path.clone(),
                symbol: s.name,
                qualified_name: s.qualified_name,
                kind: s.kind,
                change: cf.change.clone(),
                contract_break: broke.is_some(),
                signature_change: broke,
            });
        }
    }
    pass.finish(lister);
    pass.partial = join_reasons([
        read_cap_reason(pass.files_read, candidates.len(), bounds.symbol_files),
        read_errors_reason(&errors, "could not be read"),
    ]);
    pass
}

/// How a hunk pass decides contract breaks.
enum Breaks<'a> {
    /// A `signature` class is a break.
    Class,
    /// Not determined (no baseline, or one whose format cannot be compared): symbols
    /// are listed unflagged and the count is unknown for this reason.
    Unknown(String),
    /// An explicit baseline that took in uncommitted changes: on the paths it took in
    /// (every path when it does not say which) a symbol breaks when its signature hash
    /// differs from the stored one, since the baseline accepted what HEAD lacks;
    /// elsewhere a `signature` class is a break.
    TakenIn {
        paths: Option<BTreeSet<&'a str>>,
        sigs: &'a BTreeMap<String, String>,
    },
}

impl<'a> Breaks<'a> {
    /// The rule of the working changes, which diff HEAD with the working tree.
    fn of_working(baseline: Option<&'a IndexBaseline>, missing: &str) -> Self {
        let Some(b) = baseline else {
            return Breaks::Unknown(format!("{missing}: no signatures to compare against"));
        };
        let paths = match &b.taken_in {
            Some(paths) if paths.is_empty() => return Breaks::Class,
            Some(paths) => Some(paths.iter().map(String::as_str).collect()),
            None if !b.fingerprint.dirty => return Breaks::Class,
            None => None,
        };
        if b.signature_format < SIGNATURE_FORMAT {
            return Breaks::Unknown(SIGNATURE_V1.to_string());
        }
        Breaks::TakenIn {
            paths,
            sigs: &b.signatures,
        }
    }

    fn unknown(&self) -> Option<String> {
        match self {
            Breaks::Unknown(why) => Some(why.clone()),
            _ => None,
        }
    }

    /// The baseline's stored signatures when `path` is compared with them.
    fn stored_for(&self, path: &str) -> Option<&'a BTreeMap<String, String>> {
        match self {
            Breaks::TakenIn { paths, sigs } if paths.as_ref().is_none_or(|p| p.contains(path)) => {
                Some(*sigs)
            }
            _ => None,
        }
    }
}

/// The order a pass reads changed files in: modified first, then added, then deleted.
fn change_rank(c: Change) -> u8 {
    match c {
        Change::Modified => 0,
        Change::Added => 1,
        Change::Deleted => 2,
    }
}

/// The side of a parsed file a symbol change is placed on, with the symbol.
fn side_symbol(sides: &[Sides], at: changeset::At, new: bool) -> Option<(&SideFacts, &SymbolFact)> {
    let s = &sides[at.file];
    let f = if new { s.1.as_ref() } else { s.0.as_ref() }?;
    Some((f, f.symbols.get(at.symbol)?))
}

/// A side larger than this is not diffed: the whole file is mapped, and the changeset's
/// byte comparison leaves its unchanged symbols out.
const DIFF_MAX_BYTES: usize = 1 << 20;
/// More hunks than this map the whole file, as `gitdiff`'s `hunks_per_file` does.
const HUNKS_PER_FILE: usize = 2000;

/// Why a file was listed whole although its hunks were read.
const NO_SYMBOL_TOUCHED: &str = "its hunks touch no symbol (an import-only or top-level edit, or one past the file's symbol bound), so every symbol is listed";
/// Why an untracked file is listed whole.
const UNTRACKED_WHOLE: &str = "untracked: Git has no hunks for it, so every symbol is listed";
/// Why a modified file past [`DIFF_MAX_BYTES`] is mapped whole.
const PAST_DIFF_BOUND: &str = "a side is past the 1 MiB diff bound, so its hunks are not computed and every symbol whose text changed is listed, its containers included";
/// Why a modified file with more than [`HUNKS_PER_FILE`] hunks is mapped whole.
const PAST_HUNK_BOUND: &str =
    "more than 2000 hunks, so every symbol whose text changed is listed, its containers included";

/// One changed source file a hunk pass reads.
struct WorkFile {
    /// Its hunks are filled in once both sides are read.
    entry: Entry,
    lang: Lang,
    /// The old side's object (`rev:path`); None for an untracked file.
    old: Option<String>,
    /// A deleted file the old side's commit does not have (see [`Changed::head_lacks`]):
    /// its missing old object is no read error.
    head_lacks: bool,
}

/// One changed source file as a hunk pass read it: its entry with the hunks, both
/// parsed sides, and why a side it needs could not be read.
struct ReadFile {
    entry: Entry,
    lang: Lang,
    sides: Sides,
    unreadable: Option<&'static str>,
    /// Why a modified file was mapped whole although it is tracked (a diff bound).
    whole_cause: Option<&'static str>,
}

/// Git's binary test: a NUL byte in the first 8000 bytes.
fn looks_binary(bytes: &[u8]) -> bool {
    bytes[..bytes.len().min(8000)].contains(&0)
}

/// Why an old side `cat-file` did not hand over cannot be read (a missing one of a
/// deleted file the old side's commit does not have is no side at all; any other
/// missing one is a read error).
fn old_side_gap(gap: gitdiff::ObjectGap) -> &'static str {
    match gap {
        gitdiff::ObjectGap::TooLarge => "its old side is past the size cap",
        gitdiff::ObjectGap::NotBlob => "its old side is not a file",
        gitdiff::ObjectGap::BadName => "its old side's name cannot be asked of Git",
        gitdiff::ObjectGap::Missing => "its old side is missing",
    }
}

/// Read and parse both sides of each of `files` on the calling thread, handing each one
/// to `each` with its place in `files` and then dropping it: the old blobs stream
/// through one `git cat-file --batch` (which reads objects only), each working-tree file
/// is read through the confined reader as its old side arrives, the hunks between them
/// are computed in process ([`crate::linediff`]) and both sides are taken from `cache`
/// or parsed, so one file's texts and facts are held at a time (the rows they give are
/// bounded by [`Rows`]). A file whose old side is missing (but a deleted one the old
/// side's commit does not have), past the size cap or not a blob is unreadable. A
/// binary file keeps no sides.
fn read_files(
    dir: &Path,
    files: Vec<WorkFile>,
    cfg: &IndexConfig,
    cache: &mut SideCache,
    mut each: impl FnMut(usize, ReadFile),
) -> Result<(), String> {
    let cap = cfg.max_file_size;
    let mut files: Vec<Option<WorkFile>> = files.into_iter().map(Some).collect();
    // `old`: None when no old side was asked, else what cat-file handed over
    let mut finish = |k: usize,
                      old: Option<Result<Vec<u8>, gitdiff::ObjectGap>>,
                      files: &mut Vec<Option<WorkFile>>| {
        let Some(WorkFile {
            mut entry,
            lang,
            head_lacks,
            ..
        }) = files[k].take()
        else {
            return;
        };
        let mut unreadable = None;
        let mut whole_cause = None;
        let old = match old {
            Some(Ok(bytes)) => Some(bytes),
            Some(Err(gitdiff::ObjectGap::Missing))
                if entry.change == Change::Deleted && head_lacks =>
            {
                // a deleted file the old side's commit does not have (porcelain `AD`,
                // `git add x; rm x`; or a merge's `DD` or `DU`): no old side exists, so
                // the file has nothing to list; it gives no rows and is no read error
                let sides = (None, None);
                let unreadable = None;
                each(
                    k,
                    ReadFile {
                        entry,
                        lang,
                        sides,
                        unreadable,
                        whole_cause,
                    },
                );
                return;
            }
            // any other missing old object: the old side's commit has the path (a modified
            // file's status, or the baseline's hashes, say so) but the store lacks its
            // object (a shallow or partial clone, a damaged object), so the file's removed
            // symbols, or its changed signatures, cannot be read (minimax-m4 round 6: a
            // modified one was read as added, its breaks missed and the count exact)
            Some(Err(gap)) => {
                unreadable = Some(old_side_gap(gap));
                None
            }
            None => None,
        };
        let new = (entry.change != Change::Deleted)
            .then(|| crate::symbolgraph::read_repo_bytes_beneath_capped(dir, &entry.rel, cap).ok())
            .flatten();
        if old.as_deref().is_some_and(looks_binary) || new.as_deref().is_some_and(looks_binary) {
            entry.binary = true;
            let sides = (None, None);
            let unreadable = None;
            each(
                k,
                ReadFile {
                    entry,
                    lang,
                    sides,
                    unreadable,
                    whole_cause,
                },
            );
            return;
        }
        let sized = |b: &Option<Vec<u8>>| b.as_ref().map_or(0, Vec::len) <= DIFF_MAX_BYTES;
        let wanted = (
            entry.change != Change::Added,
            entry.change != Change::Deleted,
        );
        if wanted.1 && new.is_none() {
            unreadable = Some("its working-tree side could not be read or is past the size cap");
        }
        if wanted.0 && old.is_none() && unreadable.is_none() {
            unreadable = Some("its old side could not be read");
        }
        let readable = unreadable.is_none();
        let lines = |b: &Option<Vec<u8>>| {
            b.as_deref().map_or(0, |b| {
                (b.iter().filter(|&&c| c == b'\n').count() + usize::from(!b.ends_with(b"\n")))
                    as u32
            })
        };
        if !entry.whole && readable && entry.change != Change::Modified {
            // an added or deleted file is one hunk of all its lines
            let n = lines(if entry.change == Change::Added {
                &new
            } else {
                &old
            });
            if n > 0 {
                entry.hunks = vec![match entry.change {
                    Change::Added => gitdiff::Hunk {
                        old_start: 0,
                        old_len: 0,
                        new_start: 1,
                        new_len: n,
                    },
                    _ => gitdiff::Hunk {
                        old_start: 1,
                        old_len: n,
                        new_start: 0,
                        new_len: 0,
                    },
                }];
            }
        } else if !entry.whole && readable {
            if sized(&old) && sized(&new) {
                let empty = Vec::new();
                let hunks = crate::linediff::hunks(
                    old.as_ref().unwrap_or(&empty),
                    new.as_ref().unwrap_or(&empty),
                );
                match hunks.len() <= HUNKS_PER_FILE {
                    true => entry.hunks = hunks,
                    false => (entry.whole, whole_cause) = (true, Some(PAST_HUNK_BOUND)),
                }
            } else {
                (entry.whole, whole_cause) = (true, Some(PAST_DIFF_BOUND));
            }
        }
        let sides = match readable {
            true => (cache.facts(lang, old, cfg), cache.facts(lang, new, cfg)),
            false => (None, None),
        };
        each(
            k,
            ReadFile {
                entry,
                lang,
                sides,
                unreadable,
                whole_cause,
            },
        );
    };
    let mut specs = Vec::new();
    let mut owner = Vec::new();
    for (k, f) in files.iter().enumerate() {
        if let Some(spec) = f.as_ref().and_then(|f| f.old.clone()) {
            specs.push(spec);
            owner.push(k);
        }
    }
    gitdiff::for_each_object_or_gap(dir, &specs, cap as usize, |i, blob| {
        finish(owner[i], Some(blob), &mut files)
    })?;
    for k in 0..files.len() {
        finish(k, None, &mut files);
    }
    Ok(())
}

/// A changed file a hunk pass may read: its root-relative path, its change, the
/// root-relative path of its old side (a rename's source), whether it is untracked, and
/// whether the old side's commit lacks a file whose change is deleted.
struct Changed {
    rel: String,
    change: Change,
    from: Option<String>,
    untracked: bool,
    /// The porcelain status says HEAD does not have the path although the change reads
    /// as deleted: `AD` (staged as added, deleted from the working tree since), and in a
    /// merge `DD` (deleted by both) and `DU` (deleted by us).
    head_lacks: bool,
}

/// The hunk-granular pass over `changed`: each changed source file (modified first, at
/// most `bounds.symbol_files`) read on its old side from commit `rev` and on its new
/// side from the working tree, its hunks computed in process, its touched innermost
/// symbols listed with their class. A changed file whose hunks touch no symbol lists
/// every symbol of its new side; an untracked one is listed whole. Sides `cache` holds
/// are not parsed again. It starts no Git child that loads the index (WS-RT18):
/// `rev-parse` and one `cat-file --batch` read objects only. An error is a failed Git
/// call.
fn hunk_pass(
    root: &Path,
    rev: &str,
    changed: Vec<Changed>,
    undecodable: usize,
    rule: &Breaks<'_>,
    bounds: ChangeBounds,
    cache: &mut SideCache,
) -> Result<SymbolPass, String> {
    let dir: PathBuf = fs::canonicalize(root).unwrap_or_else(|_| root.to_path_buf());
    let prefix = gitdiff::prefix(&dir)?;
    let mut candidates: Vec<WorkFile> = changed
        .into_iter()
        .filter(|c| is_symbol_source(&c.rel))
        .filter_map(|c| {
            let lang = Lang::for_path(&c.rel)?;
            let old = (!c.untracked && c.change != Change::Added).then(|| {
                let from = c.from.as_deref().unwrap_or(&c.rel);
                format!("{rev}:{prefix}{from}")
            });
            let entry = Entry {
                full: format!("{prefix}{}", c.rel),
                rel: c.rel,
                change: c.change,
                hunks: Vec::new(),
                whole: c.untracked,
                binary: false,
            };
            let head_lacks = c.head_lacks;
            Some(WorkFile {
                entry,
                lang,
                old,
                head_lacks,
            })
        })
        .collect();
    candidates.sort_by(|a, b| {
        (change_rank(a.entry.change), &a.entry.rel)
            .cmp(&(change_rank(b.entry.change), &b.entry.rel))
    });
    let total = candidates.len();
    // the files not deleted, which come first in the reading order: only they can hold
    // a contract break (a deleted file lists removed symbols)
    let live = candidates
        .iter()
        .filter(|c| c.entry.change != Change::Deleted)
        .count();
    candidates.truncate(bounds.symbol_files);
    let cfg = change_config(&dir);
    let mut rows = Rows::new(rule, bounds);
    read_files(&dir, candidates, &cfg, cache, |k, f| rows.file(k, f))?;
    let read = rows.files;
    note_source_reads(read);
    let (mut pass, errors, unmatched) = rows.finish();
    pass.partial_spares_breaks =
        undecodable == 0 && read >= live && errors.iter().all(|(k, _)| *k >= live);
    let errors: Vec<String> = errors.into_iter().map(|(_, e)| e).collect();
    pass.files_total = total;
    pass.partial = join_reasons([
        (undecodable > 0).then(|| {
            format!("{undecodable} changed file(s) have a name that could not be decoded")
        }),
        read_cap_reason(read, total, bounds.symbol_files),
        read_errors_reason(&errors, "could not be read or are past the size cap"),
        // spares the contract breaks: a moved row keeps its added row's break and a
        // removed row has none, so matching a move never changes the break count
        unmatched,
    ]);
    Ok(pass)
}

/// The removed or added rows a hunk pass holds for move matching, per symbol it lists.
const MOVE_ROWS_PER_LISTED: usize = 2;

/// The rows of a hunk pass, built one changed file at a time as its sides are read (and
/// then dropped). A removed or added symbol is held until every file is read, since it
/// may pair with one in another file as a move ([`changeset::move_pairs`]), but at most
/// [`MOVE_ROWS_PER_LISTED`] times the listing cap of them (opus and minimax-m4 round 6:
/// every one was held, about 500 bytes a symbol, so 200 new or deleted files of 300
/// functions held some 30 MiB in the resident worker). Past that a removed or added row
/// is listed as it is, unmatched; when the pass saw both removed and added symbols a
/// move may then have gone unmatched, so the pass says so and its total is not exact
/// (a moved row keeps its added row's break, so the break count stays exact).
struct Rows<'r> {
    rule: &'r Breaks<'r>,
    lister: Lister,
    files: usize,
    /// The files read whose wanted side could not be, each with why, and the files
    /// listed whole, by their place in the reading order.
    errors: Vec<(usize, String)>,
    whole_files: Vec<(usize, WholeFile)>,
    /// The removed and added rows held for move matching, and their move candidates,
    /// in step: at most `move_cap`.
    pending: Vec<(Order, DirtySymbol)>,
    candidates: Vec<changeset::MoveCandidate>,
    move_cap: usize,
    /// The removed or added rows listed unmatched past `move_cap`, and whether the pass
    /// saw a removed and an added symbol (only then can a move pair them).
    unmatched: usize,
    seen: (bool, bool),
}

impl<'r> Rows<'r> {
    fn new(rule: &'r Breaks<'r>, bounds: ChangeBounds) -> Self {
        Rows {
            rule,
            lister: Lister::new(bounds.symbols),
            files: 0,
            errors: Vec::new(),
            whole_files: Vec::new(),
            pending: Vec::new(),
            candidates: Vec::new(),
            move_cap: MOVE_ROWS_PER_LISTED * bounds.symbols,
            unmatched: 0,
            seen: (false, false),
        }
    }

    /// The rows of the `k`th changed file of the reading order.
    fn file(&mut self, k: usize, f: ReadFile) {
        self.files += 1;
        let ReadFile {
            entry: e,
            lang,
            sides,
            unreadable,
            whole_cause,
        } = f;
        if e.binary {
            return;
        }
        if let Some(why) = unreadable {
            self.errors.push((k, format!("{}: {why}", e.rel)));
            return;
        }
        let sides = [sides];
        // the new side's stored-hash breaks, for an explicit baseline's paths
        let stored = self
            .rule
            .stored_for(&e.rel)
            .zip(sides[0].1.as_ref())
            .map(|(sigs, new)| stored_breaks(sigs, &e.rel, &new.symbols));
        let stored_break = |symbol: usize| -> Option<Option<String>> {
            Some(stored.as_ref()?.get(symbol).cloned().flatten())
        };
        let row = |s: &SymbolFact, change: &str, broke: Option<String>| DirtySymbol {
            path: e.rel.clone(),
            symbol: s.name.clone(),
            qualified_name: s.qualified_name.clone(),
            kind: s.kind.clone(),
            change: change.to_string(),
            contract_break: broke.is_some(),
            signature_change: broke,
        };
        let list = [(&e, lang)];
        for (seq, c) in changeset::classify_unmoved(&list, &sides)
            .into_iter()
            .enumerate()
        {
            let Some((at, new)) = c.new.map(|a| (a, true)).or(c.old.map(|a| (a, false))) else {
                continue;
            };
            let Some((side, s)) = side_symbol(&sides, at, new) else {
                continue;
            };
            let broke = match (new.then(|| stored_break(at.symbol)).flatten(), self.rule) {
                (Some(stored), _) => stored,
                (None, Breaks::Unknown(_)) => None,
                (None, _) if c.class == Class::Signature => {
                    let old_arity = c
                        .old
                        .and_then(|o| side_symbol(&sides, o, false))
                        .and_then(|(_, o)| o.arity);
                    Some(signature_change(old_arity, s.arity))
                }
                (None, _) => None,
            };
            let d = row(s, c.class.as_str(), broke);
            let order = (0, k, seq);
            let candidate = matches!(c.class, Class::Added | Class::Removed)
                .then(|| changeset::MoveCandidate::of(side, at.symbol, !new))
                .flatten();
            match candidate {
                Some(m) => {
                    match m.removed {
                        true => self.seen.0 = true,
                        false => self.seen.1 = true,
                    }
                    if self.pending.len() < self.move_cap {
                        self.pending.push((order, d));
                        self.candidates.push(m);
                    } else {
                        self.unmatched += 1;
                        self.lister.push_at(order, d);
                    }
                }
                None => self.lister.push_at(order, d),
            }
        }
        let has_symbols = |s: &Option<SideFacts>| s.as_ref().is_some_and(|f| !f.symbols.is_empty());
        if let Some(cause) = whole_cause
            && (has_symbols(&sides[0].0) || has_symbols(&sides[0].1))
        {
            self.whole_files.push((
                k,
                WholeFile {
                    path: e.rel.clone(),
                    cause: cause.to_string(),
                },
            ));
            return;
        }
        if e.whole && e.change == Change::Added && e.hunks.is_empty() {
            let cause = UNTRACKED_WHOLE.to_string();
            self.whole_files.push((
                k,
                WholeFile {
                    path: e.rel.clone(),
                    cause,
                },
            ));
            return;
        }
        let Some(new) = sides[0].1.as_ref() else {
            return;
        };
        if e.change != Change::Modified || e.whole || changeset::touches_any(&e, &sides[0]) {
            return;
        }
        if new.symbols.is_empty() || e.hunks.is_empty() {
            return;
        }
        for (i, s) in new.symbols.iter().enumerate() {
            let broke = stored_break(i).flatten();
            self.lister.push_at((1, k, i), row(s, "modified", broke));
        }
        let cause = NO_SYMBOL_TOUCHED.to_string();
        self.whole_files.push((
            k,
            WholeFile {
                path: e.rel.clone(),
                cause,
            },
        ));
    }

    /// The pass, the moves of the whole diff matched, the unreadable files, each by its
    /// place in the reading order, and why moves may have gone unmatched, if they may.
    fn finish(mut self) -> (SymbolPass, Vec<(usize, String)>, Option<String>) {
        let unmatched = (self.unmatched > 0 && self.seen == (true, true)).then(|| {
            format!(
                "moves were matched among the first {} removed or added symbols; {} more \
                 are counted as removed or added",
                self.move_cap, self.unmatched
            )
        });
        let mut folded = BTreeSet::new(); // removed rows folded into a move
        let mut moved = BTreeSet::new();
        for (r, a) in changeset::move_pairs(&self.candidates) {
            folded.insert(r);
            moved.insert(a);
        }
        for (i, (order, mut d)) in self.pending.into_iter().enumerate() {
            if folded.contains(&i) {
                continue;
            }
            if moved.contains(&i) {
                d.change = Class::Moved.as_str().to_string();
            }
            self.lister.push_at(order, d);
        }
        self.whole_files.sort_by_key(|(k, _)| *k);
        self.errors.sort_by_key(|(k, _)| *k);
        let mut pass = SymbolPass {
            files_read: self.files,
            files_total: self.files,
            whole_files: self.whole_files.into_iter().map(|(_, w)| w).collect(),
            ..SymbolPass::empty(GRANULARITY_HUNK, self.rule.unknown())
        };
        pass.finish(self.lister);
        (pass, self.errors, unmatched)
    }
}

/// A change set over `listed` changed files: at most `bounds.listed_files` listed, the
/// rest counted, and dirty symbols from `pass`, which reads the changed files.
/// `unlisted` changed paths have no entry (untracked ones past the identity's bound):
/// they are counted, never listed or read, so the dirty-symbol total is unknown while
/// any exist.
fn change_set(
    mut set: ChangeSet,
    listed: Result<Vec<ChangedFile>, String>,
    unlisted: usize,
    pass: impl FnOnce(&[ChangedFile]) -> SymbolPass,
    bounds: ChangeBounds,
) -> ChangeSet {
    let mut changed = match listed {
        Ok(changed) => changed,
        Err(e) => return set.unlisted(&e),
    };
    let pass = pass(&changed);
    set.granularity = pass.granularity;
    set.granularity_cause = pass.granularity_cause.clone();
    set.whole_files = pass.whole_files;
    let total = changed.len() + unlisted;
    changed.truncate(bounds.listed_files);
    let unread = (unlisted > 0).then(|| {
        format!(
            "{unlisted} untracked entries past the identity's bound ({}) are counted, \
             not listed or read",
            crate::indexcache::MAX_IDENTITY_UNTRACKED
        )
    });
    let cuts = [
        (total > changed.len())
            .then(|| format!("listed {} of {total} changed files", changed.len())),
        unread.clone(),
        (pass.symbols > pass.listed.len()).then(|| {
            format!(
                "listed {} of {} dirty symbols, contract breaks first",
                pass.listed.len(),
                pass.symbols
            )
        }),
        pass.partial.clone(),
    ];
    if let Some(reason) = join_reasons(cuts) {
        set.truncation = Some(Truncation {
            reason,
            files_listed: changed.len(),
            files_total: total,
            symbol_files_read: pass.files_read,
            symbol_files_total: pass.files_total,
            symbols_listed: pass.listed.len(),
            symbols_total: pass.symbols,
        });
    }
    match join_reasons([pass.partial.clone(), unread]) {
        Some(why) => set
            .unknown
            .push(Unknown::new("dirty_symbols", format!("partial: {why}"))),
        None => set.dirty_symbols_total = Some(pass.symbols),
    }
    // a contract-break count is exact only from a pass against a baseline that read
    // every file that could hold a break
    let spares = pass.partial_spares_breaks;
    let breaks_partial = pass.partial.filter(|_| !spares);
    match pass.breaks_unknown.or(breaks_partial) {
        Some(why) => set.unknown.push(Unknown::new("contract_breaks", why)),
        None => set.contract_breaks = Some(pass.breaks),
    }
    set.changed_files_total = Some(total);
    set.changed_files = Some(changed);
    set.dirty_symbols = Some(pass.listed);
    set
}

/// Compute what changed since the index baseline, including dirty symbols.
pub fn changed_since_baseline(data_dir: &Path, root: &Path, workspace_id: &str) -> ChangeSet {
    changed_since_baseline_bounded(data_dir, root, workspace_id, ChangeBounds::DEFAULT)
}

/// The commit whose content `baseline` is, for a hunk-granular changed-since; else why
/// changed-since falls back to the file-granular pass.
fn baseline_commit(root: &Path, baseline: &IndexBaseline) -> Result<String, String> {
    if baseline.reason == BaselineReason::Admin {
        return Err(
            "an explicit (admin) baseline takes the worktree as it is, so no commit \
                    holds its content"
                .into(),
        );
    }
    // A baseline written before `taken_in` was recorded, from a dirty worktree, may have
    // hashed worktree content, so it is not its commit's content (the rule
    // [`Breaks::of_working`] applies).
    //
    // The non-empty `taken_in` arm is defensive: only an admin baseline records taken-in
    // paths (`build_baseline` writes an empty list for every automatic one), and admin
    // baselines returned above. It keeps the rule should another reason take paths in.
    match &baseline.taken_in {
        Some(paths) if !paths.is_empty() => {
            return Err(
                "the baseline took in uncommitted paths, so no commit holds its content".into(),
            );
        }
        None if baseline.fingerprint.dirty => {
            return Err(
                "the baseline was taken from a dirty worktree before baselines \
                 recorded the uncommitted paths they took in, so no commit is known to \
                 hold its content"
                    .into(),
            );
        }
        _ => {}
    }
    let Some(sha) = baseline.fingerprint.head_sha.as_deref() else {
        return Err("the baseline was taken before the first commit".into());
    };
    gitdiff::resolve_commit(root, sha).map_err(|_| {
        format!(
            "the baseline commit {sha} is not in the repository (rebased away or \
             garbage-collected)"
        )
    })
}

/// `changed_since_baseline` within `bounds`. Without a baseline every tracked file
/// counts as added: they are listed up to the cap and not read for symbols (there is
/// nothing to diff them against), so dirty symbols and contract breaks are unknown.
/// With an automatic baseline the dirty symbols are those the diff from its commit to
/// the working tree touches (tracked files only, as the listing); otherwise, or when
/// that diff cannot run, every symbol of each changed file (`granularity: file`).
pub fn changed_since_baseline_bounded(
    data_dir: &Path,
    root: &Path,
    workspace_id: &str,
    bounds: ChangeBounds,
) -> ChangeSet {
    let read = read_baseline(data_dir, workspace_id);
    if let Ok(Some(baseline)) = &read {
        // every tracked file through the stat cache: only stat-changed ones are read
        let mut set = ChangeSet::new(workspace_id, "baseline", true);
        let listed = file_hash_map_counted(root).map(|(current, pass)| {
            set.drift_checked = Some(DriftChecked {
                mode: "full",
                hashed: pass.hashed,
                stat_skipped: pass.reused,
                compared: current.len(),
            });
            diff_hash_maps(&baseline.file_hashes, &current)
        });
        let pass = |changed: &[ChangedFile]| {
            let file = |cause: String| file_pass(root, changed, Ok(baseline), bounds, cause);
            let sha = match baseline_commit(root, baseline) {
                Ok(sha) => sha,
                Err(cause) => return file(cause),
            };
            if changed.is_empty() {
                return SymbolPass::empty(GRANULARITY_HUNK, None);
            }
            let files = changed
                .iter()
                .map(|c| Changed {
                    rel: c.path.clone(),
                    change: match c.change.as_str() {
                        "deleted" => Change::Deleted,
                        "added" => Change::Added,
                        _ => Change::Modified,
                    },
                    from: None,
                    untracked: false,
                    head_lacks: false,
                })
                .collect();
            let mut cache = SideCache::open(data_dir, workspace_id);
            let pass = hunk_pass(root, &sha, files, 0, &Breaks::Class, bounds, &mut cache);
            cache.store();
            pass.unwrap_or_else(|e| {
                file(format!(
                    "the hunks from the baseline commit could not be read: {e}"
                ))
            })
        };
        return change_set(set, listed, 0, pass, bounds);
    }
    let missing = missing_baseline_reason(&read);
    let set = ChangeSet::new(workspace_id, "baseline", false);
    let paths = match tracked_files(root) {
        Ok(paths) => paths,
        Err(e) => return set.unlisted(&e),
    };
    unbaselined_changes(set, paths, &missing, bounds)
}

/// The no-baseline change set: tracked files listed as added up to the cap, none read.
fn unbaselined_changes(
    mut set: ChangeSet,
    paths: Vec<String>,
    missing: &str,
    bounds: ChangeBounds,
) -> ChangeSet {
    let total = paths.len();
    let sources = paths.iter().filter(|p| is_symbol_source(p)).count();
    let listed: Vec<ChangedFile> = paths
        .into_iter()
        .take(bounds.listed_files)
        .map(|path| ChangedFile {
            path,
            change: "added".into(),
        })
        .collect();
    set.truncation = Some(Truncation {
        reason: format!(
            "{missing}: tracked files are listed as added, at most {}, and not read for symbols",
            bounds.listed_files
        ),
        files_listed: listed.len(),
        files_total: total,
        symbol_files_read: 0,
        symbol_files_total: sources,
        symbols_listed: 0,
        symbols_total: 0,
    });
    set.unknown = ["dirty_symbols", "contract_breaks"]
        .into_iter()
        .map(|field| Unknown::new(field, format!("{missing}: nothing to diff against")))
        .collect();
    set.granularity = GRANULARITY_FILE;
    set.granularity_cause = Some(format!("{missing}: nothing to diff against"));
    set.changed_files_total = Some(total);
    set.changed_files = Some(listed);
    set
}

/// How a porcelain status code reads as a change.
fn status_change(code: &str) -> &'static str {
    match code {
        c if c.contains('D') => "deleted",
        "??" => "added",
        c if c.contains('A') => "added",
        _ => "modified",
    }
}

/// Compute uncommitted working-tree changes (git status) + dirty symbols.
/// Loads the index baseline (via `data_dir`) so it can flag contract breaks on
/// modified files — the session-grounding view an agent sees on reconnect.
pub fn working_tree_changes(data_dir: &Path, root: &Path, workspace_id: &str) -> ChangeSet {
    working_tree_changes_bounded(data_dir, root, workspace_id, ChangeBounds::DEFAULT)
}

/// `working_tree_changes` within `bounds`. The changed files are the `git status`
/// entries; the dirty symbols are those the diff from HEAD to the working tree touches
/// (untracked files listed whole), a `signature` class being a contract break, except
/// on the paths an explicit baseline took in (see [`Breaks::TakenIn`]). Without a
/// baseline the dirty symbols are listed but contract breaks are unknown: there are no
/// signatures to compare.
pub fn working_tree_changes_bounded(
    data_dir: &Path,
    root: &Path,
    workspace_id: &str,
    bounds: ChangeBounds,
) -> ChangeSet {
    let (state, _) = crate::indexcache::repo_state(root);
    let listed = match observation_error(&state) {
        Some(e) => Err(e),
        None => {
            // `git status` entries; the hidden assume-unchanged/skip-worktree ones the
            // identity adds are not working changes
            let mut changed: Vec<ChangedFile> = state
                .status
                .iter()
                .filter(|e| e.xy[0] != b'!')
                .map(|e| ChangedFile {
                    path: String::from_utf8_lossy(&e.path).into_owned(),
                    change: status_change(String::from_utf8_lossy(&e.xy).trim()).to_string(),
                })
                .collect();
            changed.sort_by(|a, b| a.path.cmp(&b.path));
            Ok(changed)
        }
    };
    let read = read_baseline(data_dir, workspace_id);
    let missing = missing_baseline_reason(&read);
    let baseline = read.ok().flatten();
    let rule = Breaks::of_working(baseline.as_ref(), &missing);
    let set = ChangeSet::new(workspace_id, "working-tree", baseline.is_some());
    let beyond = state.identity.untracked_beyond;
    let pass = |changed: &[ChangedFile]| {
        if changed.is_empty() {
            // a clean tree (or only untracked files past the identity's bound): no Git child
            return SymbolPass::empty(GRANULARITY_HUNK, rule.unknown());
        }
        let mut undecodable = 0;
        let files: Vec<Changed> = state
            .status
            .iter()
            .filter(|e| e.xy[0] != b'!')
            .filter_map(|e| {
                let Ok(rel) = std::str::from_utf8(&e.path) else {
                    undecodable += 1;
                    return None;
                };
                let code = String::from_utf8_lossy(&e.xy);
                let change = match status_change(code.trim()) {
                    "deleted" => Change::Deleted,
                    "added" => Change::Added,
                    _ => Change::Modified,
                };
                let from = e
                    .orig_path
                    .as_deref()
                    .map(|p| String::from_utf8_lossy(p).into_owned());
                Some(Changed {
                    rel: rel.to_string(),
                    change,
                    from,
                    untracked: e.is_untracked(),
                    head_lacks: matches!(&e.xy, b"AD" | b"DD" | b"DU"),
                })
            })
            .collect();
        let mut cache = SideCache::open(data_dir, workspace_id);
        let pass = hunk_pass(root, "HEAD", files, undecodable, &rule, bounds, &mut cache);
        cache.store();
        pass.unwrap_or_else(|e| SymbolPass {
            partial: Some(format!(
                "the hunks of the working changes could not be read: {e}"
            )),
            ..SymbolPass::empty(GRANULARITY_HUNK, rule.unknown())
        })
    };
    change_set(set, listed, beyond, pass, bounds)
}

// ---------------------------------------------------------------------------
// Incorporation lineage: an append-only chain of when each file was first
// indexed and each time its content changed, with the hash and head SHA at that
// point. This is the durable "how it was worked" lineage beyond a single diff.
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct IncorporationEvent {
    pub path: String,
    pub hash: String,
    pub head_sha: Option<String>,
    pub event: String, // indexed | changed | deleted
    pub at: String,
}

fn incorporation_path(data_dir: &Path, workspace_id: &str) -> std::path::PathBuf {
    workspace_dir_ct(data_dir, workspace_id).join("incorporation.json")
}

fn workspace_dir_ct(data_dir: &Path, workspace_id: &str) -> std::path::PathBuf {
    data_dir.join("workspaces").join(workspace_id)
}

fn load_incorporation(data_dir: &Path, workspace_id: &str) -> Vec<IncorporationEvent> {
    fs::read(incorporation_path(data_dir, workspace_id))
        .ok()
        .and_then(|b| serde_json::from_slice(&b).ok())
        .unwrap_or_default()
}

/// Record incorporation events for any newly-added or changed (and deleted)
/// tracked files since the last recording, appending to the durable lineage.
/// Returns the events recorded this run. A worktree Git cannot list is an error, not
/// every file deleted.
pub fn record_incorporation(
    data_dir: &Path,
    root: &Path,
    workspace_id: &str,
) -> std::io::Result<Vec<IncorporationEvent>> {
    let mut log = load_incorporation(data_dir, workspace_id);
    // last known hash per path (events are appended in order).
    let mut last_hash: BTreeMap<String, String> = BTreeMap::new();
    let mut known: BTreeSet<String> = BTreeSet::new();
    for e in &log {
        if e.event == "deleted" {
            last_hash.remove(&e.path);
            known.remove(&e.path);
        } else {
            last_hash.insert(e.path.clone(), e.hash.clone());
            known.insert(e.path.clone());
        }
    }

    let current = file_hash_map(root).map_err(std::io::Error::other)?;
    let head = git(root, &["rev-parse", "HEAD"]);
    let at = now();
    let mut new_events = Vec::new();
    for (path, hash) in &current {
        match last_hash.get(path) {
            Some(prev) if prev == hash => {}
            Some(_) => new_events.push(IncorporationEvent {
                path: path.clone(),
                hash: hash.clone(),
                head_sha: head.clone(),
                event: "changed".to_string(),
                at: at.clone(),
            }),
            None => new_events.push(IncorporationEvent {
                path: path.clone(),
                hash: hash.clone(),
                head_sha: head.clone(),
                event: "indexed".to_string(),
                at: at.clone(),
            }),
        }
    }
    for path in &known {
        if !current.contains_key(path) {
            new_events.push(IncorporationEvent {
                path: path.clone(),
                hash: String::new(),
                head_sha: head.clone(),
                event: "deleted".to_string(),
                at: at.clone(),
            });
        }
    }

    if !new_events.is_empty() {
        log.extend(new_events.clone());
        let path = incorporation_path(data_dir, workspace_id);
        if let Some(parent) = path.parent() {
            fs::create_dir_all(parent)?;
        }
        let body = serde_json::to_vec_pretty(&log).map_err(std::io::Error::other)?;
        fs::write(&path, body)?;
    }
    Ok(new_events)
}

#[derive(Debug, Clone, Serialize)]
pub struct FileLineage {
    pub workspace_id: String,
    pub path: String,
    pub events: Vec<IncorporationEvent>,
    pub change_count: usize,
    pub generated_at: String,
}

/// The incorporation lineage (event chain) for one file.
pub fn file_lineage(data_dir: &Path, workspace_id: &str, path: &str) -> FileLineage {
    let events: Vec<IncorporationEvent> = load_incorporation(data_dir, workspace_id)
        .into_iter()
        .filter(|e| e.path == path)
        .collect();
    let change_count = events.iter().filter(|e| e.event == "changed").count();
    FileLineage {
        workspace_id: workspace_id.to_string(),
        path: path.to_string(),
        events,
        change_count,
        generated_at: now(),
    }
}
#[cfg(test)]
mod tests {
    use super::*;
    use std::process::Command;
    use tempfile::TempDir;

    fn git_init(dir: &Path) {
        for args in [
            vec!["init", "-q"],
            vec!["config", "user.email", "t@t"],
            vec!["config", "user.name", "t"],
        ] {
            Command::new("git")
                .arg("-C")
                .arg(dir)
                .args(&args)
                .output()
                .unwrap();
        }
    }
    fn git_commit(dir: &Path) {
        Command::new("git")
            .arg("-C")
            .arg(dir)
            .args(["add", "-A"])
            .output()
            .unwrap();
        Command::new("git")
            .arg("-C")
            .arg(dir)
            .args(["commit", "-qm", "c"])
            .output()
            .unwrap();
    }

    #[test]
    fn dirty_paths_refuses_an_incomplete_untracked_walk() {
        let dir = TempDir::new().unwrap();
        git_init(dir.path());
        fs::write(dir.path().join("tracked.txt"), "tracked\n").unwrap();
        git_commit(dir.path());
        let wide = dir.path().join("wide");
        fs::create_dir(&wide).unwrap();
        for i in 0..160_000 {
            fs::File::create(wide.join(format!("f{i}"))).unwrap();
        }
        let error = dirty_paths(dir.path()).unwrap_err();
        assert!(error.contains("untracked walk incomplete"), "{error}");
    }

    // Fable F4: whitespace/newline names must hash the exact file Git lists (not a
    // trimmed decoy), and a rename is one dirty path, not "old -> new".
    #[test]
    fn fingerprint_preserves_exact_paths() {
        let dir = TempDir::new().unwrap();
        git_init(dir.path());
        fs::write(dir.path().join(" lead.rs"), "REAL\n").unwrap();
        fs::write(dir.path().join("lead.rs"), "DECOY\n").unwrap();
        fs::write(dir.path().join("new\nline.rs"), "NL\n").unwrap();
        fs::write(dir.path().join("old.rs"), "OLD\n").unwrap();
        git_commit(dir.path());
        let fp = compute_fingerprint(dir.path()).unwrap();
        assert_eq!(fp.tracked_file_count, 4, "odd names dropped: {fp:?}");
        let before = fp.content_hash;
        fs::write(dir.path().join(" lead.rs"), "REAL2\n").unwrap();
        let after = compute_fingerprint(dir.path()).unwrap();
        assert_ne!(before, after.content_hash, "edit to ' lead.rs' not seen");
        Command::new("git")
            .arg("-C")
            .arg(dir.path())
            .args(["mv", "old.rs", "renamed.rs"])
            .output()
            .unwrap();
        let paths: Vec<String> = dirty_paths(dir.path())
            .unwrap()
            .0
            .into_iter()
            .map(|(_, p)| p)
            .collect();
        assert!(paths.contains(&"renamed.rs".to_string()), "{paths:?}");
        assert!(paths.contains(&" lead.rs".to_string()), "{paths:?}");
    }

    // w0-drift: a repeat fingerprint/drift over an untouched tree reads no file bytes
    // (hashes come from the stat cache in the Git dir), reports the same content hash
    // as hashing every file directly, and still sees a same-size edit.
    #[test]
    fn repeat_fingerprint_reads_no_unchanged_files() {
        let data = TempDir::new().unwrap();
        let repo = TempDir::new().unwrap();
        git_init(repo.path());
        fs::write(repo.path().join("a.rs"), "pub fn one() {}\n").unwrap();
        fs::write(repo.path().join("b.rs"), "pub fn two() {}\n").unwrap();
        git_commit(repo.path());
        let direct: BTreeMap<String, String> = ["a.rs", "b.rs"]
            .iter()
            .map(|p| {
                let h = crate::symbolgraph::hash_repo_file_beneath(repo.path(), p).unwrap();
                (p.to_string(), h)
            })
            .collect();
        // leave the racy window so the first pass records entries a later pass trusts.
        std::thread::sleep(crate::hashcache::RACY_WINDOW + std::time::Duration::from_millis(200));
        let (first, p1) = file_hash_map_counted(repo.path()).unwrap();
        assert_eq!((p1.hashed, p1.cache_written), (2, true), "{p1:?}");
        build_index_baseline(data.path(), repo.path(), "ws").unwrap();
        let (second, p2) = file_hash_map_counted(repo.path()).unwrap();
        assert_eq!(
            (p2.hashed, p2.reused),
            (0, 2),
            "unchanged files re-read: {p2:?}"
        );
        assert_eq!(first, direct);
        assert_eq!(second, direct);
        assert_eq!(
            compute_fingerprint(repo.path()).unwrap().content_hash,
            content_hash_of(&direct)
        );
        assert!(!detect_drift(data.path(), repo.path(), "ws").stale);

        fs::write(repo.path().join("a.rs"), "pub fn uno() {}\n").unwrap(); // same size
        let drift = detect_drift(data.path(), repo.path(), "ws");
        assert!(drift.content_changed, "same-size edit missed: {drift:?}");
    }

    // During a merge conflict `git ls-files` lists the unmerged path once per stage. The
    // stat cache must still settle: a repeat pass reads nothing and rewrites nothing.
    #[test]
    fn merge_conflict_duplicates_do_not_rewrite_the_hash_cache() {
        let repo = TempDir::new().unwrap();
        let git = |args: &[&str]| {
            Command::new("git")
                .arg("-C")
                .arg(repo.path())
                .args(args)
                .output()
                .unwrap()
        };
        git_init(repo.path());
        fs::write(repo.path().join("a.txt"), "base\n").unwrap();
        fs::write(repo.path().join("b.txt"), "b\n").unwrap();
        git_commit(repo.path());
        git(&["checkout", "-qb", "side"]);
        fs::write(repo.path().join("a.txt"), "side\n").unwrap();
        git_commit(repo.path());
        git(&["checkout", "-q", "-"]);
        fs::write(repo.path().join("a.txt"), "main\n").unwrap();
        git_commit(repo.path());
        git(&["merge", "side"]);
        let listed = tracked_files(repo.path()).unwrap();
        assert_eq!(
            listed.iter().filter(|p| *p == "a.txt").count(),
            3,
            "{listed:?}"
        );

        std::thread::sleep(crate::hashcache::RACY_WINDOW + std::time::Duration::from_millis(200));
        let (first, p1) = file_hash_map_counted(repo.path()).unwrap();
        assert_eq!(
            (first.len(), p1.hashed, p1.cache_written),
            (2, 2, true),
            "{p1:?}"
        );
        let (second, p2) = file_hash_map_counted(repo.path()).unwrap();
        assert_eq!(
            (p2.hashed, p2.reused, p2.cache_written),
            (0, 2, false),
            "{p2:?}"
        );
        assert_eq!(second, first);
    }

    #[test]
    fn fingerprint_is_stable_and_changes_with_content() {
        let dir = TempDir::new().unwrap();
        git_init(dir.path());
        fs::write(dir.path().join("a.rs"), "pub fn one() {}\n").unwrap();
        git_commit(dir.path());
        let fp1 = compute_fingerprint(dir.path()).unwrap();
        let fp2 = compute_fingerprint(dir.path()).unwrap();
        assert_eq!(fp1.content_hash, fp2.content_hash);
        assert!(fp1.head_sha.is_some());
        assert_eq!(fp1.tracked_file_count, 1);

        fs::write(
            dir.path().join("a.rs"),
            "pub fn one() {}\npub fn two() {}\n",
        )
        .unwrap();
        let fp3 = compute_fingerprint(dir.path()).unwrap();
        assert_ne!(fp1.content_hash, fp3.content_hash);
        assert!(fp3.dirty);
    }

    #[test]
    fn baseline_drift_and_changed_since() {
        let data = TempDir::new().unwrap();
        let repo = TempDir::new().unwrap();
        git_init(repo.path());
        fs::write(repo.path().join("a.rs"), "pub fn one() {}\n").unwrap();
        git_commit(repo.path());

        let baseline = build_index_baseline(data.path(), repo.path(), "ws").unwrap();
        assert_eq!(baseline.file_hashes.len(), 1);

        // no drift right after indexing
        let drift0 = detect_drift(data.path(), repo.path(), "ws");
        assert!(
            !drift0.stale,
            "fresh baseline should not be stale: {:?}",
            drift0.reasons
        );

        // modify + commit -> head + content change -> stale
        fs::write(
            repo.path().join("a.rs"),
            "pub fn one() {}\npub fn two() {}\n",
        )
        .unwrap();
        git_commit(repo.path());
        let drift1 = detect_drift(data.path(), repo.path(), "ws");
        assert!(drift1.stale && drift1.head_changed && drift1.content_changed);

        let cs = changed_since_baseline(data.path(), repo.path(), "ws");
        assert!(
            cs.changed_files
                .as_ref()
                .unwrap()
                .iter()
                .any(|c| c.path == "a.rs" && c.change == "modified")
        );
        // dirty symbols include the new function
        assert!(
            cs.dirty_symbols
                .as_ref()
                .unwrap()
                .iter()
                .any(|s| s.symbol == "two")
        );
        // adding a NEW function is not a contract break of an existing symbol.
        assert_eq!(
            cs.contract_breaks,
            Some(0),
            "a new symbol is not a break: {:?}",
            cs.dirty_symbols
        );
    }

    // `git rm --cached b.rs` keeps b.rs in the worktree (status `D ` plus `?? b.rs`) but
    // takes it out of the tracked set: drift's listed comparison sees it gone, as
    // changed-since's full comparison does.
    #[test]
    fn drift_sees_a_file_untracked_in_place() {
        let data = TempDir::new().unwrap();
        let repo = TempDir::new().unwrap();
        git_init(repo.path());
        fs::write(repo.path().join("a.rs"), "pub fn one() {}\n").unwrap();
        fs::write(repo.path().join("b.rs"), "pub fn two() {}\n").unwrap();
        git_commit(repo.path());
        build_index_baseline(data.path(), repo.path(), "ws").unwrap();
        assert!(!detect_drift(data.path(), repo.path(), "ws").stale);

        Command::new("git")
            .arg("-C")
            .arg(repo.path())
            .args(["rm", "-q", "--cached", "b.rs"])
            .output()
            .unwrap();
        let drift = detect_drift(data.path(), repo.path(), "ws");
        assert_eq!(drift.drift_checked.mode, "identity", "{drift:?}");
        assert!(drift.stale && drift.content_changed, "{drift:?}");
        let cs = changed_since_baseline(data.path(), repo.path(), "ws");
        assert!(
            cs.changed_files
                .as_ref()
                .unwrap()
                .iter()
                .any(|c| c.path == "b.rs" && c.change == "deleted"),
            "{:?}",
            cs.changed_files
        );
    }

    #[test]
    fn contract_break_on_signature_change_not_on_body() {
        let data = TempDir::new().unwrap();
        let repo = TempDir::new().unwrap();
        git_init(repo.path());
        fs::write(
            repo.path().join("m.rs"),
            "pub fn add(a: u32, b: u32) -> u32 {\n    a + b\n}\npub fn keep(x: u32) -> u32 {\n    x\n}\n",
        )
        .unwrap();
        git_commit(repo.path());
        let baseline = build_index_baseline(data.path(), repo.path(), "ws").unwrap();
        assert_eq!(baseline.signature_format, SIGNATURE_FORMAT);
        assert!(
            baseline
                .signatures
                .keys()
                .any(|k| k == "m.rs\u{1f}add\u{1f}Function\u{1f}2\u{1f}0"),
            "baseline should capture the add signature hash: {:?}",
            baseline.signatures
        );

        // change `add`'s arity (a real contract break) but only touch `keep`'s body.
        fs::write(
            repo.path().join("m.rs"),
            "pub fn add(a: u32, b: u32, c: u32) -> u32 {\n    a + b + c\n}\npub fn keep(x: u32) -> u32 {\n    x + 0\n}\n",
        )
        .unwrap();
        git_commit(repo.path());

        let cs = changed_since_baseline(data.path(), repo.path(), "ws");
        assert_eq!(
            cs.contract_breaks,
            Some(1),
            "only `add` should break: {:?}",
            cs.dirty_symbols
        );
        let add = cs
            .dirty_symbols
            .as_ref()
            .unwrap()
            .iter()
            .find(|s| s.symbol == "add")
            .unwrap();
        assert!(add.contract_break, "add must be flagged: {add:?}");
        assert!(
            add.signature_change
                .as_deref()
                .unwrap_or("")
                .contains("params 2→3"),
            "reason should name the arity change: {:?}",
            add.signature_change
        );
        let keep = cs
            .dirty_symbols
            .as_ref()
            .unwrap()
            .iter()
            .find(|s| s.symbol == "keep")
            .unwrap();
        assert!(
            !keep.contract_break,
            "body-only edit is not a break: {keep:?}"
        );
    }

    #[test]
    fn contract_break_surfaces_in_working_tree_changes() {
        let data = TempDir::new().unwrap();
        let repo = TempDir::new().unwrap();
        git_init(repo.path());
        fs::write(
            repo.path().join("api.rs"),
            "pub fn handler(req: u32) -> bool {\n    req > 0\n}\n",
        )
        .unwrap();
        git_commit(repo.path());
        build_index_baseline(data.path(), repo.path(), "ws").unwrap();

        // change the return type WITHOUT committing → working-tree (grounding) view.
        fs::write(
            repo.path().join("api.rs"),
            "pub fn handler(req: u32) -> String {\n    req.to_string()\n}\n",
        )
        .unwrap();
        let cs = working_tree_changes(data.path(), repo.path(), "ws");
        assert_eq!(
            cs.contract_breaks,
            Some(1),
            "return-type change should break: {:?}",
            cs.dirty_symbols
        );
        let h = cs
            .dirty_symbols
            .as_ref()
            .unwrap()
            .iter()
            .find(|s| s.symbol == "handler")
            .unwrap();
        assert!(
            h.signature_change
                .as_deref()
                .unwrap_or("")
                .contains("return"),
            "reason should name the return change: {:?}",
            h.signature_change
        );
    }

    #[test]
    fn diff_hash_maps_classifies() {
        let mut base = BTreeMap::new();
        base.insert("keep".to_string(), "h".to_string());
        base.insert("gone".to_string(), "h".to_string());
        base.insert("mod".to_string(), "h1".to_string());
        let mut cur = BTreeMap::new();
        cur.insert("keep".to_string(), "h".to_string());
        cur.insert("mod".to_string(), "h2".to_string());
        cur.insert("new".to_string(), "h".to_string());
        let diff = diff_hash_maps(&base, &cur);
        let by: BTreeMap<_, _> = diff
            .iter()
            .map(|c| (c.path.as_str(), c.change.as_str()))
            .collect();
        assert_eq!(by.get("new"), Some(&"added"));
        assert_eq!(by.get("mod"), Some(&"modified"));
        assert_eq!(by.get("gone"), Some(&"deleted"));
        assert_eq!(by.get("keep"), None);
    }

    #[test]
    fn incorporation_lineage_chains_changes() {
        let data = TempDir::new().unwrap();
        let repo = TempDir::new().unwrap();
        git_init(repo.path());
        fs::write(repo.path().join("a.rs"), "pub fn one() {}\n").unwrap();
        git_commit(repo.path());

        // first record -> "indexed"
        let e1 = record_incorporation(data.path(), repo.path(), "ws").unwrap();
        assert!(e1.iter().any(|e| e.path == "a.rs" && e.event == "indexed"));
        // no change -> no new events
        let e2 = record_incorporation(data.path(), repo.path(), "ws").unwrap();
        assert!(e2.is_empty());
        // change + record -> "changed"
        fs::write(
            repo.path().join("a.rs"),
            "pub fn one() {}\npub fn two() {}\n",
        )
        .unwrap();
        git_commit(repo.path());
        let e3 = record_incorporation(data.path(), repo.path(), "ws").unwrap();
        assert!(e3.iter().any(|e| e.path == "a.rs" && e.event == "changed"));

        let lineage = file_lineage(data.path(), "ws", "a.rs");
        assert_eq!(lineage.events.len(), 2); // indexed + changed
        assert_eq!(lineage.change_count, 1);
    }
}
