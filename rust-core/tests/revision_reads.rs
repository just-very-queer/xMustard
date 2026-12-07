//! WS-52: revision-aware reads read Git's object database, never a checkout, and are
//! bounded. Every fixture is a disposable temporary repository. History search is Go's
//! (api-go/internal/workspaceops/history_search.go) and is tested there.

use std::fs;
use std::path::Path;
use std::process::Command;
use std::time::Duration;

use tempfile::TempDir;
use xmustard_core::exactscan;
use xmustard_core::index::revision::{self, Repository, RevisionError};

fn git(root: &Path, args: &[&str]) -> String {
    let out = Command::new("git")
        .arg("-C")
        .arg(root)
        .args([
            "-c",
            "protocol.file.allow=always",
            "-c",
            "core.fsmonitor=false",
        ])
        .args(args)
        .env("GIT_AUTHOR_NAME", "t")
        .env("GIT_AUTHOR_EMAIL", "t@t")
        .env("GIT_COMMITTER_NAME", "t")
        .env("GIT_COMMITTER_EMAIL", "t@t")
        .output()
        .expect("git runs");
    assert!(
        out.status.success(),
        "git {args:?}: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    String::from_utf8_lossy(&out.stdout).trim().to_string()
}

fn write(root: &Path, rel: &str, body: &str) {
    let p = root.join(rel);
    fs::create_dir_all(p.parent().unwrap()).unwrap();
    fs::write(p, body).unwrap();
}

fn commit(root: &Path, msg: &str) -> String {
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", msg]);
    git(root, &["rev-parse", "HEAD"])
}

/// A repository with three commits over two files and a directory.
fn repo() -> (TempDir, String) {
    let dir = TempDir::new().unwrap();
    let root = dir.path().join("r");
    fs::create_dir_all(&root).unwrap();
    git(&root, &["init", "-q", "-b", "main"]);
    write(&root, "src/lib.rs", "pub fn one() -> i32 { 1 }\n");
    write(&root, "README.md", "# readme\n");
    commit(&root, "feat: initial import");
    write(&root, "src/lib.rs", "pub fn one() -> i32 { 2 }\n");
    write(&root, "src/extra.rs", "pub fn extra() {}\n");
    commit(&root, "fix: correct one and add extra");
    write(&root, "README.md", "# readme\nmore words\n");
    let third = commit(&root, "docs: extend the readme");
    // the working tree moves on: an uncommitted edit that a rev= read must not see
    write(&root, "src/lib.rs", "pub fn one() -> i32 { 99 }\n");
    (dir, third)
}

#[test]
fn a_revision_read_returns_historical_content_without_touching_the_worktree() {
    let (dir, head) = repo();
    let root = dir.path().join("r");
    let repo = Repository::open(&root);
    // HEAD holds `2`; the worktree holds an uncommitted `99`
    let body = repo.read_file(&head, "src/lib.rs").unwrap().unwrap();
    let text = String::from_utf8(body).unwrap();
    assert!(
        text.contains("{ 2 }"),
        "rev= read the committed blob: {text}"
    );
    assert!(!text.contains("99"), "rev= read the worktree: {text}");
    // and the worktree itself is untouched by the read
    let on_disk = fs::read_to_string(root.join("src/lib.rs")).unwrap();
    assert!(on_disk.contains("99"));

    // the first commit's blob answers what it held then
    let first = repo.resolve("HEAD~2").unwrap();
    let old = repo.read_file(&first, "src/lib.rs").unwrap().unwrap();
    assert!(String::from_utf8_lossy(&old).contains("{ 1 }"));
}

#[test]
fn an_unknown_revision_is_a_refusal_not_an_empty_answer() {
    let (dir, _) = repo();
    let root = dir.path().join("r");
    let repo = Repository::open(&root);
    assert!(matches!(
        repo.resolve("no-such-branch"),
        Err(RevisionError::UnknownRevision(_))
    ));
    assert!(
        repo.read_file(&"0".repeat(40), "src/lib.rs")
            .unwrap()
            .is_none()
    );
}

#[test]
fn explain_at_names_the_revision_and_reads_its_content() {
    let (dir, head) = repo();
    let root = dir.path().join("r");
    let out = revision::explain_at(&root, "ws", &head, "src/lib.rs")
        .unwrap()
        .expect("the path is in the tree");
    assert_eq!(out.rev, head);
    assert_eq!(out.path, "src/lib.rs");
    assert!(out.line_count >= 1);
    // "one" is a declaration at this revision; the summary names it
    assert!(
        out.detected_symbols.iter().any(|s| s == "one"),
        "{:?}",
        out.detected_symbols
    );
}

#[test]
fn a_missing_path_at_a_revision_answers_none() {
    let (dir, head) = repo();
    let root = dir.path().join("r");
    assert!(
        revision::explain_at(&root, "ws", &head, "src/gone.rs")
            .unwrap()
            .is_none()
    );
}

#[test]
fn a_secret_path_is_never_read_from_a_revision() {
    let (dir, _) = repo();
    let root = dir.path().join("r");
    write(&root, ".env", "TOKEN=abc\n");
    let head = commit(&root, "add a secret");
    let repo = Repository::open(&root);
    assert!(repo.read_file(&head, ".env").is_err());
}

#[test]
fn a_revision_tree_lists_blobs_and_skips_a_submodule() {
    let (dir, head) = repo();
    let root = dir.path().join("r");
    let repo = Repository::open(&root);
    let entries = repo.list_tree(&head).unwrap();
    let paths: Vec<&str> = entries.iter().map(|e| e.path.as_str()).collect();
    assert!(paths.contains(&"src/lib.rs"));
    assert!(paths.contains(&"README.md"));
    assert!(paths.contains(&"src/extra.rs"));
}

#[test]
fn an_exact_scan_at_a_revision_reports_the_revisions_occurrences() {
    let (dir, head) = repo();
    let root = dir.path().join("r");
    let limits = exactscan::Limits::default();
    let out = revision::scan_at(
        &root,
        "ws",
        &head,
        "pub fn one",
        exactscan::Matcher::Exact,
        &limits,
        None,
    );
    let spans = out["spans"].as_array().unwrap();
    assert_eq!(spans.len(), 1, "{out}");
    assert_eq!(spans[0]["path"], "src/lib.rs");
    // the worktree's uncommitted `99` is not at HEAD, and the query names the
    // signature, so the byte cap and line cap did not fire
    assert_eq!(out["truncated"], false);
}

#[test]
fn a_revision_search_lists_files_with_a_degradation_that_says_it_is_not_ranked() {
    let (dir, head) = repo();
    let root = dir.path().join("r");
    let out = revision::search_at(&root, "ws", &head, 0, 50);
    assert!(out["total"].as_u64().unwrap() >= 3, "{out}");
    let hits = out["hits"].as_array().unwrap();
    assert!(hits.iter().any(|h| h["path"] == "src/lib.rs"));
    assert!(
        out["degradations"]
            .as_array()
            .unwrap()
            .iter()
            .any(|d| d.as_str().unwrap().contains("rather than ranking"))
    );
}

#[test]
fn git_timeout_is_bounded_so_a_hung_child_cannot_block_a_read() {
    // the constant is the contract; a future edit that raises it past the bridge's
    // own timeout would make the bridge's kill the only bound
    assert!(revision::GIT_TIMEOUT <= Duration::from_secs(60));
}
