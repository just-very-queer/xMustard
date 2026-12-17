//! Impact v2 (PAR-IMP-04, PAR-IMP-05; WS-35): the dependents (upstream) or
//! dependencies (downstream) of a symbol, walked breadth-first over typed edges and
//! grouped by depth, with a risk level and an epistemic completeness envelope.
//!
//! The walk runs on a [`Graph`]: the code index's graph segment (resident in `serve`,
//! `index::reader::Snapshot`) or, when the root has no usable index, the legacy per-call
//! graph (`LegacyGraph`). A node of a language the resolver owns (Go, TS/JS) walks the
//! resolved `symbol` layer; any other node walks the lexical `structure` layer between
//! files, whose kinds stand for relation types by [`LEXICAL_RELATIONS`].
//!
//! - Filters: `relation_types` (default CALLS, IMPORTS, EXTENDS, IMPLEMENTS; USES,
//!   ACCESSES, HAS_METHOD and HAS_PROPERTY on request), `min_confidence` on each edge,
//!   and `include_tests` (test and fixture code is left out by default and counted: test
//!   files, and test symbols in any file, such as an inline Rust `#[test]`; `testkind`).
//! - Seeds: a UID, a file path, `Container.name` or a plain name. A type target is also
//!   seeded upstream with its constructors and its file (callers reach a class through
//!   `new` and its module), and downstream with its members; a file with the symbols it
//!   declares.
//! - Walk: level-synchronous, without re-entry (a node keeps the depth it was first
//!   reached at). Each node scores the best, over every admitted edge from the previous
//!   level, of its parent's score times the edge's confidence, its relation weight and a
//!   per-hop decay ([`super::impact_weights`], C-WEIGHTED). The item reports that score,
//!   the best parent (`via`, `edge`) and what breaks (`break_kind`); the best parent of
//!   equal scores is the first one the walk met, so `order=path` lists what the
//!   first-visit walk listed.
//! - Cross-layer bridge (upstream): a resolved node's file also takes the `structure`
//!   in-edges from files of unresolved languages (a Kotlin file naming a Java class), at
//!   `LEXICAL_CONFIDENCE`; each dependent found so is a `lexical_dependents` cause.
//! - Tiers: depth 1 WILL BREAK, 2 LIKELY AFFECTED, 3 and deeper MAY NEED TESTING
//!   (downstream: DIRECT and TRANSITIVE dependencies), each paged by `limit`/`offset`
//!   in (path, line, name) order, or with `order=score` by score first.
//! - Risk ([`RISK_RULES`]): scored on upstream dependents only. UNKNOWN when the walk
//!   finds none. The flow thresholds read the execution flows the target or a dependent
//!   is a member of ([`AffectedFlow`], C-FLOWS), and a level they raise names the flows.
//! - Completeness: `exact` only when nothing could hide a dependent (upstream: no
//!   resolver drop on the name of any symbol in the result; downstream: none in the
//!   files walked), the graph is resolved, the index lost no file, the seed set was
//!   not cut short by [`MAX_TARGETS`] and the walk was not cut short. Otherwise
//!   `lower_bound`, with machine-readable `causes` and the first `boundaries`. The
//!   `flows_unavailable:*` and `flows_truncated:*` causes are the ones that leave
//!   completeness as it is: they bound the affected flows and the risk (the risk note
//!   says so), not the dependents.

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::time::{Duration, Instant};

use serde::Serialize;

use super::csr::{self, Edge};
use super::flows::{FlowClass, FlowEntry, FlowIndex, Unavailable};
use super::impact_weights::{self as weights, BreakKind};

// ---------------------------------------------------------------------------
// The query
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "lowercase")]
pub enum Direction {
    /// Dependents: who calls, imports, extends or uses the target.
    Upstream,
    /// Dependencies: what the target calls, imports, extends or uses.
    Downstream,
}

impl Direction {
    pub fn parse(v: &str) -> Option<Direction> {
        match v {
            "upstream" => Some(Direction::Upstream),
            "downstream" => Some(Direction::Downstream),
            _ => None,
        }
    }

    pub fn reverse(self) -> Direction {
        match self {
            Direction::Upstream => Direction::Downstream,
            Direction::Downstream => Direction::Upstream,
        }
    }

    /// The CSR direction a walk in this direction reads.
    pub fn adjacency(self) -> csr::Adj {
        match self {
            Direction::Upstream => csr::IN,
            Direction::Downstream => csr::OUT,
        }
    }
}

/// How each depth tier is sorted (C-WEIGHTED).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "lowercase")]
#[non_exhaustive]
pub enum Order {
    /// (path, line, name): the first-visit walk's pages.
    #[default]
    Path,
    /// Score, highest first, then (path, line, name).
    Score,
}

impl Order {
    pub fn parse(v: &str) -> Option<Order> {
        match v {
            "path" => Some(Order::Path),
            "score" => Some(Order::Score),
            _ => None,
        }
    }

    fn is_path(&self) -> bool {
        *self == Order::Path
    }
}

/// Relation types, a closed set; bit `i` of [`Relations`] is `RELATIONS[i]`.
pub const RELATIONS: [&str; 8] = [
    "CALLS",
    "IMPORTS",
    "EXTENDS",
    "IMPLEMENTS",
    "USES",
    "ACCESSES",
    "HAS_METHOD",
    "HAS_PROPERTY",
];

/// The lexical (`structure` layer) edge kinds and the relation types each stands for.
/// A test file's references are `tests` edges: calls from tests.
pub const LEXICAL_RELATIONS: &[(&str, &[&str])] = &[
    ("imports", &["IMPORTS"]),
    ("inherits", &["EXTENDS", "IMPLEMENTS"]),
    ("calls", &["CALLS"]),
    ("references", &["USES"]),
    ("tests", &["CALLS"]),
];

/// A set of relation types.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Relations(u16);

impl Relations {
    /// CALLS, IMPORTS, EXTENDS, IMPLEMENTS (PAR-IMP-04's default).
    pub const DEFAULT: Relations = Relations(0b1111);
    /// Every relation a dependency can travel (trace's default): all but the member
    /// declarations.
    pub const DEPENDENCIES: Relations = Relations(0b11_1111);

    fn bit(name: &str) -> Option<u16> {
        RELATIONS.iter().position(|r| *r == name).map(|i| 1 << i)
    }

    /// A comma-separated list of relation types (any case); empty is the default.
    pub fn parse(list: &str) -> Result<Relations, String> {
        let mut bits = 0u16;
        for name in list.split(',').map(str::trim).filter(|n| !n.is_empty()) {
            bits |= Self::bit(&name.to_ascii_uppercase()).ok_or_else(|| {
                format!(
                    "unknown relation type {name:?}; use {}",
                    RELATIONS.join(", ")
                )
            })?;
        }
        Ok(match bits {
            0 => Relations::DEFAULT,
            b => Relations(b),
        })
    }

    /// The relation types an edge of `kind` stands for (typed or lexical), as bits.
    pub fn of_kind(kind: &str) -> u16 {
        Self::bit(kind).unwrap_or_else(|| {
            LEXICAL_RELATIONS
                .iter()
                .find(|(k, _)| *k == kind)
                .map_or(0, |(_, rels)| {
                    rels.iter()
                        .filter_map(|r| Self::bit(r))
                        .fold(0, |a, b| a | b)
                })
        })
    }

    pub fn admits(self, bits: u16) -> bool {
        self.0 & bits != 0
    }

    pub fn names(self) -> Vec<&'static str> {
        RELATIONS
            .iter()
            .enumerate()
            .filter(|(i, _)| self.0 & (1 << i) != 0)
            .map(|(_, r)| *r)
            .collect()
    }
}

pub const DEFAULT_DEPTH: usize = 3;
pub const MAX_DEPTH: usize = 32;
pub const DEFAULT_LIMIT: usize = 50;
pub const MAX_LIMIT: usize = 500;
pub const DEFAULT_TIMEOUT_MS: u64 = 10_000;
pub const MAX_TIMEOUT_MS: u64 = 60_000;
/// Nodes one walk visits at most (the walk stops and says so).
pub const MAX_VISITED: usize = 50_000;
/// Targets a query seeds, at most.
pub const MAX_TARGETS: usize = 20;
/// Boundary rows listed (causes stay exact).
pub const MAX_BOUNDARIES: usize = 50;
/// Modules listed.
const MAX_MODULES: usize = 10;

#[derive(Debug, Clone)]
pub struct Query {
    pub target: String,
    pub direction: Direction,
    pub max_depth: usize,
    pub relations: Relations,
    pub min_confidence: f64,
    pub include_tests: bool,
    /// Items per depth tier.
    pub limit: usize,
    /// Items skipped per depth tier.
    pub offset: usize,
    pub summary_only: bool,
    pub timeout: Duration,
    /// How each tier is sorted.
    pub order: Order,
}

impl Query {
    pub fn new(target: &str) -> Query {
        Query {
            target: target.to_string(),
            direction: Direction::Upstream,
            max_depth: DEFAULT_DEPTH,
            relations: Relations::DEFAULT,
            min_confidence: 0.0,
            include_tests: false,
            limit: DEFAULT_LIMIT,
            offset: 0,
            summary_only: false,
            timeout: Duration::from_millis(DEFAULT_TIMEOUT_MS),
            order: Order::Path,
        }
    }

    /// Apply `--name=value` flags (the `symbolgraph impact` and `index impact` CLIs).
    pub fn apply_flags<I: IntoIterator<Item = String>>(&mut self, flags: I) -> Result<(), String> {
        for flag in flags {
            let (name, value) = flag
                .strip_prefix("--")
                .and_then(|f| f.split_once('='))
                .ok_or_else(|| format!("expected --name=value, got {flag:?}"))?;
            let set = QUERY_FLAGS
                .iter()
                .find(|(n, _)| *n == name)
                .map(|(_, set)| *set)
                .ok_or_else(|| format!("unknown impact flag --{name}"))?;
            set(self, value).map_err(|e| format!("--{name}: {e}"))?;
        }
        Ok(())
    }
}

type Setter = fn(&mut Query, &str) -> Result<(), String>;

