//! The intent lane's shipped path (WS-N34): `xmustard-core search --mode=intent` reads a
//! recorded fixture an operator selected and ranks the paraphrase it answers, and every
//! disabled/error path answers the deterministic hits unchanged with `semantic_unavailable`.
//! No test here opens a socket or reads a provider key.

use std::fs;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::process::{Command, Output};

use serde_json::Value;
use tempfile::TempDir;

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
    fs::write(&p, content).unwrap();
    // a file written within the second before a scan is always re-hashed on the next
    // update; backdate so the index's content hash is the one a search reads
    let an_hour_ago = std::time::SystemTime::now() - std::time::Duration::from_secs(3600);
    fs::File::options()
        .write(true)
        .open(&p)
        .unwrap()
        .set_modified(an_hour_ago)
        .unwrap();
}

fn repo(files: &[(&str, &str)]) -> TempDir {
    let dir = TempDir::new().unwrap();
    for (rel, content) in files {
        write(dir.path(), rel, content);
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    git(dir.path(), &["add", "-A"]);
    git(dir.path(), &["commit", "-qm", "c"]);
    dir
}

fn run(args: &[&str]) -> Output {
    Command::new(BIN).args(args).output().unwrap()
}

fn index(root: &Path, dir: &Path) {
    let out = run(&[
        "index",
        "build",
        root.to_str().unwrap(),
        "--index-dir",
        dir.to_str().unwrap(),
    ]);
    assert!(
        out.status.success(),
        "index build: {}",
        String::from_utf8_lossy(&out.stderr)
    );
}

/// `xmustard-core search <flags> <root> <workspace_id> <query> [limit]`.
fn search(root: &Path, index_dir: &Path, flags: &[&str], query: &str) -> Value {
    let mut base: Vec<String> = vec!["search".into()];
    base.extend(flags.iter().map(|a| a.to_string()));
    base.push(root.to_str().unwrap().into());
    base.push("ws".into());
    base.push(query.into());
    base.push("10".into());
    let out = Command::new(BIN)
        .args(&base)
        .env("XMUSTARD_INDEX_DIR", index_dir)
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "search {flags:?}: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    serde_json::from_slice(&out.stdout).unwrap()
}

/// A query that describes behavior and shares no identifier with the declaration finds it
/// through the recorded fixture, and only when the fixture is selected.
fn fixture() -> (TempDir, TempDir, PathBuf, TempDir) {
    let repo = repo(&[(
        "src/reconcile.rs",
        "/// Refreshes repository metadata after edits.\npub fn reconcile() {}\n",
    )]);
    let index_dir = TempDir::new().unwrap();
    // the index store refuses a directory other local users can write
    fs::set_permissions(index_dir.path(), fs::Permissions::from_mode(0o700)).unwrap();
    index(repo.path(), index_dir.path());
    let fixture_dir = TempDir::new().unwrap();
    let fixture = fixture_dir.path().join("intent.json");
    fs::write(
        &fixture,
        r#"{"behavior":{"file:src/reconcile.rs":0.9,"decl:src/reconcile.rs:2:reconcile":0.9}}"#,
    )
    .unwrap();
    // The recording must outlive the helper's stack; returning it alone dropped the
    // directory when `fixture()` returned, and the search then saw a missing file.
    (repo, index_dir, fixture, fixture_dir)
}

fn semantic(hit: &Value, degradation: &str) -> bool {
    hit["degradations"]
        .as_array()
        .map(|d| d.iter().any(|v| v.as_str() == Some(degradation)))
        .unwrap_or(false)
}

fn has_intent_lane(res: &Value) -> bool {
    res["hits"]
        .as_array()
        .map(|hits| {
            hits.iter().any(|hit| {
                hit["lanes_matched"]
                    .as_array()
                    .map(|lanes| lanes.iter().any(|l| l.as_str() == Some("intent")))
                    .unwrap_or(false)
            })
        })
        .unwrap_or(false)
}

#[test]
fn recorded_fixture_finds_the_paraphrase_only_when_enabled() {
    let (repo, index_dir, fixture, _fixture_dir) = fixture();
    let query = "update repository state after edits";

    // without the fixture the deterministic hits stand and the lane degrades
    let disabled = search(repo.path(), index_dir.path(), &["--mode=intent"], query);
    assert!(
        semantic(&disabled, "semantic_unavailable"),
        "a lane without a provider must name semantic_unavailable: {disabled:#}"
    );
    assert!(
        !has_intent_lane(&disabled),
        "a lane without a provider must not rank an intent hit: {disabled:#}"
    );

    // with it, the paraphrase is found and carries the probability
    let enabled = search(
        repo.path(),
        index_dir.path(),
        &[
            "--mode=intent",
            &format!("--intent-fixture={}", fixture.display()),
            "--intent-question=behavior",
        ],
        query,
    );
    assert!(
        !semantic(&enabled, "semantic_unavailable"),
        "an enabled fixture must not degrade: {enabled:#}"
    );
    let hit = enabled["hits"]
        .as_array()
        .unwrap()
        .iter()
        .find(|hit| hit["path"] == "src/reconcile.rs")
        .unwrap_or_else(|| panic!("the paraphrase found no hit: {enabled:#}"));
    assert!(
        hit["lanes_matched"]
            .as_array()
            .unwrap()
            .iter()
            .any(|l| l.as_str() == Some("intent")),
        "the hit must carry the intent lane: {hit:#}"
    );
    assert_eq!(hit["scores"]["intent"], 0.9);
    // and the deterministic hit is still there: the lane augments, it never replaces
    let plain = search(repo.path(), index_dir.path(), &[], query);
    assert!(
        plain["hits"]
            .as_array()
            .unwrap()
            .iter()
            .any(|h| h["path"] == "src/reconcile.rs")
    );
}

#[test]
fn a_missing_or_invalid_fixture_preserves_deterministic_hits() {
    let (repo, index_dir, _, _fixture_dir) = fixture();
    let query = "update repository state after edits";

    // a fixture that does not answer this question is not a ranking: the answer is the
    // deterministic hits and the closed degradation, never a failure
    let other = TempDir::new().unwrap();
    let empty = other.path().join("empty.json");
    fs::write(&empty, r#"{"other":{"file:src/reconcile.rs":0.9}}"#).unwrap();
    let unanswered = search(
        repo.path(),
        index_dir.path(),
        &[
            "--mode=intent",
            &format!("--intent-fixture={}", empty.display()),
            "--intent-question=behavior",
        ],
        query,
    );
    assert!(
        semantic(&unanswered, "semantic_unavailable"),
        "{unanswered:#}"
    );
    assert!(!unanswered["hits"].as_array().unwrap().is_empty());
    assert!(!has_intent_lane(&unanswered));

    // a missing file is the same answer
    let missing = search(
        repo.path(),
        index_dir.path(),
        &[
            "--mode=intent",
            &format!(
                "--intent-fixture={}",
                other.path().join("nope.json").display()
            ),
            "--intent-question=behavior",
        ],
        query,
    );
    assert!(semantic(&missing, "semantic_unavailable"), "{missing:#}");

    // and so is a probability outside [0,1]
    let bad = other.path().join("bad.json");
    fs::write(&bad, r#"{"behavior":{"file:src/reconcile.rs":1.5}}"#).unwrap();
    let invalid = search(
        repo.path(),
        index_dir.path(),
        &[
            "--mode=intent",
            &format!("--intent-fixture={}", bad.display()),
            "--intent-question=behavior",
        ],
        query,
    );
    assert!(semantic(&invalid, "semantic_unavailable"), "{invalid:#}");
}

#[test]
fn a_fixture_that_names_no_candidate_degrades_without_failing() {
    let (repo, index_dir, _, _fixture_dir) = fixture();
    // the fixture answers the question but with another candidate id: the provider is
    // called and refuses the mismatch, and the answer is still the deterministic hits
    let other = TempDir::new().unwrap();
    let wrong = other.path().join("wrong.json");
    fs::write(&wrong, r#"{"behavior":{"file:src/lib.rs":0.9}}"#).unwrap();
    let answer = search(
        repo.path(),
        index_dir.path(),
        &[
            "--mode=intent",
            &format!("--intent-fixture={}", wrong.display()),
            "--intent-question=behavior",
        ],
        "update repository state after edits",
    );
    assert!(semantic(&answer, "semantic_unavailable"), "{answer:#}");
    assert!(
        answer["hits"]
            .as_array()
            .unwrap()
            .iter()
            .any(|h| h["path"] == "src/reconcile.rs"),
        "a failed provider must not drop the deterministic hits: {answer:#}"
    );
}

#[test]
fn intent_mode_without_a_flag_keeps_todays_answer() {
    let (repo, index_dir, _, _fixture_dir) = fixture();
    let hybrid = search(repo.path(), index_dir.path(), &[], "reconcile");
    let intent = search(
        repo.path(),
        index_dir.path(),
        &["--mode=intent"],
        "reconcile",
    );
    assert_eq!(
        hybrid["hits"], intent["hits"],
        "an unconfigured intent mode must answer the deterministic hits byte for byte"
    );
}
