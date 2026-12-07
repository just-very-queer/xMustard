//! WS-59f: `impact op=rename|delete` read-only plans (PAR-IMP-09). A plan lists the
//! edits a caller would make or the references that block a delete; xMustard never
//! applies an edit, and a rename whose rows are not all bound edges is labelled unsafe.
//!
//! Driven through the real `xmustard-core index build|symbolgraph plan` binary against
//! disposable Git repositories, like the occurrences contract test.

use std::fs;
use std::path::Path;
use std::process::Command;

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

fn ok_json(args: &[&str]) -> Value {
    let out = Command::new(BIN).args(args).output().unwrap();
    assert!(
        out.status.success(),
        "exit {:?}: {}",
        out.status,
        String::from_utf8_lossy(&out.stderr)
    );
    serde_json::from_slice(&out.stdout).unwrap()
}

fn build(root: &Path) {
    ok_json(&["index", "build", root.to_str().unwrap()]);
}

/// `symbolgraph plan [--op=..] [--new-name=..] [--limit=..] [--cursor=..] <root> ws <symbol>`.
fn plan(root: &Path, op: &str, symbol: &str, flags: &[String]) -> Value {
    let mut args = vec!["symbolgraph".to_string(), "plan".to_string()];
    args.push(format!("--op={op}"));
    args.extend_from_slice(flags);
    args.push(root.to_str().unwrap().to_string());
    args.push("ws".to_string());
    args.push(symbol.to_string());
    ok_json(&args.iter().map(String::as_str).collect::<Vec<_>>())
}

fn rows(v: &Value, member: &str) -> Vec<Value> {
    v[member].as_array().cloned().unwrap_or_default()
}

const GO_MOD: &str = "module example.com/app\n\ngo 1.22\n";
const GO_STORE: &str = r#"package store

// Getter is the contract Store satisfies.
type Getter interface {
	Get(k string) int
}

// Store keeps items.
type Store struct {
	items map[string]int
}

// NewStore builds one.
func NewStore() *Store { return &Store{} }

func (s *Store) Put(k string, v int) {
	s.items[k] = v
}

// Unused is never referenced, so a delete plan on it is safe.
func Unused() int { return 0 }
"#;
const GO_MAIN: &str = r#"package main

import (
	"fmt"

	"example.com/app/pkg/store"
)

func run(g store.Getter) int {
	s := store.NewStore()
	s.Put("a", 1)
	fmt.Println("store.NewStore is only named in a string here")
	return g.Get("a")
}
"#;

fn go_repo() -> TempDir {
    repo(&[
        ("go.mod", GO_MOD),
        ("pkg/store/store.go", GO_STORE),
        ("cmd/main.go", GO_MAIN),
    ])
}

// A rename plan lists one edit per place the old name occurs, each with the span to
// replace, the old and new names, and its provenance. It never lists the declaration as
// a reference (the index records a row only for a use), and it is labelled unsafe
// because no row is a bound edge.
#[test]
fn rename_lists_an_edit_per_use_with_its_span_and_labells_unsafe() {
    let r = go_repo();
    build(r.path());
    let v = plan(
        r.path(),
        "rename",
        "NewStore",
        &["--new-name=OpenStore".into()],
    );
    let edits = rows(&v, "edits");
    assert_eq!(
        edits.len(),
        1,
        "rename listed more than the single use: {edits:?}"
    );
    let e = &edits[0];
    assert_eq!(e["old"].as_str(), Some("NewStore"));
    assert_eq!(e["new"].as_str(), Some("OpenStore"));
    assert!(
        e["path"].as_str().unwrap_or("").ends_with("main.go"),
        "the edit is not at the call site: {e}"
    );
    // the span names the name's own line and columns, and end_col - col is its length
    let range = &e["range"];
    let line = range["line"].as_u64().unwrap();
    let col = range["col"].as_u64().unwrap();
    let end_line = range["end_line"].as_u64().unwrap();
    let end_col = range["end_col"].as_u64().unwrap();
    assert_eq!(line, end_line, "a name is on one line");
    assert_eq!(end_col - col, "NewStore".len() as u64);
    // this index binds no reference to its declaration, so every row is a name match and
    // the plan is unsafe
    assert_eq!(e["provenance"].as_str(), Some("name_match"));
    assert_eq!(v["safe"].as_bool(), Some(false));
    assert_eq!(v["safety"].as_str(), Some("unsafe"));
    // the ephemeral envelope names the cause, so an unsafe label is never unexplained
    let causes = v["epistemic"]["causes"].as_object().unwrap();
    assert!(
        causes.contains_key("name_match_occurrences"),
        "the unsafe label does not name its cause: {causes:?}"
    );
}

