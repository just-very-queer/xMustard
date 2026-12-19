#![forbid(unsafe_code)]

use std::env;
use std::fs;
use std::path::{Path, PathBuf};

use xmustard_core::dispatch::{
    self, Args, CmdError, CmdResult, Command, Output, Residency, json, need,
};
use xmustard_core::search::{DistanceMetric, SearchMode};

/// Every subcommand. The one-shot CLI and `xmustard-core serve` dispatch through this
/// table, so a new subcommand is one entry here plus its handler. `residency` says
/// whether the resident worker may run it in-process (see `dispatch::Residency`).
const COMMANDS: &[Command] = &[
    cmd("scan-signals", Residency::Resident, scan_signals),
    cmd("build-repo-map", Residency::Resident, build_repo_map),
    cmd("semantic-impact", Residency::Resident, semantic_impact),
    cmd("path-symbols", Residency::Resident, path_symbols),
    cmd("explain-path", Residency::Resident, explain_path),
    cmd(
        "normalize-diagnostics",
        Residency::Resident,
        normalize_diagnostics,
    ),
    cmd(
        "archive-diagnostics-payload",
        Residency::Resident,
        archive_diagnostics_payload,
    ),
    cmd(
        "link-diagnostic-symbol",
        Residency::Resident,
        link_diagnostic_symbol,
    ),
    cmd(
        "normalize-lsp-definition",
        Residency::Resident,
        normalize_lsp_definition,
    ),
    cmd(
        "normalize-lsp-references",
        Residency::Resident,
        normalize_lsp_references,
    ),
    cmd(
        "normalize-lsp-document-symbols",
        Residency::Resident,
        normalize_lsp_document_symbols,
    ),
    cmd(
        "lsp-document-symbols",
        Residency::OneShot,
        lsp_document_symbols,
    ),
    cmd("lsp-hover", Residency::OneShot, lsp_hover),
    cmd(
        "normalize-lsp-workspace-symbols",
        Residency::Resident,
        normalize_lsp_workspace_symbols,
    ),
    cmd(
        "parse-coverage-lcov",
        Residency::Resident,
        parse_coverage_lcov,
    ),
    cmd("parse-coverage", Residency::Resident, parse_coverage),
    cmd(
        "run-verification-command",
        Residency::OneShot,
        run_verification_command,
    ),
    cmd(
        "run-managed-command",
        Residency::OneShot,
        run_managed_command,
    ),
    cmd(
        "run-verification-profile",
        Residency::OneShot,
        run_verification_profile,
    ),
    cmd("goal", Residency::OneShot, run_goal_command),
    cmd("semantic-search", Residency::OneShot, semantic_search),
    // Whole-repository work runs one-shot so its transient heap leaves with the process
    // (PAR-RT-02): measured on pi-mono, one `changetrack index` left a serve worker at
    // 36.8 MiB instead of the 24.4 MiB query-only plateau. `symbolgraph build`
    // rebuilds and prints the full graph; blast-radius reads every tracked source file
    // on each call and uses no cached graph, so residency saves it nothing. Neither is
    // on a nine-tool query path. Queries over the graph (impact, trace, clusters,
    // hotspots, ownership subsystems) read the shared snapshot and stay resident.
    cmd(
        "changetrack",
        Residency::ResidentExcept(&["index"]),
        run_changetrack_command,
    ),
    // Builds or refreshes the durable per-workspace SQLite index: whole-repository
    // work that writes owner-only state, so it keeps the per-call process boundary.
    cmd("index", Residency::OneShot, xmustard_core::index::run),
    // `changes` parses both sides of every changed file (WS-35): the grammars and parse
    // transients leave with a one-shot process instead of staying in the service.
    // `complexity-breakdown` is the child the resident explain symbol= runs for the same
    // reason (H-COMPLEX).
    cmd(
        "symbolgraph",
        Residency::ResidentExcept(&["build", "blast-radius", "changes", "complexity-breakdown"]),
        run_symbolgraph_command,
    ),
    cmd("ownership", Residency::Resident, ownership),
    cmd("search", Residency::Resident, search),
    cmd("repo-key", Residency::Resident, repo_key),
    cmd("wiki", Residency::Resident, wiki),
    // The watcher's orchestrator side (WS-15): start/stop watching a root, take a due
    // refresh batch, report it done. Runs inside serve, where the watchers live.
    cmd(
        "watch",
        Residency::Resident,
        xmustard_core::index::watch::run,
    ),
    // Tree-sitter syntax errors of a few changed files (the hook service's post-edit
    // diagnostics delta): bounded, in-process, no child.
    cmd("syntax-check", Residency::Resident, syntax_check),
    // Command wrapper (WS-41): runs an arbitrary child and streams its output, so it
    // keeps the per-call process boundary.
    cmd("run", Residency::OneShot, xmustard_core::run_wrapper::run),
];

const fn cmd(name: &'static str, residency: Residency, run: fn(Args) -> CmdResult) -> Command {
    Command {
        name,
        residency,
        run,
    }
}

fn main() {
    let mut args = env::args().skip(1);
    let Some(command) = args.next() else {
        eprintln!("usage: xmustard-core <command> [args]");
        std::process::exit(2);
    };
    if command == "serve" {
        std::process::exit(xmustard_core::serve::run_stdio(COMMANDS, args.collect()));
    }
    let Some(entry) = dispatch::find(COMMANDS, &command) else {
        eprintln!("unknown command: {command}");
        std::process::exit(2);
    };
    match dispatch::run_counted(entry, args.collect::<Vec<_>>().into_iter()) {
        Ok(Output::Json(body)) => println!("{body}"),
        Ok(Output::Text(body)) => print!("{body}"),
        Ok(Output::Exit(body, exit)) => {
            print!("{body}");
            std::process::exit(xmustard_core::run_wrapper::end_like(exit));
        }
        Err(err) => {
            eprintln!("{}", err.message);
            std::process::exit(err.code);
        }
    }
}

fn scan_signals(mut args: Args) -> CmdResult {
    let root = need(&mut args, "xmustard-core scan-signals <root_path>")?;
    match xmustard_core::scanner::scan_repo_signals(&PathBuf::from(root)) {
        Ok(scan) => json(&scan),
        Err(err) => Err(CmdError::failed(format!("scan-signals failed: {err}"))),
    }
}

fn build_repo_map(mut args: Args) -> CmdResult {
    let usage = "xmustard-core build-repo-map <workspace_id> <root_path>";
    let workspace_id = need(&mut args, usage)?;
    let root = need(&mut args, usage)?;
    match xmustard_core::repomap::build_repo_map(&PathBuf::from(root), &workspace_id) {
        Ok(summary) => json(&summary),
        Err(err) => Err(CmdError::failed(format!("build-repo-map failed: {err}"))),
    }
}

fn semantic_impact(mut args: Args) -> CmdResult {
    let usage = "xmustard-core semantic-impact <workspace_id> <root_path> <changes_json_path>";
    let workspace_id = need(&mut args, usage)?;
    let root = need(&mut args, usage)?;
    let changes_json_path = need(&mut args, usage)?;
    let changes_content = fs::read_to_string(&changes_json_path).map_err(|err| {
        CmdError::failed(format!("semantic-impact failed to read changes: {err}"))
    })?;
    let changes =
        serde_json::from_str::<Vec<xmustard_core::repomap::RustRepoChangeRecord>>(&changes_content)
            .map_err(|err| {
                CmdError::failed(format!("semantic-impact failed to decode changes: {err}"))
            })?;
    match xmustard_core::repomap::build_semantic_impact(
        &PathBuf::from(root),
        &workspace_id,
        &changes,
    ) {
        Ok(report) => json(&report),
        Err(err) => Err(CmdError::failed(format!("semantic-impact failed: {err}"))),
    }
}

fn path_symbols(mut args: Args) -> CmdResult {
    let usage = "xmustard-core path-symbols <workspace_id> <root_path> <relative_path>";
    let workspace_id = need(&mut args, usage)?;
    let root = need(&mut args, usage)?;
    let relative_path = need(&mut args, usage)?;
    match xmustard_core::repomap::extract_path_symbols(
        &PathBuf::from(root),
        &workspace_id,
        &relative_path,
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!("path-symbols failed: {err}"))),
    }
}

fn syntax_check(mut args: Args) -> CmdResult {
    let usage = "xmustard-core syntax-check <root_path> <relative_path>...";
    let root = need(&mut args, usage)?;
    let paths: Vec<String> = args.collect();
    if paths.is_empty() {
        return Err(CmdError::usage(usage));
    }
    json(&xmustard_core::syntaxcheck::check(
        &PathBuf::from(root),
        &paths,
    ))
}

fn explain_path(args: Args) -> CmdResult {
    let usage = "xmustard-core explain-path [--rev=R] <workspace_id> <root_path> <relative_path>";
    // an optional leading --rev= reads the file at a revision (WS-52); without it the
    // working-tree explain answers
    let mut rev = None;
    let mut leading: Vec<String> = args.collect();
    while let Some(first) = leading.first() {
        let Some(r) = first.strip_prefix("--rev=") else {
            break;
        };
        rev = Some(r.to_string());
        leading.remove(0);
    }
    let mut args = leading.into_iter();
    let workspace_id = need(&mut args, usage)?;
    let root = need(&mut args, usage)?;
    let relative_path = need(&mut args, usage)?;
    if let Some(rev) = rev.filter(|r| !r.trim().is_empty()) {
        return match xmustard_core::index::revision::explain_at(
            &PathBuf::from(&root),
            &workspace_id,
            &rev,
            &relative_path,
        ) {
            Ok(Some(result)) => json(&result),
            // the caller named a revision and a path it does not hold: a 404, not a 500.
            // Only `read_file`'s quiet non-zero exit answers here; a Git or timeout
            // failure is `RevisionError::Git` and falls through to the failure path.
            Ok(None) => Err(CmdError::new(
                4,
                format!("{relative_path} is not in the tree at {rev}"),
            )),
            // a revision the caller named and Git could not resolve is the caller's
            // input (a 400), not a failure: exit 2 so the reason reaches Go as a Refusal
            Err(err) if err.is_client_input() => Err(CmdError::new(
                xmustard_core::index::revision::REFUSED_EXIT,
                format!("explain-path --rev: {err}"),
            )),
            Err(err) => Err(CmdError::failed(format!(
                "explain-path --rev failed: {err}"
            ))),
        };
    }
    match xmustard_core::repomap::explain_path(&PathBuf::from(root), &workspace_id, &relative_path)
    {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!("explain-path failed: {err}"))),
    }
}

