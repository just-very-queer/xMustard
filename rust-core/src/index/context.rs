//! A symbol's context over the code index (WS-36, PAR-SYM-04): who references it and
//! what it references, grouped by relation, layered to `chain_depth`, with the
//! epistemic envelope of how complete that is.
//!
//! Resolved symbol edges (`edges.layer = 'symbol'`, Go and TS/JS: CALLS, USES,
//! ACCESSES, EXTENDS, IMPLEMENTS, HAS_METHOD, HAS_PROPERTY) answer both directions and
//! the deeper layers. A symbol of a language the resolver does not cover gets its
//! direct incoming references from the reference table by name instead (provenance
//! `lexical`, relation by reference kind): leads, not proof. Incoming references carry
//! the first line that references the symbol and, for the first few, a ±1 snippet
//! sliced from the referring file.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::path::Path;
use std::sync::OnceLock;

use rusqlite::{Connection, params};
use serde::Serialize;

use super::extract;
use super::facts::{file_flag, ref_kind};
use super::lang::Lang;
use super::metrics::{CONTRIBUTION_KINDS, Contribution, Metrics, SQL_COGNITIVE};
use super::namepath::{self, FindOptions, NamePath, Symbol, Texts};
use crate::symbolgraph::QuerySource;

/// Deepest layer past the direct one.
pub const MAX_CHAIN_DEPTH: u32 = 3;
/// Edges listed per direction (the counts cover them all).
pub const MAX_EDGES: usize = 200;
/// Incoming references that get a snippet.
const MAX_SNIPPETS: usize = 10;
/// Confidence of a name-only (lexical) reference.
const LEXICAL_CONFIDENCE: f64 = 0.5;

/// The relation a lexical reference kind stands for.
fn lexical_relation(kind: u8) -> &'static str {
    match kind {
        ref_kind::CALL | ref_kind::MEMBER_CALL => "CALLS",
        ref_kind::EXTENDS => "EXTENDS",
        ref_kind::IMPLEMENTS => "IMPLEMENTS",
        ref_kind::TYPE => "USES",
        ref_kind::WRITE => "ACCESSES",
        _ => "REFERENCES",
    }
}

/// Reference kinds that name a use of a symbol (not a binding, import or export).
const USE_KINDS: [u8; 9] = [
    ref_kind::READ,
    ref_kind::CALL,
    ref_kind::TYPE,
    ref_kind::WRITE,
    ref_kind::EXTENDS,
    ref_kind::IMPLEMENTS,
    ref_kind::MEMBER,
    ref_kind::MEMBER_CALL,
    ref_kind::WORD,
];

/// One edge of the context: the symbol at its other end.
#[derive(Debug, Clone, Serialize)]
pub struct Edge {
    pub relation: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub access: Option<String>,
    pub layer: u32,
    pub name_path: String,
    pub kind: String,
    pub path: String,
    /// Incoming: the referrer's first line referencing the symbol with a reference of
    /// the edge's kind (a CALLS edge's first call), or its declaration's name line when
    /// `line_is_declaration` is set; outgoing: the target's line.
    pub line: u32,
    /// Incoming only: `line` is the referrer's declaration, not a reference, because the
    /// core cannot prove which of the referrer's lines references the symbol (an edge of
    /// a further layer, one the resolver bound by a unique name only, a structural edge
    /// such as HAS_METHOD that no reference builds, or a referrer whose references of the
    /// bound names do not single out the first one bound here).
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub line_is_declaration: bool,
    pub uid: String,
    pub confidence: f64,
    pub provenance: String,
    pub weight: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub snippet: Option<String>,
    /// The name the edge was bound through (the edge row's `via`), for placing its line.
    #[serde(skip)]
    via: Option<String>,
}

/// How complete the context is.
#[derive(Debug, Clone, Serialize)]
pub struct Epistemic {
    /// `exact` when every incoming reference was resolved, else `lower_bound`.
    pub completeness: &'static str,
    /// The symbol's language has the scope resolver.
    pub resolved_language: bool,
    pub incoming_resolved: usize,
    pub incoming_lexical: usize,
    /// References to the symbol's name the resolver could not bind.
    pub unresolved_references: i64,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub causes: Vec<String>,
}

/// Contributions listed in a symbol's complexity, heaviest first.
pub const MAX_CONTRIBUTIONS: usize = 8;

/// A callable's complexity (H-COMPLEX): the indexed numbers, its parameters and lines,
/// where its cognitive complexity ranks among the callables of its language family, and
/// the heaviest cognitive increments, recomputed from the file while it still hashes to
/// its indexed blob.
#[derive(Debug, Clone, Serialize)]
pub struct Complexity {
    pub cyclomatic: u32,
    pub cognitive: u32,
    pub max_nesting: u32,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub params: Option<u32>,
    /// Lines from the name line to the end of the declaration.
    pub loc: u32,
    /// Share (0-100) of the indexed callables of the same language family with a lower
    /// cognitive complexity.
    pub cognitive_percentile: u32,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub contributions: Option<Vec<Contribution>>,
    /// Contributions past `MAX_CONTRIBUTIONS`, not listed.
    #[serde(skip_serializing_if = "is_zero")]
    pub contributions_omitted: usize,
    /// Why the contributions could not be recomputed.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub contributions_unavailable: Option<&'static str>,
    /// Why the numbers are lower bounds, not measurements: the file parsed with errors,
    /// and a branch inside an error region is not counted.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lower_bound: Option<&'static str>,
}

/// [`Complexity::lower_bound`] of a callable in a file that parsed with errors.
pub const PARSE_ERRORS_LOWER_BOUND: &str =
    "the file parsed with errors: a branch inside an error region is not counted";

fn is_zero(n: &usize) -> bool {
    *n == 0
}

