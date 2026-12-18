//! WS-22 (PAR-RT-11, PAR-FRESH-06): change tracking's per-call work is bounded, each
//! source file is read once per pass, and what cannot be determined is reported unknown
//! instead of 0. The baseline records why it was built, and drift reports it.

use std::fs;
use std::path::Path;
use std::process::{Command, Stdio};

use tempfile::TempDir;
use xmustard_core::changetrack::{
    self as ct, BaselineReason, ChangeBounds, ChangeSet, sides_parsed_on_this_thread,
    source_reads_on_this_thread,
};

mod memprobe;

fn git(dir: &Path, args: &[&str]) {
    let out = Command::new("git")
        .arg("-C")
        .arg(dir)
        .args(args)
        .output()
        .unwrap();
    assert!(out.status.success(), "git {args:?}: {out:?}");
}

fn repo(files: &[(&str, String)]) -> TempDir {
    let dir = TempDir::new().unwrap();
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    write(dir.path(), files);
    commit(dir.path());
    dir
}

fn write(dir: &Path, files: &[(&str, String)]) {
    for (path, body) in files {
        fs::write(dir.join(path), body).unwrap();
    }
}

fn commit(dir: &Path) {
    git(dir, &["add", "-A"]);
    git(dir, &["commit", "-qm", "c"]);
}

/// `n` functions of arity `params`, one per line block.
fn functions(n: usize, params: usize) -> String {
    let args: Vec<String> = (0..params).map(|i| format!("a{i}: u32")).collect();
    (0..n)
        .map(|i| format!("pub fn f{i}({}) -> u32 {{\n    {i}\n}}\n", args.join(", ")))
        .collect()
}

fn unknown_fields(cs: &ChangeSet) -> Vec<&str> {
    cs.unknown.iter().map(|u| u.field.as_str()).collect()
}

fn reads_during<T>(f: impl FnOnce() -> T) -> (T, u64) {
    let before = source_reads_on_this_thread();
    let out = f();
    (out, source_reads_on_this_thread() - before)
}

// The no-baseline branch used to list every tracked file and extract symbols from all
// of them with no cap. It now lists at most the cap, reads nothing, and says so.
#[test]
fn no_baseline_changed_since_is_capped_and_reports_truncation() {
    let files: Vec<(String, String)> = (0..12)
        .map(|i| (format!("m{i:02}.rs"), functions(3, 1)))
        .collect();
    let refs: Vec<(&str, String)> = files.iter().map(|(p, b)| (p.as_str(), b.clone())).collect();
    let r = repo(&refs);
    let data = TempDir::new().unwrap();
    let bounds = ChangeBounds {
        listed_files: 5,
        ..ChangeBounds::DEFAULT
    };

    let (cs, reads) =
        reads_during(|| ct::changed_since_baseline_bounded(data.path(), r.path(), "ws", bounds));
    assert_eq!(reads, 0, "no source file is read without a baseline");
    assert!(!cs.has_baseline);
    assert_eq!(cs.changed_files.as_ref().map(Vec::len), Some(5));
    assert_eq!(cs.changed_files_total, Some(12));
    let t = cs
        .truncation
        .as_ref()
        .expect("the capped listing reports truncation");
    assert_eq!(
        (
            t.files_listed,
            t.files_total,
            t.symbol_files_read,
            t.symbol_files_total
        ),
        (5, 12, 0, 12)
    );
    assert!(t.reason.contains("no index baseline"), "{}", t.reason);
    assert_eq!(cs.dirty_symbols, None);
    assert_eq!(cs.contract_breaks, None, "no baseline is not 0 breaks");
    assert_eq!(unknown_fields(&cs), ["dirty_symbols", "contract_breaks"]);

    // the default bounds still report the missing baseline as truncation, not a diff
    let cs = ct::changed_since_baseline(data.path(), r.path(), "ws");
    assert_eq!(cs.changed_files_total, Some(12));
    assert!(cs.truncation.is_some() && cs.contract_breaks.is_none());
}

// symbol_signature used to re-read the file for every symbol. A baseline build and a
// changed-since pass now read each source file once, whatever its symbol count.
#[test]
fn signature_pass_reads_each_file_once() {
    let r = repo(&[
        ("m.rs", functions(40, 1)),
        ("other.rs", functions(3, 1)),
        ("README.md", "# readme\n".to_string()),
    ]);
    let data = TempDir::new().unwrap();
    let (baseline, reads) = reads_during(|| {
        ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap()
    });
    assert_eq!(reads, 2, "one read per source file");
    assert_eq!(baseline.signatures.len(), 43);

    write(r.path(), &[("m.rs", functions(40, 2))]); // every signature changes arity
    let (cs, reads) = reads_during(|| ct::working_tree_changes(data.path(), r.path(), "ws"));
    assert_eq!(reads, 1, "only the changed file is read, once");
    assert_eq!(cs.contract_breaks, Some(40), "{:?}", cs.unknown);

    commit(r.path());
    let (cs, reads) = reads_during(|| ct::changed_since_baseline(data.path(), r.path(), "ws"));
    assert_eq!(reads, 1);
    assert_eq!(
        (cs.contract_breaks, cs.dirty_symbols_total),
        (Some(40), Some(40))
    );
    assert!(cs.truncation.is_none() && cs.unknown.is_empty(), "{cs:?}");
    let first = &cs.dirty_symbols.as_ref().unwrap()[0];
    assert_eq!(first.signature_change.as_deref(), Some("params 1→2"));
}

// Past the symbol-file cap the pass is partial: modified files are read before added
// ones, and the contract-break count is unknown rather than a smaller exact number.
// The symbol cap only limits the listing: counts stay exact and breaks are listed first.
#[test]
fn symbol_caps_keep_contract_breaks_and_exact_counts() {
    let r = repo(&[("b1.rs", functions(2, 1)), ("b2.rs", functions(2, 1))]);
    let data = TempDir::new().unwrap();
    ct::build_index_baseline(data.path(), r.path(), "ws").unwrap();
    write(
        r.path(),
        &[
            ("a1.rs", functions(2, 1)),
            ("a2.rs", functions(2, 1)),
            ("a3.rs", functions(2, 1)),
            ("b1.rs", functions(2, 2)),
            ("b2.rs", functions(2, 2)),
        ],
    );
    commit(r.path());
    let bounds = ChangeBounds {
        symbol_files: 2,
        ..ChangeBounds::DEFAULT
    };
    let (cs, reads) =
        reads_during(|| ct::changed_since_baseline_bounded(data.path(), r.path(), "ws", bounds));
    assert_eq!(reads, 2);
    let t = cs
        .truncation
        .as_ref()
        .expect("a partial symbol pass is truncation");
    assert_eq!((t.symbol_files_read, t.symbol_files_total), (2, 5));
    let paths: Vec<&str> = cs
        .dirty_symbols
        .as_ref()
        .unwrap()
        .iter()
        .map(|s| s.path.as_str())
        .collect();
    assert_eq!(
        paths,
        ["b1.rs", "b1.rs", "b2.rs", "b2.rs"],
        "modified files first"
    );
    assert_eq!((cs.contract_breaks, cs.dirty_symbols_total), (None, None));
    assert_eq!(unknown_fields(&cs), ["dirty_symbols", "contract_breaks"]);
    assert_eq!(
        cs.changed_files_total,
        Some(5),
        "every changed file is still counted"
    );

    // 4 breaks (b1, b2) and 6 added symbols; a 5-symbol listing keeps every break
    let listing = ChangeBounds {
        symbols: 5,
        ..ChangeBounds::DEFAULT
    };
    let cs = ct::changed_since_baseline_bounded(data.path(), r.path(), "ws", listing);
    let listed = cs.dirty_symbols.as_ref().unwrap();
    assert_eq!(listed.len(), 5);
    assert_eq!(
        listed.iter().filter(|s| s.contract_break).count(),
        4,
        "{listed:?}"
    );
    assert_eq!(
        (cs.contract_breaks, cs.dirty_symbols_total),
        (Some(4), Some(10))
    );
    assert!(
        cs.unknown.is_empty(),
        "a listing cap leaves the counts exact: {:?}",
        cs.unknown
    );
    let t = cs
        .truncation
        .as_ref()
        .expect("a capped listing is truncation");
    assert_eq!((t.symbols_listed, t.symbols_total), (5, 10));
    let order: Vec<&str> = listed.iter().map(|s| s.path.as_str()).collect();
    assert!(
        order.windows(2).all(|w| w[0] <= w[1]),
        "changed-file order: {order:?}"
    );
}