fn normalize_diagnostics(mut args: Args) -> CmdResult {
    let usage = "xmustard-core normalize-diagnostics <workspace_id> <root_path> <input_json_path> <source_kind> <source_name>";
    let workspace_id = need(&mut args, usage)?;
    let root = need(&mut args, usage)?;
    let input_json_path = need(&mut args, usage)?;
    let source_kind = args.next().unwrap_or_else(|| "lsp".to_string());
    let source_name = args.next().unwrap_or_else(|| "unknown".to_string());
    match xmustard_core::diagnostics::normalize_diagnostics_file(
        &workspace_id,
        &PathBuf::from(root),
        &PathBuf::from(input_json_path),
        &source_kind,
        &source_name,
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!(
            "normalize-diagnostics failed: {err}"
        ))),
    }
}

fn archive_diagnostics_payload(mut args: Args) -> CmdResult {
    let usage = "xmustard-core archive-diagnostics-payload <workspace_id> <input_json_path> <source_kind> <source_name> <server_provenance_json_path>";
    let workspace_id = need(&mut args, usage)?;
    let input_json_path = need(&mut args, usage)?;
    let source_kind = args.next().unwrap_or_else(|| "lsp".to_string());
    let source_name = args.next().unwrap_or_else(|| "unknown".to_string());
    let server_provenance_json_path = need(&mut args, usage)?;
    match xmustard_core::diagnostics::archive_diagnostics_payload_file(
        &workspace_id,
        &PathBuf::from(input_json_path),
        &source_kind,
        &source_name,
        &PathBuf::from(server_provenance_json_path),
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!(
            "archive-diagnostics-payload failed: {err}"
        ))),
    }
}

/// Parse a numeric argument, failing with `<command> invalid <field>: <err>` (exit 2).
fn parse_arg<T: std::str::FromStr>(raw: &str, command: &str, field: &str) -> Result<T, CmdError>
where
    T::Err: std::fmt::Display,
{
    raw.parse::<T>()
        .map_err(|err| CmdError::new(2, format!("{command} invalid {field}: {err}")))
}

fn link_diagnostic_symbol(mut args: Args) -> CmdResult {
    let usage = "xmustard-core link-diagnostic-symbol <workspace_id> <diagnostic_path> <start_line> <end_line> <diagnostic_fingerprint> <candidates_json_path>";
    let workspace_id = need(&mut args, usage)?;
    let diagnostic_path = need(&mut args, usage)?;
    let start_line_raw = need(&mut args, usage)?;
    let end_line_raw = need(&mut args, usage)?;
    let diagnostic_fingerprint = need(&mut args, usage)?;
    let candidates_json_path = need(&mut args, usage)?;
    let start_line = parse_arg::<usize>(&start_line_raw, "link-diagnostic-symbol", "start_line")?;
    let end_line = parse_arg::<usize>(&end_line_raw, "link-diagnostic-symbol", "end_line")?;
    match xmustard_core::diagnostics::link_diagnostic_symbol_file(
        &workspace_id,
        &diagnostic_path,
        start_line,
        end_line,
        &diagnostic_fingerprint,
        &PathBuf::from(candidates_json_path),
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!(
            "link-diagnostic-symbol failed: {err}"
        ))),
    }
}

/// The positional arguments shared by `normalize-lsp-definition` and
/// `normalize-lsp-references`.
struct LspLocationArgs {
    workspace_id: String,
    root: PathBuf,
    relative_path: String,
    line: usize,
    column: usize,
    source_name: String,
    input_json_path: PathBuf,
}

fn lsp_location_args(args: &mut Args, command: &str) -> Result<LspLocationArgs, CmdError> {
    let usage = format!(
        "xmustard-core {command} <workspace_id> <root_path> <relative_path> <line> <column> <source_name> <input_json_path>"
    );
    let workspace_id = need(args, &usage)?;
    let root = need(args, &usage)?;
    let relative_path = need(args, &usage)?;
    let line_raw = need(args, &usage)?;
    let column_raw = need(args, &usage)?;
    let source_name = need(args, &usage)?;
    let input_json_path = need(args, &usage)?;
    Ok(LspLocationArgs {
        workspace_id,
        root: PathBuf::from(root),
        relative_path,
        line: parse_arg(&line_raw, command, "line")?,
        column: parse_arg(&column_raw, command, "column")?,
        source_name,
        input_json_path: PathBuf::from(input_json_path),
    })
}

fn normalize_lsp_definition(mut args: Args) -> CmdResult {
    let a = lsp_location_args(&mut args, "normalize-lsp-definition")?;
    match xmustard_core::lsp::normalize_definition_file(
        &a.workspace_id,
        &a.root,
        &a.relative_path,
        a.line,
        a.column,
        &a.source_name,
        &a.input_json_path,
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!(
            "normalize-lsp-definition failed: {err}"
        ))),
    }
}

fn normalize_lsp_references(mut args: Args) -> CmdResult {
    let a = lsp_location_args(&mut args, "normalize-lsp-references")?;
    match xmustard_core::lsp::normalize_references_file(
        &a.workspace_id,
        &a.root,
        &a.relative_path,
        a.line,
        a.column,
        &a.source_name,
        &a.input_json_path,
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!(
            "normalize-lsp-references failed: {err}"
        ))),
    }
}

fn normalize_lsp_document_symbols(mut args: Args) -> CmdResult {
    let usage = "xmustard-core normalize-lsp-document-symbols <workspace_id> <root_path> <relative_path> <source_name> <input_json_path>";
    let workspace_id = need(&mut args, usage)?;
    let root = need(&mut args, usage)?;
    let relative_path = need(&mut args, usage)?;
    let source_name = need(&mut args, usage)?;
    let input_json_path = need(&mut args, usage)?;
    match xmustard_core::lsp::normalize_document_symbols_file(
        &workspace_id,
        &PathBuf::from(root),
        &relative_path,
        &source_name,
        &PathBuf::from(input_json_path),
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!(
            "normalize-lsp-document-symbols failed: {err}"
        ))),
    }
}

fn lsp_document_symbols(mut args: Args) -> CmdResult {
    let usage = "xmustard-core lsp-document-symbols <workspace_id> <root_path> <relative_path> [timeout_secs]";
    let workspace_id = need(&mut args, usage)?;
    let root = need(&mut args, usage)?;
    let relative_path = need(&mut args, usage)?;
    let timeout = args
        .next()
        .and_then(|v| v.parse::<u64>().ok())
        .unwrap_or(45);
    match xmustard_core::lsp_session::live_document_symbols(
        &workspace_id,
        &PathBuf::from(root),
        &relative_path,
        timeout,
    ) {
        Ok(result) => json(&result),
        // graceful degradation (like ast-grep): not installed -> 200 with reason
        Err(xmustard_core::lsp_session::LspSessionError::Unavailable(msg)) => {
            json(&serde_json::json!({"available": false, "reason": msg, "symbols": []}))
        }
        Err(err) => Err(CmdError::failed(format!(
            "lsp-document-symbols failed: {err}"
        ))),
    }
}

fn lsp_hover(mut args: Args) -> CmdResult {
    let usage =
        "xmustard-core lsp-hover <root_path> <relative_path> <line> <character> [timeout_secs]";
    let root = need(&mut args, usage)?;
    let relative_path = need(&mut args, usage)?;
    let line = args.next().and_then(|v| v.parse::<u32>().ok());
    let character = args.next().and_then(|v| v.parse::<u32>().ok());
    let (Some(line), Some(character)) = (line, character) else {
        return Err(CmdError::usage(usage));
    };
    let timeout = args
        .next()
        .and_then(|v| v.parse::<u64>().ok())
        .unwrap_or(45);
    match xmustard_core::lsp_session::live_hover(
        &PathBuf::from(root),
        &relative_path,
        line,
        character,
        timeout,
    ) {
        Ok(result) => json(&result),
        Err(xmustard_core::lsp_session::LspSessionError::Unavailable(msg)) => {
            json(&serde_json::json!({"available": false, "reason": msg}))
        }
        Err(err) => Err(CmdError::failed(format!("lsp-hover failed: {err}"))),
    }
}

fn normalize_lsp_workspace_symbols(mut args: Args) -> CmdResult {
    let usage = "xmustard-core normalize-lsp-workspace-symbols <workspace_id> <root_path> <query> <limit> <source_name> <input_json_path>";
    let workspace_id = need(&mut args, usage)?;
    let root = need(&mut args, usage)?;
    let query = need(&mut args, usage)?;
    let limit_raw = need(&mut args, usage)?;
    let source_name = need(&mut args, usage)?;
    let input_json_path = need(&mut args, usage)?;
    let limit = parse_arg::<usize>(&limit_raw, "normalize-lsp-workspace-symbols", "limit")?;
    match xmustard_core::lsp::normalize_workspace_symbols_file(
        &workspace_id,
        &PathBuf::from(root),
        &query,
        limit,
        &source_name,
        &PathBuf::from(input_json_path),
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!(
            "normalize-lsp-workspace-symbols failed: {err}"
        ))),
    }
}

