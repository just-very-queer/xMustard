//! Issue-to-edit-location prediction over the code index (WS-N18, PAR-RET-10).
//!
//! Given issue text and the indexed repository, rank candidate edit locations: for each
//! one a path, the symbol that owns the region (when the index has one), its line span,
//! a deterministic score and the reason it ranked. The stage reads **only** `index.db`
//! (the chunk postings, the chunk rows and the symbol table): it never lists, stats or
//! reads the working tree to discover a candidate, so an edit made after the index was
//! written cannot be found here and the answer says so instead of pretending.
//!
//! Completeness is `exact` only when nothing in the answer could be hiding a candidate:
//! the code index answered this read, it is at HEAD, no listed candidate path changed on
//! disk since it was indexed, its coverage is complete (no loss reasons and no envelope
//! cut), no term the index can search was dropped, at least one region matched, the
//! **best-ranked** region has an indexed declaration, the BM25 pool was not filled to its
//! bound, and neither the page nor the candidate cap cut the list.
//! Every other state is `lower_bound` with a machine-readable `causes` list. That is
//! OQ-N18's default: opt-in, and `lower_bound` unless completeness is proven; a partial
//! list is a lower bound on the set of edit locations even when every region it lists is
//! complete.
//!
//! A clean commit relation is not enough for `exact`: an indexed commit equal to HEAD with
//! a working tree holding uncommitted edits is the normal state while an agent works, and
//! a candidate path edited since the index was written may have moved, while newer code in
//! it was never searched. The stage discovers candidates from `index.db` only and stats the
//! paths it lists (the same freshness pass every navigation answer runs) to disclose that
//! state as a `lower_bound` cause instead of pretending.
//!
//! Only the best-ranked candidate's declaration decides `exact`: a gap chunk at rank 2
//! is a region the answer lists beside a located symbol, not a missing symbol for the
//! location the answer points at.
//!
//! `exact` is scoped to the terms this index's query path searches, which is what `search`
//! uses too: the first [`fts::MAX_TERMS`] terms of at least two characters
//! ([`fts::all_terms`]). One-character words (an `a` or an `I`) and digit-only runs are
//! not searched by that path; digit-only runs never enter the index at all
//! ([`chunks::push_word_tokens`]), and a one-character word carries no location signal —
//! every chunk matching only it would match an OR query on it. A query with no searchable
//! term, or one that matches no indexed region, is therefore reported as `lower_bound`
//! with its own cause, never as an exact empty answer.
//!
//! The prediction is deterministic and model-free. Every order is a total order over
//! values the index assigns (path, line, symbol name), the score is an integer, and no
//! clock, hash seed or provider enters the prediction. The result envelope's
//! `generated_at` and freshness age are the same observability timestamps every other
//! indexed answer carries; the prediction members (`candidates`, `total`,
//! `candidates_truncated`, `completeness`, `causes`, `query_terms`) are byte-identical
//! for the same request.

use std::collections::{BTreeMap, BTreeSet};

use serde::Serialize;

use super::chunks;
use super::fts;
use super::namepath;
use crate::symbolgraph::QuerySource;

/// Candidates one answer lists (the cap the plan row pins).
pub const MAX_CANDIDATES: usize = 20;
/// Chunks the BM25 lane reads about before the candidates are deduplicated and capped.
pub const LANE_POOL: usize = 60;
/// Weight of one query term found in the candidate's symbol name.
const NAME_TERM_WEIGHT: i64 = 30;
/// Weight of one query term found in the candidate's path.
const PATH_TERM_WEIGHT: i64 = 10;
/// Bonus when the region's own text carries every query term (the FTS AND hit).
const ALL_TERMS_BONUS: i64 = 25;

