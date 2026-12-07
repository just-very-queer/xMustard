//! Read-only refactor plans for `impact op=rename|delete` (PAR-IMP-09). A plan is a
//! list of edits a caller *would* make; xMustard never applies one, and nothing in this
//! module writes to the working tree. Both operations read the index's `refs` table, so
//! a plan costs one page of rows, not a repository walk.
//!
//! - `rename` returns `{path, range, old, new}` edits, one per place the old name
//!   occurs, with per-edit provenance, so a caller sees every use to rewrite and can
//!   judge each from its own row. A plan whose edits are not all bound edges is
//!   labelled `unsafe`: the reference table has no binding from a reference to the
//!   declaration it uses, so a same-language name match is a namesake's use as readily
//!   as the target's, and renaming every row would rename those too. `safe` is true
//!   only when the index declares the symbol, the plan is complete and every edit rests
//!   on a resolved edge, which today no index can guarantee (WS-59d's `name_match`
//!   finding); the label is computed from the rows, never assumed.
//! - `delete` returns `{safe, blocking_refs}`: whether the symbol may be removed
//!   without breaking a live reference, and the references that block it. A delete is
//!   safe only when the index declares the name and it occurs outside its own
//!   declaration nowhere, which is the one claim the index can prove; any other
//!   occurrence is listed as blocking, and a name the index does not declare is never
//!   safe (a misspelt name, or one declared only outside the index, is not evidence
//!   that nothing references it).
//!
//! A plan reads a different kind set from an occurrence list: it adds `IMPORT` and
//! `EXPORT` rows to the occurrences' use kinds, because `import { NewStore } from
//! "./store"` and `export { NewStore }` are real places the old name occurs. A rename
//! that skipped them would leave every consuming file's import line unchanged, and a
//! delete would call a symbol that is only imported or re-exported unblocked. The
//! occurrence list keeps them out by design (WS-59d): a caller reading occurrences
//! wants uses, not the binding a same-file import is.
//!
//! Provenance is `name_match` when the reference's language has a scope resolver and
//! `lexical` otherwise, exactly as [`super::occurrences`] labels its rows, and either
//! one is a lead rather than proof (PAR-IMP-03's rule). A plan never claims `resolved`:
//! the reference table records which symbol contains a use, not that the use binds to
//! the target, so a same-language namesake is carried back as a name match.

use std::collections::BTreeMap;
use std::path::Path;

use rusqlite::Connection;
use serde::Serialize;

use super::facts::ref_kind;
use super::namepath::{self, Texts};
use super::occurrences::{
    LEXICAL_CONFIDENCE, MAX_OCCURRENCES, NAME_MATCH_CONFIDENCE, resolve_target,
};
use super::resolve::resolves;

/// The operations this module answers, in the order the tool documents them.
pub const PLAN_OPERATIONS: [&str; 2] = ["rename", "delete"];

/// The reference kinds a plan reads: every use, plus imports and exports, which are
/// places the name occurs too (see the module docs). Eleven is `USE_KINDS.len()` (9)
/// plus the two added kinds.
const PLAN_KINDS: [u8; 11] = [
    ref_kind::READ,
    ref_kind::CALL,
    ref_kind::TYPE,
    ref_kind::WRITE,
    ref_kind::IMPORT,
    ref_kind::EXTENDS,
    ref_kind::IMPLEMENTS,
    ref_kind::MEMBER,
    ref_kind::MEMBER_CALL,
    ref_kind::EXPORT,
    ref_kind::WORD,
];

/// One planned edit: where the old name occurs, the span to replace, and what it
/// becomes. `range` is 1-based, and its columns count characters of the indexed line,
/// so a caller applying the edit has both ends.
#[derive(Debug, Clone, Serialize)]
pub struct Edit {
    pub path: String,
    pub range: Range,
    /// The name currently at `range`.
    pub old: String,
    /// The name `op=rename` writes in its place.
    pub new: String,
    /// `name_match` when the reference's language has a scope resolver, else `lexical`.
    /// Never `resolved`: the reference table holds no binding (see the module docs).
    pub provenance: &'static str,
    pub confidence: f64,
    /// The ±1-line snippet, numbered and secret-masked, so the caller judges the row.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub snippet: Option<String>,
    /// Why the snippet is absent (`file unreadable`, `secret path`, …).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub snippet_unavailable: Option<&'static str>,
}