// A worktree Git cannot list used to read as "nothing changed" (and a baseline built
// from it as an empty repository). Now its counts are unknown, drift says why, and no
// baseline is written.
#[test]
fn unlistable_worktree_is_unknown_not_zero() {
    let plain = TempDir::new().unwrap();
    fs::write(plain.path().join("a.rs"), functions(1, 1)).unwrap();
    let data = TempDir::new().unwrap();

    for cs in [
        ct::changed_since_baseline(data.path(), plain.path(), "ws"),
        ct::working_tree_changes(data.path(), plain.path(), "ws"),
    ] {
        assert_eq!(cs.changed_files, None, "{cs:?}");
        assert_eq!(cs.changed_files_total, None);
        assert_eq!(cs.contract_breaks, None);
        assert_eq!(
            unknown_fields(&cs),
            ["changed_files", "dirty_symbols", "contract_breaks"]
        );
        assert!(cs.unknown[0].reason.starts_with("git "), "{:?}", cs.unknown);
    }
    let drift = ct::detect_drift(data.path(), plain.path(), "ws");
    assert!(drift.stale && drift.error.is_some(), "{drift:?}");
    assert!(ct::rebaseline(data.path(), plain.path(), "ws", BaselineReason::FirstGround).is_err());
    assert!(
        ct::load_index_baseline(data.path(), "ws").is_none(),
        "no empty baseline"
    );
}

// The baseline records why it was built; drift reports when, whether automatically and
// why, and whether the worktree is dirty. A baseline from before reasons reads as admin.
#[test]
fn drift_reports_the_baseline_reason() {
    let r = repo(&[("a.rs", functions(1, 1))]);
    let data = TempDir::new().unwrap();
    let drift = ct::detect_drift(data.path(), r.path(), "ws");
    assert!(!drift.has_baseline && drift.baseline_reason.is_none() && drift.error.is_none());

    let b = ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::FirstGround).unwrap();
    let summary = ct::BaselineSummary::from(&b);
    assert!(summary.auto && summary.head.is_some() && !summary.dirty);
    let drift = ct::detect_drift(data.path(), r.path(), "ws");
    assert!(drift.has_baseline && !drift.stale, "{drift:?}");
    assert_eq!(drift.baseline_reason, Some(BaselineReason::FirstGround));
    assert!(BaselineReason::FirstGround.auto() && !BaselineReason::Admin.auto());
    assert_eq!(
        drift.baseline_indexed_at.as_deref(),
        Some(b.indexed_at.as_str())
    );
    assert_eq!(drift.baseline_head, b.fingerprint.head_sha);

    write(r.path(), &[("a.rs", functions(1, 2))]);
    assert!(ct::detect_drift(data.path(), r.path(), "ws").dirty);

    let path = data.path().join("workspaces/ws/index_baseline.json");
    let mut legacy: serde_json::Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
    legacy.as_object_mut().unwrap().remove("reason");
    fs::write(&path, serde_json::to_vec(&legacy).unwrap()).unwrap();
    let drift = ct::detect_drift(data.path(), r.path(), "ws");
    assert_eq!(drift.baseline_reason, Some(BaselineReason::Admin));

    fs::write(&path, b"{not json").unwrap();
    let drift = ct::detect_drift(data.path(), r.path(), "ws");
    assert!(
        !drift.has_baseline && drift.reasons[0].contains("unreadable"),
        "{drift:?}"
    );
    assert!(
        drift
            .baseline_error
            .as_deref()
            .unwrap()
            .contains("unreadable"),
        "an unreadable baseline is told apart from a missing one: {drift:?}"
    );
    for r in BaselineReason::ALL {
        assert_eq!(BaselineReason::parse(r.as_str()), Some(r));
    }
}

fn sha256_hex(bytes: &[u8]) -> String {
    use sha2::{Digest, Sha256};
    format!("{:x}", Sha256::digest(bytes))
}

/// The signature keys stored for the symbols named `name` (path, qualified name, kind,
/// arity, ordinal; the value is the signature hash).
fn sig_of<'a>(b: &'a ct::IndexBaseline, name: &str) -> Vec<&'a str> {
    let infix = format!("\u{1f}{name}\u{1f}");
    b.signatures
        .keys()
        .filter(|k| k.contains(&infix))
        .map(String::as_str)
        .collect()
}

// An automatic baseline taken while the worktree has uncommitted changes used to take
// them in, so their contract breaks read as 0 and were never reported. It is now the
// committed state: each dirty tracked path as HEAD has it (content or absence), read
// once from HEAD; untracked files are not part of it. An explicit rebaseline still
// accepts the worktree, and says so.
#[test]
fn automatic_baseline_takes_the_committed_state_of_dirty_paths() {
    let head_lib = "pub fn add(a: u32) -> u32 {\n    a\n}\n";
    let head_gone = functions(1, 1);
    let r = repo(&[
        ("lib.rs", head_lib.to_string()),
        ("gone.rs", head_gone.clone()),
        ("other.rs", functions(2, 1)),
        ("big.bin", "x".repeat(8 << 20) + "y"), // past the hashing cap, in HEAD too
    ]);
    let lib = "pub fn add(a: u32, b: u32) -> u32 {\n    a + b\n}\n";
    write(
        r.path(),
        &[
            ("lib.rs", lib.to_string()),
            ("new.rs", functions(1, 1)),
            ("notes.txt", "untracked\n".to_string()),
            ("big.bin", "z".repeat(8 << 20) + "y"),
        ],
    );
    git(r.path(), &["add", "new.rs"]);
    fs::remove_file(r.path().join("gone.rs")).unwrap();
    let data = TempDir::new().unwrap();

    let (b, reads) = reads_during(|| {
        ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap()
    });
    assert_eq!(
        reads, 3,
        "lib.rs and gone.rs from HEAD, other.rs from the worktree"
    );
    assert_eq!(
        sig_of(&b, "add"),
        ["lib.rs\u{1f}add\u{1f}Function\u{1f}1\u{1f}0"]
    );
    assert_eq!(
        b.file_hashes.get("lib.rs"),
        Some(&sha256_hex(head_lib.as_bytes()))
    );
    assert_eq!(
        b.file_hashes.get("gone.rs"),
        Some(&sha256_hex(head_gone.as_bytes()))
    );
    for absent in ["new.rs", "notes.txt", "big.bin"] {
        assert!(
            !b.file_hashes.contains_key(absent),
            "{absent} is not committed content"
        );
    }
    assert_eq!((b.from_head, b.fingerprint.dirty), (4, false));
    let summary = ct::BaselineSummary::from(&b);
    assert!(!summary.dirty && summary.from_head == 4);

    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    assert_eq!(cs.contract_breaks, Some(1), "{cs:?}");
    let add = cs
        .dirty_symbols
        .as_ref()
        .unwrap()
        .iter()
        .find(|s| s.symbol == "add");
    assert!(add.is_some_and(|s| s.contract_break), "{cs:?}");
    let drift = ct::detect_drift(data.path(), r.path(), "ws");
    assert!(
        drift.content_changed && drift.baseline_dirty == Some(false),
        "{drift:?}"
    );

    // HEAD's bytes hash as the worktree's do: undoing the changes leaves no drift
    git(r.path(), &["rm", "-q", "--cached", "new.rs"]);
    git(
        r.path(),
        &["checkout", "-q", "--", "lib.rs", "gone.rs", "big.bin"],
    );
    let drift = ct::detect_drift(data.path(), r.path(), "ws");
    assert!(!drift.content_changed && !drift.head_changed, "{drift:?}");

    // an explicit rebaseline takes the edit in, and its fingerprint counts it
    write(r.path(), &[("lib.rs", lib.to_string())]);
    let b = ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Admin).unwrap();
    assert_eq!(
        sig_of(&b, "add"),
        ["lib.rs\u{1f}add\u{1f}Function\u{1f}2\u{1f}0"]
    );
    assert_eq!((b.from_head, b.fingerprint.dirty_path_count), (0, 1));
    assert_eq!(
        ct::detect_drift(data.path(), r.path(), "ws").baseline_dirty,
        Some(true)
    );
    assert_eq!(
        ct::working_tree_changes(data.path(), r.path(), "ws").contract_breaks,
        Some(0)
    );
}