// A rename plan's snippet is the referencing line, numbered, so the caller judges the
// row it is about to rewrite.
#[test]
fn rename_edit_carries_the_referencing_snippet() {
    let r = go_repo();
    build(r.path());
    let v = plan(
        r.path(),
        "rename",
        "NewStore",
        &["--new-name=OpenStore".into()],
    );
    let e = &rows(&v, "edits")[0];
    let snippet = e["snippet"].as_str().expect("no snippet on the edit");
    let line = e["range"]["line"].as_u64().unwrap();
    assert!(
        snippet.contains(&format!("{line}: ")),
        "the snippet does not number the reference's line: {snippet:?}"
    );
    assert!(
        snippet.contains("store.NewStore()"),
        "the snippet does not show the reference: {snippet:?}"
    );
}

// A delete is blocked by every use of the name; a name with no use is safe. The two
// cases are the whole contract: safe is true only when nothing references the symbol.
#[test]
fn delete_reports_blocking_refs_and_is_safe_only_when_nothing_references_it() {
    let r = go_repo();
    build(r.path());
    let blocked = plan(r.path(), "delete", "NewStore", &[]);
    let refs = rows(&blocked, "blocking_refs");
    assert_eq!(refs.len(), 1, "delete did not list the one use: {refs:?}");
    assert_eq!(blocked["safe"].as_bool(), Some(false));
    assert_eq!(blocked["safety"].as_str(), Some("unsafe"));
    // the blocking ref names its containing symbol and kind
    let b = &refs[0];
    assert_eq!(b["name"].as_str(), Some("run"));
    assert_eq!(b["kind"].as_str(), Some("Function"));
    assert!(b["path"].as_str().unwrap_or("").ends_with("main.go"));

    // `Unused` is declared and never referenced, so its delete is safe: the one claim the
    // index can prove is that nothing names it
    let safe = plan(r.path(), "delete", "Unused", &[]);
    assert_eq!(
        rows(&safe, "blocking_refs").len(),
        0,
        "Unused has a blocking ref: {safe}"
    );
    assert_eq!(safe["safe"].as_bool(), Some(true), "{safe}");
    assert_eq!(safe["safety"].as_str(), Some("safe"));
    assert_eq!(safe["epistemic"]["completeness"].as_str(), Some("exact"));

    // A name the index does not declare is not safe to delete: an empty blocking list for
    // a name nobody holds says the index cannot answer, not that nothing references the
    // symbol. `safe` must fail closed here, the same way the no-index branch does.
    let missing = plan(r.path(), "delete", "MispletName", &[]);
    assert_eq!(missing["found"].as_bool(), Some(false), "{missing}");
    assert_eq!(missing["safe"].as_bool(), Some(false), "{missing}");
    assert_eq!(missing["safety"].as_str(), Some("unsafe"), "{missing}");
}

// A rename's new_name is required: a plan with no new name writes nothing, so it is
// refused rather than answered with an empty `new` on every edit.
#[test]
fn rename_without_a_new_name_is_refused() {
    let r = go_repo();
    build(r.path());
    let mut args = vec![
        "symbolgraph".to_string(),
        "plan".to_string(),
        "--op=rename".to_string(),
    ];
    args.push(r.path().to_str().unwrap().to_string());
    args.push("ws".to_string());
    args.push("NewStore".to_string());
    let out = Command::new(BIN)
        .args(args.iter().map(String::as_str).collect::<Vec<_>>())
        .output()
        .unwrap();
    assert!(
        !out.status.success(),
        "a rename with no new name was answered: {}",
        String::from_utf8_lossy(&out.stdout)
    );
    let stderr = String::from_utf8_lossy(&out.stderr);
    assert!(
        stderr.contains("new_name"),
        "the refusal does not name new_name: {stderr}"
    );
}

// A plan page continues by limit and offset, and the cursor it hands back continues at
// the first row the page did not deliver.
#[test]
fn a_plan_page_reports_total_and_a_cursor_for_the_rest() {
    let r = repo(&[
        ("go.mod", GO_MOD),
        ("pkg/a.go", "package a\n\nfunc F() int { return 1 }\n"),
        (
            "pkg/b.go",
            "package a\n\nfunc G() int { return F() + F() }\n",
        ),
        ("pkg/c.go", "package a\n\nfunc H() int { return F() }\n"),
    ]);
    build(r.path());
    let v = plan(
        r.path(),
        "rename",
        "F",
        &["--limit=1".into(), "--new-name=G2".into()],
    );
    let edits = rows(&v, "edits");
    assert_eq!(
        edits.len(),
        1,
        "limit=1 returned more than one edit: {edits:?}"
    );
    assert_eq!(v["offset"].as_u64(), Some(0));
    let more = v["total"].as_u64().unwrap();
    assert!(more > 1, "the page did not report a longer list: {v}");
    let cursor = v["next_cursor"]
        .as_str()
        .expect("a page with more rows carries a cursor");
    assert_eq!(
        cursor, "1",
        "the cursor does not continue after the one row sent"
    );
}

