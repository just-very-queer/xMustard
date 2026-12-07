//! Revision-aware reads and history search (WS-52, PAR-FRESH-10 and PAR-RET-08).
//!
//! `search rev=` and `explain rev=` read a committed tree through Git's object
//! database, never a checkout: one `git ls-tree -r -z --full-tree <commit>` lists the
//! tree and each admitted blob is read with `git cat-file blob <oid>`, both under
//! `gitdiff`'s isolation policy (no hooks, no fsmonitor, no repository configuration,
//! every `GIT_*`/`XMUSTARD_*` variable scrubbed) and both bounded by a byte cap and a
//! wall-clock timeout. Nothing is written to the worktree or the index.
//!
//! A ranked page needs the index, which describes the working tree, so `rev=` cannot
//! rank: the hybrid at a revision lists the tree's files with their declaration names
//! and says so in `degradations`. The two scan modes (`exact`, `regex`) scan the
//! revision's blobs directly with `exactscan`, so their spans are real occurrences at
//! that revision, not a file listing.
//!
//! History search (`search mode=commits|diff`) is Go's (`workspaceops/history_search.go`):
//! it is one bounded `git log` and needs no index or parse, so a Rust round trip would
//! add a process for nothing.

use std::path::Path;

use serde::Serialize;
use serde_json::{Value, json};

use crate::exactscan;
use crate::gitdiff;

/// Wall-clock bound on each Git child of a revision read.
pub const GIT_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(30);

/// The timeout `Repository` actually uses. Production is `GIT_TIMEOUT`;
/// `XMUSTARD_REVISION_TEST_TIMEOUT_MS` lowers it so a test that proves the bound costs a
/// second rather than half a minute. The variable is honoured in every build, not only
/// `cfg(test)`, because an integration test links the library without the test cfg and
/// would otherwise silently wait the full timeout while asserting it was bounded. It is
/// one of the `XMUSTARD_*` variables `gitdiff` scrubs, so no Git child sees it.
fn git_timeout() -> std::time::Duration {
    if let Some(ms) = std::env::var("XMUSTARD_REVISION_TEST_TIMEOUT_MS")
        .ok()
        .and_then(|v| v.parse::<u64>().ok())
        .filter(|ms| *ms > 0)
    {
        return std::time::Duration::from_millis(ms);
    }
    GIT_TIMEOUT
}

/// Bytes one `git ls-tree -r` listing may print: a repository past this many path
/// bytes is refused rather than buffered whole.
pub const MAX_LISTING_BYTES: usize = 32 << 20;

/// The exit code the CLI uses for a revision the caller named and Git could not
/// resolve (unknown revision, malformed expression). `xmustard-core` maps every
/// `RevisionError` to this, so the Go bridge reports it as a `Refusal` (a 400, not a
/// 500) and the reason reaches the caller.
pub const REFUSED_EXIT: i32 = 2;

/// Bytes one file read from the object database may be; past this it is listed as
/// oversized and not read, matching the scan lane's per-file ceiling.
pub const MAX_FILE_BYTES: u64 = 8 << 20;

/// The longest revision expression (`gitdiff::MaxRefLen`).
const MAX_REV_LEN: usize = 256;

/// Why a revision read could not be answered. The first three are caller input (an
/// unknown revision, a malformed one, a malformed scan pattern) and the CLI maps them
/// to `REFUSED_EXIT` so the Go bridge answers 400; the last is a real failure.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RevisionError {
    /// The revision does not name a commit here.
    UnknownRevision(String),
    /// The revision shape was refused before Git saw it.
    BadRevision(String),
    /// The caller's query is not one this read can honour: a scan pattern its matcher
    /// refuses, or a path that is a secret path and is never read.
    BadQuery(String),
    /// The repository (or Git itself) could not answer.
    Git(String),
}

impl std::fmt::Display for RevisionError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            RevisionError::UnknownRevision(r) => write!(f, "revision {r:?} does not name a commit"),
            RevisionError::BadRevision(r) => write!(f, "revision {r:?} is not a commit expression"),
            RevisionError::BadQuery(m) => f.write_str(m),
            RevisionError::Git(m) => f.write_str(m),
        }
    }
}