/// The query flags and what each sets.
const QUERY_FLAGS: &[(&str, Setter)] = &[
    ("direction", set_direction),
    ("max-depth", set_max_depth),
    ("relation-types", set_relations),
    ("min-confidence", set_min_confidence),
    ("include-tests", set_include_tests),
    ("limit", set_limit),
    ("offset", set_offset),
    ("summary-only", set_summary_only),
    ("timeout-ms", set_timeout),
    ("order", set_order),
];

fn set_direction(q: &mut Query, v: &str) -> Result<(), String> {
    q.direction = Direction::parse(v).ok_or("use upstream or downstream")?;
    Ok(())
}

fn set_max_depth(q: &mut Query, v: &str) -> Result<(), String> {
    q.max_depth = bounded(v, 1, MAX_DEPTH as u64)? as usize;
    Ok(())
}

fn set_relations(q: &mut Query, v: &str) -> Result<(), String> {
    q.relations = Relations::parse(v)?;
    Ok(())
}

fn set_min_confidence(q: &mut Query, v: &str) -> Result<(), String> {
    let c: f64 = v.parse().map_err(|_| "not a number")?;
    if !(0.0..=1.0).contains(&c) {
        return Err("must be between 0 and 1".into());
    }
    q.min_confidence = c;
    Ok(())
}

fn set_include_tests(q: &mut Query, v: &str) -> Result<(), String> {
    q.include_tests = boolean(v)?;
    Ok(())
}

fn set_limit(q: &mut Query, v: &str) -> Result<(), String> {
    q.limit = bounded(v, 1, MAX_LIMIT as u64)? as usize;
    Ok(())
}

fn set_offset(q: &mut Query, v: &str) -> Result<(), String> {
    q.offset = bounded(v, 0, MAX_VISITED as u64)? as usize;
    Ok(())
}

fn set_summary_only(q: &mut Query, v: &str) -> Result<(), String> {
    q.summary_only = boolean(v)?;
    Ok(())
}

fn set_timeout(q: &mut Query, v: &str) -> Result<(), String> {
    q.timeout = Duration::from_millis(bounded(v, 1, MAX_TIMEOUT_MS)?);
    Ok(())
}

fn set_order(q: &mut Query, v: &str) -> Result<(), String> {
    q.order = Order::parse(v).ok_or("use path or score")?;
    Ok(())
}

pub(super) fn bounded(v: &str, lo: u64, hi: u64) -> Result<u64, String> {
    let n: u64 = v.parse().map_err(|_| "not a whole number")?;
    if !(lo..=hi).contains(&n) {
        return Err(format!("must be between {lo} and {hi}"));
    }
    Ok(n)
}

pub(super) fn boolean(v: &str) -> Result<bool, String> {
    match v {
        "true" => Ok(true),
        "false" => Ok(false),
        _ => Err("use true or false".into()),
    }
}

// ---------------------------------------------------------------------------
// The graph a walk reads
// ---------------------------------------------------------------------------

/// A symbol node's facts.
#[derive(Debug, Clone)]
pub struct SymbolFacts {
    pub name: String,
    /// The graph's id of the name (drops are keyed on it).
    pub name_id: u32,
    pub kind: String,
    pub line: u32,
}

/// Where a node sits, as ids: its file, its line (0 for a file node) and its name.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub struct NodeKey {
    pub file: u32,
    pub line: u32,
    pub name: Option<u32>,
}

/// Table labels of an edge.
pub struct Labels<'a> {
    pub kind: &'a str,
    pub layer: &'a str,
    pub provenance: &'a str,
    pub reason: &'a str,
    pub access: &'a str,
}

/// How a target was found.
#[derive(Debug, Clone, Default)]
pub struct Lookup {
    pub nodes: Vec<u32>,
    /// `uid`, `path`, `qualified`, `name`, or empty when nothing matched.
    pub matched: &'static str,
    pub truncated: bool,
}

/// One resolver drop that bounds an answer.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct Boundary {
    pub cause: String,
    /// The dropped name (upstream), or empty for a file's drops (downstream).
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    pub path: String,
    pub count: u32,
}

/// The line and module of the import row behind a Python IMPORTS edge, when known
/// ([`Graph::python_import_sites`]).
pub type ImportSite = Option<(u32, String)>;

/// The graph behind search, explain and impact, as a walk reads it. Nodes are files
/// `0..file_count()` then symbols. Two implementations: the code index's snapshot and
/// the legacy per-call graph (file nodes only).
pub trait Graph {
    fn file_count(&self) -> u32;
    /// Whether this graph has a symbol-bearing code-index snapshot rather than only
    /// legacy file nodes.
    fn has_symbol_snapshot(&self) -> bool {
        true
    }
    fn path(&self, file: u32) -> &str;
    /// The file a node belongs to.
    fn file_of(&self, node: u32) -> Result<u32, String>;
    /// The symbol behind a node; None for a file node.
    fn symbol(&self, node: u32) -> Result<Option<SymbolFacts>, String>;
    /// A node's file, line and name id without reading its strings: the walk's sort
    /// key (files and names are numbered in path and name order).
    fn key(&self, node: u32) -> Result<NodeKey, String> {
        let file = self.file_of(node)?;
        Ok(match self.symbol(node)? {
            Some(s) => NodeKey {
                file,
                line: s.line,
                name: Some(s.name_id),
            },
            None => NodeKey {
                file,
                line: 0,
                name: None,
            },
        })
    }
    /// A node's edges in `dir` (every layer; the walk filters).
    fn edges(&self, node: u32, dir: Direction) -> Result<Vec<Edge>, String>;
    fn labels(&self, e: &Edge) -> Labels<'_>;
    /// Whether a file's code is walked on resolved symbol edges (its language has a
    /// resolver) rather than lexical file edges.
    fn resolved(&self, file: u32) -> bool;
    /// Whether a node is test or fixture code (`testkind`): a file node by its file's
    /// class, a symbol node by its own (an inline Rust test in a production file is
    /// test code). What `include_tests=false` leaves out.
    fn is_test_node(&self, node: u32) -> Result<bool, String>;
    /// [`Graph::key`] and [`Graph::is_test_node`] of one node together, for the walk's
    /// hot path: a graph that decodes a stored row for both answers it from one read.
    fn key_and_test(&self, node: u32) -> Result<(NodeKey, bool), String> {
        Ok((self.key(node)?, self.is_test_node(node)?))
    }
    /// The nodes a target names.
    fn lookup(&self, target: &str) -> Result<Lookup, String>;
    /// The file node of a repository-relative path.
    fn file_node(&self, path: &str) -> Result<Option<u32>, String>;
    /// The non-local symbol nodes a file declares (none in a graph without symbol nodes).
    fn file_symbols(&self, file: u32) -> Result<Vec<u32>, String>;
    /// Resolver drops that could hide a dependent: upstream, of references to `names`;
    /// downstream, in `files`.
    fn drops(
        &self,
        _names: &BTreeSet<u32>,
        _files: &BTreeSet<u32>,
        _dir: Direction,
    ) -> Result<Vec<Boundary>, String> {
        Ok(Vec::new())
    }
    /// The import-cycle report, when this graph computes one.
    fn import_cycles(&self) -> Option<&super::cycles::CycleReport> {
        None
    }
    /// For each `(from, to)` pair of files joined by a Python module-level IMPORTS edge,
    /// the line and module of `from`'s module-level import row behind it (None for a pair
    /// no row was found for); None when the graph cannot read them at all, such as a
    /// snapshot whose store has moved to another generation (G-PYIMPORT).
    fn python_import_sites(&self, _pairs: &[(u32, u32)]) -> Option<Vec<ImportSite>> {
        None
    }
    /// The execution flows of this graph (C-FLOWS): None when it has none to offer (the
    /// legacy file graph), an error when their build ran out of budget or failed.
    fn flow_index(&self) -> Option<Result<&FlowIndex, &Unavailable>> {
        None
    }

    /// The indexed files whose import rows name the module at `path` (a file the index
    /// may no longer hold), read from the store's import table by module path: the
    /// changeset's fallback for a moved symbol whose old file is gone from a fresh index
    /// (C-CLASSES). An over-approximation for module-path languages. None when this
    /// graph has no import table, or the path's language has no module-path rule.
    fn importers_of_path(&self, _path: &str) -> Result<Option<Vec<String>>, String> {
        Ok(None)
    }
    /// Visit each import row of an indexed TS/JS file whose non-relative specifier (a
    /// package, or a path alias the resolver does not map) names no file, with the
    /// importing path. Such an import resolves to nothing, so no edge and no target key
    /// records what it reaches: the changeset's check that a moved export has no
    /// importer hidden behind an alias (C-CLASSES). False when this graph has no import
    /// table.
    fn visit_unresolved_imports(
        &self,
        _visit: &mut dyn FnMut(&str, &super::facts::ImportFact),
    ) -> Result<bool, String> {
        Ok(false)
    }
    /// Visit the use references of the bare `name` in indexed files (the `refs` rows of
    /// `occurrences::USE_KINDS`, matched through `names.id`), in path, line and column
    /// order, at most `limit` of them, each with its containing symbol and the resolver's
    /// drop causes for that name in that file: the changeset's severed callers
    /// (C-SEVERED.1). Some(true) when more rows exist past `limit`; None when this graph
    /// has no reference table.
    fn visit_name_refs(
        &self,
        _name: &str,
        _limit: usize,
        _visit: &mut dyn FnMut(NameRef<'_>),
    ) -> Result<Option<bool>, String> {
        Ok(None)
    }
}

/// One use reference of a name, as [`Graph::visit_name_refs`] reads it.
#[derive(Debug, Clone, Copy)]
pub struct NameRef<'a> {
    pub path: &'a str,
    pub line: u32,
    /// The containing symbol's qualified name and kind; None at file scope.
    pub caller: Option<(&'a str, &'a str)>,
    /// The resolver's drop causes for the name in that file, comma-joined in cause
    /// order; None when it recorded none.
    pub drop_cause: Option<&'a str>,
}

/// The layer a node's own edges are walked on.
fn layer_for<G: Graph + ?Sized>(g: &G, file: u32) -> &'static str {
    match g.resolved(file) {
        true => "symbol",
        false => "structure",
    }
}

/// The symbol kinds that seed through their members.
const TYPE_KINDS: &[&str] = &["Class", "Interface", "Struct"];