/// A symbol's context.
#[derive(Debug, Clone, Serialize)]
pub struct Context {
    pub symbol: Symbol,
    /// Present for a callable with a body in a parsed file.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub complexity: Option<Complexity>,
    /// Why a function, method or constructor has no `complexity` on a store that
    /// measures complexity: its file was extracted lexically, or the index did not
    /// measure it (a declaration without a body, or a span the walk could not place).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub complexity_unavailable: Option<&'static str>,
    pub chain_depth: u32,
    pub incoming: Vec<Edge>,
    pub outgoing: Vec<Edge>,
    pub incoming_by_relation: BTreeMap<String, usize>,
    pub outgoing_by_relation: BTreeMap<String, usize>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub truncated: bool,
    pub epistemic: Epistemic,
}

/// A symbol edge row: the symbol at the other end, the kind and its evidence.
struct Link {
    other: i64,
    kind: String,
    access: Option<String>,
    confidence: f64,
    provenance: String,
    weight: i64,
    /// The name (or module specifier) the edge was bound through.
    via: Option<String>,
}

fn links(conn: &Connection, sql: &str, id: i64) -> rusqlite::Result<Vec<Link>> {
    let mut st = conn.prepare_cached(sql)?;
    st.query_map([id], |r| {
        Ok(Link {
            other: r.get(0)?,
            kind: r.get(1)?,
            access: r.get(2)?,
            confidence: r.get(3)?,
            provenance: r.get(4)?,
            weight: r.get(5)?,
            via: r
                .get::<_, String>(6)
                .ok()
                .and_then(|v| serde_json::from_str::<Vec<String>>(&v).ok())
                .and_then(|v| v.into_iter().next()),
        })
    })?
    .collect()
}

const INCOMING: &str = "SELECT src_symbol, kind, access, confidence, provenance, weight, via FROM edges \
     WHERE layer = 'symbol' AND dst_symbol = ?1 AND src_symbol IS NOT NULL ORDER BY src_symbol, kind";
const OUTGOING: &str = "SELECT dst_symbol, kind, access, confidence, provenance, weight, via FROM edges \
     WHERE layer = 'symbol' AND src_symbol = ?1 AND dst_symbol IS NOT NULL ORDER BY dst_symbol, kind";

/// How many measured callables of each language (`files.lang`) read each cognitive
/// value: what a percentile ranks against. At most 4,096 values per language.
#[derive(Debug, Default)]
pub struct CognitiveCounts(HashMap<String, BTreeMap<u32, u64>>);

/// The counts of one snapshot, read once on the first explain that ranks a callable
/// (one scan of the measured symbols) instead of on every call.
pub type CognitiveCache = OnceLock<CognitiveCounts>;

impl CognitiveCounts {
    /// The counts of the store, and whether they are generation `generation`'s.
    ///
    /// The cache belongs to a snapshot while the text connection reads the store as it is
    /// now, so a build that committed after the snapshot loaded would leave a newer
    /// generation's counts in it (the convention of `Snapshot::exported_by_symbol`,
    /// WS-38c-b decision r4-3). The generation check and the scan therefore run in one
    /// deferred read transaction; counts of another generation still rank this answer,
    /// which reads its callable from the same store, but are not cached.
    pub fn read(conn: &Connection, generation: i64) -> rusqlite::Result<(CognitiveCounts, bool)> {
        conn.execute_batch("BEGIN DEFERRED")?;
        let result = (|| {
            // the first read pins the snapshot both statements see
            let read: String =
                conn.query_row("SELECT value FROM meta WHERE key = 'generation'", [], |r| {
                    r.get(0)
                })?;
            let counts = CognitiveCounts::scan(conn)?;
            conn.execute_batch("COMMIT")?;
            Ok((counts, read == generation.to_string()))
        })();
        if result.is_err() {
            let _ = conn.execute_batch("ROLLBACK");
        }
        result
    }

    fn scan(conn: &Connection) -> rusqlite::Result<CognitiveCounts> {
        let mut out = CognitiveCounts::default();
        let mut st = conn.prepare(&format!(
            "SELECT f.lang, {SQL_COGNITIVE}, COUNT(*) FROM symbols s JOIN files f \
             ON f.id = s.file_id WHERE s.metrics IS NOT NULL GROUP BY 1, 2"
        ))?;
        let rows = st.query_map([], |r| {
            Ok((
                r.get::<_, String>(0)?,
                r.get::<_, u32>(1)?,
                r.get::<_, u64>(2)?,
            ))
        })?;
        for row in rows {
            let (lang, cognitive, n) = row?;
            *out.0.entry(lang).or_default().entry(cognitive).or_default() += n;
        }
        Ok(out)
    }

    /// Share (0-100) of the measured callables of `lang`'s family with a lower
    /// cognitive complexity than `cognitive`.
    pub fn percentile(&self, lang: &str, cognitive: u32) -> u32 {
        let (mut total, mut lower) = (0u64, 0u64);
        for l in family(lang) {
            for (c, n) in self.0.get(l).into_iter().flatten() {
                total += n;
                if *c < cognitive {
                    lower += n;
                }
            }
        }
        (lower * 100).checked_div(total).unwrap_or(0) as u32
    }
}