impl RevisionError {
    /// Whether the error is the caller's input (a 400) rather than a failure (a 500).
    pub fn is_client_input(&self) -> bool {
        matches!(
            self,
            RevisionError::UnknownRevision(_)
                | RevisionError::BadRevision(_)
                | RevisionError::BadQuery(_)
        )
    }
}

/// One entry of `git ls-tree -r`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct TreeEntry {
    pub mode: String,
    pub oid: String,
    pub path: String,
}

/// A repository this process may read through the object database.
pub struct Repository<'a> {
    root: &'a Path,
}

impl<'a> Repository<'a> {
    /// The repository rooted at `root` (the workspace root; Git resolves `.git`).
    pub fn open(root: &'a Path) -> Repository<'a> {
        Repository { root }
    }

    /// Resolve `rev` to a full commit id, refusing a shape Git must not see and a name
    /// that does not resolve.
    ///
    /// A quiet non-zero exit (Git's `--verify --quiet` answer for a name that does not
    /// resolve) is `UnknownRevision`, the caller's input. A stream failure — a spawn
    /// error, a timeout, a broken pipe — is `Git`, a server-side failure, never a 400.
    /// A workspace that is not a repository exits non-zero exactly like an unknown name,
    /// so that one case is told apart by asking Git whether it is in a repository at all;
    /// the extra child runs only on the failure path.
    pub fn resolve(&self, rev: &str) -> Result<String, RevisionError> {
        let rev = rev.trim();
        if rev.is_empty() || rev.len() > MAX_REV_LEN || rev.starts_with('-') {
            return Err(RevisionError::BadRevision(rev.to_string()));
        }
        if rev.chars().any(|c| c.is_whitespace() || c.is_control()) {
            return Err(RevisionError::BadRevision(rev.to_string()));
        }
        let spec = format!("{rev}^{{commit}}");
        let out = match self.run(
            &[
                "rev-parse",
                "--verify",
                "--quiet",
                "--end-of-options",
                spec.as_str(),
            ],
            256,
        )? {
            Some((out, _)) => out,
            None => {
                // the quiet exit is either "no such commit" or "not a repository": only
                // the first is the caller's answer
                return match self.is_repository() {
                    Ok(true) => Err(RevisionError::UnknownRevision(rev.to_string())),
                    Ok(false) => Err(RevisionError::Git(
                        "the workspace is not a Git repository".to_string(),
                    )),
                    Err(cause) => Err(RevisionError::Git(cause)),
                };
            }
        };
        let sha = String::from_utf8_lossy(&out).trim().to_string();
        if sha.is_empty() {
            return Err(RevisionError::UnknownRevision(rev.to_string()));
        }
        Ok(sha)
    }

    /// Whether `root` is inside a Git repository at all. It answers the failure path
    /// only, so a healthy read never pays for it. A spawn failure or a timeout is returned
    /// as itself rather than read as "not a repository", so the caller's 500 names the real
    /// cause.
    fn is_repository(&self) -> Result<bool, String> {
        gitdiff::stream(
            self.root,
            gitdiff::Mode::Symbols,
            &["rev-parse", "--git-dir"],
            None,
            git_timeout(),
            |_| Ok(()),
        )
    }

    /// One file's bytes at `commit`, refusing a secret path and a file past
    /// `MAX_FILE_BYTES`. `Ok(None)` when the path is not in the tree at that commit.
    /// A stream failure (a spawn error or the timeout) is `Git`, not a missing path: a
    /// Git that cannot answer is not the same answer as "no such file".
    pub fn read_file(&self, commit: &str, path: &str) -> Result<Option<Vec<u8>>, RevisionError> {
        match self.read_file_capped(commit, path)? {
            Some((bytes, _)) => Ok(Some(bytes)),
            None => Ok(None),
        }
    }

    /// `read_file`, also reporting whether the blob was clipped at `MAX_FILE_BYTES`: a
    /// blob past the ceiling is scanned as its first `MAX_FILE_BYTES` bytes, and the
    /// caller states that rather than reporting the prefix as the whole file.
    pub fn read_file_capped(
        &self,
        commit: &str,
        path: &str,
    ) -> Result<Option<(Vec<u8>, bool)>, RevisionError> {
        if crate::secretpath::is_secret_path(path) {
            // the caller named the path, so refusing it is their input (a 400), not a
            // server failure; a secret path is never read whatever the caller asks
            return Err(RevisionError::BadQuery(format!(
                "{path} is a secret path and was not read"
            )));
        }
        let spec = format!("{commit}:{path}");
        // `None` is only Git's quiet non-zero exit for a path not in the tree: that is an
        // answer ("no such path"), not a failure. A stream error (spawn failure, timeout,
        // broken pipe) is `Git`: the caller answers 500, never 404 for a file that exists.
        match self.run(
            &["cat-file", "blob", spec.as_str()],
            MAX_FILE_BYTES as usize,
        )? {
            Some((body, clipped)) => Ok(Some((body, clipped))),
            None => Ok(None),
        }
    }

    /// The first `keep` blobs in `commit`'s tree, in Git's order, and the number of blobs
    /// the tree holds. A submodule and a directory are not blobs and are not counted.
    ///
    /// The listing STREAMS: each chunk is split on NUL and parsed record by record, so
    /// the heap is `keep` entries plus one record's bytes, not the whole listing. A tree
    /// of a million paths therefore costs a page of entries, not its 32 MiB of text.
    pub fn list_tree_capped(
        &self,
        commit: &str,
        keep: usize,
    ) -> Result<(Vec<TreeEntry>, usize), RevisionError> {
        let mut lister = TreeLister::new(keep);
        let status = gitdiff::stream(
            self.root,
            gitdiff::Mode::Symbols,
            &["ls-tree", "-r", "-z", "--full-tree", commit],
            None,
            git_timeout(),
            |chunk| {
                lister.feed(chunk);
                Ok(())
            },
        )
        .map_err(RevisionError::Git)?;
        if !status {
            // a listing that failed is not a tree with no blobs: the caller must not read
            // an empty page as "the revision has no files"
            return Err(RevisionError::Git(
                "git ls-tree exited nonzero: the revision's tree could not be listed".to_string(),
            ));
        }
        Ok((lister.entries, lister.total))
    }

    /// Every blob in `commit`'s tree, in Git's order.
    pub fn list_tree(&self, commit: &str) -> Result<Vec<TreeEntry>, RevisionError> {
        self.list_tree_capped(commit, usize::MAX).map(|(e, _)| e)
    }

    /// Run a Git child with `gitdiff`'s isolation policy under `GIT_TIMEOUT` and a
    /// `cap`-byte stdout bound. `Some(bytes)` is the child's output and its `bool`
    /// reports whether the cap clipped it, so a caller states a truncated page rather than
    /// failing it. `None` is the child's quiet non-zero exit with no output — Git's answer
    /// for a name or path it does not hold — which the caller maps to its own "not here".
    /// A spawn error, a timeout, or a non-zero exit that printed something (a child killed
    /// mid-stream, a broken object) is `Git`, never a shorter-than-real answer.
    fn run(&self, args: &[&str], cap: usize) -> Result<Option<(Vec<u8>, bool)>, RevisionError> {
        let mut out = Vec::new();
        let mut clipped = false;
        let status = gitdiff::stream(
            self.root,
            gitdiff::Mode::Symbols,
            args,
            None,
            git_timeout(),
            |chunk| {
                let room = cap.saturating_sub(out.len());
                if room == 0 {
                    clipped = true;
                    return Ok(());
                }
                if chunk.len() > room {
                    out.extend_from_slice(&chunk[..room]);
                    clipped = true;
                    return Ok(());
                }
                out.extend_from_slice(chunk);
                Ok(())
            },
        )
        .map_err(RevisionError::Git)?;
        if !status {
            // a quiet non-zero exit with no output is Git's "not here" answer; one that
            // printed first (killed mid-stream, a broken object) is a failure, never a
            // shorter-than-real file
            if out.is_empty() {
                return Ok(None);
            }
            return Err(RevisionError::Git(format!(
                "git {} exited nonzero after printing {} bytes",
                args.first().copied().unwrap_or(""),
                out.len()
            )));
        }
        Ok(Some((out, clipped)))
    }
}

/// One `git ls-tree -r -z` listing, parsed as it streams: records are NUL-separated, so
/// a record split across two chunks is completed before it is parsed. The longest
/// accepted record is `MAX_RECORD_BYTES`; a longer one is counted and skipped, never
/// buffered.
struct TreeLister {
    keep: usize,
    entries: Vec<TreeEntry>,
    total: usize,
    /// The bytes of a record that has not yet seen its NUL.
    partial: Vec<u8>,
    /// A record past MAX_RECORD_BYTES is being consumed and discarded to its NUL.
    discarding: bool,
    /// True past the byte cap: further chunks are counted as nothing and dropped.
    over_budget: bool,
    read: usize,
}

/// The longest accepted record (a tree path plus its 40- or 64-byte object id).
const MAX_RECORD_BYTES: usize = 16 << 10;

impl TreeLister {
    fn new(keep: usize) -> TreeLister {
        TreeLister {
            keep,
            entries: Vec::new(),
            total: 0,
            partial: Vec::new(),
            discarding: false,
            over_budget: false,
            read: 0,
        }
    }

