// SPDX-License-Identifier: MIT
// Copyright (c) 2025 DeusData
// Copyright (c) 2026 xMustard contributors
//
// Two starting constants are taken from codebase-memory-mcp
// (https://github.com/DeusData/codebase-memory-mcp), src/pipeline/pass_githistory.c
// (`GH_MIN_COMMITS`, the minimum co-change support of 3, and the one-year
// `--since="1 year ago"` window; its header comment's "6 months" is not what the code
// does), at upstream commit 96c3f41c (2026-10-02); see NOTICE and
// third_party/codebase-memory-mcp/LICENSE. Changes made by xMustard contributors: the
// history read is targeted at the change set (a pathspec of at most 50 paths with
// `--full-diff`) instead of the whole log; the commit-size cut is 30 files, not 20; the
// coupling score is directional association-rule confidence with a recency weight
// (half-life 180 days) instead of `co / min(n_a, n_b)`, and its floor is 0.4, not 0.3;
// the co-change map is bounded with single-support pairs evicted first; and the read
// runs under the hardened Git policy (`gitdiff::command`) with a 60 s kill.

//! History-mined co-change companions (C-COMPANIONS): the files that usually change
//! together with a change set, read from Git history, shown next to static impact under
//! their own label (`basis: "history"`). Static impact says what a change can break
//! through code; companions say what authors have, in practice, changed alongside the
//! same files: a config beside its loader, a test beside its subject, a migration beside
//! its model. A companion is a lead, never proof.
//!
//! The rule is a directional association rule (Zimmermann, Weißgerber, Diehl and
//! Zeller, "Mining Version Histories to Guide Software Changes", ICSE 2004): for a
//! changed path `d` and a candidate `f`, `conf(d → f) = co(d, f) / n(d)`, where `n(d)`
//! sums the commits touching `d` and `co(d, f)` those touching both. Each commit counts
//! with a recency weight `w = 0.5^(age / 180 days)`, its age taken against the history
//! head's commit time (not the wall clock, so a cached answer is the answer for that
//! head). A candidate's confidence is its best rule over the change set, `with` names
//! that rule's antecedent, and `support` is the largest raw count of commits a changed
//! path shares with it. A candidate is kept at support ≥ 3 and confidence ≥ 0.4.
//!
//! The read (at most four Git children per call, all within one time budget: 60 s, or
//! less when the caller asks, so a caller that waits less than 60 s is never left
//! behind by a read still running):
//!
//! - the history head is resolved to an object id and commit time (`git log -1`), and
//!   the cache is asked under it, so a call naming `HEAD` or `<sha>^` is served from the
//!   cache too;
//! - one `git rev-parse` asks whether the clone is shallow, where the root sits in its
//!   repository, and where the shallow file is; a shallow clone is `unavailable` (its
//!   history is cut, so every count would be a guess);
//! - `git --literal-pathspecs log --no-renames --no-merges -z --format=%x00%H%x00%ct
//!   --name-only --full-diff --since=<head time − 365 days> --max-count=2000 <head> --
//!   <paths>`, through [`gitdiff::command`] (the pinned isolation policy, unchanged)
//!   with `log.follow` and `log.showSignature` pinned off for this read only, streamed
//!   and killed at the budget. The names come back relative to the repository's top
//!   level, so a commit's size counts every file it touched, inside the root or not;
//!   only the names under the root are kept, made root-relative;
//! - a commit touching more than 30 files (a sweep, a vendoring, a formatter run) is
//!   skipped and counted;
//! - the co-change map holds at most 20,000 (changed path, candidate) pairs: when full,
//!   the pairs seen once are evicted first (a running count of them says whether an
//!   eviction can free anything, so a map full of repeated pairs is never rescanned),
//!   and a pair that still does not fit is refused; both are reported
//!   (`pairs_evicted`, `pairs_refused`), since either can lower a candidate's support.
//!
//! What is listed: the top 10 candidates by confidence, then support, then the most
//! recent shared commit, then path. Paths in the change set, secret paths
//! ([`crate::secretpath`]) and paths missing at the history head are dropped (one
//! `git cat-file --batch-check` over at most 200 ranked candidates). Lockfiles and
//! generated files are kept and tagged (`lockfile`, `generated`): they co-change for
//! mechanical reasons, which the caller weighs.
//!
//! The change set is root-relative, or with [`Query::top_relative`] relative to the
//! repository's top level (what `git status` lists, and so what `ground`'s working
//! changes carry): the root's place in its repository is then found on the filesystem
//! (the nearest `.git` above it, no Git child), the paths outside the root are dropped
//! and counted (`paths_outside_root`), and the rest are made root-relative, so both
//! conventions share one cache entry.
//!
//! Answers are cached by (root, history head object id, change set) in a 16-entry LRU
//! that only `serve` holds ([`crate::serve::resident_companions`]). How long an answer
//! is kept depends on why it was given: an `ok` answer until the LRU drops it; a
//! shallow clone's `unavailable` while the clone's shallow file exists (a stat on each
//! lookup, so `git fetch --unshallow` ends it at once, even when HEAD did not move); any
//! other `unavailable` (Git failed or timed out, a head that names no commit) for 30 s,
//! and not at all when the caller had cut the budget below 60 s, since a read cut short
//! is not the answer a full one would give. A cache-only lookup ([`Query::cache_only`],
//! what `ground` uses) never starts Git: it needs the head as a full object id and
//! answers `not_cached` on a miss.

use std::collections::{HashMap, HashSet};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, MutexGuard};
use std::time::{Duration, Instant};

use serde::Serialize;
use sha2::{Digest, Sha256};

use crate::gitdiff;

/// Most paths a change set may have; a larger one is `skipped`.
pub const MAX_PATHS: usize = 50;
/// The history window, in days before the history head's commit time.
pub const WINDOW_DAYS: i64 = 365;
/// Most commits read.
pub const MAX_COMMITS: usize = 2000;
/// A commit touching more files than this is skipped.
pub const MAX_COMMIT_FILES: usize = 30;
/// The recency weight halves every this many days.
pub const HALF_LIFE_DAYS: f64 = 180.0;
/// The least support (raw shared commits) a companion needs.
pub const MIN_SUPPORT: u32 = 3;
/// The least confidence a companion needs.
pub const MIN_CONFIDENCE: f64 = 0.4;
/// Most companions listed.
pub const TOP: usize = 10;
/// Most (changed path, candidate) pairs the co-change map holds.
pub const MAX_PAIRS: usize = 20_000;
/// Entries of the resident LRU.
pub const CACHE_ENTRIES: usize = 16;
/// How long an `unavailable` answer for a passing cause (Git failed or timed out) is
/// kept.
pub const TRANSIENT_TTL: Duration = Duration::from_secs(30);
/// Ranked candidates checked against the history head.
const MAX_CHECKED: usize = 200;
/// A longer path in the log is counted toward its commit's size and not kept.
const MAX_PATH_BYTES: usize = 4096;

/// Lockfile names (the file name, any directory).
const LOCKFILES: &[&str] = &[
    "Cargo.lock",
    "package-lock.json",
    "npm-shrinkwrap.json",
    "yarn.lock",
    "pnpm-lock.yaml",
    "bun.lock",
    "bun.lockb",
    "go.sum",
    "go.work.sum",
    "poetry.lock",
    "Pipfile.lock",
    "uv.lock",
    "pdm.lock",
    "Gemfile.lock",
    "composer.lock",
    "mix.lock",
    "Podfile.lock",
    "Package.resolved",
    "flake.lock",
    "gradle.lockfile",
    "packages.lock.json",
    "pubspec.lock",
    "deno.lock",
];

/// One companions request.
#[derive(Debug, Clone)]
pub struct Query<'a> {
    pub root: &'a Path,
    /// The change set, root-relative (or top-level relative with `top_relative`).
    pub paths: &'a [String],
    /// The paths are relative to the repository's top level (`git status`'s
    /// convention): those outside the root are dropped, the rest made root-relative.
    pub top_relative: bool,
    /// The time the whole read may take (default, and at most, 60 s). A caller that
    /// waits less passes less, so the answer always comes back before it gives up.
    pub budget: Option<Duration>,
    /// The revision whose history is read (default `HEAD`). A cache-only lookup needs
    /// a full object id.
    pub head: Option<&'a str>,
    /// Answer from the cache or `not_cached`; never start Git.
    pub cache_only: bool,
    /// Read a shallow clone's history instead of answering `unavailable`, bypassing the
    /// cache. For the co-change evaluation only (`scripts/bench/cochange.py`), whose
    /// fixtures are fetched at a pinned depth far past the commits it grades; no API
    /// path sets it.
    pub allow_shallow: bool,
}

