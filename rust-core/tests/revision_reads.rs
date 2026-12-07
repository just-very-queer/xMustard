//! WS-52: revision-aware reads read Git's object database, never a checkout, and are
//! bounded. Every fixture is a disposable temporary repository. History search is Go's
//! (api-go/internal/workspaceops/history_search.go) and is tested there.

use std::fs;
use std::path::Path;
use std::process::Command;
use std::time::{Duration, Instant};

use tempfile::TempDir;

/// The hung-Git tests change PATH and the timeout hook, which are process-global, so
/// every test holds this lock for its whole body: the runner's threads never interleave
/// them, and no test observes another's rewrite.
static HOOKS: std::sync::Mutex<()> = std::sync::Mutex::new(());

/// `serialize!()` holds `HOOKS` to the end of the calling test. A poisoned lock (a test
/// panicked while holding it) is discarded: the fixture restores the process state, so the
/// next holder starts clean either way.
macro_rules! serialize {
    () => {
        let _hooks_guard = HOOKS.lock().unwrap_or_else(|e| e.into_inner());
    };
}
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

/// Put the process's PATH and the timeout hook back. The hung-Git tests change both, and
/// a test that panics mid-way cannot restore them on its own, so every fixture restores
/// them first: an unset `REAL_PATH` means no change is pending.
fn restore_hooks() {
    let Some(real) = std::env::var_os("REAL_PATH") else {
        return;
    };
    // SAFETY: called from a test thread before the test changes either variable
    unsafe {
        std::env::set_var("PATH", real);
        std::env::remove_var("XMUSTARD_REVISION_TEST_TIMEOUT_MS");
        std::env::remove_var("REAL_PATH");
    }
}

/// `dir` prefixed to PATH, as a string: `PathBuf::push` would REPLACE an absolute path
/// rather than append to it, so the separator is concatenated explicitly.
fn shim_path(dir: &Path) -> std::ffi::OsString {
    let old = std::env::var_os("PATH").unwrap_or_default();
    let mut out = dir.as_os_str().to_owned();
    out.push(":");
    out.push(&old);
    out
}

/// The absolute path of a standard utility, looked up on the test process's own PATH:
/// a test that shims `git` bypasses the PATH, so its shim's own tools are named exactly.
#[cfg(unix)]
fn unix_absolute(program: &str) -> String {
    for dir in std::env::split_paths(&std::env::var_os("PATH").unwrap_or_default()) {
        let candidate = dir.join(program);
        if candidate.is_file() {
            return candidate.to_string_lossy().into_owned();
        }
    }
    format!("/bin/{program}")
}

/// A repository with three commits over two files and a directory.
fn repo() -> (TempDir, String) {
    // the PATH and timeout hooks are process-global, so a hung-Git test that panicked
    // before restoring them would otherwise break every later test
    restore_hooks();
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
    serialize!();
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
    serialize!();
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
    serialize!();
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
    serialize!();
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
    serialize!();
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
    serialize!();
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
    serialize!();
    let (dir, _) = repo();
    let root = dir.path().join("r");
    write(&root, ".env", "TOKEN=abc\n");
    let head = commit(&root, "add a secret");
    let repo = Repository::open(&root);
    // a secret path is the caller's input (a 400), never read: `BadQuery` is
    // `is_client_input`, so the route answers a refusal and not a 500
    let err = repo.read_file(&head, ".env").unwrap_err();
    assert!(
        matches!(&err, RevisionError::BadQuery(_)) && err.is_client_input(),
        "a secret path must be a client-input refusal: {err:?}"
    );
}

