//! Diff-to-symbol change impact (PAR-IMP-06; WS-35; C-CLASSES): the symbols a scoped
//! diff touches, how each changed, whether its contract broke, and what depends on it.
//!
//! The changeset (`changeset`) parses each changed file on both sides of the shared
//! hardened diff and classes its touched symbols: `added`, `removed`, `cosmetic`
//! (comments, docstrings, layout), `body`, `signature` or `moved` (removed in one place
//! and added in another, matched uniquely). A `signature` change, a removed exported
//! symbol and a moved exported symbol whose old place still has importers are a
//! `contract_break` (`true`); a moved exported symbol whose old importers cannot be read
//! is `"unknown"`, never `false`.
//!
//! A changed symbol with both places carries its complexity on both sides (H-COMPLEX:
//! cyclomatic, cognitive and max nesting, measured by the same parse), and
//! `complexity_rise` when its cognitive complexity rose by at least
//! [`changeset::RISE_DELTA`] to at least [`changeset::RISE_FLOOR`]: a flag for review,
//! never a block; `complexity_rises` counts them over the whole diff. Local symbols are
//! not listed, and a named callable declared inside another is its own complexity
//! frame, so an edit inside a nested named callable moves neither its container's
//! numbers nor `complexity_rise` (the impact doc says so).
//!
//! The changed symbols are matched to the graph by path, name and kind, and one upstream
//! walk (impact v2) from all of them but the cosmetic ones gives the dependents by
//! depth, the risk and the completeness envelope; a moved symbol walks from its old
//! place (its node there, or the importers of its old file). Listings are capped (1,000
//! files, 200 parsed files, 500 symbols) and say so with `truncated` and `partial`.
//!
//! **Moves and the contract.** A moved symbol carries `from_path` and `from_line`. Its
//! contract broke when it was exported and its old file still has importers:
//! - outside the diff, by the index: files with an import edge into the old file, any
//!   resolved edge into the symbol's old node, and any resolved edge into its containers
//!   there, through which a member is imported and reached (`import demo.Calc`, `import
//!   { Widget }`, `new Calc()` for a moved `Calc.add`, whose call may not resolve, and
//!   which still stand once a fresh index has dropped the member); when the index no
//!   longer holds the old file, the import rows naming its module path
//!   (`Graph::importers_of_path`);
//! - inside the diff, by its new side: a file that still imports the symbol from the old
//!   module, or imports that module or the symbol's container whole and still names the
//!   symbol; for Go and Java, a file of the old package (directory) that still names it
//!   without an import (Go: the bare name; Java: the name qualified by its container, or
//!   a moved type's name).
//!
//! The index node at the old place counts only when it is the moved symbol: the graph
//! knows a symbol by its short name and kind, so a node is taken only on its exact line,
//! and not when the side the index must not reflect holds a symbol of that name and kind
//! on that line (an index rebuilt after the move finds a same-named sibling, a remaining
//! overload or, within one file, the moved symbol's new node there). The same check
//! guards the node at the new place against a stale index's sibling.
//!
//! A Go symbol moved between files of one package under the same name breaks nothing
//! (the package is the import unit), and neither does a symbol the old file still
//! re-exports from its new place (TS/JS `export { x } from`, `export * from`, Rust `pub
//! use`, Python `from .m import x`); its old importers stay listed. When the importers
//! cannot be read (the legacy graph, a lexically walked language, a language without a
//! module-path rule, a file of the diff that imported the old one and cannot be read, a
//! Go or Java package whose other files may use it without an import while the index no
//! longer holds the old place, or a TS/JS file importing its name, or a specifier ending
//! in the old module's name whole, through a path alias or package specifier the
//! resolver maps to no file), `contract_break` is `"unknown"` and
//! `contract_break_unknown` names the cause, instead of a silent "no break".
//! `old_importers` lists what was found and from which source. The importers of each
//! old file, container and package are read once, however many symbols moved from it.
//!
//! The walk starts from a moved symbol's new node and its old node; when the index no
//! longer holds the old node, from the old importers' files instead.
//!
//! **Severed callers (C-SEVERED.1).** A removed, signature-changed or moved export
//! (its `contract_break` true) lists `severed_callers`: the use references of its old
//! short name in indexed files outside the diff (one indexed `refs` read per symbol,
//! matched through `names.id`), each with its file, line, containing symbol and the
//! resolver's drop causes for that name in that file (`resolve_drops`), at most
//! [`MAX_SEVERED`] listed with the total. A moved symbol's are limited to its old
//! importers' files, since its name still exists at the new place. The index has moved
//! on or not; either way a caller outside the diff kept its references, so a rename,
//! delete or move no longer reports a contract break with zero callers. The rows are a
//! name match (`provenance: name_match`): a namesake's use is listed too, which the
//! drop cause (or its absence) helps tell apart. `severed_callers_total` sums them over
//! every changed symbol, listed or not; null when the graph has no reference table.
//! `severed_callers_unknown` says why the sum is not exact although it is there: the
//! diff listing was cut at [`MAX_FILES`], so the files past the cap were neither excluded
//! as part of the change nor read for their broken exports.
//!
//! The parse runs in a one-shot process (`symbolgraph changes`), not in the resident
//! service: grammars and parse transients leave with it. `--severed-only=true` skips the
//! walk and every per-symbol graph lookup the severed callers do not need (graph match,
//! direct dependents, unmapped files), for `ground`'s `broken_callers`.

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::path::{Path, PathBuf};

use serde::Serialize;

use super::changeset::{self, At, Class, ComplexityDelta, Entry, Retain, SideFacts, Sides};
use super::config::IndexConfig;
use super::facts::{ImportFact, SymbolFact};
use super::impact::{self, Graph};
use super::lang::Lang;
use super::resolve::scope::binding_kind;
use crate::gitdiff::{self, Change, Resolved, Scope};

pub use super::changeset::{MAX_FILES, MAX_PARSED};
/// Changed symbols listed by default and at most.
pub const DEFAULT_SYMBOLS: usize = 200;
pub const MAX_SYMBOLS: usize = 500;
/// Severed callers listed per changed symbol (every one is counted).
pub const MAX_SEVERED: usize = 20;
/// Reference rows of one name read at most: past it the total is a lower bound.
pub const MAX_SEVERED_SCAN: usize = 10_000;

#[derive(Debug, Clone)]
pub struct ChangesQuery {
    pub scope: Scope,
    pub base: Option<String>,
    pub head: Option<String>,
    /// Another checkout of the same repository to diff instead of the root.
    pub worktree: Option<PathBuf>,
    /// Changed symbols listed.
    pub limit: usize,
    /// The walk from the changed symbols (`target` unused; depth 2 by default).
    pub impact: impact::Query,
    /// Skip the walk and the per-symbol graph lookups: only the changed symbols, their
    /// contract and severed callers.
    pub severed_only: bool,
}