fn parse_coverage_lcov(mut args: Args) -> CmdResult {
    let usage =
        "xmustard-core parse-coverage-lcov <workspace_id> <report_path> [run_id] [issue_id]";
    let workspace_id = need(&mut args, usage)?;
    let report_path = need(&mut args, usage)?;
    let run_id = args.next();
    let issue_id = args.next();
    match xmustard_core::verification::parse_lcov_file(
        &PathBuf::from(&report_path),
        &workspace_id,
        run_id.as_deref(),
        issue_id.as_deref(),
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!(
            "parse-coverage-lcov failed: {err}"
        ))),
    }
}

fn parse_coverage(mut args: Args) -> CmdResult {
    let usage = "xmustard-core parse-coverage <workspace_id> <report_path> [run_id] [issue_id]";
    let workspace_id = need(&mut args, usage)?;
    let report_path = need(&mut args, usage)?;
    let run_id = args.next();
    let issue_id = args.next();
    match xmustard_core::verification::parse_coverage_file(
        &PathBuf::from(&report_path),
        &workspace_id,
        run_id.as_deref(),
        issue_id.as_deref(),
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!("parse-coverage failed: {err}"))),
    }
}

fn run_verification_command(mut args: Args) -> CmdResult {
    let usage =
        "xmustard-core run-verification-command <workspace_root> <timeout_seconds> <command>";
    let workspace_root = need(&mut args, usage)?;
    let timeout_seconds = need(&mut args, usage)?;
    let command_text = need(&mut args, usage)?;
    let timeout_seconds = timeout_seconds.parse::<u64>().unwrap_or(30);
    match xmustard_core::verification::run_verification_command(
        &PathBuf::from(&workspace_root),
        &command_text,
        timeout_seconds,
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!(
            "run-verification-command failed: {err}"
        ))),
    }
}

fn run_managed_command(mut args: Args) -> CmdResult {
    let usage =
        "xmustard-core run-managed-command <workspace_root> <timeout_seconds> <program> [args...]";
    let workspace_root = need(&mut args, usage)?;
    let timeout_seconds = need(&mut args, usage)?;
    let program = need(&mut args, usage)?;
    let timeout_seconds = timeout_seconds.parse::<u64>().unwrap_or(30);
    let mut command_args = vec![program];
    command_args.extend(args);
    match xmustard_core::verification::run_managed_command(
        &PathBuf::from(&workspace_root),
        &command_args,
        timeout_seconds,
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!(
            "run-managed-command failed: {err}"
        ))),
    }
}

fn run_verification_profile(mut args: Args) -> CmdResult {
    let usage = "xmustard-core run-verification-profile <workspace_root> <profile_json_path> [run_id] [issue_id]";
    let workspace_root = need(&mut args, usage)?;
    let profile_json_path = need(&mut args, usage)?;
    let run_id = args.next();
    let issue_id = args.next();
    let profile_content = fs::read_to_string(&profile_json_path).map_err(|err| {
        CmdError::failed(format!(
            "run-verification-profile failed to read profile: {err}"
        ))
    })?;
    let profile =
        serde_json::from_str::<xmustard_core::verification::RustVerificationProfileInput>(
            &profile_content,
        )
        .map_err(|err| {
            CmdError::failed(format!(
                "run-verification-profile failed to decode profile: {err}"
            ))
        })?;
    match xmustard_core::verification::run_verification_profile(
        &PathBuf::from(&workspace_root),
        &profile,
        run_id.as_deref(),
        issue_id.as_deref(),
    ) {
        Ok(result) => json(&result),
        Err(err) => Err(CmdError::failed(format!(
            "run-verification-profile failed: {err}"
        ))),
    }
}

fn semantic_search(mut args: Args) -> CmdResult {
    let usage = "xmustard-core semantic-search <root> <pattern> [language] [path_glob] [limit]";
    let root = need(&mut args, usage)?;
    let pattern = need(&mut args, usage)?;
    let language = args.next();
    let path_glob = args.next();
    let limit = args
        .next()
        .and_then(|v| v.parse::<usize>().ok())
        .unwrap_or(50);
    json(&xmustard_core::semantic::run_ast_grep_query(
        &PathBuf::from(root),
        &pattern,
        language.as_deref(),
        path_glob.as_deref(),
        limit,
    ))
}

fn ownership(mut args: Args) -> CmdResult {
    let sub = need(&mut args, "xmustard-core ownership <subsystems|owners> ...")?;
    match sub.as_str() {
        "subsystems" => {
            let usage = "xmustard-core ownership subsystems <root> <workspace_id>";
            let root = need(&mut args, usage)?;
            let ws = need(&mut args, usage)?;
            json(
                &xmustard_core::ownership::build_subsystems(Path::new(&root), &ws)
                    .map_err(|e| CmdError::failed(format!("ownership subsystems: {e}")))?,
            )
        }
        "owners" => {
            let usage = "xmustard-core ownership owners <root> <path>";
            let root = need(&mut args, usage)?;
            let path = need(&mut args, usage)?;
            json(&xmustard_core::ownership::likely_owners(
                Path::new(&root),
                &path,
            ))
        }
        other => Err(CmdError::new(
            2,
            format!("unknown ownership subcommand: {other}"),
        )),
    }
}

/// A leading `--identity-key=K`: the repository identity the caller observed for this
/// graph read. The code index answers only when it was brought to that identity; else
/// the legacy graph for the current tree does (`symbolgraph::query_source_for`). Only
/// the first argument is looked at, so a query or symbol is never taken for the flag.
fn identity_flag(args: Args) -> (Option<String>, Args) {
    let mut v: Vec<String> = args.collect();
    let key = v
        .first()
        .and_then(|a| a.strip_prefix("--identity-key="))
        .map(str::to_string);
    if key.is_some() {
        v.remove(0);
    }
    (key.filter(|k| !k.is_empty()), v.into_iter())
}