/// The context of `target`: incoming and outgoing edges to `chain_depth` extra layers.
/// `cognitive` is the snapshot's percentile cache and generation, None when the store
/// lacks this schema's complexity column (`symbols.metrics`): a store of an older schema
/// is still read until its next update rebuilds it, and answers without `complexity`.
/// `edges_only` reads the edges and their epistemic envelope and nothing else: no file
/// is read for the symbol's signature, body or the referrers' snippets, and no
/// complexity is computed (inside the resident service that would start a one-shot
/// child per callable), which is what a caller that lists neighbours needs (the task
/// search's neighbour lane, C-FRAMES.2).
/// `bounds` are the parse bounds the index was built under: the complexity breakdown
/// re-parses the file in the same windows.
pub fn context(
    conn: &Connection,
    root: &Path,
    mut target: Symbol,
    chain_depth: u32,
    include_content: bool,
    edges_only: bool,
    cognitive: Option<(&CognitiveCache, i64)>,
    bounds: extract::ParseBounds,
) -> rusqlite::Result<Context> {
    let chain_depth = chain_depth.min(MAX_CHAIN_DEPTH);
    let mut texts = Texts::default();
    if !edges_only {
        namepath::slice(&mut texts, root, &mut target, true, include_content);
    }
    let resolved_language = super::resolve::resolves(&target.row.lang);
    let mut truncated = false;
    let mut incoming = layered(conn, target.row.id, INCOMING, chain_depth, &mut truncated)?;
    // a resolved edge row has no line: each sits on its referrer's declaration until
    // reference_lines proves a reference line
    for e in &mut incoming {
        e.line_is_declaration = true;
    }
    let lexical = if resolved_language {
        Vec::new()
    } else {
        lexical_incoming(conn, &target, &mut truncated)?
    };
    let (incoming_resolved, incoming_lexical) = (
        incoming.iter().filter(|e| e.layer == 1).count(),
        lexical.len(),
    );
    incoming.extend(lexical);
    let outgoing = layered(conn, target.row.id, OUTGOING, chain_depth, &mut truncated)?;
    let (complexity, complexity_unavailable) = match cognitive {
        Some(_) if edges_only => (None, None),
        Some((cache, generation)) => {
            match complexity(conn, root, &mut texts, &target, cache, generation, bounds)? {
                Ok(c) => (Some(c), None),
                Err(why) => (None, why),
            }
        }
        None => (None, None),
    };
    reference_lines(conn, &target, &mut incoming)?;
    for e in incoming
        .iter_mut()
        .filter(|e| e.layer == 1)
        .take(if edges_only { 0 } else { MAX_SNIPPETS })
    {
        if let Some((id, blob)) = file_of(conn, &e.path)?
            && let Ok(text) = texts.file(root, id, &e.path, &blob)
        {
            e.snippet = Some(namepath::snippet(text, e.line));
        }
    }
    let unresolved_references: i64 = conn
        .prepare_cached(
            "SELECT COALESCE(SUM(d.count), 0) FROM resolve_drops d JOIN names n ON n.id = d.name_id \
             WHERE n.name = ?1",
        )?
        .query_row([&target.name], |r| r.get(0))?;
    let mut causes = Vec::new();
    if !resolved_language {
        causes.push(format!(
            "{} has no scope resolver: incoming references are name matches",
            target.row.lang
        ));
    }
    if unresolved_references > 0 {
        causes.push(format!(
            "{unresolved_references} reference(s) to the name {} were not bound",
            target.name
        ));
    }
    if truncated {
        causes.push(format!(
            "edges past {MAX_EDGES} per direction are not listed"
        ));
    }
    Ok(Context {
        incoming_by_relation: by_relation(&incoming),
        outgoing_by_relation: by_relation(&outgoing),
        symbol: target,
        complexity,
        complexity_unavailable,
        chain_depth,
        truncated,
        epistemic: Epistemic {
            completeness: if causes.is_empty() {
                "exact"
            } else {
                "lower_bound"
            },
            resolved_language,
            incoming_resolved,
            incoming_lexical,
            unresolved_references,
            causes,
        },
        incoming,
        outgoing,
    })
}

/// Language families whose callables a percentile compares (`files.lang` names).
fn family(lang: &str) -> Vec<&'static str> {
    match lang {
        "typescript" | "tsx" | "javascript" => vec!["typescript", "tsx", "javascript"],
        "c" | "cpp" => vec!["c", "cpp"],
        other => Lang::from_name(other)
            .map(|l| vec![l.name()])
            .unwrap_or_default(),
    }
}

/// The percentile of `cognitive` among the measured callables of `lang`'s family. The
/// counts come from the snapshot's cache, filled on first use only when the store still
/// holds the snapshot's `generation`: counts read from a newer generation rank this one
/// answer and are dropped (a failed read is not cached either: the next explain reads
/// again).
fn cognitive_percentile(
    conn: &Connection,
    cache: &CognitiveCache,
    generation: i64,
    lang: &str,
    cognitive: u32,
) -> rusqlite::Result<u32> {
    if let Some(c) = cache.get() {
        return Ok(c.percentile(lang, cognitive));
    }
    let (counts, pinned) = CognitiveCounts::read(conn, generation)?;
    let p = counts.percentile(lang, cognitive);
    if pinned {
        let _ = cache.set(counts);
    }
    Ok(p)
}