impl ChangesQuery {
    pub fn new(scope: Scope) -> ChangesQuery {
        let mut walk = impact::Query::new("");
        walk.max_depth = 2;
        walk.limit = 20;
        ChangesQuery {
            scope,
            base: None,
            head: None,
            worktree: None,
            limit: DEFAULT_SYMBOLS,
            impact: walk,
            severed_only: false,
        }
    }

    /// Apply `--name=value` flags: the scope's own, then impact's.
    pub fn apply_flags<I: IntoIterator<Item = String>>(&mut self, flags: I) -> Result<(), String> {
        let mut rest = Vec::new();
        for flag in flags {
            let Some((name, value)) = flag.strip_prefix("--").and_then(|f| f.split_once('='))
            else {
                return Err(format!("expected --name=value, got {flag:?}"));
            };
            match name {
                "base" => self.base = Some(value.to_string()),
                "head" => self.head = Some(value.to_string()),
                "worktree" => self.worktree = Some(PathBuf::from(value)),
                "symbols" => {
                    self.limit = impact::bounded(value, 1, MAX_SYMBOLS as u64)
                        .map_err(|e| format!("--symbols: {e}"))?
                        as usize
                }
                "severed-only" => {
                    self.severed_only = match value {
                        "true" => true,
                        "false" => false,
                        _ => return Err("--severed-only: use true or false".into()),
                    }
                }
                _ => rest.push(flag),
            }
        }
        self.impact.apply_flags(rest)
    }
}

#[derive(Debug, Clone, Serialize)]
pub struct ChangedFile {
    pub path: String,
    pub change: Change,
    /// Changed symbols found in it.
    pub symbols: usize,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub binary: bool,
    /// Why its symbols were not read, when they were not.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub unparsed: Option<&'static str>,
}

/// The files that still import a moved symbol's old place: outside the diff by the
/// index, inside it by their new side (see the module doc).
#[derive(Debug, Clone, Serialize)]
pub struct OldImporters {
    pub total: usize,
    /// In path order, at most [`MAX_OLD_IMPORTERS`].
    pub paths: Vec<String>,
    /// Where the files outside the diff were read: `graph` (import edges into the old
    /// file, resolved edges into the symbol's old node and into its containers there) or
    /// `imports_table` (the old file is gone from
    /// the index: the import rows naming its module path, an over-approximation for
    /// module-path languages).
    pub source: &'static str,
}

/// Old importers listed per moved symbol.
pub const MAX_OLD_IMPORTERS: usize = 20;

/// A reference outside the diff to a changed symbol's old name (see the module doc).
#[derive(Debug, Clone, Serialize)]
pub struct SeveredCaller {
    pub path: String,
    pub line: u32,
    /// The containing symbol's qualified name and kind; absent at file scope.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub caller: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub caller_kind: Option<String>,
    /// The resolver's drop causes for the name in that file (comma-joined): it could
    /// not bind the reference there.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub drop_cause: Option<String>,
}

/// The severed callers of one changed symbol.
#[derive(Debug, Clone, Serialize)]
pub struct Severed {
    /// Every caller row outside the diff (a lower bound when `truncated`).
    pub total: usize,
    /// In path and line order, at most [`MAX_SEVERED`].
    pub callers: Vec<SeveredCaller>,
    /// `name_match`: the rows match the old name, not a binding to the symbol.
    pub provenance: &'static str,
    /// More than [`MAX_SEVERED_SCAN`] reference rows named it: `total` is a lower bound.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub truncated: bool,
}

/// Whether a changed symbol's contract broke: `true`, `false` or `"unknown"` on the
/// wire (the plan's tri-state, kept wire-compatible with the boolean it extends).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ContractBreak {
    No,
    Yes,
    /// A moved export whose old importers could not be read (`contract_break_unknown`
    /// says why).
    Unknown,
}

impl ContractBreak {
    /// Listing order: breaks, then unknown, then the rest.
    fn rank(self) -> u8 {
        match self {
            ContractBreak::Yes => 0,
            ContractBreak::Unknown => 1,
            ContractBreak::No => 2,
        }
    }
}

impl Serialize for ContractBreak {
    fn serialize<S: serde::Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        match self {
            ContractBreak::No => s.serialize_bool(false),
            ContractBreak::Yes => s.serialize_bool(true),
            ContractBreak::Unknown => s.serialize_str("unknown"),
        }
    }
}

#[derive(Debug, Clone, Serialize)]
pub struct ChangedSymbol {
    /// The qualified name (`Container.name`).
    pub name: String,
    pub kind: String,
    pub path: String,
    /// Its name line on the side it lives on (the old side when removed).
    pub line: u32,
    /// `added`, `removed`, `cosmetic` (signature and body hashes equal: a comment,
    /// docstring or layout edit), `body`, `signature` or `moved`.
    pub change: &'static str,
    /// A moved symbol's old path and name line.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub from_path: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub from_line: Option<u32>,
    /// `true`, `false`, or `"unknown"` for a moved export whose old importers could not
    /// be read.
    pub contract_break: ContractBreak,
    /// `signature` (its signature hash changed), `removed` (an exported symbol went) or
    /// `moved` (an exported symbol left a file that is still imported).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub signature_change: Option<&'static str>,
    /// A moved exported symbol whose old importers could not be read: why (its
    /// `contract_break` is `"unknown"`).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub contract_break_unknown: Option<String>,
    /// A moved exported symbol's old importers outside the diff.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub old_importers: Option<OldImporters>,
    /// The callers outside the diff still naming a broken export's old name (see the
    /// module doc); absent when its contract did not break or the graph has no
    /// reference table.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub severed_callers: Option<Severed>,
    /// Dependents one hop upstream in the graph (callers, importers, subtypes within
    /// the walk's relation types); absent when it has no graph node. A moved symbol
    /// counts them at its old place when the graph still has it there.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub direct_dependents: Option<usize>,
    /// `exact` (same path, name, kind and line), `moved` (same path, name and kind on
    /// another line: the index predates a shift within the file), `from_path` (a moved
    /// symbol found only at its old place), `file` (a language walked on file edges: its
    /// file) or `none` (not in the graph: new since the index generation, or unindexed).
    pub graph_match: &'static str,
    /// The execution flows its graph node is a member of, by the ids `affected` lists them
    /// under (C-FLOWS), read at the place the graph has it (a moved symbol's old place
    /// while the index still holds it); absent when it has no symbol node (`graph_match`
    /// none or file), for a cosmetic change (not walked), or when
    /// `affected.affected_flows` is not a list (no flow index was read, and the
    /// affected walk names the cause). At most [`impact::MAX_AFFECTED_FLOWS`], by id (the
    /// `index flows` rank order); `flows_total` counts them all.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub flows: Option<Vec<u32>>,
    /// Every flow its graph node is a member of, listed in `flows` or not.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub flows_total: Option<usize>,
    /// The symbol node `flows` is read for, kept until the affected walk has run.
    #[serde(skip)]
    flow_node: Option<u32>,
    /// A callable's complexity on both sides of the diff (H-COMPLEX): present when both
    /// places exist and both sides measured it.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub complexity: Option<ComplexityDelta>,
    /// Its cognitive complexity rose by at least `RISE_DELTA` to at least `RISE_FLOOR`:
    /// the edit made it much harder to reason about. A flag, never a block.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub complexity_rise: bool,
}