fn search(args: Args) -> CmdResult {
    let usage = "xmustard-core search [--identity-key=K] [--offset=N] [--path-glob=GLOB] \
                 [--lang=LANG] [--mode=hybrid|text|exact|regex|intent] [--metric=cosine|dot|euclidean] [--rev=R] \
                 [--max-lines=N] [--max-bytes=N] [--timeout-ms=N] [--intent-fixture=PATH] [--intent-question=ID] \
                 <root> <workspace_id> <query> [limit] [seed]";
    let (key, args) = identity_flag(args);
    // `--name=value` flags lead; the first other argument ends them, so a query or seed
    // symbol that looks like a flag is never read as one.
    let mut flags: Vec<String> = args.collect();
    let lead = flags.iter().take_while(|a| a.starts_with("--")).count();
    let mut args = flags.split_off(lead).into_iter();
    let (mut offset, mut path_glob) = (0usize, None::<String>);
    let (mut lang, mut mode) = (None::<String>, None::<String>);
    let mut metric = None::<String>;
    let (mut max_lines, mut max_bytes, mut timeout_ms) = (0usize, 0u64, 0u64);
    let mut rev = None::<String>;
    let (mut intent_fixture, mut intent_question) = (None::<String>, None::<String>);
    for flag in flags {
        match flag.split_once('=') {
            Some(("--offset", n)) => {
                offset = n
                    .parse()
                    .map_err(|_| CmdError::new(2, format!("search: bad --offset {n}\n{usage}")))?
            }
            Some(("--path-glob", g)) => path_glob = Some(g.to_string()),
            Some(("--lang", l)) => lang = Some(l.to_string()),
            Some(("--mode", m)) => mode = Some(m.to_string()),
            Some(("--metric", m)) => metric = Some(m.to_string()),
            Some(("--rev", r)) => rev = Some(r.to_string()),
            Some(("--intent-fixture", p)) => intent_fixture = Some(p.to_string()),
            Some(("--intent-question", q)) => intent_question = Some(q.to_string()),
            Some(("--max-lines", n)) => {
                max_lines = n.parse().map_err(|_| {
                    CmdError::new(2, format!("search: bad --max-lines {n}\n{usage}"))
                })?
            }
            Some(("--max-bytes", n)) => {
                max_bytes = n.parse().map_err(|_| {
                    CmdError::new(2, format!("search: bad --max-bytes {n}\n{usage}"))
                })?
            }
            Some(("--timeout-ms", n)) => {
                timeout_ms = n.parse().map_err(|_| {
                    CmdError::new(2, format!("search: bad --timeout-ms {n}\n{usage}"))
                })?
            }
            _ => {
                return Err(CmdError::new(
                    2,
                    format!("search: unknown flag {flag}\n{usage}"),
                ));
            }
        }
    }
    let mode = match mode.as_deref() {
        None | Some("hybrid") => SearchMode::Hybrid,
        Some("text") => SearchMode::Text,
        Some("exact") => SearchMode::Exact,
        Some("regex") => SearchMode::Regex,
        Some("intent") => SearchMode::Intent,
        Some(other) => {
            return Err(CmdError::new(
                2,
                format!("search: bad --mode {other}\n{usage}"),
            ));
        }
    };
    // A metric outside the closed set is a usage refusal (exit 2), never a silent cosine.
    let metric = DistanceMetric::parse(metric.as_deref())
        .map_err(|e| CmdError::new(2, format!("search: {e}\n{usage}")))?;
    let root = need(&mut args, usage)?;
    let ws = need(&mut args, usage)?;
    let query = need(&mut args, usage)?;
    // then the limit and an optional seed symbol for the graph-proximity lane
    let limit = args
        .next()
        .and_then(|v| v.parse::<usize>().ok())
        .unwrap_or(25);
    let seed = args.next().filter(|s| !s.trim().is_empty());
    // `rev=` reads a committed tree through Git's object database, never the worktree
    if let Some(rev) = rev.as_deref().filter(|r| !r.trim().is_empty()) {
        let out = if mode.is_scan() {
            let limits = xmustard_core::exactscan::limits(max_lines, max_bytes, timeout_ms)
                .map_err(|e| CmdError::new(2, format!("search: {e}\n{usage}")))?;
            xmustard_core::index::revision::scan_at(
                &PathBuf::from(&root),
                &ws,
                rev,
                &query,
                mode.matcher(),
                &limits,
                path_glob.as_deref(),
                lang.as_deref(),
            )
        } else {
            xmustard_core::index::revision::search_at(
                &PathBuf::from(&root),
                &ws,
                rev,
                &xmustard_core::index::revision::SearchAt {
                    query: &query,
                    path_glob: path_glob.as_deref(),
                    lang: lang.as_deref(),
                    offset,
                    limit,
                },
            )
        };
        // A revision the caller named and Git could not resolve is the caller's input
        // (a 400), not a failure: exit 2 so the Go bridge reports a Refusal with the
        // reason. A repository or Git failure keeps the exit-1 failure path.
        return match out {
            Ok(v) => json(&v),
            Err(e) if e.is_client_input() => Err(CmdError::new(
                xmustard_core::index::revision::REFUSED_EXIT,
                format!("search --rev: {e}"),
            )),
            Err(e) => Err(CmdError::failed(format!("search --rev failed: {e}"))),
        };
    }
    // The provider the Go side selected (WS-N34). `--intent-fixture` names a recorded
    // decision file and `--intent-question` the fixture entry (the question text is the
    // query). Go resolves the switch, the notice, the secret and the fixture's location
    // and bounds; this binary only reads a file it was told is operator-approved. A bad
    // fixture is refused here and answered as `semantic_unavailable` by the library's
    // provider-failure path, never as a refusal of the search: the deterministic hits
    // still stand. With no fixture the lane is the untouched `intent_provider: None`.
    let fixture_provider = match (&intent_fixture, &intent_question) {
        (Some(path), Some(id)) => {
            if id.trim().is_empty() || id.len() > 64 {
                None
            } else {
                xmustard_core::intent::FixtureProvider::from_file(Path::new(path)).ok()
            }
        }
        _ => None,
    };
    let intent_question = fixture_provider
        .as_ref()
        .map(|_| xmustard_core::intent::Question {
            id: intent_question.clone().unwrap_or_default(),
            text: query.clone(),
        });
    // The row's wall-clock bound (WS-N34) is enforced around the provider for one query.
    let deadline_provider = fixture_provider.as_ref().map(|provider| {
        xmustard_core::intent::DeadlineProvider::new(provider, INTENT_QUERY_BUDGET)
    });
    json(&xmustard_core::search::search(
        &PathBuf::from(root),
        &ws,
        key.as_deref(),
        &query,
        &xmustard_core::search::SearchOptions {
            limit,
            offset,
            seed: seed.as_deref(),
            path_glob: path_glob.as_deref(),
            lang: lang.as_deref(),
            mode,
            metric,
            scan_lines: max_lines,
            scan_bytes: max_bytes,
            scan_timeout_ms: timeout_ms,
            // The read size is the core's own; only a test forces a smaller one. Spelled
            // out rather than left to `..Default::default()` because this literal is the
            // one place a new `SearchOptions` field can break the CLI: a field added to
            // the struct and to the library tests left THIS binary uncompilable, and only
            // a `--lib` test run had been green.
            scan_slice: None,
            intent_provider: deadline_provider
                .as_ref()
                .map(|p| p as &dyn xmustard_core::intent::DecisionProvider),
            intent_question: intent_question.as_ref(),
            // the hidden lane-ablation switch (EVAL-NL); unset, every lane runs
            lanes: xmustard_core::search::LaneSwitch::from_env(),
        },
    ))
}

/// The wall-clock bound on one intent query's provider calls (WS-N34). A provider that
/// answers past it is discarded and the lane degrades, never blocking the search.
const INTENT_QUERY_BUDGET: std::time::Duration = std::time::Duration::from_millis(2_000);

fn repo_key(mut args: Args) -> CmdResult {
    // The repaired source identity (same key as graph-cache invalidation), plus the
    // directories git ignores as a whole (`ignored_dirs`) for the Go identity cache's
    // fingerprint. Always succeeds with JSON; failures are `identity_complete=false`
    // plus `limitations`, never a partial key presented as complete.
    let root = need(&mut args, "xmustard-core repo-key <root>")?;
    json(&xmustard_core::indexcache::repo_key_identity(
        &PathBuf::from(root),
    ))
}

fn wiki(mut args: Args) -> CmdResult {
    let usage = "xmustard-core wiki <root> <workspace_id>";
    let root = need(&mut args, usage)?;
    let ws = need(&mut args, usage)?;
    json(
        &xmustard_core::wiki::generate_wiki(&PathBuf::from(root), &ws)
            .map_err(|e| CmdError::failed(format!("wiki: {e}")))?,
    )
}

/// Dispatch the `goal` subcommand family over the durable goal runtime.
/// JSON reads are returned as JSON; Markdown projections are returned verbatim.
fn run_goal_command(mut args: Args) -> CmdResult {
    use xmustard_core::goalruntime as goal;

    fn read_json_request<T: serde::de::DeserializeOwned>(path: &str) -> Result<T, CmdError> {
        let content = fs::read_to_string(path).map_err(|err| {
            CmdError::failed(format!("goal: failed to read request {path}: {err}"))
        })?;
        serde_json::from_str::<T>(&content).map_err(|err| {
            CmdError::failed(format!("goal: failed to decode request {path}: {err}"))
        })
    }

    /// Read a request from standard input. The approval request carries the
    /// approver's raw bearer token, so it is never written to a file: a temp file
    /// another process of the same user can read, or a file a crash leaves behind,
    /// would break the WS-57 guarantee that a presence-only token stays out of
    /// anything an agent process can read (WS-N27).
    fn read_json_stdin<T: serde::de::DeserializeOwned>(what: &str) -> Result<T, CmdError> {
        use std::io::Read;
        let mut content = String::new();
        std::io::stdin()
            .read_to_string(&mut content)
            .map_err(|err| {
                CmdError::failed(format!(
                    "goal: failed to read the {what} request from stdin: {err}"
                ))
            })?;
        serde_json::from_str::<T>(&content).map_err(|err| {
            CmdError::failed(format!(
                "goal: failed to decode the {what} request from stdin: {err}"
            ))
        })
    }

    let sub = need(
        &mut args,
        "xmustard-core goal <list|get|create|iterate|status|approve|ledger|context|lint> ...",
    )?;
    match sub.as_str() {
        "list" => {
            let usage = "xmustard-core goal list <data_dir> <workspace_id>";
            let data_dir = need(&mut args, usage)?;
            let workspace_id = need(&mut args, usage)?;
            let goals = goal::list_goals(Path::new(&data_dir), &workspace_id).map_err(goal_fail)?;
            json(&goals)
        }
        "get" => {
            let usage = "xmustard-core goal get <data_dir> <workspace_id> <goal_id>";
            let data_dir = need(&mut args, usage)?;
            let workspace_id = need(&mut args, usage)?;
            let goal_id = need(&mut args, usage)?;
            let record =
                goal::get_goal(Path::new(&data_dir), &workspace_id, &goal_id).map_err(goal_fail)?;
            json(&record)
        }
        "create" => {
            let usage = "xmustard-core goal create <data_dir> <workspace_id> <request_json_path>";
            let data_dir = need(&mut args, usage)?;
            let workspace_id = need(&mut args, usage)?;
            let request_path = need(&mut args, usage)?;
            let request: goal::GoalCreateRequest = read_json_request(&request_path)?;
            let (record, report) = goal::create_goal(Path::new(&data_dir), &workspace_id, &request)
                .map_err(goal_fail)?;
            json(&serde_json::json!({
                "goal": record,
                "slop": report,
            }))
        }
        "iterate" => {
            let usage = "xmustard-core goal iterate <data_dir> <workspace_id> <goal_id> <request_json_path>";
            let data_dir = need(&mut args, usage)?;
            let workspace_id = need(&mut args, usage)?;
            let goal_id = need(&mut args, usage)?;
            let request_path = need(&mut args, usage)?;
            let request: goal::GoalIterationAppendRequest = read_json_request(&request_path)?;
            let (record, report) =
                goal::append_iteration(Path::new(&data_dir), &workspace_id, &goal_id, &request)
                    .map_err(goal_fail)?;
            json(&serde_json::json!({
                "iteration": record,
                "slop": report,
            }))
        }
        "approve" => {
            // The approver is authenticated from a bearer token, never asserted as a
            // name: a plain string was a second, unchecked path to `complete`
            // (WS-N27). The request JSON is `{"token": "...", "token_source":
            // "file|terminal|environment|bearer", "note": "..."}` read from standard
            // input: it holds a raw token, so it never goes through a file another
            // process could read or a crash could leave behind.
            let usage = "xmustard-core goal approve <data_dir> <workspace_id> <goal_id> (request JSON on stdin)";
            let data_dir = need(&mut args, usage)?;
            let workspace_id = need(&mut args, usage)?;
            let goal_id = need(&mut args, usage)?;
            let request: serde_json::Value = read_json_stdin("approval")?;
            let token = request
                .get("token")
                .and_then(|v| v.as_str())
                .unwrap_or_default()
                .to_string();
            let token_source = request
                .get("token_source")
                .and_then(|v| v.as_str())
                .unwrap_or("file")
                .to_string();
            let note = request
                .get("note")
                .and_then(|v| v.as_str())
                .unwrap_or_default()
                .to_string();
            let record = goal::approve_goal(
                Path::new(&data_dir),
                &workspace_id,
                &goal_id,
                &token,
                &token_source,
                &note,
            )
            .map_err(goal_fail)?;
            json(&record)
        }
        "status" => {
            let usage = "xmustard-core goal status <data_dir> <workspace_id> <goal_id> <status> [skip_reason]";
            let data_dir = need(&mut args, usage)?;
            let workspace_id = need(&mut args, usage)?;
            let goal_id = need(&mut args, usage)?;
            let status_raw = need(&mut args, usage)?;
            let skip_reason = args.next().unwrap_or_default();
            let status = goal::GoalStatus::parse(&status_raw).map_err(goal_fail)?;
            let record = goal::update_status(
                Path::new(&data_dir),
                &workspace_id,
                &goal_id,
                status,
                &skip_reason,
            )
            .map_err(goal_fail)?;
            json(&record)
        }
        "ledger" => {
            let usage = "xmustard-core goal ledger <data_dir> <workspace_id> <goal_id>";
            let data_dir = need(&mut args, usage)?;
            let workspace_id = need(&mut args, usage)?;
            let goal_id = need(&mut args, usage)?;
            let markdown = goal::read_ledger(Path::new(&data_dir), &workspace_id, &goal_id)
                .map_err(goal_fail)?;
            Ok(Output::Text(markdown))
        }
        "context" => {
            let usage = "xmustard-core goal context <data_dir> <workspace_id> <goal_id>";
            let data_dir = need(&mut args, usage)?;
            let workspace_id = need(&mut args, usage)?;
            let goal_id = need(&mut args, usage)?;
            let packet = goal::build_context_packet(Path::new(&data_dir), &workspace_id, &goal_id)
                .map_err(goal_fail)?;
            Ok(Output::Text(packet))
        }
        "lint" => {
            let usage = "xmustard-core goal lint <data_dir> <workspace_id> <goal_id>";
            let data_dir = need(&mut args, usage)?;
            let workspace_id = need(&mut args, usage)?;
            let goal_id = need(&mut args, usage)?;
            let report = goal::lint_goal(Path::new(&data_dir), &workspace_id, &goal_id)
                .map_err(goal_fail)?;
            json(&report)
        }
        other => Err(CmdError::new(
            2,
            format!("unknown goal subcommand: {other}"),
        )),
    }
}

