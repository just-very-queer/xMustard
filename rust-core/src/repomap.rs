use crate::index::lang::Lang;
use crate::treesitter;
use chrono::Utc;
use regex::Regex;
use serde::{Deserialize, Serialize};
use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::fs;
use std::path::Path;
use std::sync::LazyLock;
use walkdir::{DirEntry, WalkDir};

const REPO_MAP_KEY_FILE_PATTERNS: &[(&str, &str)] = &[
    ("AGENTS.md", "guide"),
    ("CONVENTIONS.md", "guide"),
    ("README.md", "guide"),
    ("pyproject.toml", "config"),
    ("package.json", "config"),
    ("tsconfig.json", "config"),
    ("vite.config.ts", "config"),
    ("vite.config.js", "config"),
    ("frontend/src/App.tsx", "entry"),
];

/// `repo_map_file_role`, exported for the revision read (WS-52): an explain at a
/// revision names the same role a working-tree explain does, without reading disk.
pub fn public_file_role(relative_path: &str) -> Option<&'static str> {
    repo_map_file_role(relative_path)
}

fn repo_map_file_role(relative_path: &str) -> Option<&'static str> {
    if let Some((_, role)) = REPO_MAP_KEY_FILE_PATTERNS
        .iter()
        .find(|(pattern, _)| relative_path == *pattern)
    {
        return Some(role);
    }
    // Only scannable sources are counted; among them, test and fixture code alike is
    // "test" (the repo map has no fixture role). A blob or golden file under
    // `testdata/` or `tests/` is not a test file and is skipped like any other.
    if !should_scan_file(relative_path) {
        return None;
    }
    if crate::index::testkind::is_test_path(relative_path) {
        Some("test")
    } else {
        Some("source")
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq, PartialOrd, Ord)]
pub struct RustRepoMapDirectoryRecord {
    pub path: String,
    pub file_count: usize,
    pub source_file_count: usize,
    pub test_file_count: usize,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq, PartialOrd, Ord)]