    fn feed(&mut self, chunk: &[u8]) {
        if self.over_budget {
            return;
        }
        self.read = self.read.saturating_add(chunk.len());
        if self.read > MAX_LISTING_BYTES {
            self.over_budget = true;
            return;
        }
        let mut rest = chunk;
        loop {
            let Some(nul) = rest.iter().position(|b| *b == 0) else {
                // no terminator in this chunk: it is part of the pending record
                if !self.discarding {
                    let room = MAX_RECORD_BYTES.saturating_sub(self.partial.len());
                    if rest.len() <= room {
                        self.partial.extend_from_slice(rest);
                    } else {
                        // the pending record is past the cap: discard it to its NUL
                        self.partial.clear();
                        self.discarding = true;
                    }
                }
                return;
            };
            let head = &rest[..nul];
            if self.discarding {
                // an over-long record's terminator ends the discard; it was one record
                self.discarding = false;
                self.total += 1;
            } else {
                let room = MAX_RECORD_BYTES.saturating_sub(self.partial.len());
                if head.len() <= room {
                    self.partial.extend_from_slice(head);
                    let record = std::mem::take(&mut self.partial);
                    self.record(&record);
                } else {
                    // too long to keep: count it as one record and move on
                    self.partial.clear();
                    self.total += 1;
                }
            }
            rest = &rest[nul + 1..];
            if rest.is_empty() {
                return;
            }
        }
    }