// An import line and a re-export are places the old name occurs: a plan that read only
// use rows would omit every consuming file's `import { X }` and call an
// only-imported symbol unblocked. A rename lists one edit on each line, and a delete
// lists each as a blocking ref (WS-59f r1-3).
#[test]
fn a_plan_lists_an_import_and_a_reexport_as_places_the_name_occurs() {
    let r = repo(&[
        (
            "web/store.ts",
            "export function NewStore(): number { return 1 }\n",
        ),
        (
            "web/uses.ts",
            "import { NewStore } from './store';\n\
             \n\
             export { NewStore };\n\
             \n\
             export function take(): number { return NewStore(); }\n",
        ),
    ]);
    build(r.path());

    let rename = plan(
        r.path(),
        "rename",
        "NewStore",
        &["--new-name=OpenStore".into()],
    );
    let lines: Vec<u64> = rows(&rename, "edits")
        .iter()
        .filter(|e| e["path"].as_str() == Some("web/uses.ts"))
        .map(|e| e["range"]["line"].as_u64().unwrap())
        .collect();
    // the import on line 1, the re-export on line 3 and the call on line 5
    assert!(
        lines.contains(&1) && lines.contains(&3) && lines.contains(&5),
        "the plan omitted an import or a re-export: {lines:?}"
    );
    assert_eq!(
        lines.len(),
        3,
        "the plan listed rows other than the three: {lines:?}"
    );
    // the import's kind is the row's own: the plan's span and text are the import
    // specifier, not some other name on the same line
    let import = rows(&rename, "edits")
        .into_iter()
        .find(|e| e["path"].as_str() == Some("web/uses.ts") && e["range"]["line"] == 1)
        .expect("the plan omitted the import line");
    assert_eq!(import["old"].as_str(), Some("NewStore"));

    let delete = plan(r.path(), "delete", "NewStore", &[]);
    let kinds: Vec<String> = rows(&delete, "blocking_refs")
        .iter()
        .filter(|b| b["path"].as_str() == Some("web/uses.ts"))
        .map(|b| b["kind"].as_str().unwrap_or("").to_string())
        .collect();
    assert_eq!(
        kinds.len(),
        3,
        "a symbol that is only imported or re-exported read as unblocked: {kinds:?}"
    );
    // a symbol imported and re-exported before anything calls it is not safe to delete
    let owned = repo(&[
        (
            "web/store.ts",
            "export function Old(): number { return 1 }\n",
        ),
        (
            "web/uses.ts",
            "import { Old } from './store';\n\
             export { Old };\n",
        ),
    ]);
    build(owned.path());
    let blocked = plan(owned.path(), "delete", "Old", &[]);
    assert_eq!(
        blocked["safe"].as_bool(),
        Some(false),
        "an imported-only symbol read as safe to delete: {blocked}"
    );
    assert_eq!(blocked["safety"].as_str(), Some("unsafe"));
}

// The index stores a reference's column as a byte offset, but the span is documented as
// counting characters (WS-59f r1-4), so a multibyte character before the reference on
// the same line must not shift the reported column.
#[test]
fn an_edit_span_counts_characters_not_bytes() {
    // the café string puts an extra byte before the reference, so a byte column and a
    // character column disagree from there on
    const LINE: &str = "var note = \"café\"; func F() int { return F() }";
    let r = repo(&[
        ("go.mod", GO_MOD),
        (
            "pkg/a.go",
            "package a\n\nvar note = \"café\"; func F() int { return F() }\n",
        ),
    ]);
    build(r.path());
    let v = plan(r.path(), "rename", "F", &["--new-name=G".into()]);
    let edits = rows(&v, "edits");
    let e = edits
        .iter()
        .find(|e| e["path"].as_str() == Some("pkg/a.go"))
        .expect("the plan omitted the use on the line with a multibyte character");
    let line = e["range"]["line"].as_u64().unwrap();
    let col = e["range"]["col"].as_u64().unwrap();
    let end_col = e["range"]["end_col"].as_u64().unwrap();
    assert_eq!(line, 3);
    assert_eq!(end_col - col, 1, "the span is not one character long: {e}");
    // the declaration's `F` is not a reference, so the plan's only row is the call; its
    // 1-based character column is the last ` F` on the line, counted in chars
    let want = LINE
        .chars()
        .collect::<Vec<_>>()
        .windows(2)
        .enumerate()
        .filter(|(_, w)| w[0] == ' ' && w[1] == 'F')
        .map(|(i, _)| i as u64 + 2)
        .next_back()
        .expect("the fixture has no reference to measure");
    assert_eq!(
        col, want,
        "the column is a byte offset, not a character one: {e}"
    );
}
