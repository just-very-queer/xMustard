//! Impact v2 contracts (WS-35; PAR-IMP-04 to PAR-IMP-08, WS-64's hardened diff),
//! exercised through the real `xmustard-core` binary against disposable Git
//! repositories: typed filters, depth tiers and paging, risk, the completeness envelope,
//! class seeding, trace with per-hop edges and caps, diff-to-symbol scopes under a
//! hostile Git configuration, and import cycles.

use std::collections::BTreeSet;
use std::fs;
use std::path::Path;
use std::process::{Command, Output};

use serde_json::Value;
use tempfile::TempDir;

const BIN: &str = env!("CARGO_BIN_EXE_xmustard-core");

fn git(root: &Path, args: &[&str]) {
    let out = Command::new("git")
        .arg("-C")
        .arg(root)
        .args(args)
        .env("GIT_CONFIG_NOSYSTEM", "1")
        .env("GIT_CONFIG_GLOBAL", "/dev/null")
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
    // an hour old: never inside the racy stat window of the next scan
    let an_hour_ago = std::time::SystemTime::now() - std::time::Duration::from_secs(3600);
    fs::File::options()
        .write(true)
        .open(&p)
        .unwrap()
        .set_modified(an_hour_ago)
        .unwrap();
}

fn commit(root: &Path, msg: &str) {
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", msg]);
}

fn repo(files: &[(String, String)]) -> TempDir {
    let dir = TempDir::new().unwrap();
    for (rel, content) in files {
        write(dir.path(), rel, content);
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    commit(dir.path(), "c");
    dir
}

fn files(list: &[(&str, &str)]) -> Vec<(String, String)> {
    list.iter()
        .map(|(a, b)| (a.to_string(), b.to_string()))
        .collect()
}

fn run(args: &[&str]) -> Output {
    Command::new(BIN).args(args).output().unwrap()
}

fn ok_json(args: &[&str]) -> Value {
    let out = run(args);
    assert!(
        out.status.success(),
        "{args:?} exit {:?}: {}",
        out.status,
        String::from_utf8_lossy(&out.stderr)
    );
    serde_json::from_slice(&out.stdout).unwrap()
}

/// Index `root` and store its flow index, as a workspace is once the supervisor's
/// background flows build has run (C-FLOWS).
fn build(root: &Path) {
    build_without_flows(root);
    flow_index(root, &[]);
}

/// Index `root` only: its queries answer that the flows are pending.
fn build_without_flows(root: &Path) {
    ok_json(&["index", "build", root.to_str().unwrap()]);
}

/// `index flow-index <root> [flags]`: build and store the flow index of the current
/// generation, as the supervisor runs it (C-FLOWS).
fn flow_index(root: &Path, flags: &[&str]) -> Value {
    let mut args = vec!["index", "flow-index", root.to_str().unwrap()];
    args.extend_from_slice(flags);
    ok_json(&args)
}

/// `symbolgraph <sub> [flags] <root> ws [positional]`.
fn sg(sub: &str, root: &Path, flags: &[&str], positional: &[&str]) -> Value {
    let mut args = vec!["symbolgraph", sub];
    args.extend_from_slice(flags);
    args.extend([root.to_str().unwrap(), "ws"]);
    args.extend_from_slice(positional);
    ok_json(&args)
}

fn items(v: &Value) -> Vec<(u64, Value)> {
    v["by_depth"]
        .as_array()
        .unwrap_or_else(|| panic!("{v:#}"))
        .iter()
        .flat_map(|t| {
            let d = t["depth"].as_u64().unwrap();
            t["items"]
                .as_array()
                .cloned()
                .unwrap_or_default()
                .into_iter()
                .map(move |i| (d, i))
        })
        .collect()
}

fn names(v: &Value) -> BTreeSet<String> {
    items(v)
        .into_iter()
        .filter_map(|(_, i)| i["name"].as_str().map(str::to_string))
        .collect()
}

/// A hub called from 40 files, a test file, a global-tier caller, a class with a
/// constructor and a state property, and a chain `start → middle → end`.
fn graph_fixture() -> TempDir {
    let mut list = files(&[
        (
            "src/hub.ts",
            "export function hub(): number { return 1; }\n",
        ),
        (
            "src/hub.test.ts",
            "import { hub } from './hub';\nexport function testsHub(): number { return hub(); }\n",
        ),
        (
            "src/globals.ts",
            "function globalOnly(): number { return 3; }\n",
        ),
        (
            "src/uses_global.ts",
            "export function usesGlobal(): number { return globalOnly(); }\n",
        ),
        (
            "src/widget.ts",
            "export class Widget {\n  count: number = 0;\n  constructor(n: number) { this.count = n; }\n  bump(): void { this.count = this.count + 1; }\n}\n",
        ),
        (
            "src/make.ts",
            "import { Widget } from './widget';\nexport function makeWidget(): Widget { const w = new Widget(1); w.bump(); return w; }\nexport function readCount(w: Widget): number { return w.count; }\n",
        ),
        (
            "src/chain.ts",
            "export function end(): number { return 1; }\nexport function middle(): number { return end(); }\nexport function start(): number { return middle(); }\n",
        ),
        (
            "src/island.ts",
            "export function island(): number { return 7; }\n",
        ),
    ]);
    for i in 0..40 {
        list.push((
            format!("src/callers/c{i:02}.ts"),
            format!("import {{ hub }} from '../hub';\nexport function caller{i:02}(): number {{ return hub(); }}\n"),
        ));
    }
    let mut fan = String::from("export function fan(): number {\n  let t = 0;\n");
    for i in 0..205 {
        fan.push_str(&format!("  t += leaf{i}();\n"));
    }
    fan.push_str("  return t;\n}\n");
    for i in 0..205 {
        fan.push_str(&format!("function leaf{i}(): number {{ return {i}; }}\n"));
    }
    list.push(("src/fan.ts".into(), fan));
    let r = repo(&list);
    build(r.path());
    r
}

#[test]
fn tiers_page_stably_and_summary_counts_match() {
    let r = graph_fixture();
    let full = sg("impact", r.path(), &["--limit=500"], &["hub"]);
    assert_eq!(full["graph"], "resolved", "{full:#}");
    assert_eq!(full["by_depth"][0]["label"], "WILL BREAK");
    let all: Vec<Value> = items(&full).into_iter().map(|(_, i)| i).collect();
    let total = full["counts"]["total"].as_u64().unwrap() as usize;
    assert_eq!(all.len(), total);
    let direct = full["counts"]["direct"].as_u64().unwrap();
    assert!(direct >= 40, "40 callers at depth 1: {full:#}");
    // the callers reach the hub by CALLS, at 0.9 through their import
    let c00 = all.iter().find(|i| i["name"] == "caller00").unwrap();
    assert_eq!(
        (c00["edge"].as_str(), c00["confidence"].as_f64()),
        (Some("CALLS"), Some(0.9))
    );
    assert_eq!(c00["via"], "hub");

    // pages of 7 cover depth 1 exactly once, in the same order
    let depth1: Vec<Value> = full["by_depth"][0]["items"].as_array().unwrap().clone();
    let mut paged = Vec::new();
    let mut offset = Some(0u64);
    while let Some(o) = offset {
        let page = sg(
            "impact",
            r.path(),
            &["--limit=7", &format!("--offset={o}")],
            &["hub"],
        );
        paged.extend(page["by_depth"][0]["items"].as_array().unwrap().clone());
        offset = page["by_depth"][0]["next_offset"].as_u64();
    }
    assert_eq!(paged, depth1, "pagination per depth is stable");

    let summary = sg("impact", r.path(), &["--summary-only=true"], &["hub"]);
    assert_eq!(
        summary["counts"], full["counts"],
        "summary_only counts match"
    );
    assert!(summary["by_depth"][0].get("items").is_none());
    assert_eq!(summary["risk"], full["risk"]);
    // 40 direct dependents: CRITICAL by the direct threshold (>= 30)
    assert_eq!(full["risk"], "CRITICAL", "{full:#}");
}

#[test]
fn typed_filters_tests_confidence_and_relation_types() {
    let r = graph_fixture();
    // test files are left out by default and counted
    let hub = sg("impact", r.path(), &["--limit=500"], &["hub"]);
    assert!(!names(&hub).contains("testsHub"));
    assert!(
        hub["counts"]["tests_excluded"].as_u64().unwrap() >= 1,
        "{hub:#}"
    );
    let with_tests = sg(
        "impact",
        r.path(),
        &["--limit=500", "--include-tests=true"],
        &["hub"],
    );
    assert!(names(&with_tests).contains("testsHub"));

    // a global-tier (0.5, lexical) edge falls below min_confidence
    let g = sg("impact", r.path(), &[], &["globalOnly"]);
    let caller = items(&g)
        .into_iter()
        .find(|(_, i)| i["name"] == "usesGlobal");
    let (_, caller) = caller.unwrap_or_else(|| panic!("{g:#}"));
    assert_eq!(caller["provenance"], "lexical");
    let strict = sg(
        "impact",
        r.path(),
        &["--min-confidence=0.9"],
        &["globalOnly"],
    );
    assert!(items(&strict).is_empty(), "{strict:#}");
    assert!(strict["counts"]["below_confidence"].as_u64().unwrap() >= 1);
    assert_eq!(strict["risk"], "UNKNOWN", "no dependents left: {strict:#}");

    // ACCESSES is opt-in, and carries its access mode
    let count = sg("impact", r.path(), &[], &["Widget.count"]);
    assert!(!names(&count).contains("readCount"), "{count:#}");
    let accesses = sg(
        "impact",
        r.path(),
        &["--relation-types=ACCESSES"],
        &["Widget.count"],
    );
    let read = items(&accesses)
        .into_iter()
        .find(|(_, i)| i["name"] == "readCount")
        .unwrap_or_else(|| panic!("{accesses:#}"));
    assert_eq!(
        (read.1["edge"].as_str(), read.1["access"].as_str()),
        (Some("ACCESSES"), Some("read"))
    );
    assert_eq!(accesses["relation_types"], serde_json::json!(["ACCESSES"]));

    // a value outside its range is refused, never clamped
    let bad = run(&[
        "symbolgraph",
        "impact",
        "--max-depth=33",
        r.path().to_str().unwrap(),
        "ws",
        "hub",
    ]);
    assert_eq!(
        bad.status.code(),
        Some(2),
        "{}",
        String::from_utf8_lossy(&bad.stderr)
    );
}

/// C-TESTKIND: `include_tests` is symbol-accurate. An inline Rust test lives in a
/// production file, so a file-level filter walked it as a dependent; its symbol class
/// leaves it out and counts it, and `include_tests=true` brings it back. Trace applies
/// the same predicate.
#[test]
fn an_inline_rust_test_is_left_out_and_counted() {
    let r = repo(&files(&[
        (
            "Cargo.toml",
            "[package]\nname = \"inline\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
        ),
        (
            "src/lib.rs",
            "pub fn hub() -> u32 {\n    1\n}\n\npub fn caller() -> u32 {\n    hub() + 1\n}\n\n#[cfg(test)]\nmod tests {\n    use super::*;\n\n    fn helper() -> u32 {\n        hub()\n    }\n\n    #[test]\n    fn hub_works() {\n        let total = hub() + helper();\n        let _ = total;\n    }\n}\n",
        ),
    ]));
    build(r.path());
    let hub = sg("impact", r.path(), &["--limit=500"], &["hub"]);
    let got = names(&hub);
    assert!(got.contains("caller"), "{hub:#}");
    assert!(
        !got.contains("hub_works") && !got.contains("helper"),
        "test symbols are left out: {hub:#}"
    );
    assert!(
        hub["counts"]["tests_excluded"].as_u64().unwrap() >= 2,
        "{hub:#}"
    );
    let with_tests = sg(
        "impact",
        r.path(),
        &["--limit=500", "--include-tests=true"],
        &["hub"],
    );
    let got = names(&with_tests);
    assert!(
        got.contains("hub_works") && got.contains("helper"),
        "{with_tests:#}"
    );
    assert_eq!(with_tests["counts"]["tests_excluded"], 0);

    // trace walks test symbols only when asked to
    let t = sg("trace", r.path(), &[], &["hub_works", "hub"]);
    assert_eq!(t["found"], true, "{t:#}");
    let t = sg(
        "trace",
        r.path(),
        &["--include-tests=false"],
        &["helper", "hub"],
    );
    assert_eq!(
        t["found"], true,
        "a direct edge into production code: {t:#}"
    );
    let t = sg(
        "trace",
        r.path(),
        &["--include-tests=false"],
        &["hub", "hub_works"],
    );
    assert_eq!(t["found"], false, "hub_works is not walked into: {t:#}");
}

#[test]
fn a_class_is_seeded_with_its_constructor_and_file_and_downstream_with_members() {
    let r = graph_fixture();
    let up = sg("impact", r.path(), &[], &["Widget"]);
    let seeded: BTreeSet<&str> = up["targets"]
        .as_array()
        .unwrap()
        .iter()
        .filter_map(|t| t["seeded_by"].as_str())
        .collect();
    assert!(
        seeded.contains("constructor") && seeded.contains("file"),
        "{up:#}"
    );
    assert!(names(&up).contains("makeWidget"), "{up:#}");
    assert_eq!(up["defined_in"], serde_json::json!(["src/widget.ts"]));

    let down = sg("impact", r.path(), &["--direction=downstream"], &["start"]);
    assert_eq!(down["by_depth"][0]["label"], "DIRECT DEPENDENCY");
    assert!(
        down.get("risk").is_none(),
        "risk is scored upstream only: {down:#}"
    );
    let chain: Vec<(u64, String)> = items(&down)
        .into_iter()
        .map(|(d, i)| (d, i["name"].as_str().unwrap().to_string()))
        .collect();
    assert_eq!(chain, vec![(1, "middle".into()), (2, "end".into())]);
}

// A file target walks with the symbols it declares, since named imports point at them.
#[test]
fn a_file_target_is_seeded_with_its_declared_symbols() {
    let r = graph_fixture();
    let v = sg("impact", r.path(), &["--limit=500"], &["src/hub.ts"]);
    assert!(v["targets"].to_string().contains("\"declared\""), "{v:#}");
    assert!(names(&v).contains("caller07"), "{v:#}");
    assert_eq!(v["defined_in"], serde_json::json!(["src/hub.ts"]));
}

// A path alias the resolver does not map (tsconfig `paths`) hides in-repo dependents:
// the binding is kept as an `unresolved_module` drop, so the answer is a lower bound
// that names the importing file, never an exact zero.
#[test]
fn an_unmapped_import_alias_makes_the_answer_a_lower_bound() {
    let r = repo(&files(&[
        (
            "src/core/api.ts",
            "export function buildHandler(): number { return 1; }\n",
        ),
        (
            "src/app.ts",
            "import { buildHandler } from '@core/api';\nexport function start(): number { return buildHandler(); }\n",
        ),
    ]));
    build(r.path());
    let v = sg("impact", r.path(), &[], &["buildHandler"]);
    assert_eq!(v["epistemic"]["completeness"], "lower_bound", "{v:#}");
    assert_eq!(v["epistemic"]["causes"]["unresolved_module"], 1, "{v:#}");
    assert!(
        v["epistemic"]["boundaries"]
            .as_array()
            .unwrap()
            .iter()
            .any(|b| b["path"] == "src/app.ts" && b["cause"] == "unresolved_module"),
        "{v:#}"
    );
    assert_eq!(v["risk"], "UNKNOWN");
}

#[test]
fn zero_upstream_callers_is_unknown_with_a_note() {
    let r = graph_fixture();
    let v = sg("impact", r.path(), &[], &["island"]);
    assert_eq!(v["risk"], "UNKNOWN", "{v:#}");
    assert!(
        v["risk_note"]
            .as_str()
            .unwrap()
            .contains("no dependents found")
    );
    let missing = sg("impact", r.path(), &[], &["noSuchSymbolAnywhere"]);
    assert_eq!(missing["risk"], "UNKNOWN");
    assert_eq!(missing["graph"], "none");
}

// A name defined by more files than the seed cap truncates the seed set: the walk
// never reaches the definers past the cap, so the answer is a lower bound even though
// nothing else bounded it. `exact` here would be the one value `impactDoc` tells an
// agent means "no cap could hide a dependent".
#[test]
fn a_seed_set_truncated_by_the_target_cap_is_never_exact() {
    // MAX_TARGETS is 20; 25 definers plus one dependent on the 25th file puts a real
    // dependent past the cap.
    let mut list: Vec<(String, String)> = Vec::new();
    for i in 0..25 {
        list.push((
            format!("src/gen/def{i:02}.ts"),
            format!("export function shared(): number {{ return {i}; }}\n"),
        ));
    }
    // the dependent hangs off the LAST definer, which the cap never seeds
    list.push((
        "src/app.ts".to_string(),
        "import { shared } from './gen/def24';\nexport function caller(): number { return shared(); }\n".to_string(),
    ));
    let r = repo(&list);
    build(r.path());
    let v = sg("impact", r.path(), &["--limit=500"], &["shared"]);
    assert_eq!(v["targets_truncated"], true, "{v:#}");
    // the dependent is only reachable through a definer the cap dropped
    assert!(!names(&v).contains("caller"), "{v:#}");
    assert_eq!(v["epistemic"]["completeness"], "lower_bound", "{v:#}");
    assert_eq!(v["epistemic"]["causes"]["targets_truncated"], 1, "{v:#}");
}

// The converse, and the case review round 1 caught: a target that EXPANDS to more than
// MAX_TARGETS seeds keeps every one of them, so nothing was dropped and the answer stays
// `exact`. A file walks with the symbols it declares, so a file with 25 top-level
// declarations produces 25 seeds through ONE lookup node. Capping the displayed target
// list is not the same as losing a seed, and conflating them made this answer a lower
// bound it had not earned.
#[test]
fn a_seed_set_that_expands_past_the_target_cap_is_still_exact() {
    let mut decls = String::new();
    for i in 0..25 {
        decls.push_str(&format!(
            "export function wide{i:02}(): number {{ return {i}; }}\n"
        ));
    }
    let r = repo(&[
        ("src/wide.ts".to_string(), decls),
        (
            "src/user.ts".to_string(),
            "import { wide00, wide24 } from './wide';\nexport function caller(): number { return wide00() + wide24(); }\n".to_string(),
        ),
    ]);
    build(r.path());
    let v = sg("impact", r.path(), &["--limit=500"], &["src/wide.ts"]);
    // 25 seeds from one lookup node: the displayed list is capped, nothing was dropped
    assert_eq!(v["targets_truncated"], true, "{v:#}");
    // and the dependent behind the LAST declaration is still found
    assert!(names(&v).contains("caller"), "{v:#}");
    assert_eq!(v["epistemic"]["completeness"], "exact", "{v:#}");
    assert_eq!(v["epistemic"]["causes"], serde_json::json!({}), "{v:#}");
}

#[test]
fn trace_reports_hops_direction_furthest_and_caps() {
    let r = graph_fixture();
    let t = sg("trace", r.path(), &[], &["start", "end"]);
    assert_eq!(t["found"], true, "{t:#}");
    assert_eq!(t["direction"], "downstream");
    assert_eq!(t["length"], 2);
    let hop = &t["hops"][0];
    assert_eq!(
        (hop["from"]["name"].as_str(), hop["to"]["name"].as_str()),
        (Some("start"), Some("middle"))
    );
    assert_eq!(hop["edge"], "CALLS");
    assert_eq!(hop["provenance"], "scope");
    assert!(hop["confidence"].as_f64().unwrap() > 0.9);

    // reversed ends are found upstream
    let back = sg("trace", r.path(), &[], &["end", "start"]);
    assert_eq!(
        (back["found"].as_bool(), back["direction"].as_str()),
        (Some(true), Some("upstream"))
    );

    // no path: the furthest node and its depth
    let none = sg("trace", r.path(), &[], &["start", "island"]);
    assert_eq!(none["found"], false);
    assert_eq!(none["furthest"]["name"], "end", "{none:#}");
    assert_eq!(none["furthest"]["depth"], 2);
    assert_eq!(none["truncated"], false);

    // 205 callees: the per-node fan-out cap is hit and said
    let fan = sg("trace", r.path(), &[], &["fan", "island"]);
    assert_eq!(fan["found"], false);
    assert_eq!(fan["caps_hit"]["fanout"], 1, "{fan:#}");
    assert_eq!(fan["truncated"], true);
    assert_eq!(fan["caps"]["fanout"], 200);
    // a shallow cap
    let shallow = sg("trace", r.path(), &["--max-depth=1"], &["start", "end"]);
    assert_eq!(shallow["found"], false);
    assert_eq!(shallow["caps_hit"]["depth"], true, "{shallow:#}");
    // cut short by the upstream search alone (end calls nothing; middle calls end): the
    // cap it hit is named, not only the downstream search's
    let up_only = sg("trace", r.path(), &["--max-depth=1"], &["end", "island"]);
    assert_eq!(
        (
            up_only["found"].as_bool(),
            up_only["truncated"].as_bool(),
            up_only["caps_hit"]["depth"].as_bool()
        ),
        (Some(false), Some(true), Some(true)),
        "{up_only:#}"
    );
}

// ---------------------------------------------------------------------------
// detect_changes
// ---------------------------------------------------------------------------

#[test]
fn changed_source_without_graph_symbols_is_reported_as_unmapped() {
    let r = changes_fixture();
    write(
        r.path(),
        "src/notes.ts",
        "export function newlyAdded(): void {}\n",
    );
    commit(r.path(), "add source without indexed symbols");
    let v = changes(r.path(), &["--scope=commit"]);
    assert_eq!(
        v["unmapped_files"],
        serde_json::json!(["src/notes.ts"]),
        "{v:#}"
    );
    assert_eq!(v["unmapped_files_total"], 1, "{v:#}");
}

const SVC: &str = "export function greet(name: string): string {\n  return 'hi ' + name;\n}\n\nexport function other(): number {\n  return 2;\n}\n";
const SVC_EDITED: &str = "// a new first line moves every span down\nexport function greet(name: string, loud: boolean): string {\n  return 'hi ' + name;\n}\n\nexport function other(): number {\n  return 3;\n}\n\nexport function added(): number { return 4; }\n";
const APP: &str =
    "import { greet } from './svc';\nexport function main(): string { return greet('x'); }\n";

fn changes_fixture() -> TempDir {
    let r = repo(&files(&[("src/svc.ts", SVC), ("src/app.ts", APP)]));
    build(r.path());
    r
}

fn changes(root: &Path, flags: &[&str]) -> Value {
    sg("changes", root, flags, &[])
}

/// (name, change, contract_break, line) of each changed symbol.
fn changed(v: &Value) -> BTreeSet<(String, String, bool, u64)> {
    v["changed_symbols"]
        .as_array()
        .unwrap_or_else(|| panic!("{v:#}"))
        .iter()
        .map(|s| {
            (
                s["name"].as_str().unwrap().to_string(),
                s["change"].as_str().unwrap().to_string(),
                s["contract_break"] == true,
                s["line"].as_u64().unwrap(),
            )
        })
        .collect()
}

fn edit_without_reindexing(root: &Path) {
    write(root, "src/svc.ts", SVC_EDITED);
    write(
        root,
        "src/fresh.ts",
        "export function fresh(): number { return 5; }\n",
    );
}

#[test]
fn changes_map_hunks_to_current_spans_with_untracked_files_and_contract_breaks() {
    let r = changes_fixture();
    edit_without_reindexing(r.path());
    let all = changes(r.path(), &["--scope=all"]);
    let want: BTreeSet<(String, String, bool, u64)> = [
        ("added", "added", false, 10),
        ("fresh", "added", false, 1),
        ("greet", "signature", true, 2),
        ("other", "body", false, 6),
    ]
    .into_iter()
    .map(|(n, c, b, l)| (n.to_string(), c.to_string(), b, l))
    .collect();
    assert_eq!(changed(&all), want, "{all:#}");
    assert_eq!(all["scope"], "all");
    assert_eq!(all["untracked"], true);
    assert_eq!(all["contract_breaks"], 1);
    let greet = all["changed_symbols"]
        .as_array()
        .unwrap()
        .iter()
        .find(|s| s["name"] == "greet")
        .unwrap();
    assert_eq!(greet["signature_change"], "signature");
    // main calls it and src/app.ts imports it
    assert_eq!(greet["direct_dependents"], 2, "{all:#}");
    assert_eq!(greet["graph_match"], "moved", "the index still has line 1");
    let fresh = all["changed_symbols"]
        .as_array()
        .unwrap()
        .iter()
        .find(|s| s["name"] == "fresh")
        .unwrap();
    assert_eq!(fresh["graph_match"], "none", "untracked and unindexed");
    // the callers of the changed symbols, by depth, with risk
    let affected = &all["affected"];
    assert!(names(affected).contains("main"), "{affected:#}");
    assert!(affected["risk"].is_string());

    // staged sees nothing yet; unstaged sees the edits and the untracked file
    let staged = changes(r.path(), &["--scope=staged"]);
    assert_eq!(staged["changed_files_total"], 0, "{staged:#}");
    let unstaged = changes(r.path(), &["--scope=unstaged"]);
    assert_eq!(changed(&unstaged), want);
}

#[test]
fn changes_read_commits_ranges_and_compare_and_refuse_bad_revisions() {
    let r = changes_fixture();
    write(r.path(), "src/svc.ts", SVC_EDITED);
    commit(r.path(), "edit");
    let commit_scope = changes(r.path(), &["--scope=commit"]);
    let names: BTreeSet<String> = changed(&commit_scope).into_iter().map(|c| c.0).collect();
    assert_eq!(
        names,
        ["added", "greet", "other"].map(String::from).into(),
        "{commit_scope:#}"
    );
    assert!(commit_scope["head"].as_str().unwrap().len() >= 40);
    let range = changes(r.path(), &["--scope=range", "--base=HEAD~1"]);
    assert_eq!(changed(&range), changed(&commit_scope));
    assert!(range["merge_base"].is_string());
    let compare = changes(r.path(), &["--scope=compare", "--base=HEAD~1"]);
    assert_eq!(changed(&compare), changed(&commit_scope));
    // a removed exported symbol breaks its callers' contract
    write(
        r.path(),
        "src/svc.ts",
        "export function greet(name: string, loud: boolean): string {\n  return name;\n}\n",
    );
    let removed = changes(r.path(), &["--scope=all"]);
    let gone = removed["changed_symbols"]
        .as_array()
        .unwrap()
        .iter()
        .find(|s| s["name"] == "other")
        .unwrap_or_else(|| panic!("{removed:#}"));
    assert_eq!(
        (gone["change"].as_str(), gone["contract_break"].as_bool()),
        (Some("removed"), Some(true))
    );

    let root = r.path().to_str().unwrap();
    for bad in [
        vec!["--scope=range"],
        vec!["--scope=compare", "--base=-x"],
        vec!["--scope=range", "--base=no-such-ref"],
        vec!["--scope=staged", "--base=HEAD"],
        vec!["--scope=sideways"],
    ] {
        let mut args = vec!["symbolgraph", "changes"];
        args.extend(bad.iter().copied());
        args.extend([root, "ws"]);
        let out = run(&args);
        // a refusal exits 2, which the API answers as the caller's error
        assert_eq!(out.status.code(), Some(2), "{bad:?} must be refused");
    }
}

// ---------------------------------------------------------------------------
// change classes and moves (C-CLASSES)
// ---------------------------------------------------------------------------

/// The changed symbol named `name`.
fn changed_symbol<'a>(v: &'a Value, name: &str) -> &'a Value {
    v["changed_symbols"]
        .as_array()
        .unwrap_or_else(|| panic!("{v:#}"))
        .iter()
        .find(|s| s["name"] == name)
        .unwrap_or_else(|| panic!("no {name}: {v:#}"))
}

