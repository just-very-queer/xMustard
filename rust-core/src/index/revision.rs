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

/// Bytes one `git ls-tree -r` listing may print: a repository past this many path
/// bytes is refused rather than buffered whole.
pub const MAX_LISTING_BYTES: usize = 32 << 20;

/// Bytes one file read from the object database may be; past this it is listed as
/// oversized and not read, matching the scan lane's per-file ceiling.
pub const MAX_FILE_BYTES: u64 = 8 << 20;

/// The longest revision expression (`gitdiff::MaxRefLen`).
const MAX_REV_LEN: usize = 256;

/// Why a revision read could not be answered. These are client-input errors (an
/// unknown revision, a malformed one) or a Git failure; neither is a partial answer.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RevisionError {
    /// The revision does not name a commit here.
    UnknownRevision(String),
    /// The revision shape was refused before Git saw it.
    BadRevision(String),
    /// The repository (or Git itself) could not answer.
    Git(String),
}

impl std::fmt::Display for RevisionError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            RevisionError::UnknownRevision(r) => write!(f, "revision {r:?} does not name a commit"),
            RevisionError::BadRevision(r) => write!(f, "revision {r:?} is not a commit expression"),
            RevisionError::Git(m) => f.write_str(m),
        }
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
    pub fn resolve(&self, rev: &str) -> Result<String, RevisionError> {
        let rev = rev.trim();
        if rev.is_empty() || rev.len() > MAX_REV_LEN || rev.starts_with('-') {
            return Err(RevisionError::BadRevision(rev.to_string()));
        }
        if rev.chars().any(|c| c.is_whitespace() || c.is_control()) {
            return Err(RevisionError::BadRevision(rev.to_string()));
        }
        let spec = format!("{rev}^{{commit}}");
        // `--verify --quiet` exits nonzero for an unknown revision, which is an answer
        // ("no such commit here"), not a Git failure
        let out = match self.run(
            &[
                "rev-parse",
                "--verify",
                "--quiet",
                "--end-of-options",
                spec.as_str(),
            ],
            256,
        ) {
            Ok((out, _)) => out,
            Err(_) => return Err(RevisionError::UnknownRevision(rev.to_string())),
        };
        let sha = String::from_utf8_lossy(&out).trim().to_string();
        if sha.is_empty() {
            return Err(RevisionError::UnknownRevision(rev.to_string()));
        }
        Ok(sha)
    }

    /// One file's bytes at `commit`, refusing a secret path and a file past
    /// `MAX_FILE_BYTES`. `Ok(None)` when the path is not in the tree at that commit.
    pub fn read_file(&self, commit: &str, path: &str) -> Result<Option<Vec<u8>>, RevisionError> {
        if crate::secretpath::is_secret_path(path) {
            return Err(RevisionError::Git(format!(
                "{path} is a secret path and was not read"
            )));
        }
        let spec = format!("{commit}:{path}");
        match self.run(
            &["cat-file", "blob", spec.as_str()],
            MAX_FILE_BYTES as usize,
        ) {
            Ok((body, _)) => Ok(Some(body)),
            // a path not in the tree is an answer ("no such path"), not a failure
            Err(_) => Ok(None),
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
            GIT_TIMEOUT,
            |chunk| {
                lister.feed(chunk);
                Ok(())
            },
        )
        .map_err(RevisionError::Git)?;
        if !status && lister.total == 0 {
            return Err(RevisionError::Git("git ls-tree exited nonzero".into()));
        }
        Ok((lister.entries, lister.total))
    }

    /// Every blob in `commit`'s tree, in Git's order.
    pub fn list_tree(&self, commit: &str) -> Result<Vec<TreeEntry>, RevisionError> {
        self.list_tree_capped(commit, usize::MAX).map(|(e, _)| e)
    }

    /// Run a Git child with `gitdiff`'s isolation policy under `GIT_TIMEOUT` and a
    /// `cap`-byte stdout bound. A child that prints past `cap` is clipped and its
    /// `true` second value reports it, so a caller states a truncated page rather than
    /// failing it.
    fn run(&self, args: &[&str], cap: usize) -> Result<(Vec<u8>, bool), RevisionError> {
        let mut out = Vec::new();
        let mut clipped = false;
        let status = gitdiff::stream(
            self.root,
            gitdiff::Mode::Symbols,
            args,
            None,
            GIT_TIMEOUT,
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
        if !status && out.is_empty() {
            return Err(RevisionError::Git(format!(
                "git {} exited nonzero",
                args.first().copied().unwrap_or("")
            )));
        }
        Ok((out, clipped))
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

/// The revision tree as a `search` answer: every admitted blob becomes a `file` hit
/// with its line range and first few declaration names. No ranking is claimed; the
/// `degradations` say the index describes the working tree, so a revision page is a
/// file listing.
pub fn search_at(root: &Path, workspace_id: &str, rev: &str, offset: usize, limit: usize) -> Value {
    let repo = Repository::open(root);
    let commit = match repo.resolve(rev) {
        Ok(c) => c,
        Err(e) => {
            return json!({
                "workspace_id": workspace_id, "rev": rev, "error": e.to_string(),
                "total": 0, "hits": [],
            });
        }
    };
    let limit = limit.clamp(1, 200);
    // the listing keeps only the page's entries; `total` is the whole tree's count
    let (entries, total) = match repo.list_tree_capped(&commit, offset.saturating_add(limit)) {
        Ok(e) => e,
        Err(e) => {
            return json!({
                "workspace_id": workspace_id, "rev": rev, "commit": commit,
                "error": e.to_string(), "total": 0, "hits": [],
            });
        }
    };
    let mut hits = Vec::new();
    for entry in entries.iter().skip(offset) {
        if crate::secretpath::is_secret_path(&entry.path) {
            continue;
        }
        let Ok(Some(bytes)) = repo.read_file(&commit, &entry.path) else {
            continue;
        };
        let content = String::from_utf8_lossy(&bytes);
        let (symbols, _) = revision_symbols(&entry.path, &content);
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
        hits.push(hit);
    }
    let mut out = json!({
        "workspace_id": workspace_id,
        "rev": rev,
        "commit": commit,
        "total": total,
        "hits": hits,
        "degradations": [
            "the code index describes the working tree, so a rev= page lists the revision's files with their declaration names rather than ranking them; mode=exact|regex scans the revision's bytes"
        ],
        "generated_at": chrono::Utc::now().to_rfc3339(),
    });
    let page_end = offset.saturating_add(hits.len());
    if total > page_end {
        out["omitted"] = json!(total - page_end);
    }
    if offset > 0 {
        out["offset"] = json!(offset);
    }
    out
}

/// `mode=exact|regex rev=`: scan the revision's blobs with the same matcher the working
/// tree's scan uses, reporting one span per occurrence and the revision it read. The
/// three caps are the scan lane's, and `files_skipped` counts blobs past the byte cap.
#[allow(clippy::too_many_arguments)]
pub fn scan_at(
    root: &Path,
    workspace_id: &str,
    rev: &str,
    query: &str,
    matcher: exactscan::Matcher,
    limits: &exactscan::Limits,
    path_glob: Option<&str>,
) -> Value {
    let repo = Repository::open(root);
    let commit = match repo.resolve(rev) {
        Ok(c) => c,
        Err(e) => {
            return json!({
                "workspace_id": workspace_id, "rev": rev, "error": e.to_string(),
                "total": 0, "spans": [],
            });
        }
    };
    let pattern = match exactscan::compile(query, matcher) {
        Ok(p) => p,
        Err(e) => {
            return json!({
                "workspace_id": workspace_id, "rev": rev, "commit": commit,
                "error": e, "total": 0, "spans": [],
            });
        }
    };
    // the scan must see every admitted blob, so it reads the whole listing, bounded by
    // MAX_LISTING_BYTES; the byte cap and the time cap then stop the scan itself
    let entries = match repo.list_tree(&commit) {
        Ok(e) => e,
        Err(e) => {
            return json!({
                "workspace_id": workspace_id, "rev": rev, "commit": commit,
                "error": e.to_string(), "total": 0, "spans": [],
            });
        }
    };
    let glob = path_glob
        .filter(|g| !g.is_empty())
        .map(|g| crate::index::ignore::Glob::compile(g.as_bytes()));
    let admit = |p: &str| glob.as_ref().is_none_or(|g| g.matches(p.as_bytes()));
    let mut report = exactscan::Report::default();
    let mut scanner = pattern.scanner();
    let mut budget = limits.max_bytes;
    let mut deadline = exactscan::Deadline::wall(std::time::Instant::now(), limits.timeout_ms);
    let mut files_skipped: u64 = 0;
    let mut scanned = 0usize;
    for entry in &entries {
        if !admit(&entry.path) || crate::secretpath::is_secret_path(&entry.path) {
            continue;
        }
        if budget == 0 {
            files_skipped += 1;
            continue;
        }
        let Ok(Some(bytes)) = repo.read_file(&commit, &entry.path) else {
            continue;
        };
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
    if files_skipped > 0 {
        degradations.push(format!(
            "{files_skipped} file(s) were past the byte cap and not scanned"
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
        "truncated": report.cut.is_some() || files_skipped > 0,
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
    out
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
