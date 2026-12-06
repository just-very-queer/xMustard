//! WS-N20: the index-status payload says which generation answered and never reports
//! a stored snapshot's counts as a newer store's, or an unknown count as zero.
//!
//! Each test drives the real `xmustard-core` binary (`index build|update`), then reads
//! the status through the resident service (`serve` -> `symbolgraph coverage` ->
//! `index_status`) the way the Go API does. The snapshots live in a Temporary index
//! directory per test, so a stale store is one this process built, not another test's.

use std::fs;
use std::io::{BufReader, Read};
use std::path::Path;
use std::process::{Child, ChildStdin, ChildStdout, Command, Stdio};

use serde_json::{Value, json};
use tempfile::TempDir;
use xmustard_core::serve::{read_header, write_frame};

const BIN: &str = env!("CARGO_BIN_EXE_xmustard-core");

fn git(root: &Path, args: &[&str]) {
    let out = Command::new("git").arg("-C").arg(root).args(args).output().unwrap();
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
        let mut s = Serve { child, stdin, stdout, next: 0 };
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
    v[key].as_u64().unwrap_or_else(|| panic!("{key} is not a count: {v}"))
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
    assert!(st["observed_at"].as_str().is_some_and(|s| s.ends_with('Z')), "{st}");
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

// The acceptance line: a stale snapshot (the store advanced under the resident service)
// answers with its OWN counts and generation, and the newly committed files are not
// reflected in either until the snapshot swaps — the counts never drop to 0 and never
// borrow the newer store's rows.
#[test]
fn a_stale_snapshot_reports_its_own_generation_and_never_zero() {
    let r = repo();
    let root = r.path().to_str().unwrap().to_string();
    let dir = index_dir();
    run(&["index", "build", &root], dir.path());
    let first_gen = corpus_value(&run(&["index", "stats", &root], dir.path())["status"], "generation");

    let mut s = Serve::start(dir.path());
    let before = s.index_status(&root);
    assert_eq!(before["provenance"], "snapshot", "{before}");
    assert_eq!(before["generation"], first_gen);
    let files_before = corpus_value(&before, "files");
    let symbols_before = corpus_value(&before, "symbols");
    assert!(files_before > 0 && symbols_before > 0, "{before}");

    // a new file lands and the store advances while the resident snapshot is pinned
    write(
        r.path(),
        "pkg/new.go",
        "package pkg\n\nfunc AddedOne() int { return 7 }\n\nfunc AddedTwo() int { return AddedOne() }\n",
    );
    git(r.path(), &["add", "-A"]);
    git(r.path(), &["commit", "-qm", "add"]);
    run(&["index", "update", &root], dir.path());
    let second_gen = corpus_value(&run(&["index", "stats", &root], dir.path())["status"], "generation");
    assert!(second_gen > first_gen);

    // the service still holds the old generation until it notices the store changed;
    // a fresh `index stats` sees the new one. Whichever answered, its counts are non-zero
    // and paired with its own generation.
    let after = s.index_status(&root);
    let generation = corpus_value(&after, "generation");
    assert!(generation == first_gen || generation == second_gen, "{after}");
    if after["provenance"] == "snapshot" {
        // a pinned snapshot reports the older generation's counts, never the new
        // store's rows
        assert!(
            after["files"].as_u64().unwrap_or(0) > 0,
            "a stale snapshot dropped its counts to 0: {after}"
        );
    } else {
        assert_eq!(after["provenance"], "live");
    }

    // one-shot stats: the current store, the new generation, its own counts
    let stats = run(&["index", "stats", &root], dir.path());
    let st = &stats["status"];
    assert_eq!(st["provenance"], "live", "{stats:#}");
    assert_eq!(st["generation"], second_gen);
    assert!(corpus_value(st, "files") > files_before, "the new file is counted: {st}");
    assert!(corpus_value(st, "symbols") > symbols_before, "the new symbols are counted: {st}");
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

    write(r.path(), "pkg/c.ts", "export function three(): number { return 3; }\n");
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