// Before the first commit nothing is committed: an automatic baseline is empty and
// every tracked file is uncommitted; an explicit one takes them in.
#[test]
fn automatic_baseline_of_an_unborn_branch_is_empty() {
    let dir = TempDir::new().unwrap();
    git(dir.path(), &["init", "-q"]);
    write(dir.path(), &[("a.rs", functions(1, 1))]);
    git(dir.path(), &["add", "a.rs"]);
    let data = TempDir::new().unwrap();
    let b = ct::rebaseline(data.path(), dir.path(), "ws", BaselineReason::FirstGround).unwrap();
    assert!(b.file_hashes.is_empty() && b.signatures.is_empty() && b.from_head == 1);
    assert!(b.fingerprint.head_sha.is_none());
    let b = ct::rebaseline(data.path(), dir.path(), "ws", BaselineReason::Admin).unwrap();
    assert_eq!((b.file_hashes.len(), b.fingerprint.dirty), (1, true));
}

// A staged build replaces nothing: the caller records it, then renames it into place.
// Replacing a baseline that cannot be read says so instead of reporting none replaced.
#[test]
fn staged_rebaseline_replaces_nothing_and_names_an_unreadable_predecessor() {
    let r = repo(&[("a.rs", functions(1, 1))]);
    let data = TempDir::new().unwrap();
    let path = data.path().join("workspaces/ws/index_baseline.json");
    fs::create_dir_all(path.parent().unwrap()).unwrap();
    fs::write(&path, b"{torn").unwrap();

    let s = ct::rebaseline_summary(
        data.path(),
        r.path(),
        "ws",
        BaselineReason::HeadChanged,
        true,
    )
    .unwrap();
    assert!(s.replaced && s.previous_head.is_none(), "{s:?}");
    assert!(
        s.previous_error.as_deref().unwrap().contains("unreadable"),
        "{s:?}"
    );
    assert_eq!(
        fs::read(&path).unwrap(),
        b"{torn",
        "a staged build leaves the baseline"
    );
    let staged = ct::staged_baseline_path(data.path(), "ws");
    let b: ct::IndexBaseline = serde_json::from_slice(&fs::read(&staged).unwrap()).unwrap();
    assert_eq!(b.reason, BaselineReason::HeadChanged);

    fs::rename(&staged, &path).unwrap();
    let s =
        ct::rebaseline_summary(data.path(), r.path(), "ws", BaselineReason::Admin, false).unwrap();
    assert!(s.replaced && s.previous_error.is_none());
    assert_eq!(s.previous_head, b.fingerprint.head_sha);
}

// Changed files the extractor never reads (vendor/, node_modules/, ...) do not use up
// the symbol-file cap or make the pass partial.
#[test]
fn symbol_file_cap_counts_only_files_the_extractor_reads() {
    let r = repo(&[("a.rs", functions(1, 1))]);
    let data = TempDir::new().unwrap();
    ct::build_index_baseline(data.path(), r.path(), "ws").unwrap();
    fs::create_dir_all(r.path().join("vendor/dep")).unwrap();
    let vendored: Vec<(String, String)> = (0..3)
        .map(|i| (format!("vendor/dep/v{i}.rs"), functions(1, 1)))
        .collect();
    let refs: Vec<(&str, String)> = vendored
        .iter()
        .map(|(p, b)| (p.as_str(), b.clone()))
        .collect();
    write(r.path(), &refs);
    write(r.path(), &[("a.rs", functions(1, 2))]);
    commit(r.path());
    let bounds = ChangeBounds {
        symbol_files: 1,
        ..ChangeBounds::DEFAULT
    };
    let cs = ct::changed_since_baseline_bounded(data.path(), r.path(), "ws", bounds);
    assert_eq!(cs.changed_files_total, Some(4));
    assert_eq!(cs.contract_breaks, Some(1), "{cs:?}");
    assert!(cs.truncation.is_none() && cs.unknown.is_empty(), "{cs:?}");
}

// ---- C-HUNKGROUND: one change model for ground and changed-since ----

/// (path, qualified name, change) of each listed dirty symbol.
fn rows(cs: &ChangeSet) -> Vec<(String, String, String)> {
    cs.dirty_symbols
        .as_ref()
        .unwrap()
        .iter()
        .map(|s| (s.path.clone(), s.qualified_name.clone(), s.change.clone()))
        .collect()
}

fn row(path: &str, name: &str, change: &str) -> (String, String, String) {
    (path.into(), name.into(), change.into())
}

fn head(dir: &Path) -> String {
    let out = Command::new("git")
        .arg("-C")
        .arg(dir)
        .args(["rev-parse", "HEAD"])
        .output()
        .unwrap();
    String::from_utf8(out.stdout).unwrap().trim().to_string()
}

/// m.rs's 40 functions with f17's body edited on one line.
fn one_line_edit() -> String {
    functions(40, 1).replace("    17\n", "    17 + 1\n")
}