/// A walk's start: a node and why it is one.
#[derive(Debug, Clone, Copy)]
struct Seed {
    node: u32,
    /// None for a named target, else what the type target added.
    by: Option<&'static str>,
}

/// The seeds of `lookup`: a symbol of an unresolved language walks from its file; a type
/// is also seeded by [`type_members`].
fn seeds<G: Graph + ?Sized>(g: &G, lookup: &Lookup, dir: Direction) -> Result<Vec<Seed>, String> {
    let mut out: Vec<Seed> = Vec::new();
    let mut seen = BTreeSet::new();
    let mut add = |out: &mut Vec<Seed>, node: u32, by| {
        if seen.insert(node) {
            out.push(Seed { node, by });
        }
    };
    for &n in &lookup.nodes {
        let file = g.file_of(n)?;
        if !g.resolved(file) {
            add(&mut out, file, None);
            continue;
        }
        add(&mut out, n, None);
        let extra = match g.symbol(n)? {
            // a file walks with what it declares: named imports point at symbols
            None => g
                .file_symbols(file)?
                .into_iter()
                .map(|s| (s, "declared"))
                .collect(),
            Some(s) if TYPE_KINDS.contains(&s.kind.as_str()) => type_members(g, n, file, dir)?,
            Some(_) => Vec::new(),
        };
        for (node, by) in extra {
            add(&mut out, node, Some(by));
        }
    }
    Ok(out)
}

/// The seed nodes of `lookup` walking in `dir` (trace's ends).
pub(super) fn seed_nodes<G: Graph + ?Sized>(
    g: &G,
    lookup: &Lookup,
    dir: Direction,
) -> Result<Vec<u32>, String> {
    Ok(seeds(g, lookup, dir)?.into_iter().map(|s| s.node).collect())
}

/// What a type target adds to its seeds: upstream, its constructors and its file (the
/// ways callers reach a type); downstream, its members (what it depends on is what they
/// use).
fn type_members<G: Graph + ?Sized>(
    g: &G,
    ty: u32,
    file: u32,
    dir: Direction,
) -> Result<Vec<(u32, &'static str)>, String> {
    let mut out = Vec::new();
    for e in g.edges(ty, Direction::Downstream)? {
        let l = g.labels(&e);
        if l.layer != "symbol" || !matches!(l.kind, "HAS_METHOD" | "HAS_PROPERTY") {
            continue;
        }
        let member = g.symbol(e.node)?;
        match dir {
            Direction::Upstream if member.is_some_and(|m| m.kind == "Constructor") => {
                out.push((e.node, "constructor"))
            }
            Direction::Downstream => out.push((e.node, "member")),
            Direction::Upstream => {}
        }
    }
    if dir == Direction::Upstream {
        out.push((file, "file"));
    }
    Ok(out)
}

// ---------------------------------------------------------------------------
// The walk
// ---------------------------------------------------------------------------

/// A node the walk reached.
#[derive(Debug, Clone, Copy)]
struct Reached {
    node: u32,
    key: NodeKey,
    depth: usize,
    /// The best parent: the node at the previous depth it scores highest from (the
    /// resolved file, for a dependent the cross-layer bridge found).
    parent: u32,
    /// The edge from the best parent.
    edge: Edge,
    /// Product of the edge confidences along the best parent's path.
    confidence: f64,
    /// Every hop of that path scope-proven.
    scoped: bool,
    /// The best score over every admitted edge from the previous depth (C-WEIGHTED).
    score: f64,
    /// What those edges break, as [`BreakKind`] bits.
    breaks: u8,
}

/// A frontier node: what its children score from.
#[derive(Debug, Clone, Copy)]
struct Step {
    node: u32,
    confidence: f64,
    scoped: bool,
    score: f64,
}

/// An admitted edge from a frontier node: a candidate best parent of `edge.node`.
struct Offer<'a> {
    from: Step,
    /// The parent the item names (`from.node`, or the file the bridge read).
    parent: u32,
    edge: Edge,
    kind: &'a str,
    confidence: f64,
    scope: bool,
    bridged: bool,
}

#[derive(Default)]
struct Walk {
    reached: Vec<Reached>,
    tests_excluded: usize,
    below_confidence: usize,
    truncated: bool,
    timed_out: bool,
    lexical: bool,
    resolved: bool,
    /// Dependents the cross-layer bridge found.
    lexical_dependents: usize,
}

struct Visited(Vec<u64>);

impl Visited {
    fn insert(&mut self, n: u32) -> bool {
        let (w, b) = ((n / 64) as usize, 1u64 << (n % 64));
        if w >= self.0.len() {
            self.0.resize(w + 1, 0);
        }
        let fresh = self.0[w] & b == 0;
        self.0[w] |= b;
        fresh
    }

    fn contains(&self, n: u32) -> bool {
        self.0
            .get((n / 64) as usize)
            .is_some_and(|w| w & (1u64 << (n % 64)) != 0)
    }
}

/// Scores closer than this are equal: one product of the same factors taken in another
/// order can differ in its last bits, and that must not pick a different parent.
const SCORE_EPSILON: f64 = 1e-12;

/// The cross-layer bridge into a resolved `file` (upstream): its `structure` in-edges
/// from files of languages without a resolver, within `q`'s relation types, each admitted
/// at `LEXICAL_CONFIDENCE`; and how many of them `min_confidence` refused.
fn bridge_edges<G: Graph + ?Sized>(
    g: &G,
    q: &Query,
    file: u32,
) -> Result<(Vec<Edge>, usize), String> {
    let admitted = csr::quantize_confidence(super::edges::LEXICAL_CONFIDENCE)
        >= csr::quantize_confidence(q.min_confidence);
    let (mut out, mut below) = (Vec::new(), 0);
    for e in g.edges(file, Direction::Upstream)? {
        let l = g.labels(&e);
        if l.layer != "structure"
            || !q.relations.admits(Relations::of_kind(l.kind))
            || g.resolved(g.file_of(e.node)?)
        {
            continue;
        }
        match admitted {
            true => out.push(e),
            false => below += 1,
        }
    }
    Ok((out, below))
}

/// A walk in progress.
struct Walker {
    w: Walk,
    visited: Visited,
    /// Nodes admitted, seeds included (the visit cap's count).
    seen_count: usize,
}

impl Walker {
    /// Offer one candidate parent to this level (`level`: node → its row in
    /// `w.reached`). A node already met at this level keeps the best parent (the first
    /// met on equal scores); a node of an earlier level, or test code left out, is not
    /// re-entered. False when the visit cap is hit.
    fn offer<G: Graph + ?Sized>(
        &mut self,
        g: &G,
        q: &Query,
        level: &mut HashMap<u32, usize>,
        depth: usize,
        o: Offer<'_>,
    ) -> Result<bool, String> {
        let w = &mut self.w;
        let node = o.edge.node;
        let score = weights::hop(o.from.score, o.confidence, o.kind, q.direction);
        let breaks = weights::break_kind(o.kind).bit();
        let confidence = o.from.confidence * o.confidence;
        let scoped = o.from.scoped && o.scope;
        if let Some(&i) = level.get(&node) {
            let r = &mut w.reached[i];
            r.breaks |= breaks;
            if score > r.score + SCORE_EPSILON {
                r.parent = o.parent;
                r.edge = o.edge;
                r.confidence = confidence;
                r.scoped = scoped;
                r.score = score;
            }
            return Ok(true);
        }
        if !self.visited.insert(node) {
            return Ok(true);
        }
        let (key, test) = g.key_and_test(node)?;
        if !q.include_tests && test {
            w.tests_excluded += 1;
            return Ok(true);
        }
        self.seen_count += 1;
        if self.seen_count > MAX_VISITED {
            w.truncated = true;
            return Ok(false);
        }
        note_layer(g, w, key.file);
        if o.bridged {
            w.lexical_dependents += 1;
        }
        level.insert(node, w.reached.len());
        w.reached.push(Reached {
            node,
            key,
            depth,
            parent: o.parent,
            edge: o.edge,
            confidence,
            scoped,
            score,
            breaks,
        });
        Ok(true)
    }
}

/// Breadth-first from `seeds` in `dir`, level by level, within the query's filters and
/// the visit and time caps. Each level is complete before the next starts, so a node's
/// score is the best over every parent at the previous level, whatever order the edges
/// come in; the nodes and depths are the first-visit walk's.
fn walk<G: Graph + ?Sized>(g: &G, q: &Query, seeds: &[Seed]) -> Result<Walk, String> {
    let started = Instant::now();
    let min_q = csr::quantize_confidence(q.min_confidence);
    let mut walker = Walker {
        w: Walk::default(),
        visited: Visited(Vec::new()),
        seen_count: seeds.len(),
    };
    // resolved files whose structure in-edges the bridge has read (once per walk)
    let mut bridged_files = Visited(Vec::new());
    let mut frontier: Vec<Step> = Vec::new();
    for s in seeds {
        walker.visited.insert(s.node);
        frontier.push(Step {
            node: s.node,
            confidence: 1.0,
            scoped: true,
            score: 1.0,
        });
        note_layer(g, &mut walker.w, g.file_of(s.node)?);
    }
    'depths: for depth in 1..=q.max_depth {
        let start = walker.w.reached.len();
        let mut level: HashMap<u32, usize> = HashMap::new();
        // the best frontier node of each resolved file this level expands: what the
        // dependents the bridge finds there score from
        let mut bridge: BTreeMap<u32, Step> = BTreeMap::new();
        for &from in &frontier {
            if started.elapsed() > q.timeout {
                walker.w.timed_out = true;
                break 'depths;
            }
            let file = g.file_of(from.node)?;
            let layer = layer_for(g, file);
            if q.direction == Direction::Upstream
                && layer == "symbol"
                && !bridged_files.contains(file)
            {
                bridge
                    .entry(file)
                    .and_modify(|b| {
                        if from.score > b.score + SCORE_EPSILON {
                            *b = from;
                        }
                    })
                    .or_insert(from);
            }
            for e in g.edges(from.node, q.direction)? {
                let l = g.labels(&e);
                if l.layer != layer || !q.relations.admits(Relations::of_kind(l.kind)) {
                    continue;
                }
                if e.confidence < min_q {
                    walker.w.below_confidence += 1;
                    continue;
                }
                let o = Offer {
                    from,
                    parent: from.node,
                    edge: e,
                    kind: l.kind,
                    confidence: csr::confidence_of(e.confidence),
                    scope: l.provenance == "scope",
                    bridged: false,
                };
                if !walker.offer(g, q, &mut level, depth, o)? {
                    break 'depths;
                }
            }
        }
        for (file, from) in bridge {
            if started.elapsed() > q.timeout {
                walker.w.timed_out = true;
                break 'depths;
            }
            bridged_files.insert(file);
            let (edges, below) = bridge_edges(g, q, file)?;
            walker.w.below_confidence += below;
            for e in edges {
                let o = Offer {
                    from,
                    parent: file,
                    edge: e,
                    kind: g.labels(&e).kind,
                    confidence: super::edges::LEXICAL_CONFIDENCE,
                    scope: false,
                    bridged: true,
                };
                if !walker.offer(g, q, &mut level, depth, o)? {
                    break 'depths;
                }
            }
        }
        if walker.w.reached.len() == start {
            break;
        }
        frontier = walker.w.reached[start..]
            .iter()
            .map(|r| Step {
                node: r.node,
                confidence: r.confidence,
                scoped: r.scoped,
                score: r.score,
            })
            .collect();
    }
    Ok(walker.w)
}