/// One companion: a path that usually changes with the change set.
#[derive(Debug, Clone, Serialize, PartialEq)]
pub struct Companion {
    pub path: String,
    /// The best rule's recency-weighted confidence, four decimals.
    pub confidence: f64,
    /// The most commits one changed path shares with it.
    pub support: u32,
    /// The most recent commit it shares with the change set (UTC, RFC 3339).
    pub last_together: String,
    /// The changed path of the best rule.
    pub with: String,
    /// A generated file or a lockfile: it co-changes for mechanical reasons.
    pub generated: bool,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub lockfile: bool,
}

/// The answer.
#[derive(Debug, Clone, Serialize, PartialEq)]
pub struct Companions {
    /// Always `history`: these come from Git history, not from the code graph.
    pub basis: &'static str,
    /// `ok`, `unavailable` (no usable history: `reason` says why), `skipped` (the
    /// change set is empty or larger than 50 paths) or `not_cached` (a cache-only
    /// lookup missed).
    pub status: &'static str,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reason: Option<String>,
    /// The history head's object id, when it was resolved.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub head: Option<String>,
    /// Paths of the change set (under the root).
    pub paths: usize,
    /// Paths of a top-level relative change set outside the root, dropped.
    #[serde(skip_serializing_if = "is_zero")]
    pub paths_outside_root: usize,
    pub companions: Vec<Companion>,
    /// Candidates past both floors, before the secret, missing and top-10 cuts.
    pub candidates: usize,
    #[serde(skip_serializing_if = "is_zero")]
    pub dropped_secret: usize,
    #[serde(skip_serializing_if = "is_zero")]
    pub dropped_missing: usize,
    /// Candidates past the floors that were not checked against the head (and so not
    /// listed): more than 200 passed.
    #[serde(skip_serializing_if = "is_zero")]
    pub unchecked: usize,
    /// Commits read, and those skipped for touching more than 30 files.
    pub commits_read: usize,
    #[serde(skip_serializing_if = "is_zero")]
    pub commits_skipped_large: usize,
    /// The read stopped at 2000 commits: older history was not counted.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub commits_capped: bool,
    /// Pairs evicted from, and refused by, the full co-change map: supports may be
    /// lower than history says.
    #[serde(skip_serializing_if = "is_zero")]
    pub pairs_evicted: usize,
    #[serde(skip_serializing_if = "is_zero")]
    pub pairs_refused: usize,
    /// Served from the resident cache.
    pub cached: bool,
}

fn is_zero(n: &usize) -> bool {
    *n == 0
}

impl Companions {
    fn new(status: &'static str, paths: usize) -> Self {
        Companions {
            basis: "history",
            status,
            reason: None,
            head: None,
            paths,
            paths_outside_root: 0,
            companions: Vec::new(),
            candidates: 0,
            dropped_secret: 0,
            dropped_missing: 0,
            unchecked: 0,
            commits_read: 0,
            commits_skipped_large: 0,
            commits_capped: false,
            pairs_evicted: 0,
            pairs_refused: 0,
            cached: false,
        }
    }

    fn with_reason(status: &'static str, paths: usize, reason: impl Into<String>) -> Self {
        let mut c = Companions::new(status, paths);
        c.reason = Some(reason.into());
        c
    }
}

// ---------------------------------------------------------------------------
// The resident cache
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, PartialEq, Eq)]
struct CacheKey {
    root: PathBuf,
    head: String,
    paths: [u8; 32],
}

/// How long a cached answer holds.
#[derive(Debug, Clone, PartialEq, Eq)]
enum Keep {
    /// Until the LRU drops it (an `ok` answer).
    Always,
    /// While this file exists (a shallow clone's shallow file).
    WhileFile(PathBuf),
    /// Until this time (a passing failure).
    Until(Instant),
    /// Not stored (no resolved head, or a read the caller cut short).
    Never,
}

impl Keep {
    fn holds(&self) -> bool {
        match self {
            Keep::Always => true,
            Keep::WhileFile(p) => p.is_file(),
            Keep::Until(t) => Instant::now() < *t,
            Keep::Never => false,
        }
    }
}

type Entry = (CacheKey, Arc<Companions>, Keep);

/// The (root, history head, change set) LRU `serve` keeps.
pub struct Cache {
    cap: usize,
    entries: Mutex<Vec<Entry>>,
    hits: std::sync::atomic::AtomicU64,
    misses: std::sync::atomic::AtomicU64,
    stores: std::sync::atomic::AtomicU64,
}

impl Cache {
    pub fn new(cap: usize) -> Self {
        Cache {
            cap,
            entries: Mutex::new(Vec::new()),
            hits: Default::default(),
            misses: Default::default(),
            stores: Default::default(),
        }
    }

    fn lock(&self) -> MutexGuard<'_, Vec<Entry>> {
        self.entries.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// The answer under `key`, if it still holds; one that no longer does is dropped.
    fn get(&self, key: &CacheKey) -> Option<Arc<Companions>> {
        use std::sync::atomic::Ordering::Relaxed;
        let mut entries = self.lock();
        let found = entries.iter().position(|(k, _, _)| k == key);
        let Some(at) = found else {
            self.misses.fetch_add(1, Relaxed);
            return None;
        };
        let entry = entries.remove(at);
        if !entry.2.holds() {
            self.misses.fetch_add(1, Relaxed);
            return None;
        }
        let value = entry.1.clone();
        entries.push(entry);
        self.hits.fetch_add(1, Relaxed);
        Some(value)
    }

    fn put(&self, key: CacheKey, value: Arc<Companions>, keep: Keep) {
        if self.cap == 0 || keep == Keep::Never {
            return;
        }
        let mut entries = self.lock();
        entries.retain(|(k, _, _)| k != &key);
        entries.push((key, value, keep));
        let excess = entries.len().saturating_sub(self.cap);
        entries.drain(..excess);
        self.stores
            .fetch_add(1, std::sync::atomic::Ordering::Relaxed);
    }

    pub fn len(&self) -> usize {
        self.lock().len()
    }

    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    /// `$/stats`'s companions block.
    pub fn stats(&self) -> serde_json::Value {
        use std::sync::atomic::Ordering::Relaxed;
        serde_json::json!({
            "resident": self.len(),
            "max_entries": self.cap,
            "hits": self.hits.load(Relaxed),
            "misses": self.misses.load(Relaxed),
            "stores": self.stores.load(Relaxed),
        })
    }
}

fn paths_digest(paths: &[String]) -> [u8; 32] {
    let mut h = Sha256::new();
    for p in paths {
        h.update(p.as_bytes());
        h.update([0u8]);
    }
    h.finalize().into()
}