/// One language's fixture: a callee file, a caller in another file, the callee with a
/// comment, docstring or layout edit only, and the callee with a body edit. Each edit
/// changes the file's size: `write` backdates mtimes, so a same-size edit would look
/// clean to Git's stat check.
struct ClassFixture {
    lang: &'static str,
    files: Vec<(&'static str, &'static str)>,
    callee: &'static str,
    cosmetic: &'static str,
    body: &'static str,
    caller: &'static str,
}

fn class_fixtures() -> Vec<ClassFixture> {
    vec![
        ClassFixture {
            lang: "typescript",
            files: vec![
                (
                    "src/svc.ts",
                    "export function greet(name: string): string {\n  return 'hi ' + name;\n}\n",
                ),
                ("src/app.ts", APP),
            ],
            callee: "src/svc.ts",
            cosmetic: "/** Greets someone. */\nexport function greet(name: string): string {\n    // the greeting\n    return 'hi ' +\n        name;\n}\n",
            body: "export function greet(name: string): string {\n  return 'hey ' + name;\n}\n",
            caller: "main",
        },
        ClassFixture {
            lang: "python",
            files: vec![
                ("pkg/__init__.py", ""),
                (
                    "pkg/svc.py",
                    "def greet(name):\n    \"\"\"Say hi.\"\"\"\n    return \"hi \" + name\n",
                ),
                (
                    "app.py",
                    "from pkg.svc import greet\n\n\ndef main():\n    return greet(\"x\")\n",
                ),
            ],
            callee: "pkg/svc.py",
            cosmetic: "def greet(name):\n  \"\"\"Say hi to someone.\"\"\"\n  # the greeting\n  return \"hi \" + name\n",
            body: "def greet(name):\n    \"\"\"Say hi.\"\"\"\n    return \"hey \" + name\n",
            caller: "main",
        },
        ClassFixture {
            lang: "go",
            files: vec![
                ("go.mod", "module example.com/m\n\ngo 1.22\n"),
                (
                    "calc/calc.go",
                    "package calc\n\n// Add adds.\nfunc Add(a, b int) int {\n\treturn a + b\n}\n",
                ),
                (
                    "main.go",
                    "package main\n\nimport \"example.com/m/calc\"\n\nfunc main() {\n\t_ = calc.Add(1, 2)\n}\n",
                ),
            ],
            callee: "calc/calc.go",
            cosmetic: "package calc\n\n// Add adds two numbers.\nfunc Add(a, b int) int {\n\t// the sum\n\treturn a +\n\t\tb\n}\n",
            body: "package calc\n\n// Add adds.\nfunc Add(a, b int) int {\n\treturn a - b + 1\n}\n",
            caller: "main",
        },
        ClassFixture {
            lang: "java",
            files: vec![
                (
                    "src/demo/Calc.java",
                    "package demo;\n\npublic class Calc {\n  /** Adds. */\n  public static int add(int a, int b) {\n    return a + b;\n  }\n}\n",
                ),
                (
                    "src/demo/App.java",
                    "package demo;\n\npublic class App {\n  public static int run() {\n    return Calc.add(1, 2);\n  }\n}\n",
                ),
            ],
            callee: "src/demo/Calc.java",
            cosmetic: "package demo;\n\npublic class Calc {\n  /** Adds two numbers. */\n  public static int add(int a, int b) {\n      // the sum\n      return a + b;\n  }\n}\n",
            body: "package demo;\n\npublic class Calc {\n  /** Adds. */\n  public static int add(int a, int b) {\n    return a - b + 1;\n  }\n}\n",
            caller: "App.run",
        },
        ClassFixture {
            lang: "rust",
            files: vec![
                (
                    "Cargo.toml",
                    "[package]\nname = \"demo\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
                ),
                (
                    "src/lib.rs",
                    "mod svc;\n\npub fn run() -> u32 {\n    svc::twice(2)\n}\n",
                ),
                (
                    "src/svc.rs",
                    "/// Twice.\npub fn twice(x: u32) -> u32 {\n    x * 2\n}\n",
                ),
            ],
            callee: "src/svc.rs",
            cosmetic: "/// Twice x.\n#[doc = \"More.\"]\npub fn twice(x: u32) -> u32 {\n        // double it\n        x * 2\n}\n",
            body: "/// Twice.\npub fn twice(x: u32) -> u32 {\n    x * 3 + 1\n}\n",
            caller: "run",
        },
    ]
}

// C-CLASSES evaluation target: a comment-, docstring- or layout-only diff lists its
// symbols as cosmetic and seeds no walk, in every fixture language, while a body edit
// to the same symbol does walk to its caller.
#[test]
fn comment_only_diffs_are_cosmetic_and_seed_no_walk_in_five_languages() {
    for f in class_fixtures() {
        let r = repo(&files(&f.files));
        build(r.path());
        write(r.path(), f.callee, f.cosmetic);
        let v = changes(r.path(), &["--scope=all"]);
        let classes: BTreeSet<String> = changed(&v).into_iter().map(|c| c.1).collect();
        assert_eq!(
            classes,
            ["cosmetic".to_string()].into(),
            "{}: {v:#}",
            f.lang
        );
        assert!(v["affected"].is_null(), "{}: {v:#}", f.lang);
        assert_eq!(v["contract_breaks"], 0, "{}", f.lang);

        write(r.path(), f.callee, f.body);
        let v = changes(r.path(), &["--scope=all"]);
        let classes: BTreeSet<String> = changed(&v).into_iter().map(|c| c.1).collect();
        assert_eq!(classes, ["body".to_string()].into(), "{}: {v:#}", f.lang);
        assert!(
            names(&v["affected"]).contains(f.caller),
            "{}: {v:#}",
            f.lang
        );
    }
}

const SVC_TWO: &str = "export function greet(name: string): string {\n  return 'hi ' + name;\n}\n\nexport function other(): number {\n  return 2;\n}\n";
const UTIL: &str = "export function helper(): number {\n  return 1;\n}\n";
const SVC_LEFT: &str = "export function other(): number {\n  return 2;\n}\n";
const UTIL_WITH_GREET: &str = "export function helper(): number {\n  return 1;\n}\n\nexport function greet(name: string): string {\n  return 'hi ' + name;\n}\n";

// A function moved to another file is one `moved` symbol at its new place carrying the
// old one; its contract broke only while a file outside the diff still imports it there.
#[test]
fn a_cross_file_move_is_moved_and_breaks_only_when_a_third_file_imports_the_old_one() {
    let r = repo(&files(&[
        ("src/svc.ts", SVC_TWO),
        ("src/util.ts", UTIL),
        ("src/app.ts", APP),
    ]));
    build(r.path());
    write(r.path(), "src/svc.ts", SVC_LEFT);
    write(r.path(), "src/util.ts", UTIL_WITH_GREET);
    let v = changes(r.path(), &["--scope=all"]);
    assert_eq!(
        changed(&v),
        [("greet".to_string(), "moved".to_string(), true, 5)].into(),
        "{v:#}"
    );
    let greet = changed_symbol(&v, "greet");
    assert_eq!(
        (
            greet["path"].as_str(),
            greet["from_path"].as_str(),
            greet["from_line"].as_u64()
        ),
        (Some("src/util.ts"), Some("src/svc.ts"), Some(1)),
        "{v:#}"
    );
    assert_eq!(greet["signature_change"], "moved");
    assert_eq!(
        greet["old_importers"],
        serde_json::json!({"total": 1, "paths": ["src/app.ts"], "source": "graph"})
    );
    // the index still has it at its old place, and its callers are walked from there
    assert_eq!(greet["graph_match"], "from_path", "{v:#}");
    assert!(names(&v["affected"]).contains("main"), "{v:#}");
    assert_eq!(v["contract_breaks"], 1);

    // the importer follows it in the same diff: nothing outside the diff imports the
    // old place any more
    write(
        r.path(),
        "src/app.ts",
        "import { greet } from './util';\nexport function main(): string { return greet('x'); }\n",
    );
    let v = changes(r.path(), &["--scope=all"]);
    let greet = changed_symbol(&v, "greet");
    assert_eq!(
        (greet["change"].as_str(), greet["contract_break"].as_bool()),
        (Some("moved"), Some(false)),
        "{v:#}"
    );
    assert_eq!(greet["old_importers"]["total"], 0, "{v:#}");
    assert!(greet.get("signature_change").is_none(), "{v:#}");

    // the importer is in the diff for another reason and still imports the old place:
    // its new side says the import is broken
    write(
        r.path(),
        "src/app.ts",
        "import { greet } from './svc';\nexport function main(): string { return greet('xy'); }\n",
    );
    let v = changes(r.path(), &["--scope=all"]);
    let greet = changed_symbol(&v, "greet");
    assert_eq!(
        (greet["change"].as_str(), greet["contract_break"].as_bool()),
        (Some("moved"), Some(true)),
        "{v:#}"
    );
    assert_eq!(
        greet["old_importers"]["paths"],
        serde_json::json!(["src/app.ts"]),
        "{v:#}"
    );
}

// Two removed copies of one body and one added copy: no unique partner, so no move.
#[test]
fn two_identical_moved_bodies_are_not_paired() {
    let r = repo(&files(&[
        ("src/a.ts", UTIL),
        ("src/b.ts", UTIL),
        ("src/app.ts", APP),
    ]));
    build(r.path());
    fs::remove_file(r.path().join("src/a.ts")).unwrap();
    fs::remove_file(r.path().join("src/b.ts")).unwrap();
    write(r.path(), "src/c.ts", UTIL);
    let v = changes(r.path(), &["--scope=all"]);
    let got: Vec<(String, String)> = changed(&v).into_iter().map(|c| (c.1, c.0)).collect();
    assert_eq!(
        got,
        vec![
            ("added".to_string(), "helper".to_string()),
            ("removed".to_string(), "helper".to_string()),
        ],
        "{v:#}"
    );
    assert_eq!(v["changed_symbols_total"], 3, "{v:#}");
}

// The index was rebuilt after the move, so the old file is gone from it: the importers
// of the old module path come from the import table, and the importer still naming it
// makes the move a contract break.
#[test]
fn a_fresh_index_move_reads_the_old_importers_from_the_import_table() {
    let r = repo(&files(&[
        (
            "src/svc.ts",
            "export function greet(name: string): string {\n  return 'hi ' + name;\n}\n",
        ),
        ("src/util.ts", UTIL),
        ("src/app.ts", APP),
    ]));
    fs::remove_file(r.path().join("src/svc.ts")).unwrap();
    write(r.path(), "src/util.ts", UTIL_WITH_GREET);
    commit(r.path(), "move greet");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    let greet = changed_symbol(&v, "greet");
    assert_eq!(
        (
            greet["change"].as_str(),
            greet["contract_break"].as_bool(),
            greet["from_path"].as_str()
        ),
        (Some("moved"), Some(true), Some("src/svc.ts")),
        "{v:#}"
    );
    assert_eq!(
        greet["old_importers"],
        serde_json::json!({"total": 1, "paths": ["src/app.ts"], "source": "imports_table"})
    );
    assert_eq!(greet["graph_match"], "exact", "{v:#}");
    // the old place is gone: the walk starts from its importers' dependents
    assert!(v["affected"].is_object(), "{v:#}");
}

// A fresh index reads the old importers of a symbol moved out of a deleted module file
// by the module's name (G-PLACE keeps the incremental update's wider rule apart): an
// import of a same-named package elsewhere (`import models.user` of `lib/models`) never
// imported the deleted `models.py`, so it is no old importer.
#[test]
fn a_fresh_index_python_move_never_counts_a_same_named_package_importer() {
    let make = "def make():\n    return 1\n";
    let r = repo(&files(&[
        ("models.py", make),
        ("factory.py", "def build():\n    return 2\n"),
        ("lib/models/__init__.py", ""),
        ("lib/models/user.py", "def load():\n    return 3\n"),
        (
            "app.py",
            "import models.user\n\n\ndef run():\n    return models.user.load()\n",
        ),
        (
            "use.py",
            "from models import make\n\n\ndef go():\n    return make()\n",
        ),
    ]));
    fs::remove_file(r.path().join("models.py")).unwrap();
    write(
        r.path(),
        "factory.py",
        "def build():\n    return 2\n\n\ndef make():\n    return 1\n",
    );
    commit(r.path(), "move make");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    let s = changed_symbol(&v, "make");
    assert_eq!(move_verdict(s), (Some("moved"), "true", false), "{v:#}");
    assert_eq!(s["old_importers"]["source"], "imports_table", "{v:#}");
    assert_eq!(
        old_importer_paths(s),
        ["use.py".to_string()].into(),
        "{v:#}"
    );
}