fn note_layer<G: Graph + ?Sized>(g: &G, w: &mut Walk, file: u32) {
    match g.resolved(file) {
        true => w.resolved = true,
        false => w.lexical = true,
    }
}

// ---------------------------------------------------------------------------
// The answer
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "UPPERCASE")]
pub enum Risk {
    Critical,
    High,
    Medium,
    Low,
    Unknown,
}

impl Risk {
    pub fn as_str(self) -> &'static str {
        match self {
            Risk::Critical => "CRITICAL",
            Risk::High => "HIGH",
            Risk::Medium => "MEDIUM",
            Risk::Low => "LOW",
            Risk::Unknown => "UNKNOWN",
        }
    }
}

/// What risk is scored on.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct Metrics {
    /// Dependents at depth 1.
    pub direct: usize,
    /// Affected execution flows; None when the graph has none to count.
    pub flows: Option<usize>,
    pub modules: usize,
    pub impacted: usize,
}

/// A risk level and the thresholds that reach it: any one metric at or over its
/// threshold does (PAR-IMP-04).
pub struct RiskRule {
    pub level: Risk,
    pub direct: usize,
    pub flows: usize,
    pub modules: usize,
    pub impacted: usize,
}

/// The risk levels above LOW, highest first.
pub const RISK_RULES: &[RiskRule] = &[
    RiskRule {
        level: Risk::Critical,
        direct: 30,
        flows: 5,
        modules: 5,
        impacted: 200,
    },
    RiskRule {
        level: Risk::High,
        direct: 15,
        flows: 3,
        modules: 3,
        impacted: 100,
    },
    RiskRule {
        level: Risk::Medium,
        direct: 5,
        flows: usize::MAX,
        modules: usize::MAX,
        impacted: 30,
    },
];

/// The level `m` reaches; LOW when no rule does.
pub fn risk_level(m: Metrics) -> Risk {
    RISK_RULES
        .iter()
        .find(|r| {
            m.direct >= r.direct
                || m.flows.is_some_and(|f| f >= r.flows)
                || m.modules >= r.modules
                || m.impacted >= r.impacted
        })
        .map_or(Risk::Low, |r| r.level)
}

/// Depth-tier labels per direction; the last one covers every deeper tier.
fn tier_label(dir: Direction, depth: usize) -> &'static str {
    const UP: &[&str] = &["WILL BREAK", "LIKELY AFFECTED", "MAY NEED TESTING"];
    const DOWN: &[&str] = &["DIRECT DEPENDENCY", "TRANSITIVE DEPENDENCY"];
    let labels = match dir {
        Direction::Upstream => UP,
        Direction::Downstream => DOWN,
    };
    labels[(depth - 1).min(labels.len() - 1)]
}

/// The module of a path: its first two directories (`.` for the top level). Areas
/// (SYM-08, WS-38) replace this once they exist.
pub fn module_of(path: &str) -> &str {
    let dir = path.rsplit_once('/').map_or("", |(d, _)| d);
    if dir.is_empty() {
        return ".";
    }
    match dir.match_indices('/').nth(1) {
        Some((i, _)) => &dir[..i],
        None => dir,
    }
}

/// A node as the answer lists it.
#[derive(Debug, Clone, Serialize)]
pub struct Item {
    /// `Container.name` for a member, the name otherwise; absent for file-level code.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    /// The symbol kind, or `File` for a file's top-level code.
    pub kind: String,
    pub path: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub line: Option<u32>,
    /// The kind of the edge from its best parent (`via`).
    pub edge: String,
    /// Product of the edge confidences along the best parent's path.
    pub confidence: f64,
    /// How strongly it is coupled to the target, in [0, 1], four decimal places: the
    /// best over its parents of the parent's score × edge confidence × relation weight ×
    /// 0.6, and 0 under 0.05 ([`super::impact_weights`], C-WEIGHTED).
    pub score: f64,
    /// What the edge from its best parent breaks: `call`, `type`, `import` or `use`.
    pub break_kind: &'static str,
    /// `scope` when every hop is scope-proven, else `lexical`.
    pub provenance: &'static str,
    pub reason: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub access: Option<String>,
    /// Its best parent: the node it scores highest from at the previous depth (the
    /// file, for a dependent the cross-layer bridge found).
    pub via: String,
}

#[derive(Debug, Clone, Serialize)]
pub struct Target {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    pub kind: String,
    pub path: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub line: Option<u32>,
    /// What a type target added (`constructor`, `file`, `member`) or a file target
    /// (`declared`: its symbols).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub seeded_by: Option<&'static str>,
}

#[derive(Debug, Clone, Serialize)]
pub struct Tier {
    pub depth: usize,
    pub label: &'static str,
    pub total: usize,
    pub offset: usize,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub items: Option<Vec<Item>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub next_offset: Option<usize>,
}

#[derive(Debug, Clone, Serialize, Default)]
pub struct Counts {
    pub total: usize,
    /// Nodes per depth, from depth 1.
    pub by_depth: Vec<usize>,
    pub direct: usize,
    /// Dependents at depth 1 with a call edge into a target (C-WEIGHTED); `direct`, the
    /// risk metric, is unchanged.
    pub direct_calls: usize,
    /// Dependents at depth 1 with an import edge into a target.
    pub importers: usize,
    pub files: usize,
    pub modules: usize,
    /// Test and fixture nodes left out (`include_tests=false`): files and symbols.
    pub tests_excluded: usize,
    /// Edges below `min_confidence`.
    pub below_confidence: usize,
}

/// Execution flows one answer lists at most (`affected_flows_total` keeps the count).
pub const MAX_AFFECTED_FLOWS: usize = 10;

/// One execution flow the target or a dependent is a member of (C-FLOWS).
#[derive(Debug, Clone, Serialize)]
pub struct AffectedFlow {
    /// The flow's position in `index flows` for the same generation; a changed symbol's
    /// `flows` (scope=) lists the same ids.
    pub id: u32,
    pub label: String,
    /// `cross` when the flow spans two or more communities.
    pub class: FlowClass,
    /// The flow's best-scoring entry point.
    pub entry: FlowEntry,
    /// The flow's members this answer reaches: the targets and their dependents.
    pub touched_steps: usize,
    /// The walk depth of the nearest of them: 0 for a target itself.
    pub first_touch_depth: usize,
}

#[derive(Debug, Clone, Serialize)]
pub struct ModuleCount {
    pub module: String,
    pub count: usize,
}

/// The epistemic completeness envelope (PAR-IMP-05).
#[derive(Debug, Clone, Serialize, Default)]
pub struct Epistemic {
    /// `exact` | `lower_bound`, about the dependents.
    pub completeness: &'static str,
    /// Occurrences by cause; coverage losses appear as `coverage:<reason>`. A
    /// `flows_unavailable:*` or `flows_truncated:*` cause is about the affected flows only
    /// and does not make the completeness a lower bound.
    pub causes: BTreeMap<String, u64>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub boundaries: Vec<Boundary>,
}

#[derive(Debug, Clone, Serialize)]
pub struct Impact {
    /// The query.
    pub symbol: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub targets: Vec<Target>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub targets_truncated: bool,
    /// Files of the named targets.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub defined_in: Vec<String>,
    pub direction: Direction,
    pub max_depth: usize,
    pub relation_types: Vec<&'static str>,
    #[serde(skip_serializing_if = "is_zero")]
    pub min_confidence: f64,
    pub include_tests: bool,
    /// How each tier is sorted; absent for `path`, the default.
    #[serde(skip_serializing_if = "Order::is_path")]
    pub order: Order,
    /// `resolved` (symbol edges), `lexical` (file edges), `mixed`, or `none` when no
    /// target was found.
    pub graph: &'static str,
    pub impacted_count: Option<usize>,
    pub counts: Counts,
    pub by_depth: Vec<Tier>,
    /// Scored on upstream dependents; absent downstream.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub risk: Option<Risk>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub risk_note: Option<String>,
    pub affected_modules: Vec<ModuleCount>,
    /// Execution flows the targets or their dependents are members of, nearest first,
    /// at most [`MAX_AFFECTED_FLOWS`]. Null downstream, on a graph without flows, for a
    /// walk that reached no resolver-backed file (flows exist only over resolved calls),
    /// or when the generation's flow index is not built yet or its build ran out of budget
    /// (a `flows_unavailable:*` cause says so). When a bound shaped the generation's flows
    /// (a `flows_truncated:*` cause per bound), the list is a lower bound.
    pub affected_flows: Option<Vec<AffectedFlow>>,
    /// Every affected flow, listed or not: the figure the flow risk thresholds read.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub affected_flows_total: Option<usize>,
    /// The entry path of every affected flow, listed or not, each once: a flow past the
    /// [`MAX_AFFECTED_FLOWS`] cut still counted toward the risk, so its entry is part of
    /// the freshness input the caller builds (not serialized).
    #[serde(skip)]
    pub affected_flow_entry_paths: Vec<String>,
    pub epistemic: Epistemic,
    /// Import cycles (PAR-IMP-08) through a target's file.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub import_cycles: Vec<super::cycles::Component>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub truncated: bool,
    /// The walk hit its time budget.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub partial: bool,
    pub generated_at: String,
}