    /// Parse one complete NUL-terminated record:
    /// `<mode> SP <type> SP <oid> TAB <path>`.
    fn record(&mut self, rec: &[u8]) {
        if rec.is_empty() {
            return;
        }
        let Some(tab) = rec.iter().position(|b| *b == b'\t') else {
            return;
        };
        let mut parts = rec[..tab].split(|b| *b == b' ');
        let (Some(mode), Some(kind), Some(oid)) = (parts.next(), parts.next(), parts.next()) else {
            return;
        };
        // only blobs are files; a submodule (commit) or directory is not read here
        if kind != b"blob" {
            return;
        }
        self.total += 1;
        if self.entries.len() >= self.keep {
            return;
        }
        self.entries.push(TreeEntry {
            mode: String::from_utf8_lossy(mode).into_owned(),
            oid: String::from_utf8_lossy(oid).into_owned(),
            path: String::from_utf8_lossy(&rec[tab + 1..]).into_owned(),
        });
    }
}

// ---------------------------------------------------------------------------
// revision-aware file reads for search and explain
// ---------------------------------------------------------------------------

/// The result a `rev=` explain answers.
#[derive(Debug, Clone, Serialize)]
pub struct RevisionExplain {
    pub workspace_id: String,
    pub path: String,
    pub rev: String,
    pub commit: String,
    pub role: String,
    pub line_count: usize,
    pub import_count: usize,
    pub detected_symbols: Vec<String>,
    pub symbol_source: String,
    pub evidence_source: String,
    pub selection_reason: String,
    pub summary: String,
    pub generated_at: String,
}

/// The fields `explain rev=` reports for one file. `None` when the path is not in the
/// tree at that revision.
pub fn explain_at(
    root: &Path,
    workspace_id: &str,
    rev: &str,
    path: &str,
) -> Result<Option<RevisionExplain>, RevisionError> {
    let repo = Repository::open(root);
    let commit = repo.resolve(rev)?;
    let Some(bytes) = repo.read_file(&commit, path)? else {
        return Ok(None);
    };
    let content = String::from_utf8_lossy(&bytes);
    let (symbols, engine) = revision_symbols(path, &content);
    let role = crate::repomap::public_file_role(path)
        .unwrap_or("source")
        .to_string();
    let line_count = content.lines().count();
    let import_count = count_import_like_lines(&content);
    Ok(Some(RevisionExplain {
        workspace_id: workspace_id.to_string(),
        path: path.to_string(),
        rev: rev.to_string(),
        commit,
        role: role.clone(),
        line_count,
        import_count,
        detected_symbols: symbols.clone(),
        symbol_source: engine,
        evidence_source: "git_object_database".to_string(),
        selection_reason: format!(
            "read `{path}` at {rev} through Git's object database, never the working tree"
        ),
        summary: format!(
            "{path} at {rev} is a {role} file with {line_count} line(s), {import_count} \
             import/reference line(s) and {} declaration name(s).",
            symbols.len()
        ),
        generated_at: chrono::Utc::now().to_rfc3339(),
    }))
}

/// The declaration names of `content` at a revision, extracted exactly as the
/// working-tree read extracts them (`repomap::extract_source_symbols`: tree-sitter when
/// the language has a grammar, its legacy regexes otherwise), so a `rev=` explain names
/// the same declarations its working-tree twin would.
fn revision_symbols(path: &str, content: &str) -> (Vec<String>, String) {
    let out = crate::repomap::extract_source_symbols(path, content, 8);
    let symbols: Vec<String> = out.symbols.into_iter().map(|s| s.symbol).collect();
    if symbols.is_empty() {
        return (symbols, "none".to_string());
    }
    let engine = match out.engine {
        "tree_sitter" | "regex" => out.engine,
        _ => "none",
    };
    (symbols, engine.to_string())
}

fn count_import_like_lines(content: &str) -> usize {
    content
        .lines()
        .filter(|line| {
            let trimmed = line.trim_start();
            trimmed.starts_with("import ")
                || trimmed.starts_with("from ")
                || trimmed.starts_with("use ")
                || trimmed.starts_with("mod ")
                || trimmed.starts_with("require(")
                || (trimmed.starts_with("const ") && trimmed.contains("require("))
        })
        .count()
}

/// What a `rev=` ranked page filters by. `query` is matched against a file's path and
/// its declaration names; `path_glob` and `lang` are the same filters the working-tree
/// hybrid applies, so a revision page cannot silently answer a wider corpus than the
/// caller asked for.
pub struct SearchAt<'a> {
    pub query: &'a str,
    pub path_glob: Option<&'a str>,
    pub lang: Option<&'a str>,
    pub offset: usize,
    pub limit: usize,
}