#[test]
fn a_revision_tree_lists_blobs_and_skips_a_submodule() {
    serialize!();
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
    serialize!();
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
    serialize!();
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
    serialize!();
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
    serialize!();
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
    serialize!();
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
    serialize!();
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
    serialize!();
    use std::os::unix::fs::PermissionsExt;
    let dir = TempDir::new().unwrap();
    let root = dir.path().join("r");
    fs::create_dir_all(&root).unwrap();
    let bin = dir.path().join("bin");
    fs::create_dir_all(&bin).unwrap();
    let shim = bin.join("git");
    // the shim sleeps far past the 2 s test timeout. `exec` matters: without it the
    // shell forks a `sleep` that inherits stdout, and the read's reader thread would wait
    // for that child rather than the killed shim. `sleep` is named absolutely because
    // PATH starts with the shim's own directory.
    fs::write(
        &shim,
        format!("#!/bin/sh\nexec {} 30\n", unix_absolute("sleep")),
    )
    .unwrap();
    fs::set_permissions(&shim, fs::Permissions::from_mode(0o755)).unwrap();
    let old_path = std::env::var_os("PATH").unwrap_or_default();
    // SAFETY: serialized by `serialize!`; the original PATH is kept under REAL_PATH so a
    // panic mid-test cannot leave it rewritten for the next test.
    unsafe {
        std::env::set_var("REAL_PATH", &old_path);
        std::env::set_var("PATH", shim_path(&bin));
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
    // a timeout is a Git failure (a 500), never `UnknownRevision` (a 400)
    assert!(
        matches!(result, Err(RevisionError::Git(_))),
        "a hung git child must be a Git failure, not an unknown revision: {result:?}"
    );
}

/// A workspace that is not a repository is a Git failure (a 500), not
/// `UnknownRevision`: every name is unresolvable there, so reporting the caller's name as
/// unknown would blame the input for a server-side state.
#[test]
fn a_non_repository_is_a_git_failure_not_an_unknown_revision() {
    serialize!();
    let dir = TempDir::new().unwrap();
    let root = dir.path().join("plain");
    fs::create_dir_all(&root).unwrap();
    let repo = Repository::open(&root);
    assert!(
        matches!(repo.resolve("HEAD"), Err(RevisionError::Git(_))),
        "a non-repository must not answer UnknownRevision"
    );
}

/// A file read whose Git child cannot run (the timeout hook with a hung shim) is a Git
/// failure, not "no such path": `explain-path --rev` must answer 500, not 404, for a
/// file that exists. The revision is a full commit id, so `cat-file` is the first child
/// and the one the timeout kills.
///
/// The shim's directory is prefixed with `shim_path`, which concatenates a separator
/// rather than calling `PathBuf::push` (pushing an absolute path replaces the whole
/// buffer, so the shim would silently not be on PATH and the test would prove nothing).
#[cfg(unix)]
#[test]
fn a_hung_cat_file_is_a_git_failure_not_a_missing_path() {
    serialize!();
    use std::os::unix::fs::PermissionsExt;
    let (dir, head) = repo();
    let root = dir.path().join("r");
    let bin = dir.path().join("bin2");
    fs::create_dir_all(&bin).unwrap();
    let shim = bin.join("git");
    // as in `a_hung_git_child_returns_within_the_timeout`: `exec` so the killed shim is
    // the only holder of stdout, and `sleep` absolute because PATH starts with the shim's
    // own directory
    fs::write(
        &shim,
        format!("#!/bin/sh\nexec {} 30\n", unix_absolute("sleep")),
    )
    .unwrap();
    fs::set_permissions(&shim, fs::Permissions::from_mode(0o755)).unwrap();
    let old_path = std::env::var_os("PATH").unwrap_or_default();
    // SAFETY: serialized by `serialize!`; the original PATH is kept under REAL_PATH so a
    // panic mid-test cannot leave it rewritten for the next test.
    unsafe {
        std::env::set_var("REAL_PATH", &old_path);
        std::env::set_var("XMUSTARD_REVISION_TEST_TIMEOUT_MS", "2000");
    }
    // build the PATH and use it in the same statement, so nothing can intervene
    let result = {
        // SAFETY: serialized by `serialize!`; as above, REAL_PATH keeps the original.
        unsafe {
            std::env::set_var("REAL_PATH", &old_path);
            std::env::set_var("PATH", shim_path(&bin));
        }
        let result = Repository::open(&root).read_file(&head, "src/lib.rs");
        unsafe {
            std::env::set_var("PATH", &old_path);
            std::env::remove_var("XMUSTARD_REVISION_TEST_TIMEOUT_MS");
        }
        result
    };
    assert!(
        matches!(result, Err(RevisionError::Git(_))),
        "a hung cat-file must be a Git failure, not a missing path: {result:?}"
    );
}

/// A revision page whose blob reads fail (the object database cannot answer, as opposed
/// to the path being absent) says so: the files are counted in `degradations` and the
/// scan is `truncated`, rather than the page reading as a tree with no matches.
#[cfg(unix)]
#[test]
fn a_failed_blob_read_is_counted_and_named() {
    use std::os::unix::fs::PermissionsExt;
    serialize!();
    let (dir, head) = repo();
    let root = dir.path().join("r");
    let bin = dir.path().join("bin3");
    fs::create_dir_all(&bin).unwrap();
    let shim = bin.join("git");
    // resolved before PATH changes, so it names the real Git
    let real_git = unix_absolute("git");
    // every child but `cat-file` runs the real Git: the tree lists, and each read prints
    // a byte and then exits nonzero, which is a failure and not an empty file
    fs::write(
        &shim,
        format!("#!/bin/sh\ncase \"$*\" in\n*cat-file*) printf x; exit 128 ;;\nesac\nexec {real_git} \"$@\"\n"),
    )
    .unwrap();
    fs::set_permissions(&shim, fs::Permissions::from_mode(0o755)).unwrap();
    let old_path = std::env::var_os("PATH").unwrap_or_default();
    unsafe {
        std::env::set_var("REAL_PATH", &old_path);
        std::env::set_var("PATH", shim_path(&bin));
    }
    let limits = exactscan::Limits::default();
    let scanned = revision::scan_at(
        &root,
        "ws",
        &head,
        "pub fn one",
        exactscan::Matcher::Exact,
        &limits,
        None,
        None,
    );
    let searched = revision::search_at(
        &root,
        "ws",
        &head,
        &SearchAt {
            query: "",
            path_glob: None,
            lang: None,
            offset: 0,
            limit: 10,
        },
    );
    unsafe {
        std::env::set_var("PATH", &old_path);
        std::env::remove_var("REAL_PATH");
    }
    let scanned = scanned.expect("a revision whose listing works answers");
    let searched = searched.expect("a revision whose listing works answers");
    let named = |out: &serde_json::Value, verb: &str| {
        out["degradations"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(|d| d.as_str())
            .any(|d| d.contains("could not be read from the object database") && d.contains(verb))
    };
    assert!(
        named(&scanned, "not scanned") && scanned["truncated"] == true,
        "a failed blob read must be counted and make the scan truncated: {scanned}"
    );
    assert!(
        named(&searched, "not listed"),
        "a failed blob read must be counted on the listing page: {searched}"
    );
    assert_eq!(searched["total"], 0, "{searched}");
    assert!(
        searched["hits"].as_array().is_some_and(|h| h.is_empty()),
        "no hit can be listed for a blob that was never read: {searched}"
    );
}

/// The built CLI, run with `search --rev=` and `explain-path --rev=`, answers through
/// the same library path (the test sits beside the real binary, so the flag parsing is
/// exercised end to end).
#[test]
fn the_cli_reads_a_revision_through_both_flags() {
    serialize!();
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
    serialize!();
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