// Go imports packages, not files: a function moved between files of one package breaks
// nothing, one moved to another package breaks its importers.
#[test]
fn a_go_move_within_a_package_breaks_nothing_and_across_packages_breaks_importers() {
    let add = "package calc\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n";
    let r = repo(&files(&[
        ("go.mod", "module example.com/m\n\ngo 1.22\n"),
        ("calc/a.go", add),
        (
            "calc/c.go",
            "package calc\n\nfunc Double(a int) int {\n\treturn Add(a, a)\n}\n",
        ),
        (
            "main.go",
            "package main\n\nimport \"example.com/m/calc\"\n\nfunc main() {\n\t_ = calc.Add(1, 2)\n}\n",
        ),
    ]));
    build(r.path());
    fs::remove_file(r.path().join("calc/a.go")).unwrap();
    write(r.path(), "calc/b.go", add);
    let v = changes(r.path(), &["--scope=all"]);
    let a = changed_symbol(&v, "Add");
    assert_eq!(
        (a["change"].as_str(), a["contract_break"].as_bool()),
        (Some("moved"), Some(false)),
        "{v:#}"
    );
    assert!(a.get("contract_break_unknown").is_none(), "{v:#}");

    fs::remove_file(r.path().join("calc/b.go")).unwrap();
    write(
        r.path(),
        "other/b.go",
        "package other\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n",
    );
    let v = changes(r.path(), &["--scope=all"]);
    let a = changed_symbol(&v, "Add");
    assert_eq!(
        (a["change"].as_str(), a["contract_break"].as_bool()),
        (Some("moved"), Some(true)),
        "{v:#}"
    );
    let importers = a["old_importers"]["paths"].as_array().unwrap();
    assert!(importers.iter().any(|p| p == "main.go"), "{v:#}");
}

/// The moved symbol's (change, contract_break as `true`, `false` or `unknown`,
/// contract_break_unknown is set).
fn move_verdict(s: &Value) -> (Option<&str>, &'static str, bool) {
    let verdict = match &s["contract_break"] {
        Value::Bool(true) => "true",
        Value::Bool(false) => "false",
        Value::String(u) if u == "unknown" => "unknown",
        other => panic!("contract_break {other}: {s:#}"),
    };
    (
        s["change"].as_str(),
        verdict,
        s.get("contract_break_unknown").is_some(),
    )
}

/// The old importer paths of a moved symbol.
fn old_importer_paths(s: &Value) -> BTreeSet<String> {
    s["old_importers"]["paths"]
        .as_array()
        .unwrap_or_else(|| panic!("{s:#}"))
        .iter()
        .map(|p| p.as_str().unwrap().to_string())
        .collect()
}

// The index was rebuilt after a method moved out of a class that still stands, so the
// old file is indexed without the method: its importers bind to the class, and they
// still break.
#[test]
fn a_fresh_index_member_move_out_of_a_still_imported_class_breaks_its_importers() {
    let r = repo(&files(&[
        (
            "src/svc.ts",
            "export class Widget {\n  render(): string {\n    return 'r';\n  }\n\n  size(): number {\n    return 2;\n  }\n}\n",
        ),
        (
            "src/util.ts",
            "export class Helper {\n  ping(): number {\n    return 1;\n  }\n}\n",
        ),
        (
            "src/app.ts",
            "import { Widget } from './svc';\nexport function main(): string {\n  return new Widget().render();\n}\n",
        ),
    ]));
    write(
        r.path(),
        "src/svc.ts",
        "export class Widget {\n  size(): number {\n    return 2;\n  }\n}\n",
    );
    write(
        r.path(),
        "src/util.ts",
        "export class Helper {\n  ping(): number {\n    return 1;\n  }\n\n  render(): string {\n    return 'r';\n  }\n}\n",
    );
    commit(r.path(), "move render");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    let render = changed_symbol(&v, "Helper.render");
    assert_eq!(
        move_verdict(render),
        (Some("moved"), "true", false),
        "{v:#}"
    );
    assert_eq!(render["from_path"], "src/svc.ts", "{v:#}");
    assert_eq!(render["old_importers"]["source"], "graph", "{v:#}");
    assert_eq!(
        old_importer_paths(render),
        ["src/app.ts".to_string()].into(),
        "{v:#}"
    );
    assert_eq!(v["contract_breaks"], 1, "{v:#}");
    // the old node is gone: the walk starts from the importers
    assert!(v["affected"].is_object(), "{v:#}");
}

const JAVA_CALC: &str = "package demo;\n\npublic class Calc {\n  public static int add(int a, int b) {\n    return a + b;\n  }\n\n  public static int sub(int a, int b) {\n    return a - b;\n  }\n}\n";
const JAVA_CALC_LEFT: &str = "package demo;\n\npublic class Calc {\n  public static int sub(int a, int b) {\n    return a - b;\n  }\n}\n";
const JAVA_UTIL: &str =
    "package demo;\n\npublic class Util {\n  public static int one() {\n    return 1;\n  }\n}\n";
const JAVA_UTIL_WITH_ADD: &str = "package demo;\n\npublic class Util {\n  public static int one() {\n    return 1;\n  }\n\n  public static int add(int a, int b) {\n    return a + b;\n  }\n}\n";

// The same in Java, with the class imported from another package and used without an
// import from its own package: both callers break.
#[test]
fn a_fresh_index_java_member_move_breaks_importers_and_same_package_users() {
    let same_package = (
        "src/demo/App.java",
        "package demo;\n\npublic class App {\n  public static int run() {\n    return Calc.add(1, 2);\n  }\n}\n",
    );
    let importer = (
        "src/main/Main.java",
        "package main;\n\nimport demo.Calc;\n\npublic class Main {\n  public static int go() {\n    return Calc.add(3, 4);\n  }\n}\n",
    );
    for callers in [vec![same_package, importer], vec![same_package]] {
        let mut list = vec![
            ("src/demo/Calc.java", JAVA_CALC),
            ("src/demo/Util.java", JAVA_UTIL),
        ];
        list.extend(callers.iter().copied());
        let r = repo(&files(&list));
        write(r.path(), "src/demo/Calc.java", JAVA_CALC_LEFT);
        write(r.path(), "src/demo/Util.java", JAVA_UTIL_WITH_ADD);
        commit(r.path(), "move add");
        build(r.path());
        let v = changes(r.path(), &["--scope=commit"]);
        let add = changed_symbol(&v, "Util.add");
        assert_eq!(move_verdict(add), (Some("moved"), "true", false), "{v:#}");
        assert_eq!(add["old_importers"]["source"], "graph", "{v:#}");
        let want: BTreeSet<String> = callers.iter().map(|(p, _)| p.to_string()).collect();
        assert_eq!(old_importer_paths(add), want, "{v:#}");
    }
}

// Go code uses its own package's names without an import: once a fresh index has
// dropped the old place, a function moved to another package may still be called from
// its old package's other files, which the index cannot show, so the break is unknown.
#[test]
fn a_fresh_index_go_move_out_of_a_package_with_other_files_is_an_unknown_break() {
    let r = repo(&files(&[
        ("go.mod", "module example.com/m\n\ngo 1.22\n"),
        (
            "calc/a.go",
            "package calc\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n",
        ),
        (
            "calc/c.go",
            "package calc\n\nfunc Double(a int) int {\n\treturn Add(a, a)\n}\n",
        ),
    ]));
    fs::remove_file(r.path().join("calc/a.go")).unwrap();
    write(
        r.path(),
        "other/b.go",
        "package other\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n",
    );
    commit(r.path(), "move Add");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    let add = changed_symbol(&v, "Add");
    assert_eq!(move_verdict(add), (Some("moved"), "unknown", true), "{v:#}");
    assert!(
        add["contract_break_unknown"]
            .as_str()
            .unwrap()
            .contains("without an import"),
        "{v:#}"
    );
    assert_eq!(v["contract_breaks_unknown"], 1, "{v:#}");
    assert_eq!(v["contract_breaks"], 0, "{v:#}");
}

const RUBY_GREET: &str = "def greet(name)\n  \"hi \" + name\nend\n";
const RUBY_HELPER: &str = "def helper\n  1\nend\n";

// A moved export whose old importers cannot be read is never a silent "no break": a
// lexically walked old file, or one a fresh index no longer holds in a language without
// a module-path rule, sets contract_break_unknown.
#[test]
fn a_move_whose_old_importers_cannot_be_read_is_an_unknown_contract_break() {
    let r = repo(&files(&[
        ("lib/a.rb", RUBY_GREET),
        ("lib/b.rb", RUBY_HELPER),
        (
            "app.rb",
            "require_relative 'lib/a'\n\ndef main\n  greet('x')\nend\n",
        ),
    ]));
    build(r.path());
    fs::remove_file(r.path().join("lib/a.rb")).unwrap();
    write(
        r.path(),
        "lib/b.rb",
        &format!("{RUBY_HELPER}\n{RUBY_GREET}"),
    );
    // the index still holds lib/a.rb, walked on lexical file edges
    let v = changes(r.path(), &["--scope=all"]);
    let greet = changed_symbol(&v, "greet");
    assert_eq!(
        move_verdict(greet),
        (Some("moved"), "unknown", true),
        "{v:#}"
    );
    assert!(
        greet["contract_break_unknown"]
            .as_str()
            .unwrap()
            .contains("lexical"),
        "{v:#}"
    );
    assert_eq!(v["contract_breaks_unknown"], 1, "{v:#}");

    // a fresh index no longer holds lib/a.rb, and Ruby has no module-path rule
    commit(r.path(), "move greet");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    let greet = changed_symbol(&v, "greet");
    assert_eq!(
        move_verdict(greet),
        (Some("moved"), "unknown", true),
        "{v:#}"
    );
    assert!(
        greet["contract_break_unknown"]
            .as_str()
            .unwrap()
            .contains("module path"),
        "{v:#}"
    );
    assert_eq!(v["contract_breaks_unknown"], 1, "{v:#}");
    assert_eq!(v["contract_breaks"], 0, "{v:#}");
}

// Every symbol of a renamed file is a moved row, its old file's importers read once
// for all of them: the importer of greet breaks greet only, by the index's edges; once a
// fresh index has dropped the old file, its import rows count for every symbol.
#[test]
fn a_renamed_file_moves_every_symbol_and_reads_the_old_importers_per_symbol() {
    let r = repo(&files(&[("src/svc.ts", SVC_TWO), ("src/app.ts", APP)]));
    build(r.path());
    fs::remove_file(r.path().join("src/svc.ts")).unwrap();
    write(r.path(), "src/service.ts", SVC_TWO);
    let v = changes(r.path(), &["--scope=all"]);
    let greet = changed_symbol(&v, "greet");
    assert_eq!(move_verdict(greet), (Some("moved"), "true", false), "{v:#}");
    assert_eq!(
        old_importer_paths(greet),
        ["src/app.ts".to_string()].into(),
        "{v:#}"
    );
    let other = changed_symbol(&v, "other");
    assert_eq!(
        move_verdict(other),
        (Some("moved"), "false", false),
        "{v:#}"
    );
    assert_eq!(other["old_importers"]["total"], 0, "{v:#}");
    assert_eq!(v["contract_breaks"], 1, "{v:#}");

    commit(r.path(), "rename");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    for name in ["greet", "other"] {
        let s = changed_symbol(&v, name);
        assert_eq!(move_verdict(s), (Some("moved"), "true", false), "{v:#}");
        assert_eq!(s["old_importers"]["source"], "imports_table", "{v:#}");
    }
}

const TS_TWO_RENDERS: &str = "export class Widget {\n  render(): string {\n    return 'w';\n  }\n}\n\nexport class Panel {\n  render(): string {\n    return 'p';\n  }\n}\n";
const TS_WIDGET_USER: &str = "import { Widget } from './svc';\nexport function main(): string {\n  return new Widget().render();\n}\n";

// The graph knows a symbol by its short name and kind. An index rebuilt after a method
// moved out of a class still holds a same-named method of a sibling class in the old
// file: that node is not the moved one, so the importers of the old class still count.
#[test]
fn a_fresh_index_move_never_takes_a_same_named_sibling_for_the_old_node() {
    let r = repo(&files(&[
        ("src/svc.ts", TS_TWO_RENDERS),
        (
            "src/util.ts",
            "export class Helper {\n  ping(): number {\n    return 1;\n  }\n}\n",
        ),
        ("src/app.ts", TS_WIDGET_USER),
    ]));
    write(
        r.path(),
        "src/svc.ts",
        "export class Widget {\n  size(): number {\n    return 2;\n  }\n}\n\nexport class Panel {\n  render(): string {\n    return 'p';\n  }\n}\n",
    );
    write(
        r.path(),
        "src/util.ts",
        "export class Helper {\n  ping(): number {\n    return 1;\n  }\n\n  render(): string {\n    return 'w';\n  }\n}\n",
    );
    commit(r.path(), "move Widget.render");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    let render = changed_symbol(&v, "Helper.render");
    assert_eq!(render["from_path"], "src/svc.ts", "{v:#}");
    assert_eq!(
        move_verdict(render),
        (Some("moved"), "true", false),
        "{v:#}"
    );
    assert_eq!(
        old_importer_paths(render),
        ["src/app.ts".to_string()].into(),
        "{v:#}"
    );
    // Panel.render's node is no stand-in for the old place
    assert_eq!(render["graph_match"], "exact", "{v:#}");
}

// The same with a Java overload: the remaining Calc.add(String) is not the moved
// Calc.add(int, int), so Calc's importers and same-package users still break.
#[test]
fn a_fresh_index_overload_move_never_takes_the_remaining_overload_for_the_old_node() {
    let calc = "package demo;\n\npublic class Calc {\n  public static int add(int a, int b) {\n    return a + b;\n  }\n\n  public static int add(String a) {\n    return a.length();\n  }\n}\n";
    let calc_left = "package demo;\n\npublic class Calc {\n  public static int add(String a) {\n    return a.length();\n  }\n}\n";
    let r = repo(&files(&[
        ("src/demo/Calc.java", calc),
        ("src/demo/Util.java", JAVA_UTIL),
        (
            "src/demo/App.java",
            "package demo;\n\npublic class App {\n  public static int run() {\n    return Calc.add(1, 2);\n  }\n}\n",
        ),
        (
            "src/main/Main.java",
            "package main;\n\nimport demo.Calc;\n\npublic class Main {\n  public static int go() {\n    return Calc.add(3, 4);\n  }\n}\n",
        ),
    ]));
    write(r.path(), "src/demo/Calc.java", calc_left);
    write(r.path(), "src/demo/Util.java", JAVA_UTIL_WITH_ADD);
    commit(r.path(), "move add(int, int)");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    let add = changed_symbol(&v, "Util.add");
    assert_eq!(add["from_path"], "src/demo/Calc.java", "{v:#}");
    assert_eq!(move_verdict(add), (Some("moved"), "true", false), "{v:#}");
    assert_eq!(
        old_importer_paths(add),
        [
            "src/demo/App.java".to_string(),
            "src/main/Main.java".to_string()
        ]
        .into(),
        "{v:#}"
    );
    // its dependents are counted at its new place, never at the remaining overload
    // (whose callers the resolver binds by name)
    assert_eq!(add["direct_dependents"], 0, "{v:#}");
}

// A method moved between classes of one file: a stale index finds the old method for
// the new place and a fresh one the new method for the old place, by name. Neither is
// taken: the stale index walks from the old node, the fresh one from the old class.
#[test]
fn a_same_file_container_move_matches_neither_place_to_the_other() {
    let r = repo(&files(&[
        (
            "src/svc.ts",
            "export class Widget {\n  render(): string {\n    return 'w';\n  }\n}\n\nexport class Panel {\n  size(): number {\n    return 2;\n  }\n}\n",
        ),
        ("src/app.ts", TS_WIDGET_USER),
    ]));
    build(r.path());
    write(
        r.path(),
        "src/svc.ts",
        "export class Widget {\n  width(): number {\n    return 1;\n  }\n}\n\nexport class Panel {\n  size(): number {\n    return 2;\n  }\n\n  render(): string {\n    return 'w';\n  }\n}\n",
    );
    let v = changes(r.path(), &["--scope=all"]);
    let render = changed_symbol(&v, "Panel.render");
    assert_eq!(render["from_path"], "src/svc.ts", "{v:#}");
    assert_eq!(
        move_verdict(render),
        (Some("moved"), "true", false),
        "{v:#}"
    );
    // the index's Widget.render is the old place, never the new one
    assert_eq!(render["graph_match"], "from_path", "{v:#}");
    assert_eq!(
        old_importer_paths(render),
        ["src/app.ts".to_string()].into(),
        "{v:#}"
    );

    commit(r.path(), "move render to Panel");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    let render = changed_symbol(&v, "Panel.render");
    assert_eq!(
        move_verdict(render),
        (Some("moved"), "true", false),
        "{v:#}"
    );
    assert_eq!(
        old_importer_paths(render),
        ["src/app.ts".to_string()].into(),
        "{v:#}"
    );
}

// Go and Java code names its own package's symbols without an import: a file of the
// old package in the diff whose new side still names the moved symbol there breaks;
// one that now names it at its new place does not.
#[test]
fn a_same_package_user_in_the_diff_still_naming_the_old_place_breaks() {
    let add = "package calc\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n";
    let double = |body: &str| format!("package calc\n\n{body}func Double(a int) int {{\n\treturn ");
    let r = repo(&files(&[
        ("go.mod", "module example.com/m\n\ngo 1.22\n"),
        ("calc/a.go", add),
        ("calc/c.go", &format!("{}Add(a, a)\n}}\n", double(""))),
    ]));
    build(r.path());
    fs::remove_file(r.path().join("calc/a.go")).unwrap();
    write(
        r.path(),
        "other/b.go",
        "package other\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n",
    );
    // edited, still calling the old package's Add
    write(
        r.path(),
        "calc/c.go",
        &format!("{}Add(a, a) + 1\n}}\n", double("// Double doubles.\n")),
    );
    let v = changes(r.path(), &["--scope=all"]);
    let a = changed_symbol(&v, "Add");
    assert_eq!(move_verdict(a), (Some("moved"), "true", false), "{v:#}");
    assert_eq!(
        old_importer_paths(a),
        ["calc/c.go".to_string()].into(),
        "{v:#}"
    );
    // edited to call it at its new place
    write(
        r.path(),
        "calc/c.go",
        "package calc\n\nimport \"example.com/m/other\"\n\nfunc Double(a int) int {\n\treturn other.Add(a, a)\n}\n",
    );
    let v = changes(r.path(), &["--scope=all"]);
    let a = changed_symbol(&v, "Add");
    assert_eq!(move_verdict(a), (Some("moved"), "false", false), "{v:#}");

    let app = |call: &str| {
        format!(
            "package demo;\n\npublic class App {{\n  public static int run() {{\n    return {call};\n  }}\n}}\n"
        )
    };
    let r = repo(&files(&[
        ("src/demo/Calc.java", JAVA_CALC),
        ("src/demo/Util.java", JAVA_UTIL),
        ("src/demo/App.java", &app("Calc.add(1, 2)")),
    ]));
    build(r.path());
    write(r.path(), "src/demo/Calc.java", JAVA_CALC_LEFT);
    write(r.path(), "src/demo/Util.java", JAVA_UTIL_WITH_ADD);
    write(r.path(), "src/demo/App.java", &app("Calc.add(1, 2) + 1"));
    let v = changes(r.path(), &["--scope=all"]);
    let add = changed_symbol(&v, "Util.add");
    assert_eq!(move_verdict(add), (Some("moved"), "true", false), "{v:#}");
    assert_eq!(
        old_importer_paths(add),
        ["src/demo/App.java".to_string()].into(),
        "{v:#}"
    );
    // (a different size: `write` backdates mtimes)
    write(r.path(), "src/demo/App.java", &app("Util.add(1, 20)"));
    let v = changes(r.path(), &["--scope=all"]);
    let add = changed_symbol(&v, "Util.add");
    assert_eq!(move_verdict(add), (Some("moved"), "false", false), "{v:#}");
}