/// The most admitted files one `rev=` ranked page reads to filter by `query`. Reading a
/// blob is one Git child, so the cap bounds a call's children; a page that reaches it
/// says so rather than claiming the tree was searched.
const MAX_SEARCH_AT_READS: usize = 400;

/// The revision tree as a `search` answer: every admitted blob that the query matches
/// becomes a `file` hit with its line range and first few declaration names. No
/// ranking is claimed; the `degradations` say the index describes the working tree, so
/// a revision page is a filtered file listing. `path_glob` and `lang` are applied, and
/// `query` is matched (case-insensitively) against the path and the declaration names.
pub fn search_at(
    root: &Path,
    workspace_id: &str,
    rev: &str,
    opts: &SearchAt<'_>,
) -> Result<Value, RevisionError> {
    let repo = Repository::open(root);
    let commit = repo.resolve(rev)?;
    let limit = opts.limit.clamp(1, 200);
    let glob = opts
        .path_glob
        .filter(|g| !g.is_empty())
        .map(|g| crate::index::ignore::Glob::compile(g.as_bytes()));
    let lang = opts
        .lang
        .filter(|l| !l.is_empty())
        .map(|l| l.to_ascii_lowercase());
    let admits_lang = |p: &str| match &lang {
        None => true,
        Some(want) => crate::index::lang::Lang::for_path(p).is_some_and(|l| l.name() == want),
    };
    let admit = |p: &str| glob.as_ref().is_none_or(|g| g.matches(p.as_bytes())) && admits_lang(p);
    // the listing keeps only the entries this page may need: the page's own entries
    // plus the lookahead a query filter needs. `total` is the whole tree's count.
    let keep = opts
        .offset
        .saturating_add(limit)
        .saturating_add(MAX_SEARCH_AT_READS);
    let (entries, total) = repo.list_tree_capped(&commit, keep)?;
    let needle = opts.query.trim().to_lowercase();
    let mut matched: Vec<Value> = Vec::new();
    let mut reads = 0usize;
    let mut admitted = 0usize;
    let mut examine_cut = false;
    let mut clipped_files = 0u64;
    // a blob the object database could not answer for (a Git or timeout failure, not a
    // missing path) is counted and named: skipping it silently would list a page short of
    // the tree with no sign that anything failed
    let mut read_failures = 0u64;
    for entry in &entries {
        if crate::secretpath::is_secret_path(&entry.path) || !admit(&entry.path) {
            continue;
        }
        admitted += 1;
        if reads >= MAX_SEARCH_AT_READS {
            examine_cut = true;
            break;
        }
        reads += 1;
        let (bytes, clipped) = match repo.read_file_capped(&commit, &entry.path) {
            Ok(Some(read)) => read,
            // a path not in the tree is an answer; a failure is not
            Ok(None) => continue,
            Err(_) => {
                read_failures += 1;
                continue;
            }
        };
        if clipped {
            clipped_files += 1;
        }
        let content = String::from_utf8_lossy(&bytes);
        let (symbols, _) = revision_symbols(&entry.path, &content);
        if !needle.is_empty() {
            let in_path = entry.path.to_lowercase().contains(&needle);
            let in_symbol = symbols.iter().any(|s| s.to_lowercase().contains(&needle));
            if !in_path && !in_symbol {
                continue;
            }
        }
        let mut hit = json!({
            "kind": "file",
            "name": entry.path,
            "path": entry.path,
            "line": 1,
            "lines": [1, content.lines().count().max(1)],
        });
        if !symbols.is_empty() {
            hit["symbols"] = json!(symbols);
        }
        matched.push(hit);
    }
    let total_matched = matched.len();
    let hits: Vec<Value> = matched.into_iter().skip(opts.offset).take(limit).collect();
    let mut degradations = vec![
        "the code index describes the working tree, so a rev= page lists the revision's files with their declaration names rather than ranking them; mode=exact|regex scans the revision's bytes; path_glob and lang filter the listing and q matches the path and declaration names".to_string(),
    ];
    if examine_cut {
        degradations.push(format!(
            "the page read the first {MAX_SEARCH_AT_READS} admitted files to match q; a matching file later in Git's order is not listed"
        ));
    }
    if clipped_files > 0 {
        degradations.push(format!(
            "{clipped_files} file(s) were larger than the {MAX_FILE_BYTES}-byte read cap and were matched against their prefix"
        ));
    }
    if read_failures > 0 {
        degradations.push(format!(
            "{read_failures} file(s) could not be read from the object database and are not listed"
        ));
    }
    let page_end = opts.offset.saturating_add(hits.len());
    let mut out = json!({
        "workspace_id": workspace_id,
        "query": opts.query,
        "rev": rev,
        "commit": commit,
        "total": total_matched,
        "hits": hits,
        "admitted_files": admitted,
        "degradations": degradations,
        "generated_at": chrono::Utc::now().to_rfc3339(),
    });
    if total_matched > page_end {
        out["omitted"] = json!(total_matched - page_end);
    }
    if opts.offset > 0 {
        out["offset"] = json!(opts.offset);
    }
    // `total` above is the matching count; the tree's own blob count travels too
    out["tree_total"] = json!(total);
    Ok(out)
}