/// The complexity of `target` when it is a callable the index measured; otherwise
/// why a function, method or constructor has none (None for any other symbol).
fn complexity(
    conn: &Connection,
    root: &Path,
    texts: &mut Texts,
    target: &Symbol,
    cache: &CognitiveCache,
    generation: i64,
    bounds: extract::ParseBounds,
) -> rusqlite::Result<Result<Complexity, Option<&'static str>>> {
    use rusqlite::OptionalExtension;
    type Row = (Option<u32>, Option<u32>, String, i64, bool);
    let row: Option<Row> = conn
        .prepare_cached(
            "SELECT s.metrics, s.arity, f.parse_status, f.flags, \
             COALESCE(s.signature_hash, '') != '' FROM symbols s \
             JOIN files f ON f.id = s.file_id WHERE s.id = ?1",
        )?
        .query_row([target.row.id], |r| {
            Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?, r.get(4)?))
        })
        .optional()?;
    let Some((packed, params, parse_status, flags, signed)) = row else {
        return Ok(Err(None));
    };
    let Some((packed, m)) = packed.and_then(|p| Some((p, Metrics::unpack(p)?))) else {
        let callable = matches!(target.kind.as_str(), "Function" | "Method" | "Constructor");
        return Ok(Err(callable.then_some(unmeasured_reason(
            &parse_status,
            flags,
            signed,
        ))));
    };
    let cognitive_percentile =
        cognitive_percentile(conn, cache, generation, &target.row.lang, m.cognitive)?;
    let mut out = Complexity {
        cyclomatic: m.cyclomatic,
        cognitive: m.cognitive,
        max_nesting: m.max_nesting,
        params,
        loc: target.lines[1].saturating_sub(target.row.name_line) + 1,
        cognitive_percentile,
        contributions: None,
        contributions_omitted: 0,
        contributions_unavailable: None,
        lower_bound: (flags & file_flag::PARSE_ERRORS != 0).then_some(PARSE_ERRORS_LOWER_BOUND),
    };
    let breakdown = match (texts.of(root, target), Lang::from_name(&target.row.lang)) {
        (Err(why), _) => Err(why),
        (Ok(_), None) => Err(NO_GRAMMAR),
        (Ok(text), Some(lang)) => {
            let (start, end) = (target.row.start_byte, target.row.end_byte);
            // inside the resident service the parse runs in a child, so the grammar's
            // pages and the parse transients leave with it (the 100k RSS line)
            if crate::serve::resident_graphs().is_some() {
                breakdown_in_child(lang, text, start, end, bounds)
            } else {
                listed_breakdown(lang, text, start, end, bounds)
            }
        }
    };
    match breakdown {
        Err(why) => out.contributions_unavailable = Some(why),
        // the recomputed numbers are the indexed ones (saturation aside), or the
        // contributions would explain another count
        Ok(b) if b.metrics.pack() != packed => {
            out.contributions_unavailable = Some("the recomputed complexity differs from the index")
        }
        Ok(b) => {
            out.contributions_omitted = b.omitted;
            out.contributions = Some(b.contributions);
        }
    }
    Ok(Ok(out))
}

/// Why the index holds no complexity for a callable, from its file's parse status and
/// flags and whether the callable has a signature hash. A lexical extraction never sets
/// one, so a callable with one was read from a window that parsed, and its own window
/// is not the cause. One without one may still come from a parsed window (a Ruby `def`
/// with no parameter list has no hash), so that reason keeps every cause open.
fn unmeasured_reason(parse_status: &str, flags: i64, signed: bool) -> &'static str {
    if parse_status != "tree_sitter" {
        "not measured: the file was extracted lexically (past the parse bounds, or no \
         grammar in this build)"
    } else if flags & file_flag::PARTIAL_LEXICAL != 0 && !signed {
        "not measured: a declaration without a body, one the complexity walk could not \
         place, or one in a window of the file that was extracted lexically (past the parse \
         bounds, or a window the parser could not read)"
    } else {
        "not measured: a declaration without a body, or one the complexity walk could not \
         place"
    }
}

const NO_GRAMMAR: &str = "the language has no grammar in this build";
const PAST_BOUNDS: &str = "the file is past the parse bounds";
const CHILD_FAILED: &str = "the breakdown process failed";
/// How long the breakdown child may take; a parse within the bounds takes milliseconds.
const CHILD_LIMIT: std::time::Duration = std::time::Duration::from_secs(10);

/// A breakdown as explain lists it: the recomputed numbers, the heaviest
/// [`MAX_CONTRIBUTIONS`] contributions (heaviest first, then by line) and how many more
/// there are.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ListedBreakdown {
    pub metrics: Metrics,
    pub contributions: Vec<Contribution>,
    pub omitted: usize,
}

/// The breakdown of the callable declared at `start..end` of `text`, parsed in this
/// process under `bounds`, or why there is none.
pub fn listed_breakdown(
    lang: Lang,
    text: &str,
    start: u32,
    end: u32,
    bounds: extract::ParseBounds,
) -> Result<ListedBreakdown, &'static str> {
    let b = extract::complexity_breakdown_with(lang, text, start, end, bounds)?;
    let mut list = b.contributions;
    list.sort_by(|a, b| b.weight.cmp(&a.weight).then(a.line.cmp(&b.line)));
    let omitted = list.len().saturating_sub(MAX_CONTRIBUTIONS);
    list.truncate(MAX_CONTRIBUTIONS);
    Ok(ListedBreakdown {
        metrics: b.metrics,
        contributions: list,
        omitted,
    })
}

/// `symbolgraph complexity-breakdown [--max-parse-bytes=N --max-segmented-bytes=N]
/// <lang> <start> <end>` (file text on stdin): the one-shot side of
/// [`breakdown_in_child`]. Prints `{metrics, contributions, omitted}` or `{unavailable}`.
pub fn breakdown_wire(
    lang_name: &str,
    start: u32,
    end: u32,
    text: &str,
    bounds: extract::ParseBounds,
) -> serde_json::Value {
    let got = match Lang::from_name(lang_name) {
        None => Err(NO_GRAMMAR),
        Some(lang) => listed_breakdown(lang, text, start, end, bounds),
    };
    match got {
        Ok(b) => serde_json::json!({
            "metrics": b.metrics,
            "contributions": b.contributions,
            "omitted": b.omitted,
        }),
        Err(why) => serde_json::json!({ "unavailable": why }),
    }
}

