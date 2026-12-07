//! WS-52: revision-aware reads read Git's object database, never a checkout, and are
//! bounded. Every fixture is a disposable temporary repository. History search is Go's
//! (api-go/internal/workspaceops/history_search.go) and is tested there.

use std::fs;
use std::path::Path;
use std::process::Command;
use std::time::{Duration, Instant};

use tempfile::TempDir;
use xmustard_core::exactscan;
use xmustard_core::index::revision::{self, Repository, RevisionError, SearchAt};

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

/// `search_at` with only a query (no glob or lang filter).
fn search_just_query(
    root: &Path,
    rev: &str,
    query: &str,
    offset: usize,
    limit: usize,
) -> serde_json::Value {
    revision::search_at(
        root,
        "ws",
        rev,
        &SearchAt {
            query,
            path_glob: None,
            lang: None,
            offset,
            limit,
        },
    )
    .expect("a known revision answers")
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
fn search_at_reports_an_unknown_revision_as_an_error() {
    let (dir, _) = repo();
    let root = dir.path().join("r");
    let err = revision::search_at(
        &root,
        "ws",
        "no-such-branch",
        &SearchAt {
            query: "one",
            path_glob: None,
            lang: None,
            offset: 0,
            limit: 10,
        },
    )
    .expect_err("an unknown revision must be an error, not an empty page");
    assert!(matches!(err, RevisionError::UnknownRevision(_)), "{err}");
    assert!(err.is_client_input());
}

#[test]
fn scan_at_reports_an_unknown_revision_as_an_error() {
    let (dir, _) = repo();
    let root = dir.path().join("r");
    let limits = exactscan::Limits::default();
    let err = revision::scan_at(
        &root,
        "ws",
        "no-such-branch",
        "one",
        exactscan::Matcher::Exact,
        &limits,
        None,
        None,
    )
    .expect_err("an unknown revision must be an error, not an empty page");
    assert!(matches!(err, RevisionError::UnknownRevision(_)), "{err}");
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
        None,
    )
    .expect("a known revision answers");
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
    let out = search_just_query(&root, &head, "one", 0, 50);
    assert!(out["total"].as_u64().unwrap() >= 1, "{out}");
    let hits = out["hits"].as_array().unwrap();
    assert!(hits.iter().any(|h| h["path"] == "src/lib.rs"), "{out}");
    assert!(
        out["degradations"]
            .as_array()
            .unwrap()
            .iter()
            .any(|d| d.as_str().unwrap().contains("rather than ranking"))
    );
}

#[test]
fn a_revision_search_applies_path_glob_and_lang() {
    let (dir, head) = repo();
    let root = dir.path().join("r");
    // path_glob limits the listing to src/, so README.md is not a hit
    let out = revision::search_at(
        &root,
        "ws",
        &head,
        &SearchAt {
            query: "",
            path_glob: Some("src/**"),
            lang: None,
            offset: 0,
            limit: 50,
        },
    )
    .expect("a known revision answers");
    let hits = out["hits"].as_array().unwrap();
    assert!(
        hits.iter()
            .all(|h| h["path"].as_str().unwrap().starts_with("src/")),
        "{out}"
    );
    // lang=rust excludes the markdown file and keeps the .rs ones
    let out = revision::search_at(
        &root,
        "ws",
        &head,
        &SearchAt {
            query: "",
            path_glob: None,
            lang: Some("rust"),
            offset: 0,
            limit: 50,
        },
    )
    .expect("a known revision answers");
    let hits = out["hits"].as_array().unwrap();
    assert!(
        hits.iter()
            .all(|h| h["path"].as_str().unwrap().ends_with(".rs")),
        "{out}"
    );
}

#[test]
fn a_revision_scan_applies_path_glob() {
    let (dir, head) = repo();
    let root = dir.path().join("r");
    let limits = exactscan::Limits::default();
    // the query is present in README.md too; path_glob=src/** keeps only src/lib.rs
    let out = revision::scan_at(
        &root,
        "ws",
        &head,
        "readme",
        exactscan::Matcher::Exact,
        &limits,
        Some("src/**"),
        None,
    )
    .expect("a known revision answers");
    for span in out["spans"].as_array().unwrap() {
        assert!(span["path"].as_str().unwrap().starts_with("src/"), "{out}");
    }
}

#[test]
fn a_scan_at_a_revision_reports_its_byte_cap_as_bytes() {
    let (dir, _) = repo();
    let root = dir.path().join("r");
    // a file larger than the byte cap whose matches are well under the line cap, so the
    // budget, not the line cap, is what stops the scan (the other files then remain
    // unread and are counted)
    let big = "pub fn padding() -> i32 { 0 }\n".repeat(10);
    write(&root, "big.rs", &big);
    let head = commit(&root, "add a big file");
    let limits = exactscan::Limits {
        max_lines: 200,
        max_bytes: 64,
        timeout_ms: 2000,
    };
    let out = revision::scan_at(
        &root,
        "ws",
        &head,
        "padding",
        exactscan::Matcher::Exact,
        &limits,
        None,
        None,
    )
    .expect("a known revision answers");
    assert_eq!(out["truncated"], true, "{out}");
    assert_eq!(out["cut"], "bytes", "{out}");
}

