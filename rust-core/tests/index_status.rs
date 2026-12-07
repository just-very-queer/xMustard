//! WS-N20: the index-status payload says which generation answered and never reports
//! a stored snapshot's counts as a newer store's, or an unknown count as zero.
//!
//! Each test drives the real `xmustard-core` binary (`index build|update`), then reads
//! the status through the resident service (`serve` -> `symbolgraph coverage` ->
//! `index_status`) the way the Go API does. The snapshots live in a Temporary index
//! directory per test, so a stale store is one this process built, not another test's.

use std::fs;
use std::io::{BufReader, Read};
use std::path::{Path, PathBuf};
use std::process::{Child, ChildStdin, ChildStdout, Command, Stdio};

use serde_json::{Value, json};
use tempfile::TempDir;
use xmustard_core::index;
use xmustard_core::serve::{read_header, write_frame};

const BIN: &str = env!("CARGO_BIN_EXE_xmustard-core");

fn git(root: &Path, args: &[&str]) {
    let out = Command::new("git")
        .arg("-C")
        .arg(root)
        .args(args)
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "git {args:?}: {}",
        String::from_utf8_lossy(&out.stderr)
    );
}

fn write(root: &Path, rel: &str, content: &str) {
    let p = root.join(rel);
    fs::create_dir_all(p.parent().unwrap()).unwrap();
    fs::write(p, content).unwrap();
}

/// Two source files with symbols, chunks and a reference, committed.
fn repo() -> TempDir {
    let dir = TempDir::new().unwrap();
    write(
        dir.path(),
        "pkg/a.go",
        "package pkg\n\nfunc Shared() int { return 1 }\n\nfunc UsesShared() int { return Shared() }\n",
    );
    write(
        dir.path(),
        "pkg/b.ts",
        "export function helper(x: number): number { return x + 1; }\n",
    );
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    dir
}

fn index_dir() -> TempDir {
    let mut b = tempfile::Builder::new();
    b.permissions(perm(0o700)).tempdir().unwrap()
}

fn perm(mode: u32) -> fs::Permissions {
    use std::os::unix::fs::PermissionsExt;
    fs::Permissions::from_mode(mode)
}

fn run(args: &[&str], index_dir: &Path) -> Value {
    let out = Command::new(BIN)
        .args(args)
        .env("XMUSTARD_INDEX_DIR", index_dir)
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "{args:?}: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    serde_json::from_slice(&out.stdout).unwrap()
}

struct Serve {
    child: Child,
    stdin: ChildStdin,
    stdout: BufReader<ChildStdout>,
    next: i64,
}

impl Serve {
    fn start(index_dir: &Path) -> Serve {
        let mut child = Command::new(BIN)
            .args(["serve", "--max-inflight=4", "--trim-idle-ms=0"])
            .env("XMUSTARD_INDEX_DIR", index_dir)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::inherit())
            .spawn()
            .unwrap();
        let stdin = child.stdin.take().unwrap();
        let stdout = BufReader::new(child.stdout.take().unwrap());
        let mut s = Serve {
            child,
            stdin,
            stdout,
            next: 0,
        };
        s.call("initialize", &[]);
        s
    }

    fn call(&mut self, method: &str, args: &[&str]) -> Value {
        self.next += 1;
        let id = self.next;
        let body = json!({"jsonrpc": "2.0", "id": id, "method": method, "params": {"args": args}});
        write_frame(&mut self.stdin, Some(id), &[body.to_string().as_bytes()]).unwrap();
        let header = read_header(&mut self.stdout).unwrap();
        let mut buf = vec![0; header.len];
        self.stdout.read_exact(&mut buf).unwrap();
        let v: Value = serde_json::from_slice(&buf).unwrap();
        assert!(v.get("error").is_none(), "{v}");
        v["result"].clone()
    }

    /// `symbolgraph coverage`'s index_status payload, checked for agreement with the
    /// freshness envelope: a `snapshot`/`live` provenance names the same generation the
    /// freshness block does.
    fn index_status(&mut self, root: &str) -> Value {
        let cov = self.call("symbolgraph", &["coverage", root, "ws"]);
        let st = cov["index_status"].clone();
        if st["provenance"] == "snapshot" || st["provenance"] == "live" {
            assert_eq!(
                st["generation"], cov["freshness"]["snapshot_generation"],
                "index_status generation and freshness generation disagree: {cov}"
            );
        }
        st
    }
}