// A fresh index's Go fallback reads the import rows whose path is the old package's
// directory or ends in `/` and it, exactly: no wildcard, no case folding.
#[test]
fn a_fresh_index_go_package_fallback_matches_the_directory_exactly() {
    let add =
        |pkg: &str| format!("package {pkg}\n\nfunc Add(a, b int) int {{\n\treturn a + b\n}}\n");
    let user = |path: &str, pkg: &str| {
        format!(
            "package main\n\nimport \"example.com/m/{path}\"\n\nfunc main() {{\n\t_ = {pkg}.Add(1, 2)\n}}\n"
        )
    };
    let r = repo(&files(&[
        ("go.mod", "module example.com/m\n\ngo 1.22\n"),
        ("my_pkg/a.go", &add("my_pkg")),
        ("myXpkg/x.go", &add("myXpkg")),
        ("cmd/real/main.go", &user("my_pkg", "my_pkg")),
        ("cmd/decoy/main.go", &user("myXpkg", "myXpkg")),
    ]));
    fs::remove_file(r.path().join("my_pkg/a.go")).unwrap();
    write(r.path(), "other/b.go", &add("other"));
    commit(r.path(), "move Add");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    let a = v["changed_symbols"]
        .as_array()
        .unwrap()
        .iter()
        .find(|s| s["path"] == "other/b.go")
        .unwrap_or_else(|| panic!("{v:#}"));
    assert_eq!(move_verdict(a), (Some("moved"), "true", false), "{v:#}");
    assert_eq!(a["old_importers"]["source"], "imports_table", "{v:#}");
    assert_eq!(
        old_importer_paths(a),
        ["cmd/real/main.go".to_string()].into(),
        "{v:#}"
    );
}

// Wave 1 target (C-CLASSES with C-SEVERED.1), the part this item answers: renaming a
// file lists every caller's file outside the diff as an old importer, in five
// languages, from a stale index's graph and from a fresh index's import table. A fresh
// index no longer holding a Java file cannot show its same-package users, which need no
// import: that is an unknown break, never a silent "no break". (Listing each caller
// with its line after a symbol rename is C-SEVERED.1's `severed_callers`.)
#[test]
fn a_file_rename_lists_every_caller_file_outside_the_diff_in_five_languages() {
    // (fixture language, moved symbol, new path, caller file)
    let renames = [
        ("typescript", "greet", "src/svc2.ts", "src/app.ts"),
        ("python", "greet", "pkg/svc2.py", "app.py"),
        ("go", "Add", "calc2/calc.go", "main.go"),
        (
            "java",
            "Calc.add",
            "src/demo2/Calc.java",
            "src/demo/App.java",
        ),
        ("rust", "twice", "src/svc2.rs", "src/lib.rs"),
    ];
    for f in class_fixtures() {
        let &(_, symbol, to, caller) = renames
            .iter()
            .find(|r| r.0 == f.lang)
            .expect("a rename per fixture language");
        let r = repo(&files(&f.files));
        build(r.path());
        let text = fs::read_to_string(r.path().join(f.callee)).unwrap();
        fs::remove_file(r.path().join(f.callee)).unwrap();
        write(r.path(), to, &text);
        let v = changes(r.path(), &["--scope=all"]);
        let s = changed_symbol(&v, symbol);
        assert_eq!(s["from_path"], f.callee, "{}: {v:#}", f.lang);
        assert_eq!(
            move_verdict(s),
            (Some("moved"), "true", false),
            "{}: {v:#}",
            f.lang
        );
        assert!(
            old_importer_paths(s).contains(caller),
            "stale index, {}: {v:#}",
            f.lang
        );

        commit(r.path(), "rename");
        build(r.path());
        let v = changes(r.path(), &["--scope=commit"]);
        let s = changed_symbol(&v, symbol);
        if f.lang == "java" {
            assert_eq!(move_verdict(s), (Some("moved"), "unknown", true), "{v:#}");
            continue;
        }
        assert_eq!(
            move_verdict(s),
            (Some("moved"), "true", false),
            "{}: {v:#}",
            f.lang
        );
        assert_eq!(
            s["old_importers"]["source"], "imports_table",
            "{}: {v:#}",
            f.lang
        );
        assert!(
            old_importer_paths(s).contains(caller),
            "fresh index, {}: {v:#}",
            f.lang
        );
    }
}

// A fresh index reads a dropped file's old importers by the import table's name-only
// rule, the one `import_use` mirrors: an import of a sibling class from the same Java
// package, or of a submodule of a removed Python package, does not import the old file.
// (An incremental update re-resolves those importers by a wider rule; that rule must
// not leak into the old-importer lookup.) This guards lead decision 4 on
// `resolve::ImporterRule`, not an oracle divergence: `detect_changes`' old importers are
// read at query time and are not in the index digest `index_fidelity` compares, so no
// oracle sequence can express it, and it lives with the other `detect_changes` tests.
#[test]
fn a_fresh_index_move_does_not_count_importers_of_a_sibling_module_as_old_importers() {
    // Java: Calc moves out of package demo; Main imports demo.Util only
    let main_java = "package main;\n\nimport demo.Util;\n\npublic class Main {\n  public static int go() {\n    return Util.one();\n  }\n}\n";
    let r = repo(&files(&[
        (
            "src/demo/Calc.java",
            "package demo;\n\npublic class Calc {\n  /** Adds. */\n  public static int add(int a, int b) {\n    return a + b;\n  }\n}\n",
        ),
        (
            "src/demo/App.java",
            "package demo;\n\npublic class App {\n  public static int run() {\n    return Calc.add(1, 2);\n  }\n}\n",
        ),
        ("src/demo/Util.java", JAVA_UTIL),
        ("src/main/Main.java", main_java),
    ]));
    build(r.path());
    let text = fs::read_to_string(r.path().join("src/demo/Calc.java")).unwrap();
    fs::remove_file(r.path().join("src/demo/Calc.java")).unwrap();
    write(r.path(), "src/demo2/Calc.java", &text);
    let v = changes(r.path(), &["--scope=all"]);
    let s = changed_symbol(&v, "Calc.add");
    assert!(
        !old_importer_paths(s).contains("src/main/Main.java"),
        "stale index: {v:#}"
    );
    commit(r.path(), "move Calc");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    let s = changed_symbol(&v, "Calc.add");
    assert_eq!(move_verdict(s), (Some("moved"), "unknown", true), "{v:#}");
    let listed = s["old_importers"]["paths"]
        .as_array()
        .is_some_and(|ps| ps.iter().any(|p| p == "src/main/Main.java"));
    assert!(!listed, "fresh index: {v:#}");
    assert_eq!(v["contract_breaks"], 0, "{v:#}");

    // Python: greet moves out of a removed `pkg/__init__.py`; app imports `pkg.svc`
    let r = repo(&files(&[
        (
            "pkg/__init__.py",
            "def greet(name):\n    return 'hi ' + name\n",
        ),
        ("pkg/svc.py", "def other():\n    return 2\n"),
        (
            "app.py",
            "from pkg.svc import other\n\n\ndef main():\n    return other()\n",
        ),
    ]));
    fs::remove_file(r.path().join("pkg/__init__.py")).unwrap();
    write(
        r.path(),
        "util.py",
        "def greet(name):\n    return 'hi ' + name\n",
    );
    commit(r.path(), "move greet");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    let s = changed_symbol(&v, "greet");
    assert_eq!(s["old_importers"]["source"], "imports_table", "{v:#}");
    assert!(
        !old_importer_paths(s).contains("app.py"),
        "fresh index: {v:#}"
    );
    assert_eq!(move_verdict(s), (Some("moved"), "false", false), "{v:#}");
}

/// The contract_break_unknown cause of `greet` in `v` (empty when it has none).
fn greet_cause(v: &Value) -> String {
    changed_symbol(v, "greet")["contract_break_unknown"]
        .as_str()
        .unwrap_or_default()
        .to_string()
}

// A TS/JS import through a path alias no module config maps, or a package outside the
// workspace, resolves to no file, so no import edge and no target key records which file
// it reaches. A moved export whose old module may be imported that way is an unknown
// break, never a silent false: by its name, or whole by a specifier ending in the old
// module's name. (An alias a tsconfig maps resolves since G-TSMOD: see
// a_move_whose_old_module_is_imported_through_a_mapped_alias_is_a_break.)
#[test]
fn a_move_whose_old_module_is_imported_through_a_path_alias_is_an_unknown_break() {
    let alias_app =
        "import { greet } from '@/svc';\nexport function main(): string { return greet('x'); }\n";
    let r = repo(&files(&[
        ("src/svc.ts", SVC_TWO),
        ("src/util.ts", UTIL),
        ("src/app.ts", alias_app),
    ]));
    build(r.path());
    write(r.path(), "src/svc.ts", SVC_LEFT);
    write(r.path(), "src/util.ts", UTIL_WITH_GREET);
    let v = changes(r.path(), &["--scope=all"]);
    let greet = changed_symbol(&v, "greet");
    assert_eq!(
        move_verdict(greet),
        (Some("moved"), "unknown", true),
        "{v:#}"
    );
    assert!(greet_cause(&v).contains("src/app.ts"), "{v:#}");
    assert_eq!(v["contract_breaks_unknown"], 1, "{v:#}");

    // in the diff, imported whole through the alias: its new side tells
    write(
        r.path(),
        "src/app.ts",
        "import * as svc from '@/svc';\nexport function main(): string { return svc.greet('xy'); }\n",
    );
    let v = changes(r.path(), &["--scope=all"]);
    assert_eq!(
        move_verdict(changed_symbol(&v, "greet")),
        (Some("moved"), "unknown", true),
        "{v:#}"
    );
    assert!(greet_cause(&v).contains("src/app.ts"), "{v:#}");

    // updated to the new place through the alias, and a package import of another
    // name: nothing may reach the old place
    write(
        r.path(),
        "src/app.ts",
        "import { greet } from '@/util';\nimport { other } from 'left-pad';\nexport function main(): string { return greet('xyz') + other; }\n",
    );
    let v = changes(r.path(), &["--scope=all"]);
    assert_eq!(
        move_verdict(changed_symbol(&v, "greet")),
        (Some("moved"), "false", false),
        "{v:#}"
    );

    // a fresh index: the old node is gone, and the import table holds the alias row
    let r = repo(&files(&[
        ("src/svc.ts", SVC_TWO),
        ("src/util.ts", UTIL),
        ("src/app.ts", alias_app),
    ]));
    write(r.path(), "src/svc.ts", SVC_LEFT);
    write(r.path(), "src/util.ts", UTIL_WITH_GREET);
    commit(r.path(), "move greet");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    assert_eq!(
        move_verdict(changed_symbol(&v, "greet")),
        (Some("moved"), "unknown", true),
        "{v:#}"
    );
    assert!(greet_cause(&v).contains("src/app.ts"), "{v:#}");
}

// An alias a tsconfig maps (G-TSMOD) resolves to the old file, so the import table
// names its importer: a moved export is a definite break, the importer listed, and
// nothing is left unknown.
#[test]
fn a_move_whose_old_module_is_imported_through_a_mapped_alias_is_a_break() {
    let r = repo(&files(&[
        ("src/svc.ts", SVC_TWO),
        ("src/util.ts", UTIL),
        (
            "src/app.ts",
            "import { greet } from '@/svc';\nexport function main(): string { return greet('x'); }\n",
        ),
        (
            "tsconfig.json",
            "{\"compilerOptions\": {\"paths\": {\"@/*\": [\"src/*\"]}}}\n",
        ),
    ]));
    build(r.path());
    write(r.path(), "src/svc.ts", SVC_LEFT);
    write(r.path(), "src/util.ts", UTIL_WITH_GREET);
    let v = changes(r.path(), &["--scope=all"]);
    let greet = changed_symbol(&v, "greet");
    assert_eq!(move_verdict(greet), (Some("moved"), "true", false), "{v:#}");
    assert!(old_importer_paths(greet).contains("src/app.ts"), "{v:#}");
    assert!(
        greet
            .get("contract_break_unknown")
            .is_none_or(Value::is_null),
        "{v:#}"
    );
    assert_eq!(
        v["contract_breaks_unknown"].as_u64().unwrap_or(0),
        0,
        "{v:#}"
    );
}

// The old file still re-exports the moved symbol from its new place, so its importers
// still find it there: no break, the importers listed.
#[test]
fn a_move_the_old_file_re_exports_from_the_new_place_breaks_nothing() {
    let r = repo(&files(&[
        ("src/svc.ts", SVC_TWO),
        ("src/util.ts", UTIL),
        ("src/app.ts", APP),
    ]));
    build(r.path());
    write(
        r.path(),
        "src/svc.ts",
        &format!("export {{ greet }} from './util';\n{SVC_LEFT}"),
    );
    write(r.path(), "src/util.ts", UTIL_WITH_GREET);
    let v = changes(r.path(), &["--scope=all"]);
    let greet = changed_symbol(&v, "greet");
    assert_eq!(
        move_verdict(greet),
        (Some("moved"), "false", false),
        "{v:#}"
    );
    assert_eq!(
        old_importer_paths(greet),
        ["src/app.ts".to_string()].into(),
        "{v:#}"
    );
    assert_eq!(v["contract_breaks"], 0, "{v:#}");

    // re-exported under another name: the old name is gone
    write(
        r.path(),
        "src/svc.ts",
        &format!("export {{ greet as hello }} from './util';\n{SVC_LEFT}"),
    );
    let v = changes(r.path(), &["--scope=all"]);
    assert_eq!(
        move_verdict(changed_symbol(&v, "greet")),
        (Some("moved"), "true", false),
        "{v:#}"
    );

    // Python: a module's imported names are its attributes
    let r = repo(&files(&[
        ("pkg/__init__.py", ""),
        (
            "pkg/svc.py",
            "def greet(name):\n    return \"hi \" + name\n\n\ndef other():\n    return 2\n",
        ),
        ("pkg/util.py", "def helper():\n    return 1\n"),
        (
            "app.py",
            "from pkg.svc import greet\n\n\ndef main():\n    return greet(\"x\")\n",
        ),
    ]));
    build(r.path());
    write(
        r.path(),
        "pkg/svc.py",
        "from .util import greet\n\n\ndef other():\n    return 2\n",
    );
    write(
        r.path(),
        "pkg/util.py",
        "def helper():\n    return 1\n\n\ndef greet(name):\n    return \"hi \" + name\n",
    );
    let v = changes(r.path(), &["--scope=all"]);
    let greet = changed_symbol(&v, "greet");
    assert_eq!(
        move_verdict(greet),
        (Some("moved"), "false", false),
        "{v:#}"
    );
    assert!(old_importer_paths(greet).contains("app.py"), "{v:#}");
}

// A file of the diff that star-imports the old module and still calls the moved symbol
// breaks: a module wildcard (`from pkg.svc import *`) names the module, not only its
// package directory.
#[test]
fn a_file_of_the_diff_star_importing_the_old_module_breaks() {
    let r = repo(&files(&[
        ("pkg/__init__.py", ""),
        (
            "pkg/svc.py",
            "def greet(name):\n    return \"hi \" + name\n\n\ndef other():\n    return 2\n",
        ),
        ("pkg/util.py", "def helper():\n    return 1\n"),
        (
            "app.py",
            "from pkg.svc import *\n\n\ndef main():\n    return greet(\"x\")\n",
        ),
    ]));
    build(r.path());
    write(r.path(), "pkg/svc.py", "def other():\n    return 2\n");
    write(
        r.path(),
        "pkg/util.py",
        "def helper():\n    return 1\n\n\ndef greet(name):\n    return \"hi \" + name\n",
    );
    write(
        r.path(),
        "app.py",
        "from pkg.svc import *\n\n\ndef main():\n    return greet(\"x\") + \"!\"\n",
    );
    let v = changes(r.path(), &["--scope=all"]);
    let greet = changed_symbol(&v, "greet");
    assert_eq!(move_verdict(greet), (Some("moved"), "true", false), "{v:#}");
    assert_eq!(
        old_importer_paths(greet),
        ["app.py".to_string()].into(),
        "{v:#}"
    );
}

// A Go file of the old package that is in the diff but whose new side was not parsed
// (here, over the size cap) may still use the moved symbol without an import: an
// unknown break, as for a peer outside the diff.
#[test]
fn an_unparsed_peer_in_the_diff_makes_a_go_package_move_unknown() {
    let double = "package calc\n\nfunc Double(a int) int {\n\treturn Add(a, a)\n}\n";
    let r = repo(&files(&[
        ("go.mod", "module example.com/m\n\ngo 1.22\n"),
        (".xmustard.json", "{\"index\": {\"max_file_size\": 200}}\n"),
        (
            "calc/a.go",
            "package calc\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n",
        ),
        ("calc/c.go", double),
    ]));
    fs::remove_file(r.path().join("calc/a.go")).unwrap();
    write(
        r.path(),
        "other/b.go",
        "package other\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n",
    );
    write(
        r.path(),
        "calc/c.go",
        &format!("{double}\n// {}\n", "padding ".repeat(30)),
    );
    commit(r.path(), "move Add");
    build(r.path());
    let v = changes(r.path(), &["--scope=commit"]);
    let c = v["changed_files"]
        .as_array()
        .unwrap()
        .iter()
        .find(|f| f["path"] == "calc/c.go")
        .unwrap_or_else(|| panic!("{v:#}"));
    assert_eq!(c["unparsed"], "unreadable_or_oversized", "{v:#}");
    let add = changed_symbol(&v, "Add");
    assert_eq!(move_verdict(add), (Some("moved"), "unknown", true), "{v:#}");
    assert!(
        add["contract_break_unknown"]
            .as_str()
            .unwrap()
            .contains("without an import"),
        "{v:#}"
    );
}

// A changed file whose name is not UTF-8 (the symbol diff prints names raw) is counted
// and makes the answer partial; its hunks never land on the file listed before it.
#[cfg(target_os = "linux")]
#[test]
fn a_changed_file_whose_name_is_not_utf8_is_counted_and_partial() {
    use std::os::unix::ffi::OsStrExt;
    let two = |a: u32, b: u32| {
        format!(
            "export function alpha(): number {{\n  return {a};\n}}\n\nexport function beta(): number {{ return {b}; }}\n"
        )
    };
    let first = two(1, 2);
    let r = repo(&files(&[("a.ts", first.as_str())]));
    let raw = r.path().join(std::ffi::OsStr::from_bytes(b"z\xff.ts"));
    fs::write(&raw, "1\n2\n3\n4\n5\n").unwrap();
    commit(r.path(), "raw name");
    build(r.path());
    write(r.path(), "a.ts", &two(10, 2));
    fs::write(&raw, "1\n2\n3\n4\nfive\n").unwrap();
    commit(r.path(), "edit line 2 of a.ts and line 5 of the raw name");
    let v = changes(r.path(), &["--scope=commit"]);
    let names: BTreeSet<String> = changed(&v).into_iter().map(|c| c.0).collect();
    assert_eq!(names, ["alpha".to_string()].into(), "{v:#}");
    assert_eq!(v["changed_files_total"], 2, "{v:#}");
    assert_eq!(v["partial"], true, "{v:#}");
}

/// A repository configuration that changes what `git diff` prints.
fn make_hostile(root: &Path) {
    fs::write(root.join(".git/order"), "src/svc.ts\n").unwrap();
    fs::write(root.join(".git/info/attributes"), "*.ts diff=boom\n").unwrap();
    for (k, v) in [
        ("diff.noprefix", "true"),
        ("diff.mnemonicPrefix", "true"),
        ("diff.algorithm", "histogram"),
        ("diff.indentHeuristic", "false"),
        ("diff.context", "10"),
        ("diff.interHunkContext", "20"),
        ("diff.renames", "copies"),
        ("diff.relative", "true"),
        ("diff.external", "false"),
        ("diff.boom.textconv", "false"),
        ("diff.suppressBlankEmpty", "true"),
        ("color.ui", "always"),
        ("color.diff", "always"),
        ("core.quotePath", "true"),
        ("core.bigFileThreshold", "1"),
        ("diff.orderFile", root.join(".git/order").to_str().unwrap()),
    ] {
        git(root, &["config", k, v]);
    }
}