#[derive(Debug, Clone, Serialize)]
pub struct Changes {
    #[serde(flatten)]
    pub scope: Resolved,
    pub changed_files: Vec<ChangedFile>,
    /// Changed source files for which no symbols could be mapped. Absent when the
    /// graph is the legacy file-only view rather than a code-index snapshot.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub unmapped_files: Option<Vec<String>>,
    /// Number of changed source files for which no symbols could be mapped.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub unmapped_files_total: Option<usize>,
    pub changed_files_total: usize,
    /// Files changed outside the workspace root (the root is a repository subdirectory).
    #[serde(skip_serializing_if = "is_zero")]
    pub outside_root: usize,
    pub changed_symbols: Vec<ChangedSymbol>,
    pub changed_symbols_total: usize,
    pub contract_breaks: usize,
    /// Moved exported symbols whose contract break is unknown (see
    /// `contract_break_unknown`).
    #[serde(skip_serializing_if = "is_zero")]
    pub contract_breaks_unknown: usize,
    /// Changed symbols with `complexity_rise` (counted before the listing cap).
    #[serde(skip_serializing_if = "is_zero")]
    pub complexity_rises: usize,
    /// Severed callers over every changed symbol, listed or not; null when the graph
    /// has no reference table to read them from.
    pub severed_callers_total: Option<usize>,
    /// Why `severed_callers_total` is not exact although it is there (see the module
    /// doc); absent when it is.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub severed_callers_unknown: Option<String>,
    /// One upstream walk from every changed symbol in the graph.
    pub affected: Option<impact::Impact>,
    /// A listing was cut at its cap.
    pub truncated: bool,
    /// Some changed files were not read for symbols (see `notes`).
    pub partial: bool,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub notes: Vec<String>,
    pub generated_at: String,
}

fn is_zero(n: &usize) -> bool {
    *n == 0
}

/// Why [`detect`] gave no answer.
#[derive(Debug)]
pub enum DetectError {
    /// The request names what is not there: a worktree that is not a checkout of the
    /// repository, a revision that names no commit, base and head without a merge base,
    /// or a revision the scope does not take. The message names only what the caller
    /// gave.
    Refused(String),
    Failed(String),
}

impl From<String> for DetectError {
    fn from(e: String) -> Self {
        DetectError::Failed(e)
    }
}