/// Exit code 3 marks a guardrail/gate refusal and 4 a missing goal, so callers can
/// branch on them.
fn goal_exit_code(err: &xmustard_core::goalruntime::GoalError) -> i32 {
    use xmustard_core::goalruntime::GoalError;
    match err {
        GoalError::CompletionBlocked(_) | GoalError::SlopBlocked(_) => 3,
        GoalError::NotFound(_) => 4,
        _ => 1,
    }
}

fn goal_fail(err: xmustard_core::goalruntime::GoalError) -> CmdError {
    CmdError::new(goal_exit_code(&err), format!("goal: {err}"))
}

/// `changetrack <fingerprint|index|drift|changed-since|working-changes> ...` —
/// gitnexus-style repo change tracking.
fn run_changetrack_command(mut args: Args) -> CmdResult {
    use xmustard_core::changetrack as ct;

    let sub = need(
        &mut args,
        "xmustard-core changetrack <fingerprint|index|drift|changed-since|working-changes|companions> ...",
    )?;
    match sub.as_str() {
        "companions" => {
            // C-COMPANIONS: the files that usually change with <path>..., from Git
            // history; resident, so `serve` keeps its LRU between calls
            let usage = "xmustard-core changetrack companions [--head=REV] [--cache-only] [--top-relative] [--timeout-ms=N] [--allow-shallow] <root> <path>...";
            let mut head = None;
            let mut cache_only = false;
            let mut top_relative = false;
            let mut budget = None;
            let mut allow_shallow = false;
            let mut rest = Vec::new();
            let mut flags_done = false;
            for a in args {
                if !flags_done && a == "--" {
                    flags_done = true;
                } else if !flags_done && a == "--cache-only" {
                    cache_only = true;
                } else if !flags_done && a == "--top-relative" {
                    // the paths are relative to the repository's top level (ground's
                    // working changes, as `git status` lists them)
                    top_relative = true;
                } else if !flags_done && let Some(ms) = a.strip_prefix("--timeout-ms=") {
                    // the whole read's budget, for a caller that waits less than 60 s
                    let ms: u64 = ms.parse().map_err(|_| {
                        CmdError::new(2, format!("changetrack companions: bad {a}"))
                    })?;
                    budget = Some(std::time::Duration::from_millis(ms));
                } else if !flags_done && a == "--allow-shallow" {
                    // the co-change evaluation's pinned-depth fixtures only
                    allow_shallow = true;
                } else if !flags_done && let Some(h) = a.strip_prefix("--head=") {
                    head = Some(h.to_string());
                } else if !flags_done && a.starts_with("--") {
                    return Err(CmdError::new(
                        2,
                        format!("changetrack companions: unknown flag {a}"),
                    ));
                } else {
                    flags_done = true;
                    rest.push(a);
                }
            }
            let mut rest = rest.into_iter();
            let root = rest.next().ok_or_else(|| CmdError::usage(usage))?;
            let paths: Vec<String> = rest.collect();
            json(&xmustard_core::companions::companions(
                &xmustard_core::companions::Query {
                    root: Path::new(&root),
                    paths: &paths,
                    top_relative,
                    budget,
                    head: head.as_deref().filter(|h| !h.is_empty()),
                    cache_only,
                    allow_shallow,
                },
                xmustard_core::serve::resident_companions(),
            ))
        }
        "fingerprint" => {
            let root = need(&mut args, "xmustard-core changetrack fingerprint <root>")?;
            match ct::compute_fingerprint(Path::new(&root)) {
                Ok(fingerprint) => json(&fingerprint),
                Err(err) => Err(CmdError::failed(format!(
                    "changetrack fingerprint failed: {err}"
                ))),
            }
        }
        "index" => {
            let usage = "xmustard-core changetrack index <data_dir> <root> <workspace_id> [--reason=registration|first_ground|head_changed|admin] [--stage]";
            let data_dir = need(&mut args, usage)?;
            let root = need(&mut args, usage)?;
            let ws = need(&mut args, usage)?;
            // an explicit rebaseline unless the caller names the automatic trigger;
            // --stage leaves it beside the baseline for the caller to record and publish
            let (mut reason, mut stage) = (ct::BaselineReason::Admin, false);
            for flag in args {
                match flag.as_str() {
                    "--stage" => stage = true,
                    other => {
                        reason = other
                            .strip_prefix("--reason=")
                            .and_then(ct::BaselineReason::parse)
                            .ok_or_else(|| CmdError::usage(usage))?
                    }
                }
            }
            match ct::rebaseline_summary(Path::new(&data_dir), Path::new(&root), &ws, reason, stage)
            {
                Ok(summary) => json(&summary),
                Err(err) => Err(CmdError::failed(format!("changetrack index failed: {err}"))),
            }
        }
        "drift" => {
            let usage = "xmustard-core changetrack drift <data_dir> <root> <workspace_id>";
            let data_dir = need(&mut args, usage)?;
            let root = need(&mut args, usage)?;
            let ws = need(&mut args, usage)?;
            json(&ct::detect_drift(
                Path::new(&data_dir),
                Path::new(&root),
                &ws,
            ))
        }
        "changed-since" => {
            let usage = "xmustard-core changetrack changed-since <data_dir> <root> <workspace_id>";
            let data_dir = need(&mut args, usage)?;
            let root = need(&mut args, usage)?;
            let ws = need(&mut args, usage)?;
            json(&ct::changed_since_baseline(
                Path::new(&data_dir),
                Path::new(&root),
                &ws,
            ))
        }
        "working-changes" => {
            let usage =
                "xmustard-core changetrack working-changes <data_dir> <root> <workspace_id>";
            let data_dir = need(&mut args, usage)?;
            let root = need(&mut args, usage)?;
            let ws = need(&mut args, usage)?;
            json(&ct::working_tree_changes(
                Path::new(&data_dir),
                Path::new(&root),
                &ws,
            ))
        }
        "incorporate" => {
            let usage = "xmustard-core changetrack incorporate <data_dir> <root> <workspace_id>";
            let data_dir = need(&mut args, usage)?;
            let root = need(&mut args, usage)?;
            let ws = need(&mut args, usage)?;
            match ct::record_incorporation(Path::new(&data_dir), Path::new(&root), &ws) {
                Ok(events) => json(&events),
                Err(err) => Err(CmdError::failed(format!(
                    "changetrack incorporate failed: {err}"
                ))),
            }
        }
        "lineage" => {
            let usage = "xmustard-core changetrack lineage <data_dir> <workspace_id> <path>";
            let data_dir = need(&mut args, usage)?;
            let ws = need(&mut args, usage)?;
            let path = need(&mut args, usage)?;
            json(&ct::file_lineage(Path::new(&data_dir), &ws, &path))
        }
        other => Err(CmdError::new(
            2,
            format!("unknown changetrack subcommand: {other}"),
        )),
    }
}