// PAR-IMP-06 / WS-64: the same changed files and symbols under a repository config and
// an environment that each change what `git diff` prints.
#[test]
fn pinned_git_flags_parse_files_under_a_hostile_git_config() {
    let r = changes_fixture();
    edit_without_reindexing(r.path());
    // a non-ASCII name, quoted by core.quotePath=true
    write(
        r.path(),
        "src/grüße.ts",
        "export function gruss(): number { return 6; }\n",
    );
    let clean = changes(r.path(), &["--scope=all"]);
    make_hostile(r.path());
    let root = r.path().to_str().unwrap().to_string();
    let out = Command::new(BIN)
        .args(["symbolgraph", "changes", "--scope=all", root.as_str(), "ws"])
        .env("GIT_DIR", "/nonexistent/elsewhere")
        .env("GIT_EXTERNAL_DIFF", "false")
        .env("GIT_DIFF_OPTS", "--unified=9")
        .env("GIT_INDEX_FILE", "/nonexistent/index")
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );
    let hostile: Value = serde_json::from_slice(&out.stdout).unwrap();
    assert_eq!(changed(&hostile), changed(&clean), "{hostile:#}");
    assert!(changed(&clean).iter().any(|c| c.0 == "gruss"), "{clean:#}");
    let paths = |v: &Value| -> Vec<String> {
        v["changed_files"]
            .as_array()
            .unwrap()
            .iter()
            .map(|f| f["path"].as_str().unwrap().to_string())
            .collect()
    };
    assert_eq!(paths(&hostile), paths(&clean));
    assert!(paths(&clean).contains(&"src/grüße.ts".to_string()));
}

// The diff module never runs a repository's fsmonitor hook (other core Git reads are
// outside it, so this drives the module itself).
#[test]
fn the_diff_module_never_runs_the_fsmonitor_hook() {
    use xmustard_core::gitdiff::{self, Limits, Mode, Scope};
    let r = changes_fixture();
    edit_without_reindexing(r.path());
    let marker = TempDir::new().unwrap();
    let marker = marker.path().join("fsmonitor-ran");
    let hook = r.path().join(".git/fsmonitor.sh");
    fs::write(&hook, format!("#!/bin/sh\ntouch {}\n", marker.display())).unwrap();
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        fs::set_permissions(&hook, fs::Permissions::from_mode(0o755)).unwrap();
    }
    git(
        r.path(),
        &["config", "core.fsmonitor", hook.to_str().unwrap()],
    );
    for scope in [Scope::Unstaged, Scope::Staged, Scope::All] {
        let res = gitdiff::resolve(r.path(), scope, None, None).unwrap();
        let d = gitdiff::diff(r.path(), &res, Mode::Symbols, Limits::default()).unwrap();
        if scope != Scope::Staged {
            assert!(d.files.iter().any(|f| f.path == "src/svc.ts"), "{scope:?}");
        }
    }
    let (untracked, _) = gitdiff::untracked(r.path(), 10).unwrap();
    assert_eq!(untracked, vec!["src/fresh.ts".to_string()]);
    let blobs = gitdiff::read_objects(
        r.path(),
        &[":src/svc.ts".into(), "HEAD:nope".into()],
        1 << 20,
    )
    .unwrap();
    assert_eq!(blobs[0].as_deref(), Some(SVC.as_bytes()));
    assert!(blobs[1].is_none());
    assert!(!marker.exists(), "the repository's fsmonitor hook ran");
}

#[test]
fn a_worktree_must_be_a_checkout_of_the_same_repository() {
    let r = changes_fixture();
    let parent = TempDir::new().unwrap();
    let wt = parent.path().join("wt2");
    git(r.path(), &["worktree", "add", "-q", wt.to_str().unwrap()]);
    write(&wt, "src/svc.ts", SVC_EDITED);
    let flag = format!("--worktree={}", wt.display());
    let v = changes(r.path(), &["--scope=all", &flag]);
    assert!(changed(&v).iter().any(|c| c.0 == "greet" && c.2), "{v:#}");
    assert!(v["notes"].to_string().contains("worktree"));

    let other = repo(&files(&[("x.ts", "export function x() {}\n")]));
    let root = r.path().to_str().unwrap();
    for bad in [other.path().to_path_buf(), parent.path().join("missing")] {
        let flag = format!("--worktree={}", bad.display());
        let out = run(&["symbolgraph", "changes", "--scope=all", &flag, root, "ws"]);
        assert_eq!(
            out.status.code(),
            Some(2),
            "{} must be refused",
            bad.display()
        );
    }
}

// The root's place in the other checkout must stay inside it: a symlink committed on
// that checkout's branch cannot move the diff and its reads into another repository.
#[cfg(unix)]
#[test]
fn a_worktree_whose_root_directory_links_out_of_it_is_refused() {
    let r = repo(&files(&[("sub/a.ts", "export function a() {}\n")]));
    let elsewhere = repo(&files(&[("a.ts", "export function b() {}\n")]));
    git(r.path(), &["checkout", "-q", "-b", "away"]);
    fs::remove_dir_all(r.path().join("sub")).unwrap();
    std::os::unix::fs::symlink(elsewhere.path(), r.path().join("sub")).unwrap();
    commit(r.path(), "sub links elsewhere");
    git(r.path(), &["checkout", "-q", "-"]);
    let parent = TempDir::new().unwrap();
    let wt = parent.path().join("wt");
    git(
        r.path(),
        &["worktree", "add", "-q", wt.to_str().unwrap(), "away"],
    );
    let root = r.path().join("sub");
    let flag = format!("--worktree={}", wt.display());
    let out = run(&[
        "symbolgraph",
        "changes",
        "--scope=all",
        &flag,
        root.to_str().unwrap(),
        "ws",
    ]);
    let err = String::from_utf8_lossy(&out.stderr);
    assert_eq!(out.status.code(), Some(2), "{err}");
    assert!(err.contains("leaves the checkout"), "{err}");
}

// ---------------------------------------------------------------------------
// import cycles
// ---------------------------------------------------------------------------

fn imp(from: &str, to: &str, kind: &str) -> String {
    match kind {
        "value" => format!("import {{ v_{to} }} from './{to}';\n"),
        "type" => format!("import type {{ T_{to} }} from './{to}';\n"),
        "dynamic" => format!("export async function load_{to}() {{ return import('./{to}'); }}\n"),
        "lazy" => format!("export function req_{to}() {{ return require('./{to}'); }}\n"),
        _ => unreachable!("{from}"),
    }
}

fn module(name: &str, imports: &[(&str, &str)]) -> (String, String) {
    let mut body: String = imports.iter().map(|(to, k)| imp(name, to, k)).collect();
    body.push_str(&format!(
        "export const v_{name} = 1;\nexport type T_{name} = number;\n"
    ));
    (format!("{name}.ts"), body)
}

#[test]
fn import_cycles_count_components_and_skip_lazy_and_type_only_imports() {
    let r = repo(&[
        // a 3-cycle and a 2-cycle of value imports
        module("a", &[("b", "value")]),
        module("b", &[("c", "value")]),
        module("c", &[("a", "value")]),
        module("d", &[("e", "value")]),
        module("e", &[("d", "value")]),
        // cycles only through type-only, dynamic or in-function imports: none
        module("f", &[("g", "type")]),
        module("g", &[("f", "type")]),
        module("h", &[("i", "dynamic")]),
        module("i", &[("h", "value")]),
        module("j", &[("k", "lazy")]),
        module("k", &[("j", "value")]),
    ]);
    build(r.path());
    let cov = sg("coverage", r.path(), &[], &[]);
    let cycles = &cov["import_cycles"];
    assert_eq!(cycles["component_count"], 2, "{cov:#}");
    assert_eq!(cycles["cycle_count"], 2);
    assert_eq!(cycles["largest"], 3);
    // impact through a cyclic file lists its component with a closed representative
    let v = sg("impact", r.path(), &[], &["v_a"]);
    let comp = &v["import_cycles"][0];
    assert_eq!(comp["size"], 3, "{v:#}");
    let rep: Vec<&str> = comp["representative"]
        .as_array()
        .unwrap()
        .iter()
        .map(|p| p.as_str().unwrap())
        .collect();
    assert_eq!(rep, vec!["a.ts", "b.ts", "c.ts", "a.ts"]);
}

#[test]
fn a_cycle_blowup_keeps_the_component_count_and_one_representative() {
    // eight modules that all import each other: 16,064 elementary cycles, past the cap
    let names: Vec<String> = (0..8).map(|i| format!("m{i}")).collect();
    let list: Vec<(String, String)> = names
        .iter()
        .map(|n| {
            let others: Vec<(&str, &str)> = names
                .iter()
                .filter(|o| *o != n)
                .map(|o| (o.as_str(), "value"))
                .collect();
            module(n, &others)
        })
        .collect();
    let r = repo(&list);
    build(r.path());
    let cov = sg("coverage", r.path(), &[], &[]);
    let cycles = &cov["import_cycles"];
    assert_eq!(cycles["component_count"], 1, "{cov:#}");
    assert!(cycles["cycle_count"].is_null(), "truncated: {cov:#}");
    assert_eq!(cycles["largest"], 8);
    let v = sg("impact", r.path(), &[], &["v_m0"]);
    let rep = v["import_cycles"][0]["representative"].as_array().unwrap();
    assert_eq!(rep.first(), rep.last(), "a closed cycle: {v:#}");
    assert_eq!(
        rep.len(),
        3,
        "the shortest cycle through m0 is m0 -> m1 -> m0"
    );
}

#[test]
fn impact_lists_cycles_past_the_listed_files_and_components() {
    // a ring of 22 modules: the component lists 20 files, and the 21st still sees it
    let names: Vec<String> = (0..22).map(|i| format!("m{i:02}")).collect();
    let mut list: Vec<(String, String)> = names
        .iter()
        .enumerate()
        .map(|(i, n)| module(n, &[(names[(i + 1) % names.len()].as_str(), "value")]))
        .collect();
    // then 21 two-file cycles: 22 components in all, the last past the 20 listed
    for i in 0..21 {
        let (a, b) = (format!("p{i:02}a"), format!("p{i:02}b"));
        list.push(module(&a, &[(b.as_str(), "value")]));
        list.push(module(&b, &[(a.as_str(), "value")]));
    }
    let r = repo(&list);
    build(r.path());
    let cov = sg("coverage", r.path(), &[], &[]);
    assert_eq!(cov["import_cycles"]["component_count"], 22, "{cov:#}");
    let last = sg("impact", r.path(), &[], &["v_p20a"]);
    assert_eq!(last["import_cycles"][0]["size"], 2, "{last:#}");
    let v = sg("impact", r.path(), &[], &["v_m20"]);
    let comp = &v["import_cycles"][0];
    assert_eq!(comp["size"], 22, "{v:#}");
    assert_eq!(comp["files"].as_array().unwrap().len(), 20);
    assert_eq!(comp["files_truncated"], true);
    assert!(
        !comp["files"].to_string().contains("m20.ts"),
        "the target's file is past the listed ones"
    );
}

// --- Python initialization cycles (G-PYIMPORT) ----------------------------------

/// `a.py` importing `b` as `a_imports` writes it, and `b.py` importing `a` at module level.
fn py_cycle(a_imports: &str) -> TempDir {
    let r = repo(&files(&[
        ("a.py", &format!("{a_imports}\n\ndef fa():\n    return 1\n")),
        ("b.py", "from a import fa\n\n\ndef fb():\n    return fa()\n"),
    ]));
    build(r.path());
    r
}

/// The import-cycle report of `root`'s index, read through the library.
fn cycle_report(root: &Path) -> xmustard_core::index::cycles::CycleReport {
    let opened = xmustard_core::index::reader::open(root).expect("an index");
    opened.snapshot.cycles().expect("a cycle report").clone()
}

#[test]
fn python_module_level_imports_form_an_initialization_risk_component() {
    let r = py_cycle("import os\nimport b");
    let cov = sg("coverage", r.path(), &[], &[]);
    let cycles = &cov["import_cycles"];
    assert_eq!(cycles["component_count"], 1, "{cov:#}");
    assert_eq!(cycles["initialization_risk"], 1, "{cov:#}");
    assert_eq!(cycles["largest"], 2);
    let v = sg("impact", r.path(), &[], &["fa"]);
    let comp = &v["import_cycles"][0];
    assert_eq!(comp["label"], "initialization_risk", "{v:#}");
    assert_eq!(
        comp["representative"],
        serde_json::json!(["a.py", "b.py", "a.py"])
    );
    // the import behind each step, with its line
    assert_eq!(
        comp["imports"],
        serde_json::json!([
            {"path": "a.py", "line": 2, "module": "b"},
            {"path": "b.py", "line": 1, "module": "a"},
        ]),
        "{v:#}"
    );
}

#[test]
fn python_imports_inside_a_function_or_under_type_checking_break_the_cycle() {
    for (a_imports, reason) in [
        ("def early():\n    import b\n    return b", "lazy-import"),
        (
            "from typing import TYPE_CHECKING\nif TYPE_CHECKING:\n    import b",
            "type-import",
        ),
        (
            "import typing as t\nif t.TYPE_CHECKING:\n    from b import fb",
            "type-import",
        ),
    ] {
        let r = py_cycle(a_imports);
        let cov = sg("coverage", r.path(), &[], &[]);
        assert_eq!(
            cov["import_cycles"]["component_count"], 0,
            "{a_imports:?}: {cov:#}"
        );
        let v = sg("impact", r.path(), &[], &["fa"]);
        assert!(v.get("import_cycles").is_none(), "{a_imports:?}: {v:#}");
        // the edge is still there, left out of the check by its reason and counted
        let report = cycle_report(r.path());
        assert_eq!(
            report.excluded.get(reason),
            Some(&1),
            "{a_imports:?}: {:?}",
            report.excluded
        );
        // and ground's coverage block says so, beside the count it did not raise
        assert_eq!(
            cov["import_cycles"]["excluded"][reason], 1,
            "{a_imports:?}: {cov:#}"
        );
        assert_eq!(report.edges, 1, "only b -> a forces: {a_imports:?}");
    }
}

#[test]
fn python_rebound_type_checking_alias_and_a_later_module_level_import_still_cycle() {
    for (a_imports, line) in [
        // `t` is rebound: `t.TYPE_CHECKING` is no longer the constant
        (
            "import typing as t\nt = object()\nif t.TYPE_CHECKING:\n    import b",
            4,
        ),
        // the module-level import binds the same edge as the earlier lazy one, and wins
        ("def early():\n    import b\n    return b\n\n\nimport b", 6),
    ] {
        let r = py_cycle(a_imports);
        let v = sg("impact", r.path(), &[], &["fa"]);
        let comp = &v["import_cycles"][0];
        assert_eq!(comp["label"], "initialization_risk", "{a_imports:?}: {v:#}");
        assert_eq!(comp["imports"][0]["line"], line, "{a_imports:?}: {v:#}");
    }
}

#[test]
fn python_import_lines_name_the_row_that_imports_the_next_file() {
    // rows sharing the edge's module (`from . import c` before `from . import b`, or
    // `from pkg import helper` before `from pkg import b`) are not the import of `b`
    for (init, a_imports, line) in [
        ("", "from . import c\nfrom . import d\nfrom . import b", 3),
        (
            "def helper():\n    return 1\n",
            "from pkg import helper\nfrom pkg import b",
            2,
        ),
    ] {
        let module = if init.is_empty() { "." } else { "pkg" };
        let r = repo(&files(&[
            ("pkg/__init__.py", init),
            ("pkg/c.py", "X = 1\n"),
            ("pkg/d.py", "Y = 1\n"),
            (
                "pkg/a.py",
                &format!("{a_imports}\n\n\ndef fa():\n    return b.fb()\n"),
            ),
            (
                "pkg/b.py",
                &format!("from {module} import a\n\n\ndef fb():\n    return 1\n"),
            ),
        ]));
        build(r.path());
        let v = sg("impact", r.path(), &[], &["fa"]);
        let comp = &v["import_cycles"][0];
        assert_eq!(
            comp["representative"],
            serde_json::json!(["pkg/a.py", "pkg/b.py", "pkg/a.py"]),
            "{a_imports:?}: {v:#}"
        );
        assert_eq!(
            comp["imports"],
            serde_json::json!([
                {"path": "pkg/a.py", "line": line, "module": module},
                {"path": "pkg/b.py", "line": 1, "module": module},
            ]),
            "{a_imports:?}: {v:#}"
        );
    }
}

#[test]
fn python_import_lines_of_a_snapshot_whose_store_moved_are_marked_unavailable() {
    let r = py_cycle("import b");
    let opened = xmustard_core::index::reader::open(r.path()).expect("an index");
    let fresh = xmustard_core::index::cycles::compute(&*opened.snapshot).unwrap();
    assert!(!fresh.all[0].lines_unavailable);
    assert_eq!(fresh.all[0].imports[0].line, Some(1));
    // the store moves to the next generation under the open snapshot
    write(r.path(), "c.py", "Z = 1\n");
    commit(r.path(), "c");
    build_without_flows(r.path());
    let stale = xmustard_core::index::cycles::compute(&*opened.snapshot).unwrap();
    let comp = &stale.all[0];
    assert_eq!(comp.label, Some("initialization_risk"));
    assert!(comp.lines_unavailable, "{comp:?}");
    assert!(comp.imports.iter().all(|s| s.line.is_none()), "{comp:?}");
    let json = serde_json::to_value(comp).unwrap();
    assert_eq!(json["lines_unavailable"], true, "{json:#}");
    assert_eq!(json["imports"][0], serde_json::json!({"path": "a.py"}));
}

#[test]
fn python_indented_imports_of_a_lexically_read_file_do_not_force() {
    // past the 64 KiB parse bound the file is read lexically, which cannot tell a function
    // body from a module-level `try:`; its indented import is left out, an unindented one
    // still forces
    let pad = "# padding to push the file past the parse bound\n".repeat(1600);
    for (tail, components) in [
        ("def early():\n    import b\n    return b\n", 0),
        ("import b\n", 1),
    ] {
        let a = format!("import os\n{pad}{tail}\n\ndef fa():\n    return 1\n");
        assert!(a.len() > 64 << 10);
        let r = repo(&files(&[
            ("a.py", &a),
            ("b.py", "import a\n\n\ndef fb():\n    return a.fa()\n"),
        ]));
        build(r.path());
        let cov = sg("coverage", r.path(), &[], &[]);
        assert_eq!(
            cov["import_cycles"]["component_count"], components,
            "{tail:?}: {cov:#}"
        );
        let report = cycle_report(r.path());
        let indented = report.excluded.get("indented-import").copied();
        assert_eq!(
            indented,
            (components == 0).then_some(1),
            "{tail:?}: {:?}",
            report.excluded
        );
        // the client shape carries the same count: ground's coverage block
        let shown = cov["import_cycles"]["excluded"]["indented-import"].as_u64();
        assert_eq!(shown, indented.map(|n| n as u64), "{tail:?}: {cov:#}");
    }
}

#[test]
fn a_top_level_require_after_an_in_function_one_still_forms_a_cycle() {
    // both rows bind one IMPORTS edge a.js -> b.js; the top-level one forces, whichever
    // comes first (the rule G-PYIMPORT added for every language)
    let r = repo(&files(&[
        (
            "a.js",
            "function reqB() { return require('./b'); }\nconst b = require('./b');\nmodule.exports = { reqB, b };\n",
        ),
        (
            "b.js",
            "const a = require('./a');\nmodule.exports = { a };\n",
        ),
    ]));
    build(r.path());
    let cov = sg("coverage", r.path(), &[], &[]);
    assert_eq!(cov["import_cycles"]["component_count"], 1, "{cov:#}");
    assert!(
        cov["import_cycles"].get("initialization_risk").is_none(),
        "{cov:#}"
    );
}

// --- execution flows in impact (C-FLOWS) --------------------------------------