/// One ranked edit location.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct Candidate {
    pub path: String,
    /// The owning declaration's name path (`Container.name`), when the region has one.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub symbol: Option<String>,
    /// The declaration's kind (`Function`, `Method`, ...), when there is one.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub kind: Option<String>,
    /// First and last line of the declaration, or of the chunk when it holds no
    /// declaration.
    pub line_span: [u32; 2],
    /// Deterministic rank score; higher is better.
    pub score: i64,
    /// Why the candidate ranked: the strongest evidence first.
    pub reasons: Vec<String>,
    /// `symbol` when an indexed declaration covers the region, `chunk` otherwise.
    pub granularity: &'static str,
    /// The owning declaration's stable UID, when there is one: the identity another
    /// read of the same declaration carries (the task search fuses by it, C-FRAMES.2).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub uid: Option<String>,
}

/// The facts that decide [`classify`]. Every field is part of the answer, so the marker
/// is a pure function of the answer it describes.
#[derive(Debug, Clone, Copy)]
pub struct Inputs {
    /// The code index answered this read (not the legacy graph).
    pub index_answered: bool,
    /// The index's commit relation is current (it holds the tree at HEAD).
    pub index_at_head: bool,
    /// A listed candidate path changed on disk since the index recorded it (size or
    /// mtime differs): its span may have moved and newer code in it was never searched.
    /// HEAD equal to the indexed commit does not rule this out — a working tree with
    /// uncommitted edits is the normal state while an agent works.
    pub dirty_result_paths: bool,
    /// The index's coverage reports no loss reason and no envelope cut.
    pub coverage_complete: bool,
    /// Query terms past [`fts::MAX_TERMS`] that were not searched.
    pub terms_dropped: usize,
    /// The best-ranked region has no indexed declaration: the answer located a place to
    /// edit but not the symbol that owns it, which is a lower bound on the location.
    /// Only the top-ranked candidate decides this; a later gap chunk beside a located
    /// symbol does not.
    pub top_without_symbol: bool,
    /// No indexed region matched any query term. On a complete index this is the
    /// strongest claim the stage can make ("there is no edit location for this issue"),
    /// but it is still a claim about what the index knows, so it names itself as a
    /// cause rather than reading as an exact empty answer.
    pub no_matches: bool,
    /// The BM25 pool itself was cut at [`LANE_POOL`], so chunks past it were never
    /// ranked: more candidates may exist than the pool looked at.
    pub pool_cut: bool,
    /// More candidates existed than the page lists: the page size that cut the list
    /// (the caller's limit, at most [`MAX_CANDIDATES`]), or None when nothing was cut.
    pub truncated: Option<usize>,
}

impl Inputs {
    /// The facts of a read that has not reached the index yet: every cause but the
    /// ones only an index can have.
    pub fn without_index() -> Inputs {
        Inputs {
            index_answered: false,
            index_at_head: false,
            dirty_result_paths: false,
            coverage_complete: false,
            terms_dropped: 0,
            top_without_symbol: false,
            no_matches: false,
            pool_cut: false,
            truncated: None,
        }
    }
}

/// `exact | lower_bound` for one answer, with the causes that made it a lower bound.
/// Pure and total: the same inputs always give the same marker and the same ordered
/// causes, so the marker cannot drift from the answer it describes.
pub fn classify(inputs: &Inputs) -> (&'static str, Vec<String>) {
    let mut causes = Vec::new();
    if !inputs.index_answered {
        causes.push(namepath::NEEDS_INDEX.to_string());
    }
    if inputs.index_answered && !inputs.index_at_head {
        causes.push(
            "the index is not at HEAD, so a region changed since it was written is not \
             searched as it reads now"
                .to_string(),
        );
    }
    if inputs.index_answered && !inputs.coverage_complete {
        causes.push(
            "the index reports coverage losses, so a region it could not read is not searched"
                .to_string(),
        );
    }
    if inputs.dirty_result_paths {
        causes.push(
            "a candidate path changed on disk since it was indexed, so its span may have \
             moved and newer code there is not searched"
                .to_string(),
        );
    }
    if inputs.terms_dropped > 0 {
        causes.push(format!(
            "{} query term(s) past the first {} were not searched",
            inputs.terms_dropped,
            fts::MAX_TERMS
        ));
    }
    if inputs.top_without_symbol {
        causes.push(
            "the best-ranked region has no indexed declaration: the answer is a lower bound \
             on the edit location, not a located symbol"
                .to_string(),
        );
    }
    if inputs.no_matches {
        causes.push(
            "no indexed region matches any query term: the index has no edit location for \
             this issue"
                .to_string(),
        );
    }
    if inputs.pool_cut {
        causes.push(format!(
            "the ranked pool is bounded at {LANE_POOL} chunks, so a matching region past it \
             was never ranked"
        ));
    }
    match inputs.truncated {
        Some(page) if page < MAX_CANDIDATES => causes.push(format!(
            "more candidates exist than the page of {page} lists"
        )),
        Some(_) => causes.push(format!(
            "more candidates exist than the cap of {MAX_CANDIDATES} lists"
        )),
        None => {}
    }
    (
        if causes.is_empty() {
            "exact"
        } else {
            "lower_bound"
        },
        causes,
    )
}