/// Read [`breakdown_wire`]'s answer back: the reasons and kinds as the static strings
/// this build knows, anything else a failed child.
fn listed_from_wire(v: &serde_json::Value) -> Result<ListedBreakdown, &'static str> {
    if let Some(why) = v.get("unavailable").and_then(|w| w.as_str()) {
        return Err(extract::BREAKDOWN_UNAVAILABLE
            .iter()
            .chain([NO_GRAMMAR, PAST_BOUNDS].iter())
            .find(|r| **r == why)
            .copied()
            .unwrap_or(CHILD_FAILED));
    }
    let num = |v: &serde_json::Value, k: &str| -> Option<u32> {
        v.get(k)?.as_u64().and_then(|n| u32::try_from(n).ok())
    };
    let m = v.get("metrics").ok_or(CHILD_FAILED)?;
    let metrics = Metrics {
        cyclomatic: num(m, "cyclomatic").ok_or(CHILD_FAILED)?,
        cognitive: num(m, "cognitive").ok_or(CHILD_FAILED)?,
        max_nesting: num(m, "max_nesting").ok_or(CHILD_FAILED)?,
    };
    let contributions = v
        .get("contributions")
        .and_then(|c| c.as_array())
        .ok_or(CHILD_FAILED)?
        .iter()
        .map(|c| {
            let kind = c.get("kind")?.as_str()?;
            Some(Contribution {
                line: num(c, "line")?,
                kind: CONTRIBUTION_KINDS.iter().find(|k| **k == kind).copied()?,
                weight: num(c, "weight")?,
                nesting: num(c, "nesting")?,
            })
        })
        .collect::<Option<Vec<_>>>()
        .ok_or(CHILD_FAILED)?;
    let omitted = v
        .get("omitted")
        .and_then(|o| o.as_u64())
        .ok_or(CHILD_FAILED)? as usize;
    Ok(ListedBreakdown {
        metrics,
        contributions,
        omitted,
    })
}

/// [`listed_breakdown`] in a one-shot child of this executable, as `symbolgraph
/// changes` parses outside the resident service: the grammar's pages and the parse
/// transients leave with the child instead of staying in the service's RSS.
fn breakdown_in_child(
    lang: Lang,
    text: &str,
    start: u32,
    end: u32,
    bounds: extract::ParseBounds,
) -> Result<ListedBreakdown, &'static str> {
    use std::io::{Read, Write};
    use std::process::{Command, Stdio};
    // the child would refuse it too; a file past the byte bounds is not sent (one in the
    // segmented range is read there one window at a time)
    if text.len() > bounds.max_parse_bytes.max(bounds.max_segmented_bytes) {
        return Err(PAST_BOUNDS);
    }
    let exe = std::env::current_exe().map_err(|_| CHILD_FAILED)?;
    let mut child = Command::new(exe)
        .args([
            "symbolgraph",
            "complexity-breakdown",
            &format!("--max-parse-bytes={}", bounds.max_parse_bytes),
            &format!("--max-segmented-bytes={}", bounds.max_segmented_bytes),
            lang.name(),
            &start.to_string(),
            &end.to_string(),
        ])
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()
        .map_err(|_| CHILD_FAILED)?;
    // the child reads all of stdin before it writes, and its answer is read on its own
    // thread, so neither pipe can stall the other
    let mut stdout = child.stdout.take().ok_or(CHILD_FAILED)?;
    let reader = std::thread::spawn(move || {
        let mut out = Vec::new();
        stdout.read_to_end(&mut out).map(|_| out)
    });
    let wrote = child
        .stdin
        .take()
        .ok_or(CHILD_FAILED)
        .and_then(|mut w| w.write_all(text.as_bytes()).map_err(|_| CHILD_FAILED));
    let started = std::time::Instant::now();
    let status = loop {
        match child.try_wait() {
            Ok(Some(status)) => break Some(status),
            Ok(None) if started.elapsed() < CHILD_LIMIT => {
                std::thread::sleep(std::time::Duration::from_millis(2))
            }
            _ => {
                let _ = child.kill();
                let _ = child.wait();
                break None;
            }
        }
    };
    let out = reader.join().ok().and_then(Result::ok);
    wrote?;
    match (status, out) {
        (Some(s), Some(out)) if s.success() => {
            let v: serde_json::Value = serde_json::from_slice(&out).map_err(|_| CHILD_FAILED)?;
            listed_from_wire(&v)
        }
        _ => Err(CHILD_FAILED),
    }
}

fn file_of(conn: &Connection, path: &str) -> rusqlite::Result<Option<(i64, String)>> {
    use rusqlite::OptionalExtension;
    conn.prepare_cached("SELECT id, content_hash FROM files WHERE path = ?1")?
        .query_row([path], |r| Ok((r.get(0)?, r.get(1)?)))
        .optional()
}

fn by_relation(edges: &[Edge]) -> BTreeMap<String, usize> {
    let mut out = BTreeMap::new();
    for e in edges {
        *out.entry(e.relation.clone()).or_default() += 1;
    }
    out
}

/// Breadth-first layers over resolved symbol edges from `start`: layer 1 is direct,
/// each further layer (to 1 + chain_depth) the edges of the previous layer's symbols.
/// A symbol sits in the nearest layer that reaches it, with one edge per relation.
fn layered(
    conn: &Connection,
    start: i64,
    sql: &str,
    chain_depth: u32,
    truncated: &mut bool,
) -> rusqlite::Result<Vec<Edge>> {
    let mut out: Vec<Edge> = Vec::new();
    let mut visited: HashSet<i64> = HashSet::from([start]);
    let mut frontier = vec![start];
    for layer in 1..=1 + chain_depth {
        let mut next = Vec::new();
        let mut emitted: HashSet<(i64, String, Option<String>)> = HashSet::new();
        for id in &frontier {
            for l in links(conn, sql, *id)? {
                if visited.contains(&l.other)
                    || !emitted.insert((l.other, l.kind.clone(), l.access.clone()))
                {
                    continue;
                }
                if out.len() >= MAX_EDGES {
                    *truncated = true;
                    return Ok(out);
                }
                let Some(s) = namepath::query(conn, "s.id = ?1", [l.other])?
                    .into_iter()
                    .next()
                else {
                    continue;
                };
                if !next.contains(&l.other) {
                    next.push(l.other);
                }
                out.push(edge(s, l, layer));
            }
        }
        visited.extend(next.iter().copied());
        frontier = next;
    }
    Ok(out)
}