/// `n` entry points, each a three-step chain `EntryX -> StepX1 -> StepX2 -> Shared`, so each
/// is one flow through `Shared` and `Shared` has `n` direct callers in one module.
fn flows_fixture(n: usize) -> TempDir {
    let r = flows_fixture_unbuilt(n);
    flow_index(r.path(), &[]);
    r
}

/// [`flows_fixture`] indexed, with no flow index stored yet.
fn flows_fixture_unbuilt(n: usize) -> TempDir {
    flows_fixture_unbuilt_with(n, "")
}

/// [`flows_fixture_unbuilt`] with `extra` Go source appended to the same file.
fn flows_fixture_unbuilt_with(n: usize, extra: &str) -> TempDir {
    let mut src = String::from("package pkg\n\n");
    for i in 0..n {
        let x = (b'A' + i as u8) as char;
        src.push_str(&format!(
            "func Entry{x}() {{ Step{x}1() }}\nfunc Step{x}1() {{ Step{x}2() }}\nfunc Step{x}2() {{ Shared() }}\n"
        ));
    }
    src.push_str("func Shared() {}\n");
    src.push_str(extra);
    let r = repo(&files(&[
        ("go.mod", "module example\n\ngo 1.21\n"),
        ("pkg/flows.go", &src),
    ]));
    build_without_flows(r.path());
    r
}

fn flow_labels(v: &Value) -> Vec<String> {
    v["affected_flows"]
        .as_array()
        .unwrap_or_else(|| panic!("affected_flows is a list: {v:#}"))
        .iter()
        .map(|f| f["label"].as_str().unwrap().to_string())
        .collect()
}

/// Three flows through a symbol with three direct callers in one module: every other
/// threshold reads LOW, so HIGH is the flow rule's, and the note names the flows.
#[test]
fn three_affected_flows_raise_the_risk_to_high_and_the_note_names_them() {
    let r = flows_fixture(3);
    let v = sg("impact", r.path(), &[], &["Shared"]);
    assert_eq!(v["counts"]["direct"], 3, "{v:#}");
    assert_eq!(v["counts"]["modules"], 1, "{v:#}");
    assert!(v["counts"]["total"].as_u64().unwrap() < 30, "{v:#}");
    assert_eq!(v["affected_flows_total"], 3, "{v:#}");
    let labels = flow_labels(&v);
    assert_eq!(
        labels.iter().map(String::as_str).collect::<BTreeSet<_>>(),
        BTreeSet::from(["EntryA", "EntryB", "EntryC"]),
        "{v:#}"
    );
    // All three are touched at depth 0, so the order is cross before intra, then label.
    let key = |f: &Value| {
        (
            f["class"].as_str() != Some("cross"),
            f["label"].as_str().unwrap().to_string(),
        )
    };
    let listed = v["affected_flows"].as_array().unwrap();
    let mut sorted = listed.clone();
    sorted.sort_by_key(key);
    assert_eq!(listed, &sorted, "{v:#}");
    for f in listed {
        // Shared itself is a step of each: touched at depth 0, with its three callers
        // and the entry, four members in all.
        assert_eq!(f["first_touch_depth"], 0, "{f:#}");
        assert_eq!(f["touched_steps"], 4, "{f:#}");
        assert_eq!(f["entry"]["path"], "pkg/flows.go", "{f:#}");
        assert_eq!(f["entry"]["name"], f["label"], "{f:#}");
    }
    assert_eq!(v["risk"], "HIGH", "{v:#}");
    let note = v["risk_note"].as_str().unwrap_or_else(|| panic!("{v:#}"));
    assert!(
        note.starts_with("HIGH from 3 affected execution flows")
            && note.contains(&labels.join(", ")),
        "{note}"
    );
    assert_eq!(v["epistemic"]["completeness"], "exact", "{v:#}");
    // No bound bit in this build, so the count is not marked as a lower bound.
    assert!(
        v["epistemic"]["causes"]
            .as_object()
            .is_none_or(|c| c.keys().all(|k| !k.starts_with("flows_truncated"))),
        "{v:#}"
    );
    // A flow's entry shaped the answer, so its file is part of the freshness input.
    assert_eq!(v["freshness"]["status"], "current", "{v:#}");
}

/// `n` flows through `Shared`, each entry in its own file (`pkg/entry_<letter>.go`), the
/// steps and `Shared` in `pkg/steps.go`.
fn entries_in_their_own_files(n: u8) -> Vec<(String, String)> {
    let mut list = vec![(
        "go.mod".to_string(),
        "module example\n\ngo 1.21\n".to_string(),
    )];
    let mut steps = String::from("package pkg\n\n");
    for i in 0..n {
        let x = (b'A' + i) as char;
        list.push((
            format!("pkg/entry_{x}.go"),
            format!("package pkg\n\nfunc Entry{x}() {{ Step{x}1() }}\n"),
        ));
        steps.push_str(&format!(
            "func Step{x}1() {{ Step{x}2() }}\nfunc Step{x}2() {{ Shared() }}\n"
        ));
    }
    steps.push_str("func Shared() {}\n");
    list.push(("pkg/steps.go".to_string(), steps));
    list
}

/// The paths a later edit marks dirty in `v`'s freshness.
fn dirty_paths(v: &Value) -> Vec<String> {
    v["freshness"]["dirty_paths_touching_result"]
        .as_array()
        .unwrap_or_else(|| panic!("{v:#}"))
        .iter()
        .map(|p| p.as_str().unwrap().to_string())
        .collect()
}

/// scope= takes the same freshness input for its flows as symbol= does: every affected
/// flow's entry, listed or past the cut, shaped the flow risk of `affected`, so an edit to
/// the entry of a flow the answer counted but did not list marks it stale, though that
/// file is not in the diff. Here the commit changes `Shared` only.
#[test]
fn an_unlisted_affected_flows_entry_file_is_part_of_the_changes_freshness_input() {
    let r = repo(&entries_in_their_own_files(12));
    let steps = fs::read_to_string(r.path().join("pkg/steps.go")).unwrap();
    write(
        r.path(),
        "pkg/steps.go",
        &steps.replace("func Shared() {}", "func Shared() { _ = 1 }"),
    );
    commit(r.path(), "change Shared");
    build_without_flows(r.path());
    let built = flow_index(r.path(), &[]);
    assert_eq!(built["outcome"], "built", "{built:#}");
    let v = changes(r.path(), &["--scope=commit"]);
    let affected = &v["affected"];
    assert_eq!(affected["affected_flows_total"], 12, "{v:#}");
    let listed: BTreeSet<String> = affected["affected_flows"]
        .as_array()
        .unwrap_or_else(|| panic!("{v:#}"))
        .iter()
        .map(|f| f["entry"]["path"].as_str().unwrap().to_string())
        .collect();
    assert_eq!(listed.len(), 10, "the list stops at the cut: {v:#}");
    assert_eq!(v["freshness"]["status"], "current", "{v:#}");
    let unlisted = (0..12u8)
        .map(|i| format!("pkg/entry_{}.go", (b'A' + i) as char))
        .find(|p| !listed.contains(p))
        .expect("two entries are past the cut");
    write(
        r.path(),
        &unlisted,
        &format!(
            "{}// edited\n",
            fs::read_to_string(r.path().join(&unlisted)).unwrap()
        ),
    );
    let after = changes(r.path(), &["--scope=commit"]);
    assert!(
        dirty_paths(&after).contains(&unlisted),
        "the unlisted flow's entry {unlisted} shaped the risk, so its edit is named: {after:#}"
    );
}

/// Every affected flow counts toward the flow risk thresholds, listed or past the
/// `MAX_AFFECTED_FLOWS` cut, so every one's entry file is part of the freshness input: an
/// edit to the entry of a flow the answer counted but did not list marks it stale. Twelve
/// flows through `Shared`, each entry in its own file; a walk one call deep never reaches
/// the entries, so only the flows can put their files in the input.
#[test]
fn an_unlisted_affected_flows_entry_file_is_part_of_the_freshness_input() {
    let r = repo(&entries_in_their_own_files(12));
    build_without_flows(r.path());
    let built = flow_index(r.path(), &[]);
    assert_eq!(built["outcome"], "built", "{built:#}");
    let impact = |r: &Path| sg("impact", r, &["--max-depth=1"], &["Shared"]);
    let v = impact(r.path());
    assert_eq!(v["affected_flows_total"], 12, "{v:#}");
    let listed: BTreeSet<String> = v["affected_flows"]
        .as_array()
        .unwrap_or_else(|| panic!("{v:#}"))
        .iter()
        .map(|f| f["entry"]["path"].as_str().unwrap().to_string())
        .collect();
    assert_eq!(listed.len(), 10, "the list stops at the cut: {v:#}");
    assert!(
        items(&v).iter().all(|(_, i)| i["path"] == "pkg/steps.go"),
        "the walk reaches no entry file: {v:#}"
    );
    assert_eq!(v["freshness"]["status"], "current", "{v:#}");
    let unlisted = (0..12u8)
        .map(|i| format!("pkg/entry_{}.go", (b'A' + i) as char))
        .find(|p| !listed.contains(p))
        .expect("two entries are past the cut");
    write(
        r.path(),
        &unlisted,
        &format!(
            "{}// edited\n",
            fs::read_to_string(r.path().join(&unlisted)).unwrap()
        ),
    );
    let after = impact(r.path());
    let dirty: Vec<&str> = after["freshness"]["dirty_paths_touching_result"]
        .as_array()
        .unwrap_or_else(|| panic!("{after:#}"))
        .iter()
        .map(|p| p.as_str().unwrap())
        .collect();
    assert!(
        dirty.contains(&unlisted.as_str()),
        "the unlisted flow's entry {unlisted} shaped the risk, so its edit is named: {after:#}"
    );
}

/// A chain twelve calls deep from `Deep`: its walk stops at the depth cap (10), so the
/// flows build reports a bound that bit.
const DEEP_CHAIN: &str = "func Deep() { Deep1() }\nfunc Deep1() { Deep2() }\n\
func Deep2() { Deep3() }\nfunc Deep3() { Deep4() }\nfunc Deep4() { Deep5() }\n\
func Deep5() { Deep6() }\nfunc Deep6() { Deep7() }\nfunc Deep7() { Deep8() }\n\
func Deep8() { Deep9() }\nfunc Deep9() { Deep10() }\nfunc Deep10() { Deep11() }\n\
func Deep11() { Deep12() }\nfunc Deep12() {}\n";

/// A bound that bit in the generation's flows build can keep a symbol out of a flow it runs
/// in, so the flows an answer counts are a lower bound: the answer names each such bound as
/// a `flows_truncated:*` cause with its count, completeness stays about the dependents, and
/// the level the flows raised reads "at least". The stored index carries the bounds, so the
/// answer is the same from the stored file as from the build.
#[test]
fn a_bound_that_shaped_the_flows_is_a_cause_and_the_flow_level_reads_at_least() {
    let r = flows_fixture_unbuilt_with(3, DEEP_CHAIN);
    let built = flow_index(r.path(), &[]);
    assert_eq!(built["outcome"], "built", "{built:#}");
    let v = sg("impact", r.path(), &[], &["Shared"]);
    assert_eq!(v["affected_flows_total"], 3, "{v:#}");
    assert_eq!(v["risk"], "HIGH", "{v:#}");
    let depth = v["epistemic"]["causes"]["flows_truncated:depth"]
        .as_u64()
        .unwrap_or_else(|| panic!("the depth cap that bit is a cause: {v:#}"));
    assert!(depth >= 1, "{v:#}");
    assert_eq!(
        v["epistemic"]["completeness"], "exact",
        "a flows bound is not a dependent bound: {v:#}"
    );
    let note = v["risk_note"].as_str().unwrap_or_else(|| panic!("{v:#}"));
    assert!(
        note.contains("at least HIGH from 3 affected execution flows")
            && note.contains("flows_truncated:depth"),
        "{note}"
    );
    // The bound is read from the stored file: a second build reuses it and the answer
    // does not change.
    let again = flow_index(r.path(), &[]);
    assert_eq!(again["reused"], true, "{again:#}");
    let w = sg("impact", r.path(), &[], &["Shared"]);
    assert_eq!(w["epistemic"]["causes"], v["epistemic"]["causes"], "{w:#}");
    assert_eq!(w["risk_note"], v["risk_note"], "{w:#}");
}

/// Five flows reach CRITICAL whatever the other thresholds read.
#[test]
fn five_affected_flows_are_critical() {
    let r = flows_fixture(5);
    let v = sg("impact", r.path(), &[], &["Shared"]);
    assert_eq!(v["affected_flows_total"], 5, "{v:#}");
    assert_eq!(v["risk"], "CRITICAL", "{v:#}");
    assert!(
        v["risk_note"]
            .as_str()
            .is_some_and(|n| n.contains("5 affected execution flows")),
        "{v:#}"
    );
}

/// An entry point has no dependents, so it stays UNKNOWN although it starts a flow; and a
/// downstream answer carries no flows and reports no flow build.
#[test]
fn an_entry_without_dependents_stays_unknown_and_downstream_lists_no_flows() {
    let r = flows_fixture(3);
    let v = sg("impact", r.path(), &[], &["EntryA"]);
    assert_eq!(v["risk"], "UNKNOWN", "no dependents: {v:#}");
    assert_eq!(flow_labels(&v), ["EntryA"], "{v:#}");
    let island = sg("impact", r.path(), &["--direction=downstream"], &["Shared"]);
    assert!(
        island["affected_flows"].is_null(),
        "flows are scored upstream: {island:#}"
    );
    assert!(
        island["epistemic"]["causes"]
            .as_object()
            .is_none_or(|c| c.keys().all(|k| !k.starts_with("flows_unavailable"))),
        "a downstream answer does not report a flow build: {island:#}"
    );
}

/// An entry point has no dependents, so its risk is UNKNOWN; while its generation's flows
/// are pending (or a build ran out) the risk note still says the flows were not counted,
/// as it does for a target with dependents, not only the machine-readable cause.
#[test]
fn an_entry_without_dependents_under_pending_flows_notes_they_were_not_counted() {
    let r = flows_fixture_unbuilt(3);
    let v = sg("impact", r.path(), &[], &["EntryA"]);
    assert_eq!(v["risk"], "UNKNOWN", "no dependents: {v:#}");
    assert!(v["affected_flows"].is_null(), "{v:#}");
    assert_eq!(
        v["epistemic"]["causes"]["flows_unavailable:pending"], 1,
        "{v:#}"
    );
    let note = v["risk_note"].as_str().unwrap_or_else(|| panic!("{v:#}"));
    assert!(
        note.starts_with("no dependents found")
            && note.contains("execution flows were not counted (flows_unavailable:pending)"),
        "{note}"
    );
}

/// A flows cause (`flows_unavailable:*`, `flows_truncated:*`) is about the affected flows
/// and the risk, never the dependents, so an answer can be exact with only flows causes
/// beside it: `completeness` alone says whether a dependent can be missing. Pinned here
/// because every other cause makes the answer a lower bound, so a client reading "a cause
/// means lower_bound" must skip the `flows_` ones (the docs resource says so too).
#[test]
fn completeness_stays_exact_beside_causes_that_are_only_about_the_flows() {
    let r = flows_fixture_unbuilt_with(3, DEEP_CHAIN);
    let pending = sg("impact", r.path(), &[], &["Shared"]);
    let built = flow_index(r.path(), &[]);
    assert_eq!(built["outcome"], "built", "{built:#}");
    let bounded = sg("impact", r.path(), &[], &["Shared"]);
    for (v, cause) in [
        (&pending, "flows_unavailable:pending"),
        (&bounded, "flows_truncated:depth"),
    ] {
        let causes = v["epistemic"]["causes"]
            .as_object()
            .unwrap_or_else(|| panic!("{v:#}"));
        assert!(causes.contains_key(cause), "{v:#}");
        assert!(
            causes.keys().all(|k| k.starts_with("flows_")),
            "only flows causes: {v:#}"
        );
        assert_eq!(v["epistemic"]["completeness"], "exact", "{v:#}");
    }
}

/// scope=: a symbol moved to another file lists the flows it runs in, read where the
/// graph has it (its old place, before the index sees the move), the same ids the
/// affected walk lists.
#[test]
fn a_moved_symbol_lists_the_flow_ids_read_at_its_old_place() {
    let r = flows_fixture(3);
    let path = r.path().join("pkg/flows.go");
    let src = fs::read_to_string(&path).unwrap();
    write(
        r.path(),
        "pkg/flows.go",
        &src.replace("func Shared() {}\n", ""),
    );
    write(
        r.path(),
        "pkg/shared.go",
        "package pkg\n\nfunc Shared() {}\n",
    );
    let v = changes(r.path(), &["--scope=all"]);
    let shared = changed_symbol(&v, "Shared");
    assert_eq!(shared["change"], "moved", "{v:#}");
    assert_eq!(shared["from_path"], "pkg/flows.go", "{v:#}");
    assert_eq!(shared["path"], "pkg/shared.go", "{v:#}");
    assert_eq!(shared["graph_match"], "from_path", "{v:#}");
    let ids: BTreeSet<u64> = shared["flows"]
        .as_array()
        .unwrap_or_else(|| panic!("a moved symbol lists its flows: {shared:#}"))
        .iter()
        .map(|i| i.as_u64().unwrap())
        .collect();
    assert_eq!(ids.len(), 3, "{shared:#}");
    assert_eq!(shared["flows_total"], 3, "{shared:#}");
    let listed: BTreeSet<u64> = v["affected"]["affected_flows"]
        .as_array()
        .unwrap_or_else(|| panic!("{v:#}"))
        .iter()
        .map(|f| f["id"].as_u64().unwrap())
        .collect();
    assert_eq!(ids, listed, "{v:#}");
}

/// The budget surface: a build that ran out answers `affected_flows: null` with its cause,
/// and the risk note says the flows were not counted. Completeness is about the dependents,
/// which the walk still found in full, so it stays exact. The outcome is stored for the
/// generation: a later build under the default budget does not retry it.
#[test]
fn a_flow_build_out_of_steps_gives_null_and_its_cause() {
    let r = flows_fixture_unbuilt(3);
    let zero = flow_index(r.path(), &["--steps=0"]);
    assert_eq!(zero["outcome"], "flows_unavailable:steps", "{zero:#}");
    assert_eq!(zero["reused"], false, "{zero:#}");
    let v = sg("impact", r.path(), &[], &["Shared"]);
    assert!(v["affected_flows"].is_null(), "{v:#}");
    assert!(v.get("affected_flows_total").is_none(), "{v:#}");
    assert_eq!(
        v["epistemic"]["causes"]["flows_unavailable:steps"], 1,
        "{v:#}"
    );
    assert_eq!(v["epistemic"]["completeness"], "exact", "{v:#}");
    // Without the flows the level is the other thresholds' own, and says it is a floor.
    assert_eq!(v["risk"], "LOW", "{v:#}");
    assert!(
        v["risk_note"]
            .as_str()
            .is_some_and(|n| n.contains("flows_unavailable:steps")),
        "{v:#}"
    );
    let again = flow_index(r.path(), &[]);
    assert_eq!(
        again["reused"], true,
        "no retry within the generation: {again:#}"
    );
    assert_eq!(again["outcome"], "flows_unavailable:steps", "{again:#}");
    // The time net reports its own cause.
    let r = flows_fixture_unbuilt(3);
    let late = flow_index(r.path(), &["--time-ms=0"]);
    assert_eq!(late["outcome"], "flows_unavailable:time", "{late:#}");
    let v = sg("impact", r.path(), &[], &["Shared"]);
    assert_eq!(
        v["epistemic"]["causes"]["flows_unavailable:time"], 1,
        "{v:#}"
    );
}