/// Detect the changes of `q` in the repository at `root` (canonical) and map them onto
/// `g`, the graph the workspace's reads use.
pub fn detect<G: Graph + ?Sized>(
    root: &Path,
    cfg: &IndexConfig,
    q: &ChangesQuery,
    g: &G,
    losses: &BTreeMap<String, usize>,
) -> Result<Changes, DetectError> {
    let dir = changeset::checkout(root, q.worktree.as_deref()).map_err(DetectError::Refused)?;
    let r = gitdiff::resolve(&dir, q.scope, q.base.as_deref(), q.head.as_deref())
        .map_err(DetectError::Refused)?;
    let prefix = gitdiff::prefix(&dir)?;
    let has_symbol_snapshot = g.has_symbol_snapshot();
    let mut out = Changes {
        scope: r.clone(),
        changed_files: Vec::new(),
        unmapped_files: has_symbol_snapshot.then(Vec::new),
        unmapped_files_total: has_symbol_snapshot.then_some(0),
        changed_files_total: 0,
        outside_root: 0,
        changed_symbols: Vec::new(),
        changed_symbols_total: 0,
        contract_breaks: 0,
        contract_breaks_unknown: 0,
        complexity_rises: 0,
        severed_callers_total: None,
        severed_callers_unknown: None,
        affected: None,
        truncated: false,
        partial: false,
        notes: Vec::new(),
        generated_at: chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Secs, true),
    };
    let listing = changeset::entries(&dir, &r, &prefix)?;
    out.changed_files_total = listing.total;
    out.outside_root = listing.outside_root;
    out.truncated |= listing.truncated;
    if listing.unreadable > 0 {
        out.partial = true;
        out.notes.push(format!(
            "{} changed file(s) have a name that could not be decoded, so their symbols are missing",
            listing.unreadable
        ));
    }
    let list = listing.entries;

    // the files a language pack reads, parsed up to the cap
    let parse: Vec<(usize, Lang)> = list
        .iter()
        .enumerate()
        .filter_map(|(i, e)| Lang::for_path(&e.rel).map(|l| (i, l)))
        .collect();
    let (read, skipped) = parse.split_at(parse.len().min(MAX_PARSED));
    if !skipped.is_empty() {
        out.partial = true;
        out.notes.push(format!(
            "symbols were read from {} of {} changed source files (cap {MAX_PARSED})",
            read.len(),
            parse.len()
        ));
    }
    let entries: Vec<(&Entry, Lang)> = read.iter().map(|(i, l)| (&list[*i], *l)).collect();
    // the new sides' imports and referenced names tell whether a file of the diff still
    // imports a moved symbol's old place; the old sides' are never read
    let retain_new = Retain {
        imports: true,
        uses: true,
        ..Retain::default()
    };
    let sides = changeset::parse_sides(&dir, &r, &entries, cfg, (Retain::default(), retain_new))?;
    let mut per_file: BTreeMap<usize, (usize, Option<&'static str>)> = BTreeMap::new();
    for ((i, _), (old_f, new_f)) in read.iter().zip(&sides) {
        let e = &list[*i];
        let wanted = (e.change != Change::Added, e.change != Change::Deleted);
        let missing = (wanted.0 && old_f.is_none()) || (wanted.1 && new_f.is_none());
        per_file.insert(*i, (0, missing.then_some("unreadable_or_oversized")));
        out.partial |= missing;
    }
    for (i, _) in skipped {
        per_file.insert(*i, (0, Some("parse_cap")));
    }
    let mut rows: Vec<Row> = changeset::classify(&entries, &sides)
        .into_iter()
        .map(|c| row(&entries, &sides, c))
        .collect();
    for r in &rows {
        if let Some((n, _)) = per_file.get_mut(&read[r.file].0) {
            *n += 1;
        }
    }

    // match to the graph, count direct dependents, walk from all but the cosmetic ones
    let in_diff: BTreeSet<&str> = list.iter().map(|e| e.rel.as_str()).collect();
    let mut seeds = BTreeSet::new();
    // per old TS/JS file, the names its moved symbols are known by (their own and their
    // containers'), which an import through a path alias may name
    let mut alias_names: HashMap<String, BTreeSet<String>> = HashMap::new();
    for r in &rows {
        if let (Some(from), Some((q, true, lang))) = (&r.sym.from_path, &r.from)
            && lang.is_js_family()
        {
            let names = alias_names.entry(from.clone()).or_default();
            names.extend(q.split('.').map(str::to_string));
        }
    }
    let mut moves = Moves::new(g, &in_diff, &list, &entries, &sides, alias_names);
    for r in &mut rows {
        if r.class == Class::Moved {
            moves.place(r, &q.impact, !q.severed_only, &mut seeds)?;
            continue;
        }
        if q.severed_only {
            // a removed or re-signed export's contract and severed callers need no graph
            // node: only the walk and the dependents do
            continue;
        }
        let s = &mut r.sym;
        if let Some((node, how)) = graph_node(g, &s.name, &s.kind, &s.path, s.line)? {
            s.graph_match = how;
            s.direct_dependents = Some(impact::direct_dependents(g, &q.impact, node)?);
            if r.class != Class::Cosmetic {
                seeds.insert(node);
                // A symbol placed only by its file (an unresolved language) has no symbol
                // node, so no flow could hold it, and a cosmetic one is not walked: their
                // flows stay absent rather than empty.
                if how != "file" {
                    s.flow_node = Some(node);
                }
            }
        }
    }
    out.severed_callers_total = severed(g, &mut rows, &in_diff)?;
    if listing.truncated && out.severed_callers_total.is_some() {
        out.severed_callers_unknown = Some(format!(
            "the diff lists more than {MAX_FILES} files and the files past the cap were not \
             read: a caller there may be counted although it is part of the change, and \
             their broken exports are not counted"
        ));
    }
    let mut symbols: Vec<ChangedSymbol> = rows.into_iter().map(|r| r.sym).collect();
    let count = |c: ContractBreak| symbols.iter().filter(|s| s.contract_break == c).count();
    out.contract_breaks = count(ContractBreak::Yes);
    out.contract_breaks_unknown = count(ContractBreak::Unknown);
    out.complexity_rises = symbols.iter().filter(|s| s.complexity_rise).count();
    out.changed_symbols_total = symbols.len();
    // contract breaks first, then unknown ones, then path order
    symbols.sort_by(|a, b| {
        (a.contract_break.rank())
            .cmp(&b.contract_break.rank())
            .then_with(|| (&a.path, a.line).cmp(&(&b.path, b.line)))
    });
    out.truncated |= symbols.len() > q.limit;
    symbols.truncate(q.limit);
    out.changed_symbols = symbols;
    out.changed_files = list
        .iter()
        .enumerate()
        .map(|(i, e)| {
            let (n, why) = per_file.get(&i).copied().unwrap_or((0, None));
            ChangedFile {
                path: e.rel.clone(),
                change: e.change,
                symbols: n,
                binary: e.binary,
                unparsed: why,
            }
        })
        .collect();
    if has_symbol_snapshot && !q.severed_only {
        for (i, e) in list.iter().enumerate() {
            if e.change == Change::Deleted
                || e.binary
                || !per_file.contains_key(&i)
                || per_file[&i].1.is_some()
            {
                continue;
            }
            let unmapped = match g.file_node(&e.rel)? {
                Some(file_node) => g.file_symbols(file_node)?.is_empty(),
                None => true,
            };
            if unmapped && let Some(files) = &mut out.unmapped_files {
                files.push(e.rel.clone());
            }
        }
        out.unmapped_files_total = out.unmapped_files.as_ref().map(Vec::len);
    }
    if !seeds.is_empty() && !q.severed_only {
        let mut walk = q.impact.clone();
        walk.direction = impact::Direction::Upstream;
        let mut affected = impact::run_nodes(g, &walk, seeds.into_iter().collect(), losses)?;
        affected.targets.clear(); // they are the changed symbols above
        affected.defined_in.clear();
        // The flows each mapped symbol runs in (C-FLOWS), only when the walk itself read
        // the flow index: the symbols and `affected` then name the same flows. A cached
        // outcome never changes within a generation, so the index read here is the one
        // the walk read; a walk that read none (still building, ran out, not upstream
        // of anything resolved) leaves every symbol's `flows` absent.
        if affected.affected_flows.is_some()
            && let Some(Ok(index)) = g.flow_index()
        {
            for s in &mut out.changed_symbols {
                if let Some(node) = s.flow_node {
                    // membership rows of one node are in flow id order, one per flow
                    let rows = index.of_node(node);
                    s.flows_total = Some(rows.len());
                    s.flows = Some(
                        rows.iter()
                            .take(impact::MAX_AFFECTED_FLOWS)
                            .map(|m| u32::from(m.flow))
                            .collect(),
                    );
                }
            }
        }
        out.affected = Some(affected);
    }
    if q.worktree.is_some() {
        out.notes.push(
            "the graph is the workspace root's index; the changed symbols are the worktree's"
                .into(),
        );
    }
    Ok(out)
}

/// A changed symbol being mapped, with what its graph mapping needs.
struct Row {
    sym: ChangedSymbol,
    class: Class,
    /// The parsed file it is listed under (the new one for a move).
    file: usize,
    /// A moved symbol's old side: its qualified name, whether it was exported, and its
    /// file's language.
    from: Option<(String, bool, Lang)>,
    /// Whether it is exported (on the side it is listed on).
    exported: bool,
    /// A moved symbol whose contract broke: the files that imported or used its old
    /// place, the only ones whose references to its name are severed.
    severed_scope: Option<BTreeSet<String>>,
}

/// The listed row of one changeset entry.
fn row(entries: &[(&Entry, Lang)], sides: &[Sides], c: changeset::SymbolChange) -> Row {
    let fact = |at: At, new: bool| -> &SymbolFact {
        let s = &sides[at.file];
        let f = if new { s.1.as_ref() } else { s.0.as_ref() };
        &f.expect("a changeset place has facts").symbols[at.symbol]
    };
    let (at, s) = match (c.new, c.old) {
        (Some(at), _) => (at, fact(at, true)),
        (None, Some(at)) => (at, fact(at, false)),
        (None, None) => unreachable!("a changeset entry has a side"),
    };
    let signature_change = match c.class {
        Class::Signature => Some("signature"),
        Class::Removed if s.exported => Some("removed"),
        _ => None,
    };
    let from = (c.class == Class::Moved).then_some(c.old).flatten();
    let complexity = c.complexity(sides);
    Row {
        sym: ChangedSymbol {
            name: s.qualified_name.clone(),
            kind: s.kind.clone(),
            path: entries[at.file].0.rel.clone(),
            line: s.name_line,
            change: c.class.as_str(),
            from_path: from.map(|o| entries[o.file].0.rel.clone()),
            from_line: from.map(|o| fact(o, false).name_line),
            contract_break: if signature_change.is_some() {
                ContractBreak::Yes
            } else {
                ContractBreak::No
            },
            signature_change,
            contract_break_unknown: None,
            old_importers: None,
            severed_callers: None,
            direct_dependents: None,
            graph_match: "none",
            flows: None,
            flows_total: None,
            flow_node: None,
            complexity_rise: complexity.is_some_and(|d| d.rise()),
            complexity,
        },
        class: c.class,
        file: at.file,
        exported: s.exported,
        severed_scope: None,
        from: from.map(|o| {
            let f = fact(o, false);
            (f.qualified_name.clone(), f.exported, entries[o.file].1)
        }),
    }
}