/// `symbolgraph <build|hotspots|blast-radius|...> ...` — the semantic symbol graph.
/// The read-only queries run on the code index's snapshot when the root has an index
/// (resident when serving) and on the legacy graph otherwise (see
/// `symbolgraph::query_source`); impact, impact-file, trace, changes, cluster-of and
/// edit-location carry freshness and coverage. `--name=value` flags lead the positional
/// arguments (after `--identity-key`), so a symbol that looks like a flag is never read
/// as one.
fn run_symbolgraph_command(mut args: Args) -> CmdResult {
    use xmustard_core::index::{detect_changes, impact, trace};
    use xmustard_core::symbolgraph as sg;

    let sub = need(
        &mut args,
        "xmustard-core symbolgraph <build|hotspots|clusters|cluster-of|coverage|impact|impact-file|occurrences|plan|trace|changes|resolve|blast-radius|find-symbol|overview|context|edit-location|complexity-breakdown> [--identity-key=K] [--name=value ...] ...",
    )?;
    let (key, args) = identity_flag(args);
    let mut rest: Vec<String> = args.collect();
    let lead = rest.iter().take_while(|a| a.starts_with("--")).count();
    let flags: Vec<String> = rest.drain(..lead).collect();
    let mut args = rest.into_iter();
    let source = |root: &str, ws: &str| sg::query_source_for(Path::new(root), ws, key.as_deref());
    let usage = |rest: &str| {
        format!(
            "xmustard-core symbolgraph {sub} [--identity-key=K] [--name=value ...] <root> <workspace_id>{rest}"
        )
    };
    let failed = |e: String| CmdError::failed(format!("symbolgraph {sub}: {e}"));
    let bad_flag = |e: String| CmdError::new(2, format!("symbolgraph {sub}: {e}"));
    let takes_flags = matches!(
        sub.as_str(),
        "impact"
            | "trace"
            | "changes"
            | "find-symbol"
            | "overview"
            | "context"
            | "occurrences"
            | "plan"
            | "edit-location"
            | "complexity-breakdown"
    );
    if !takes_flags && !flags.is_empty() {
        return Err(bad_flag(format!(
            "takes no flags (got {})",
            flags.join(" ")
        )));
    }
    match sub.as_str() {
        "build" => {
            let u = usage("");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            json(&sg::build_symbol_graph(Path::new(&root), &ws))
        }
        "coverage" => {
            // ground's coverage block: the per-language support counts search, explain
            // and impact report, without the loss list, from the same source they read
            // (the code index's snapshot when the root has one, else the legacy graph)
            let u = usage("");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            // with the freshness of the source it came from: the snapshot generation,
            // the watcher state and the last index run's counters (WS-15), and the
            // import-cycle summary (PAR-IMP-08; null on the legacy graph)
            let src = source(&root, &ws);
            let freshness = src.freshness(std::iter::empty());
            let cycles = match src.import_cycles() {
                Some(Ok(summary)) => serde_json::to_value(summary).unwrap_or_default(),
                Some(Err(e)) => serde_json::json!({ "error": e }),
                None => serde_json::Value::Null,
            };
            // one index-status payload (WS-N20): files/chunks/symbols for the generation
            // that answered, with provenance and observed_at, unknown as null. Advisory
            // when the legacy graph answered, whose symbol counts are its own build's,
            // not an indexed generation's. Built before `cov` moves out of `src`.
            let index_status = match src.index() {
                Some(opened) => xmustard_core::index::status::for_opened(opened),
                None => xmustard_core::index::status::advisory(),
            };
            let cov = src.coverage;
            json(&serde_json::json!({
                "complete": cov.complete,
                "languages": cov.languages,
                "import_cycles": cycles,
                "freshness": freshness,
                "index_status": index_status,
            }))
        }
        "clusters" => {
            let u = usage("");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let src = source(&root, &ws);
            json(&src.graph.clusters().map_err(failed)?)
        }
        "cluster-of" => {
            let u = usage(" <path>");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let path = need(&mut args, &u)?;
            let src = source(&root, &ws);
            let cluster = src.graph.cluster_of(&path).map_err(failed)?;
            let (freshness, coverage) = src.annotate([path.as_str()]);
            json(&serde_json::json!({
                "path": path,
                "cluster": cluster,
                "freshness": freshness,
                "coverage": coverage,
            }))
        }
        "impact" => {
            let u = usage(" <symbol|uid|path> [max_depth]");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let symbol = need(&mut args, &u)?;
            let mut q = impact::Query::new(&symbol);
            // the positional depth of earlier callers, then the flags
            let depth = args.next().map(|d| format!("--max-depth={d}"));
            q.apply_flags(depth.into_iter().chain(flags))
                .map_err(bad_flag)?;
            let src = source(&root, &ws);
            let out = src.impact(&q).map_err(failed)?;
            let paths: Vec<&str> = out
                .defined_in
                .iter()
                .map(String::as_str)
                .chain(
                    out.by_depth
                        .iter()
                        .flat_map(|t| t.items.iter().flatten().map(|i| i.path.as_str())),
                )
                // every affected flow's entry, listed or past the cut, shaped the flow
                // risk threshold
                .chain(out.affected_flow_entry_paths.iter().map(String::as_str))
                .collect();
            annotated(&out, src.annotate(paths))
        }
        "impact-file" => {
            // impact(path=): the file-level walk; the caller confines the path to the
            // root, and it is only looked up in the graph
            let u = usage(" <path> [max_depth]");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let path = need(&mut args, &u)?;
            let depth = args
                .next()
                .and_then(|v| v.parse::<usize>().ok())
                .unwrap_or(4);
            let src = source(&root, &ws);
            let mut out = src.graph.file_impact(&path, depth).map_err(failed)?;
            let start = out.found.then_some(&out.path);
            let paths = start
                .into_iter()
                .chain(out.impacted.iter().map(|i| &i.path));
            (out.freshness, out.coverage) = src.annotate(paths.map(String::as_str));
            json(&out)
        }
        "trace" => {
            let u = usage(" <from_symbol> <to_symbol>");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let from = need(&mut args, &u)?;
            let to = need(&mut args, &u)?;
            let mut q = trace::TraceQuery::new(&from, &to);
            q.apply_flags(flags).map_err(bad_flag)?;
            let src = source(&root, &ws);
            let out = src.trace(&q).map_err(failed)?;
            let paths = out.path.iter().map(String::as_str);
            annotated(&out, src.annotate(paths))
        }
        "changes" => {
            let u = usage(" (with --scope=unstaged|staged|all|compare|commit|range)");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let (scope, flags): (Vec<String>, Vec<String>) =
                flags.into_iter().partition(|f| f.starts_with("--scope="));
            let scope = scope
                .last()
                .and_then(|f| f.strip_prefix("--scope="))
                .ok_or_else(|| CmdError::usage(&u))?;
            let scope = xmustard_core::gitdiff::Scope::parse(scope).ok_or_else(|| {
                bad_flag(format!(
                    "--scope: use one of {}",
                    xmustard_core::gitdiff::scope_names()
                        .collect::<Vec<_>>()
                        .join(", ")
                ))
            })?;
            let mut q = detect_changes::ChangesQuery::new(scope);
            q.apply_flags(flags).map_err(bad_flag)?;
            let canonical = fs::canonicalize(&root).map_err(|e| failed(format!("{root}: {e}")))?;
            let cfg = xmustard_core::index::config::IndexConfig::load(&canonical)
                .map_err(|e| failed(format!("config: {e}")))?;
            // ground's broken_callers read the code index's reference table: without an
            // index there is none, and building the legacy graph would buy nothing
            if q.severed_only && !xmustard_core::index::reader::exists(Path::new(&root)) {
                return json(&serde_json::json!({
                    "severed_callers_total": null,
                    "severed_callers_unknown": "the root has no code index, so there is no reference table to read severed callers from",
                }));
            }
            let src = if q.severed_only {
                // the reference table answers or nothing does: an index brought to another
                // identity is read and reported stale below, never swapped for the legacy
                // graph, which has no references and costs a whole-tree parse
                sg::query_source_for(Path::new(&root), &ws, None)
            } else {
                source(&root, &ws)
            };
            if q.severed_only
                && let Some(why) = severed_stale(src.index(), key.as_deref())
            {
                return json(&serde_json::json!({
                    "severed_callers_total": null,
                    "severed_callers_unknown": why,
                    "freshness": src.freshness(std::iter::empty()),
                }));
            }
            let mut out = Err(detect_changes::DetectError::Failed(
                "the graph was not walked".into(),
            ));
            src.graph.with_walk_graph(&mut |g| {
                out = detect_changes::detect(&canonical, &cfg, &q, g, &src.coverage.loss_counts);
            });
            // a refusal exits 2, which the Go side answers as the caller's error (400)
            let out = out.map_err(|e| match e {
                detect_changes::DetectError::Refused(why) => bad_flag(why),
                detect_changes::DetectError::Failed(why) => failed(why),
            })?;
            // the diff's files, and every affected flow's entry (listed or past the cut): a
            // flow the walk counted shaped the flow risk, so an edit to its entry is named
            let paths = out.changed_files.iter().map(|f| f.path.as_str()).chain(
                out.affected
                    .iter()
                    .flat_map(|a| a.affected_flow_entry_paths.iter().map(String::as_str)),
            );
            annotated(&out, src.annotate(paths))
        }
        "hotspots" => {
            let u = usage(" [limit]");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let limit = args
                .next()
                .and_then(|v| v.parse::<usize>().ok())
                .unwrap_or(20);
            let src = source(&root, &ws);
            json(&src.graph.hotspots(limit).map_err(failed)?)
        }
        "find-symbol" => {
            // search mode=symbol (WS-36): a name path, paged and ranked
            let u = usage(&format!(" <name_path> (flags: {})", FIND_FLAGS.join(", ")));
            let flags = NavFlags::parse(&flags, FIND_FLAGS, &u)?;
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let query = need(&mut args, &u)?;
            use xmustard_core::index::namepath::{self as np, FindOptions, Kinds, Lookup};
            let lookup = Lookup {
                find: FindOptions {
                    substring: flags.on("substring"),
                    kinds: Kinds::parse(flags.get("kinds")),
                    path_glob: Some(flags.get("path-glob")),
                },
                depth: flags.num("depth", 0, &u)?,
                include_body: flags.on("include-body"),
                include_info: flags.on("include-info"),
                max_matches: flags.num("max-matches", np::DEFAULT_MAX_MATCHES as u32, &u)? as usize,
                offset: flags.num("offset", 0, &u)? as usize,
            };
            let src = source(&root, &ws);
            json(&np::answer(&src, &ws, &query, &lookup).map_err(|e| CmdError::new(2, e))?)
        }
        "overview" => {
            // explain path= (WS-36): a file's or directory's outline
            let u = usage(" <path> (flags: depth)");
            let flags = NavFlags::parse(&flags, &["depth"], &u)?;
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let path = need(&mut args, &u)?;
            let src = source(&root, &ws);
            let depth = flags.num("depth", 1, &u)?;
            json(&xmustard_core::index::overview::answer(&src, &ws, &path, depth).map_err(failed)?)
        }
        "complexity-breakdown" => {
            // the resident explain symbol='s child (H-COMPLEX): one callable's complexity
            // breakdown, the file's text on stdin, parsed here so the service never loads
            // the grammar
            // (the index's parse bounds as flags, so the windows are the index's)
            use xmustard_core::index::extract::{
                DEFAULT_MAX_PARSE_BYTES, DEFAULT_MAX_SEGMENTED_BYTES, ParseBounds,
            };
            let u = "xmustard-core symbolgraph complexity-breakdown [--max-parse-bytes=N] [--max-segmented-bytes=N] <lang> <start_byte> <end_byte> (file text on stdin)";
            let flags = NavFlags::parse(&flags, &["max-parse-bytes", "max-segmented-bytes"], u)?;
            let bound = |name: &str, default: usize| match flags.get(name) {
                "" => Ok(default),
                v => v.parse::<usize>().map_err(|_| CmdError::usage(u)),
            };
            let bounds = ParseBounds::new(
                bound("max-parse-bytes", DEFAULT_MAX_PARSE_BYTES)?,
                bound("max-segmented-bytes", DEFAULT_MAX_SEGMENTED_BYTES)?,
            );
            let lang = need(&mut args, u)?;
            let byte = |s: String| s.parse::<u32>().map_err(|_| CmdError::usage(u));
            let start = byte(need(&mut args, u)?)?;
            let end = byte(need(&mut args, u)?)?;
            let mut text = String::new();
            std::io::Read::read_to_string(&mut std::io::stdin(), &mut text)
                .map_err(|e| failed(format!("stdin: {e}")))?;
            json(&xmustard_core::index::context::breakdown_wire(
                &lang, start, end, &text, bounds,
            ))
        }
        "context" => {
            // explain symbol= (WS-36): a symbol's references in both directions
            // (--edges-only: the edges and their envelope, no file read and no complexity;
            // the task search's neighbour lane, C-FRAMES.2)
            let u = usage(" <name_path|uid> (flags: chain-depth, include-content, edges-only)");
            let flags = NavFlags::parse(
                &flags,
                &["chain-depth", "include-content", "edges-only"],
                &u,
            )?;
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let target = need(&mut args, &u)?;
            let src = source(&root, &ws);
            let chain_depth = flags.num("chain-depth", 0, &u)?;
            json(
                &xmustard_core::index::context::answer(
                    &src,
                    &ws,
                    &target,
                    chain_depth,
                    flags.on("include-content"),
                    flags.on("edges-only"),
                )
                .map_err(|e| CmdError::new(2, e))?,
            )
        }
        "edit-location" => {
            // issue-to-edit-location prediction (WS-N18, PAR-RET-10): the ranked,
            // capped, deterministic candidates over the code index for one issue text
            use xmustard_core::index::editloc;
            let u = usage(" <issue_text> (flag: limit)");
            let parsed = NavFlags::parse(&flags, &["limit"], &u)?;
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let issue_text = need(&mut args, &u)?;
            let limit = parsed.num("limit", editloc::MAX_CANDIDATES as u32, &u)? as usize;
            let src = source(&root, &ws);
            json(&editloc::answer(&src, &ws, &issue_text, limit).map_err(|e| CmdError::new(2, e))?)
        }
        "occurrences" => {
            // impact op= (WS-59d, PAR-IMP-03): the symbol-level occurrences of a name
            use xmustard_core::index::occurrences;
            let u = usage(" <name_path|uid> (flags: op, limit, cursor)");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let target = need(&mut args, &u)?;
            let mut q = occurrences::Query::new(&target, "refs");
            q.apply_flags(flags).map_err(bad_flag)?;
            let src = source(&root, &ws);
            json(&occurrences::answer(&src, &ws, &q).map_err(|e| CmdError::new(2, e))?)
        }
        "plan" => {
            // impact op=rename|delete (WS-59f, PAR-IMP-09): a read-only refactor plan
            use xmustard_core::index::plan;
            let u = usage(" <name_path|uid> (flags: op, new-name, limit, cursor)");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let target = need(&mut args, &u)?;
            let mut q = plan::Query::new(&target, "rename");
            q.apply_flags(flags).map_err(bad_flag)?;
            let src = source(&root, &ws);
            json(&plan::answer(&src, &ws, &q).map_err(|e| CmdError::new(2, e))?)
        }
        "resolve" => {
            // memory anchors (WS-27): the declarations of the names a memory mentions,
            // from the source search and impact read
            let u = usage(" <name>...");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let names: Vec<String> = args.collect();
            if names.is_empty() {
                return Err(CmdError::usage(u));
            }
            let src = source(&root, &ws);
            json(&sg::resolve_names(src.graph.as_ref(), &names).map_err(failed)?)
        }
        "blast-radius" => {
            let u = usage(" <symbol>");
            let root = need(&mut args, &u)?;
            let ws = need(&mut args, &u)?;
            let symbol = need(&mut args, &u)?;
            json(&sg::blast_radius(Path::new(&root), &ws, &symbol))
        }
        other => Err(CmdError::new(
            2,
            format!("unknown symbolgraph subcommand: {other}"),
        )),
    }
}