/// scope=: each changed symbol lists the ids of the flows it runs in, the same ids the
/// affected walk lists, and the flows raise the walk's risk.
#[test]
fn changed_symbols_list_their_flow_ids_and_the_walk_lists_the_flows() {
    let r = flows_fixture(3);
    let path = r.path().join("pkg/flows.go");
    let src = fs::read_to_string(&path).unwrap();
    write(
        r.path(),
        "pkg/flows.go",
        &src.replace("func Shared() {}", "func Shared() { _ = 1 }"),
    );
    let v = changes(r.path(), &["--scope=all"]);
    let shared = v["changed_symbols"]
        .as_array()
        .unwrap()
        .iter()
        .find(|s| s["name"] == "Shared")
        .unwrap_or_else(|| panic!("{v:#}"));
    let ids: BTreeSet<u64> = shared["flows"]
        .as_array()
        .unwrap_or_else(|| panic!("flows is a list: {shared:#}"))
        .iter()
        .map(|i| i.as_u64().unwrap())
        .collect();
    assert_eq!(ids.len(), 3, "{shared:#}");
    assert_eq!(shared["flows_total"], 3, "{shared:#}");
    let affected = &v["affected"];
    let listed: BTreeSet<u64> = affected["affected_flows"]
        .as_array()
        .unwrap_or_else(|| panic!("{affected:#}"))
        .iter()
        .map(|f| f["id"].as_u64().unwrap())
        .collect();
    assert_eq!(ids, listed, "{v:#}");
    assert_eq!(affected["risk"], "HIGH", "{affected:#}");
}

/// A changed symbol lists at most ten of its flows, by id, and counts them all, so a hub
/// symbol in hundreds of flows does not list hundreds of ids per changed symbol.
#[test]
fn a_changed_symbol_lists_at_most_ten_flow_ids_and_counts_them_all() {
    let r = flows_fixture(12);
    let path = r.path().join("pkg/flows.go");
    let src = fs::read_to_string(&path).unwrap();
    write(
        r.path(),
        "pkg/flows.go",
        &src.replace("func Shared() {}", "func Shared() { _ = 1 }"),
    );
    let v = changes(r.path(), &["--scope=all"]);
    let shared = v["changed_symbols"]
        .as_array()
        .unwrap()
        .iter()
        .find(|s| s["name"] == "Shared")
        .unwrap_or_else(|| panic!("{v:#}"));
    let ids: Vec<u64> = shared["flows"]
        .as_array()
        .unwrap_or_else(|| panic!("flows is a list: {shared:#}"))
        .iter()
        .map(|i| i.as_u64().unwrap())
        .collect();
    assert_eq!(shared["flows_total"], 12, "{shared:#}");
    assert_eq!(ids.len(), 10, "{shared:#}");
    assert!(ids.is_sorted(), "by id: {ids:?}");
    assert_eq!(v["affected"]["affected_flows_total"], 12, "{v:#}");
}

/// Flows are built over resolved calls only, so a target in a language without a resolver
/// has none to count: `affected_flows` is null, not an empty list that would claim no flow
/// is affected, and no flows_unavailable cause is reported because nothing ran out.
#[test]
fn a_lexical_only_target_has_null_flows_not_an_empty_list() {
    let r = repo(&files(&[
        ("lib/a.rb", "class Alpha\n  def run\n    1\n  end\nend\n"),
        (
            "lib/b.rb",
            "class Beta\n  def use\n    Alpha.new\n  end\nend\n",
        ),
    ]));
    build(r.path());
    let v = sg("impact", r.path(), &[], &["Alpha"]);
    assert_eq!(v["graph"], "lexical", "{v:#}");
    assert!(v["affected_flows"].is_null(), "{v:#}");
    assert!(v.get("affected_flows_total").is_none(), "{v:#}");
    assert!(
        v["epistemic"]["causes"]
            .as_object()
            .is_none_or(|c| c.keys().all(|k| !k.starts_with("flows_unavailable"))),
        "{v:#}"
    );
    // scope=: a changed symbol placed only by its file has no symbol node, so no flow ids.
    write(
        r.path(),
        "lib/a.rb",
        "class Alpha\n  def run\n    1 + 2\n  end\nend\n",
    );
    let c = changes(r.path(), &["--scope=all"]);
    let changed = c["changed_symbols"]
        .as_array()
        .unwrap_or_else(|| panic!("{c:#}"));
    assert!(
        changed.iter().any(|s| s["graph_match"] == "file"),
        "the fixture maps a changed symbol by its file: {c:#}"
    );
    for s in changed {
        assert!(s.get("flows").is_none(), "{s:#}");
    }
}

/// The resident service as its supervisor runs it, over stdio.
struct Serve {
    child: std::process::Child,
    stdin: std::process::ChildStdin,
    stdout: std::io::BufReader<std::process::ChildStdout>,
    next: i64,
}

impl Serve {
    fn start() -> Serve {
        let mut child = Command::new(BIN)
            .args(["serve", "--max-inflight=2", "--trim-idle-ms=0"])
            .stdin(std::process::Stdio::piped())
            .stdout(std::process::Stdio::piped())
            .stderr(std::process::Stdio::inherit())
            .spawn()
            .unwrap();
        let stdin = child.stdin.take().unwrap();
        let stdout = std::io::BufReader::new(child.stdout.take().unwrap());
        let mut s = Serve {
            child,
            stdin,
            stdout,
            next: 0,
        };
        s.call("initialize", &[]);
        s
    }

    /// One request's answer: its result, or its error object.
    fn call(&mut self, method: &str, args: &[&str]) -> Value {
        use std::io::Read;
        self.next += 1;
        let body = serde_json::json!({"jsonrpc": "2.0", "id": self.next, "method": method,
            "params": {"args": args}});
        xmustard_core::serve::write_frame(
            &mut self.stdin,
            Some(self.next),
            &[body.to_string().as_bytes()],
        )
        .unwrap();
        let header = xmustard_core::serve::read_header(&mut self.stdout).unwrap();
        let mut buf = vec![0; header.len];
        self.stdout.read_exact(&mut buf).unwrap();
        let v: Value = serde_json::from_slice(&buf).unwrap();
        assert_eq!(v["id"], self.next, "{v}");
        v.get("result")
            .cloned()
            .unwrap_or_else(|| v["error"].clone())
    }
}

impl Drop for Serve {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

fn no_flows_cause(v: &Value) -> bool {
    v["epistemic"]["causes"]
        .as_object()
        .is_none_or(|c| c.keys().all(|k| !k.starts_with("flows_unavailable")))
}

/// C-FLOWS, the production path: no query builds flows, resident or one-shot, symbol= or
/// scope=. Before the generation's flow index is stored, each answers null with the pending
/// cause (completeness stays about the dependents, and the risk note says the flows were
/// not counted). Once `index flow-index` has stored it, the resident service (whose pending
/// answer was not cached) and a one-shot process read the same index and answer the same
/// affected flows, HIGH risk and note. A second build of the generation reuses the stored
/// one.
#[test]
fn no_query_builds_flows_and_every_reader_reads_the_stored_index() {
    let r = flows_fixture_unbuilt(3);
    let root = r.path().to_str().unwrap();
    let pending = |v: &Value| {
        assert!(v["affected_flows"].is_null(), "{v:#}");
        assert_eq!(
            v["epistemic"]["causes"]["flows_unavailable:pending"], 1,
            "{v:#}"
        );
        assert_eq!(v["epistemic"]["completeness"], "exact", "{v:#}");
        assert!(
            v["risk_note"].as_str().is_some_and(
                |n| n.contains("execution flows were not counted (flows_unavailable:pending)")
            ),
            "{v:#}"
        );
    };
    let one_shot = sg("impact", r.path(), &[], &["Shared"]);
    pending(&one_shot);
    let mut s = Serve::start();
    let v = s.call("symbolgraph", &["impact", root, "ws", "Shared"]);
    pending(&v);
    let generation = v["freshness"]["snapshot_generation"].clone();
    // scope= (a one-shot `changes`) reads the same stored index, so it is pending too
    let src = fs::read_to_string(r.path().join("pkg/flows.go")).unwrap();
    write(
        r.path(),
        "pkg/flows.go",
        &src.replace("func Shared() {}", "func Shared() { _ = 1 }"),
    );
    let c = changes(r.path(), &["--scope=all"]);
    pending(&c["affected"]);

    let built = flow_index(r.path(), &[]);
    assert_eq!(built["outcome"], "built", "{built:#}");
    assert_eq!(built["reused"], false, "{built:#}");
    assert_eq!(built["flows"], 3, "{built:#}");
    assert_eq!(built["generation"], generation, "{built:#}");

    let resident = s.call("symbolgraph", &["impact", root, "ws", "Shared"]);
    let one_shot = sg("impact", r.path(), &[], &["Shared"]);
    for v in [&resident, &one_shot] {
        assert_eq!(v["risk"], "HIGH", "{v:#}");
        assert_eq!(v["affected_flows_total"], 3, "{v:#}");
        assert!(no_flows_cause(v), "{v:#}");
    }
    assert_eq!(resident["affected_flows"], one_shot["affected_flows"]);
    assert_eq!(resident["risk_note"], one_shot["risk_note"]);
    let c = changes(r.path(), &["--scope=all"]);
    assert_eq!(c["affected"]["affected_flows_total"], 3, "{c:#}");

    // one build per generation: the next run reuses the stored index
    let again = flow_index(r.path(), &[]);
    assert_eq!(again["reused"], true, "{again:#}");
    assert_eq!(again["build_steps"], built["build_steps"], "{again:#}");
}

const CX_BEFORE: &str = "package p\n\nfunc Check(a, b int) int {\n\tif a > 0 {\n\t\treturn 1\n\t}\n\treturn 0\n}\n\nfunc Grow(xs [][]int) int {\n\treturn len(xs)\n}\n\nfunc Same(a int) int {\n\treturn a\n}\n";
const CX_AFTER: &str = "package p\n\nfunc Check(a, b int) int {\n\tif a > 0 {\n\t\tif b > 0 {\n\t\t\treturn 2\n\t\t}\n\t\treturn 1\n\t}\n\treturn 0\n}\n\nfunc Grow(xs [][]int) int {\n\tn := 0\n\tfor _, row := range xs {\n\t\tfor _, v := range row {\n\t\t\tif v > 0 && v < 100 {\n\t\t\t\tif v%2 == 0 {\n\t\t\t\t\tn++\n\t\t\t\t} else if v%3 == 0 {\n\t\t\t\t\tn += 2\n\t\t\t\t} else {\n\t\t\t\t\tn--\n\t\t\t\t}\n\t\t\t}\n\t\t}\n\t}\n\tif n > 1000 || n < -1000 {\n\t\treturn 0\n\t}\n\treturn n\n}\n\nfunc Same(a int) int {\n\treturn a\n}\n\nfunc Added(a int) int {\n\tif a > 0 {\n\t\treturn a\n\t}\n\treturn 0\n}\n";

// H-COMPLEX: a modified callable carries its complexity on both sides of the diff, and
// a cognitive rise of at least 5 to at least 15 is flagged; two nested ifs raise
// Check by 2 (not flagged), the rewrite of Grow by 15 (flagged).
#[test]
fn changes_carry_complexity_deltas_and_flag_a_steep_rise() {
    let r = repo(&files(&[("p/p.go", CX_BEFORE)]));
    build(r.path());
    write(r.path(), "p/p.go", CX_AFTER);
    commit(r.path(), "nest");
    let v = changes(r.path(), &["--scope=commit"]);
    let by_name = |n: &str| -> Value {
        v["changed_symbols"]
            .as_array()
            .unwrap()
            .iter()
            .find(|s| s["name"] == n)
            .unwrap_or_else(|| panic!("{n}: {v:#}"))
            .clone()
    };
    let check = by_name("Check");
    assert_eq!(
        check["complexity"],
        serde_json::json!({
            "before": {"cyclomatic": 2, "cognitive": 1, "max_nesting": 1},
            "after": {"cyclomatic": 3, "cognitive": 3, "max_nesting": 2},
        }),
        "{check:#}"
    );
    assert!(check.get("complexity_rise").is_none(), "{check:#}");
    let grow = by_name("Grow");
    assert_eq!(
        grow["complexity"],
        serde_json::json!({
            "before": {"cyclomatic": 1, "cognitive": 0, "max_nesting": 0},
            "after": {"cyclomatic": 9, "cognitive": 15, "max_nesting": 4},
        }),
        "{grow:#}"
    );
    assert_eq!(grow["complexity_rise"], true, "{grow:#}");
    assert_eq!(v["complexity_rises"], 1, "{v:#}");
    // an added callable has no before side; an untouched one is not listed
    let added = by_name("Added");
    assert_eq!(added["change"], "added");
    assert!(added.get("complexity").is_none(), "{added:#}");
    assert!(
        v["changed_symbols"]
            .as_array()
            .unwrap()
            .iter()
            .all(|s| s["name"] != "Same"),
        "{v:#}"
    );
    // a diff without a rise omits the count
    let quiet = changes_fixture();
    edit_without_reindexing(quiet.path());
    let q = changes(quiet.path(), &["--scope=all"]);
    assert!(q.get("complexity_rises").is_none(), "{q:#}");
}

// ---- C-SEVERED.1: callers outside the diff of a removed, changed or moved export ----

/// The (path, line, caller) rows of `name`'s severed callers in `v`.
fn severed_rows(v: &Value, name: &str) -> BTreeSet<(String, u64, String)> {
    let s = changed_symbol(v, name);
    let sev = &s["severed_callers"];
    assert_eq!(sev["provenance"], "name_match", "{s:#}");
    sev["callers"]
        .as_array()
        .unwrap_or_else(|| panic!("no severed_callers: {s:#}"))
        .iter()
        .map(|c| {
            (
                c["path"].as_str().unwrap().to_string(),
                c["line"].as_u64().unwrap(),
                c["caller"].as_str().unwrap_or_default().to_string(),
            )
        })
        .collect()
}

// C-SEVERED.1 evaluation target: renaming an exported function without touching its
// caller lists the caller, with its line and containing symbol, in five languages,
// whether the index still has the old name (stale) or was rebuilt after the rename
// (fresh: the removed symbol has no graph node and no dependents any more).
#[test]
fn a_rename_lists_the_caller_outside_the_diff_as_severed_in_five_languages() {
    // (language, old name, new name, caller path, caller line)
    let renames = [
        ("typescript", "greet", "salute", "src/app.ts", 2),
        ("python", "greet", "salute", "app.py", 5),
        ("go", "Add", "Total", "main.go", 6),
        ("java", "add", "plus", "src/demo/App.java", 5),
        ("rust", "twice", "double", "src/lib.rs", 4),
    ];
    for f in class_fixtures() {
        let &(_, old, new, caller_path, line) = renames
            .iter()
            .find(|r| r.0 == f.lang)
            .expect("a rename per fixture language");
        let r = repo(&files(&f.files));
        build(r.path());
        let text = fs::read_to_string(r.path().join(f.callee)).unwrap();
        // a new size: `write` backdates mtimes, so a same-size edit looks clean to Git
        write(r.path(), f.callee, &text.replace(old, new));
        let name = if f.lang == "java" { "Calc.add" } else { old };
        let want: BTreeSet<(String, u64, String)> =
            [(caller_path.to_string(), line, f.caller.to_string())].into();
        for fresh in [false, true] {
            let v = if fresh {
                commit(r.path(), "rename");
                build(r.path());
                changes(r.path(), &["--scope=commit"])
            } else {
                changes(r.path(), &["--scope=all"])
            };
            let s = changed_symbol(&v, name);
            assert_eq!(
                (s["change"].as_str(), s["contract_break"].as_bool()),
                (Some("removed"), Some(true)),
                "{} fresh={fresh}: {v:#}",
                f.lang
            );
            assert_eq!(
                severed_rows(&v, name),
                want,
                "{} fresh={fresh}: {v:#}",
                f.lang
            );
            assert_eq!(s["severed_callers"]["total"], 1, "{}: {v:#}", f.lang);
            assert_eq!(v["severed_callers_total"], 1, "{}: {v:#}", f.lang);
        }
    }
}

// A caller in a file of the diff is the diff's own business (its new side is listed
// there); only the callers outside it are severed. A signature change lists them too.
#[test]
fn a_caller_in_the_diff_is_not_severed_and_a_signature_change_lists_the_rest() {
    let other = "import { greet } from './svc';\n\nexport function shout(): string {\n  return greet('X').toUpperCase();\n}\n";
    let r = repo(&files(&[
        (
            "src/svc.ts",
            "export function greet(name: string): string {\n  return 'hi ' + name;\n}\n",
        ),
        ("src/app.ts", APP),
        ("src/other.ts", other),
    ]));
    build(r.path());
    write(
        r.path(),
        "src/svc.ts",
        "export function salute(name: string): string {\n  return 'hi ' + name;\n}\n",
    );
    // app.ts is edited too: it is in the diff, so its stale call is not listed
    write(r.path(), "src/app.ts", &format!("// edited\n{APP}"));
    let v = changes(r.path(), &["--scope=all"]);
    assert_eq!(
        severed_rows(&v, "greet"),
        [("src/other.ts".to_string(), 4, "shout".to_string())].into(),
        "{v:#}"
    );
    assert_eq!(v["severed_callers_total"], 1, "{v:#}");

    // a signature change keeps the name: every caller outside the diff is listed
    write(r.path(), "src/app.ts", APP);
    write(
        r.path(),
        "src/svc.ts",
        "export function greet(name: string, loud: boolean): string {\n  return 'hi ' + name;\n}\n",
    );
    let v = changes(r.path(), &["--scope=all"]);
    assert_eq!(changed_symbol(&v, "greet")["change"], "signature", "{v:#}");
    assert_eq!(
        severed_rows(&v, "greet"),
        [
            ("src/app.ts".to_string(), 2, "main".to_string()),
            ("src/other.ts".to_string(), 4, "shout".to_string()),
        ]
        .into(),
        "{v:#}"
    );

    // a body change breaks no contract: nothing is severed, and the total is a known 0
    write(
        r.path(),
        "src/svc.ts",
        "export function greet(name: string): string {\n  return 'hey ' + name;\n}\n",
    );
    let v = changes(r.path(), &["--scope=all"]);
    assert!(
        changed_symbol(&v, "greet").get("severed_callers").is_none(),
        "{v:#}"
    );
    assert_eq!(v["severed_callers_total"], 0, "{v:#}");
}

// A moved export keeps its name at the new place: only its old importers' references
// are severed, never a file that already imports the name from elsewhere. Severed-only
// skips the walk.
#[test]
fn a_moved_export_severs_only_its_old_importers_and_severed_only_skips_the_walk() {
    let elsewhere =
        "import { greet } from './util';\nexport function wave(): string { return greet('y'); }\n";
    let r = repo(&files(&[
        ("src/svc.ts", SVC_TWO),
        ("src/util.ts", UTIL),
        ("src/app.ts", APP),
        ("src/wave.ts", elsewhere),
    ]));
    build(r.path());
    write(r.path(), "src/svc.ts", SVC_LEFT);
    write(r.path(), "src/util.ts", UTIL_WITH_GREET);
    let v = changes(r.path(), &["--scope=all"]);
    assert_eq!(changed_symbol(&v, "greet")["change"], "moved", "{v:#}");
    assert_eq!(
        severed_rows(&v, "greet"),
        [("src/app.ts".to_string(), 2, "main".to_string())].into(),
        "{v:#}"
    );
    assert!(v["affected"].is_object(), "{v:#}");
    let v = changes(r.path(), &["--scope=all", "--severed-only=true"]);
    assert!(v["affected"].is_null(), "{v:#}");
    assert_eq!(v["severed_callers_total"], 1, "{v:#}");
}

// An export moved to a place that no longer exports it still severs its old importers:
// whether it qualifies is the old side's export, not the new side's.
#[test]
fn an_export_moved_and_unexported_still_severs_its_old_importers() {
    let r = repo(&files(&[
        ("src/svc.ts", SVC_TWO),
        ("src/util.ts", UTIL),
        ("src/app.ts", APP),
    ]));
    build(r.path());
    write(r.path(), "src/svc.ts", SVC_LEFT);
    write(
        r.path(),
        "src/util.ts",
        &UTIL_WITH_GREET.replace("export function greet", "function greet"),
    );
    let v = changes(r.path(), &["--scope=all"]);
    let s = changed_symbol(&v, "greet");
    assert_eq!(
        (s["change"].as_str(), s["contract_break"].as_bool()),
        (Some("moved"), Some(true)),
        "{v:#}"
    );
    assert_eq!(
        severed_rows(&v, "greet"),
        [("src/app.ts".to_string(), 2, "main".to_string())].into(),
        "{v:#}"
    );
    assert_eq!(v["severed_callers_total"], 1, "{v:#}");
}

// Without a code index there is no reference table: severed-only answers at once that
// the total is unknown (null), never 0, and builds no legacy graph to say so.
#[test]
fn severed_only_without_an_index_is_an_unknown_total() {
    let r = repo(&files(&[
        (
            "src/svc.ts",
            "export function greet(name: string): string {\n  return 'hi ' + name;\n}\n",
        ),
        ("src/app.ts", APP),
    ]));
    write(
        r.path(),
        "src/svc.ts",
        "export function salute(name: string): string {\n  return 'hi ' + name;\n}\n",
    );
    let v = changes(r.path(), &["--scope=all", "--severed-only=true"]);
    assert!(v["severed_callers_total"].is_null(), "{v:#}");
    assert!(
        v["severed_callers_unknown"]
            .as_str()
            .unwrap_or_default()
            .contains("no code index"),
        "{v:#}"
    );
    assert!(v.get("changed_symbols").is_none(), "{v:#}");
}

// ground's severed callers are the references of files outside the diff, so they are
// exact only while the index holds those files as they are now. An index behind HEAD
// (a pull since it was built) keeps a caller file's old references: the read answers
// an unknown total with the reason, never a count from them. So does an index brought
// to another repository identity than the read observed; one brought to it answers.
#[test]
fn severed_only_reads_no_count_from_an_index_behind_head_or_the_read_identity() {
    let r = repo(&files(&[
        (
            "src/svc.ts",
            "export function greet(name: string): string {\n  return 'hi ' + name;\n}\n",
        ),
        ("src/app.ts", APP),
        ("src/other.ts", "export const x = 1;\n"),
    ]));
    build(r.path());
    // a pull adds a caller outside the later diff; the index does not see it
    write(
        r.path(),
        "src/other.ts",
        "import { greet } from './svc';\nexport function wave(): string {\n  return greet('z');\n}\n",
    );
    commit(r.path(), "pull");
    write(
        r.path(),
        "src/svc.ts",
        "export function salute(name: string): string {\n  return 'hi ' + name;\n}\n",
    );
    let v = changes(r.path(), &["--scope=all", "--severed-only=true"]);
    assert!(v["severed_callers_total"].is_null(), "{v:#}");
    let why = v["severed_callers_unknown"].as_str().unwrap_or_default();
    assert!(
        why.contains("is behind by 1 commit(s) against HEAD"),
        "{v:#}"
    );
    assert_eq!(v["freshness"]["status"], "behind", "{v:#}");

    // brought to an identity: a read that observed another one gets no count either
    let root = r.path().to_str().unwrap();
    ok_json(&[
        "index",
        "update",
        root,
        "--identity-key",
        "k1",
        "--identity-limitations",
        "0",
    ]);
    let read = |key: &str| {
        let key = format!("--identity-key={key}");
        sg(
            "changes",
            r.path(),
            &[&key, "--scope=all", "--severed-only=true"],
            &[],
        )
    };
    let v = read("k2");
    assert!(v["severed_callers_total"].is_null(), "{v:#}");
    assert!(
        v["severed_callers_unknown"]
            .as_str()
            .unwrap_or_default()
            .contains("not brought to this read's repository identity"),
        "{v:#}"
    );
    let v = read("k1");
    assert_eq!(v["severed_callers_total"], 2, "{v:#}");
    assert!(v.get("severed_callers_unknown").is_none(), "{v:#}");
    assert_eq!(
        severed_rows(&v, "greet"),
        [
            ("src/app.ts".to_string(), 2, "main".to_string()),
            ("src/other.ts".to_string(), 3, "wave".to_string()),
        ]
        .into(),
        "{v:#}"
    );
}

// A diff listing cut at its cap leaves the files past it neither excluded as part of
// the change nor read for their broken exports: the total is there but says why it is
// not exact, on impact and on ground's severed-only read alike.
#[test]
fn a_diff_past_the_listing_cap_marks_the_severed_total_not_exact() {
    let r = repo(&files(&[
        (
            "src/svc.ts",
            "export function greet(name: string): string {\n  return 'hi ' + name;\n}\n",
        ),
        ("src/app.ts", APP),
    ]));
    build(r.path());
    write(
        r.path(),
        "src/svc.ts",
        "export function salute(name: string): string {\n  return 'hi ' + name;\n}\n",
    );
    let v = changes(r.path(), &["--scope=all", "--severed-only=true"]);
    assert_eq!(v["severed_callers_total"], 1, "{v:#}");
    assert!(v.get("severed_callers_unknown").is_none(), "{v:#}");
    // untracked padding sorted after src/: the listing keeps src/svc.ts and cuts the rest
    for i in 0..1000 {
        write(r.path(), &format!("zz/pad{i:04}.txt"), "x\n");
    }
    for flags in [
        &["--scope=all", "--severed-only=true"][..],
        &["--scope=all"][..],
    ] {
        let v = changes(r.path(), flags);
        assert_eq!(v["truncated"], true, "{v:#}");
        assert_eq!(v["severed_callers_total"], 1, "{flags:?}: {v:#}");
        assert!(
            v["severed_callers_unknown"]
                .as_str()
                .unwrap_or_default()
                .contains("more than 1000 files"),
            "{flags:?}: {v:#}"
        );
    }
}

// ---------------------------------------------------------------------------
// C-WEIGHTED: best-score impact, relation-aware ranking, the cross-layer bridge
// ---------------------------------------------------------------------------

/// The first visit's pages of [`path_golden_fixture`], recorded with the core of main
/// before C-WEIGHTED (a84e4bcc): `IMPACT_PATH_GOLDEN_BIN=<that core>
/// IMPACT_PATH_GOLDEN_WRITE=1 cargo test --test impact_v2 order_path` rewrites it.
const PATH_GOLDEN: &str = concat!(
    env!("CARGO_MANIFEST_DIR"),
    "/tests/testdata/impact_path_golden.json"
);

/// TS (a hub with twelve callers and a test, a class with its constructor, a call chain,
/// a global-tier call), a Go diamond whose top has two equal parents, a Python import and
/// a lexical-only C pair: none of it has a dependent with a better parent than its first.
fn path_golden_fixture() -> TempDir {
    let mut list = files(&[
        (
            "src/hub.ts",
            "export function hub(): number { return 1; }\n",
        ),
        (
            "src/hub.test.ts",
            "import { hub } from './hub';\nexport function testsHub(): number { return hub(); }\n",
        ),
        (
            "src/globals.ts",
            "function globalOnly(): number { return 3; }\n",
        ),
        (
            "src/uses_global.ts",
            "export function usesGlobal(): number { return globalOnly(); }\n",
        ),
        (
            "src/widget.ts",
            "export class Widget {\n  count: number = 0;\n  constructor(n: number) { this.count = n; }\n  bump(): void { this.count = this.count + 1; }\n}\n",
        ),
        (
            "src/make.ts",
            "import { Widget } from './widget';\nexport function makeWidget(): Widget { const w = new Widget(1); w.bump(); return w; }\nexport function readCount(w: Widget): number { return w.count; }\n",
        ),
        (
            "src/chain.ts",
            "export function end(): number { return 1; }\nexport function middle(): number { return end(); }\nexport function start(): number { return middle(); }\n",
        ),
        ("go.mod", "module example.com/d\n\ngo 1.21\n"),
        (
            "d/d.go",
            "package d\n\nfunc Base() int { return 1 }\nfunc Left() int { return Base() }\nfunc Right() int { return Base() }\nfunc Top() int { return Left() + Right() }\n",
        ),
        (
            "cmd/app/main.go",
            "package main\n\nimport \"example.com/d/d\"\n\nfunc main() { _ = d.Top() }\n",
        ),
        ("py/util.py", "def helper_total(a):\n    return a + 1\n"),
        (
            "py/app.py",
            "from util import helper_total\n\n\ndef run_app():\n    return helper_total(2)\n",
        ),
        ("c/total.c", "int compute_total(int a) { return a + 1; }\n"),
        (
            "c/user.c",
            "int apply_total(void) { return compute_total(1); }\n",
        ),
    ]);
    for i in 0..12 {
        list.push((
            format!("src/callers/c{i:02}.ts"),
            format!("import {{ hub }} from '../hub';\nexport function caller{i:02}(): number {{ return hub(); }}\n"),
        ));
    }
    let r = repo(&list);
    build(r.path());
    r
}

/// The golden's queries: flags and target.
const PATH_GOLDEN_QUERIES: &[(&[&str], &str)] = &[
    (&["--limit=5"], "hub"),
    (&["--limit=5", "--offset=5"], "hub"),
    (&["--include-tests=true", "--limit=500"], "hub"),
    (&["--summary-only=true"], "hub"),
    (&[], "Widget"),
    (&["--direction=downstream"], "Widget"),
    (&["--relation-types=CALLS,ACCESSES"], "Widget.count"),
    (&["--max-depth=3"], "end"),
    (&["--direction=downstream", "--max-depth=3"], "start"),
    (&[], "globalOnly"),
    (&["--max-depth=3"], "Base"),
    (
        &[
            "--max-depth=3",
            "--relation-types=CALLS,IMPORTS,USES,ACCESSES",
        ],
        "Base",
    ),
    (&[], "helper_total"),
    (&[], "compute_total"),
    (&[], "src/widget.ts"),
];

/// An answer less what varies between runs (the time, the freshness and coverage
/// reads) and what C-WEIGHTED added (each item's `score` and `break_kind`, the counts'
/// `direct_calls` and `importers`, and `order`).
fn first_visit_page(mut v: Value) -> Value {
    let o = v.as_object_mut().unwrap();
    for k in ["generated_at", "freshness", "coverage", "order"] {
        o.remove(k);
    }
    if let Some(c) = o.get_mut("counts").and_then(Value::as_object_mut) {
        c.remove("direct_calls");
        c.remove("importers");
    }
    for tier in o
        .get_mut("by_depth")
        .and_then(Value::as_array_mut)
        .into_iter()
        .flatten()
    {
        for item in tier
            .get_mut("items")
            .and_then(Value::as_array_mut)
            .into_iter()
            .flatten()
        {
            let item = item.as_object_mut().unwrap();
            item.remove("score");
            item.remove("break_kind");
        }
    }
    v
}

/// C-WEIGHTED: `order=path` (and the default, which is path) reproduces the pages the
/// first-visit walk gave, byte for byte, the members C-WEIGHTED added aside: the same
/// dependents in the same tiers and order, the same parents, edges and confidences, the
/// same counts, risk and envelope.
#[test]
fn order_path_reproduces_the_first_visit_pages_byte_for_byte() {
    let r = path_golden_fixture();
    let root = r.path().to_str().unwrap();
    let writing = std::env::var_os("IMPACT_PATH_GOLDEN_WRITE").is_some();
    let bin = std::env::var("IMPACT_PATH_GOLDEN_BIN").unwrap_or_else(|_| BIN.to_string());
    let page = |extra: &[&str], flags: &[&str], target: &str| -> Value {
        let mut args = vec!["symbolgraph", "impact"];
        args.extend_from_slice(flags);
        args.extend_from_slice(extra);
        args.extend([root, "ws", target]);
        let out = Command::new(&bin).args(&args).output().unwrap();
        assert!(
            out.status.success(),
            "{args:?}: {}",
            String::from_utf8_lossy(&out.stderr)
        );
        first_visit_page(serde_json::from_slice(&out.stdout).unwrap())
    };
    let key = |flags: &[&str], target: &str| format!("{} {target}", flags.join(" "));
    if writing {
        let mut golden = serde_json::Map::new();
        for (flags, target) in PATH_GOLDEN_QUERIES {
            golden.insert(key(flags, target), page(&[], flags, target));
        }
        let text = serde_json::to_string_pretty(&Value::Object(golden)).unwrap();
        fs::write(PATH_GOLDEN, text + "\n").unwrap();
        return;
    }
    let golden: Value = serde_json::from_str(&fs::read_to_string(PATH_GOLDEN).unwrap()).unwrap();
    assert_eq!(
        golden.as_object().unwrap().len(),
        PATH_GOLDEN_QUERIES.len(),
        "the golden holds every query"
    );
    for (flags, target) in PATH_GOLDEN_QUERIES {
        let want = serde_json::to_string(&golden[key(flags, target)]).unwrap();
        for extra in [&[][..], &["--order=path"][..]] {
            let got = serde_json::to_string(&page(extra, flags, target)).unwrap();
            assert_eq!(got, want, "{flags:?} {extra:?} {target}");
        }
    }
}

/// A target called from one file and only imported by another (TS).
fn importer_fixture() -> TempDir {
    let r = repo(&files(&[
        (
            "src/target.ts",
            "export function target(): number { return 1; }\n",
        ),
        (
            "src/caller.ts",
            "import { target } from './target';\nexport function callsIt(): number { return target(); }\n",
        ),
        (
            "src/importer.ts",
            "import { target } from './target';\nexport const alias = target;\n",
        ),
    ]));
    build(r.path());
    r
}

fn item<'a>(v: &'a Value, name_or_path: &str) -> &'a Value {
    v["by_depth"]
        .as_array()
        .into_iter()
        .flatten()
        .flat_map(|t| t["items"].as_array().into_iter().flatten())
        .find(|i| {
            i["name"] == name_or_path || (i.get("name").is_none() && i["path"] == name_or_path)
        })
        .unwrap_or_else(|| panic!("no item {name_or_path}: {v:#}"))
}