impl Drop for Serve {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

fn corpus_value(v: &Value, key: &str) -> u64 {
    v[key]
        .as_u64()
        .unwrap_or_else(|| panic!("{key} is not a count: {v}"))
}

// A populated index is never reported as 0 files/chunks/symbols, from either provenance.
#[test]
fn a_populated_index_reports_its_own_nonzero_counts() {
    let r = repo();
    let root = r.path().to_str().unwrap().to_string();
    let dir = index_dir();
    run(&["index", "build", &root], dir.path());

    // one-shot: `index stats` carries the payload
    let stats = run(&["index", "stats", &root], dir.path());
    let st = &stats["status"];
    assert_eq!(st["provenance"], "live", "{stats:#}");
    let generation = corpus_value(st, "generation");
    assert!(
        st["observed_at"].as_str().is_some_and(|s| s.ends_with('Z')),
        "{st}"
    );
    assert!(corpus_value(st, "files") >= 2, "{st}");
    assert!(corpus_value(st, "chunks") >= 1, "{st}");
    assert!(corpus_value(st, "symbols") >= 3, "{st}");
    assert_eq!(st["complete"], true);

    // the resident snapshot: same generation, non-zero counts, `snapshot` provenance
    let mut s = Serve::start(dir.path());
    let st = s.index_status(&root);
    assert_eq!(st["provenance"], "snapshot", "{st}");
    assert_eq!(st["generation"], generation);
    assert!(corpus_value(&st, "files") >= 2, "{st}");
    assert!(corpus_value(&st, "chunks") >= 1, "{st}");
    assert!(corpus_value(&st, "symbols") >= 3, "{st}");
}

// A real stale snapshot: a snapshot opened at generation 1 keeps answering after the
// store advances to generation 2, and its status reports generation 1 with exactly
// generation 1's counts — never the newer store's rows, and never 0. A single shared
// index directory per test means the resident service has already swapped by the time
// `symbolgraph coverage` runs, so this holds snapshots through the one-shot reader API
// (`open_at`) the way `index_query.rs` does.
#[test]
fn a_stale_snapshot_reports_its_own_generation_and_counts() {
    let r = repo();
    let root = r.path().to_str().unwrap().to_string();
    let dir = index_dir();
    let built = run(&["index", "build", &root], dir.path());
    let db = PathBuf::from(built["index_path"].as_str().unwrap());
    let first = run(&["index", "stats", &root], dir.path());
    let st1 = &first["status"];
    assert_eq!(st1["provenance"], "live", "{first:#}");
    let gen1 = corpus_value(st1, "generation");
    let (files1, symbols1) = (corpus_value(st1, "files"), corpus_value(st1, "symbols"));

    // pin generation 1 for the whole test
    let pinned =
        index::reader::open_at(r.path(), &db, index::csr::GraphStorage::from_env()).unwrap();
    assert_eq!(pinned.snapshot.generation as u64, gen1);

    // advance the store while the pinned snapshot stays alive
    write(
        r.path(),
        "pkg/new.go",
        "package pkg\n\nfunc AddedOne() int { return 7 }\n\nfunc AddedTwo() int { return AddedOne() }\n",
    );
    git(r.path(), &["add", "-A"]);
    git(r.path(), &["commit", "-qm", "add"]);
    run(&["index", "update", &root], dir.path());
    let second = run(&["index", "stats", &root], dir.path());
    let st2 = &second["status"];
    let gen2 = corpus_value(st2, "generation");
    assert!(gen2 > gen1, "{second:#}");
    assert!(
        corpus_value(st2, "files") > files1,
        "the new file is counted: {st2}"
    );

    // the pinned snapshot's status is its own generation's, row for row
    let stale = index::status::for_opened(&pinned);
    assert_eq!(stale["provenance"], "live", "{stale}");
    assert_eq!(
        stale["generation"], gen1,
        "a pinned snapshot borrowed a newer generation: {stale}"
    );
    assert_eq!(corpus_value(&stale, "files"), files1, "{stale}");
    assert_eq!(corpus_value(&stale, "symbols"), symbols1, "{stale}");
    assert_ne!(files1, 0, "a populated generation never reports 0");
    assert_ne!(corpus_value(&stale, "files"), corpus_value(st2, "files"));

    // the resident service, on a fresh index, swaps rather than lying: its snapshot
    // reports the newest generation's counts when it has observed the store change
    let mut s = Serve::start(dir.path());
    let after = s.index_status(&root);
    assert_eq!(after["provenance"], "snapshot", "{after}");
    assert_eq!(after["generation"], gen2, "{after}");
    assert_eq!(
        corpus_value(&after, "files"),
        corpus_value(st2, "files"),
        "{after}"
    );
}

// `index stats` is one SQLite snapshot: while an incremental update is in flight the
// store already holds that update's batched rows but still names the previous
// generation, so the counts are null rather than a mix of two commits. Two separate
// production windows are reproduced, each read through the real CLI:
//
// 1. after `index update` committed its new rows and graph segment but before its
//    final `COMMIT` (the store is dirty and the new segment may already be visible to a
//    reader of the file), and
// 2. the in-place apply loop's intermediate commits: the dirty flag is set and rows are
//    already written, which is what a concurrent reader sees for most of an update.
#[test]
fn stats_during_an_update_reports_no_counts_rather_than_a_mix() {
    let r = repo();
    let root = r.path().to_str().unwrap().to_string();
    let dir = index_dir();
    let built = run(&["index", "build", &root], dir.path());
    let db = built["index_path"].as_str().unwrap().to_string();
    let before = run(&["index", "stats", &root], dir.path());
    let gen_before = corpus_value(&before["status"], "generation");
    let files_before = corpus_value(&before["status"], "files");

    // window 1: rows the update wrote are committed and the dirty flag is set; meta's
    // generation is not bumped yet. `index stats` must not pair the old generation with
    // a mix of the old and new rows.
    {
        let conn = rusqlite::Connection::open(&db).unwrap();
        conn.execute_batch(
            "PRAGMA journal_mode=WAL;
             UPDATE meta SET value = '1' WHERE key = 'incremental_in_progress';
             INSERT INTO files(path, lang, role, size, mtime_ns, stat_key, content_hash, parse_status, flags, symbol_count, line_count, fact_symbols)
             VALUES ('mid-update.go', 'go', 'source', 1, 0, 'x', 'y', 'none', 0, 0, 1, 0);",
        )
        .unwrap();
    }
    let mid = run(&["index", "stats", &root], dir.path());
    let st = &mid["status"];
    assert_eq!(mid["incremental_in_progress"], true, "{mid:#}");
    assert_eq!(st["provenance"], "live", "{st}");
    assert_eq!(
        st["generation"], gen_before,
        "a mid-update read still names the previous generation: {st}"
    );
    for k in [
        "files",
        "eligible_files",
        "chunks",
        "symbols",
        "references",
        "edges",
        "complete",
    ] {
        assert!(
            st[k].is_null(),
            "{k} must be null while an update is in flight, not a torn count: {st}"
        );
    }

    // window 2: clear the interrupt so the next `index update` runs, then the store is
    // clean again and the same generation reports its own counts.
    {
        let conn = rusqlite::Connection::open(&db).unwrap();
        conn.execute_batch(
            "UPDATE meta SET value = '0' WHERE key = 'incremental_in_progress';
             DELETE FROM files WHERE path = 'mid-update.go';",
        )
        .unwrap();
    }
    let after = run(&["index", "stats", &root], dir.path());
    let st = &after["status"];
    assert_eq!(st["generation"], gen_before, "{st}");
    assert_eq!(
        corpus_value(st, "files"),
        files_before,
        "the clean store reports the generation's own counts again: {st}"
    );
}

// Absent differs from empty: a directory with no index answers advisory with null
// counts, while an index built over a tree with no source files reports honest zeros.
#[test]
fn an_absent_index_is_advisory_and_an_empty_one_is_zero() {
    // absent: no index at this root, read through the one-shot path
    let empty_repo = TempDir::new().unwrap();
    git(empty_repo.path(), &["init", "-q"]);
    git(empty_repo.path(), &["config", "user.email", "t@t"]);
    git(empty_repo.path(), &["config", "user.name", "t"]);
    // a single README is a non-source file; the index builds with 0 eligible source files
    write(empty_repo.path(), "README.md", "nothing to index\n");
    git(empty_repo.path(), &["add", "-A"]);
    git(empty_repo.path(), &["commit", "-qm", "c"]);
    let elsewhere = TempDir::new().unwrap();
    let no_index = run(
        &["index", "stats", empty_repo.path().to_str().unwrap()],
        elsewhere.path(),
    );
    let st = &no_index["status"];
    assert_eq!(no_index["exists"], false, "{no_index:#}");
    assert_eq!(st["provenance"], "advisory", "{st}");
    assert!(st["generation"].is_null(), "{st}");
    for k in ["files", "chunks", "symbols"] {
        assert!(st[k].is_null(), "{k} must be null, not 0: {st}");
    }

    // empty: a real index over the README-only tree reports 0 files and 0 symbols
    let dir = index_dir();
    let built = run(
        &["index", "build", empty_repo.path().to_str().unwrap()],
        dir.path(),
    );
    assert_eq!(built["mode"], "full", "{built:#}");
    assert_eq!(built["coverage"]["eligible_files"], 0, "{built:#}");
    let stats = run(
        &["index", "stats", empty_repo.path().to_str().unwrap()],
        dir.path(),
    );
    let st = &stats["status"];
    assert_eq!(st["provenance"], "live", "{stats:#}");
    assert!(!st["generation"].is_null(), "{st}");
    assert_eq!(st["files"], 0, "{st}");
    assert_eq!(st["symbols"], 0, "{st}");
}

// The one-shot `index stats` payload is `live` and reads the current store, and its
// advisory payload (no store) is the same shape a caller reads from the service.
#[test]
fn stats_reports_the_store_it_reads() {
    let r = repo();
    let root = r.path().to_str().unwrap().to_string();
    let dir = index_dir();
    run(&["index", "build", &root], dir.path());
    let first = run(&["index", "stats", &root], dir.path());
    let gen1 = corpus_value(&first["status"], "generation");
    assert!(corpus_value(&first["status"], "files") >= 2);
    assert_eq!(first["status"]["provenance"], "live");

    write(
        r.path(),
        "pkg/c.ts",
        "export function three(): number { return 3; }\n",
    );
    git(r.path(), &["add", "-A"]);
    git(r.path(), &["commit", "-qm", "c"]);
    run(&["index", "update", &root], dir.path());
    let second = run(&["index", "stats", &root], dir.path());
    assert_eq!(second["status"]["provenance"], "live");
    assert!(corpus_value(&second["status"], "generation") > gen1);
    assert!(
        corpus_value(&second["status"], "files") > corpus_value(&first["status"], "files"),
        "the new file is counted: {second:#}"
    );
}