fn is_zero(v: &f64) -> bool {
    *v == 0.0
}

fn now() -> String {
    chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Secs, true)
}

/// Display name of a node: `Container.name` for a member, the name, or the path.
fn display<G: Graph + ?Sized>(g: &G, node: u32) -> Result<(Option<String>, String, u32), String> {
    let file = g.file_of(node)?;
    let Some(s) = g.symbol(node)? else {
        return Ok((None, "File".into(), file));
    };
    let container = g
        .edges(node, Direction::Upstream)?
        .into_iter()
        .find(|e| matches!(g.labels(e).kind, "HAS_METHOD" | "HAS_PROPERTY"))
        .map(|e| g.symbol(e.node))
        .transpose()?
        .flatten();
    let name = match container {
        Some(c) => format!("{}.{}", c.name, s.name),
        None => s.name,
    };
    Ok((Some(name), s.kind, file))
}

fn line_of<G: Graph + ?Sized>(g: &G, node: u32) -> Result<Option<u32>, String> {
    Ok(g.symbol(node)?.map(|s| s.line))
}

fn item<G: Graph + ?Sized>(g: &G, r: &Reached) -> Result<Item, String> {
    let (name, kind, file) = display(g, r.node)?;
    let (parent_name, _, parent_file) = display(g, r.parent)?;
    let l = g.labels(&r.edge);
    Ok(Item {
        name,
        kind,
        path: g.path(file).to_string(),
        line: line_of(g, r.node)?,
        edge: l.kind.to_string(),
        confidence: (r.confidence * 1000.0).round() / 1000.0,
        score: weights::reported(r.score),
        break_kind: weights::break_kind(l.kind).as_str(),
        provenance: if r.scoped { "scope" } else { "lexical" },
        reason: l.reason.to_string(),
        access: (!l.access.is_empty()).then(|| l.access.to_string()),
        via: parent_name.unwrap_or_else(|| g.path(parent_file).to_string()),
    })
}

/// Run `q` on `g`. `losses` is the answering index's coverage loss counts.
pub fn run<G: Graph + ?Sized>(
    g: &G,
    q: &Query,
    losses: &BTreeMap<String, usize>,
) -> Result<Impact, String> {
    run_lookup(g, q, g.lookup(&q.target)?, losses)
}

/// Run `q` from given nodes instead of a looked-up target (detect_changes seeds the
/// walk with the changed symbols).
pub fn run_nodes<G: Graph + ?Sized>(
    g: &G,
    q: &Query,
    nodes: Vec<u32>,
    losses: &BTreeMap<String, usize>,
) -> Result<Impact, String> {
    let lookup = Lookup {
        nodes,
        matched: "changes",
        truncated: false,
    };
    run_lookup(g, q, lookup, losses)
}

/// Dependents one hop upstream of `node` within `q`'s filters, the cross-layer bridge's
/// included (as the walk's depth 1 counts them).
pub fn direct_dependents<G: Graph + ?Sized>(g: &G, q: &Query, node: u32) -> Result<usize, String> {
    let file = g.file_of(node)?;
    let layer = layer_for(g, file);
    let min_q = csr::quantize_confidence(q.min_confidence);
    let mut seen = BTreeSet::new();
    for e in g.edges(node, Direction::Upstream)? {
        let l = g.labels(&e);
        if l.layer == layer
            && q.relations.admits(Relations::of_kind(l.kind))
            && e.confidence >= min_q
            && (q.include_tests || !g.is_test_node(e.node)?)
        {
            seen.insert(e.node);
        }
    }
    if layer == "symbol" {
        for e in bridge_edges(g, q, file)?.0 {
            if q.include_tests || !g.is_test_node(e.node)? {
                seen.insert(e.node);
            }
        }
    }
    Ok(seen.len())
}

fn run_lookup<G: Graph + ?Sized>(
    g: &G,
    q: &Query,
    lookup: Lookup,
    losses: &BTreeMap<String, usize>,
) -> Result<Impact, String> {
    let seeds = seeds(g, &lookup, q.direction)?;
    let w = walk(g, q, &seeds)?;

    let mut targets = Vec::new();
    let mut defined_in = BTreeSet::new();
    let listed_seeds = seeds.len().min(MAX_TARGETS);
    for s in seeds.iter().filter(|s| s.by.is_none()) {
        defined_in.insert(g.path(g.file_of(s.node)?).to_string());
    }
    for s in &seeds[..listed_seeds] {
        let (name, kind, file) = display(g, s.node)?;
        targets.push(Target {
            name,
            kind,
            path: g.path(file).to_string(),
            line: line_of(g, s.node)?,
            seeded_by: s.by,
        });
    }

    // tiers, each in (path, line, name) order (ids are ranks in path and name order),
    // or with order=score by the reported score first
    let mut per_depth: Vec<Vec<(u32, NodeKey, usize)>> = Vec::new();
    for (i, r) in w.reached.iter().enumerate() {
        if per_depth.len() < r.depth {
            per_depth.resize(r.depth, Vec::new());
        }
        let rank = match q.order {
            Order::Path => 0,
            Order::Score => 10_000 - (weights::reported(r.score) * 10_000.0).round() as u32,
        };
        per_depth[r.depth - 1].push((rank, r.key, i));
    }
    let mut files: Vec<u32> = w.reached.iter().map(|r| r.key.file).collect();
    files.sort_unstable();
    files.dedup();
    let mut modules: BTreeMap<&str, usize> = BTreeMap::new();
    for f in &files {
        *modules.entry(module_of(g.path(*f))).or_default() += 1;
    }
    let mut by_depth = Vec::new();
    for (d, mut rows) in per_depth.into_iter().enumerate() {
        rows.sort_unstable();
        let total = rows.len();
        let page: Vec<usize> = rows
            .iter()
            .skip(q.offset)
            .take(q.limit)
            .map(|r| r.2)
            .collect();
        let end = q.offset + page.len();
        let items = match q.summary_only {
            true => None,
            false => Some(
                page.iter()
                    .map(|i| item(g, &w.reached[*i]))
                    .collect::<Result<Vec<_>, _>>()?,
            ),
        };
        by_depth.push(Tier {
            depth: d + 1,
            label: tier_label(q.direction, d + 1),
            total,
            offset: q.offset,
            items,
            next_offset: (end < total).then_some(end),
        });
    }
    let depth1 = w.reached.iter().filter(|r| r.depth == 1);
    let counts = Counts {
        total: w.reached.len(),
        by_depth: by_depth.iter().map(|t| t.total).collect(),
        direct: by_depth.first().map_or(0, |t| t.total),
        direct_calls: depth1
            .clone()
            .filter(|r| r.breaks & BreakKind::Call.bit() != 0)
            .count(),
        importers: depth1
            .filter(|r| r.breaks & BreakKind::Import.bit() != 0)
            .count(),
        files: files.len(),
        modules: modules.len(),
        tests_excluded: w.tests_excluded,
        below_confidence: w.below_confidence,
    };
    let mut affected: Vec<ModuleCount> = modules
        .into_iter()
        .map(|(module, count)| ModuleCount {
            module: module.to_string(),
            count,
        })
        .collect();
    affected.sort_by(|a, b| b.count.cmp(&a.count).then_with(|| a.module.cmp(&b.module)));
    affected.truncate(MAX_MODULES);

    // `lookup.truncated` is the only thing that means seeds were DROPPED: a target that
    // expands to more than MAX_TARGETS seeds (a file walking with what it declares, a type
    // with its members) keeps every one of them, so the listed-seed cap below is a display
    // cap and must not make the answer a lower bound.
    let mut epistemic = envelope(g, q, lookup.truncated, &seeds, &w, losses)?;
    // Flows are scored upstream, like risk, and only for a target that resolved. They are
    // built over resolved calls alone, so a walk that never reached a resolver-backed file
    // (a lexical-only language) has no flows to count: null, not an empty list that would
    // read as "no flow affected".
    let flows = match (q.direction, lookup.nodes.is_empty(), w.resolved) {
        (Direction::Upstream, false, true) => g.flow_index(),
        _ => None,
    };
    let affected_flows = match flows {
        None => None,
        Some(Ok(index)) => {
            // A bound that bit in the build can keep a symbol out of a flow it runs in, so
            // the list is a lower bound; each such bound is a cause, which, like a build
            // that ran out, leaves completeness about the dependents.
            for (cause, n) in index.truncation.membership_bounds() {
                epistemic.causes.insert(cause.to_string(), n);
            }
            Some(affected_flows(index, &seeds, &w))
        }
        Some(Err(why)) => {
            // The cause is reported, but completeness stays about the dependents: a flow
            // build that ran out bounds the flows and the risk, which `score` notes, and
            // leaves every dependent in the answer found.
            epistemic.causes.insert(why.cause().to_string(), 1);
            None
        }
    };
    let (risk, risk_note) = score(q, &lookup, &counts, &epistemic, affected_flows.as_deref());
    let affected_flows_total = affected_flows.as_ref().map(Vec::len);
    let mut affected_flow_entry_paths: Vec<String> = Vec::new();
    for f in affected_flows.iter().flatten() {
        if !affected_flow_entry_paths.contains(&f.entry.path) {
            affected_flow_entry_paths.push(f.entry.path.clone());
        }
    }
    let affected_flows = affected_flows.map(|mut list| {
        list.truncate(MAX_AFFECTED_FLOWS);
        list
    });
    let import_cycles = cycles_through(g, &seeds)?;

    Ok(Impact {
        symbol: q.target.clone(),
        targets,
        targets_truncated: lookup.truncated || seeds.len() > listed_seeds,
        defined_in: defined_in.into_iter().collect(),
        direction: q.direction,
        max_depth: q.max_depth,
        relation_types: q.relations.names(),
        min_confidence: q.min_confidence,
        include_tests: q.include_tests,
        order: q.order,
        graph: match (w.resolved, w.lexical) {
            (true, true) => "mixed",
            (true, false) => "resolved",
            (false, true) => "lexical",
            (false, false) => "none",
        },
        impacted_count: (!lookup.nodes.is_empty()).then_some(counts.total),
        counts,
        by_depth,
        risk,
        risk_note,
        affected_modules: affected,
        affected_flows,
        affected_flows_total,
        affected_flow_entry_paths,
        epistemic,
        import_cycles,
        truncated: w.truncated,
        partial: w.timed_out,
        generated_at: now(),
    })
}