/// `mode=exact|regex rev=`: scan the revision's blobs with the same matcher the working
/// tree's scan uses, reporting one span per occurrence and the revision it read. The
/// three caps are the scan lane's, and `files_skipped` counts blobs past the byte cap.
/// `path_glob` and a language name narrow the scan exactly as they narrow the working
/// tree's scan.
#[allow(clippy::too_many_arguments)]
pub fn scan_at(
    root: &Path,
    workspace_id: &str,
    rev: &str,
    query: &str,
    matcher: exactscan::Matcher,
    limits: &exactscan::Limits,
    path_glob: Option<&str>,
    lang: Option<&str>,
) -> Result<Value, RevisionError> {
    let repo = Repository::open(root);
    let commit = repo.resolve(rev)?;
    let pattern = exactscan::compile(query, matcher).map_err(RevisionError::BadQuery)?;
    // the scan must see every admitted blob, so it reads the whole listing, bounded by
    // MAX_LISTING_BYTES; the byte cap and the time cap then stop the scan itself
    let entries = repo.list_tree(&commit)?;
    let glob = path_glob
        .filter(|g| !g.is_empty())
        .map(|g| crate::index::ignore::Glob::compile(g.as_bytes()));
    let lang = lang
        .filter(|l| !l.is_empty())
        .map(|l| l.to_ascii_lowercase());
    let admits_lang = |p: &str| match &lang {
        None => true,
        Some(want) => crate::index::lang::Lang::for_path(p).is_some_and(|l| l.name() == want),
    };
    let admit = |p: &str| glob.as_ref().is_none_or(|g| g.matches(p.as_bytes())) && admits_lang(p);
    let mut report = exactscan::Report::default();
    let mut scanner = pattern.scanner();
    let mut budget = limits.max_bytes;
    let mut deadline = exactscan::Deadline::wall(std::time::Instant::now(), limits.timeout_ms);
    let mut files_skipped: u64 = 0;
    let mut scanned = 0usize;
    let mut clipped_files: u64 = 0;
    let mut read_failures: u64 = 0;
    for entry in &entries {
        if !admit(&entry.path) || crate::secretpath::is_secret_path(&entry.path) {
            continue;
        }
        if budget == 0 {
            files_skipped += 1;
            continue;
        }
        let (bytes, clipped) = match repo.read_file_capped(&commit, &entry.path) {
            Ok(Some(read)) => read,
            // a path not in the tree is an answer; a failure is counted and named
            Ok(None) => continue,
            Err(_) => {
                read_failures += 1;
                continue;
            }
        };
        if clipped {
            clipped_files += 1;
        }
        scanned += 1;
        report.bytes_scanned += bytes.len() as u64;
        budget = budget.saturating_sub(bytes.len() as u64);
        exactscan::scan_buffer(
            &mut scanner,
            &bytes,
            &entry.path,
            limits,
            &mut report,
            &mut deadline,
        );
        if report.spans.len() >= limits.max_lines {
            report.cut = Some(exactscan::Cut::Lines);
            break;
        }
        if deadline.expired() {
            report.cut = Some(exactscan::Cut::Time);
            break;
        }
    }
    // The byte budget ran out before the tree was finished: the cut is the byte cap,
    // even when no single file was left undecided.
    if report.cut.is_none() && files_skipped > 0 {
        report.cut = Some(exactscan::Cut::Bytes);
    }
    let mut degradations: Vec<String> = Vec::new();
    if report.cut.is_some() {
        degradations.push(match report.cut {
            Some(exactscan::Cut::Lines) => {
                format!(
                    "the scan stopped at its line cap ({} spans)",
                    limits.max_lines
                )
            }
            Some(exactscan::Cut::Bytes) => {
                format!(
                    "the scan stopped at its byte cap ({} bytes)",
                    limits.max_bytes
                )
            }
            _ => format!(
                "the scan stopped at its time cap ({} ms)",
                limits.timeout_ms
            ),
        });
    }
    if let Some(unconfirmed) = &report.unconfirmed {
        degradations.push(unconfirmed.message());
    }
    if files_skipped > 0 {
        degradations.push(format!(
            "{files_skipped} file(s) were past the byte cap and not scanned"
        ));
    }
    if clipped_files > 0 {
        degradations.push(format!(
            "{clipped_files} file(s) were larger than the {MAX_FILE_BYTES}-byte read cap and were scanned as their prefix"
        ));
    }
    if read_failures > 0 {
        degradations.push(format!(
            "{read_failures} file(s) could not be read from the object database and were not scanned"
        ));
    }
    let mut out = json!({
        "workspace_id": workspace_id,
        "query": query,
        "rev": rev,
        "commit": commit,
        "total": report.spans.len(),
        "spans": report.spans,
        "bytes_scanned": report.bytes_scanned,
        "files_scanned": scanned,
        "truncated": report.cut.is_some() || files_skipped > 0 || clipped_files > 0 || read_failures > 0,
        "generated_at": chrono::Utc::now().to_rfc3339(),
    });
    if !degradations.is_empty() {
        out["degradations"] = json!(degradations);
    }
    if let Some(cut) = report.cut {
        out["cut"] = json!(match cut {
            exactscan::Cut::Lines => "lines",
            exactscan::Cut::Bytes => "bytes",
            exactscan::Cut::Time => "time",
        });
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Feed a byte stream to a lister in chunks of `n` bytes, so a record split across
    /// chunks is proved to reassemble.
    fn listed(out: &[u8], keep: usize, n: usize) -> (Vec<TreeEntry>, usize) {
        let mut l = TreeLister::new(keep);
        for chunk in out.chunks(n) {
            l.feed(chunk);
        }
        (l.entries, l.total)
    }

    #[test]
    fn ls_tree_records_parse_and_skip_non_blobs() {
        let out = b"100644 blob aaa\tREADME.md\0\
100644 blob bbb\tsrc/lib.rs\0\
040000 tree ccc\tdir\0\
160000 commit ddd\tsub\0";
        for n in [1, 2, 7, 4096] {
            let (entries, total) = listed(out, 10, n);
            assert_eq!(total, 2, "chunk {n}");
            assert_eq!(entries.len(), 2, "chunk {n}");
            assert_eq!(entries[0].path, "README.md", "chunk {n}");
            assert_eq!(entries[1].oid, "bbb", "chunk {n}");
        }
    }

    #[test]
    fn ls_tree_keeps_only_the_page_and_counts_the_rest() {
        let mut out = Vec::new();
        for i in 0..50 {
            out.extend_from_slice(format!("100644 blob {i:04}\tsrc/f{i}.rs\0").as_bytes());
        }
        let (entries, total) = listed(&out, 10, 3);
        assert_eq!(total, 50);
        assert_eq!(entries.len(), 10);
        assert_eq!(entries[9].path, "src/f9.rs");
    }

    #[test]
    fn an_over_long_ls_tree_record_is_counted_not_buffered() {
        let mut out = b"100644 blob aaa\t".to_vec();
        out.extend(std::iter::repeat_n(b'x', MAX_RECORD_BYTES + 100));
        out.push(0);
        out.extend_from_slice(b"100644 blob bbb\tsrc/ok.rs\0");
        let (entries, total) = listed(&out, 10, 512);
        assert_eq!(total, 2, "the long record counts and the next parses");
        assert_eq!(entries.len(), 1);
        assert_eq!(entries[0].path, "src/ok.rs");
    }

    #[test]
    fn a_revision_shaped_like_a_flag_is_refused_before_git() {
        let repo = Repository::open(Path::new("."));
        for bad in ["-x", "a b", "x\ny", ""] {
            assert!(matches!(
                repo.resolve(bad),
                Err(RevisionError::BadRevision(_))
            ));
        }
    }

    #[test]
    fn count_import_like_lines_counts_only_directives() {
        let src = "import a\nfrom b\nuse c\nfn x() {}\nconst y = require('y')\n";
        assert_eq!(count_import_like_lines(src), 4);
    }
}