/// Fill each broken export's severed callers (see the module doc) and return their sum,
/// or None when the graph has no reference table.
fn severed<G: Graph + ?Sized>(
    g: &G,
    rows: &mut [Row],
    in_diff: &BTreeSet<&str>,
) -> Result<Option<usize>, String> {
    let mut sum = g.has_symbol_snapshot().then_some(0usize);
    for r in rows.iter_mut() {
        // a moved symbol's callers named its old place: the old side's export counts
        let exported = r.from.as_ref().map_or(r.exported, |f| f.1);
        let qualifies = r.sym.contract_break == ContractBreak::Yes
            && exported
            && matches!(r.class, Class::Removed | Class::Signature | Class::Moved);
        if !qualifies {
            continue;
        }
        let old = match &r.from {
            Some((name, _, _)) => name.as_str(),
            None => r.sym.name.as_str(),
        };
        let short = old.rsplit('.').next().unwrap_or(old);
        let scope = r.severed_scope.as_ref();
        let mut found = Severed {
            total: 0,
            callers: Vec::new(),
            provenance: "name_match",
            truncated: false,
        };
        let read = g.visit_name_refs(short, MAX_SEVERED_SCAN, &mut |n| {
            if in_diff.contains(n.path) || scope.is_some_and(|s| !s.contains(n.path)) {
                return;
            }
            found.total += 1;
            if found.callers.len() < MAX_SEVERED {
                found.callers.push(SeveredCaller {
                    path: n.path.to_string(),
                    line: n.line,
                    caller: n.caller.map(|(q, _)| q.to_string()),
                    caller_kind: n.caller.map(|(_, k)| k.to_string()),
                    drop_cause: n.drop_cause.map(str::to_string),
                });
            }
        })?;
        let Some(more) = read else {
            return Ok(None);
        };
        found.truncated = more;
        sum = Some(sum.unwrap_or(0) + found.total);
        r.sym.severed_callers = Some(found);
    }
    Ok(sum)
}

/// The importers of one old file, read once per old path: a renamed or moved file
/// makes every symbol in it a moved row.
enum FileImporters {
    /// The old file's node and the files with an import edge into it (the diff's
    /// included).
    Graph(u32, BTreeSet<String>),
    /// The old file is gone from the index: the import rows naming its module path.
    Table(BTreeSet<String>),
    /// Why they cannot be read.
    Unknown(&'static str),
}

/// How an import names a module: whole (a module, namespace, package, wildcard or
/// default import) or by one of its names.
#[derive(Debug, Clone, PartialEq, Eq)]
enum Use {
    Whole,
    Named(String),
}

/// What the moved symbols' contract checks share: the graph, the diff and its parsed
/// new sides, and what was read so far, per old file, per container and per package.
struct Moves<'a, G: Graph + ?Sized> {
    g: &'a G,
    in_diff: &'a BTreeSet<&'a str>,
    /// The diff's deleted paths (past the parse cap too).
    deleted: BTreeSet<&'a str>,
    /// The parsed paths of the diff and their new side (None when unreadable or gone).
    parsed: BTreeMap<&'a str, Option<&'a SideFacts>>,
    /// The parsed paths of the diff, their change and both sides.
    sides: BTreeMap<&'a str, (Change, &'a Sides)>,
    files: HashMap<String, FileImporters>,
    /// Per (old file node, name): files outside it with a resolved edge into its
    /// symbols of that name.
    containers: HashMap<(u32, String), BTreeSet<String>>,
    /// Per old path: the parsed files of the diff whose new side imports it, and how.
    still: HashMap<String, Vec<(&'a str, Vec<Use>)>>,
    /// Per directory: whether the index holds a file there outside the diff.
    peers: HashMap<String, bool>,
    /// Per old TS/JS file: the names its moved exports are known by.
    alias_names: HashMap<String, BTreeSet<String>>,
    /// Per old TS/JS file: its possible importers through an unresolved specifier (None
    /// without an import table).
    aliased: HashMap<String, Option<AliasUsers>>,
}

/// The files whose import through a specifier the index does not resolve (a path
/// alias, a package) may reach an old TS/JS file: by one of its moved symbols' names,
/// or whole by a specifier ending in its module name.
#[derive(Default)]
struct AliasUsers {
    /// Per name: the importing paths and their specifiers' module names.
    named: HashMap<String, BTreeSet<(String, String)>>,
    whole: BTreeSet<String>,
}

fn dir_of(p: &str) -> &str {
    p.rsplit_once('/').map_or("", |(d, _)| d)
}