/// Every flow the walk's seeds (depth 0) or reached nodes are members of, ordered nearest
/// touch first, then `cross` before `intra` (a change that crosses a community boundary is
/// the riskier), then label, then id.
fn affected_flows(index: &FlowIndex, seeds: &[Seed], w: &Walk) -> Vec<AffectedFlow> {
    let mut touched: BTreeMap<u16, (usize, usize)> = BTreeMap::new();
    let reached = seeds
        .iter()
        .map(|s| (s.node, 0))
        .chain(w.reached.iter().map(|r| (r.node, r.depth)));
    for (node, depth) in reached {
        for m in index.of_node(node) {
            let t = touched.entry(m.flow).or_insert((0, depth));
            t.0 += 1;
            t.1 = t.1.min(depth);
        }
    }
    let mut out: Vec<AffectedFlow> = touched
        .into_iter()
        .filter_map(|(flow, (steps, depth))| {
            let h = index.header(flow)?;
            Some(AffectedFlow {
                id: h.id,
                label: h.label.clone(),
                class: h.class,
                entry: h.entry.clone(),
                touched_steps: steps,
                first_touch_depth: depth,
            })
        })
        .collect();
    let cross_first = |c: FlowClass| match c {
        FlowClass::Cross => 0,
        FlowClass::Intra => 1,
    };
    out.sort_by(|a, b| {
        a.first_touch_depth
            .cmp(&b.first_touch_depth)
            .then_with(|| cross_first(a.class).cmp(&cross_first(b.class)))
            .then_with(|| a.label.cmp(&b.label))
            .then_with(|| a.id.cmp(&b.id))
    });
    out
}

/// The prefix of the causes a flow build that gave no index reports.
const FLOWS_UNAVAILABLE: &str = "flows_unavailable:";

/// The prefix of the causes of a flow index a bound shaped
/// ([`super::flows::Truncation::membership_bounds`]).
const FLOWS_TRUNCATED: &str = "flows_truncated:";

/// Flow labels a risk note names at most.
const NOTE_FLOWS: usize = 5;

/// Risk is scored upstream; a missing target is UNKNOWN for either direction.
fn score(
    q: &Query,
    lookup: &Lookup,
    c: &Counts,
    e: &Epistemic,
    flows: Option<&[AffectedFlow]>,
) -> (Option<Risk>, Option<String>) {
    if lookup.nodes.is_empty() {
        return (
            Some(Risk::Unknown),
            Some(format!(
                "no symbol, file or UID named {:?} in the graph",
                q.target
            )),
        );
    }
    if q.direction == Direction::Downstream {
        return (None, None);
    }
    // A flow build that ran out, or one a bound shaped, bounds the risk, not the
    // dependents, so its causes are read apart from the walk's own.
    let (flow_causes, walk_causes): (Vec<&String>, Vec<&String>) = e
        .causes
        .keys()
        .partition(|k| k.starts_with(FLOWS_UNAVAILABLE) || k.starts_with(FLOWS_TRUNCATED));
    let (truncated, flow_causes): (Vec<&String>, Vec<&String>) = flow_causes
        .into_iter()
        .partition(|k| k.starts_with(FLOWS_TRUNCATED));
    let truncated = truncated
        .iter()
        .map(|k| k.as_str())
        .collect::<Vec<_>>()
        .join(", ");
    let bounded = !walk_causes.is_empty();
    let causes = || {
        walk_causes
            .iter()
            .map(|k| k.as_str())
            .collect::<Vec<_>>()
            .join(", ")
    };
    if c.direct == 0 {
        let mut note = "no dependents found: the symbol may be unused, an entry point, or reached \
                        only through dynamic dispatch, reflection or code outside the graph"
            .to_string();
        if bounded {
            note.push_str(&format!("; the graph is a lower bound here ({})", causes()));
        }
        // An entry point has no dependents but can start flows: an answer that could not
        // count them says so here too, not only in its causes.
        if let Some(cause) = flow_causes.first() {
            note.push_str(&format!("; execution flows were not counted ({cause})"));
        } else if flows.is_some_and(|list| !list.is_empty()) && !truncated.is_empty() {
            // the flows it lists beside the note are a lower bound, as with dependents
            note.push_str(&format!(
                "; the execution flows listed are a lower bound ({truncated})"
            ));
        }
        return (Some(Risk::Unknown), Some(note));
    }
    let metrics = Metrics {
        direct: c.direct,
        flows: flows.map(<[AffectedFlow]>::len),
        modules: c.modules,
        impacted: c.total,
    };
    let level = risk_level(metrics);
    let mut notes = Vec::new();
    if bounded {
        notes.push(format!(
            "at least {}: the dependents found are a lower bound ({})",
            level.as_str(),
            causes()
        ));
    }
    if let Some(cause) = flow_causes.first() {
        notes.push(format!(
            "at least {}: execution flows were not counted ({cause})",
            level.as_str()
        ));
    }
    // A level the flow thresholds raised names the flows responsible, so the figure that
    // moved it can be checked rather than taken on trust. Under a bound that shaped the
    // flows the count is a lower bound, and so is the level it gives.
    let raised = flows.is_some()
        && level
            != risk_level(Metrics {
                flows: None,
                ..metrics
            });
    if let Some(list) = flows
        && raised
    {
        let mut labels: Vec<&str> = list
            .iter()
            .take(NOTE_FLOWS)
            .map(|f| f.label.as_str())
            .collect();
        if list.len() > NOTE_FLOWS {
            labels.push("...");
        }
        let at_least = if truncated.is_empty() || level == Risk::Critical {
            ""
        } else {
            "at least "
        };
        let mut note = format!(
            "{at_least}{} from {} affected execution flows: {}",
            level.as_str(),
            list.len(),
            labels.join(", ")
        );
        if !truncated.is_empty() {
            note.push_str(&format!(" (the flows are a lower bound: {truncated})"));
        }
        notes.push(note);
    } else if let Some(list) = flows
        && !list.is_empty()
        && !truncated.is_empty()
        && level != Risk::Critical
    {
        // Below CRITICAL a flow the bound kept out could raise the level (3 flows give
        // HIGH, 5 CRITICAL, and the unseen flows have no count), so the level is a lower
        // bound; at CRITICAL no further flow can move it. The note is kept for an answer
        // that touches a flow: a bound of the generation's build (the 4-callee branching
        // and 10-call depth caps bite on most real repositories) would otherwise qualify
        // nearly every answer, the ones that touch no flow included, and stop singling out
        // those where a hidden flow sits beside counted ones. The causes still name the
        // bound on every answer.
        notes.push(format!(
            "at least {}: the {} affected execution flows counted are a lower bound ({truncated})",
            level.as_str(),
            list.len()
        ));
    }
    (Some(level), (!notes.is_empty()).then(|| notes.join("; ")))
}

/// The completeness envelope of a walk.
fn envelope<G: Graph + ?Sized>(
    g: &G,
    q: &Query,
    seeds_truncated: bool,
    seeds: &[Seed],
    w: &Walk,
    losses: &BTreeMap<String, usize>,
) -> Result<Epistemic, String> {
    let mut causes: BTreeMap<String, u64> = BTreeMap::new();
    let mut keys: Vec<NodeKey> = w.reached.iter().map(|r| r.key).collect();
    for s in seeds {
        keys.push(g.key(s.node)?);
    }
    let names: BTreeSet<u32> = keys.iter().filter_map(|k| k.name).collect();
    let files: BTreeSet<u32> = keys.iter().map(|k| k.file).collect();
    let mut boundaries = Vec::new();
    for b in g.drops(&names, &files, q.direction)? {
        *causes.entry(b.cause.clone()).or_default() += u64::from(b.count);
        if boundaries.len() < MAX_BOUNDARIES {
            boundaries.push(b);
        }
    }
    let flags = [
        // A seed set the target cap cut short is a lower bound: the definers it dropped
        // were never walked, so a dependent behind one is invisible here.
        (seeds_truncated, "targets_truncated"),
        (w.lexical, "lexical_graph"),
        (w.truncated, "truncated"),
        (w.timed_out, "timeout"),
    ];
    for (_, cause) in flags.iter().filter(|(on, _)| *on) {
        causes.insert(cause.to_string(), 1);
    }
    // dependents of a resolved target found only by name, from a language without a
    // resolver: leads that the resolved graph cannot confirm
    if w.lexical_dependents > 0 {
        causes.insert("lexical_dependents".into(), w.lexical_dependents as u64);
    }
    for (reason, n) in losses {
        *causes.entry(format!("coverage:{reason}")).or_default() += *n as u64;
    }
    Ok(Epistemic {
        completeness: if causes.is_empty() {
            "exact"
        } else {
            "lower_bound"
        },
        causes,
        boundaries,
    })
}

/// The import-cycle components through a seed's file: every component, listed in the
/// report or not, matched on all its members (its listed files are capped).
fn cycles_through<G: Graph + ?Sized>(
    g: &G,
    seeds: &[Seed],
) -> Result<Vec<super::cycles::Component>, String> {
    let Some(report) = g.import_cycles() else {
        return Ok(Vec::new());
    };
    let mut files = BTreeSet::new();
    for s in seeds {
        files.insert(g.file_of(s.node)?);
    }
    Ok(report
        .all
        .iter()
        .filter(|c| files.iter().any(|f| c.members.binary_search(f).is_ok()))
        .cloned()
        .collect())
}

// ---------------------------------------------------------------------------
// The legacy graph: file nodes over lexical edges
// ---------------------------------------------------------------------------

/// The legacy per-call graph as a [`Graph`]: its files are the nodes and its edges the
/// lexical kinds; it has no symbol nodes, no confidence (every edge 0.5) and no drops.
pub struct LegacyGraph {
    paths: Vec<String>,
    out: Vec<Vec<Edge>>,
    inn: Vec<Vec<Edge>>,
    kinds: Vec<String>,
    /// name → the files defining it.
    definers: BTreeMap<String, BTreeSet<u32>>,
}