/// A half-open span in a file: `line`, `col` of the first character and `end_line`,
/// `end_col` of the first character past the name. Lines are 1-based; columns count
/// characters on the line, also 1-based. The index stores a reference's column as a
/// byte offset, so a span is converted from the line's text before it is reported; a
/// line the read could not get leaves the byte column and says so in
/// `snippet_unavailable`.
#[derive(Debug, Clone, Serialize)]
pub struct Range {
    pub line: u32,
    pub col: u32,
    pub end_line: u32,
    pub end_col: u32,
}

/// A reference that blocks a delete: the row's own position and provenance, so a caller
/// names a blocking use by the reference it is.
#[derive(Debug, Clone, Serialize)]
pub struct BlockingRef {
    pub path: String,
    pub range: Range,
    /// What the row is: the containing symbol's name path, or the path at file scope.
    pub name: String,
    /// The containing symbol's kind, or `File`.
    pub kind: String,
    pub provenance: &'static str,
    pub confidence: f64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub snippet: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub snippet_unavailable: Option<&'static str>,
}

/// What one plan query is.
#[derive(Debug, Clone)]
pub struct Query {
    /// The symbol, `Container.name` or UID the plan is about.
    pub target: String,
    /// One of [`PLAN_OPERATIONS`].
    pub op: String,
    /// The name `op=rename` writes; ignored by `op=delete`.
    pub new_name: String,
    /// Edits or blocking refs listed; the cursor continues past it.
    pub limit: usize,
    /// Where the cursor continues, as a row ordinal within the whole list.
    pub offset: usize,
}

impl Query {
    pub fn new(target: &str, op: &str) -> Query {
        Query {
            target: target.to_string(),
            op: op.to_string(),
            new_name: String::new(),
            limit: super::impact::DEFAULT_LIMIT,
            offset: 0,
        }
    }

    /// Apply `--name=value` flags.
    pub fn apply_flags<I: IntoIterator<Item = String>>(&mut self, flags: I) -> Result<(), String> {
        for flag in flags {
            let (name, value) = flag
                .strip_prefix("--")
                .and_then(|f| f.split_once('='))
                .ok_or_else(|| format!("expected --name=value, got {flag:?}"))?;
            match name {
                "op" => {
                    if !PLAN_OPERATIONS.contains(&value) {
                        return Err(format!(
                            "unknown plan operation {value:?}; use {}",
                            PLAN_OPERATIONS.join(", ")
                        ));
                    }
                    self.op = value.to_string();
                }
                "new-name" => self.new_name = value.to_string(),
                "limit" => {
                    self.limit = bounded(value, 1, super::impact::MAX_LIMIT as u64)? as usize;
                }
                "offset" | "cursor" => {
                    self.offset = bounded(value, 0, MAX_OCCURRENCES as u64)? as usize;
                }
                other => return Err(format!("unknown plan flag --{other}")),
            }
        }
        Ok(())
    }
}

fn bounded(v: &str, lo: u64, hi: u64) -> Result<u64, String> {
    let n: u64 = v
        .parse()
        .map_err(|_| format!("{v:?} is not a whole number"))?;
    if n < lo || n > hi {
        return Err(format!("must be between {lo} and {hi}, got {n}"));
    }
    Ok(n)
}

/// One row of the reference table a plan reads, before its snippet.
struct Row {
    path: String,
    line: u32,
    /// 1-based column of the name on the line.
    col: u32,
    /// The containing symbol: (qualified name, kind), none at file scope.
    container: Option<(String, String)>,
    file_id: i64,
    blob: String,
    provenance: &'static str,
    confidence: f64,
    /// The name's text, read from the names table: the row matched this name.
    name: String,
}