impl<'a, G: Graph + ?Sized> Moves<'a, G> {
    fn new(
        g: &'a G,
        in_diff: &'a BTreeSet<&'a str>,
        all: &'a [Entry],
        entries: &[(&'a Entry, Lang)],
        sides: &'a [Sides],
        alias_names: HashMap<String, BTreeSet<String>>,
    ) -> Self {
        Moves {
            g,
            in_diff,
            deleted: all
                .iter()
                .filter(|e| e.change == Change::Deleted)
                .map(|e| e.rel.as_str())
                .collect(),
            parsed: entries
                .iter()
                .zip(sides)
                .map(|((e, _), s)| (e.rel.as_str(), s.1.as_ref()))
                .collect(),
            sides: entries
                .iter()
                .zip(sides)
                .map(|((e, _), s)| (e.rel.as_str(), (e.change, s)))
                .collect(),
            files: HashMap::new(),
            containers: HashMap::new(),
            still: HashMap::new(),
            peers: HashMap::new(),
            alias_names,
            aliased: HashMap::new(),
        }
    }

    /// The importers of the old file `from` (cached).
    fn file_importers(&mut self, from: &str) -> Result<&FileImporters, String> {
        if !self.files.contains_key(from) {
            let found = self.read_file_importers(from)?;
            self.files.insert(from.to_string(), found);
        }
        Ok(&self.files[from])
    }

    fn read_file_importers(&self, from: &str) -> Result<FileImporters, String> {
        let g = self.g;
        if !g.has_symbol_snapshot() {
            return Ok(FileImporters::Unknown(
                "the graph is the legacy file view, which records no imports",
            ));
        }
        let Some(file) = g.file_node(from)? else {
            return Ok(match g.importers_of_path(from)? {
                Some(paths) => FileImporters::Table(paths.into_iter().collect()),
                None => FileImporters::Unknown(
                    "the old file is not in the index, and its language has no module path to read its importers by",
                ),
            });
        };
        if !g.resolved(file) {
            return Ok(FileImporters::Unknown(
                "the old file's language is walked on lexical file edges, which record no imports",
            ));
        }
        let mut paths = BTreeSet::new();
        for e in g.edges(file, impact::Direction::Upstream)? {
            let l = g.labels(&e);
            if l.kind == "IMPORTS" && l.layer == "symbol" {
                paths.insert(g.path(g.file_of(e.node)?).to_string());
            }
        }
        Ok(FileImporters::Graph(file, paths))
    }

    /// The files with a resolved edge into `node` (any kind).
    fn users_of(&self, node: u32, into: &mut BTreeSet<String>) -> Result<(), String> {
        for e in self.g.edges(node, impact::Direction::Upstream)? {
            if self.g.labels(&e).layer == "symbol" {
                into.insert(self.g.path(self.g.file_of(e.node)?).to_string());
            }
        }
        Ok(())
    }

    /// The files with a resolved edge into the symbols named `name` of `file`, and
    /// whether it has one (cached).
    fn container_users(
        &mut self,
        file: u32,
        name: &str,
    ) -> Result<Option<&BTreeSet<String>>, String> {
        let key = (file, name.to_string());
        if !self.containers.contains_key(&key) {
            let mut users = BTreeSet::new();
            let mut any = false;
            for n in self.g.file_symbols(file)? {
                if self.g.symbol(n)?.is_some_and(|s| s.name == name) {
                    any = true;
                    self.users_of(n, &mut users)?;
                }
            }
            if !any {
                return Ok(None);
            }
            self.containers.insert(key.clone(), users);
        }
        Ok(self.containers.get(&key))
    }

    /// Read the parsed files of the diff whose new side imports the module of `from`
    /// into `still` (once).
    fn read_still_importing(&mut self, from: &str) {
        if !self.still.contains_key(from) {
            let mut out = Vec::new();
            for (&p, side) in &self.parsed {
                let Some(side) = side.filter(|_| p != from) else {
                    continue;
                };
                let uses: Vec<Use> = side
                    .imports
                    .iter()
                    .filter_map(|imp| import_use(p, imp, from))
                    .collect();
                if !uses.is_empty() {
                    out.push((p, uses));
                }
            }
            self.still.insert(from.to_string(), out);
        }
    }

    /// Whether `dir` holds a file other than `from` that may use the old package's names
    /// unseen: one the index holds outside the diff, or a `lang` file of the diff that is
    /// not deleted and whose new side was not parsed (the parse cap, or unreadable).
    fn has_peers(&mut self, dir: &str, from: &str, lang: Lang) -> Result<bool, String> {
        if let Some(&b) = self.peers.get(dir) {
            return Ok(b);
        }
        let g = self.g;
        let found = (0..g.file_count()).any(|f| {
            let p = g.path(f);
            p != from && dir_of(p) == dir && !self.in_diff.contains(p)
        }) || self.in_diff.iter().any(|&p| {
            p != from
                && dir_of(p) == dir
                && Lang::for_path(p) == Some(lang)
                && !self.deleted.contains(p)
                && self.parsed.get(p).is_none_or(Option::is_none)
        });
        self.peers.insert(dir.to_string(), found);
        Ok(found)
    }

    /// `node`, found in `path` by the short name and kind alone, when it stands for the
    /// symbol sought there: a file node, or a symbol node on the exact line sought that
    /// the other side of `path` (the new side for an old place, the old side for a new
    /// place: the side the index must not reflect) does not explain, holding no symbol
    /// of that name and kind on that line. Else (a same-named sibling, a remaining
    /// overload, the moved symbol's other place in the same file, or a side that exists
    /// but could not be read to tell) None.
    fn stands_for(
        &self,
        node: Option<(u32, &'static str)>,
        path: &str,
        other_is_new: bool,
        name: &str,
        kind: &str,
    ) -> Result<Option<(u32, &'static str)>, String> {
        let Some((n, how)) = node else {
            return Ok(None);
        };
        if how == "file" {
            return Ok(node);
        }
        if how != "exact" {
            return Ok(None);
        }
        let Some(line) = self.g.symbol(n)?.map(|f| f.line) else {
            return Ok(None);
        };
        let Some(&(change, (old, new))) = self.sides.get(path) else {
            return Ok(None);
        };
        let (side, exists) = if other_is_new {
            (new.as_ref(), change != Change::Deleted)
        } else {
            (old.as_ref(), change != Change::Added)
        };
        let short = name.rsplit('.').next().unwrap_or(name);
        Ok(match side {
            None if exists => None,
            None => node,
            Some(f) => (!f
                .symbols
                .iter()
                .any(|s| s.name == short && s.kind == kind && s.name_line == line))
            .then_some((n, how)),
        })
    }

    /// The parsed files of the diff in the old package (`dir`), other than `from`, of
    /// language `lang`, whose new side still names the moved symbol without an import:
    /// Go by its bare name (or, for a method, its name beside its receiver type's);
    /// Java a member by its name qualified by a container, a type by its name.
    fn package_users(
        &self,
        lang: Lang,
        from: &str,
        short: &str,
        containers: &[String],
    ) -> Vec<String> {
        let dir = dir_of(from);
        let mut out = Vec::new();
        for (&p, &(_, (_, new))) in &self.sides {
            let Some(side) = new.as_ref() else { continue };
            if p == from || dir_of(p) != dir || Lang::for_path(p) != Some(lang) {
                continue;
            }
            let idx = |n: &str| side.names.iter().position(|x| x == n).map(|i| i as u32);
            let Some(name) = idx(short) else { continue };
            let quals: Vec<u32> = containers.iter().filter_map(|c| idx(c)).collect();
            let named = side.uses.iter().any(|&(n, q)| {
                n == name
                    && match (lang, containers.is_empty()) {
                        (Lang::Go, true) => q.is_none(),
                        (Lang::Go, false) => !quals.is_empty(),
                        (_, true) => true,
                        (_, false) => q.is_some_and(|q| quals.contains(&q)),
                    }
            });
            if named {
                out.push(p.to_string());
            }
        }
        out
    }

    /// The files that may import a symbol of the old TS/JS file `from`, moved to `to`
    /// and known by one of `names`, through a specifier the index does not resolve: the
    /// index's import rows outside the diff (and of the diff's files whose new side was
    /// not parsed), and the diff's parsed new sides. A named import whose specifier ends
    /// in the new file's module name, not the old one's, already follows the move. Read
    /// once per old file. None without an import table.
    fn alias_users(
        &mut self,
        from: &str,
        to: &str,
        names: &[&str],
    ) -> Result<Option<BTreeSet<String>>, String> {
        if !self.aliased.contains_key(from) {
            let wanted = self.alias_names.get(from);
            let mut users = AliasUsers::default();
            let mut add = |p: &str, imp: &ImportFact| {
                if p == from {
                    return;
                }
                match imp.name.as_deref() {
                    Some(n) if n != "*" && n != "default" => {
                        if wanted.is_some_and(|w| w.contains(n)) {
                            let at = (p.to_string(), module_tail(&imp.module).to_string());
                            users.named.entry(n.to_string()).or_default().insert(at);
                        }
                    }
                    _ if alias_use(imp, from, &[]) => {
                        users.whole.insert(p.to_string());
                    }
                    _ => {}
                }
            };
            let (in_diff, parsed) = (self.in_diff, &self.parsed);
            let table = self.g.visit_unresolved_imports(&mut |p, imp| {
                let current = !in_diff.contains(p) || parsed.get(p).is_none_or(Option::is_none);
                if current {
                    add(p, imp);
                }
            })?;
            for (&p, side) in parsed {
                let Some(side) = side.filter(|_| Lang::for_path(p).is_some_and(Lang::is_js_family))
                else {
                    continue;
                };
                for imp in &side.imports {
                    if super::writer::relative_target_key(p, &imp.module).is_none() {
                        add(p, imp);
                    }
                }
            }
            self.aliased
                .insert(from.to_string(), table.then_some(users));
        }
        let (old, new) = (module_tail(from), module_tail(to));
        Ok(self.aliased[from].as_ref().map(|u| {
            let mut out = u.whole.clone();
            for n in names {
                for (p, tail) in u.named.get(*n).into_iter().flatten() {
                    if tail != new || tail == old {
                        out.insert(p.clone());
                    }
                }
            }
            out
        }))
    }

    /// Whether the old file `from`, still present on the new side, re-exports `short`
    /// from the moved symbol's new file `to`, so its importers still find it there:
    /// TS/JS `export { x } from` or `export * from`, Rust `pub use`, Python `from .m
    /// import x` or `*` (a Python module's imported names are its attributes).
    fn reexports(&self, from: &str, to: &str, short: &str, lang: Lang) -> bool {
        let Some(Some(side)) = self.parsed.get(from) else {
            return false;
        };
        side.imports.iter().any(|imp| {
            let Some(u) = import_use(from, imp, to) else {
                return false;
            };
            let exported_as = imp.alias.as_deref().or(imp.name.as_deref());
            let named = u == Use::Named(short.to_string()) && exported_as == Some(short);
            let all = u == Use::Whole && imp.alias.is_none();
            match lang {
                l if l.is_js_family() => match imp.kind.as_str() {
                    "reexport" => named,
                    "reexport_all" => all,
                    _ => false,
                },
                Lang::Rust => {
                    imp.kind == "reexport" && (named || (all && imp.name.as_deref() == Some("*")))
                }
                Lang::Python => named || (all && binding_kind(&imp.kind) == "wildcard"),
                _ => false,
            }
        })
    }

    /// Map a moved symbol: its graph node at the new place or the old, its seeds, and
    /// whether its contract broke (see the module doc).
    fn place(
        &mut self,
        r: &mut Row,
        walk: &impact::Query,
        dependents: bool,
        seeds: &mut BTreeSet<u32>,
    ) -> Result<(), String> {
        let g = self.g;
        let s = &mut r.sym;
        let (Some(from), Some(from_line), Some((from_name, exported, lang))) =
            (s.from_path.clone(), s.from_line, r.from.clone())
        else {
            return Ok(());
        };
        // a node found by short name and kind alone counts only when it is this symbol
        let new_node = graph_node(g, &s.name, &s.kind, &s.path, s.line)?;
        let new_node = self.stands_for(new_node, &s.path, false, &s.name, &s.kind)?;
        let old_node = graph_node(g, &from_name, &s.kind, &from, from_line)?;
        let old_node = self.stands_for(old_node, &from, true, &from_name, &s.kind)?;
        s.graph_match = match (new_node, old_node) {
            (Some((_, how)), _) => how,
            (None, Some(_)) => "from_path",
            (None, None) => "none",
        };
        if let Some((n, _)) = old_node.or(new_node)
            && dependents
        {
            s.direct_dependents = Some(impact::direct_dependents(g, walk, n)?);
        }
        // its flows are the graph's, read at the place the graph has it as a symbol (C-FLOWS):
        // the old place first, else the new. A place found only by its file holds no flow,
        // so it never hides a symbol node at the other place.
        let symbol_place = |p: Option<(u32, &'static str)>| p.filter(|(_, how)| *how != "file");
        s.flow_node = symbol_place(old_node)
            .or(symbol_place(new_node))
            .map(|(n, _)| n);
        seeds.extend(new_node.iter().chain(&old_node).map(|(n, _)| *n));
        // Go imports packages: a symbol moved between files of one package under one
        // name is still where every importer looks
        let same_go_package =
            lang == Lang::Go && dir_of(&from) == dir_of(&s.path) && from_name == s.name;
        if !exported || same_go_package {
            return Ok(());
        }
        let symbol_node = old_node.filter(|(_, how)| *how != "file").map(|(n, _)| n);
        let short = from_name
            .rsplit('.')
            .next()
            .unwrap_or(&from_name)
            .to_string();
        let containers: Vec<String> = from_name
            .split('.')
            .rev()
            .skip(1)
            .map(str::to_string)
            .collect();

        // the files that imported or used the old place, by the index
        let (mut found, source, old_file) = match self.file_importers(&from)? {
            FileImporters::Unknown(why) => {
                s.contract_break = ContractBreak::Unknown;
                s.contract_break_unknown = Some(why.to_string());
                return Ok(());
            }
            FileImporters::Table(paths) => (paths.clone(), "imports_table", None),
            FileImporters::Graph(file, paths) => (paths.clone(), "graph", Some(*file)),
        };
        let mut container_seen = false;
        if let Some(file) = old_file {
            if let Some(n) = symbol_node {
                self.users_of(n, &mut found)?;
            }
            // a member is imported and reached through its containers (`import
            // demo.Calc`, `import { Widget }`, `new Widget().render()` whose call may not
            // resolve), which still stand there once a fresh index has dropped it
            for c in &containers {
                if let Some(users) = self.container_users(file, c)? {
                    container_seen = true;
                    found.extend(users.iter().cloned());
                }
            }
        }
        found.remove(&from);
        let in_diff = self.in_diff;
        let unreadable = found
            .iter()
            .filter(|p| {
                in_diff.contains(p.as_str())
                    && !self.deleted.contains(p.as_str())
                    && self.parsed.get(p.as_str()).is_none_or(Option::is_none)
            })
            .count();
        found.retain(|p| !in_diff.contains(p.as_str()));

        // inside the diff, the new side tells: a file that still imports the symbol
        // from the old module, or imports the module (or its container) whole and
        // still names the symbol
        self.read_still_importing(&from);
        let parsed = &self.parsed;
        for (p, uses) in &self.still[&from] {
            let names = || {
                parsed
                    .get(p)
                    .copied()
                    .flatten()
                    .is_some_and(|side| side.names.contains(&short))
            };
            let hit = uses.iter().any(|u| match u {
                Use::Named(n) if *n == short => true,
                Use::Named(n) if containers.contains(n) => names(),
                Use::Named(_) => false,
                Use::Whole => names(),
            });
            if hit {
                found.insert(p.to_string());
            }
        }
        // Go and Java code uses its own package's names without an import
        if matches!(lang, Lang::Go | Lang::Java) {
            found.extend(self.package_users(lang, &from, &short, &containers));
        }

        let package_peers = symbol_node.is_none()
            && match lang {
                Lang::Go => dir_of(&from) != dir_of(&s.path),
                Lang::Java => !container_seen,
                _ => false,
            }
            && self.has_peers(dir_of(&from), &from, lang)?;
        let mut unknown = if unreadable > 0 {
            Some(format!(
                "{unreadable} file(s) of the diff that imported the old file could not be read"
            ))
        } else if package_peers {
            Some(
                "the old package's other files may use it without an import, and the index no longer holds its old place"
                    .into(),
            )
        } else {
            None
        };
        // the old file still serves it from the new place
        let served = self.reexports(&from, &s.path, &short, lang);
        // a TS/JS import through a path alias or a package specifier resolves to no
        // file, so neither the edges nor the target keys above saw it
        if !served && found.is_empty() && unknown.is_none() && lang.is_js_family() {
            let mut names: Vec<&str> = vec![short.as_str()];
            names.extend(containers.iter().map(String::as_str));
            unknown = match self.alias_users(&from, &s.path, &names)? {
                None => Some(
                    "the index has no import table to rule out an import through a path alias"
                        .into(),
                ),
                Some(users) if users.is_empty() => None,
                Some(users) => {
                    let shown: Vec<&str> = users.iter().take(3).map(String::as_str).collect();
                    Some(format!(
                        "{} file(s) import it or its module through a specifier the index does not resolve (a path alias or a package): {}{}",
                        users.len(),
                        shown.join(", "),
                        if users.len() > shown.len() {
                            ", ..."
                        } else {
                            ""
                        }
                    ))
                }
            };
        }
        if served {
            // its importers still find it: no break
        } else if !found.is_empty() {
            s.contract_break = ContractBreak::Yes;
            s.signature_change = Some("moved");
            r.severed_scope = Some(found.clone());
        } else if let Some(why) = unknown {
            s.contract_break = ContractBreak::Unknown;
            s.contract_break_unknown = Some(why);
        }
        if symbol_node.is_none() {
            // the old place is gone from the graph: walk from its importers
            for p in &found {
                if let Some(f) = g.file_node(p)? {
                    seeds.insert(f);
                }
            }
        }
        let total = found.len();
        s.old_importers = Some(OldImporters {
            total,
            paths: found.into_iter().take(MAX_OLD_IMPORTERS).collect(),
            source,
        });
        Ok(())
    }
}

/// How the import row `imp` of the file at `importer` names the module of the file at
/// `old`; None when it names another module. The rules mirror the import table's
/// (`Graph::importers_of_path`): JS/TS by the relative target key, Go by the package
/// directory, Rust, Python and Java by the module stem.
fn import_use(importer: &str, imp: &ImportFact, old: &str) -> Option<Use> {
    let lang = Lang::for_path(old)?;
    let by_name = || match imp.name.as_deref() {
        None | Some("*" | "default") => Use::Whole,
        Some(n) => Use::Named(n.to_string()),
    };
    if lang.is_js_family() {
        let key = super::writer::relative_target_key(importer, &imp.module)?;
        return super::writer::keys_resolving_to(old)
            .contains(&key)
            .then(by_name);
    }
    let (dir, file) = old.rsplit_once('/').unwrap_or(("", old));
    let m = imp.module.as_str();
    match lang {
        Lang::Go => {
            (!dir.is_empty() && (m == dir || m.ends_with(&format!("/{dir}")))).then_some(Use::Whole)
        }
        Lang::Rust | Lang::Python | Lang::Java => {
            let stem = file.rsplit_once('.').map_or(file, |(s, _)| s);
            let stem = match stem {
                "__init__" | "mod" => dir.rsplit('/').next().unwrap_or(dir),
                s => s,
            };
            // a package wildcard (`import demo.*`) names the directory; a module one
            // (`from pkg.svc import *`, `import static demo.Calc.*`) the stem, below
            if binding_kind(&imp.kind) == "wildcard" && dir.ends_with(&m.replace('.', "/")) {
                return Some(Use::Whole);
            }
            if imp.name.as_deref() == Some(stem) {
                return Some(Use::Whole);
            }
            if m == stem || m.ends_with(&format!(".{stem}")) || m.ends_with(&format!("::{stem}")) {
                return Some(by_name());
            }
            (m.contains(&format!(".{stem}.")) || m.contains(&format!("::{stem}::")))
                .then_some(Use::Whole)
        }
        _ => None,
    }
}

/// The last segment of the module path of the TS/JS file at `path` (or of a specifier):
/// its file stem without an extension, or its directory's name for an `index` file.
fn module_tail(path: &str) -> &str {
    let path = path.trim_end_matches('/');
    let (dir, file) = path.rsplit_once('/').unwrap_or(("", path));
    let stem = match file.rsplit_once('.') {
        Some((s, ext)) if super::writer::RESOLVE_EXTS.contains(&ext) => s,
        _ => file,
    };
    match stem {
        "index" => dir.rsplit('/').next().unwrap_or(dir),
        s => s,
    }
}

/// Whether the TS/JS import row `imp`, whose specifier names no indexed file (a path
/// alias such as `@/lib/svc`, or a workspace package), may reach a symbol of the file
/// at `old` known by one of `names` (its short name and its containers'): it imports
/// or re-exports one of those names, or it imports a specifier ending in the old
/// module's name whole (namespace, default, side effect, `require`, `export *`).
fn alias_use(imp: &ImportFact, old: &str, names: &[&str]) -> bool {
    match imp.name.as_deref() {
        Some(n) if n != "*" && n != "default" => names.contains(&n),
        _ => {
            let tail = module_tail(&imp.module);
            !tail.is_empty() && tail == module_tail(old)
        }
    }
}

/// The graph node of a symbol (qualified `name`, `kind`, name `line` in `path`): its
/// file's symbol with the same name and kind, nearest in line, and how it matched
/// (`exact`, `moved` or `file`).
fn graph_node<G: Graph + ?Sized>(
    g: &G,
    name: &str,
    kind: &str,
    path: &str,
    line: u32,
) -> Result<Option<(u32, &'static str)>, String> {
    let Some(file) = g.file_node(path)? else {
        return Ok(None);
    };
    if !g.resolved(file) {
        return Ok(Some((file, "file")));
    }
    let name = name.rsplit('.').next().unwrap_or(name);
    let mut best: Option<(u32, u32)> = None;
    for n in g.file_symbols(file)? {
        let Some(f) = g.symbol(n)? else { continue };
        if f.name != name || f.kind != kind {
            continue;
        }
        let d = f.line.abs_diff(line);
        if best.is_none_or(|(_, bd)| d < bd) {
            best = Some((n, d));
        }
    }
    Ok(best.map(|(n, d)| (n, if d == 0 { "exact" } else { "moved" })))
}