/// Issue text as the lane tokenizes it: every alphanumeric run lowercased, plus its
/// camelCase/snake_case subtokens, without repeats, in sorted order (one total order,
/// not the query's own).
fn query_tokens(issue_text: &str) -> Vec<String> {
    let mut out: Vec<String> = fts::query_terms(issue_text);
    out.sort();
    out.dedup();
    out
}

/// The token set of one short string, as FTS indexes it.
fn token_set(text: &str) -> BTreeSet<String> {
    let mut raw = String::new();
    chunks::tokenize_into(text, &mut raw);
    raw.split_whitespace().map(str::to_string).collect()
}

/// One candidate as it accumulates over the chunks that share its key.
struct Ranked {
    path: String,
    decl: Option<fts::Decl>,
    qualified: String,
    span: [u32; 2],
    score: i64,
    reasons: Vec<String>,
    rank: usize,
}

/// One answer's ranked candidates and the facts that decide its completeness marker:
/// how many candidates were ranked, whether the top-ranked one has an indexed
/// declaration, and whether the BM25 pool itself was cut.
struct RankedAnswer {
    candidates: Vec<Candidate>,
    total: usize,
    top_without_symbol: bool,
    pool_cut: bool,
}

/// The ordered candidates of `issue_text` over `conn`'s index, with the pool facts.
fn rank(conn: &rusqlite::Connection, issue_text: &str) -> rusqlite::Result<RankedAnswer> {
    let terms = query_tokens(issue_text);
    if terms.is_empty() {
        return Ok(RankedAnswer {
            candidates: Vec::new(),
            total: 0,
            top_without_symbol: false,
            pool_cut: false,
        });
    }
    let lanes = fts::lanes(conn, &terms, None, LANE_POOL, 0, None, false)?;
    // The lane returns at most LANE_POOL rows; a full pool means the lanes may have had
    // more, so the pool is a sample and never a complete census of matching chunks.
    let pool_cut = lanes.code.len() >= LANE_POOL;
    let mut by_key: BTreeMap<String, Ranked> = BTreeMap::new();
    for (rank, hit) in lanes.code.iter().enumerate() {
        let key = match &hit.decl {
            Some(decl) => format!("uid:{}", decl.uid),
            None => format!(
                "chunk:{}:{}:{}",
                hit.loc.path, hit.loc.start_line, hit.loc.end_line
            ),
        };
        let name_tokens = match &hit.decl {
            Some(decl) => token_set(&decl.name),
            None => BTreeSet::new(),
        };
        let path_tokens = token_set(&hit.loc.path);
        let name_hits = terms.iter().filter(|t| name_tokens.contains(*t)).count();
        let path_hits = terms.iter().filter(|t| path_tokens.contains(*t)).count();
        let bonus = if hit.all_terms { ALL_TERMS_BONUS } else { 0 };
        let score = (name_hits as i64) * NAME_TERM_WEIGHT
            + (path_hits as i64) * PATH_TERM_WEIGHT
            + bonus
            + (LANE_POOL - rank) as i64;
        let mut reasons = Vec::new();
        if name_hits > 0 {
            reasons.push(format!("the symbol name matches {name_hits} query term(s)"));
        }
        if path_hits > 0 {
            reasons.push(format!("the path matches {path_hits} query term(s)"));
        }
        if hit.all_terms {
            reasons.push("the region's text carries every query term".to_string());
        }
        if reasons.is_empty() {
            reasons.push("the region's text matches a query term".to_string());
        }
        if hit.decl.is_none() {
            reasons.push("no indexed declaration covers this region".to_string());
        }
        let span = match &hit.decl {
            Some(decl) => [decl.start_line, decl.end_line],
            None => [hit.loc.start_line, hit.loc.end_line],
        };
        match by_key.get_mut(&key) {
            Some(existing) if score <= existing.score => {}
            Some(existing) => {
                existing.score = score;
                existing.reasons = reasons;
                existing.rank = rank;
                existing.span = span;
            }
            None => {
                by_key.insert(
                    key,
                    Ranked {
                        path: hit.loc.path.clone(),
                        decl: hit.decl.clone(),
                        qualified: String::new(),
                        span,
                        score,
                        reasons,
                        rank,
                    },
                );
            }
        }
    }
    // Resolve each declaration's name path from the symbol table, keyed by UID.
    let mut resolved: Vec<Ranked> = Vec::with_capacity(by_key.len());
    {
        let mut stmt = conn.prepare_cached("SELECT qualified_name FROM symbols WHERE uid = ?1")?;
        for mut row in by_key.into_values() {
            if let Some(decl) = &row.decl {
                row.qualified = stmt
                    .query_row([&decl.uid], |r| r.get::<_, String>(0))
                    .unwrap_or_else(|_| decl.name.clone());
            }
            resolved.push(row);
        }
    }
    resolved.sort_by(|a, b| {
        b.score
            .cmp(&a.score)
            .then_with(|| a.path.cmp(&b.path))
            .then_with(|| a.span[0].cmp(&b.span[0]))
            .then_with(|| a.span[1].cmp(&b.span[1]))
            .then_with(|| a.qualified.cmp(&b.qualified))
            .then_with(|| a.rank.cmp(&b.rank))
    });
    let total = resolved.len();
    // Only the best-ranked candidate decides `exact`: `resolved` is sorted, so the first
    // row is candidate 1. A gap chunk at a later rank is a region the answer lists beside
    // a located symbol, not a missing symbol for the location the answer points at.
    let top_without_symbol = resolved.first().is_some_and(|row| row.decl.is_none());
    resolved.truncate(MAX_CANDIDATES);
    let candidates: Vec<Candidate> = resolved
        .into_iter()
        .map(|row| {
            let granularity = if row.decl.is_some() {
                "symbol"
            } else {
                "chunk"
            };
            Candidate {
                path: row.path,
                symbol: row
                    .decl
                    .as_ref()
                    .map(|_| row.qualified.clone())
                    .filter(|q| !q.is_empty()),
                kind: row.decl.as_ref().map(|d| d.kind.clone()),
                line_span: row.span,
                score: row.score,
                uid: row.decl.as_ref().map(|d| d.uid.clone()),
                reasons: row.reasons,
                granularity,
            }
        })
        .collect();
    Ok(RankedAnswer {
        candidates,
        total,
        top_without_symbol,
        pool_cut,
    })
}