/// A rename plan.
#[derive(Debug, Clone, Serialize)]
pub struct RenamePlan {
    pub target: String,
    pub op: &'static str,
    pub resolved_name: String,
    /// The name every edit writes.
    pub new_name: String,
    pub found: bool,
    /// `lexical` or `none`, as the occurrence read reports it. Never `resolved`: no row
    /// in a plan is a bound edge.
    pub graph: &'static str,
    /// Whether the whole plan is safe to apply: true only when the plan is complete and
    /// every edit is a bound edge.
    pub safe: bool,
    /// The label PAR-IMP-09 asks for: `unsafe` when `safe` is false, `safe` otherwise,
    /// so a caller reads one word rather than deriving it from `safe`.
    pub safety: &'static str,
    /// Every edit, before `limit`.
    pub total: usize,
    pub offset: usize,
    pub edits: Vec<Edit>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub next_cursor: Option<String>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub truncated: bool,
    pub epistemic: Envelope,
}

/// A delete plan.
#[derive(Debug, Clone, Serialize)]
pub struct DeletePlan {
    pub target: String,
    pub op: &'static str,
    pub resolved_name: String,
    pub found: bool,
    pub graph: &'static str,
    /// True when no live reference blocks the delete.
    pub safe: bool,
    /// `safe` or `unsafe`, for the same reason [`RenamePlan::safety`] carries a word.
    pub safety: &'static str,
    /// How many references block the delete, before `limit`.
    pub total: usize,
    pub offset: usize,
    /// The blocking references on this page.
    pub blocking_refs: Vec<BlockingRef>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub next_cursor: Option<String>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub truncated: bool,
    pub epistemic: Envelope,
}

/// How complete a plan is, over the same causes [`super::occurrences`] reports.
#[derive(Debug, Clone, Serialize, Default)]
pub struct Envelope {
    pub completeness: &'static str,
    pub causes: BTreeMap<String, u64>,
}

/// One page of a plan, either shape. This is an enum so `read` returns one type the
/// caller serializes, rather than two functions sharing a page loop.
#[derive(Debug, Clone, Serialize)]
#[serde(untagged)]
pub enum Plan {
    Rename(RenamePlan),
    Delete(DeletePlan),
}

impl Plan {
    /// The paths this page's rows are in, for the freshness envelope.
    fn paths(&self) -> Vec<&str> {
        match self {
            Plan::Rename(p) => p.edits.iter().map(|e| e.path.as_str()).collect(),
            Plan::Delete(p) => p.blocking_refs.iter().map(|e| e.path.as_str()).collect(),
        }
    }
}

/// The projection and predicate a plan reads. Both operations read the same rows, so
/// the two cannot disagree about which rows a plan is about: every use, plus an import
/// and an export, which are places the name occurs as surely as a call is.
fn statement() -> String {
    format!(
        "SELECT r.start_byte, f.path, f.lang, f.id, f.content_hash, r.line, r.col, \
                s.qualified_name, s.kind, n.name \
         FROM refs r JOIN names n ON n.id = r.name_id JOIN files f ON f.id = r.file_id \
         LEFT JOIN symbols s ON s.id = r.symbol_id \
         WHERE n.name = ?1 AND r.kind IN ({})",
        kinds_clause(&PLAN_KINDS)
    )
}

fn kinds_clause(kinds: &[u8]) -> String {
    kinds
        .iter()
        .map(|k| k.to_string())
        .collect::<Vec<_>>()
        .join(",")
}

/// One page of plan rows, read in (path, line, col, row id) order and bounded by SQL, so
/// a name with a hundred thousand references costs one page rather than all of them. The
/// LIMIT is one more than the page asks for, so the read learns whether more rows exist
/// without counting them all; the last ORDER BY term is the refs primary key, so every
/// page is a stable window over one order.
fn rows(conn: &Connection, q: &Query, name: &str) -> rusqlite::Result<(Vec<Row>, bool)> {
    let sql = format!(
        "{} ORDER BY 2, 6, 7, 1 LIMIT {} OFFSET {}",
        statement(),
        q.limit + 1,
        q.offset,
    );
    let mut st = conn.prepare_cached(&sql)?;
    let mapped = st.query_map([name], |r| {
        // column 0 is the row key, which orders the page and is not part of the row
        Ok((
            r.get::<_, String>(1)?,
            r.get::<_, String>(2)?,
            r.get::<_, i64>(3)?,
            r.get::<_, String>(4)?,
            r.get::<_, u32>(5)?,
            r.get::<_, u32>(6)?,
            r.get::<_, Option<String>>(7)?,
            r.get::<_, Option<String>>(8)?,
            r.get::<_, String>(9)?,
        ))
    })?;
    let mut out = Vec::new();
    for row in mapped {
        let (path, lang, file_id, blob, line, col, qualified, skind, ref_name) = row?;
        let container = qualified.map(|q| (q, skind.unwrap_or_default()));
        // Same rule as the occurrence read: a row in a language with a scope resolver is a
        // name match, not a bound edge, because the table binds no reference to the
        // declaration it uses (adjudication-WS-59d-r4-3).
        let matched = resolves(&lang);
        out.push(Row {
            path,
            line,
            col: col.saturating_add(1), // stored 0-based, reported 1-based
            container,
            file_id,
            blob,
            provenance: if matched { "name_match" } else { "lexical" },
            confidence: if matched {
                NAME_MATCH_CONFIDENCE
            } else {
                LEXICAL_CONFIDENCE
            },
            name: ref_name,
        });
    }
    let more = out.len() > q.limit;
    out.truncate(q.limit);
    Ok((out, more))
}