fn edge(s: Symbol, l: Link, layer: u32) -> Edge {
    Edge {
        relation: l.kind,
        access: l.access,
        layer,
        name_path: s.name_path,
        kind: s.kind,
        line: s.line,
        path: s.path,
        uid: s.uid,
        confidence: l.confidence,
        provenance: l.provenance,
        weight: l.weight,
        snippet: None,
        line_is_declaration: false,
        via: l.via,
    }
}

/// Direct references to the target's name from symbols of other spans, grouped by
/// referring symbol (a reference at file scope has none and is left out).
fn lexical_incoming(
    conn: &Connection,
    target: &Symbol,
    truncated: &mut bool,
) -> rusqlite::Result<Vec<Edge>> {
    let kinds = USE_KINDS.map(|k| k.to_string()).join(",");
    let mut st = conn.prepare_cached(&format!(
        "SELECT r.symbol_id, r.kind, MIN(r.line), COUNT(*) FROM refs r JOIN names n ON n.id = r.name_id \
         WHERE n.name = ?1 AND r.symbol_id IS NOT NULL AND r.kind IN ({kinds}) \
         AND NOT (r.file_id = ?2 AND r.line BETWEEN ?3 AND ?4) \
         GROUP BY r.symbol_id, r.kind ORDER BY r.symbol_id, r.kind"
    ))?;
    let rows: Vec<(i64, u8, u32, i64)> = st
        .query_map(
            params![
                target.name,
                target.row.file_id,
                target.lines[0],
                target.lines[1]
            ],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?)),
        )?
        .collect::<rusqlite::Result<_>>()?;
    let mut out: Vec<Edge> = Vec::new();
    let mut seen: HashMap<(i64, &'static str), usize> = HashMap::new();
    for (id, kind, line, count) in rows {
        let relation = lexical_relation(kind);
        if let Some(&i) = seen.get(&(id, relation)) {
            out[i].weight += count;
            out[i].line = out[i].line.min(line);
            continue;
        }
        if out.len() >= MAX_EDGES {
            *truncated = true;
            break;
        }
        let Some(s) = namepath::query(conn, "s.id = ?1", [id])?.into_iter().next() else {
            continue;
        };
        seen.insert((id, relation), out.len());
        let mut e = edge(
            s,
            Link {
                other: id,
                kind: relation.to_string(),
                access: None,
                confidence: LEXICAL_CONFIDENCE,
                provenance: "lexical".to_string(),
                weight: count,
                via: None,
            },
            1,
        );
        e.line = line;
        out.push(e);
    }
    Ok(out)
}

/// The reference kinds a resolved edge of `relation` (and `access`) is built from: the
/// inverse of `resolve::emit::edge_kind`. None for a relation no reference kind makes
/// (a structural one: it is never placed on a reference).
fn relation_ref_kinds(relation: &str, access: Option<&str>) -> Option<&'static [u8]> {
    Some(match (relation, access) {
        ("CALLS", _) => &[ref_kind::CALL, ref_kind::MEMBER_CALL],
        ("EXTENDS", _) => &[ref_kind::EXTENDS],
        ("IMPLEMENTS", _) => &[ref_kind::IMPLEMENTS],
        ("ACCESSES", Some("write")) => &[ref_kind::WRITE],
        ("ACCESSES", _) => &[ref_kind::READ, ref_kind::MEMBER, ref_kind::TYPE],
        ("USES", _) => &[
            ref_kind::READ,
            ref_kind::MEMBER,
            ref_kind::TYPE,
            ref_kind::WRITE,
        ],
        _ => return None,
    })
}

/// For each direct resolved incoming edge a reference builds, the first line in the
/// referrer that references the target with a reference of a kind that edge's relation
/// is built from (the edge row has no line): a CALLS edge's line is a call, not an
/// earlier read or type use of the same name.
///
/// A reference row does not record what it was bound to, so the line is taken only when
/// the referrer's references prove it. The candidates are the references of the edge's
/// kinds in the referrer's span (its own, and those of the local symbols the resolver
/// counts as it) to a name the target can be bound through in the referrer's file: the
/// target's name, the edge's `via` (`ar` for `import { allowRequest as ar }`), and every
/// alias that file imports the target's name or the via under (`b` too when it also
/// has `import { allowRequest as b }`). For a reference-built edge, its `weight` counts
/// the references bound to the target; when each of them is a candidate, the rest bound
/// to a namesake or nothing, then with `c` candidates and `w` bound the first bound one
/// lies between the 1st and the (c-w+1)th line, so the first line is the first bound
/// reference only when those two lines are one. Any other edge keeps the referrer's
/// declaration line and `line_is_declaration` (a namesake called first, or too few
/// candidates).
///
/// The proof's premise, every bound reference a candidate, fails in two narrow cases,
/// where a line can be taken that is not the first bound one:
/// - the referrer binds the target through a second name that is neither the target's
///   own nor an alias of it in the referrer's file: two re-exported names
///   (`import { a2, a3 } from './index'`, both re-exporting it), only `a2` the via;
/// - a reference bound to the target from outside the span (a Rust impl header the
///   resolver remaps to its type) counts in the weight but is no candidate.
///
/// Both need, as well, an unbound or namesake reference of a bound name ahead of the
/// first bound one in the span. A structural edge (HAS_METHOD, HAS_PROPERTY: no
/// reference builds it, its weight counts no reference) keeps the owner's declaration
/// line, the line that declares the member.
fn reference_lines(
    conn: &Connection,
    target: &Symbol,
    incoming: &mut [Edge],
) -> rusqlite::Result<()> {
    const SQL: &str = "SELECT r.line FROM symbols c \
         JOIN refs r ON r.file_id = c.file_id AND r.start_byte BETWEEN c.start_byte AND c.end_byte \
         JOIN names n ON n.id = r.name_id LEFT JOIN symbols o ON o.id = r.symbol_id \
         WHERE c.uid = ?1 AND (r.symbol_id = c.id OR o.local = 1) \
         AND (n.name IN (?2, ?3) OR n.name IN (SELECT i.alias FROM imports i \
         WHERE i.file_id = c.file_id AND i.alias IS NOT NULL AND i.name IN (?2, ?3)))";
    for e in incoming
        .iter_mut()
        .filter(|e| e.layer == 1 && e.provenance != "lexical")
    {
        let Some(kinds) = relation_ref_kinds(&e.relation, e.access.as_deref()) else {
            continue;
        };
        let kinds: Vec<String> = kinds.iter().map(u8::to_string).collect();
        let via = e.via.as_deref().unwrap_or(&target.name);
        let lines: Vec<u32> = conn
            .prepare_cached(&format!(
                "{SQL} AND r.kind IN ({}) ORDER BY r.line",
                kinds.join(",")
            ))?
            .query_map(params![e.uid, target.name, via], |r| r.get(0))?
            .collect::<rusqlite::Result<_>>()?;
        let bound = usize::try_from(e.weight).unwrap_or(0);
        if let Some(&first) = lines.first()
            && bound >= 1
            && lines.len() >= bound
            && lines[lines.len() - bound] == first
        {
            e.line = first;
            e.line_is_declaration = false;
        }
    }
    Ok(())
}