/// `edit-location`: the ranked, capped, deterministic edit-location answer for one
/// issue text over the code index that answers `src`.
///
/// `limit` is the page size, clamped to `1..=MAX_CANDIDATES`. A limit below the number
/// of candidates reports `candidates_truncated` and a `lower_bound`, because the list
/// is then a page of the set rather than the set.
pub fn answer(
    src: &QuerySource,
    workspace_id: &str,
    issue_text: &str,
    limit: usize,
) -> Result<serde_json::Value, String> {
    let limit = limit.clamp(1, MAX_CANDIDATES);
    let terms = query_tokens(issue_text);
    let mut out = serde_json::json!({
        "workspace_id": workspace_id,
        "query": issue_text,
        "query_terms": terms,
    });
    let Some(opened) = src.index() else {
        let (completeness, causes) = classify(&Inputs::without_index());
        out["candidates"] = serde_json::json!([]);
        out["total"] = 0.into();
        out["candidates_truncated"] = false.into();
        out["completeness"] = completeness.into();
        out["causes"] = serde_json::json!(causes);
        out["degradations"] = serde_json::json!([namepath::NEEDS_INDEX]);
        namepath::envelope(&mut out, src, workspace_id, []);
        return Ok(out);
    };
    let snap = &opened.snapshot;
    let ranked = snap
        .with_text(|conn| rank(conn, issue_text))
        .map_err(|e| format!("edit-location: {e}"))?;
    let coverage = opened.coverage();
    // The freshness pass stats every listed path; compute it once here, both to decide
    // `dirty_result_paths` and to hand it to the envelope, never twice.
    let shown = &ranked.candidates[..ranked.candidates.len().min(limit)];
    let freshness = src.freshness(shown.iter().map(|c| c.path.as_str()));
    let (completeness, causes) = if terms.is_empty() {
        (
            "lower_bound",
            vec!["the issue text names no searchable term, so nothing was searched".to_string()],
        )
    } else {
        classify(&Inputs {
            index_answered: true,
            index_at_head: opened.relation.status == super::envelope::Status::Current,
            dirty_result_paths: !freshness.dirty_paths_touching_result.is_empty(),
            coverage_complete: coverage.complete && !coverage.truncated,
            terms_dropped: fts::terms_dropped(issue_text),
            top_without_symbol: ranked.top_without_symbol,
            no_matches: ranked.total == 0,
            pool_cut: ranked.pool_cut,
            truncated: (ranked.total > limit).then_some(limit),
        })
    };
    out["candidates"] = serde_json::to_value(shown).map_err(|e| e.to_string())?;
    out["total"] = ranked.total.into();
    out["candidates_truncated"] = (ranked.total > limit).into();
    out["completeness"] = completeness.into();
    out["causes"] = serde_json::json!(causes);
    namepath::envelope_with(&mut out, src, workspace_id, freshness);
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::index::config::IndexConfig;
    use std::fs;
    use std::path::Path;
    use std::process::Command;
    use tempfile::TempDir;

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

    fn repo(files: &[(&str, &str)]) -> TempDir {
        let dir = TempDir::new().unwrap();
        for (rel, content) in files {
            let p = dir.path().join(rel);
            fs::create_dir_all(p.parent().unwrap()).unwrap();
            fs::write(p, content).unwrap();
        }
        git(dir.path(), &["init", "-q"]);
        git(dir.path(), &["config", "user.email", "t@t"]);
        git(dir.path(), &["config", "user.name", "t"]);
        git(dir.path(), &["add", "-A"]);
        git(dir.path(), &["commit", "-qm", "c"]);
        dir
    }

    fn indexed(files: &[(&str, &str)]) -> TempDir {
        let dir = repo(files);
        let cfg = IndexConfig::load(dir.path()).unwrap();
        crate::index::build(dir.path(), &cfg).unwrap();
        dir
    }

    fn run(dir: &TempDir, text: &str, limit: usize) -> serde_json::Value {
        let src = crate::symbolgraph::query_source_for(dir.path(), "ws", None);
        answer(&src, "ws", text, limit).unwrap()
    }

    /// The prediction members, which must not depend on a clock.
    fn prediction(v: &serde_json::Value) -> String {
        serde_json::json!({
            "candidates": v["candidates"],
            "total": v["total"],
            "candidates_truncated": v["candidates_truncated"],
            "completeness": v["completeness"],
            "causes": v["causes"],
            "query_terms": v["query_terms"],
        })
        .to_string()
    }

    const RETRY: &str = "package store\n\nimport \"time\"\n\n// RetryWithBackoff calls fn until it succeeds.\nfunc RetryWithBackoff(attempts int, base time.Duration, fn func() error) error {\n\tvar err error\n\tdelay := base\n\tfor i := 0; i < attempts; i++ {\n\t\tif err = fn(); err == nil {\n\t\t\treturn nil\n\t\t}\n\t\ttime.Sleep(delay)\n\t\tdelay *= 2\n\t}\n\treturn err\n}\n";

    #[test]
    fn the_same_request_has_a_byte_identical_prediction() {
        let dir = indexed(&[("store/retry.go", RETRY)]);
        let first = prediction(&run(&dir, "RetryWithBackoff exponential backoff", 10));
        let second = prediction(&run(&dir, "RetryWithBackoff exponential backoff", 10));
        assert_eq!(first, second, "the no-model path must be byte-identical");
    }

    #[test]
    fn a_listed_region_without_a_symbol_is_a_lower_bound() {
        // A file with no declaration at all: its only chunk is a gap chunk.
        let dir = indexed(&[("scripts/run.py", "import os\nimport sys\n")]);
        let out = run(&dir, "import os sys", 10);
        let candidates = out["candidates"].as_array().unwrap();
        assert!(
            !candidates.is_empty(),
            "the gap chunk is still a location: {out}"
        );
        assert_eq!(candidates[0]["granularity"], "chunk");
        assert_eq!(out["completeness"], "lower_bound", "{out}");
        let causes = out["causes"].as_array().unwrap();
        assert!(
            causes
                .iter()
                .any(|c| c.as_str().unwrap().contains("has no indexed declaration")),
            "a cause must name the unsymboled region: {out}"
        );
    }

    #[test]
    fn a_complete_index_at_head_with_a_covering_symbol_is_exact() {
        let dir = indexed(&[("store/retry.go", RETRY)]);
        let out = run(&dir, "RetryWithBackoff", 10);
        assert_eq!(out["completeness"], "exact", "{out}");
        assert_eq!(out["causes"], serde_json::json!([]));
        let first = &out["candidates"][0];
        assert_eq!(first["path"], "store/retry.go");
        assert_eq!(first["granularity"], "symbol");
        assert_eq!(first["line_span"], serde_json::json!([5, 17]));
        // the owning declaration's UID rides along (the task search fuses by it)
        assert!(
            first["uid"].as_str().is_some_and(|u| !u.is_empty()),
            "{first}"
        );
    }

    #[test]
    fn the_candidate_cap_is_pinned_and_a_page_that_cuts_says_so() {
        let files: Vec<(String, String)> = (0..(MAX_CANDIDATES + 5))
            .map(|i| {
                (
                    format!("pkg/f{i:02}.go"),
                    format!("package pkg\n\nfunc reconcile{i:02}() error {{ return nil }}\n"),
                )
            })
            .collect();
        let borrowed: Vec<(&str, &str)> = files
            .iter()
            .map(|(a, b)| (a.as_str(), b.as_str()))
            .collect();
        let dir = indexed(&borrowed);
        let out = run(&dir, "reconcile", 10);
        assert_eq!(out["candidates"].as_array().unwrap().len(), 10);
        assert_eq!(out["candidates_truncated"], true, "{out}");
        assert_eq!(out["completeness"], "lower_bound");
        assert_eq!(
            out["causes"],
            serde_json::json!(["more candidates exist than the page of 10 lists"]),
            "{out}"
        );
        let full = run(&dir, "reconcile", MAX_CANDIDATES);
        assert_eq!(full["candidates"].as_array().unwrap().len(), MAX_CANDIDATES);
        assert_eq!(full["total"], MAX_CANDIDATES + 5, "{full}");
        assert!(full["candidates_truncated"].as_bool().unwrap());
    }

    #[test]
    fn an_edit_since_the_index_is_a_dirty_result_path_and_a_lower_bound() {
        // HEAD still equals the indexed commit, but the working tree carries an edit: the
        // listed span may have moved and the new code was never indexed. `exact` must not
        // be claimed; the cause must name the path condition, and the envelope must list
        // the dirty path too.
        let dir = indexed(&[("store/retry.go", RETRY)]);
        let clean = run(&dir, "RetryWithBackoff", 10);
        assert_eq!(clean["completeness"], "exact", "{clean}");
        fs::write(
            dir.path().join("store/retry.go"),
            format!("{RETRY}\n// an uncommitted tail edit\n"),
        )
        .unwrap();
        let out = run(&dir, "RetryWithBackoff", 10);
        assert_eq!(out["completeness"], "lower_bound", "{out}");
        let causes: Vec<&str> = out["causes"]
            .as_array()
            .unwrap()
            .iter()
            .map(|c| c.as_str().unwrap())
            .collect();
        assert!(
            causes
                .iter()
                .any(|c| c.contains("changed on disk since it was indexed")),
            "a cause must name the dirty path: {out}"
        );
        assert_eq!(
            out["freshness"]["dirty_paths_touching_result"],
            serde_json::json!(["store/retry.go"]),
            "{out}"
        );
    }

    #[test]
    fn candidates_are_never_discovered_from_the_working_tree() {
        let dir = indexed(&[("store/retry.go", RETRY)]);
        let before = run(&dir, "RetryWithBackoff backoff", 10);
        let before_candidates = serde_json::json!({
            "candidates": before["candidates"],
            "total": before["total"],
            "query_terms": before["query_terms"],
        })
        .to_string();
        // Delete the source file: the index still holds the facts, so the candidates are
        // unchanged. A stage that scanned the tree would lose its candidate here. The
        // deletion is a dirty result path, so the marker and causes do change, and that
        // disclosure is asserted rather than ignored.
        fs::remove_file(dir.path().join("store/retry.go")).unwrap();
        let after = run(&dir, "RetryWithBackoff backoff", 10);
        let after_candidates = serde_json::json!({
            "candidates": after["candidates"],
            "total": after["total"],
            "query_terms": after["query_terms"],
        })
        .to_string();
        assert_eq!(
            before_candidates, after_candidates,
            "the stage may not read the working tree to discover candidates"
        );
        assert_eq!(after["completeness"], "lower_bound", "{after}");
        assert!(
            after["causes"]
                .as_array()
                .unwrap()
                .iter()
                .any(|c| c.as_str().unwrap().contains("changed on disk")),
            "the stale span must be disclosed: {after}"
        );
    }

    #[test]
    fn a_repository_without_an_index_never_claims_zero_exact() {
        let dir = repo(&[("store/retry.go", RETRY)]);
        let src = crate::symbolgraph::query_source_for(dir.path(), "ws", None);
        let out = answer(&src, "ws", "RetryWithBackoff", 10).unwrap();
        assert_eq!(out["completeness"], "lower_bound", "{out}");
        assert!(
            out["causes"]
                .as_array()
                .unwrap()
                .iter()
                .any(|c| c.as_str().unwrap().contains("needs the code index")),
            "{out}"
        );
        assert!(out.get("degradations").is_some(), "{out}");
    }

    #[test]
    fn an_empty_issue_text_is_not_a_complete_search() {
        let dir = indexed(&[("store/retry.go", RETRY)]);
        let out = run(&dir, "   ", 10);
        assert_eq!(out["candidates"].as_array().unwrap().len(), 0);
        assert_eq!(out["completeness"], "lower_bound", "{out}");
    }

    #[test]
    fn a_complete_index_with_no_hit_is_never_an_exact_zero() {
        // The strongest claim this marker can make is on an empty answer over a complete
        // index it is at HEAD. Even then it is a lower bound, and it names its cause: the
        // index holds no region matching any term, which is a statement about what was
        // indexed, not proof that no edit location exists.
        let dir = indexed(&[("store/retry.go", RETRY)]);
        let out = run(&dir, "kubernetes qwertyuiopasdfgh", 10);
        assert_eq!(out["candidates"].as_array().unwrap().len(), 0, "{out}");
        assert_eq!(out["total"], 0, "{out}");
        assert_eq!(out["completeness"], "lower_bound", "{out}");
        let causes: Vec<&str> = out["causes"]
            .as_array()
            .unwrap()
            .iter()
            .map(|c| c.as_str().unwrap())
            .collect();
        assert_eq!(
            causes,
            vec![
                "no indexed region matches any query term: the index has no edit location for this issue"
            ],
            "{out}"
        );
    }

    #[test]
    fn a_query_of_short_terms_has_no_searchable_term() {
        // `fts::all_terms` (what `search` also uses) keeps only terms of two characters or
        // more, so a query of one-character words and digit-only runs searched no term and
        // says so rather than reading as an exact empty answer. These are not counted as
        // "dropped" terms: the term builder never offered them to the lanes.
        let dir = indexed(&[("store/retry.go", RETRY)]);
        let out = run(&dir, "a 1 b", 10);
        assert_eq!(out["query_terms"], serde_json::json!([]), "{out}");
        assert_eq!(out["completeness"], "lower_bound", "{out}");
        assert!(
            out["causes"]
                .as_array()
                .unwrap()
                .iter()
                .any(|c| c.as_str().unwrap().contains("no searchable term")),
            "{out}"
        );
    }

    #[test]
    fn completeness_is_lower_bound_for_every_incomplete_input() {
        let complete = Inputs {
            index_answered: true,
            index_at_head: true,
            dirty_result_paths: false,
            coverage_complete: true,
            terms_dropped: 0,
            top_without_symbol: false,
            no_matches: false,
            pool_cut: false,
            truncated: None,
        };
        assert_eq!(classify(&complete).0, "exact");
        for (label, inputs) in [
            ("no index", Inputs::without_index()),
            (
                "behind HEAD",
                Inputs {
                    index_at_head: false,
                    ..complete
                },
            ),
            (
                "dirty result path",
                Inputs {
                    dirty_result_paths: true,
                    ..complete
                },
            ),
            (
                "coverage losses",
                Inputs {
                    coverage_complete: false,
                    ..complete
                },
            ),
            (
                "dropped terms",
                Inputs {
                    terms_dropped: 3,
                    ..complete
                },
            ),
            (
                "unsymboled top region",
                Inputs {
                    top_without_symbol: true,
                    ..complete
                },
            ),
            (
                "no matches",
                Inputs {
                    no_matches: true,
                    ..complete
                },
            ),
            (
                "cut pool",
                Inputs {
                    pool_cut: true,
                    ..complete
                },
            ),
            (
                "truncated page",
                Inputs {
                    truncated: Some(MAX_CANDIDATES),
                    ..complete
                },
            ),
        ] {
            let (marker, causes) = classify(&inputs);
            assert_eq!(marker, "lower_bound", "{label}");
            assert!(!causes.is_empty(), "{label} must name its cause");
        }
    }

    #[test]
    fn a_cause_set_is_ordered_and_never_repeats() {
        let (_, causes) = classify(&Inputs {
            index_answered: true,
            index_at_head: false,
            dirty_result_paths: true,
            coverage_complete: false,
            terms_dropped: 2,
            top_without_symbol: true,
            no_matches: true,
            pool_cut: true,
            truncated: Some(MAX_CANDIDATES),
        });
        assert_eq!(causes.len(), 8, "{causes:?}");
        let mut seen = BTreeSet::new();
        for cause in &causes {
            assert!(seen.insert(cause), "duplicate cause {cause}");
        }
        assert!(causes[0].contains("not at HEAD"));
        assert!(causes[1].contains("coverage losses"));
        assert_eq!(
            causes[2],
            "a candidate path changed on disk since it was indexed, so its span may have moved and newer code there is not searched"
        );
        // the pool-cut cause reads as one sentence: no run of spaces from a lost `\`
        // continuation, and it names the bound and what was lost
        assert_eq!(
            causes[6],
            "the ranked pool is bounded at 60 chunks, so a matching region past it was never ranked"
        );
        assert!(causes[7].contains("cap of 20"));
    }

    // C-FRAMES.2: a page smaller than the cap names its own size, not the cap: the task
    // search's edit-location lane reads ten and must not read that twenty were listed.
    #[test]
    fn a_page_below_the_cap_names_its_own_size() {
        let page = |n| Inputs {
            index_answered: true,
            index_at_head: true,
            dirty_result_paths: false,
            coverage_complete: true,
            terms_dropped: 0,
            top_without_symbol: false,
            no_matches: false,
            pool_cut: false,
            truncated: Some(n),
        };
        assert_eq!(
            classify(&page(10)).1,
            ["more candidates exist than the page of 10 lists"]
        );
        assert_eq!(
            classify(&page(MAX_CANDIDATES)).1,
            ["more candidates exist than the cap of 20 lists"]
        );
    }
}