/// A full object id (SHA-1 or SHA-256 hex, lower case).
fn is_object_id(s: &str) -> bool {
    (s.len() == 40 || s.len() == 64) && s.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

/// `root`'s place in its repository, found on the filesystem: the path from the
/// nearest directory above it (itself included) holding a `.git`, with a trailing `/`,
/// or empty at the top. None when no `.git` is found.
fn root_prefix(root: &Path) -> Option<String> {
    let top = root
        .ancestors()
        .find(|d| crate::indexcache::has_own_git(d))?;
    let rel = root.strip_prefix(top).ok()?.to_str()?;
    let mut prefix = rel.replace(std::path::MAIN_SEPARATOR, "/");
    if !prefix.is_empty() {
        prefix.push('/');
    }
    Some(prefix)
}

// ---------------------------------------------------------------------------
// The request
// ---------------------------------------------------------------------------

/// The companions of `q.paths`, from `cache` when it holds them.
pub fn companions(q: &Query, cache: Option<&Cache>) -> Companions {
    let mut paths: Vec<String> = q
        .paths
        .iter()
        .map(|p| p.strip_prefix("./").unwrap_or(p).to_string())
        .filter(|p| !p.is_empty())
        .collect();
    let mut root = None;
    let mut outside = 0;
    // the prefix the paths were scoped with, for the read to check against Git's
    let mut scoped_with = None;
    if q.top_relative {
        let r = match std::fs::canonicalize(q.root) {
            Ok(r) => r,
            Err(e) => {
                return Companions::with_reason("unavailable", paths.len(), format!("root: {e}"));
            }
        };
        let prefix = root_prefix(&r).unwrap_or_default();
        let before = paths.len();
        paths = paths
            .into_iter()
            .filter_map(|p| {
                p.strip_prefix(prefix.as_str())
                    .filter(|rel| !rel.is_empty())
                    .map(str::to_string)
            })
            .collect();
        outside = before - paths.len();
        scoped_with = Some(prefix);
        root = Some(r);
    }
    let mut out = companions_scoped(q, cache, paths, root, scoped_with.as_deref());
    out.paths_outside_root = outside;
    out
}

fn companions_scoped(
    q: &Query,
    cache: Option<&Cache>,
    mut paths: Vec<String>,
    root: Option<PathBuf>,
    scoped_with: Option<&str>,
) -> Companions {
    paths.sort();
    paths.dedup();
    if paths.is_empty() {
        let why = if q.top_relative && !q.paths.is_empty() {
            "no path of the change set is under the root"
        } else {
            "the change set has no paths"
        };
        return Companions::with_reason("skipped", 0, why);
    }
    if paths.len() > MAX_PATHS {
        return Companions::with_reason(
            "skipped",
            paths.len(),
            format!("the change set has more than {MAX_PATHS} paths"),
        );
    }
    let root = match root.map_or_else(|| std::fs::canonicalize(q.root), Ok) {
        Ok(r) => r,
        Err(e) => {
            return Companions::with_reason("unavailable", paths.len(), format!("root: {e}"));
        }
    };
    let digest = paths_digest(&paths);
    let key_for = |head: &str| CacheKey {
        root: root.clone(),
        head: head.to_string(),
        paths: digest,
    };
    // a shallow read is never cached: its answer is not the one a normal call may give
    let cache = cache.filter(|_| !q.allow_shallow);
    let lookup = |head: &str| -> Option<Companions> {
        let hit = cache?.get(&key_for(head))?;
        let mut out = (*hit).clone();
        out.cached = true;
        Some(out)
    };
    if q.cache_only {
        // never Git: the head must already be an object id
        let hit = q.head.filter(|h| is_object_id(h)).and_then(lookup);
        return hit.unwrap_or_else(|| Companions::new("not_cached", paths.len()));
    }
    let budget = q.budget.unwrap_or(gitdiff::TIMEOUT).min(gitdiff::TIMEOUT);
    let read_ctx = ReadCtx {
        root: &root,
        deadline: Instant::now() + budget,
        // a read the caller cut short is not stored when it fails
        keep_failures: budget >= gitdiff::TIMEOUT,
    };
    // the head is resolved first, so a symbolic one is served from the cache too
    let (head, head_ct) = match q.head.filter(|h| is_object_id(h)) {
        Some(h) => (h.to_string(), None),
        None => match resolve(&read_ctx, q.head.unwrap_or("HEAD")) {
            Ok((h, ct)) => (h, Some(ct)),
            // no object id, so no key: not stored
            Err(e) => return Companions::with_reason("unavailable", paths.len(), e),
        },
    };
    if let Some(hit) = lookup(&head) {
        return hit;
    }
    let (mut out, keep) = read(
        &read_ctx,
        &paths,
        &head,
        head_ct,
        scoped_with,
        q.allow_shallow,
    );
    out.head = Some(head.clone());
    if let Some(cache) = cache {
        cache.put(key_for(&head), Arc::new(out.clone()), keep);
    }
    out
}

/// What one read shares: its root, its deadline, and whether a passing failure of it
/// is kept (for [`TRANSIENT_TTL`]).
struct ReadCtx<'a> {
    root: &'a Path,
    deadline: Instant,
    keep_failures: bool,
}

impl ReadCtx<'_> {
    fn transient(&self) -> Keep {
        if self.keep_failures {
            Keep::Until(Instant::now() + TRANSIENT_TTL)
        } else {
            Keep::Never
        }
    }

    /// The time left, or an error once the budget is spent.
    fn left(&self) -> Result<Duration, String> {
        let left = self.deadline.saturating_duration_since(Instant::now());
        if left.is_zero() {
            Err("the history read ran out of its time budget".into())
        } else {
            Ok(left)
        }
    }

    /// A small Git output within the budget: Ok(None) when Git exited with failure.
    fn git_small(&self, args: &[&str], cap: usize) -> Result<Option<Vec<u8>>, String> {
        let mut out = Vec::new();
        let ok = gitdiff::stream(
            self.root,
            gitdiff::Mode::Symbols,
            args,
            None,
            self.left()?,
            |chunk| {
                if out.len() + chunk.len() > cap {
                    return Err(format!("git {} printed more than {cap} bytes", args[0]));
                }
                out.extend_from_slice(chunk);
                Ok(())
            },
        )?;
        Ok(ok.then_some(out))
    }
}

/// Read the history at `head` (an object id; `head_ct` its commit time when known) and
/// say how long the answer holds.
fn read(
    rc: &ReadCtx,
    paths: &[String],
    head: &str,
    head_ct: Option<i64>,
    scoped_with: Option<&str>,
    allow_shallow: bool,
) -> (Companions, Keep) {
    let n = paths.len();
    let unavailable = |why: String| Companions::with_reason("unavailable", n, why);
    let transient = || rc.transient();
    let head_ct = match head_ct {
        Some(ct) => ct,
        None => match resolve(rc, head) {
            Ok((_, ct)) => ct,
            Err(e) => return (unavailable(e), transient()),
        },
    };
    let layout = rc.git_small(
        &[
            "rev-parse",
            "--is-shallow-repository",
            "--show-prefix",
            "--git-path",
            "shallow",
        ],
        8192,
    );
    let text = match layout {
        Ok(Some(out)) => String::from_utf8_lossy(&out).into_owned(),
        Ok(None) => return (unavailable("git rev-parse failed".into()), transient()),
        Err(e) => return (unavailable(e), transient()),
    };
    let mut lines = text.split('\n');
    let (shallow, prefix, shallow_file) = (
        lines.next().unwrap_or("") == "true",
        lines.next().unwrap_or("").to_string(),
        lines.next().unwrap_or(""),
    );
    if shallow && !allow_shallow {
        // held while the shallow file exists: unshallowing ends it at once
        let file = rc.root.join(shallow_file);
        let keep = if !shallow_file.is_empty() && file.is_file() {
            Keep::WhileFile(file)
        } else {
            transient()
        };
        return (
            unavailable("shallow clone: its history is cut".into()),
            keep,
        );
    }
    if let Some(scoped) = scoped_with
        && scoped != prefix
    {
        return (
            unavailable(format!(
                "the root's place in its repository is {prefix:?} for Git but {scoped:?} on the filesystem"
            )),
            transient(),
        );
    }
    let mut out = Companions::new("ok", n);
    let mut acc = Accum::new(paths, head_ct, MAX_PAIRS);
    let cutoff = head_ct - WINDOW_DAYS * 86_400;
    let since = format!("--since={cutoff}");
    let max_count = format!("--max-count={MAX_COMMITS}");
    // no --relative: the names come back from the top level, so a commit's size counts
    // the files it touched outside the root too; the parser keeps those under it
    let mut args: Vec<&str> = vec![
        "-c",
        "log.follow=false",
        "-c",
        "log.showSignature=false",
        "--literal-pathspecs",
        "log",
        "--no-renames",
        "--no-merges",
        "--no-show-signature",
        "-z",
        "--format=%x00%H%x00%ct",
        "--name-only",
        "--full-diff",
        &since,
        &max_count,
        "--end-of-options",
        head,
        "--",
    ];
    args.extend(paths.iter().map(String::as_str));
    let mut parser = LogParser {
        prefix,
        ..LogParser::default()
    };
    let left = match rc.left() {
        Ok(left) => left,
        Err(e) => return (unavailable(e), transient()),
    };
    let deadline = rc.deadline;
    let status = gitdiff::stream(
        rc.root,
        gitdiff::Mode::Symbols,
        &args,
        None,
        left,
        |chunk| {
            // the stream hands over chunks already read past its deadline: the counting
            // stops at the budget all the same
            if Instant::now() >= deadline {
                return Err("git log ran past the history read's time budget".into());
            }
            parser.feed(chunk, &mut acc);
            Ok(())
        },
    );
    match status {
        Ok(true) => parser.finish(&mut acc),
        Ok(false) => return (unavailable("git log failed".into()), transient()),
        Err(e) => return (unavailable(e), transient()),
    }
    out.commits_read = acc.commits_read;
    out.commits_skipped_large = acc.skipped_large;
    out.commits_capped = acc.commits_read + acc.skipped_large >= MAX_COMMITS;
    out.pairs_evicted = acc.evicted;
    out.pairs_refused = acc.refused;
    let ranked = acc.ranked();
    out.candidates = ranked.len();
    let mut kept = Vec::new();
    for c in ranked {
        if crate::secretpath::is_secret_path(&c.path) {
            out.dropped_secret += 1;
        } else {
            kept.push(c);
        }
    }
    out.unchecked = kept.len().saturating_sub(MAX_CHECKED);
    kept.truncate(MAX_CHECKED);
    match present_at(rc, head, &kept) {
        Ok(present) => {
            let before = kept.len();
            kept = kept
                .into_iter()
                .zip(present)
                .filter_map(|(c, p)| p.then_some(c))
                .collect();
            out.dropped_missing = before - kept.len();
        }
        Err(e) => return (unavailable(e), transient()),
    }
    kept.truncate(TOP);
    out.companions = kept;
    (out, Keep::Always)
}