pub struct RustRepoMapFileRecord {
    pub path: String,
    pub role: String,
    pub size_bytes: Option<u64>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RustRepoMapSummary {
    pub workspace_id: String,
    pub root_path: String,
    pub total_files: usize,
    pub source_files: usize,
    pub test_files: usize,
    pub top_extensions: BTreeMap<String, usize>,
    pub top_directories: Vec<RustRepoMapDirectoryRecord>,
    pub key_files: Vec<RustRepoMapFileRecord>,
    pub generated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RustRepoChangeRecord {
    pub path: String,
    pub status: String,
    pub scope: String,
    pub previous_path: Option<String>,
    #[serde(default)]
    pub staged: bool,
    #[serde(default)]
    pub unstaged: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RustChangedSymbolRecord {
    pub path: String,
    pub symbol: String,
    pub kind: String,
    pub line_start: Option<usize>,
    pub line_end: Option<usize>,
    #[serde(default)]
    pub enclosing_scope: Option<String>,
    pub evidence_source: String,
    pub semantic_status: Option<String>,
    pub selection_reason: String,
    pub change_scopes: Vec<String>,
    pub change_statuses: Vec<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RustPathSymbolRecord {
    pub path: String,
    pub symbol: String,
    pub kind: String,
    pub line_start: Option<usize>,
    pub line_end: Option<usize>,
    pub enclosing_scope: Option<String>,
    pub evidence_source: String,
    pub reason: Option<String>,
    pub score: i32,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RustFileSymbolSummaryMaterializationRecord {
    pub workspace_id: String,
    pub path: String,
    pub language: Option<String>,
    pub parser_language: Option<String>,
    pub symbol_source: String,
    pub symbol_count: usize,
    pub summary_json: BTreeMap<String, serde_json::Value>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RustSymbolMaterializationRecord {
    pub workspace_id: String,
    pub path: String,
    pub symbol: String,
    pub kind: String,
    pub language: Option<String>,
    pub line_start: Option<usize>,
    pub line_end: Option<usize>,
    pub enclosing_scope: Option<String>,
    pub signature_text: Option<String>,
    pub symbol_text: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RustPathSymbolsResult {
    pub workspace_id: String,
    pub path: String,
    pub symbol_source: String,
    pub parser_language: Option<String>,
    pub evidence_source: String,
    pub selection_reason: String,
    pub symbols: Vec<RustPathSymbolRecord>,
    pub file_summary_row: RustFileSymbolSummaryMaterializationRecord,
    pub symbol_rows: Vec<RustSymbolMaterializationRecord>,
    pub warnings: Vec<String>,
    pub generated_at: String,
    /// Symbols the extractor found before the display limit was applied.
    #[serde(default)]
    pub total_symbols: usize,
    /// True when `symbols` omits some: the display limit or the per-file extraction
    /// bound cut the list.
    #[serde(default)]
    pub symbols_truncated: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RustCodeExplainerResult {
    pub workspace_id: String,
    pub path: String,
    pub role: String,
    pub line_count: usize,
    pub import_count: usize,
    pub detected_symbols: Vec<String>,
    pub symbol_source: String,
    pub parser_language: Option<String>,
    pub evidence_source: String,
    pub selection_reason: String,
    pub summary: String,
    pub hints: Vec<String>,
    pub warnings: Vec<String>,
    pub generated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RustImpactPathRecord {
    pub path: String,
    pub reason: String,
    pub derivation_source: String,
    pub score: i32,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RustSemanticImpactReport {
    pub workspace_id: String,
    pub changed_symbols: Vec<RustChangedSymbolRecord>,
    pub likely_affected_files: Vec<RustImpactPathRecord>,
    pub likely_affected_tests: Vec<RustImpactPathRecord>,
    pub derivation_source: String,
    pub warnings: Vec<String>,
    pub generated_at: String,
}

pub fn build_repo_map(
    root_path: &Path,
    workspace_id: &str,
) -> Result<RustRepoMapSummary, std::io::Error> {
    let mut extension_counts: HashMap<String, usize> = HashMap::new();
    let mut top_level: HashMap<String, RustRepoMapDirectoryRecord> = HashMap::new();
    let mut key_files: Vec<RustRepoMapFileRecord> = Vec::new();
    let mut discovered_key_paths: HashSet<String> = HashSet::new();

    let mut total_files = 0usize;
    let mut source_files = 0usize;
    let mut test_files = 0usize;

    let mut visit = |relative: &str, path: &Path| {
        if should_ignore_relative_path(relative) {
            return;
        }

        let Some(role) = repo_map_file_role(relative) else {
            return;
        };
        total_files += 1;
        let top_dir = relative
            .split('/')
            .next()
            .filter(|_| relative.contains('/'))
            .unwrap_or(".")
            .to_string();

        let is_source = should_scan_file(relative);
        let is_test = role == "test";

        {
            let entry = top_level
                .entry(top_dir)
                .or_insert(RustRepoMapDirectoryRecord {
                    path: String::new(),
                    file_count: 0,
                    source_file_count: 0,
                    test_file_count: 0,
                });
            if entry.path.is_empty() {
                entry.path = if relative.contains('/') {
                    relative.split('/').next().unwrap_or(".").to_string()
                } else {
                    ".".to_string()
                };
            }
            entry.file_count += 1;
            if is_source {
                entry.source_file_count += 1;
            }
            if is_test {
                entry.test_file_count += 1;
            }
        }

        if is_source {
            source_files += 1;
            let ext_key = Path::new(relative)
                .extension()
                .and_then(|value| value.to_str())
                .map(|ext| format!(".{ext}"))
                .unwrap_or_else(|| {
                    Path::new(relative)
                        .file_name()
                        .and_then(|name| name.to_str())
                        .unwrap_or_default()
                        .to_string()
                });
            *extension_counts.entry(ext_key).or_insert(0) += 1;
        }
        if is_test {
            test_files += 1;
        }

        crate::passcount::note(crate::passcount::Pass::FilesStatted, 1);
        let size_bytes = fs::metadata(path).ok().map(|meta| meta.len());
        for (pattern, role) in REPO_MAP_KEY_FILE_PATTERNS {
            if relative == *pattern && !discovered_key_paths.contains(relative) {
                discovered_key_paths.insert(relative.to_string());
                key_files.push(RustRepoMapFileRecord {
                    path: relative.to_string(),
                    role: (*role).to_string(),
                    size_bytes,
                });
            }
        }
        if is_test && !discovered_key_paths.contains(relative) && key_files.len() < 12 {
            discovered_key_paths.insert(relative.to_string());
            key_files.push(RustRepoMapFileRecord {
                path: relative.to_string(),
                role: "test".to_string(),
                size_bytes,
            });
        }
    };
    for_each_repo_map_file(root_path, &mut visit);

    let mut top_directories: Vec<RustRepoMapDirectoryRecord> = top_level.into_values().collect();
    top_directories.sort_by(|left, right| {
        right
            .source_file_count
            .cmp(&left.source_file_count)
            .then(right.file_count.cmp(&left.file_count))
            .then(left.path.cmp(&right.path))
    });
    top_directories.truncate(8);

    let mut extension_items: Vec<(String, usize)> = extension_counts.into_iter().collect();
    extension_items.sort_by(|left, right| right.1.cmp(&left.1).then(left.0.cmp(&right.0)));
    extension_items.truncate(8);
    let top_extensions = extension_items.into_iter().collect();

    Ok(RustRepoMapSummary {
        workspace_id: workspace_id.to_string(),
        root_path: root_path.to_string_lossy().to_string(),
        total_files,
        source_files,
        test_files,
        top_extensions,
        top_directories,
        key_files: key_files.into_iter().take(12).collect(),
        generated_at: Utc::now().to_rfc3339(),
    })
}

pub fn build_semantic_impact(
    root_path: &Path,
    workspace_id: &str,
    changes: &[RustRepoChangeRecord],
) -> Result<RustSemanticImpactReport, std::io::Error> {
    let symbols = derive_changed_symbols(root_path, changes);
    let changed_paths = changes
        .iter()
        .filter(|item| item.status != "deleted")
        .map(|item| item.path.clone())
        .collect::<Vec<_>>();
    let (affected_files, affected_tests) =
        rank_affected_paths(root_path, &changed_paths, &symbols)?;
    let mut warnings = Vec::new();
    if !changed_paths.is_empty() && symbols.is_empty() {
        warnings.push(
            "Rust semantic core did not derive symbol-level context for the changed paths."
                .to_string(),
        );
    }
    Ok(RustSemanticImpactReport {
        workspace_id: workspace_id.to_string(),
        changed_symbols: symbols,
        likely_affected_files: affected_files,
        likely_affected_tests: affected_tests,
        derivation_source: "rust_semantic_core".to_string(),
        warnings,
        generated_at: Utc::now().to_rfc3339(),
    })
}

/// Display limit for the `path-symbols` contract.
pub const PATH_SYMBOLS_DISPLAY_LIMIT: usize = 32;

pub fn extract_path_symbols(
    root_path: &Path,
    workspace_id: &str,
    relative_path: &str,
) -> Result<RustPathSymbolsResult, std::io::Error> {
    extract_path_symbols_limited(
        root_path,
        workspace_id,
        relative_path,
        PATH_SYMBOLS_DISPLAY_LIMIT,
    )
}

/// Path symbols with an explicit display limit (`usize::MAX` for every extracted symbol,
/// as signature baselines need).
pub fn extract_path_symbols_limited(
    root_path: &Path,
    workspace_id: &str,
    relative_path: &str,
    display_limit: usize,
) -> Result<RustPathSymbolsResult, std::io::Error> {
    let normalized = relative_path.trim_start_matches("./").replace('\\', "/");
    let path = root_path.join(&normalized);
    let metadata = fs::metadata(&path)?;
    if !metadata.is_file() {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidInput,
            "path-symbols expects a file path",
        ));
    }
    let parser_language = semantic_language_for_path(&normalized);
    let mut warnings = Vec::new();
    if !should_scan_file(&normalized) {
        warnings.push(
            "Rust semantic core does not treat this path as an indexable source file.".to_string(),
        );
    }
    let (symbols_raw, engine, extraction_truncated) =
        extract_symbols_engine(root_path, &normalized);
    let symbol_source = if symbols_raw.is_empty() {
        "none".to_string()
    } else {
        engine.to_string()
    };
    let total_symbols = symbols_raw.len();
    let symbols_truncated = extraction_truncated || total_symbols > display_limit;
    if symbols_truncated {
        warnings.push(format!(
            "Showing {} of {total_symbols}{} extracted symbols.",
            total_symbols.min(display_limit),
            if extraction_truncated { "+" } else { "" }
        ));
    }
    let symbols = symbols_raw
        .into_iter()
        .take(display_limit)
        .map(|item| RustPathSymbolRecord {
            path: item.path,
            symbol: item.symbol,
            kind: item.kind,
            line_start: item.line_start,
            line_end: item.line_end,
            enclosing_scope: item.enclosing_scope.clone(),
            evidence_source: "rust_semantic_core".to_string(),
            reason: Some(
                "Rust semantic core extracted this symbol from the requested path.".to_string(),
            ),
            score: 10,
        })
        .collect::<Vec<_>>();
    let symbol_source = normalize_symbol_source(&symbol_source);
    let file_summary_row = build_file_symbol_summary(
        workspace_id,
        &normalized,
        parser_language.as_ref(),
        &symbol_source,
        &symbols,
    );
    let symbol_rows = build_symbol_materialization_rows(
        workspace_id,
        &normalized,
        parser_language.as_ref(),
        &symbols,
    );
    if symbols.is_empty() && should_scan_file(&normalized) {
        warnings.push("Rust semantic core found no top-level symbols in this path.".to_string());
    }
    Ok(RustPathSymbolsResult {
        workspace_id: workspace_id.to_string(),
        path: normalized,
        symbol_source,
        parser_language,
        evidence_source: "rust_semantic_core".to_string(),
        selection_reason:
            "Rust semantic core produced on-demand path symbols for the requested file.".to_string(),
        symbols,
        file_summary_row,
        symbol_rows,
        warnings,
        generated_at: Utc::now().to_rfc3339(),
        total_symbols,
        symbols_truncated,
    })
}

pub fn explain_path(
    root_path: &Path,
    workspace_id: &str,
    relative_path: &str,
) -> Result<RustCodeExplainerResult, std::io::Error> {
    let symbols = extract_path_symbols(root_path, workspace_id, relative_path)?;
    let content = crate::symbolgraph::read_repo_file_beneath(root_path, &symbols.path)?;
    let role = repo_map_file_role(&symbols.path)
        .unwrap_or("source")
        .to_string();
    let line_count = content.lines().count();
    let import_count = count_import_like_lines(&content);
    let detected_symbols = symbols
        .symbols
        .iter()
        .take(8)
        .map(|item| item.symbol.clone())
        .collect::<Vec<_>>();
    Ok(RustCodeExplainerResult {
        workspace_id: workspace_id.to_string(),
        path: symbols.path.clone(),
        role: role.clone(),
        line_count,
        import_count,
        detected_symbols: detected_symbols.clone(),
        symbol_source: symbols.symbol_source,
        parser_language: symbols.parser_language,
        evidence_source: symbols.evidence_source,
        selection_reason:
            "Rust semantic core owns code-explainer semantic substrate for this path.".to_string(),
        summary: build_path_explainer_summary(
            &symbols.path,
            &role,
            line_count,
            import_count,
            &detected_symbols,
        ),
        hints: build_path_explainer_hints(&symbols.path, &role),
        warnings: symbols.warnings,
        generated_at: Utc::now().to_rfc3339(),
    })
}

/// Calls `visit` with each file the map counts (root-relative, and its path). In a Git
/// worktree that is Git's own listing of tracked and untracked, not ignored files, so
/// files inside a nested repository (listed by Git as `sub/`) and ignored files are not
/// counted, as the index does not count them (WS-RT2). Outside Git, or when the
/// listing fails, the tree is walked as the index walks a non-Git root: `.gitignore` and
/// `.xmustardignore` files apply top-down, and no directory with its own `.git` is
/// entered. A path the ignore rules cannot decide within their budget is not counted.
fn for_each_repo_map_file(root_path: &Path, visit: &mut dyn FnMut(&str, &Path)) {
    let listing = crate::indexcache::run_git_bounded(
        root_path,
        &[
            "ls-files",
            "-z",
            "--cached",
            "--others",
            "--exclude-standard",
        ],
        crate::indexcache::MAX_GIT_OUTPUT_BYTES,
        crate::indexcache::git_timeout(),
    );
    let Ok(out) = listing else {
        return walk_repo_map_files(root_path, visit);
    };
    let mut last: &[u8] = &[];
    for rec in out.split(|b| *b == 0) {
        // an unmerged path is listed once per stage
        if rec.is_empty() || rec.ends_with(b"/") || rec == last {
            continue;
        }
        last = rec;
        let Ok(relative) = std::str::from_utf8(rec) else {
            continue;
        };
        let path = root_path.join(relative);
        crate::passcount::note(crate::passcount::Pass::FilesStatted, 1);
        if fs::symlink_metadata(&path).is_ok_and(|m| m.is_file()) {
            visit(relative, &path);
        }
    }
}

/// The fallback walk of `for_each_repo_map_file`.
fn walk_repo_map_files(root_path: &Path, visit: &mut dyn FnMut(&str, &Path)) {
    use crate::index::ignore::{DirMemo, Ignore, Verdict};
    let mut ig = Ignore::with_defaults();
    let mut memo = DirMemo::default();
    crate::index::scan::load_dir_ignores(root_path, "", &mut ig);
    let mut it = WalkDir::new(root_path)
        .follow_links(false)
        .sort_by_file_name()
        .into_iter();
    while let Some(entry) = it.next() {
        let Ok(entry) = entry else { continue };
        let Some(relative) = relative_path(root_path, entry.path()).filter(|r| !r.is_empty())
        else {
            continue;
        };
        let is_dir = entry.file_type().is_dir();
        let admitted = !should_skip_entry(root_path, &entry)
            && ig.check(&mut memo, &relative, is_dir) == Verdict::Included;
        match (is_dir, admitted) {
            (true, true) if !crate::indexcache::has_own_git(entry.path()) => {
                crate::index::scan::load_dir_ignores(root_path, &relative, &mut ig)
            }
            (true, _) => it.skip_current_dir(),
            (false, true) if entry.file_type().is_file() => {
                crate::passcount::note(crate::passcount::Pass::FilesListed, 1);
                visit(&relative, entry.path());
            }
            (false, _) => {}
        }
    }
}

fn should_skip_entry(root_path: &Path, entry: &DirEntry) -> bool {
    if entry.depth() == 0 {
        return false;
    }
    let Some(relative) = relative_path(root_path, entry.path()) else {
        return true;
    };
    should_ignore_relative_path(&relative)
}

fn relative_path(root_path: &Path, path: &Path) -> Option<String> {
    let relative = path.strip_prefix(root_path).ok()?;
    Some(relative.to_string_lossy().replace('\\', "/"))
}

fn should_ignore_relative_path(relative_path: &str) -> bool {
    // One exclusion list for the scanner, the repo map and the index (PAR-FRESH-08).
    crate::index::ignore::is_default_excluded(relative_path)
}

pub(crate) fn should_scan_file(relative_path: &str) -> bool {
    if should_ignore_relative_path(relative_path) {
        return false;
    }
    // Single owner of the scannable-source set (XM-PRO-012).
    crate::symbolgraph::is_scannable_source(relative_path)
}

fn semantic_language_for_path(relative_path: &str) -> Option<String> {
    if let Some(lang) = Lang::for_path(relative_path) {
        return Some(lang.name().to_string());
    }
    let ext = Path::new(relative_path)
        .extension()
        .and_then(|value| value.to_str())
        .unwrap_or_default();
    match ext {
        "html" => Some("html".to_string()),
        "css" => Some("css".to_string()),
        "yaml" | "yml" => Some("yaml".to_string()),
        _ => None,
    }
}

fn build_file_symbol_summary(
    workspace_id: &str,
    relative_path: &str,
    parser_language: Option<&String>,
    symbol_source: &str,
    symbols: &[RustPathSymbolRecord],
) -> RustFileSymbolSummaryMaterializationRecord {
    let mut symbol_kinds = BTreeMap::new();
    for item in symbols {
        let entry = symbol_kinds
            .entry(item.kind.clone())
            .or_insert_with(|| serde_json::Value::from(0_u64));
        if let Some(current) = entry.as_u64() {
            *entry = serde_json::Value::from(current + 1);
        }
    }
    let top_symbols = symbols
        .iter()
        .take(8)
        .map(|item| serde_json::Value::from(item.symbol.clone()))
        .collect::<Vec<_>>();
    let enclosing_scopes = symbols
        .iter()
        .filter_map(|item| item.enclosing_scope.clone())
        .collect::<BTreeSet<_>>()
        .into_iter()
        .map(serde_json::Value::from)
        .collect::<Vec<_>>();
    let mut summary_json = BTreeMap::new();
    summary_json.insert(
        "top_symbols".to_string(),
        serde_json::Value::from(top_symbols),
    );
    summary_json.insert(
        "symbol_kinds".to_string(),
        serde_json::Value::Object(symbol_kinds.into_iter().collect()),
    );
    summary_json.insert(
        "enclosing_scopes".to_string(),
        serde_json::Value::from(enclosing_scopes),
    );
    RustFileSymbolSummaryMaterializationRecord {
        workspace_id: workspace_id.to_string(),
        path: relative_path.to_string(),
        language: parser_language.cloned(),
        parser_language: parser_language.cloned(),
        symbol_source: normalize_symbol_source(symbol_source),
        symbol_count: symbols.len(),
        summary_json,
    }
}

fn build_symbol_materialization_rows(
    workspace_id: &str,
    relative_path: &str,
    parser_language: Option<&String>,
    symbols: &[RustPathSymbolRecord],
) -> Vec<RustSymbolMaterializationRecord> {
    symbols
        .iter()
        .map(|item| RustSymbolMaterializationRecord {
            workspace_id: workspace_id.to_string(),
            path: relative_path.to_string(),
            symbol: item.symbol.clone(),
            kind: item.kind.clone(),
            language: parser_language.cloned(),
            line_start: item.line_start,
            line_end: item.line_end,
            enclosing_scope: item.enclosing_scope.clone(),
            signature_text: None,
            symbol_text: None,
        })
        .collect()
}

fn normalize_symbol_source(symbol_source: &str) -> String {
    match symbol_source {
        "tree_sitter" | "regex" | "none" => symbol_source.to_string(),
        _ => "none".to_string(),
    }
}

fn derive_changed_symbols(
    root_path: &Path,
    changes: &[RustRepoChangeRecord],
) -> Vec<RustChangedSymbolRecord> {
    let mut symbols: Vec<RustChangedSymbolRecord> = Vec::new();
    let mut seen: HashMap<String, usize> = HashMap::new();
    for change in changes {
        if change.status == "deleted" {
            continue;
        }
        for mut symbol in extract_symbols_from_file(root_path, &change.path) {
            let key = format!("{}\0{}\0{}", symbol.path, symbol.symbol, symbol.kind);
            if let Some(index) = seen.get(&key).copied() {
                push_unique(&mut symbols[index].change_scopes, change.scope.clone(), 8);
                push_unique(
                    &mut symbols[index].change_statuses,
                    change.status.clone(),
                    8,
                );
                continue;
            }
            symbol.change_scopes = vec![change.scope.clone()];
            symbol.change_statuses = vec![change.status.clone()];
            seen.insert(key, symbols.len());
            symbols.push(symbol);
        }
    }
    symbols
}

fn extract_symbols_engine(
    root_path: &Path,
    relative_path: &str,
) -> (Vec<RustChangedSymbolRecord>, &'static str, bool) {
    if !should_scan_file(relative_path) {
        return (Vec::new(), "none", false);
    }
    let content = match crate::symbolgraph::read_repo_file_beneath(root_path, relative_path) {
        Ok(value) => value,
        Err(_) => return (Vec::new(), "none", false),
    };
    let out = extract_source_symbols(relative_path, &content, treesitter::MAX_SYMBOLS_PER_FILE);
    let engine = match out.engine {
        "tree_sitter" | "regex" => out.engine,
        _ => "none",
    };
    (out.symbols, engine, out.truncated)
}

/// Symbols extracted from one file's text, with how they were extracted.
pub struct SourceSymbols {
    pub symbols: Vec<RustChangedSymbolRecord>,
    /// `tree_sitter` | `regex` | `none` (supported, no symbols) | `excluded_path`
    /// (vendored/generated directory, never extracted) | `unsupported_language`
    pub engine: &'static str,
    /// More than `max` symbols existed; the rest were not extracted.
    pub truncated: bool,
}

/// Extract up to `max` symbols from already-read text, reporting truncation and the
/// extraction engine. The single extraction entry point for indexing.
pub fn extract_source_symbols(relative_path: &str, content: &str, max: usize) -> SourceSymbols {
    if !should_scan_file(relative_path) {
        return SourceSymbols {
            symbols: Vec::new(),
            engine: "excluded_path",
            truncated: false,
        };
    }
    let parsed = treesitter::extract_symbols_limited(relative_path, content, max);
    let parsed_any = parsed.is_some();
    if let Some((symbols, truncated)) = parsed
        && !symbols.is_empty()
    {
        let mapped = symbols
            .into_iter()
            .map(|item| RustChangedSymbolRecord {
                path: relative_path.replace('\\', "/"),
                symbol: item.symbol,
                kind: item.kind,
                line_start: Some(item.line_start),
                line_end: Some(item.line_end),
                enclosing_scope: item.enclosing_scope,
                evidence_source: "rust_semantic_core".to_string(),
                semantic_status: Some("on_demand".to_string()),
                selection_reason: "Rust semantic core extracted this symbol from a changed path."
                    .to_string(),
                change_scopes: Vec::new(),
                change_statuses: Vec::new(),
            })
            .collect();
        return SourceSymbols {
            symbols: mapped,
            engine: "tree_sitter",
            truncated,
        };
    }
    let (fallback, truncated) = extract_symbols_with_regex(relative_path, content, max);
    let grammar = Lang::for_path(relative_path).map(Lang::has_grammar);
    let engine = match (fallback.is_empty(), grammar, parsed_any) {
        (false, ..) => "regex",
        // a language pack without its grammar in this build has no symbol extractor
        (true, Some(false), _) => "unsupported_language",
        // past the parse bounds: only the regexes ran, whatever they found
        (true, Some(true), false) => "regex",
        _ => "none",
    };
    SourceSymbols {
        symbols: fallback,
        engine,
        truncated,
    }
}

fn extract_symbols_from_file(
    root_path: &Path,
    relative_path: &str,
) -> Vec<RustChangedSymbolRecord> {
    extract_symbols_engine(root_path, relative_path).0
}

/// The legacy repo-map fallback patterns (language-agnostic def/class/func/fn forms),
/// compiled once per process (PAR-RT-11: they were compiled per file).
fn legacy_regex_patterns() -> &'static [(Regex, &'static str)] {
    static PATTERNS: LazyLock<Vec<(Regex, &'static str)>> = LazyLock::new(|| {
        [
            (r"^\s*def\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(", "function"),
            (r"^\s*class\s+([A-Za-z_][A-Za-z0-9_]*)\b", "class"),
            (
                r"^\s*func\s+(?:\([^)]+\)\s*)?([A-Za-z_][A-Za-z0-9_]*)\s*\(",
                "function",
            ),
            (
                r"^\s*(?:export\s+)?function\s+([A-Za-z_][A-Za-z0-9_]*)\b",
                "function",
            ),
            (
                r"^\s*(?:export\s+)?class\s+([A-Za-z_][A-Za-z0-9_]*)\b",
                "class",
            ),
            (
                r"^\s*(?:export\s+)?(?:interface|type)\s+([A-Za-z_][A-Za-z0-9_]*)\b",
                "type",
            ),
            (
                r"^\s*(?:pub\s+)?(?:struct|enum|trait)\s+([A-Za-z_][A-Za-z0-9_]*)\b",
                "type",
            ),
            (
                r"^\s*(?:pub\s+)?fn\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(",
                "function",
            ),
        ]
        .into_iter()
        .map(|(re, kind)| (Regex::new(re).expect("legacy pattern compiles"), kind))
        .collect()
    });
    &PATTERNS
}

fn extract_symbols_with_regex(
    relative_path: &str,
    content: &str,
    max: usize,
) -> (Vec<RustChangedSymbolRecord>, bool) {
    let patterns = legacy_regex_patterns();
    let mut out = Vec::new();
    for (index, line) in content.lines().enumerate() {
        if out.len() >= max {
            // another definition line exists past the bound?
            if patterns.iter().any(|(p, _)| p.is_match(line)) {
                return (out, true);
            }
            continue;
        }
        for (pattern, kind) in patterns {
            let Some(captures) = pattern.captures(line) else {
                continue;
            };
            let Some(symbol) = captures.get(1) else {
                continue;
            };
            let line_no = index + 1;
            out.push(RustChangedSymbolRecord {
                path: relative_path.replace('\\', "/"),
                symbol: symbol.as_str().to_string(),
                kind: (*kind).to_string(),
                line_start: Some(line_no),
                line_end: Some(line_no),
                enclosing_scope: None, // regex fallback has no AST parent chain
                evidence_source: "rust_semantic_core".to_string(),
                semantic_status: Some("on_demand".to_string()),
                selection_reason: "Rust semantic core extracted this symbol from a changed path."
                    .to_string(),
                change_scopes: Vec::new(),
                change_statuses: Vec::new(),
            });
            break;
        }
    }
    (out, false)
}

fn rank_affected_paths(
    root_path: &Path,
    changed_paths: &[String],
    symbols: &[RustChangedSymbolRecord],
) -> Result<(Vec<RustImpactPathRecord>, Vec<RustImpactPathRecord>), std::io::Error> {
    let mut tokens = Vec::new();
    for path in changed_paths {
        tokens.extend(path_tokens(path));
    }
    for symbol in symbols {
        push_unique(&mut tokens, symbol.symbol.to_lowercase(), 64);
    }
    let mut files = Vec::new();
    let mut tests = Vec::new();
    let changed: HashSet<&str> = changed_paths.iter().map(|item| item.as_str()).collect();
    for path in candidate_source_paths(root_path, 180) {
        if changed.contains(path.as_str()) {
            continue;
        }
        let score = path_score(&path, &tokens);
        if score == 0 {
            continue;
        }
        let is_test = repo_map_file_role(&path) == Some("test");
        let record = RustImpactPathRecord {
            path,
            reason: "Rust semantic core matched path terms and changed-symbol terms.".to_string(),
            derivation_source: "rust_semantic_core".to_string(),
            score,
        };
        if is_test {
            tests.push(record);
        } else {
            files.push(record);
        }
    }
    sort_impact_paths(&mut files);
    sort_impact_paths(&mut tests);
    files.truncate(10);
    tests.truncate(10);
    Ok((files, tests))
}

fn candidate_source_paths(root_path: &Path, limit: usize) -> Vec<String> {
    let mut out = Vec::new();
    let walker = WalkDir::new(root_path)
        .into_iter()
        .filter_entry(|entry| !should_skip_entry(root_path, entry));
    for entry in walker {
        if out.len() >= limit {
            break;
        }
        let Ok(entry) = entry else {
            continue;
        };
        if !entry.file_type().is_file() {
            continue;
        }
        let Some(relative) = relative_path(root_path, entry.path()) else {
            continue;
        };
        if should_scan_file(&relative) {
            out.push(relative);
        }
    }
    out
}

fn path_tokens(path: &str) -> Vec<String> {
    let mut out = Vec::new();
    let mut current = String::new();
    for ch in path.chars() {
        if ch.is_ascii_alphanumeric() || ch == '_' {
            current.push(ch.to_ascii_lowercase());
        } else {
            if current.len() >= 3 {
                push_unique(&mut out, current.clone(), 16);
            }
            current.clear();
        }
    }
    if current.len() >= 3 {
        push_unique(&mut out, current, 16);
    }
    out
}

fn path_score(path: &str, tokens: &[String]) -> i32 {
    let lower = path.to_lowercase();
    let mut score = 0;
    for token in tokens {
        if token.len() >= 3 && lower.contains(token) {
            score += 2;
        }
    }
    if repo_map_file_role(path) == Some("test") {
        score += 1;
    }
    score
}

fn sort_impact_paths(items: &mut [RustImpactPathRecord]) {
    items.sort_by(|left, right| {
        right
            .score
            .cmp(&left.score)
            .then(left.path.cmp(&right.path))
    });
}

fn count_import_like_lines(content: &str) -> usize {
    content
        .lines()
        .filter(|line| {
            let trimmed = line.trim_start();
            trimmed.starts_with("import ")
                || trimmed.starts_with("from ")
                || trimmed.starts_with("use ")
                || trimmed.starts_with("mod ")
                || trimmed.starts_with("require(")
                || trimmed.starts_with("const ") && trimmed.contains("require(")
        })
        .count()
}

fn build_path_explainer_summary(
    path: &str,
    role: &str,
    line_count: usize,
    import_count: usize,
    symbols: &[String],
) -> String {
    let mut summary = format!(
        "{path} is a {role} file with {line_count} line(s) and {import_count} import/reference line(s)."
    );
    if !symbols.is_empty() {
        summary.push_str(&format!(
            " Rust semantic core detected symbols: {}.",
            symbols
                .iter()
                .take(6)
                .cloned()
                .collect::<Vec<_>>()
                .join(", ")
        ));
    }
    summary
}

fn build_path_explainer_hints(path: &str, role: &str) -> Vec<String> {
    let mut hints = vec![
        "Rust semantic core owns this path explanation contract; Go delivery only forwards it."
            .to_string(),
    ];
    if role == "test" {
        hints.push("Treat this as verification context before modifying runtime code.".to_string());
    } else if path.ends_with(".md") || path.ends_with(".yaml") || path.ends_with(".yml") {
        hints.push(
            "Treat this as guidance/config context and check whether code agrees.".to_string(),
        );
    } else {
        hints.push("Use detected symbols as the first review anchors for this file.".to_string());
    }
    hints
}

fn push_unique(items: &mut Vec<String>, value: String, limit: usize) {
    if value.trim().is_empty() || items.iter().any(|item| item == &value) {
        return;
    }
    if items.len() < limit {
        items.push(value);
    }
}

#[cfg(test)]
mod tests {
    use super::build_repo_map;
    use crate::index::lang::Lang;
    use std::fs;
    use std::path::Path;

    fn write(path: &Path, content: &str) {
        if let Some(parent) = path.parent() {
            fs::create_dir_all(parent).unwrap();
        }
        fs::write(path, content).unwrap();
    }

    #[test]
    fn repomap_ignores_excluded_dirs_and_collects_summary() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path();

        write(&root.join("AGENTS.md"), "# instructions\n");
        write(&root.join("src/app.py"), "print('ok')\n");
        write(
            &root.join("tests/test_app.py"),
            "def test_ok():\n    assert True\n",
        );
        write(&root.join("backend/data/generated.py"), "print('ignore')\n");
        write(&root.join("research/notes.py"), "print('ignore')\n");

        let summary = build_repo_map(root, "workspace-1").unwrap();

        assert_eq!(summary.total_files, 3);
        assert_eq!(summary.source_files, 2);
        assert_eq!(summary.test_files, 1);
        assert!(
            summary
                .key_files
                .iter()
                .any(|item| item.path == "AGENTS.md")
        );
        assert!(
            summary
                .top_directories
                .iter()
                .any(|item| item.path == "src")
        );
    }

    #[test]
    fn repomap_counts_only_repo_understanding_relevant_files() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path();

        write(&root.join("README.md"), "# readme\n");
        write(&root.join("src/app.py"), "print('ok')\n");
        write(
            &root.join("tests/test_app.py"),
            "def test_ok():\n    assert True\n",
        );
        write(&root.join("docs/notes.txt"), "not indexed\n");
        write(&root.join("assets/logo.png"), "png");
        write(&root.join("target/debug.bin"), "bin");

        let summary = build_repo_map(root, "workspace-2").unwrap();

        assert_eq!(summary.total_files, 3);
        assert_eq!(summary.source_files, 2);
        assert_eq!(summary.test_files, 1);
        assert!(
            summary
                .key_files
                .iter()
                .any(|item| item.path == "README.md")
        );
        assert!(
            summary
                .key_files
                .iter()
                .any(|item| item.path == "tests/test_app.py")
        );
    }

    #[test]
    fn semantic_impact_extracts_symbols_and_ranks_related_paths() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path();

        write(
            &root.join("src/app.py"),
            "class ExportService:\n    def export_summary(self):\n        return 'ok'\n",
        );
        write(
            &root.join("tests/test_export.py"),
            "def test_export_summary():\n    assert True\n",
        );

        let report = super::build_semantic_impact(
            root,
            "workspace-3",
            &[super::RustRepoChangeRecord {
                path: "src/app.py".to_string(),
                status: "modified".to_string(),
                scope: "working_tree".to_string(),
                previous_path: None,
                staged: false,
                unstaged: true,
            }],
        )
        .unwrap();

        assert!(
            report
                .changed_symbols
                .iter()
                .any(|item| item.symbol == "ExportService")
        );
        assert!(
            report
                .likely_affected_tests
                .iter()
                .any(|item| item.path == "tests/test_export.py")
        );
        assert_eq!(report.derivation_source, "rust_semantic_core");
    }

    // C-TESTKIND: the repo map counts test code by the one classifier. A blob under
    // `testdata/` is no file of the map, and a production file whose name merely
    // contains "test" is ranked with the files, not the tests.
    #[test]
    fn repomap_and_semantic_impact_classify_tests_by_testkind() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path();

        write(&root.join("src/app.py"), "class ExportService:\n    pass\n");
        write(&root.join("src/test_utils.go"), "package src\n");
        write(
            &root.join("tests/test_app.py"),
            "def test_ok():\n    assert True\n",
        );
        write(&root.join("src/testdata/blob.bin"), "bin");
        write(&root.join("src/__snapshots__/app.snap"), "snap");

        let summary = build_repo_map(root, "workspace-tk").unwrap();
        assert_eq!(summary.total_files, 3, "{summary:?}");
        assert_eq!(summary.source_files, 3);
        assert_eq!(summary.test_files, 1);
        assert!(
            summary
                .key_files
                .iter()
                .all(|item| item.role != "test" || item.path == "tests/test_app.py"),
            "{:?}",
            summary.key_files
        );
        assert_eq!(super::public_file_role("src/testdata/blob.bin"), None);
        assert_eq!(super::public_file_role("src/test_utils.go"), Some("source"));
        assert_eq!(
            super::public_file_role("web/__mocks__/api.ts"),
            Some("test")
        );

        let report = super::build_semantic_impact(
            root,
            "workspace-tk",
            &[super::RustRepoChangeRecord {
                path: "src/app.py".to_string(),
                status: "modified".to_string(),
                scope: "working_tree".to_string(),
                previous_path: None,
                staged: false,
                unstaged: true,
            }],
        )
        .unwrap();
        assert!(
            report
                .likely_affected_files
                .iter()
                .any(|item| item.path == "src/test_utils.go"),
            "{:?}",
            report.likely_affected_files
        );
        assert!(
            report
                .likely_affected_tests
                .iter()
                .all(|item| item.path != "src/test_utils.go"),
            "{:?}",
            report.likely_affected_tests
        );
    }

    #[test]
    fn path_symbols_extracts_requested_file_symbols_with_treesitter() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path();

        write(
            &root.join("src/app.rs"),
            "pub struct Runner {}\n\npub fn launch_runner() {}\n",
        );

        let result = super::extract_path_symbols(root, "workspace-4", "src/app.rs").unwrap();

        assert_eq!(result.workspace_id, "workspace-4");
        assert_eq!(result.path, "src/app.rs");
        assert_eq!(result.symbol_source, "tree_sitter");
        assert_eq!(result.parser_language.as_deref(), Some("rust"));
        assert!(
            result
                .symbols
                .iter()
                .any(|item| item.symbol == "Runner" && item.kind == "type")
        );
        assert!(
            result
                .symbols
                .iter()
                .any(|item| item.symbol == "launch_runner" && item.kind == "function")
        );
        assert_eq!(result.evidence_source, "rust_semantic_core");
        assert_eq!(result.file_summary_row.symbol_source, "tree_sitter");
        assert_eq!(result.symbol_rows.len(), 2);
        assert!(result.file_summary_row.symbol_count >= 2);
    }