/// The index's own record of the name: whether any symbol declares it.
fn declares(conn: &Connection, name: &str) -> rusqlite::Result<bool> {
    conn.prepare_cached(
        "SELECT EXISTS(SELECT 1 FROM symbols s JOIN names n ON n.id = s.name_id WHERE n.name = ?1)",
    )?
    .query_row([name], |r| r.get(0))
}

/// Answer a plan query over `src`'s index. A root with no index answers `found: false`
/// with the same degradation the occurrence read reports, rather than planning against
/// the legacy graph, which holds no reference lines.
pub fn answer(
    src: &crate::symbolgraph::QuerySource,
    workspace_id: &str,
    q: &Query,
) -> Result<serde_json::Value, String> {
    let Some(opened) = src.index() else {
        let mut out = serde_json::json!({
            "target": q.target, "op": q.op, "found": false,
            "safe": false, "safety": "unsafe",
            "total": 0, "degradations": [namepath::NEEDS_INDEX],
        });
        if let Some(o) = out.as_object_mut() {
            // one member per shape, so the empty answer matches the operation's own
            match q.op.as_str() {
                "delete" => o.insert("blocking_refs".into(), serde_json::json!([])),
                _ => o.insert("edits".into(), serde_json::json!([])),
            };
        }
        namepath::envelope(&mut out, src, workspace_id, []);
        return Ok(out);
    };
    let snap = &opened.snapshot;
    let losses = snap.coverage.loss_counts.clone();
    let plan = snap.with_text(|conn| read(conn, snap.root(), q, &losses))?;
    let mut out = serde_json::to_value(&plan).map_err(|e| e.to_string())?;
    namepath::envelope(&mut out, src, workspace_id, plan.paths());
    Ok(out)
}