impl LegacyGraph {
    pub fn new(g: &crate::symbolgraph::SymbolGraph) -> LegacyGraph {
        let mut paths: Vec<String> = g.files.iter().map(|f| f.path.clone()).collect();
        for e in &g.edges {
            paths.push(e.from_path.clone());
            paths.push(e.to_path.clone());
        }
        paths.sort();
        paths.dedup();
        let id = |p: &str| paths.binary_search_by(|x| x.as_str().cmp(p)).ok();
        let mut kinds: Vec<String> = Vec::new();
        let n = paths.len();
        let (mut out, mut inn) = (vec![Vec::new(); n], vec![Vec::new(); n]);
        for e in &g.edges {
            let (Some(a), Some(b)) = (id(&e.from_path), id(&e.to_path)) else {
                continue;
            };
            if a == b {
                continue;
            }
            let k = match kinds.iter().position(|k| *k == e.kind) {
                Some(k) => k,
                None => {
                    kinds.push(e.kind.clone());
                    kinds.len() - 1
                }
            };
            let rec = |node: usize| Edge {
                node: node as u32,
                weight: e.weight.min(u16::MAX as usize) as u16,
                kind: k.min(255) as u8,
                confidence: csr::quantize_confidence(super::edges::LEXICAL_CONFIDENCE),
                ..Default::default()
            };
            out[a].push(rec(b));
            inn[b].push(rec(a));
        }
        for list in out.iter_mut().chain(inn.iter_mut()) {
            list.sort();
            list.dedup();
        }
        let mut definers: BTreeMap<String, BTreeSet<u32>> = BTreeMap::new();
        for s in &g.symbols {
            if let Some(f) = id(&s.path) {
                definers.entry(s.name.clone()).or_default().insert(f as u32);
            }
        }
        LegacyGraph {
            paths,
            out,
            inn,
            kinds,
            definers,
        }
    }
}

impl Graph for LegacyGraph {
    fn has_symbol_snapshot(&self) -> bool {
        false
    }

    fn file_count(&self) -> u32 {
        self.paths.len() as u32
    }

    fn path(&self, file: u32) -> &str {
        self.paths.get(file as usize).map_or("", String::as_str)
    }

    fn file_of(&self, node: u32) -> Result<u32, String> {
        Ok(node)
    }

    fn symbol(&self, _node: u32) -> Result<Option<SymbolFacts>, String> {
        Ok(None)
    }

    fn edges(&self, node: u32, dir: Direction) -> Result<Vec<Edge>, String> {
        let lists = match dir {
            Direction::Upstream => &self.inn,
            Direction::Downstream => &self.out,
        };
        Ok(lists.get(node as usize).cloned().unwrap_or_default())
    }