// A one-line body edit in a 40-symbol file used to list all 40 symbols of the file. It
// lists the one symbol the hunk touches, with its class and the index's kind, in the
// working changes and changed-since alike.
#[test]
fn a_one_line_edit_in_a_40_symbol_file_lists_one_symbol() {
    let r = repo(&[("m.rs", functions(40, 1))]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    write(r.path(), &[("m.rs", one_line_edit())]);

    let (cs, reads) = reads_during(|| ct::working_tree_changes(data.path(), r.path(), "ws"));
    assert_eq!(reads, 1, "one changed file, both sides read in one pass");
    assert_eq!(rows(&cs), [row("m.rs", "f17", "body")], "{cs:?}");
    assert_eq!(cs.dirty_symbols.as_ref().unwrap()[0].kind, "Function");
    assert_eq!(
        (cs.dirty_symbols_total, cs.contract_breaks),
        (Some(1), Some(0))
    );
    assert_eq!(
        (cs.granularity, cs.granularity_cause.as_deref()),
        ("hunk", None)
    );
    assert!(cs.whole_files.is_empty() && cs.unknown.is_empty(), "{cs:?}");

    commit(r.path());
    let cs = ct::changed_since_baseline(data.path(), r.path(), "ws");
    assert_eq!(rows(&cs), [row("m.rs", "f17", "body")], "{cs:?}");
    assert_eq!((cs.granularity, cs.contract_breaks), ("hunk", Some(0)));
}

// An edit outside every symbol (here a new import) touches none: the file falls back
// to listing every symbol, and says why. An untracked file is listed whole too.
#[test]
fn an_import_only_edit_falls_back_to_the_whole_file_with_a_cause() {
    let ts = "import { a } from './a';\nexport function f() {\n  return a;\n}\nexport function g() {\n  return 1;\n}\n";
    let r = repo(&[("a.ts", ts.to_string())]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    let imported = ts.replacen('\n', "\nimport { b } from './b';\n", 1);
    write(
        r.path(),
        &[
            ("a.ts", imported),
            (
                "n.ts",
                "export function n() {\n  return 0;\n}\n".to_string(),
            ),
        ],
    );
    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    assert_eq!(
        rows(&cs),
        [
            row("a.ts", "f", "modified"),
            row("a.ts", "g", "modified"),
            row("n.ts", "n", "added"),
        ],
        "{cs:?}"
    );
    assert_eq!(cs.granularity, "hunk");
    let whole: Vec<(&str, &str)> = cs
        .whole_files
        .iter()
        .map(|w| (w.path.as_str(), w.cause.as_str()))
        .collect();
    assert_eq!(whole.len(), 2, "{whole:?}");
    assert_eq!(whole[0].0, "a.ts");
    assert!(whole[0].1.contains("touch no symbol"), "{whole:?}");
    assert_eq!(whole[1].0, "n.ts");
    assert!(whole[1].1.starts_with("untracked"), "{whole:?}");
    assert_eq!(cs.contract_breaks, Some(0));
}

// The signature hash covers parameters and return types only: a decorator edit, and a
// body edit in a function whose default argument holds `{`, break no contract (the old
// text heuristic cut a signature at the first `{` or read on into the next lines).
#[test]
fn a_decorator_or_a_brace_default_argument_gives_no_false_break() {
    let py = "import functools\n\n\n@functools.cache\ndef f(x):\n    return x\n";
    let ts = "export function g(opts = { retries: 3 }) {\n  return opts.retries;\n}\n";
    let r = repo(&[("p.py", py.to_string()), ("t.ts", ts.to_string())]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    write(
        r.path(),
        &[
            (
                "p.py",
                py.replace("@functools.cache", "@functools.lru_cache(maxsize=2)"),
            ),
            ("t.ts", ts.replace("opts.retries;", "opts.retries + 1;")),
        ],
    );
    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    let names: Vec<String> = rows(&cs).into_iter().map(|(_, n, _)| n).collect();
    assert_eq!(names, ["f", "g"], "{cs:?}");
    assert_eq!(cs.contract_breaks, Some(0), "{cs:?}");
    assert!(
        cs.dirty_symbols
            .as_ref()
            .unwrap()
            .iter()
            .all(|s| !s.contract_break && s.change != "signature"),
        "{cs:?}"
    );
}

// A Go signature spread over more lines than the old six-line window: a change to its
// last parameter is a contract break.
#[test]
fn a_multi_line_go_signature_change_is_a_break() {
    let params: String = (0..8).map(|i| format!("\tp{i} int,\n")).collect();
    let go = format!(
        "package p\n\nfunc Run(\n{params}) error {{\n\treturn nil\n}}\n\nfunc Keep() int {{\n\treturn 1\n}}\n"
    );
    let r = repo(&[("p.go", go.clone())]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    write(
        r.path(),
        &[("p.go", go.replace("\tp7 int,", "\tp7 string,"))],
    );
    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    assert_eq!(rows(&cs), [row("p.go", "Run", "signature")], "{cs:?}");
    assert_eq!(cs.contract_breaks, Some(1), "{cs:?}");
    let run = &cs.dirty_symbols.as_ref().unwrap()[0];
    assert!(run.contract_break, "{run:?}");
    assert_eq!(
        run.signature_change.as_deref(),
        Some("parameter or return types changed")
    );
}

// An explicit baseline took the worktree as it was, so no commit holds its content:
// changed-since compares every symbol of each changed file with its stored hashes.
#[test]
fn an_admin_baseline_gives_file_granularity() {
    let r = repo(&[("m.rs", functions(40, 1))]);
    let data = TempDir::new().unwrap();
    ct::build_index_baseline(data.path(), r.path(), "ws").unwrap();
    write(r.path(), &[("m.rs", one_line_edit())]);
    commit(r.path());
    let cs = ct::changed_since_baseline(data.path(), r.path(), "ws");
    assert_eq!(cs.granularity, "file", "{cs:?}");
    assert!(
        cs.granularity_cause.as_deref().unwrap().contains("admin"),
        "{cs:?}"
    );
    assert_eq!(
        (cs.dirty_symbols_total, cs.contract_breaks),
        (Some(40), Some(0))
    );
    assert!(rows(&cs).iter().all(|(_, _, c)| c == "modified"));

    // the working changes still diff HEAD by hunks against a clean explicit baseline
    write(r.path(), &[("m.rs", functions(40, 1))]);
    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    assert_eq!((cs.granularity, cs.dirty_symbols_total), ("hunk", Some(1)));
}

// A baseline commit a rewrite and a gc took away cannot be diffed: changed-since falls
// back to the file-granular pass and names the commit.
#[test]
fn an_unreachable_baseline_commit_gives_file_with_a_cause() {
    let r = repo(&[("m.rs", functions(40, 1))]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    let gone = head(r.path());
    git(r.path(), &["commit", "-q", "--amend", "-m", "rewritten"]);
    git(r.path(), &["reflog", "expire", "--expire=now", "--all"]);
    git(r.path(), &["gc", "-q", "--prune=now"]);
    let probe = Command::new("git")
        .arg("-C")
        .arg(r.path())
        .args(["cat-file", "-e", &format!("{gone}^{{commit}}")])
        .output()
        .unwrap();
    assert!(!probe.status.success(), "the old commit must be gone");
    write(r.path(), &[("m.rs", functions(40, 2))]);
    commit(r.path());

    let cs = ct::changed_since_baseline(data.path(), r.path(), "ws");
    assert_eq!(cs.granularity, "file", "{cs:?}");
    let cause = cs.granularity_cause.as_deref().unwrap();
    assert!(
        cause.contains(&gone) && cause.contains("not in the repository"),
        "{cause}"
    );
    // the stored hashes still find every break
    assert_eq!(
        (cs.dirty_symbols_total, cs.contract_breaks),
        (Some(40), Some(40))
    );
}

// A baseline written before signature hashes stores declaration text. Where its stored
// signatures are needed (the file-granular pass) contract breaks are unknown with the
// cause `signature format v1`; an automatic one still diffs by hunks from its commit.
#[test]
fn a_v1_baseline_gives_its_cause() {
    let r = repo(&[(
        "lib.rs",
        "pub fn add(a: u32) -> u32 {\n    a\n}\n".to_string(),
    )]);
    let data = TempDir::new().unwrap();
    ct::build_index_baseline(data.path(), r.path(), "ws").unwrap();
    let path = data.path().join("workspaces/ws/index_baseline.json");
    let mut v1: serde_json::Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
    let obj = v1.as_object_mut().unwrap();
    obj.remove("signature_format");
    obj.insert(
        "signatures".into(),
        serde_json::json!({"lib.rs\u{1f}\u{1f}add": "pub fn add(a: u32) -> u32"}),
    );
    fs::write(&path, serde_json::to_vec(&v1).unwrap()).unwrap();
    assert_eq!(
        ct::load_index_baseline(data.path(), "ws")
            .unwrap()
            .signature_format,
        1
    );
    write(
        r.path(),
        &[(
            "lib.rs",
            "pub fn add(a: u32, b: u32) -> u32 {\n    a + b\n}\n".to_string(),
        )],
    );
    commit(r.path());

    let cs = ct::changed_since_baseline(data.path(), r.path(), "ws");
    assert_eq!(cs.granularity, "file", "{cs:?}");
    assert_eq!(cs.contract_breaks, None, "{cs:?}");
    let why = cs
        .unknown
        .iter()
        .find(|u| u.field == "contract_breaks")
        .unwrap();
    assert!(why.reason.contains("signature format v1"), "{why:?}");
    assert_eq!(rows(&cs), [row("lib.rs", "add", "modified")]);

    obj_reason(&path, "registration");
    let cs = ct::changed_since_baseline(data.path(), r.path(), "ws");
    assert_eq!(
        (cs.granularity, cs.contract_breaks),
        ("hunk", Some(1)),
        "{cs:?}"
    );
    assert_eq!(
        cs.dirty_symbols.as_ref().unwrap()[0]
            .signature_change
            .as_deref(),
        Some("params 1→2")
    );
}

/// Rewrite the stored baseline's reason.
fn obj_reason(path: &Path, reason: &str) {
    let mut b: serde_json::Value = serde_json::from_slice(&fs::read(path).unwrap()).unwrap();
    b["reason"] = serde_json::Value::from(reason);
    fs::write(path, serde_json::to_vec(&b).unwrap()).unwrap();
}

// A large dirty tree (a file past 256 KiB and a deleted one among them) lists the rows
// in path order, each file read once.
#[test]
fn a_large_dirty_tree_lists_each_file_once_in_path_order() {
    // past the per-thread size line (256 KiB); an edit within the file's symbol bound
    let big = functions(9000, 1);
    assert!(big.len() > 256 * 1024);
    let mut files: Vec<(String, String)> = (0..40)
        .map(|i| (format!("m{i:02}.rs"), functions(40, 1)))
        .collect();
    files.push(("big.rs".into(), big.clone()));
    files.push(("gone.rs".into(), functions(2, 1)));
    let refs: Vec<(&str, String)> = files.iter().map(|(p, b)| (p.as_str(), b.clone())).collect();
    let r = repo(&refs);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    let edits: Vec<(String, String)> = (0..40)
        .map(|i| (format!("m{i:02}.rs"), one_line_edit()))
        .chain([("big.rs".into(), big.replace("    321\n", "    321 + 1\n"))])
        .collect();
    let refs: Vec<(&str, String)> = edits.iter().map(|(p, b)| (p.as_str(), b.clone())).collect();
    write(r.path(), &refs);
    fs::remove_file(r.path().join("gone.rs")).unwrap();

    let (cs, reads) = reads_during(|| ct::working_tree_changes(data.path(), r.path(), "ws"));
    assert_eq!(reads, 42, "each changed file read once");
    let mut want = vec![
        row("big.rs", "f321", "body"),
        row("gone.rs", "f0", "removed"),
        row("gone.rs", "f1", "removed"),
    ];
    want.extend((0..40).map(|i| row(&format!("m{i:02}.rs"), "f17", "body")));
    assert_eq!(rows(&cs), want, "{:?}", cs.whole_files);
    assert_eq!((cs.dirty_symbols_total, cs.granularity), (Some(43), "hunk"));
    assert!(cs.truncation.is_none() && cs.unknown.is_empty(), "{cs:?}");
}

fn parsed_during<T>(f: impl FnOnce() -> T) -> (T, u64) {
    let before = sides_parsed_on_this_thread();
    let out = f();
    (out, sides_parsed_on_this_thread() - before)
}

/// The rows, counts and granularity of a change set: what two passes must agree on.
fn answer(cs: &ChangeSet) -> (Vec<(String, String, String)>, Option<usize>, Option<usize>) {
    (rows(cs), cs.dirty_symbols_total, cs.contract_breaks)
}

// A side parsed once is not parsed again (C-HUNKGROUND round 2: ground on a dirty tree
// parsed both sides of every changed file on every call). A second pass over the same
// dirty tree parses no side and answers the same; editing one file parses its new side
// alone; a damaged cache file is ignored and replaced, and changed-since shares it.
#[test]
fn a_second_pass_reads_unchanged_sides_from_the_cache() {
    let files: Vec<(String, String)> = (0..12)
        .map(|i| {
            (
                format!("m{i:02}.rs"),
                format!("// file {i}\n{}", functions(40, 1)),
            )
        })
        .collect();
    let refs: Vec<(&str, String)> = files.iter().map(|(p, b)| (p.as_str(), b.clone())).collect();
    let r = repo(&refs);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    let edit = |b: &String| b.replace("    17\n", "    17 + 1\n");
    let edits: Vec<(&str, String)> = files.iter().map(|(p, b)| (p.as_str(), edit(b))).collect();
    write(r.path(), &edits);
    let cache = data.path().join("workspaces/ws/change_side_facts.bin");

    let (first, parsed) = parsed_during(|| ct::working_tree_changes(data.path(), r.path(), "ws"));
    assert_eq!(parsed, 24, "both sides of 12 changed files");
    assert_eq!(first.dirty_symbols_total, Some(12), "{first:?}");
    assert!(cache.is_file(), "the pass keeps what it parsed");
    let (second, parsed) = parsed_during(|| ct::working_tree_changes(data.path(), r.path(), "ws"));
    assert_eq!(parsed, 0, "an unchanged dirty tree parses nothing");
    assert_eq!(answer(&second), answer(&first));

    write(
        r.path(),
        &[(
            "m03.rs",
            edit(&files[3].1).replace("    20\n", "    20 + 1\n"),
        )],
    );
    let (third, parsed) = parsed_during(|| ct::working_tree_changes(data.path(), r.path(), "ws"));
    assert_eq!(parsed, 1, "the edited file's new side alone");
    assert_eq!(third.dirty_symbols_total, Some(13), "{third:?}");
    assert!(rows(&third).contains(&row("m03.rs", "f20", "body")));

    fs::write(&cache, b"damaged").unwrap();
    let (fourth, parsed) = parsed_during(|| ct::working_tree_changes(data.path(), r.path(), "ws"));
    assert_eq!(parsed, 24, "a damaged cache is ignored");
    assert_eq!(answer(&fourth), answer(&third));
    let (_, parsed) = parsed_during(|| ct::working_tree_changes(data.path(), r.path(), "ws"));
    assert_eq!(parsed, 0, "and replaced");

    // changed-since an automatic baseline reads the baseline commit's sides: HEAD's here
    let (since, parsed) = parsed_during(|| ct::changed_since_baseline(data.path(), r.path(), "ws"));
    assert_eq!(
        parsed, 0,
        "the same old and new sides as the working changes"
    );
    assert_eq!(answer(&since), answer(&third));
}

// An old side past the size cap is unreadable, not missing: the file is not relabelled
// added (every symbol `added`, no contract checked). The pass names it with why, and is
// partial, so contract breaks are unknown.
#[test]
fn an_old_side_past_the_size_cap_is_unreadable_not_added() {
    let pad = "// padding line of a file past the read cap\n".repeat((9 << 20) / 44);
    let r = repo(&[
        ("big.rs", format!("{}{pad}", functions(3, 1))),
        ("m.rs", functions(40, 1)),
    ]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    write(
        r.path(),
        &[
            ("big.rs", functions(3, 1).replace("    1\n", "    1 + 1\n")),
            ("m.rs", one_line_edit()),
        ],
    );

    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    assert_eq!(rows(&cs), [row("m.rs", "f17", "body")], "{cs:?}");
    assert_eq!(cs.contract_breaks, None, "{cs:?}");
    let why = cs
        .unknown
        .iter()
        .find(|u| u.field == "contract_breaks")
        .map(|u| u.reason.clone())
        .unwrap_or_default();
    assert!(
        why.contains("big.rs: its old side is past the size cap"),
        "{why}"
    );
}

// Past Myers' edit bound (500 edits) the diff is one hunk over the whole middle, and the
// changeset's byte comparison still leaves every unchanged symbol inside it out: 45
// rewritten functions among 15 untouched ones list the 45, at hunk granularity.
#[test]
fn past_the_edit_bound_only_the_changed_symbols_are_listed() {
    let body = |i: usize, delta: &str| -> String {
        let lines: String = (0..11)
            .map(|l| format!("    let a{l} = {i}{delta};\n"))
            .collect();
        format!("pub fn f{i}() -> u32 {{\n{lines}    a0\n}}\n")
    };
    let old: String = (0..60).map(|i| body(i, "")).collect();
    let new: String = (0..60)
        .map(|i| body(i, if i % 4 == 1 { "" } else { " + 1" }))
        .collect();
    let r = repo(&[("m.rs", old)]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    write(r.path(), &[("m.rs", new)]);

    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    let want: Vec<_> = (0..60)
        .filter(|i| i % 4 != 1)
        .map(|i| row("m.rs", &format!("f{i}"), "body"))
        .collect();
    assert_eq!(want.len(), 45);
    let mut got = rows(&cs);
    got.sort_by_key(|(_, n, _)| n[1..].parse::<usize>().unwrap());
    assert_eq!(got, want, "{:?}", cs.whole_files);
    assert_eq!((cs.granularity, cs.contract_breaks), ("hunk", Some(0)));
    assert!(cs.whole_files.is_empty() && cs.unknown.is_empty(), "{cs:?}");
}

// A function moved to another file is one `moved` row at its new place, matched across
// the files the pass reads one at a time (its removed row folds into the move).
#[test]
fn a_function_moved_across_files_is_one_moved_row() {
    let a = "pub fn keep() -> u32 {\n    1\n}\n\npub fn wander(x: u32) -> u32 {\n    let y = x * 3;\n    y + 7\n}\n";
    let b = "pub fn stay() -> u32 {\n    2\n}\n";
    let r = repo(&[("a.rs", a.to_string()), ("b.rs", b.to_string())]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    let moved = "\npub fn wander(x: u32) -> u32 {\n    let y = x * 3;\n    y + 7\n}\n";
    write(
        r.path(),
        &[
            ("a.rs", "pub fn keep() -> u32 {\n    1\n}\n".to_string()),
            ("b.rs", format!("{b}{moved}")),
        ],
    );

    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    assert_eq!(rows(&cs), [row("b.rs", "wander", "moved")], "{cs:?}");
    assert_eq!(
        (cs.dirty_symbols_total, cs.contract_breaks),
        (Some(1), Some(0))
    );
}

// A file staged as added and then deleted from the worktree (porcelain `AD`) has no side
// at all: HEAD lacks it and the worktree lacks it. It used to be asked of HEAD, found
// missing and called unreadable, which made the whole pass partial and the
// contract-break count null. It now changes nothing.
#[test]
fn a_file_staged_and_then_deleted_changes_nothing() {
    let r = repo(&[("m.rs", functions(4, 1))]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    write(
        r.path(),
        &[
            (
                "m.rs",
                functions(4, 1).replace("f2(a0: u32)", "f2(a0: u32, a1: u32)"),
            ),
            ("x.rs", functions(2, 1)),
        ],
    );
    git(r.path(), &["add", "x.rs"]);
    fs::remove_file(r.path().join("x.rs")).unwrap();

    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    assert_eq!(rows(&cs), [row("m.rs", "f2", "signature")], "{cs:?}");
    assert_eq!(
        (cs.dirty_symbols_total, cs.contract_breaks),
        (Some(1), Some(1)),
        "{cs:?}"
    );
    assert!(cs.unknown.is_empty() && cs.truncation.is_none(), "{cs:?}");
}

// Deleted files are read last and list only removed symbols, which are never contract
// breaks. More deleted files than the symbol-file cap leaves room for make the
// dirty-symbol total partial but keep the contract-break count exact; a file that is
// not deleted left past the cap still makes it unknown.
#[test]
fn deleted_files_past_the_cap_keep_the_contract_break_count() {
    let mut files = vec![
        ("m0.rs".to_string(), functions(3, 1)),
        ("m1.rs".to_string(), functions(3, 1)),
    ];
    files.extend((0..4).map(|i| (format!("d{i}.rs"), functions(2, 1))));
    let refs: Vec<(&str, String)> = files.iter().map(|(p, b)| (p.as_str(), b.clone())).collect();
    let r = repo(&refs);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    write(
        r.path(),
        &[
            (
                "m0.rs",
                functions(3, 1).replace("f1(a0: u32)", "f1(a0: u32, a1: u32)"),
            ),
            ("m1.rs", functions(3, 1).replace("    2\n", "    2 + 1\n")),
        ],
    );
    for i in 0..4 {
        fs::remove_file(r.path().join(format!("d{i}.rs"))).unwrap();
    }
    let bounds = |symbol_files| ChangeBounds {
        symbol_files,
        ..ChangeBounds::DEFAULT
    };

    let cs = ct::working_tree_changes_bounded(data.path(), r.path(), "ws", bounds(3));
    assert_eq!(cs.contract_breaks, Some(1), "{cs:?}");
    assert_eq!(cs.dirty_symbols_total, None, "{cs:?}");
    assert_eq!(unknown_fields(&cs), ["dirty_symbols"], "{cs:?}");
    let t = cs.truncation.as_ref().unwrap();
    assert_eq!((t.symbol_files_read, t.symbol_files_total), (3, 6), "{t:?}");

    let cs = ct::working_tree_changes_bounded(data.path(), r.path(), "ws", bounds(1));
    assert_eq!(cs.contract_breaks, None, "{cs:?}");
    assert_eq!(unknown_fields(&cs), ["dirty_symbols", "contract_breaks"]);
}

// A baseline from before `taken_in` was recorded, taken from a dirty worktree, may have
// hashed worktree content rather than its commit's. The working changes already treat it
// as one that took in uncommitted paths; changed-since now agrees and falls back to the
// file-granular pass with a cause, instead of diffing from the commit and reporting
// edits that baseline had accepted.
#[test]
fn a_legacy_dirty_baseline_is_not_its_commits_content() {
    let r = repo(&[("m.rs", functions(40, 1))]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    let path = data.path().join("workspaces/ws/index_baseline.json");
    let mut b: serde_json::Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
    b.as_object_mut().unwrap().remove("taken_in");
    b["fingerprint"]["dirty"] = serde_json::Value::from(true);
    fs::write(&path, serde_json::to_vec(&b).unwrap()).unwrap();
    let loaded = ct::load_index_baseline(data.path(), "ws").unwrap();
    assert!(loaded.taken_in.is_none() && loaded.fingerprint.dirty);
    write(r.path(), &[("m.rs", one_line_edit())]);
    commit(r.path());

    let cs = ct::changed_since_baseline(data.path(), r.path(), "ws");
    assert_eq!(cs.granularity, "file", "{cs:?}");
    assert!(
        cs.granularity_cause
            .as_deref()
            .unwrap()
            .contains("dirty worktree"),
        "{cs:?}"
    );
}

// The side-facts cache at its byte bound costs a pass the entries it uses, not the file
// (minimax-m4 round 4: opening read the whole file and decoded a second copy of every
// entry, held through the pass). A one-shot working-changes child with the resident
// worker's allocator environment (`rustcore.coreChildEnv("serve")`) runs over a cache
// padded to the bound with entries it never uses, and with no cache; both parse the
// edited file's new side and rewrite the cache, the first copying the padding.
#[test]
fn a_full_side_cache_costs_a_pass_only_what_it_uses() {
    const MAX_BYTES: usize = 4 << 20; // side_cache::MAX_BYTES
    let r = repo(&[("a.rs", functions(40, 1))]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    write(
        r.path(),
        &[("a.rs", functions(40, 1).replace("    17\n", "    17 + 1\n"))],
    );
    ct::working_tree_changes(data.path(), r.path(), "ws");
    let cache = data.path().join("workspaces/ws/change_side_facts.bin");
    let mut full = fs::read(&cache).unwrap();
    for i in 0.. {
        let key = format!("rust\u{1f}0\u{1f}{i:040}");
        let payload = vec![0x5a_u8; 200 << 10];
        if full.len() + 8 + key.len() + payload.len() > MAX_BYTES {
            break;
        }
        full.extend_from_slice(&(key.len() as u32).to_le_bytes());
        full.extend_from_slice(key.as_bytes());
        full.extend_from_slice(&(payload.len() as u32).to_le_bytes());
        full.extend_from_slice(&payload);
    }
    assert!(full.len() > MAX_BYTES - (256 << 10), "{} bytes", full.len());
    // a second edit: its new side is not in the cache, so each run parses and rewrites
    write(
        r.path(),
        &[("a.rs", functions(40, 1).replace("    18\n", "    18 + 1\n"))],
    );
    let (d, root) = (data.path().to_str().unwrap(), r.path().to_str().unwrap());
    let run = |cached: bool| {
        if cached {
            fs::write(&cache, &full).unwrap();
        } else {
            let _ = fs::remove_file(&cache);
        }
        let mut cmd = Command::new(env!("CARGO_BIN_EXE_xmustard-core"));
        cmd.args(["changetrack", "working-changes", d, root, "ws"])
            .env("MALLOC_ARENA_MAX", "1")
            .env("MALLOC_MMAP_THRESHOLD_", "131072")
            .stdout(Stdio::null())
            .stderr(Stdio::null());
        let peaks = memprobe::child_peaks(&mut cmd);
        assert!(
            peaks.status.success(),
            "working-changes exited {}",
            peaks.status
        );
        peaks.assert_sampled_dirty("working-changes");
        if cached {
            let rewritten = fs::metadata(&cache).unwrap().len() as usize;
            assert!(
                rewritten > MAX_BYTES - (512 << 10),
                "the rewrite kept the padding ({rewritten} bytes)"
            );
        }
        memprobe::mib(peaks.dirty)
    };
    let with: Vec<f64> = (0..3).map(|_| run(true)).collect();
    let without: Vec<f64> = (0..3).map(|_| run(false)).collect();
    let (with_min, without_max) = (
        with.iter().copied().fold(f64::MAX, f64::min),
        without.iter().copied().fold(0.0, f64::max),
    );
    eprintln!(
        "working-changes dirty peak, MiB: a {} byte cache {with:.2?}, no cache {without:.2?}",
        full.len()
    );
    assert!(
        with_min - without_max <= 1.5,
        "a full cache added {:.2} MiB of dirty memory to the pass",
        with_min - without_max
    );
}

// A cold pass's own sides cost it nothing to hold (opus and minimax-m4 round 5: every
// side a pass parsed was kept encoded in memory until the rewrite, about 80 bytes a
// symbol, in the resident worker). A one-shot working-changes child with the resident
// worker's allocator environment (`rustcore.coreChildEnv("serve")`) runs a cold pass over
// 200 edited files of 300 functions each and over 20 of them: one file's sides are held
// at a time, so ten times the files must not raise the dirty peak (the encodings of the
// 200 are about 9 MiB). The 200-file pass runs with the cache on (its workspace
// directory exists) and off (none does); neither has a baseline, so the two parse the
// same sides and differ by the cache alone.
#[test]
fn a_cold_pass_over_200_large_files_holds_none_of_its_sides() {
    let tree = |count: usize| {
        let files: Vec<(String, String)> = (0..count)
            .map(|i| {
                (
                    format!("m{i:03}.rs"),
                    format!("// file {i}\n{}", functions(300, 1)),
                )
            })
            .collect();
        let refs: Vec<(&str, String)> =
            files.iter().map(|(p, b)| (p.as_str(), b.clone())).collect();
        let r = repo(&refs);
        let edits: Vec<(&str, String)> = files
            .iter()
            .map(|(p, b)| (p.as_str(), b.replace("    17\n", "    17 + 1\n")))
            .collect();
        write(r.path(), &edits);
        r
    };
    let (large, small) = (tree(200), tree(20));
    let run = |r: &TempDir, cached: bool| {
        let data = TempDir::new().unwrap();
        let ws = data.path().join("workspaces/ws");
        if cached {
            fs::create_dir_all(&ws).unwrap();
        }
        let mut cmd = Command::new(env!("CARGO_BIN_EXE_xmustard-core"));
        cmd.args([
            "changetrack",
            "working-changes",
            data.path().to_str().unwrap(),
            r.path().to_str().unwrap(),
            "ws",
        ])
        .env("MALLOC_ARENA_MAX", "1")
        .env("MALLOC_MMAP_THRESHOLD_", "131072")
        .stdout(Stdio::null())
        .stderr(Stdio::null());
        let peaks = memprobe::child_peaks(&mut cmd);
        assert!(
            peaks.status.success(),
            "working-changes exited {}",
            peaks.status
        );
        peaks.assert_sampled_dirty("working-changes");
        if cached {
            let left: Vec<String> = fs::read_dir(&ws)
                .unwrap()
                .map(|e| e.unwrap().file_name().to_string_lossy().into_owned())
                .filter(|n| n.starts_with(".tmp"))
                .collect();
            assert!(left.is_empty(), "the spill leaves no file behind: {left:?}");
        } else {
            assert!(!ws.exists(), "no cache without a workspace");
        }
        memprobe::mib(peaks.dirty)
    };
    let written = |r: &TempDir| {
        let data = TempDir::new().unwrap();
        fs::create_dir_all(data.path().join("workspaces/ws")).unwrap();
        ct::working_tree_changes(data.path(), r.path(), "ws");
        fs::metadata(data.path().join("workspaces/ws/change_side_facts.bin"))
            .unwrap()
            .len() as usize
    };
    let bytes = written(&large);
    assert!(
        bytes > 3 << 20 && bytes <= 4 << 20,
        "the rewrite holds what fits ({bytes} bytes)"
    );
    let on: Vec<f64> = (0..2).map(|_| run(&large, true)).collect();
    let off: Vec<f64> = (0..2).map(|_| run(&large, false)).collect();
    let few: Vec<f64> = (0..2).map(|_| run(&small, true)).collect();
    let min = |v: &[f64]| v.iter().copied().fold(f64::MAX, f64::min);
    let max = |v: &[f64]| v.iter().copied().fold(0.0, f64::max);
    eprintln!(
        "cold working-changes over files of 300 functions, dirty peak MiB: 200 files, cache \
         on {on:.2?}, off {off:.2?}; 20 files, cache on {few:.2?}"
    );
    assert!(
        min(&on) - max(&few) <= 1.0,
        "ten times the files added {:.2} MiB of dirty memory to a cold pass",
        min(&on) - max(&few)
    );
    assert!(
        min(&on) - max(&off) <= 1.0,
        "the cache added {:.2} MiB of dirty memory to a cold pass",
        min(&on) - max(&off)
    );
}

// The removed and added rows a pass holds for move matching are bounded (opus and
// minimax-m4 round 6: every one was held until the end of the pass, about 500 bytes a
// symbol, so scaffolding 200 new files of 300 functions, or `git rm -r` of a directory of
// that size, held some 30 MiB in the resident worker; main kept at most 2,000 of each).
// A one-shot working-changes child with the resident worker's allocator environment
// (`rustcore.coreChildEnv("serve")`) runs cold over 200 untracked files of 300 functions,
// and over 200 deleted ones, and over 20 of each: 20 files already pass the hold's bound
// (4,000 rows of 6,000), so ten times the files must not raise the dirty peak.
#[test]
fn a_pass_over_200_new_or_deleted_files_holds_a_bounded_set_of_rows() {
    // RSS line of a debug build (the release binary's is the index service's 15 MiB)
    const DEBUG_RSS_MIB: f64 = 32.0;
    let names = |count: usize| -> Vec<(String, String)> {
        (0..count)
            .map(|i| (format!("m{i:03}.rs"), functions(300, 1)))
            .collect()
    };
    let untracked = |count: usize| {
        let r = repo(&[("README.md", "# r\n".to_string())]);
        let files = names(count);
        let refs: Vec<(&str, String)> =
            files.iter().map(|(p, b)| (p.as_str(), b.clone())).collect();
        write(r.path(), &refs);
        r
    };
    let deleted = |count: usize| {
        let files = names(count);
        let refs: Vec<(&str, String)> =
            files.iter().map(|(p, b)| (p.as_str(), b.clone())).collect();
        let r = repo(&refs);
        for (p, _) in &files {
            fs::remove_file(r.path().join(p)).unwrap();
        }
        r
    };
    let run = |r: &TempDir| {
        let data = TempDir::new().unwrap();
        fs::create_dir_all(data.path().join("workspaces/ws")).unwrap();
        let mut cmd = Command::new(env!("CARGO_BIN_EXE_xmustard-core"));
        cmd.args([
            "changetrack",
            "working-changes",
            data.path().to_str().unwrap(),
            r.path().to_str().unwrap(),
            "ws",
        ])
        .env("MALLOC_ARENA_MAX", "1")
        .env("MALLOC_MMAP_THRESHOLD_", "131072")
        .stdout(Stdio::null())
        .stderr(Stdio::null());
        let peaks = memprobe::child_peaks(&mut cmd);
        assert!(
            peaks.status.success(),
            "working-changes exited {}",
            peaks.status
        );
        peaks.assert_sampled_dirty("working-changes");
        (memprobe::mib(peaks.dirty), memprobe::mib(peaks.rss))
    };
    let min = |v: &[(f64, f64)]| v.iter().map(|m| m.0).fold(f64::MAX, f64::min);
    let max = |v: &[(f64, f64)]| v.iter().map(|m| m.0).fold(0.0, f64::max);
    let line = memprobe::rss_line(15.0, DEBUG_RSS_MIB);
    for (shape, tree, change) in [
        (
            "untracked",
            &untracked as &dyn Fn(usize) -> TempDir,
            "added",
        ),
        ("deleted", &deleted, "removed"),
    ] {
        let (large, small) = (tree(200), tree(20));
        // one direction: no move can pair them, so the total stays exact past the hold
        let data = TempDir::new().unwrap();
        let cs = ct::working_tree_changes(data.path(), large.path(), "ws");
        assert_eq!(
            cs.dirty_symbols_total,
            Some(60_000),
            "{shape}: {:?}",
            cs.unknown
        );
        assert!(
            rows(&cs).iter().all(|r| r.2 == change),
            "{shape}: every row is {change}"
        );
        let many: Vec<(f64, f64)> = (0..2).map(|_| run(&large)).collect();
        let few: Vec<(f64, f64)> = (0..2).map(|_| run(&small)).collect();
        eprintln!(
            "cold working-changes over {shape} files of 300 functions, (dirty, rss) peak \
             MiB: 200 files {many:.2?}; 20 files {few:.2?}"
        );
        assert!(
            min(&many) - max(&few) <= 1.0,
            "{shape}: ten times the files added {:.2} MiB of dirty memory to a pass",
            min(&many) - max(&few)
        );
        let rss = many.iter().map(|m| m.1).fold(0.0, f64::max);
        assert!(
            rss <= line,
            "{shape}: RSS peak {rss:.2} MiB past the {line} MiB line"
        );
    }
}

// Past the hold, a pass that saw both removed and added symbols may have left a move
// unmatched: it says so, its dirty-symbol total is unknown, and its contract-break count
// stays exact (a moved row keeps its added row's break, a removed one has none). Within
// the hold a move across files is still matched.
#[test]
fn a_pass_past_its_move_hold_names_the_cut_and_keeps_breaks_exact() {
    let r = repo(&[("d.rs", functions(3, 1)), ("m.rs", functions(2, 1))]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    fs::remove_file(r.path().join("d.rs")).unwrap();
    let fresh: String = (0..3)
        .map(|i| format!("pub fn g{i}(b: u64) -> u64 {{\n    b * {}\n}}\n", i + 7))
        .collect();
    write(
        r.path(),
        &[
            ("n.rs", fresh),
            (
                "m.rs",
                functions(2, 1).replace("f1(a0: u32)", "f1(a0: u32, a1: u32)"),
            ),
        ],
    );
    // a hold of 4 rows (twice a 2-symbol listing): 3 added, then 1 of 3 removed
    let bounds = ChangeBounds {
        symbols: 2,
        ..ChangeBounds::DEFAULT
    };
    let cs = ct::working_tree_changes_bounded(data.path(), r.path(), "ws", bounds);
    assert_eq!(cs.contract_breaks, Some(1), "{cs:?}");
    assert_eq!(cs.dirty_symbols_total, None, "{cs:?}");
    assert_eq!(unknown_fields(&cs), ["dirty_symbols"], "{cs:?}");
    let why = &cs.unknown[0].reason;
    assert!(
        why.contains("moves were matched among the first 4 removed or added symbols; 2 more"),
        "{why}"
    );
    // the default hold reads the same tree exactly
    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    assert_eq!(
        (cs.dirty_symbols_total, cs.contract_breaks),
        (Some(7), Some(1)),
        "{cs:?}"
    );
    assert!(cs.unknown.is_empty(), "{cs:?}");

    // one direction past the hold: no move can pair, so the total stays exact
    let r = repo(&[("m.rs", functions(2, 1))]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    write(
        r.path(),
        &[("a.rs", functions(3, 1)), ("b.rs", functions(3, 1))],
    );
    let cs = ct::working_tree_changes_bounded(data.path(), r.path(), "ws", bounds);
    assert_eq!(
        (cs.dirty_symbols_total, cs.contract_breaks),
        (Some(6), Some(0)),
        "{cs:?}"
    );
    assert!(cs.unknown.is_empty(), "{cs:?}");
    assert_eq!(cs.dirty_symbols.as_ref().unwrap().len(), 2);
}

// A deleted tracked file whose old object the store lacks (a shallow or partial clone, a
// damaged object) is a read error, not the porcelain `AD` case (minimax-m4 round 5: any
// missing old object of a deleted file was read as "staged then deleted", so its removed
// symbols vanished while the dirty-symbol total stayed exact). The pass names it, the
// total is unknown, and the contract-break count stays exact (a deleted file holds none).
#[test]
fn a_deleted_file_whose_old_object_is_missing_is_unreadable() {
    let r = repo(&[("m.rs", functions(4, 1)), ("d.rs", functions(3, 1))]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    let out = Command::new("git")
        .arg("-C")
        .arg(r.path())
        .args(["rev-parse", "HEAD:d.rs"])
        .output()
        .unwrap();
    let oid = String::from_utf8(out.stdout).unwrap().trim().to_string();
    let object = r
        .path()
        .join(".git/objects")
        .join(&oid[..2])
        .join(&oid[2..]);
    fs::remove_file(&object).unwrap();
    fs::remove_file(r.path().join("d.rs")).unwrap();
    write(
        r.path(),
        &[(
            "m.rs",
            functions(4, 1).replace("f2(a0: u32)", "f2(a0: u32, a1: u32)"),
        )],
    );

    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    assert_eq!(rows(&cs), [row("m.rs", "f2", "signature")], "{cs:?}");
    assert_eq!(
        (cs.dirty_symbols_total, cs.contract_breaks),
        (None, Some(1)),
        "{cs:?}"
    );
    assert_eq!(unknown_fields(&cs), ["dirty_symbols"], "{cs:?}");
    let why = &cs.unknown[0].reason;
    assert!(why.contains("d.rs: its old side is missing"), "{why}");
}

// A modified file whose old object the store lacks is a read error too (minimax-m4
// round 6: it was read as added, so its changed signature was no contract break and the
// counts read as exact). A modified file can hold a break, so the break count is unknown.
#[test]
fn a_modified_file_whose_old_object_is_missing_is_unreadable() {
    let body = format!("// m\n{}", functions(4, 1));
    let r = repo(&[("m.rs", body.clone()), ("o.rs", functions(3, 1))]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    let out = Command::new("git")
        .arg("-C")
        .arg(r.path())
        .args(["rev-parse", "HEAD:m.rs"])
        .output()
        .unwrap();
    let oid = String::from_utf8(out.stdout).unwrap().trim().to_string();
    let object = r
        .path()
        .join(".git/objects")
        .join(&oid[..2])
        .join(&oid[2..]);
    fs::remove_file(&object).unwrap();
    write(
        r.path(),
        &[
            ("m.rs", body.replace("f2(a0: u32)", "f2(a0: u32, a1: u32)")),
            ("o.rs", functions(3, 1).replace("    1\n", "    1 + 1\n")),
        ],
    );

    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    assert_eq!(rows(&cs), [row("o.rs", "f1", "body")], "{cs:?}");
    assert_eq!(
        (cs.dirty_symbols_total, cs.contract_breaks),
        (None, None),
        "{cs:?}"
    );
    assert_eq!(
        unknown_fields(&cs),
        ["dirty_symbols", "contract_breaks"],
        "{cs:?}"
    );
    let why = &cs.unknown[0].reason;
    assert!(why.contains("m.rs: its old side is missing"), "{why}");
}

// In a merge, a file deleted by us (`DU`) is not in HEAD: like a file staged as added
// and then deleted (`AD`), its missing old object is no read error (opus round 6: it made
// the dirty-symbol total unknown for as long as the conflict lasted).
#[test]
fn a_file_deleted_by_us_in_a_merge_is_no_read_error() {
    let r = repo(&[("x.rs", functions(3, 1)), ("m.rs", functions(2, 1))]);
    git(r.path(), &["checkout", "-qb", "theirs"]);
    write(
        r.path(),
        &[("x.rs", functions(3, 1).replace("    1\n", "    1 + 1\n"))],
    );
    commit(r.path());
    git(r.path(), &["checkout", "-q", "-"]);
    git(r.path(), &["rm", "-q", "x.rs"]);
    commit(r.path());
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    let merge = Command::new("git")
        .arg("-C")
        .arg(r.path())
        .args(["merge", "-q", "theirs"])
        .output()
        .unwrap();
    assert!(
        !merge.status.success(),
        "a modify/delete conflict: {merge:?}"
    );
    let status = Command::new("git")
        .arg("-C")
        .arg(r.path())
        .args(["status", "--porcelain"])
        .output()
        .unwrap();
    let status = String::from_utf8(status.stdout).unwrap();
    assert!(status.contains("DU x.rs"), "{status}");
    write(
        r.path(),
        &[("m.rs", functions(2, 1).replace("    1\n", "    1 + 1\n"))],
    );

    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    assert_eq!(rows(&cs), [row("m.rs", "f1", "body")], "{cs:?}");
    assert_eq!(
        (cs.dirty_symbols_total, cs.contract_breaks),
        (Some(1), Some(0)),
        "{cs:?}"
    );
    assert!(cs.unknown.is_empty(), "{cs:?}");
}

// A modified file past the 1 MiB diff bound is mapped whole, and `whole_files` names it
// with that cause (minimax-m4 round 5: only untracked files and files whose hunks touch
// no symbol were named, so this one was listed whole at `hunk` granularity unlabelled).
#[test]
fn a_file_past_the_diff_bound_is_named_whole_with_its_cause() {
    let pad = "// padding line of a file past the diff bound\n".repeat((1 << 20) / 46 + 64);
    let body = format!("{}{pad}", functions(40, 1));
    let r = repo(&[("big.rs", body.clone()), ("m.rs", functions(40, 1))]);
    let data = TempDir::new().unwrap();
    ct::rebaseline(data.path(), r.path(), "ws", BaselineReason::Registration).unwrap();
    write(
        r.path(),
        &[
            ("big.rs", body.replace("    17\n", "    17 + 1\n")),
            ("m.rs", one_line_edit()),
        ],
    );

    let cs = ct::working_tree_changes(data.path(), r.path(), "ws");
    assert_eq!(cs.granularity, "hunk", "{cs:?}");
    let whole: Vec<(&str, &str)> = cs
        .whole_files
        .iter()
        .map(|w| (w.path.as_str(), w.cause.as_str()))
        .collect();
    assert_eq!(whole.len(), 1, "{whole:?}");
    assert_eq!(whole[0].0, "big.rs");
    assert!(
        whole[0].1.contains("past the 1 MiB diff bound"),
        "{whole:?}"
    );
    assert!(rows(&cs).contains(&row("m.rs", "f17", "body")), "{cs:?}");
}