/// The flags `symbolgraph find-symbol` takes.
const FIND_FLAGS: &[&str] = &[
    "offset",
    "max-matches",
    "path-glob",
    "kinds",
    "depth",
    "substring",
    "include-body",
    "include-info",
];

/// The leading `--name[=value]` flags of a navigation subcommand (the symbolgraph
/// command splits them off before the positionals); a flag the subcommand does not take
/// is a usage error.
struct NavFlags(std::collections::HashMap<String, String>);

impl NavFlags {
    fn parse(flags: &[String], known: &[&str], usage: &str) -> Result<NavFlags, CmdError> {
        let mut out = std::collections::HashMap::new();
        for f in flags {
            let f = f.trim_start_matches("--");
            let (name, value) = f.split_once('=').unwrap_or((f, "true"));
            if !known.contains(&name) {
                return Err(CmdError::usage(format!("{usage} (unknown flag --{name})")));
            }
            out.insert(name.to_string(), value.to_string());
        }
        Ok(NavFlags(out))
    }

    fn get(&self, name: &str) -> &str {
        self.0.get(name).map_or("", String::as_str)
    }

    fn on(&self, name: &str) -> bool {
        self.get(name) == "true"
    }

    fn num(&self, name: &str, default: u32, usage: &str) -> Result<u32, CmdError> {
        match self.0.get(name) {
            None => Ok(default),
            Some(v) => v
                .parse()
                .map_err(|_| CmdError::usage(format!("{usage} (--{name} must be a number)"))),
        }
    }
}

/// Why ground's broken_callers cannot be read from `index` (the code index that
/// answers, None when none does) for a read that observed the repository identity
/// `key`, or None when they can. The severed callers are the references in files
/// outside the diff, so they are exact only while the index holds those files as they
/// are now: brought to the identity the read observed (the orchestrator refreshes it
/// first, waiting a bounded time) and at HEAD. Otherwise a file that changed since the
/// index generation and is not in the diff keeps its stale references, which name
/// callers that are gone and miss new ones (C-SEVERED.1).
fn severed_stale(
    index: Option<&xmustard_core::index::reader::Opened>,
    key: Option<&str>,
) -> Option<String> {
    use xmustard_core::index::envelope::Status;
    let Some(o) = index else {
        return Some(
            "the code index could not be read, so there is no reference table to read severed callers from"
                .into(),
        );
    };
    let short = |c: &str| c.get(..12).unwrap_or(c).to_string();
    let rel = &o.relation;
    if rel.status != Status::Current {
        let behind = rel
            .behind_by
            .map(|n| format!(" by {n} commit(s)"))
            .unwrap_or_default();
        return Some(format!(
            "the code index is {}{behind} against HEAD (indexed commit {}, HEAD {}): files changed since it was built are not in its references",
            rel.status.versioned(),
            fallback(short(&rel.indexed_commit), "none"),
            fallback(short(&rel.head), "none"),
        ));
    }
    if let Some(k) = key
        && k != o.meta.identity_key
    {
        return Some(
            "the code index was not brought to this read's repository identity (its refresh is still running, was refused or failed): files edited since it was built are not in its references"
                .into(),
        );
    }
    None
}