/// The object id and commit time of `rev`.
fn resolve(rc: &ReadCtx, rev: &str) -> Result<(String, i64), String> {
    let out = rc.git_small(
        &[
            "log",
            "-1",
            "--no-show-signature",
            "--format=%H%x00%ct",
            "--end-of-options",
            rev,
            "--",
        ],
        256,
    )?;
    let Some(out) = out else {
        return Err(if rev == "HEAD" {
            "the repository has no commits".to_string()
        } else {
            format!("{rev} names no commit")
        });
    };
    let text = String::from_utf8_lossy(&out);
    let (sha, ct) = text
        .trim()
        .split_once('\0')
        .ok_or_else(|| format!("{rev} names no commit"))?;
    let ct = ct
        .trim()
        .parse::<i64>()
        .map_err(|_| format!("{rev}: unreadable commit time"))?;
    if !is_object_id(sha) {
        return Err(format!("{rev}: unreadable object id"));
    }
    Ok((sha.to_string(), ct))
}

/// Whether each candidate exists at `head` (`git cat-file --batch-check`, paths
/// relative to the root). A path with a line break cannot be asked and is taken as
/// missing.
fn present_at(rc: &ReadCtx, head: &str, cands: &[Companion]) -> Result<Vec<bool>, String> {
    if cands.is_empty() {
        return Ok(Vec::new());
    }
    let mut asked = Vec::new();
    let mut input = Vec::new();
    for (i, c) in cands.iter().enumerate() {
        if !c.path.contains('\n') {
            asked.push(i);
            input.extend_from_slice(format!("{head}:./{}\n", c.path).as_bytes());
        }
    }
    let mut present = vec![false; cands.len()];
    if asked.is_empty() {
        return Ok(present);
    }
    let mut buf = Vec::new();
    let ok = gitdiff::stream(
        rc.root,
        gitdiff::Mode::Symbols,
        &["cat-file", "--batch-check=%(objecttype)"],
        Some(input),
        rc.left()?,
        |chunk| {
            buf.extend_from_slice(chunk);
            Ok(())
        },
    )?;
    if !ok {
        return Err("git cat-file failed".into());
    }
    let lines: Vec<&[u8]> = buf
        .split(|b| *b == b'\n')
        .filter(|l| !l.is_empty())
        .collect();
    if lines.len() != asked.len() {
        return Err("git cat-file answered a different number of paths".into());
    }
    for (i, line) in asked.into_iter().zip(lines) {
        present[i] = !line.ends_with(b" missing");
    }
    Ok(present)
}

// ---------------------------------------------------------------------------
// The log and the counts
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, Copy, Default)]
struct PairStat {
    weight: f64,
    count: u32,
    last: i64,
}

/// The co-change counts of one read.
struct Accum {
    index: HashMap<String, u8>,
    names: Vec<String>,
    /// n(d), weighted.
    n: Vec<f64>,
    /// co(d, f) per candidate f.
    pairs: HashMap<Box<str>, Vec<(u8, PairStat)>>,
    pair_count: usize,
    /// Pairs seen once: what an eviction would free.
    singletons: usize,
    /// Evictions run (each a scan of the map).
    evict_scans: usize,
    cap: usize,
    head_ct: i64,
    cutoff: i64,
    commits_read: usize,
    skipped_large: usize,
    evicted: usize,
    refused: usize,
}

impl Accum {
    fn new(paths: &[String], head_ct: i64, cap: usize) -> Self {
        Accum {
            index: paths
                .iter()
                .enumerate()
                .map(|(i, p)| (p.clone(), i as u8))
                .collect(),
            names: paths.to_vec(),
            n: vec![0.0; paths.len()],
            pairs: HashMap::new(),
            pair_count: 0,
            singletons: 0,
            evict_scans: 0,
            cap,
            head_ct,
            cutoff: head_ct - WINDOW_DAYS * 86_400,
            commits_read: 0,
            skipped_large: 0,
            evicted: 0,
            refused: 0,
        }
    }

    fn weight(&self, ct: i64) -> f64 {
        let age_days = (self.head_ct - ct).max(0) as f64 / 86_400.0;
        0.5f64.powf(age_days / HALF_LIFE_DAYS)
    }

    /// One commit: its time, the paths kept, and how many paths it touched.
    fn commit(&mut self, ct: i64, files: &[String], touched: usize) {
        if ct < self.cutoff {
            return;
        }
        if touched > MAX_COMMIT_FILES {
            self.skipped_large += 1;
            return;
        }
        self.commits_read += 1;
        let w = self.weight(ct);
        let ds: Vec<u8> = files
            .iter()
            .filter_map(|f| self.index.get(f).copied())
            .collect();
        if ds.is_empty() {
            return;
        }
        for &d in &ds {
            self.n[d as usize] += w;
        }
        let mut seen = HashSet::new();
        for f in files {
            if self.index.contains_key(f) || !seen.insert(f.as_str()) {
                continue;
            }
            for &d in &ds {
                self.add(f, d, w, ct);
            }
        }
    }

    fn add(&mut self, f: &str, d: u8, w: f64, ct: i64) {
        if let Some(row) = self.pairs.get_mut(f)
            && let Some((_, s)) = row.iter_mut().find(|(e, _)| *e == d)
        {
            if s.count == 1 {
                self.singletons -= 1;
            }
            s.weight += w;
            s.count += 1;
            s.last = s.last.max(ct);
            return;
        }
        if self.pair_count >= self.cap {
            // a map of repeated pairs only is never rescanned: nothing would go
            if self.singletons > 0 {
                self.evict_singletons();
            }
            if self.pair_count >= self.cap {
                self.refused += 1;
                return;
            }
        }
        let stat = PairStat {
            weight: w,
            count: 1,
            last: ct,
        };
        self.pairs.entry(f.into()).or_default().push((d, stat));
        self.pair_count += 1;
        self.singletons += 1;
    }

    /// Drop every pair seen once.
    fn evict_singletons(&mut self) {
        let mut evicted = 0;
        self.pairs.retain(|_, row| {
            let before = row.len();
            row.retain(|(_, s)| s.count > 1);
            evicted += before - row.len();
            !row.is_empty()
        });
        self.pair_count -= evicted;
        self.evicted += evicted;
        self.singletons = 0;
        self.evict_scans += 1;
    }