/// C-WEIGHTED: `direct_calls` counts the depth-1 dependents with a call edge into the
/// target and `importers` those with an import edge; a file that only imports it is an
/// importer and never a direct call, and `direct`, the risk metric, still counts both.
#[test]
fn a_depth_one_importer_is_not_counted_in_direct_calls() {
    let r = importer_fixture();
    let v = sg("impact", r.path(), &[], &["target"]);
    let importer = item(&v, "src/importer.ts");
    assert_eq!(importer["break_kind"], "import", "{v:#}");
    assert_eq!(item(&v, "callsIt")["break_kind"], "call", "{v:#}");
    let c = &v["counts"];
    let calls = items(&v)
        .iter()
        .filter(|(d, i)| *d == 1 && i["break_kind"] == "call")
        .count() as u64;
    assert_eq!(c["direct_calls"].as_u64(), Some(calls), "{v:#}");
    assert_eq!(calls, 1, "only callsIt calls the target: {v:#}");
    assert!(
        c["importers"].as_u64().unwrap() >= 1 && c["direct"].as_u64().unwrap() > calls,
        "{v:#}"
    );
}

/// C-WEIGHTED: `order=score` sorts each tier by score, highest first, then by path; the
/// answer says so, and the default leaves `order` out.
#[test]
fn order_score_sorts_each_tier_by_score_then_path() {
    let r = importer_fixture();
    let v = sg("impact", r.path(), &["--order=score"], &["target"]);
    assert_eq!(v["order"], "score", "{v:#}");
    let tier: Vec<(f64, String)> = v["by_depth"][0]["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|i| {
            (
                i["score"].as_f64().unwrap(),
                format!("{}:{}", i["path"].as_str().unwrap(), i["line"]),
            )
        })
        .collect();
    assert_eq!(item(&v, "callsIt"), &v["by_depth"][0]["items"][0], "{v:#}");
    for pair in tier.windows(2) {
        let ((a, pa), (b, pb)) = (&pair[0], &pair[1]);
        assert!(a > b || (a == b && pa <= pb), "{tier:?}");
    }
    let path = sg("impact", r.path(), &[], &["target"]);
    assert!(path.get("order").is_none(), "{path:#}");
    assert_eq!(
        path["counts"], v["counts"],
        "the order sorts, it never filters"
    );
    // a bad value is refused
    let bad = run(&[
        "symbolgraph",
        "impact",
        "--order=rank",
        r.path().to_str().unwrap(),
        "ws",
        "target",
    ]);
    assert_eq!(bad.status.code(), Some(2));
}

/// C-WEIGHTED: the score floor stops a call chain's score at its sixth hop (0.6 per hop
/// times the same-file confidence falls under 0.05), and the hops past it score 0 too;
/// every hop is still listed, at its depth: the floor ranks, it never prunes.
#[test]
fn the_floor_stops_a_six_hop_chain() {
    let mut src = String::from("package chain\n\nfunc Step0() int { return 0 }\n");
    for i in 1..=7 {
        src.push_str(&format!(
            "func Step{i}() int {{ return Step{}() }}\n",
            i - 1
        ));
    }
    let r = repo(&files(&[
        ("go.mod", "module example.com/chain\n\ngo 1.21\n"),
        ("chain/chain.go", &src),
    ]));
    build(r.path());
    let v = sg("impact", r.path(), &["--max-depth=7"], &["Step0"]);
    let by_hop: Vec<(u64, f64)> = items(&v)
        .into_iter()
        .map(|(d, i)| (d, i["score"].as_f64().unwrap()))
        .collect();
    assert_eq!(by_hop.len(), 7, "every hop is listed: {v:#}");
    for (d, s) in &by_hop {
        match d {
            1..=5 => assert!(*s >= 0.05, "hop {d} keeps its score: {by_hop:?}"),
            _ => assert_eq!(*s, 0.0, "hop {d} is under the floor: {by_hop:?}"),
        }
    }
    assert!(
        by_hop.windows(2).all(|w| w[0].1 > w[1].1 || w[1].1 == 0.0),
        "{by_hop:?}"
    );
}

/// C-WEIGHTED: a Kotlin file that extends and calls a Java class has no resolved edge to
/// it (Kotlin has no resolver), so the walk on resolved edges missed it while the answer
/// could still read exact. The bridge reads the Java file's structure in-edges from the
/// Kotlin file: it is a depth-1 dependent by name, the `lexical_dependents` cause counts
/// it, and the answer is a lower bound.
#[test]
fn a_kotlin_file_referencing_a_java_class_is_a_lexical_dependent() {
    let r = repo(&files(&[
        (
            "src/main/java/com/acme/Widget.java",
            "package com.acme;\n\npublic class Widget {\n    public int spinWheel() { return 1; }\n}\n",
        ),
        (
            "src/main/java/com/acme/Shop.java",
            "package com.acme;\n\npublic class Shop {\n    public int sell() { return new Widget().spinWheel(); }\n}\n",
        ),
        (
            "app/Main.kt",
            "package app\n\nimport com.acme.Widget\n\nclass Fancy : Widget() {\n    fun twirl(): Int = spinWheel()\n}\n",
        ),
    ]));
    build(r.path());
    let v = sg("impact", r.path(), &[], &["Widget"]);
    let kt = item(&v, "app/Main.kt");
    assert_eq!(kt["provenance"], "lexical", "{v:#}");
    assert_eq!(kt["via"], "src/main/java/com/acme/Widget.java", "{v:#}");
    assert!(kt["score"].as_f64().unwrap() > 0.0, "{v:#}");
    let depth = items(&v)
        .into_iter()
        .find(|(_, i)| i["path"] == "app/Main.kt")
        .unwrap()
        .0;
    assert_eq!(depth, 1, "{v:#}");
    assert_eq!(v["epistemic"]["causes"]["lexical_dependents"], 1, "{v:#}");
    assert_eq!(v["epistemic"]["completeness"], "lower_bound", "{v:#}");
    assert_eq!(v["graph"], "mixed", "{v:#}");
    // the method reaches it through its file too
    let m = sg("impact", r.path(), &[], &["Widget.spinWheel"]);
    assert_eq!(item(&m, "app/Main.kt")["provenance"], "lexical", "{m:#}");
    // and a min_confidence over the lexical confidence refuses it, counted
    let strict = sg("impact", r.path(), &["--min-confidence=0.6"], &["Widget"]);
    assert!(
        items(&strict)
            .iter()
            .all(|(_, i)| i["path"] != "app/Main.kt"),
        "{strict:#}"
    );
    assert!(
        strict["epistemic"]["causes"]
            .get("lexical_dependents")
            .is_none()
    );
}