    #[test]
    fn legacy_regex_fallback_compiles_once() {
        let first = super::legacy_regex_patterns().as_ptr();
        for _ in 0..1000 {
            assert!(std::ptr::eq(super::legacy_regex_patterns().as_ptr(), first));
        }
        let (symbols, truncated) =
            super::extract_symbols_with_regex("x.lua", "function lua_fn()\nclass K\n", 10);
        assert_eq!(symbols.len(), 2);
        assert!(!truncated);
    }

    #[test]
    fn path_symbols_use_the_python_pack_or_its_regex_fallback() {
        // tree-sitter with the lang-python pack, the legacy regexes without it
        let engine = if Lang::Python.has_grammar() {
            "tree_sitter"
        } else {
            "regex"
        };
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path();

        write(
            &root.join("src/app.py"),
            "class ExportService:\n    def export_summary(self):\n        return 'ok'\n",
        );

        let result = super::extract_path_symbols(root, "workspace-4", "src/app.py").unwrap();

        assert_eq!(result.workspace_id, "workspace-4");
        assert_eq!(result.path, "src/app.py");
        assert_eq!(result.symbol_source, engine);
        assert_eq!(result.parser_language.as_deref(), Some("python"));
        assert!(
            result
                .symbols
                .iter()
                .any(|item| item.symbol == "ExportService" && item.kind == "class")
        );
        assert_eq!(result.file_summary_row.symbol_source, engine);
        assert_eq!(result.file_summary_row.symbol_count, 2);
    }

    #[test]
    fn explain_path_returns_rust_owned_code_explainer_contract() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path();

        write(
            &root.join("src/app.py"),
            "import os\n\nclass ExportService:\n    def export_summary(self):\n        return os.getcwd()\n",
        );

        let result = super::explain_path(root, "workspace-5", "src/app.py").unwrap();

        assert_eq!(result.workspace_id, "workspace-5");
        assert_eq!(result.path, "src/app.py");
        assert_eq!(result.role, "source");
        assert_eq!(result.import_count, 1);
        assert!(
            result
                .detected_symbols
                .iter()
                .any(|item| item == "ExportService")
        );
        assert_eq!(result.evidence_source, "rust_semantic_core");
        assert!(
            result
                .selection_reason
                .contains("code-explainer semantic substrate")
        );
    }
}