    /// The candidates past both floors, ranked.
    fn ranked(&self) -> Vec<Companion> {
        let mut out: Vec<(Companion, i64)> = Vec::new();
        for (f, row) in &self.pairs {
            let mut best: Option<(f64, u32, &str)> = None;
            let mut support = 0;
            let mut last = i64::MIN;
            for (d, s) in row {
                let n = self.n[*d as usize];
                if n <= 0.0 {
                    continue;
                }
                let conf = (s.weight / n).min(1.0);
                let name = self.names[*d as usize].as_str();
                support = support.max(s.count);
                last = last.max(s.last);
                let better = match best {
                    None => true,
                    Some((bc, bn, bname)) => {
                        conf > bc
                            || (conf == bc && (s.count > bn || (s.count == bn && name < bname)))
                    }
                };
                if better {
                    best = Some((conf, s.count, name));
                }
            }
            let Some((conf, _, with)) = best else {
                continue;
            };
            if support < MIN_SUPPORT || conf < MIN_CONFIDENCE {
                continue;
            }
            let (generated, lockfile) = tags(f);
            out.push((
                Companion {
                    path: f.to_string(),
                    confidence: (conf * 10_000.0).round() / 10_000.0,
                    support,
                    last_together: rfc3339(last),
                    with: with.to_string(),
                    generated,
                    lockfile,
                },
                last,
            ));
        }
        out.sort_by(|(a, al), (b, bl)| {
            b.confidence
                .total_cmp(&a.confidence)
                .then(b.support.cmp(&a.support))
                .then(bl.cmp(al))
                .then(a.path.cmp(&b.path))
        });
        out.into_iter().map(|(c, _)| c).collect()
    }
}

/// (generated, lockfile) for a path.
fn tags(path: &str) -> (bool, bool) {
    let name = path.rsplit('/').next().unwrap_or(path);
    let lockfile = LOCKFILES.contains(&name);
    let generated = lockfile || crate::index::testkind::role(path) == "generated";
    (generated, lockfile)
}

fn rfc3339(ct: i64) -> String {
    chrono::DateTime::from_timestamp(ct, 0)
        .map(|t| t.to_rfc3339_opts(chrono::SecondsFormat::Secs, true))
        .unwrap_or_default()
}

/// The `-z` log stream: each commit is `\0<id>\0<time>\0`, then its paths, the first
/// after a line feed, each ended by `\0`. A path is never empty, so an empty token is
/// always the `%x00` that opens the next commit. Paths are relative to the repository's
/// top level: each counts toward its commit's size, and those under `prefix` (the
/// root's place, `dir/` or empty) are kept, made root-relative.
#[derive(Default)]
struct LogParser {
    prefix: String,
    token: Vec<u8>,
    overlong: bool,
    state: ParseState,
    ct: i64,
    files: Vec<String>,
    touched: usize,
    first: bool,
}

#[derive(Default, PartialEq, Eq)]
enum ParseState {
    #[default]
    Start,
    Id,
    Time,
    Paths,
}

impl LogParser {
    fn feed(&mut self, chunk: &[u8], acc: &mut Accum) {
        for part in chunk.split_inclusive(|b| *b == 0) {
            let (body, ends) = match part.split_last() {
                Some((0, body)) => (body, true),
                _ => (part, false),
            };
            if !self.overlong {
                if self.token.len() + body.len() > MAX_PATH_BYTES + 1 {
                    self.overlong = true;
                    self.token.clear();
                } else {
                    self.token.extend_from_slice(body);
                }
            }
            if ends {
                let token = std::mem::take(&mut self.token);
                let overlong = std::mem::replace(&mut self.overlong, false);
                self.token_end(&token, overlong, acc);
            }
        }
    }

    fn finish(&mut self, acc: &mut Accum) {
        if !self.token.is_empty() || self.overlong {
            let token = std::mem::take(&mut self.token);
            let overlong = std::mem::replace(&mut self.overlong, false);
            self.token_end(&token, overlong, acc);
        }
        self.end_commit(acc);
    }

    fn end_commit(&mut self, acc: &mut Accum) {
        if self.state == ParseState::Paths {
            acc.commit(self.ct, &self.files, self.touched);
        }
        self.files.clear();
        self.touched = 0;
    }