    fn labels(&self, e: &Edge) -> Labels<'_> {
        Labels {
            kind: self.kinds.get(e.kind as usize).map_or("", String::as_str),
            layer: "structure",
            provenance: "lexical",
            reason: "unique-name",
            access: "",
        }
    }

    fn resolved(&self, _file: u32) -> bool {
        false
    }

    fn is_test_node(&self, node: u32) -> Result<bool, String> {
        // file nodes only: the legacy graph has no symbols
        Ok(super::testkind::is_test_path(self.path(node)))
    }

    fn file_node(&self, path: &str) -> Result<Option<u32>, String> {
        Ok(self
            .paths
            .binary_search_by(|p| p.as_str().cmp(path))
            .ok()
            .map(|f| f as u32))
    }

    fn file_symbols(&self, _file: u32) -> Result<Vec<u32>, String> {
        Ok(Vec::new())
    }

    fn lookup(&self, target: &str) -> Result<Lookup, String> {
        if let Ok(f) = self.paths.binary_search_by(|p| p.as_str().cmp(target)) {
            return Ok(Lookup {
                nodes: vec![f as u32],
                matched: "path",
                truncated: false,
            });
        }
        let name = target.rsplit('.').next().unwrap_or(target);
        let files = self.definers.get(name).cloned().unwrap_or_default();
        Ok(Lookup {
            truncated: files.len() > MAX_TARGETS,
            nodes: files.into_iter().take(MAX_TARGETS).collect(),
            matched: "name",
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn legacy_graph_has_no_symbol_snapshot() {
        let graph = crate::symbolgraph::SymbolGraph {
            workspace_id: "ws".into(),
            file_count: 0,
            symbol_count: 0,
            edge_count: 0,
            files: Vec::new(),
            symbols: Vec::new(),
            edges: Vec::new(),
            flow_edges: Vec::new(),
            flow_edge_count: 0,
            coverage: Default::default(),
            generated_at: String::new(),
        };
        assert!(!LegacyGraph::new(&graph).has_symbol_snapshot());
    }

    /// The risk note of an upstream answer with `direct` and `impacted` dependents in one
    /// module, listing `listed` flows, when a bound shaped the generation's flows.
    fn note_under_a_flows_bound(direct: usize, impacted: usize, listed: usize) -> (Risk, String) {
        let q = Query::new("T");
        let lookup = Lookup {
            nodes: vec![0],
            matched: "name",
            truncated: false,
        };
        let counts = Counts {
            total: impacted,
            direct,
            modules: 1,
            ..Default::default()
        };
        let e = Epistemic {
            completeness: "exact",
            causes: BTreeMap::from([("flows_truncated:depth".to_string(), 2)]),
            boundaries: Vec::new(),
        };
        let flows: Vec<AffectedFlow> = (0..listed)
            .map(|i| AffectedFlow {
                id: i as u32,
                label: format!("F{i}"),
                class: FlowClass::Intra,
                entry: FlowEntry {
                    name: format!("E{i}"),
                    path: "pkg/a.go".into(),
                    line: 1,
                },
                touched_steps: 1,
                first_touch_depth: 1,
            })
            .collect();
        let (risk, note) = score(&q, &lookup, &counts, &e, Some(&flows));
        (risk.unwrap(), note.unwrap_or_default())
    }

    /// C-FLOWS: an entry point with no dependents lists the flows it starts, so a bound
    /// that shaped them is in its note too, as in the note of a target with dependents; one
    /// that lists none leaves the bound to the causes.
    #[test]
    fn a_target_without_dependents_notes_its_listed_flows_are_a_lower_bound() {
        let (risk, note) = note_under_a_flows_bound(0, 0, 1);
        assert_eq!(risk, Risk::Unknown);
        assert!(
            note.starts_with("no dependents found")
                && note.ends_with(
                    "; the execution flows listed are a lower bound (flows_truncated:depth)"
                ),
            "{note}"
        );
        let (_, note) = note_under_a_flows_bound(0, 0, 0);
        assert!(!note.contains("lower bound"), "{note}");
    }

    /// C-FLOWS: a level below CRITICAL reads "at least" under a flows bound when the answer
    /// touches a flow, since a flow the bound kept out could sit beside the counted ones and
    /// raise it; at CRITICAL no flow can. An answer that touches no flow is not qualified:
    /// the build's caps bite on most real repositories, so the note would otherwise be on
    /// nearly every answer. The causes still name the bound either way.
    #[test]
    fn a_flows_bound_qualifies_the_level_only_below_critical() {
        let (risk, note) = note_under_a_flows_bound(1, 1, 2);
        assert_eq!(risk, Risk::Low);
        assert_eq!(
            note,
            "at least LOW: the 2 affected execution flows counted are a lower bound \
             (flows_truncated:depth)"
        );
        let (risk, note) = note_under_a_flows_bound(1, 1, 0);
        assert_eq!(risk, Risk::Low);
        assert_eq!(note, "", "an answer that touches no flow is not qualified");
        let (risk, note) = note_under_a_flows_bound(30, 40, 2);
        assert_eq!(risk, Risk::Critical);
        assert_eq!(
            note, "",
            "nothing qualifies a CRITICAL level the flows did not raise"
        );
    }

    fn m(direct: usize, modules: usize, impacted: usize) -> Metrics {
        Metrics {
            direct,
            flows: None,
            modules,
            impacted,
        }
    }

    // PAR-IMP-04's thresholds: any one metric at its threshold reaches the level.
    #[test]
    fn risk_thresholds_table() {
        let cases = [
            (m(30, 0, 30), Risk::Critical),
            (m(1, 5, 1), Risk::Critical),
            (m(1, 1, 200), Risk::Critical),
            (m(29, 4, 199), Risk::High),
            (m(15, 0, 15), Risk::High),
            (m(1, 3, 1), Risk::High),
            (m(1, 1, 100), Risk::High),
            (m(14, 2, 99), Risk::Medium),
            (m(5, 0, 5), Risk::Medium),
            (m(1, 1, 30), Risk::Medium),
            (m(4, 2, 29), Risk::Low),
            (m(1, 1, 1), Risk::Low),
        ];
        for (metrics, want) in cases {
            assert_eq!(risk_level(metrics), want, "{metrics:?}");
        }
        let flows = |f| Metrics {
            flows: Some(f),
            ..m(1, 1, 1)
        };
        assert_eq!(risk_level(flows(5)), Risk::Critical);
        assert_eq!(risk_level(flows(3)), Risk::High);
        assert_eq!(risk_level(flows(2)), Risk::Low);
    }

    // C-FLOWS: affected flows sort by their nearest touch, then cross before intra, then
    // label, and count every member the answer reaches.
    #[test]
    fn affected_flows_sort_by_depth_then_cross_then_label() {
        use super::super::flows::{FlowHeader, Member};
        let header = |id: u32, label: &str, class| FlowHeader {
            id,
            label: label.into(),
            class,
            entry: FlowEntry {
                name: label.into(),
                path: "p.go".into(),
                line: 1,
            },
        };
        let member = |node, flow| Member {
            node,
            flow,
            position: 1,
        };
        let index = FlowIndex::from_parts(
            vec![
                header(0, "b", FlowClass::Intra),
                header(1, "a", FlowClass::Intra),
                header(2, "z", FlowClass::Cross),
                header(3, "c", FlowClass::Cross),
                header(4, "a", FlowClass::Intra),
            ],
            vec![
                member(10, 0),
                member(10, 1),
                member(20, 0),
                member(20, 2),
                member(20, 3),
                member(20, 4),
            ],
        );
        let seeds = [Seed { node: 10, by: None }];
        let w = Walk {
            reached: vec![Reached {
                node: 20,
                key: NodeKey {
                    file: 0,
                    line: 1,
                    name: None,
                },
                depth: 1,
                parent: 10,
                edge: Edge::default(),
                confidence: 1.0,
                scoped: true,
                score: 0.6,
                breaks: BreakKind::Call.bit(),
            }],
            ..Walk::default()
        };
        let got = affected_flows(&index, &seeds, &w);
        let order: Vec<u32> = got.iter().map(|f| f.id).collect();
        assert_eq!(order, [1, 0, 3, 2, 4]);
        let b = got.iter().find(|f| f.id == 0).unwrap();
        assert_eq!((b.touched_steps, b.first_touch_depth), (2, 0));
        let c = got.iter().find(|f| f.id == 3).unwrap();
        assert_eq!((c.touched_steps, c.first_touch_depth), (1, 1));
    }

    /// A graph of hand-written edges for the walk's own tests: file 0 (`a.go`) is
    /// resolved, file 1 (`b.kt`) is not, and nodes from 2 are symbols of file 0.
    struct Hand {
        /// (from, to, kind, confidence, layer): `from` depends on `to`.
        edges: Vec<(u32, u32, &'static str, f64, &'static str)>,
        symbols: u32,
    }

    const HAND_KINDS: &[&str] = &["CALLS", "IMPORTS", "USES", "calls", "references"];
    const HAND_LAYERS: &[&str] = &["symbol", "structure"];

    impl Graph for Hand {
        fn file_count(&self) -> u32 {
            2
        }
        fn path(&self, file: u32) -> &str {
            ["a.go", "b.kt"][file as usize]
        }
        fn file_of(&self, node: u32) -> Result<u32, String> {
            Ok(if node < 2 { node } else { 0 })
        }
        fn symbol(&self, node: u32) -> Result<Option<SymbolFacts>, String> {
            Ok((2..2 + self.symbols).contains(&node).then(|| SymbolFacts {
                name: format!("s{node}"),
                name_id: node,
                kind: "Function".into(),
                line: node,
            }))
        }
        fn edges(&self, node: u32, dir: Direction) -> Result<Vec<Edge>, String> {
            Ok(self
                .edges
                .iter()
                .filter_map(|&(from, to, kind, c, layer)| {
                    let other = match dir {
                        Direction::Upstream if to == node => from,
                        Direction::Downstream if from == node => to,
                        _ => return None,
                    };
                    Some(Edge {
                        node: other,
                        kind: HAND_KINDS.iter().position(|k| *k == kind).unwrap() as u8,
                        layer: HAND_LAYERS.iter().position(|l| *l == layer).unwrap() as u8,
                        confidence: csr::quantize_confidence(c),
                        ..Default::default()
                    })
                })
                .collect())
        }
        fn labels(&self, e: &Edge) -> Labels<'_> {
            Labels {
                kind: HAND_KINDS[e.kind as usize],
                layer: HAND_LAYERS[e.layer as usize],
                provenance: "scope",
                reason: "test",
                access: "",
            }
        }
        fn resolved(&self, file: u32) -> bool {
            file == 0
        }
        fn is_test_node(&self, _node: u32) -> Result<bool, String> {
            Ok(false)
        }
        fn lookup(&self, _target: &str) -> Result<Lookup, String> {
            Ok(Lookup::default())
        }
        fn file_node(&self, _path: &str) -> Result<Option<u32>, String> {
            Ok(None)
        }
        fn file_symbols(&self, _file: u32) -> Result<Vec<u32>, String> {
            Ok(Vec::new())
        }
    }

    /// node → (depth, reported score, best parent), of a walk from node 2 upstream.
    fn hand_walk(edges: Vec<(u32, u32, &'static str, f64, &'static str)>) -> Walk {
        let g = Hand { edges, symbols: 10 };
        let mut q = Query::new("t");
        q.relations = Relations::parse("CALLS,IMPORTS,USES").unwrap();
        walk(&g, &q, &[Seed { node: 2, by: None }]).unwrap()
    }

    fn scored(w: &Walk) -> BTreeMap<u32, (usize, f64, u32)> {
        w.reached
            .iter()
            .map(|r| (r.node, (r.depth, weights::reported(r.score), r.parent)))
            .collect()
    }

    /// C-WEIGHTED: a diamond scores each node from its best parent at the previous depth,
    /// whatever order its edges come in. The target 2 is called by 3 and imported by 4;
    /// 5 calls both (its best parent is the caller 3); 6 imports 3 and calls 4 (its best
    /// parent is 4, met second); 7 calls 5 and is never re-entered at a deeper depth.
    #[test]
    fn a_diamond_with_shuffled_edges_gives_the_same_scores() {
        let edges = vec![
            (3, 2, "CALLS", 0.9, "symbol"),
            (4, 2, "IMPORTS", 1.0, "symbol"),
            (5, 3, "CALLS", 1.0, "symbol"),
            (5, 4, "CALLS", 1.0, "symbol"),
            (6, 3, "IMPORTS", 1.0, "symbol"),
            (6, 4, "CALLS", 1.0, "symbol"),
            (7, 5, "CALLS", 1.0, "symbol"),
            (7, 3, "USES", 0.5, "symbol"),
        ];
        let want: BTreeMap<u32, (usize, f64, u32)> = BTreeMap::from([
            (3, (1, 0.54, 2)),
            (4, (1, 0.3, 2)),
            (5, (2, 0.324, 3)),
            (6, (2, 0.18, 4)),
            // 0.324 × 0.6 = 0.1944 through 5 at depth 3; the USES edge from 3 meets it
            // first, at depth 2, where it scores 0.54 × 0.5 × 0.6 × 0.6 = 0.0972
            (7, (2, 0.0972, 3)),
        ]);
        // every rotation and the reverse of the edge list
        let n = edges.len();
        for turn in 0..n {
            for reverse in [false, true] {
                let mut list = edges.clone();
                list.rotate_left(turn);
                if reverse {
                    list.reverse();
                }
                let w = hand_walk(list.clone());
                assert_eq!(scored(&w), want, "{list:?}");
                let d1 = w.reached.iter().find(|r| r.node == 6).unwrap();
                assert_eq!(
                    d1.breaks,
                    BreakKind::Import.bit() | BreakKind::Call.bit(),
                    "6 keeps the break kinds of both its edges"
                );
            }
        }
    }

    /// C-WEIGHTED: a resolved target's file takes the structure in-edges of a file of an
    /// unresolved language: one more dependent at depth 1, from the file, at the lexical
    /// confidence, counted as a lexical dependent and making the graph lexical too.
    #[test]
    fn the_bridge_admits_an_unresolved_files_structure_edges_once() {
        let w = hand_walk(vec![
            (3, 2, "CALLS", 0.95, "symbol"),
            (1, 0, "calls", 0.5, "structure"),
            (1, 0, "references", 0.5, "structure"),
            // a structure edge between resolved files is never bridged
            (0, 0, "calls", 0.5, "structure"),
        ]);
        let kt = w
            .reached
            .iter()
            .find(|r| r.node == 1)
            .expect("b.kt reached");
        assert_eq!(
            (kt.depth, weights::reported(kt.score), kt.parent),
            (1, 0.3, 0),
            "from a.go, at 0.6 × 0.5 × 1.0"
        );
        assert_eq!(w.lexical_dependents, 1);
        assert!(w.lexical && w.resolved);
        assert_eq!(w.reached.len(), 2);
    }

    #[test]
    fn relations_parse_default_and_lexical_kinds() {
        assert_eq!(Relations::parse("").unwrap(), Relations::DEFAULT);
        assert_eq!(
            Relations::parse("calls, accesses").unwrap().names(),
            vec!["CALLS", "ACCESSES"]
        );
        assert!(Relations::parse("CALLZ").is_err());
        let d = Relations::DEFAULT;
        assert!(d.admits(Relations::of_kind("CALLS")));
        assert!(!d.admits(Relations::of_kind("ACCESSES")));
        assert!(d.admits(Relations::of_kind("inherits")));
        assert!(!d.admits(Relations::of_kind("references")));
        assert!(
            !d.admits(Relations::of_kind("returns")),
            "flow edges are never walked"
        );
    }

    #[test]
    fn modules_are_two_directories_deep() {
        assert_eq!(module_of("main.go"), ".");
        assert_eq!(module_of("src/a.ts"), "src");
        assert_eq!(module_of("src/auth/login.ts"), "src/auth");
        assert_eq!(module_of("packages/core/src/x.ts"), "packages/core");
    }

    #[test]
    fn tier_labels_cover_every_depth() {
        assert_eq!(tier_label(Direction::Upstream, 1), "WILL BREAK");
        assert_eq!(tier_label(Direction::Upstream, 2), "LIKELY AFFECTED");
        assert_eq!(tier_label(Direction::Upstream, 7), "MAY NEED TESTING");
        assert_eq!(tier_label(Direction::Downstream, 1), "DIRECT DEPENDENCY");
        assert_eq!(
            tier_label(Direction::Downstream, 9),
            "TRANSITIVE DEPENDENCY"
        );
    }

    #[test]
    fn query_flags_are_validated() {
        let mut q = Query::new("x");
        q.apply_flags(
            [
                "--direction=downstream",
                "--max-depth=5",
                "--relation-types=CALLS,USES",
                "--min-confidence=0.9",
                "--include-tests=true",
                "--limit=7",
                "--offset=3",
                "--summary-only=true",
                "--timeout-ms=500",
                "--order=score",
            ]
            .map(String::from),
        )
        .unwrap();
        assert_eq!(q.direction, Direction::Downstream);
        assert_eq!((q.max_depth, q.limit, q.offset), (5, 7, 3));
        assert!(q.include_tests && q.summary_only);
        assert_eq!(q.order, Order::Score);
        for bad in [
            "--max-depth=0",
            "--max-depth=33",
            "--min-confidence=1.5",
            "--direction=both",
            "--order=rank",
            "--nope=1",
            "--limit",
        ] {
            assert!(
                Query::new("x").apply_flags([bad.to_string()]).is_err(),
                "{bad}"
            );
        }
    }
}