/// Read `q`'s plan. `root` is where the snippets' text is read from. The operation is
/// checked again here, not only by the flag parser, because this is the read that
/// chooses what a plan is and a closed set must fail closed (§5.1 rule 7).
pub fn read(
    conn: &Connection,
    root: &Path,
    q: &Query,
    losses: &BTreeMap<String, usize>,
) -> rusqlite::Result<Plan> {
    if !PLAN_OPERATIONS.contains(&q.op.as_str()) {
        return Err(rusqlite::Error::InvalidParameterName(q.op.clone()));
    }
    // A rename with no new name writes nothing, so it is refused rather than answered
    // with an empty `new` on every edit: a plan that cannot be followed fails closed
    // rather than reading as a complete no-op (5.1 rule 7).
    if q.op == "rename" && q.new_name.is_empty() {
        return Err(rusqlite::Error::InvalidParameterName(
            "new_name".to_string(),
        ));
    }
    let name = resolve_target(conn, &q.target)?;
    let (page, more) = rows(conn, q, &name)?;
    let found = declares(conn, &name)?;
    let end = q.offset + page.len();
    // total is what the page can know without counting rows it did not read: a lower
    // bound (one more than this page delivered) while more rows exist.
    let total = if more { end + 1 } else { end };
    let truncated = end >= MAX_OCCURRENCES && q.offset + q.limit >= MAX_OCCURRENCES;
    let page_bound = more && end < MAX_OCCURRENCES;
    let next_cursor = (more && end < MAX_OCCURRENCES).then(|| end.to_string());

    let mut causes: BTreeMap<String, u64> = BTreeMap::new();
    let (name_match, lexical) = page.iter().fold((0u64, 0u64), |(m, l), r| {
        if r.provenance == "name_match" {
            (m + 1, l)
        } else {
            (m, l + 1)
        }
    });
    if name_match > 0 {
        causes.insert("name_match_occurrences".into(), name_match);
    }
    if lexical > 0 {
        causes.insert("lexical_occurrences".into(), lexical);
    }
    if truncated {
        causes.insert("truncated".into(), 1);
    }
    if page_bound {
        causes.insert("page_bound".into(), 1);
    }
    for (reason, n) in losses {
        *causes.entry(format!("coverage:{reason}")).or_default() += *n as u64;
    }
    let epistemic = Envelope {
        completeness: if causes.is_empty() {
            "exact"
        } else {
            "lower_bound"
        },
        causes,
    };
    // No row a plan reads is `resolved`, so a list that holds rows is a lexical list.
    let graph = if name_match + lexical > 0 {
        "lexical"
    } else {
        "none"
    };

    let mut texts = Texts::default();
    let plan = match q.op.as_str() {
        "delete" => {
            let mut blocking = Vec::with_capacity(page.len());
            for (i, row) in page.iter().enumerate() {
                blocking.push(blocking_ref(&mut texts, root, row));
                if page[i + 1..].iter().all(|r| r.file_id != row.file_id) {
                    texts.forget(row.file_id);
                }
            }
            // The one claim the index can prove is "nothing references it", and only when
            // the plan is complete AND the index declares the name: a page of an
            // unfinished list cannot call an empty page a safe delete, and neither can a
            // name the index does not hold. A misspelt name, or one declared only
            // outside the index, returns `found: false` with no blocking rows, and
            // calling that safe would read as "nothing references it" when the truth is
            // "this index cannot say". Fail closed (5.1 rule 7).
            let safe = found && epistemic.completeness == "exact" && blocking.is_empty();
            Plan::Delete(DeletePlan {
                target: q.target.clone(),
                op: "delete",
                resolved_name: name,
                found,
                graph,
                safe,
                safety: if safe { "safe" } else { "unsafe" },
                total,
                offset: q.offset,
                blocking_refs: blocking,
                next_cursor,
                truncated,
                epistemic,
            })
        }
        _ => {
            let mut edits = Vec::with_capacity(page.len());
            for (i, row) in page.iter().enumerate() {
                edits.push(edit(&mut texts, root, row, &q.new_name));
                if page[i + 1..].iter().all(|r| r.file_id != row.file_id) {
                    texts.forget(row.file_id);
                }
            }
            // A plan is safe only when it is complete and every edit is a bound edge. No
            // row this build produces is `resolved` (the table holds no binding), so a
            // plan with edits is always unsafe, and the label says so rather than
            // implying a guarantee the index cannot give. A name the index does not
            // declare is unsafe too: an empty page against an unknown name is not
            // evidence that nothing mentions it.
            let safe = found
                && epistemic.completeness == "exact"
                && edits.iter().all(|e| e.provenance == "resolved");
            Plan::Rename(RenamePlan {
                target: q.target.clone(),
                op: "rename",
                resolved_name: name,
                new_name: q.new_name.clone(),
                found,
                graph,
                safe,
                safety: if safe { "safe" } else { "unsafe" },
                total,
                offset: q.offset,
                edits,
                next_cursor,
                truncated,
                epistemic,
            })
        }
    };
    Ok(plan)
}

fn blocking_ref(texts: &mut Texts, root: &Path, row: &Row) -> BlockingRef {
    let (name, kind) = container_name(row);
    let (range, snippet, snippet_unavailable) = span_and_snippet(texts, root, row);
    BlockingRef {
        path: row.path.clone(),
        range,
        name,
        kind,
        provenance: row.provenance,
        confidence: row.confidence,
        snippet,
        snippet_unavailable,
    }
}