    fn token_end(&mut self, token: &[u8], overlong: bool, acc: &mut Accum) {
        if token.is_empty() && !overlong {
            self.end_commit(acc);
            self.state = ParseState::Id;
            return;
        }
        match self.state {
            ParseState::Start => {}
            ParseState::Id => self.state = ParseState::Time,
            ParseState::Time => {
                self.ct = std::str::from_utf8(token)
                    .ok()
                    .and_then(|t| t.trim().parse().ok())
                    .unwrap_or(i64::MIN);
                self.state = ParseState::Paths;
                self.first = true;
            }
            ParseState::Paths => {
                let name = if std::mem::replace(&mut self.first, false) {
                    token.strip_prefix(b"\n").unwrap_or(token)
                } else {
                    token
                };
                if name.is_empty() && !overlong {
                    return;
                }
                self.touched += 1;
                if overlong || self.touched > MAX_COMMIT_FILES {
                    return;
                }
                let Some(name) = name.strip_prefix(self.prefix.as_bytes()) else {
                    return;
                };
                if let Ok(name) = std::str::from_utf8(name)
                    && !name.is_empty()
                {
                    self.files.push(name.to_string());
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::process::Command;
    use tempfile::TempDir;

    const DAY: i64 = 86_400;
    const T0: i64 = 1_790_000_000;

    fn git(dir: &Path, args: &[&str], when: i64) {
        let date = format!("@{when} +0000");
        let out = Command::new("git")
            .arg("-C")
            .arg(dir)
            .args(args)
            .env("GIT_AUTHOR_DATE", &date)
            .env("GIT_COMMITTER_DATE", &date)
            .env("GIT_CONFIG_NOSYSTEM", "1")
            .env("GIT_CONFIG_GLOBAL", "/dev/null")
            .output()
            .unwrap();
        assert!(out.status.success(), "git {args:?}: {out:?}");
    }

    fn repo() -> TempDir {
        let dir = TempDir::new().unwrap();
        git(dir.path(), &["init", "-q"], T0);
        git(dir.path(), &["config", "user.email", "t@t"], T0);
        git(dir.path(), &["config", "user.name", "t"], T0);
        dir
    }

    /// One commit touching `files` (each rewritten), at `when`.
    fn commit(dir: &Path, files: &[&str], when: i64) {
        for f in files {
            let p = dir.join(f);
            std::fs::create_dir_all(p.parent().unwrap()).unwrap();
            let prev = std::fs::read_to_string(&p).unwrap_or_default();
            std::fs::write(&p, format!("{prev}{when}\n")).unwrap();
        }
        git(dir, &["add", "-A"], when);
        git(dir, &["commit", "-qm", "c"], when);
    }

    fn ask(dir: &Path, paths: &[&str], cache: Option<&Cache>) -> Companions {
        let paths: Vec<String> = paths.iter().map(|p| p.to_string()).collect();
        companions(
            &Query {
                root: dir,
                paths: &paths,
                head: None,
                cache_only: false,
                allow_shallow: false,
                top_relative: false,
                budget: None,
            },
            cache,
        )
    }

    fn listed(c: &Companions) -> Vec<&str> {
        c.companions.iter().map(|c| c.path.as_str()).collect()
    }

    #[test]
    fn four_of_five_commits_give_confidence_point_eight_and_support_four() {
        let dir = repo();
        for i in 0..4 {
            commit(dir.path(), &["a.go", "b.go"], T0 + i);
        }
        commit(dir.path(), &["a.go", "c.go"], T0 + 4);
        let out = ask(dir.path(), &["a.go"], None);
        assert_eq!(out.status, "ok", "{out:?}");
        assert_eq!(out.basis, "history");
        assert_eq!(out.commits_read, 5);
        assert_eq!(listed(&out), ["b.go"], "c.go has support 1: {out:?}");
        let b = &out.companions[0];
        assert_eq!(b.confidence, 0.8);
        assert_eq!(b.support, 4);
        assert_eq!(b.with, "a.go");
        assert_eq!(b.last_together, rfc3339(T0 + 3));
        assert!(!b.generated);
    }

    #[test]
    fn a_large_commit_is_skipped_and_support_two_dropped() {
        let dir = repo();
        for i in 0..3 {
            commit(dir.path(), &["a.go", "b.go"], T0 + i);
        }
        // support 2 at confidence 0.4: under the support floor
        for i in 3..5 {
            commit(dir.path(), &["a.go", "two.go"], T0 + i);
        }
        // a 40-file sweep touching a and b: ignored, so it moves neither n(a) nor b's
        // support (counted, b would read support 4 at 4/6)
        let sweep: Vec<String> = (0..38).map(|i| format!("sweep/f{i}.go")).collect();
        let mut files: Vec<&str> = sweep.iter().map(String::as_str).collect();
        files.extend(["a.go", "b.go"]);
        commit(dir.path(), &files, T0 + 5);
        let out = ask(dir.path(), &["a.go"], None);
        assert_eq!(out.status, "ok", "{out:?}");
        assert_eq!(
            (out.commits_read, out.commits_skipped_large),
            (5, 1),
            "{out:?}"
        );
        assert_eq!(listed(&out), ["b.go"], "{out:?}");
        assert_eq!(
            (out.companions[0].support, out.companions[0].confidence),
            (3, 0.6)
        );
    }

    #[test]
    fn a_file_deleted_at_head_is_dropped() {
        let dir = repo();
        for i in 0..3 {
            commit(dir.path(), &["a.go", "gone.go"], T0 + i);
        }
        std::fs::remove_file(dir.path().join("gone.go")).unwrap();
        commit(dir.path(), &["keep.go"], T0 + 3);
        let out = ask(dir.path(), &["a.go"], None);
        assert_eq!(out.status, "ok", "{out:?}");
        assert_eq!((out.candidates, out.dropped_missing), (1, 1), "{out:?}");
        assert!(out.companions.is_empty(), "{out:?}");
    }

    #[test]
    fn a_secret_companion_is_never_listed_and_a_lockfile_is_tagged() {
        let dir = repo();
        for i in 0..3 {
            commit(
                dir.path(),
                &[
                    "src/config.rs",
                    ".env",
                    "deploy/.env.production",
                    "Cargo.lock",
                ],
                T0 + i,
            );
        }
        let out = ask(dir.path(), &["src/config.rs"], None);
        assert_eq!(listed(&out), ["Cargo.lock"], "{out:?}");
        assert_eq!(out.dropped_secret, 2, "{out:?}");
        assert!(out.companions[0].generated && out.companions[0].lockfile);
        let json = serde_json::to_string(&out).unwrap();
        assert!(!json.contains(".env"), "{json}");
    }

    #[test]
    fn recency_weights_old_co_changes_down() {
        let dir = repo();
        // a and old co-changed three times a year ago; a and new three times this week,
        // with one recent solo commit of a: new outranks old
        for i in 0..3 {
            commit(dir.path(), &["a.go", "old.go"], T0 - 300 * DAY + i);
        }
        for i in 0..3 {
            commit(dir.path(), &["a.go", "new.go"], T0 + i);
        }
        commit(dir.path(), &["a.go"], T0 + 10);
        let out = ask(dir.path(), &["a.go"], None);
        assert_eq!(listed(&out), ["new.go"], "old.go falls under 0.4: {out:?}");
        let c = out.companions[0].confidence;
        assert!(c > 0.6 && c < 0.75, "{c}");
        // past the 365-day window nothing is counted
        let dir = repo();
        for i in 0..3 {
            commit(dir.path(), &["a.go", "old.go"], T0 - 400 * DAY + i);
        }
        commit(dir.path(), &["z.go"], T0);
        let out = ask(dir.path(), &["a.go"], None);
        assert_eq!(out.commits_read, 0, "{out:?}");
    }

    #[test]
    fn a_shallow_clone_is_unavailable() {
        let src = repo();
        for i in 0..4 {
            commit(src.path(), &["a.go", "b.go"], T0 + i);
        }
        let dst = TempDir::new().unwrap();
        let url = format!("file://{}", src.path().display());
        let clone = dst.path().join("c");
        let out = Command::new("git")
            .args(["clone", "-q", "--depth=1", &url])
            .arg(&clone)
            .output()
            .unwrap();
        assert!(out.status.success(), "{out:?}");
        let cache = Cache::new(CACHE_ENTRIES);
        let out = ask(&clone, &["a.go"], Some(&cache));
        assert_eq!(out.status, "unavailable", "{out:?}");
        assert!(
            out.reason.as_deref().unwrap().contains("shallow"),
            "{out:?}"
        );
        assert!(out.companions.is_empty());
        // the evaluation's opt-in reads it, past the cache: it is not what a normal call
        // may answer
        let paths = vec!["a.go".to_string()];
        let read = companions(
            &Query {
                root: &clone,
                paths: &paths,
                head: None,
                cache_only: false,
                allow_shallow: true,
                top_relative: false,
                budget: None,
            },
            Some(&cache),
        );
        assert_eq!((read.status, read.commits_read), ("ok", 1), "{read:?}");
        assert!(!read.cached);
        assert_eq!(ask(&clone, &["a.go"], Some(&cache)).status, "unavailable");
        // a full clone answers
        let out = ask(src.path(), &["a.go"], None);
        assert_eq!(listed(&out), ["b.go"]);
    }

    fn head_of(dir: &Path) -> String {
        let out = Command::new("git")
            .arg("-C")
            .arg(dir)
            .args(["rev-parse", "HEAD"])
            .output()
            .unwrap();
        String::from_utf8(out.stdout).unwrap().trim().to_string()
    }

    /// A query with every option at its default.
    fn query<'a>(root: &'a Path, paths: &'a [String]) -> Query<'a> {
        Query {
            root,
            paths,
            top_relative: false,
            budget: None,
            head: None,
            cache_only: false,
            allow_shallow: false,
        }
    }

    /// `companions` and the Git children it started.
    fn counted(q: &Query, cache: Option<&Cache>) -> (Companions, u64) {
        let call = crate::passcount::Call::begin();
        let out = companions(q, cache);
        (out, call.counts().get(crate::passcount::Pass::GitSpawns))
    }

    #[test]
    fn a_shallow_answer_is_cached_under_its_head_until_the_clone_is_unshallowed() {
        let src = repo();
        for i in 0..4 {
            commit(src.path(), &["a.go", "b.go"], T0 + i);
        }
        let dst = TempDir::new().unwrap();
        let url = format!("file://{}", src.path().display());
        let clone = dst.path().join("c");
        let out = Command::new("git")
            .args(["clone", "-q", "--depth=1", &url])
            .arg(&clone)
            .output()
            .unwrap();
        assert!(out.status.success(), "{out:?}");
        let head = head_of(&clone);
        let cache = Cache::new(CACHE_ENTRIES);
        let paths = vec!["a.go".to_string()];
        // ground's background fill names the head by its object id
        let filled = companions(
            &Query {
                head: Some(&head),
                ..query(&clone, &paths)
            },
            Some(&cache),
        );
        assert_eq!(filled.status, "unavailable", "{filled:?}");
        assert_eq!(filled.head.as_deref(), Some(head.as_str()));
        // ground's cache-only lookup then reads the shallow answer, starting no Git
        let lookup = Query {
            head: Some(&head),
            cache_only: true,
            ..query(&clone, &paths)
        };
        let (out, spawns) = counted(&lookup, Some(&cache));
        assert_eq!(
            (out.status, out.cached, spawns),
            ("unavailable", true, 0),
            "{out:?}"
        );
        assert!(
            out.reason.as_deref().unwrap().contains("shallow"),
            "{out:?}"
        );
        // a symbolic head costs one resolve, then the same entry answers
        let (out, spawns) = counted(&query(&clone, &paths), Some(&cache));
        assert_eq!(
            (out.status, out.cached, spawns),
            ("unavailable", true, 1),
            "{out:?}"
        );
        // unshallowed without moving HEAD: the shallow answer no longer holds
        let out = Command::new("git")
            .arg("-C")
            .arg(&clone)
            .args(["fetch", "-q", "--unshallow"])
            .output()
            .unwrap();
        assert!(out.status.success(), "{out:?}");
        assert_eq!(head_of(&clone), head);
        let (out, spawns) = counted(&lookup, Some(&cache));
        assert_eq!((out.status, spawns), ("not_cached", 0), "{out:?}");
        let out = companions(&query(&clone, &paths), Some(&cache));
        assert_eq!((out.status, out.cached), ("ok", false), "{out:?}");
        assert_eq!(listed(&out), ["b.go"]);
    }

    #[test]
    fn a_symbolic_or_parent_head_is_served_from_the_cache() {
        let dir = repo();
        for i in 0..3 {
            commit(dir.path(), &["a.go", "b.go"], T0 + i);
        }
        commit(dir.path(), &["z.go"], T0 + 3);
        let cache = Cache::new(CACHE_ENTRIES);
        let paths = vec!["a.go".to_string()];
        // impact symbol= names no head, impact scope=commit names <sha>^
        let parent = format!("{}^", head_of(dir.path()));
        for head in [None, Some(parent.as_str())] {
            let q = Query {
                head,
                ..query(dir.path(), &paths)
            };
            let (first, spawns) = counted(&q, Some(&cache));
            assert_eq!((first.status, first.cached), ("ok", false), "{first:?}");
            assert!(spawns >= 4, "{spawns}");
            // the second call resolves the head (one Git child) and reads no history
            let (again, spawns) = counted(&q, Some(&cache));
            assert_eq!((again.cached, spawns), (true, 1), "{head:?}: {again:?}");
            assert_eq!(listed(&again), ["b.go"]);
        }
    }

    #[test]
    fn a_failure_is_kept_briefly_and_a_read_cut_short_not_at_all() {
        let dir = repo();
        for i in 0..3 {
            commit(dir.path(), &["a.go", "b.go"], T0 + i);
        }
        let paths = vec!["a.go".to_string()];
        let cache = Cache::new(CACHE_ENTRIES);
        let lookup = |head: &str| {
            companions(
                &Query {
                    head: Some(head),
                    cache_only: true,
                    ..query(dir.path(), &paths)
                },
                Some(&cache),
            )
        };
        // an object id naming no commit: unavailable, and kept (for TRANSIENT_TTL)
        let bogus = "0".repeat(40);
        let out = companions(
            &Query {
                head: Some(&bogus),
                ..query(dir.path(), &paths)
            },
            Some(&cache),
        );
        assert_eq!(out.status, "unavailable", "{out:?}");
        let held = lookup(&bogus);
        assert_eq!(
            (held.status, held.cached),
            ("unavailable", true),
            "{held:?}"
        );
        // a read whose budget the caller cut, and which ran out, is not kept
        let head = head_of(dir.path());
        let out = companions(
            &Query {
                head: Some(&head),
                budget: Some(Duration::ZERO),
                ..query(dir.path(), &paths)
            },
            Some(&cache),
        );
        assert_eq!(out.status, "unavailable", "{out:?}");
        assert!(out.reason.as_deref().unwrap().contains("budget"), "{out:?}");
        assert_eq!(lookup(&head).status, "not_cached");
        // a passing failure lapses; an ok answer and a shallow one while its file stays
        let key = |h: &str| CacheKey {
            root: PathBuf::from("/r"),
            head: h.into(),
            paths: [0; 32],
        };
        let v = Arc::new(Companions::new("unavailable", 1));
        let c = Cache::new(4);
        c.put(
            key("past"),
            v.clone(),
            Keep::Until(Instant::now() - Duration::from_secs(1)),
        );
        c.put(
            key("future"),
            v.clone(),
            Keep::Until(Instant::now() + TRANSIENT_TTL),
        );
        c.put(key("never"), v.clone(), Keep::Never);
        let file = dir.path().join("marker");
        std::fs::write(&file, "").unwrap();
        c.put(key("file"), v.clone(), Keep::WhileFile(file.clone()));
        assert!(c.get(&key("past")).is_none());
        assert!(c.get(&key("future")).is_some());
        assert!(c.get(&key("never")).is_none());
        assert!(c.get(&key("file")).is_some());
        std::fs::remove_file(&file).unwrap();
        assert!(c.get(&key("file")).is_none());
        assert_eq!(c.len(), 1, "the lapsed entries are dropped");
    }

    #[test]
    fn a_full_map_of_repeated_pairs_is_not_rescanned() {
        let paths = vec!["a".to_string()];
        let mut acc = Accum::new(&paths, T0, 2);
        let one = |acc: &mut Accum, f: &[&str]| {
            let files: Vec<String> = f.iter().map(|s| s.to_string()).collect();
            acc.commit(T0, &files, files.len());
        };
        for _ in 0..2 {
            one(&mut acc, &["a", "x", "y"]);
        }
        for i in 0..1000 {
            let name = format!("z{i}");
            one(&mut acc, &["a", &name]);
        }
        assert_eq!((acc.refused, acc.evicted), (1000, 0));
        assert_eq!(acc.evict_scans, 0, "every refusal rescanned the full map");
        // a singleton arriving later can be evicted again: one scan frees it
        let mut acc = Accum::new(&paths, T0, 2);
        one(&mut acc, &["a", "x"]);
        one(&mut acc, &["a", "x"]);
        one(&mut acc, &["a", "s"]);
        one(&mut acc, &["a", "t"]);
        assert_eq!((acc.evicted, acc.evict_scans, acc.pair_count), (1, 1, 2));
    }

    #[test]
    fn a_subdirectory_commit_counts_files_outside_the_root_toward_its_size() {
        let dir = repo();
        for i in 0..3 {
            commit(dir.path(), &["app/a.go", "app/b.go"], T0 + i);
        }
        // a sweep that touches the root lightly: 2 files inside, 30 outside
        let outside: Vec<String> = (0..30).map(|i| format!("other/f{i}.go")).collect();
        let mut files: Vec<&str> = outside.iter().map(String::as_str).collect();
        files.extend(["app/a.go", "app/b.go"]);
        commit(dir.path(), &files, T0 + 3);
        let out = ask(&dir.path().join("app"), &["a.go"], None);
        assert_eq!(out.status, "ok", "{out:?}");
        assert_eq!(
            (out.commits_read, out.commits_skipped_large),
            (3, 1),
            "{out:?}"
        );
        assert_eq!(listed(&out), ["b.go"]);
        assert_eq!(out.companions[0].support, 3);
    }

    #[test]
    fn top_relative_paths_are_scoped_to_the_root_and_share_its_cache_entry() {
        let dir = repo();
        for i in 0..3 {
            commit(dir.path(), &["app/a.go", "app/b.go", "other/x.go"], T0 + i);
        }
        let root = dir.path().join("app");
        let head = head_of(dir.path());
        let cache = Cache::new(CACHE_ENTRIES);
        // ground's working changes: top-level relative, one outside the root
        let top = vec!["app/a.go".to_string(), "other/x.go".to_string()];
        let out = companions(
            &Query {
                top_relative: true,
                head: Some(&head),
                ..query(&root, &top)
            },
            Some(&cache),
        );
        assert_eq!(out.status, "ok", "{out:?}");
        assert_eq!((out.paths, out.paths_outside_root), (1, 1), "{out:?}");
        assert_eq!(listed(&out), ["b.go"], "{out:?}");
        // the same change set, root-relative (impact's convention): the same entry
        let rel = vec!["a.go".to_string()];
        let (out, spawns) = counted(
            &Query {
                head: Some(&head),
                ..query(&root, &rel)
            },
            Some(&cache),
        );
        assert_eq!((out.cached, spawns), (true, 0), "{out:?}");
        // and ground's cache-only lookup finds it, starting no Git
        let (out, spawns) = counted(
            &Query {
                top_relative: true,
                head: Some(&head),
                cache_only: true,
                ..query(&root, &top)
            },
            Some(&cache),
        );
        assert_eq!((out.status, out.cached, spawns), ("ok", true, 0), "{out:?}");
        assert_eq!(listed(&out), ["b.go"]);
        // nothing under the root: skipped, without Git
        let away = vec!["other/x.go".to_string()];
        let (out, spawns) = counted(
            &Query {
                top_relative: true,
                ..query(&root, &away)
            },
            Some(&cache),
        );
        assert_eq!(
            (out.status, out.paths_outside_root, spawns),
            ("skipped", 1, 0),
            "{out:?}"
        );
    }

    #[test]
    fn the_pair_cap_evicts_singletons_first_and_reports_the_cut() {
        let paths = vec!["a".to_string()];
        let mut acc = Accum::new(&paths, T0, 4);
        let one = |acc: &mut Accum, f: &[&str]| {
            let files: Vec<String> = f.iter().map(|s| s.to_string()).collect();
            acc.commit(T0, &files, files.len());
        };
        // keep: support 3; four singletons fill the map past its cap of 4
        for _ in 0..3 {
            one(&mut acc, &["a", "keep"]);
        }
        one(&mut acc, &["a", "s1", "s2", "s3"]);
        assert_eq!(acc.pair_count, 4);
        one(&mut acc, &["a", "s4"]);
        // the three singletons went, s4 came in
        assert_eq!(acc.evicted, 3);
        assert_eq!(acc.refused, 0);
        assert_eq!(acc.pair_count, 2);
        // fill with pairs seen twice: nothing to evict, so a new pair is refused
        let mut acc = Accum::new(&paths, T0, 2);
        for _ in 0..2 {
            one(&mut acc, &["a", "x", "y"]);
        }
        one(&mut acc, &["a", "z"]);
        assert_eq!((acc.evicted, acc.refused), (0, 1));
        let ranked = acc.ranked();
        assert!(ranked.is_empty(), "support 2 is under the floor");
    }

    #[test]
    fn the_z_log_parse_is_pinned() {
        // the bytes `git log -z --format=%x00%H%x00%ct --name-only` prints for two
        // commits, the first with a space and a line feed in a path name
        let h1 = "cf546e54a7fdcc3c42850f68b9a9135816839f3a";
        let h2 = "01b36e8b48d2deb1c35cefaadae5368f2e014324";
        let mut bytes = Vec::new();
        bytes.extend_from_slice(format!("\0{h1}\0{T0}\0\na\0c d\0n\nl\0").as_bytes());
        bytes.extend_from_slice(format!("\0{h2}\0{}\0\na\0b\0", T0 - 1).as_bytes());
        let paths = vec!["a".to_string()];
        // every split of the stream parses the same
        for cut in [1, 3, 7, bytes.len()] {
            let mut acc = Accum::new(&paths, T0, MAX_PAIRS);
            let mut p = LogParser::default();
            for chunk in bytes.chunks(cut) {
                p.feed(chunk, &mut acc);
            }
            p.finish(&mut acc);
            assert_eq!(acc.commits_read, 2);
            let mut seen: Vec<&str> = acc.pairs.keys().map(|k| &**k).collect();
            seen.sort();
            assert_eq!(seen, ["b", "c d", "n\nl"], "cut {cut}");
            assert!(acc.pairs["b"][0].1.last == T0 - 1);
            assert!(acc.n[0] > 1.99);
        }
        // a commit past 30 paths is counted large however its paths arrive
        let mut big = format!("\0{h1}\0{T0}\0\n").into_bytes();
        for i in 0..31 {
            big.extend_from_slice(format!("f{i}\0").as_bytes());
        }
        big.extend_from_slice(b"a\0");
        let mut acc = Accum::new(&paths, T0, MAX_PAIRS);
        let mut p = LogParser::default();
        p.feed(&big, &mut acc);
        p.finish(&mut acc);
        assert_eq!((acc.commits_read, acc.skipped_large), (0, 1));
    }

    #[test]
    fn a_cache_only_lookup_never_spawns_git() {
        let dir = repo();
        for i in 0..3 {
            commit(dir.path(), &["a.go", "b.go"], T0 + i);
        }
        let cache = Cache::new(CACHE_ENTRIES);
        let paths = vec!["a.go".to_string()];
        let head = String::from_utf8(
            Command::new("git")
                .arg("-C")
                .arg(dir.path())
                .args(["rev-parse", "HEAD"])
                .output()
                .unwrap()
                .stdout,
        )
        .unwrap()
        .trim()
        .to_string();
        let lookup = |head: Option<&str>| {
            let call = crate::passcount::Call::begin();
            let out = companions(
                &Query {
                    root: dir.path(),
                    paths: &paths,
                    head,
                    cache_only: true,
                    allow_shallow: false,
                    top_relative: false,
                    budget: None,
                },
                Some(&cache),
            );
            let spawns = call.counts().get(crate::passcount::Pass::GitSpawns);
            (out, spawns)
        };
        // a miss, and a symbolic head it cannot resolve without Git: both not_cached
        for head in [Some(head.as_str()), Some("HEAD"), None] {
            let (out, spawns) = lookup(head);
            assert_eq!(out.status, "not_cached", "{out:?}");
            assert_eq!(spawns, 0);
        }
        // a fill (it spawns Git), then the same lookup hits without spawning
        let call = crate::passcount::Call::begin();
        let filled = ask(dir.path(), &["a.go"], Some(&cache));
        assert!(call.counts().get(crate::passcount::Pass::GitSpawns) >= 3);
        drop(call);
        assert_eq!(filled.head.as_deref(), Some(head.as_str()));
        assert!(!filled.cached);
        let (out, spawns) = lookup(Some(&head));
        assert_eq!(spawns, 0);
        assert!(out.cached);
        assert_eq!(listed(&out), ["b.go"]);
        // the change set is part of the key, in any order
        let paths2 = vec!["b.go".to_string()];
        let out = companions(
            &Query {
                root: dir.path(),
                paths: &paths2,
                head: Some(&head),
                cache_only: true,
                allow_shallow: false,
                top_relative: false,
                budget: None,
            },
            Some(&cache),
        );
        assert_eq!(out.status, "not_cached");
    }

    #[test]
    fn the_cache_is_a_bounded_lru() {
        let cache = Cache::new(2);
        let key = |h: &str| CacheKey {
            root: PathBuf::from("/r"),
            head: h.into(),
            paths: [0; 32],
        };
        let v = Arc::new(Companions::new("ok", 1));
        cache.put(key("a"), v.clone(), Keep::Always);
        cache.put(key("b"), v.clone(), Keep::Always);
        assert!(cache.get(&key("a")).is_some()); // a is now the most recent
        cache.put(key("c"), v.clone(), Keep::Always);
        assert!(cache.get(&key("b")).is_none());
        assert!(cache.get(&key("a")).is_some());
        assert!(cache.get(&key("c")).is_some());
        assert_eq!(cache.len(), 2);
    }

    #[test]
    fn oversized_and_empty_change_sets_are_skipped_without_git() {
        let dir = repo();
        let call = crate::passcount::Call::begin();
        let many: Vec<String> = (0..51).map(|i| format!("f{i}")).collect();
        let many: Vec<&str> = many.iter().map(String::as_str).collect();
        let out = ask(dir.path(), &many, None);
        assert_eq!((out.status, out.paths), ("skipped", 51));
        let out = ask(dir.path(), &[], None);
        assert_eq!(out.status, "skipped");
        assert_eq!(call.counts().get(crate::passcount::Pass::GitSpawns), 0);
    }

    #[test]
    fn a_subdirectory_root_reads_root_relative_paths() {
        let dir = repo();
        for i in 0..3 {
            commit(dir.path(), &["app/a.go", "app/b.go", "other/x.go"], T0 + i);
        }
        let out = ask(&dir.path().join("app"), &["a.go"], None);
        assert_eq!(out.status, "ok", "{out:?}");
        assert_eq!(
            listed(&out),
            ["b.go"],
            "outside the root is not listed: {out:?}"
        );
    }

    #[test]
    fn a_named_head_reads_history_up_to_it() {
        let dir = repo();
        for i in 0..3 {
            commit(dir.path(), &["a.go", "b.go"], T0 + i);
        }
        commit(dir.path(), &["a.go", "c.go"], T0 + 3);
        commit(dir.path(), &["a.go", "c.go"], T0 + 4);
        commit(dir.path(), &["a.go", "c.go"], T0 + 5);
        let paths = vec!["a.go".to_string()];
        let at = |head: &str| {
            companions(
                &Query {
                    root: dir.path(),
                    paths: &paths,
                    head: Some(head),
                    cache_only: false,
                    allow_shallow: false,
                    top_relative: false,
                    budget: None,
                },
                None,
            )
        };
        assert_eq!(listed(&at("HEAD~3")), ["b.go"]);
        assert_eq!(at("HEAD~3").commits_read, 3);
        assert_eq!(listed(&at("HEAD")).len(), 2);
        let bad = at("no-such-rev");
        assert_eq!(bad.status, "unavailable", "{bad:?}");
    }
}