fn fallback(s: String, none: &str) -> String {
    if s.is_empty() { none.to_string() } else { s }
}

/// `out` as JSON with the freshness and coverage of the source that answered.
fn annotated<T: serde::Serialize>(
    out: &T,
    (freshness, coverage): (
        Option<xmustard_core::index::envelope::Freshness>,
        Option<xmustard_core::symbolgraph::CoverageSummary>,
    ),
) -> CmdResult {
    let mut v = serde_json::to_value(out).map_err(|e| CmdError::failed(e.to_string()))?;
    v["freshness"] = serde_json::to_value(freshness).unwrap_or_default();
    v["coverage"] = serde_json::to_value(coverage).unwrap_or_default();
    json(&v)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn strings(v: &[&str]) -> Vec<String> {
        v.iter().map(|s| s.to_string()).collect()
    }

    /// Every resident invocation the Go bridge sends through `runCoreCtx`, including
    /// all nine-tool query paths, with the first argument for command families.
    const GO_WORKER_CALLS: &[(&str, &[&str])] = &[
        ("scan-signals", &[]),
        ("build-repo-map", &[]),
        ("semantic-impact", &[]),
        ("path-symbols", &[]),
        ("explain-path", &[]),
        ("normalize-diagnostics", &[]),
        ("archive-diagnostics-payload", &[]),
        ("link-diagnostic-symbol", &[]),
        ("normalize-lsp-definition", &[]),
        ("normalize-lsp-references", &[]),
        ("normalize-lsp-document-symbols", &[]),
        ("normalize-lsp-workspace-symbols", &[]),
        ("parse-coverage-lcov", &[]),
        ("parse-coverage", &[]),
        ("symbolgraph", &["hotspots"]),
        ("symbolgraph", &["impact"]),
        ("symbolgraph", &["impact-file"]),
        ("symbolgraph", &["trace"]),
        ("symbolgraph", &["clusters"]),
        ("symbolgraph", &["cluster-of"]),
        ("symbolgraph", &["coverage"]),
        ("symbolgraph", &["find-symbol"]),
        ("symbolgraph", &["overview"]),
        ("symbolgraph", &["context"]),
        ("symbolgraph", &["edit-location"]),
        ("symbolgraph", &["resolve"]),
        ("changetrack", &["fingerprint"]),
        ("changetrack", &["drift"]),
        ("changetrack", &["changed-since"]),
        ("changetrack", &["working-changes"]),
        // C-COMPANIONS: resident, so `serve` keeps the companions LRU ground reads
        ("changetrack", &["companions"]),
        ("changetrack", &["incorporate"]),
        ("changetrack", &["lineage"]),
        ("ownership", &["subsystems"]),
        ("ownership", &["owners"]),
        ("search", &[]),
        ("repo-key", &[]),
        ("wiki", &[]),
    ];

    /// rust-core/go-calls.txt: every call code reachable from an api-go main makes
    /// (`called`) and the commands kept without one (`kept ... -- reason`).
    /// TestCoreCallManifestMatchesGoSources (api-go/internal/rustcore) holds the file
    /// to the Go sources, so this list cannot drift from what Go calls.
    const GO_CALL_MANIFEST: &str = include_str!("../../go-calls.txt");

    /// (kind, subcommand, family member) for each line of the manifest.
    fn go_call_manifest() -> Vec<(&'static str, &'static str, Option<&'static str>)> {
        GO_CALL_MANIFEST
            .lines()
            .map(str::trim)
            .filter(|line| !line.is_empty() && !line.starts_with('#'))
            .map(|line| {
                let (spec, reason) = match line.split_once(" -- ") {
                    Some((spec, reason)) => (spec, Some(reason.trim())),
                    None => (line, None),
                };
                let words: Vec<&str> = spec.split_whitespace().collect();
                let ok = match (words.first().copied(), reason) {
                    (Some("called"), None) => true,
                    (Some("kept"), Some(reason)) => !reason.is_empty(),
                    _ => false,
                };
                assert!(ok && (2..=3).contains(&words.len()), "go-calls.txt: {line}");
                (words[0], words[1], words.get(2).copied())
            })
            .collect()
    }

    #[test]
    fn go_called_commands_exist() {
        let manifest = go_call_manifest();
        assert!(
            manifest
                .iter()
                .filter(|(kind, ..)| *kind == "called")
                .count()
                >= 30,
            "go-calls.txt lost its calls"
        );
        for (kind, name, member) in manifest {
            let entry = dispatch::find(COMMANDS, name).unwrap_or_else(|| {
                panic!("go-calls.txt lists `{kind} {name}`, but COMMANDS has no {name}")
            });
            // A member alone never has the rest of its arguments, so a handler that
            // knows it answers with its usage line instead of running.
            if let Some(member) = member
                && let Err(err) = (entry.run)(strings(&[member]).into_iter())
            {
                assert_ne!(
                    err.message,
                    format!("unknown {name} subcommand: {member}"),
                    "go-calls.txt lists `{kind} {name} {member}`"
                );
            }
        }
    }

    #[test]
    fn subcommands_without_a_caller_stay_removed() {
        // WS-25 removed these: no Go caller, no script caller.
        for name in [
            "swarm",
            "bench",
            "lsp-references",
            "lsp-definition",
            "lsp-implementation",
            "lsp-type-definition",
            "lsp-rename",
        ] {
            assert!(dispatch::find(COMMANDS, name).is_none(), "{name}");
        }
        let sg = dispatch::find(COMMANDS, "symbolgraph").unwrap();
        for sub in ["build-lsp", "flow"] {
            let err = (sg.run)(strings(&[sub, "/r", "ws"]).into_iter()).unwrap_err();
            assert_eq!(
                err.message,
                format!("unknown symbolgraph subcommand: {sub}")
            );
        }
    }

    #[test]
    fn every_go_worker_call_is_resident() {
        for (name, args) in GO_WORKER_CALLS {
            let entry = dispatch::find(COMMANDS, name)
                .unwrap_or_else(|| panic!("{name} missing from COMMANDS"));
            assert!(
                entry.resident_for(&strings(args)),
                "{name} {args:?} must be resident: the Go worker path sends it"
            );
        }
    }

    #[test]
    fn process_spawning_commands_stay_one_shot() {
        for name in [
            "lsp-document-symbols",
            "lsp-hover",
            "run-verification-command",
            "run-managed-command",
            "run-verification-profile",
            "goal",
            "semantic-search",
        ] {
            let entry = dispatch::find(COMMANDS, name).unwrap();
            assert!(!entry.is_resident(), "{name} must stay one-shot");
        }
        let sg = dispatch::find(COMMANDS, "symbolgraph").unwrap();
        for sub in ["build", "blast-radius"] {
            assert!(!sg.resident_for(&strings(&[sub, "/r", "ws"])), "{sub}");
        }
        let ct = dispatch::find(COMMANDS, "changetrack").unwrap();
        assert!(!ct.resident_for(&strings(&["index", "/d", "/r", "ws"])));
    }

    #[test]
    fn table_names_are_unique() {
        let mut names: Vec<&str> = COMMANDS.iter().map(|c| c.name).collect();
        names.sort_unstable();
        let before = names.len();
        names.dedup();
        assert_eq!(before, names.len(), "duplicate subcommand in COMMANDS");
        assert!(
            dispatch::find(COMMANDS, "serve").is_none(),
            "serve is the worker entry point, not a table command"
        );
    }

    #[test]
    fn handlers_report_usage_instead_of_exiting() {
        // Every handler returns a usage error (never exits the process) when its
        // required arguments are missing.
        for entry in COMMANDS {
            let err = (entry.run)(Vec::new().into_iter())
                .expect_err("a handler with no arguments must fail");
            assert_eq!(err.code, 2, "{}: {}", entry.name, err.message);
            assert!(
                err.message.starts_with("usage: "),
                "{}: {}",
                entry.name,
                err.message
            );
        }
    }

    #[test]
    fn approve_reads_its_request_from_stdin_and_takes_no_path() {
        // The approval request holds a raw bearer token, so it must not be a file
        // argument (WS-N27 review, round 4). With the three positionals missing, the
        // usage names standard input rather than a request path.
        let entry = dispatch::find(COMMANDS, "goal").unwrap();
        let err = (entry.run)(strings(&["approve"]).into_iter()).unwrap_err();
        assert_eq!(err.code, 2, "{}", err.message);
        assert!(
            err.message.starts_with("usage: xmustard-core goal approve"),
            "{}",
            err.message
        );
        assert!(
            err.message.contains("stdin"),
            "the usage must name standard input: {}",
            err.message
        );
        assert!(
            !err.message.contains("_path"),
            "the request is not a path argument: {}",
            err.message
        );
    }

    #[test]
    fn unknown_family_subcommands_fail_with_code_two() {
        for name in ["symbolgraph", "changetrack", "ownership", "goal"] {
            let entry = dispatch::find(COMMANDS, name).unwrap();
            let err = (entry.run)(strings(&["nope"]).into_iter()).unwrap_err();
            assert_eq!(err.code, 2);
            assert_eq!(err.message, format!("unknown {name} subcommand: nope"));
        }
    }

    #[test]
    fn numeric_argument_errors_keep_their_messages() {
        let entry = dispatch::find(COMMANDS, "link-diagnostic-symbol").unwrap();
        let err = (entry.run)(strings(&["ws", "a.rs", "x", "2", "fp", "c.json"]).into_iter())
            .unwrap_err();
        assert_eq!(err.code, 2);
        assert!(
            err.message
                .starts_with("link-diagnostic-symbol invalid start_line: "),
            "{}",
            err.message
        );
    }
}