fn edit(texts: &mut Texts, root: &Path, row: &Row, new_name: &str) -> Edit {
    let (range, snippet, snippet_unavailable) = span_and_snippet(texts, root, row);
    Edit {
        path: row.path.clone(),
        range,
        old: row.name.clone(),
        new: new_name.to_string(),
        provenance: row.provenance,
        confidence: row.confidence,
        snippet,
        snippet_unavailable,
    }
}

fn container_name(row: &Row) -> (String, String) {
    match &row.container {
        Some((qualified, kind)) => (qualified.clone(), kind.clone()),
        None => (row.path.clone(), "File".to_string()),
    }
}

/// The span of the name at `row`: its line and 1-based column, and the end computed
/// from the name's own character count, so a caller applying the edit replaces exactly
/// the name the row matched.
///
/// The stored column is a byte offset — tree-sitter's `start_position().column` and the
/// lexical scanner's `m.start()` both count bytes of the line — and the span is
/// documented as counting characters, so `line` (the row's own line, when its file was
/// readable) is used to convert. A line that cannot be read leaves the byte column in
/// place; the row's snippet is absent then too, and `snippet_unavailable` says why.
fn range_of(row: &Row, line: Option<&str>) -> Range {
    let len = row.name.chars().count().max(1) as u32;
    let col = match line {
        Some(text) => char_col(text, row.col),
        None => row.col,
    };
    Range {
        line: row.line,
        col,
        end_line: row.line,
        end_col: col + len,
    }
}

/// A 1-based byte column on `text` as a 1-based character column. A column past the
/// line's end counts the characters the line has, plus one.
fn char_col(text: &str, byte_col: u32) -> u32 {
    let mut cut = (byte_col.saturating_sub(1) as usize).min(text.len());
    while cut > 0 && !text.is_char_boundary(cut) {
        cut -= 1;
    }
    text[..cut].chars().count() as u32 + 1
}

/// The row's span and snippet, from one read of its file: the snippet's line is the
/// line the span's column is converted against, so the two never describe different
/// text.
fn span_and_snippet(
    texts: &mut Texts,
    root: &Path,
    row: &Row,
) -> (Range, Option<String>, Option<&'static str>) {
    match texts.file(root, row.file_id, &row.path, &row.blob) {
        Ok(text) => {
            let line = text.lines().nth(row.line.saturating_sub(1) as usize);
            let range = range_of(row, line);
            let s = namepath::snippet(text, row.line);
            if s.is_empty() {
                (range, None, Some("line not in the indexed text"))
            } else {
                (range, Some(s), None)
            }
        }
        Err(why) => (range_of(row, None), None, Some(why)),
    }
}

/// The operations, for the core's usage line.
pub fn usage_operations() -> String {
    PLAN_OPERATIONS.join("|")
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A span counts characters on the line, while the stored column is a byte offset:
    /// a multibyte character before the reference must not shift the reported column
    /// (WS-59f r1-4).
    #[test]
    fn a_column_is_converted_from_bytes_to_characters() {
        // 1-based byte column of the second `F` on the line
        let line = "var note = \"café\"; func F() int { return F() }";
        let byte = line.find("return F").unwrap() + "return ".len();
        // the fixture is only meaningful while the two counts differ
        assert_ne!(
            byte + 1,
            line[..byte].chars().count() + 1,
            "the fixture has no multibyte character before the reference"
        );
        assert_eq!(
            char_col(line, byte as u32 + 1),
            line[..byte].chars().count() as u32 + 1
        );
        // a column past the end counts the line's characters, plus one
        assert_eq!(char_col("aé", 9), 3);
        assert_eq!(char_col("aé", 1), 1);
        assert_eq!(char_col("aé", 2), 2); // the second byte of `é` backs up to its start
    }

    #[test]
    fn a_range_ends_one_name_length_past_its_column() {
        let row = Row {
            path: "a.go".into(),
            line: 7,
            col: 4,
            container: None,
            file_id: 1,
            blob: String::new(),
            provenance: "lexical",
            confidence: 0.5,
            name: "Store".into(),
        };
        let r = range_of(&row, Some("   Store := 1"));
        assert_eq!((r.line, r.col, r.end_line, r.end_col), (7, 4, 7, 9));
        // an unreadable line leaves the stored column alone
        let r = range_of(&row, None);
        assert_eq!((r.col, r.end_col), (4, 9));
    }
}