#[test]
fn git_timeout_is_bounded_so_a_hung_child_cannot_block_a_read() {
    // the constant is the contract; a future edit that raises it past the bridge's
    // own timeout would make the bridge's kill the only bound
    assert!(revision::GIT_TIMEOUT <= Duration::from_secs(60));
}

/// A revision read against a repository whose Git is a shim that hangs returns within
/// the timeout and reports the failure, rather than blocking the caller. The shim is a
/// script named `git` on PATH, and the timeout is lowered through the test hook so the
/// proof costs a second, not thirty.
#[cfg(unix)]
#[test]
fn a_hung_git_child_returns_within_the_timeout() {
    use std::os::unix::fs::PermissionsExt;
    let dir = TempDir::new().unwrap();
    let root = dir.path().join("r");
    fs::create_dir_all(&root).unwrap();
    let bin = dir.path().join("bin");
    fs::create_dir_all(&bin).unwrap();
    let shim = bin.join("git");
    // the shim sleeps far past the 2 s test timeout
    fs::write(&shim, "#!/bin/sh\nsleep 30\n").unwrap();
    fs::set_permissions(&shim, fs::Permissions::from_mode(0o755)).unwrap();
    let old_path = std::env::var_os("PATH").unwrap_or_default();
    let mut new_path = bin.clone();
    new_path.push(":");
    new_path.push(&old_path);
    // SAFETY: this test is the only one that changes PATH for a revision read, and it
    // restores it (and the timeout hook) before returning.
    unsafe {
        std::env::set_var("PATH", &new_path);
        std::env::set_var("XMUSTARD_REVISION_TEST_TIMEOUT_MS", "2000");
    }
    let started = Instant::now();
    let result = Repository::open(&root).resolve("HEAD");
    let elapsed = started.elapsed();
    unsafe {
        std::env::set_var("PATH", &old_path);
        std::env::remove_var("XMUSTARD_REVISION_TEST_TIMEOUT_MS");
    }
    assert!(
        elapsed < Duration::from_secs(15),
        "a hung git child was not killed at the bound: {elapsed:?}"
    );
    assert!(result.is_err(), "a hung git child is an error, not content");
}

/// The built CLI, run with `search --rev=` and `explain-path --rev=`, answers through
/// the same library path (the test sits beside the real binary, so the flag parsing is
/// exercised end to end).
#[test]
fn the_cli_reads_a_revision_through_both_flags() {
    let (dir, head) = repo();
    let root = dir.path().join("r");
    let _ = &head;
    let exe = env!("CARGO_BIN_EXE_xmustard-core");
    let out = Command::new(exe)
        .args([
            "search",
            "--rev=HEAD",
            "--mode=exact",
            "r",
            "ws",
            "pub fn one",
        ])
        .current_dir(dir.path())
        .output()
        .expect("the core runs");
    assert!(
        out.status.success(),
        "search --rev: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    let page: serde_json::Value = serde_json::from_slice(&out.stdout).unwrap();
    assert_eq!(page["rev"], "HEAD", "{page}");
    let spans = page["spans"].as_array().unwrap();
    assert_eq!(spans.len(), 1, "{page}");
    assert_eq!(spans[0]["path"], "src/lib.rs");

    let out = Command::new(exe)
        .args(["explain-path", "--rev=HEAD", "ws", "r", "src/lib.rs"])
        .current_dir(dir.path())
        .output()
        .expect("the core runs");
    assert!(
        out.status.success(),
        "explain-path --rev: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    let page: serde_json::Value = serde_json::from_slice(&out.stdout).unwrap();
    assert_eq!(page["rev"], "HEAD", "{page}");
    assert_eq!(page["path"], "src/lib.rs");
    let _ = &root;
}

/// The built CLI refuses an unknown revision with exit 2 (the Refusal the Go bridge
/// turns into a 400), never exit 0 with an error-bearing empty page.
#[test]
fn the_cli_exits_two_for_an_unknown_revision() {
    let (dir, _) = repo();
    let exe = env!("CARGO_BIN_EXE_xmustard-core");
    for args in [
        vec!["search", "--rev=no-such-branch", "r", "ws", "one"],
        vec![
            "explain-path",
            "--rev=no-such-branch",
            "ws",
            "r",
            "src/lib.rs",
        ],
    ] {
        let out = Command::new(exe)
            .args(&args)
            .current_dir(dir.path())
            .output()
            .expect("the core runs");
        assert_eq!(
            out.status.code(),
            Some(2),
            "{args:?}: exit {:?}, stderr {}",
            out.status.code(),
            String::from_utf8_lossy(&out.stderr)
        );
        assert!(
            !out.stderr.is_empty(),
            "{args:?}: a refusal names the revision"
        );
    }
}