/// Ambiguity candidates listed when a name path names more than one symbol.
const MAX_CANDIDATES: usize = 20;

/// What a context target names.
enum Target {
    Found(Box<Symbol>),
    Ambiguous(Vec<Symbol>),
    Missing,
}

/// A UID names one symbol; a name path is looked up and must name one (overloads of
/// one name path in one file take the first).
fn resolve_target(conn: &Connection, target: &str) -> rusqlite::Result<Result<Target, String>> {
    if let Some(s) = namepath::by_uid(conn, target)? {
        return Ok(Ok(Target::Found(Box::new(s))));
    }
    let np = match NamePath::parse(target) {
        Ok(np) => np,
        Err(e) => return Ok(Err(e)),
    };
    let (found, _) = namepath::find(conn, &np, &FindOptions::default())?;
    Ok(Ok(match found.first() {
        None => Target::Missing,
        Some(_) if namepath::ambiguous(&found) => Target::Ambiguous(found),
        Some(first) => Target::Found(Box::new(first.clone())),
    }))
}

/// `explain symbol=` (a name path or a UID): the symbol's context, or the ranked
/// candidates to pick a UID from when the name path is ambiguous. `edges_only` answers
/// the edges and the envelope alone (see [`context`]) and says so (`edges_only: true`).
pub fn answer(
    src: &QuerySource,
    workspace_id: &str,
    target: &str,
    chain_depth: u32,
    include_content: bool,
    edges_only: bool,
) -> Result<serde_json::Value, String> {
    let Some(opened) = src.index() else {
        let mut out = serde_json::json!({ "query": target, "found": false, "degradations": [namepath::NEEDS_INDEX] });
        namepath::envelope(&mut out, src, workspace_id, []);
        return Ok(out);
    };
    let snap = &opened.snapshot;
    let resolved = snap.with_text(|conn| resolve_target(conn, target))??;
    let mut out = match resolved {
        Target::Missing => serde_json::json!({ "query": target, "found": false }),
        Target::Ambiguous(all) => {
            let total = all.len();
            let candidates: Vec<Symbol> = all.into_iter().take(MAX_CANDIDATES).collect();
            serde_json::json!({
                "query": target, "found": false, "ambiguous": true, "total_candidates": total,
                "candidates_truncated": total > candidates.len(), "candidates": candidates,
                "hint": "pass one candidate's uid as symbol=, or a longer name path",
            })
        }
        Target::Found(s) => {
            let schema = super::schema::SCHEMA_VERSION.to_string();
            let measured = opened.meta.schema_version == schema;
            let ctx = snap.with_text(|conn| {
                context(
                    conn,
                    snap.root(),
                    *s,
                    chain_depth,
                    include_content,
                    edges_only,
                    measured.then(|| (snap.cognitive_cache(), snap.generation)),
                    opened.meta.parse_bounds.unwrap_or_default(),
                )
            })?;
            let mut v = serde_json::to_value(&ctx).map_err(|e| e.to_string())?;
            v["query"] = target.into();
            v["found"] = true.into();
            if edges_only {
                v["edges_only"] = true.into();
            } else if !measured {
                v["degradations"] = serde_json::json!([format!(
                    "complexity needs index schema {schema}; the store is schema {} until its \
                     next update rebuilds it",
                    opened.meta.schema_version
                )]);
            }
            v
        }
    };
    let paths: Vec<String> = ["symbol", "incoming", "outgoing"]
        .iter()
        .flat_map(|k| match &out[*k] {
            serde_json::Value::Array(a) => a
                .iter()
                .filter_map(|e| e["path"].as_str().map(String::from))
                .collect::<Vec<_>>(),
            v => v["path"]
                .as_str()
                .map(String::from)
                .into_iter()
                .collect::<Vec<_>>(),
        })
        .collect();
    namepath::envelope(
        &mut out,
        src,
        workspace_id,
        paths.iter().map(String::as_str),
    );
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::index::schema;

    // H-COMPLEX: the resident explain symbol= reads its breakdown back from the child's
    // wire form: the same numbers, contributions, omitted count and reasons as the
    // in-process parse, and anything this build does not know is a failed child.
    #[test]
    fn a_breakdown_reads_back_from_its_wire_form() {
        let mut text = String::from("package p\n\nfunc f(a, b int) int {\n");
        for i in 0..12 {
            text.push_str(&format!(
                "\tif a > {i} {{\n\t\tif b > {i} {{\n\t\t\ta--\n\t\t}}\n\t}}\n"
            ));
        }
        text.push_str("\treturn a\n}\n");
        let facts = extract::extract(Lang::Go, &text, false, extract::DEFAULT_MAX_PARSE_BYTES);
        let f = facts.symbols.iter().find(|s| s.name == "f").unwrap();
        let (start, end) = (f.start_byte, f.end_byte);
        let local =
            listed_breakdown(Lang::Go, &text, start, end, extract::ParseBounds::default()).unwrap();
        assert_eq!(local.contributions.len(), MAX_CONTRIBUTIONS);
        assert_eq!(local.omitted, 24 - MAX_CONTRIBUTIONS, "{local:?}");
        let wire = breakdown_wire("go", start, end, &text, extract::ParseBounds::default());
        assert_eq!(listed_from_wire(&wire), Ok(local));
        // every reason comes back as itself
        let none = breakdown_wire("go", 0, 1, "package p\n", extract::ParseBounds::default());
        assert_eq!(
            listed_from_wire(&none),
            Err("no callable with a body is declared at the indexed span")
        );
        assert_eq!(
            listed_from_wire(&breakdown_wire(
                "nope",
                0,
                1,
                "",
                extract::ParseBounds::default()
            )),
            Err(NO_GRAMMAR)
        );
        for why in extract::BREAKDOWN_UNAVAILABLE {
            assert_eq!(
                listed_from_wire(&serde_json::json!({ "unavailable": why })),
                Err(why)
            );
        }
        // an unknown reason or kind, or a malformed answer, is a failed child
        assert_eq!(
            listed_from_wire(&serde_json::json!({ "unavailable": "other" })),
            Err(CHILD_FAILED)
        );
        let mut odd = breakdown_wire("go", start, end, &text, extract::ParseBounds::default());
        odd["contributions"][0]["kind"] = "goto".into();
        assert_eq!(listed_from_wire(&odd), Err(CHILD_FAILED));
        assert_eq!(listed_from_wire(&serde_json::json!({})), Err(CHILD_FAILED));
    }

    /// A store at generation 7 with three measured Go callables of cognitive 0, 2 and 4.
    fn store() -> Connection {
        let conn = Connection::open_in_memory().unwrap();
        schema::create(&conn).unwrap();
        conn.execute_batch(
            "INSERT INTO meta(key, value) VALUES('generation', '7');
             INSERT INTO files(id, path, lang, role, size, mtime_ns, stat_key, content_hash,
               parse_status, flags, symbol_count, line_count, fact_symbols)
             VALUES(1, 'a.go', 'go', 'source', 1, 0, '', '', 'tree_sitter', 0, 3, 1, 3);",
        )
        .unwrap();
        for (id, cognitive) in [(1u32, 0u32), (2, 2), (3, 4)] {
            let packed = Metrics {
                cyclomatic: 1,
                cognitive,
                max_nesting: 0,
            }
            .pack();
            conn.execute(
                "INSERT INTO symbols(id, file_id, ord, uid, name_id, qualified_name, kind,
                   start_byte, end_byte, start_line, end_line, name_line, name_col,
                   exported, depth, local, metrics)
                 VALUES(?1, 1, ?1, ?1, ?1, 'f', 'Function', 0, 1, 1, 1, 1, 0, 0, 0, 0, ?2)",
                rusqlite::params![id, packed],
            )
            .unwrap();
        }
        conn
    }

    // A callable without complexity in a file with lexical windows names the windows only
    // when they can be the cause: one with a signature hash came from a window that
    // parsed.
    #[test]
    fn an_unmeasured_callable_names_its_window_only_when_it_may_be_lexical() {
        let partial = file_flag::PARTIAL_LEXICAL | file_flag::SEGMENTED;
        let windowed = unmeasured_reason("tree_sitter", partial, false);
        assert!(windowed.contains("window"), "{windowed}");
        // a callable without a hash can still come from a parsed window (a Ruby `def`
        // with no parameter list), so the walk stays a named cause
        assert!(windowed.contains("could not place"), "{windowed}");
        let parsed = unmeasured_reason("tree_sitter", partial, true);
        assert!(!parsed.contains("window"), "{parsed}");
        assert_eq!(parsed, unmeasured_reason("tree_sitter", 0, false));
        assert!(unmeasured_reason("lexical", 0, false).contains("extracted lexically"));
    }

    // A store that moved past the snapshot's generation still ranks the answer, but its
    // counts are not cached for the snapshot; the snapshot's own generation fills the
    // cache, and the cache then answers without reading the store.
    #[test]
    fn counts_of_another_generation_rank_the_answer_but_are_not_cached() {
        let conn = store();
        let cache = CognitiveCache::new();
        // the snapshot is generation 6; the store has moved to 7
        assert_eq!(cognitive_percentile(&conn, &cache, 6, "go", 3).unwrap(), 66);
        assert!(
            cache.get().is_none(),
            "another generation's counts were cached"
        );
        assert_eq!(cognitive_percentile(&conn, &cache, 7, "go", 3).unwrap(), 66);
        assert!(cache.get().is_some(), "the snapshot's generation is cached");
        conn.execute_batch("DELETE FROM symbols").unwrap();
        assert_eq!(
            cognitive_percentile(&conn, &cache, 7, "go", 3).unwrap(),
            66,
            "the cached counts answer"
        );
    }
}
