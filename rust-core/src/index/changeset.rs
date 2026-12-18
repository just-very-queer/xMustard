//! The changeset of a diff (C-CLASSES): which symbols a scoped diff touches and how
//! each one changed. `detect_changes` maps it onto the graph; any later reader of a
//! diff's symbols (hunk grounding in `changetrack`, unused-code and cycle checks, review
//! findings) reads it from here, with the references and imports of both sides retained
//! on request ([`Retain`]).
//!
//! The diff is the shared hardened `-U0` diff (`gitdiff`, WS-64), renames off. Each
//! changed file of a language pack is parsed on both sides (old and new blobs from the
//! Git object database or the index, the new side from the working tree for a
//! working-tree scope), so spans are the current ones even for dirty and untracked files
//! the index has not seen yet. A symbol is touched when a hunk overlaps its lines (a
//! deletion counts when it falls inside the span); for each hunk only the innermost
//! touched symbols count, so editing a method does not list its class.
//!
//! **Identity.** The symbols of a file's two sides are paired by qualified name and kind
//! in three passes, each in source order: with the same arity and signature hash (so
//! overloads whose signatures did not change keep their partners), then with the same
//! arity, then by qualified name and kind alone (an arity that changed, or a symbol
//! without one). The ordinal is the position within the pass's key.
//!
//! **Classes.** A touched pair is
//! - `signature` when both signature hashes exist and differ (a contract break);
//! - `body` when its body hash differs, or cannot be computed (a lexically extracted
//!   file) while its text differs;
//! - `cosmetic` when the signature and body hashes are equal and the bytes differ: a
//!   comment, docstring, doc attribute or indentation edit. Cosmetic symbols are listed,
//!   never hidden, but seed no impact walk;
//! - left out when the bytes of its lines are equal on both sides (a whole-file change
//!   whose symbol did not change).
//!
//! An unpaired touched symbol is `removed` or `added`.
//!
//! **Moves.** Removed and added symbols of the whole diff are then matched, first by
//! kind and body hash, then by kind, name and signature hash. A pair is accepted only
//! when its bucket holds exactly one removed and one added symbol, so two identical
//! bodies are never paired by guess. A matched pair becomes one `moved` symbol at its
//! new place, carrying the old one.
//!
//! **Complexity** (H-COMPLEX). A symbol with both places carries its complexity on
//! both sides ([`SymbolChange::complexity`]: cyclomatic, cognitive and max nesting, as
//! the same parse stored them on [`SymbolFact::metrics`]); a callable whose cognitive
//! complexity rose by at least [`RISE_DELTA`] to at least [`RISE_FLOOR`] is a
//! [`ComplexityDelta::rise`]. A named callable declared inside another is its own frame,
//! so an edit inside it moves neither its container's numbers nor the rise. A side that
//! parsed with errors gives lower bounds ([`ComplexityDelta::lower_bound`]), and a
//! lower-bound `before` never makes a rise.
//!
//! Ideas, no code: comparing comment-stripped forms so cosmetic edits do not count as
//! changes (Agentless, MIT), and the exactly-one-candidate guard (open-code-review,
//! Apache-2.0); see NOTICE.

use std::collections::{BTreeSet, HashMap, VecDeque};
use std::path::{Path, PathBuf};

use super::chunks;
use super::config::IndexConfig;
use super::extract;
use super::facts::{ImportFact, RefFact, SymbolFact};
use super::lang::Lang;
use super::metrics::Metrics;
use crate::gitdiff::{self, Change, FileDiff, Hunk, Mode, Resolved, Side, Touch};

/// Changed files listed (every one is counted).
pub const MAX_FILES: usize = 1000;
/// Changed files parsed for symbols.
pub const MAX_PARSED: usize = 200;

/// One changed file to map: its paths, change and hunks.
#[derive(Debug, Clone)]
pub struct Entry {
    /// Relative to the workspace root.
    pub rel: String,
    /// Relative to the repository top level.
    pub full: String,
    pub change: Change,
    pub hunks: Vec<Hunk>,
    /// Map the whole file (untracked, binary, too many hunks).
    pub whole: bool,
    pub binary: bool,
}

/// The checkout the diff runs in: the root, or a worktree of the same repository at the
/// root's place in it. Checked in order, fail closed; a refusal names the worktree as
/// the caller gave it.
pub fn checkout(root: &Path, worktree: Option<&Path>) -> Result<PathBuf, String> {
    let Some(given) = worktree else {
        return Ok(root.to_path_buf());
    };
    let refuse = |why: &str| format!("worktree {}: {why}", given.display());
    let wt = std::fs::canonicalize(given).map_err(|e| refuse(&e.to_string()))?;
    if !wt.is_dir() {
        return Err(refuse("not a directory"));
    }
    let top = gitdiff::run_small(&wt, &["rev-parse", "--show-toplevel"], 4096)
        .map_err(|_| refuse("not a Git checkout"))?;
    let top = std::fs::canonicalize(String::from_utf8_lossy(&top).trim())
        .map_err(|e| refuse(&e.to_string()))?;
    let repo = |d: &Path| gitdiff::common_dir(d).ok();
    let ours = repo(root);
    if ours.is_none() || repo(&top) != ours {
        return Err(refuse("not a checkout of the workspace's repository"));
    }
    let prefix = gitdiff::prefix(root).map_err(|_| refuse("the workspace has no place in it"))?;
    let dir = std::fs::canonicalize(top.join(prefix)).map_err(|e| refuse(&e.to_string()))?;
    // The root's place there may be a symlink committed on that checkout's branch: every
    // Git child and confined read must still run inside the checkout, in its repository.
    if !dir.starts_with(&top) || repo(&dir) != ours {
        return Err(refuse(
            "the workspace's directory there leaves the checkout",
        ));
    }
    Ok(dir)
}

/// The changed files of a diff under the workspace root.
#[derive(Debug, Default)]
pub struct Listing {
    /// In path order, at most [`MAX_FILES`].
    pub entries: Vec<Entry>,
    /// Changed files under the root (every one counted).
    pub total: usize,
    /// Files changed outside the workspace root (the root is a repository subdirectory).
    pub outside_root: usize,
    /// Changed files whose name could not be decoded.
    pub unreadable: usize,
    /// More files changed than are listed.
    pub truncated: bool,
}

/// The changed entries of `r` under the root's `prefix`, untracked files included.
pub fn entries(dir: &Path, r: &Resolved, prefix: &str) -> Result<Listing, String> {
    let parsed = gitdiff::diff(
        dir,
        r,
        Mode::Symbols,
        gitdiff::Limits {
            files: MAX_FILES,
            ..Default::default()
        },
    )?;
    let mut out = Listing {
        total: parsed.total,
        unreadable: parsed.unreadable,
        ..Default::default()
    };
    for f in parsed.files {
        let FileDiff {
            path,
            change,
            binary,
            hunks,
            hunks_truncated,
        } = f;
        let Some(rel) = path.strip_prefix(prefix) else {
            out.outside_root += 1;
            continue;
        };
        out.entries.push(Entry {
            rel: rel.to_string(),
            full: path.clone(),
            change,
            whole: binary || hunks_truncated,
            binary,
            hunks,
        });
    }
    if r.untracked {
        let room = MAX_FILES.saturating_sub(out.entries.len());
        let (names, total) = gitdiff::untracked(dir, room)?;
        out.total += total;
        for rel in names {
            out.entries.push(Entry {
                full: format!("{prefix}{rel}"),
                rel,
                change: Change::Added,
                hunks: Vec::new(),
                whole: true,
                binary: false,
            });
        }
    }
    out.total -= out.outside_root.min(out.total);
    out.truncated = out.total > out.entries.len();
    out.entries.sort_by(|a, b| a.rel.cmp(&b.rel));
    Ok(out)
}

/// What [`facts_of`] keeps beyond the symbols. Off by default, since each retained list
/// costs memory per parsed side: `detect_changes` keeps the new sides' imports and uses
/// only.
#[derive(Debug, Clone, Copy, Default)]
pub struct Retain {
    /// The side's references and the name table they index.
    pub refs: bool,
    /// The name table alone: the distinct names the side references.
    pub names: bool,
    /// The name table and its distinct (name, qualifier) uses ([`SideFacts::uses`]), a
    /// compact stand-in for the references when only who names what matters.
    pub uses: bool,
    pub imports: bool,
}

/// One side of a changed file: its non-local symbols and what identifies their content.
#[derive(Debug, Clone, Default)]
pub struct SideFacts {
    /// Non-local symbols in source order.
    pub symbols: Vec<SymbolFact>,
    /// Each symbol's index in the file's full symbol list, which the retained
    /// references' containing-symbol indexes (`RefFact::symbol`) count in.
    pub orig: Vec<u32>,
    /// Each symbol's body hash ([`extract::body_hashes`]); None when the file was
    /// extracted lexically.
    pub body: Option<Vec<u64>>,
    /// FNV-1a-64 of each symbol's lines (`start_line..=end_line`, doc comments
    /// included), byte for byte.
    pub text: Vec<u64>,
    /// Retained with [`Retain::refs`]: the reference name table and the references;
    /// with [`Retain::names`], the table alone.
    pub names: Vec<String>,
    pub refs: Vec<RefFact>,
    /// Retained with [`Retain::uses`]: each distinct (name index, qualifier name index)
    /// of the side's references (`RefFact::qual_idx`), sorted, the qualifier None for a
    /// bare name.
    pub uses: Vec<(u32, Option<u32>)>,
    /// Retained with [`Retain::imports`].
    pub imports: Vec<ImportFact>,
    /// The side parsed with errors: its complexity numbers are lower bounds, because a
    /// branch inside an error region is not counted.
    pub parse_errors: bool,
}

impl SideFacts {
    pub fn body_hash(&self, i: usize) -> Option<u64> {
        self.body.as_ref().and_then(|b| b.get(i).copied())
    }
}

/// FNV-1a-64 of `bytes`.
fn fnv(bytes: &[u8]) -> u64 {
    let mut h: u64 = 0xcbf2_9ce4_8422_2325;
    for &b in bytes {
        h ^= u64::from(b);
        h = h.wrapping_mul(0x0100_0000_01b3);
    }
    h
}

/// The facts of one side of a file, or None when it has no content there.
pub fn facts_of(
    lang: Lang,
    bytes: Option<Vec<u8>>,
    cfg: &IndexConfig,
    retain: Retain,
) -> Option<SideFacts> {
    side_facts(lang, bytes, cfg, retain, true)
}

/// [`facts_of`] for a reader of symbols and their classes alone (change tracking): no
/// references, imports or complexity (each symbol's `metrics` is 0, so
/// [`SymbolChange::complexity`] is None), which spares the extractor the metrics' walk.
pub fn symbol_facts_of(lang: Lang, bytes: Option<Vec<u8>>, cfg: &IndexConfig) -> Option<SideFacts> {
    side_facts(lang, bytes, cfg, Retain::default(), false)
}

fn side_facts(
    lang: Lang,
    bytes: Option<Vec<u8>>,
    cfg: &IndexConfig,
    retain: Retain,
    metrics: bool,
) -> Option<SideFacts> {
    let bytes = bytes?;
    let (text, invalid) = match String::from_utf8(bytes) {
        Ok(t) => (t, false),
        Err(e) => (String::from_utf8_lossy(e.as_bytes()).into_owned(), true),
    };
    let bounds = cfg.parse_bounds();
    let (facts, body) = match metrics {
        true => extract::extract_with_body_hashes(lang, &text, invalid, bounds),
        false => extract::extract_symbols(lang, &text, invalid, bounds, true),
    };
    let starts = chunks::line_starts(text.as_bytes());
    let line_bytes = |s: &SymbolFact| {
        let at = |line: u32| {
            starts
                .get(line as usize)
                .copied()
                .unwrap_or(text.len() as u32) as usize
        };
        let a = at(s.start_line.saturating_sub(1));
        let b = at(s.end_line).max(a).min(text.len());
        fnv(&text.as_bytes()[a.min(b)..b])
    };
    let mut out = SideFacts {
        parse_errors: facts.parse_errors,
        ..SideFacts::default()
    };
    let mut kept_body = body.as_ref().map(|_| Vec::new());
    for (i, s) in facts.symbols.into_iter().enumerate() {
        if s.local {
            continue;
        }
        out.text.push(line_bytes(&s));
        if let (Some(kept), Some(all)) = (kept_body.as_mut(), body.as_ref()) {
            kept.push(all.get(i).copied().unwrap_or(0));
        }
        out.orig.push(i as u32);
        out.symbols.push(s);
    }
    out.body = kept_body;
    if retain.refs || retain.names || retain.uses {
        out.names = facts.names;
    }
    if retain.uses {
        let mut uses: Vec<(u32, Option<u32>)> = facts
            .refs
            .iter()
            .map(|r| (r.name_idx() as u32, r.qual_idx().map(|q| q as u32)))
            .collect();
        uses.sort_unstable();
        uses.dedup();
        out.uses = uses;
    }
    if retain.refs {
        out.refs = facts.refs;
    }
    if retain.imports {
        out.imports = facts.imports;
    }
    Some(out)
}

/// A file's facts on the old and the new side of a diff (None where it has no readable
/// content).
pub type Sides = (Option<SideFacts>, Option<SideFacts>);

/// Parse both sides of the entries: blobs stream through one `cat-file --batch` and
/// are parsed as each arrives, working-tree files are read through the confined reader
/// one at a time, so at most one file's text is held. `retain` is asked per side (old,
/// new): up to two sides of every parsed file are held at once, so a reader that reads
/// one side's references or imports keeps only that side's.
pub fn parse_sides(
    dir: &Path,
    r: &Resolved,
    list: &[(&Entry, Lang)],
    cfg: &IndexConfig,
    retain: (Retain, Retain),
) -> Result<Vec<Sides>, String> {
    let mut specs = Vec::new();
    let mut owner = Vec::new(); // per spec: (entry, is the new side)
    for (k, (e, _)) in list.iter().enumerate() {
        let sides = [
            (e.change != Change::Added, &r.old, false),
            (e.change != Change::Deleted, &r.new, true),
        ];
        for (wanted, side, new) in sides {
            if let Some(spec) = side.object(&e.full).filter(|_| wanted) {
                specs.push(spec);
                owner.push((k, new));
            }
        }
    }
    let mut out: Vec<Sides> = vec![(None, None); list.len()];
    let cap = cfg.max_file_size;
    gitdiff::for_each_object(dir, &specs, cap as usize, |i, blob| {
        let (k, new) = owner[i];
        let facts = facts_of(list[k].1, blob, cfg, if new { retain.1 } else { retain.0 });
        match new {
            true => out[k].1 = facts,
            false => out[k].0 = facts,
        }
    })?;
    if r.new == Side::Worktree {
        for (k, (e, lang)) in list.iter().enumerate() {
            if e.change != Change::Deleted {
                let bytes =
                    crate::symbolgraph::read_repo_bytes_beneath_capped(dir, &e.rel, cap).ok();
                out[k].1 = facts_of(*lang, bytes, cfg, retain.1);
            }
        }
    }
    Ok(out)
}

/// The innermost symbols `touch` hits: those hit with no other hit symbol inside them.
fn innermost(symbols: &[SymbolFact], touch: Touch, into: &mut BTreeSet<usize>) {
    let hit: Vec<usize> = (0..symbols.len())
        .filter(|&i| touch.hits(symbols[i].start_line, symbols[i].end_line))
        .collect();
    let inside = |outer: &SymbolFact, inner: &SymbolFact| {
        outer.start_line <= inner.start_line
            && inner.end_line <= outer.end_line
            && (outer.start_line, outer.end_line) != (inner.start_line, inner.end_line)
    };
    for &i in &hit {
        if !hit
            .iter()
            .any(|&j| j != i && inside(&symbols[i], &symbols[j]))
        {
            into.insert(i);
        }
    }
}

/// Indexes of the symbols of one side the entry's hunks touch.
fn touched(symbols: &[SymbolFact], e: &Entry, side: fn(&Hunk) -> Touch) -> BTreeSet<usize> {
    let mut out = BTreeSet::new();
    if e.whole {
        out.extend(0..symbols.len());
        return out;
    }
    for h in &e.hunks {
        innermost(symbols, side(h), &mut out);
    }
    out
}

/// Whether the entry's hunks touch any symbol on either side. False for a change
/// outside every symbol's lines (an import-only or top-level edit): a reader that must
/// name the file's symbols (C-HUNKGROUND) then lists them all. A whole-file entry with a
/// symbol touches it.
pub fn touches_any(e: &Entry, sides: &Sides) -> bool {
    let hit = |f: &Option<SideFacts>, side: fn(&Hunk) -> Touch| {
        f.as_ref()
            .is_some_and(|f| !touched(&f.symbols, e, side).is_empty())
    };
    hit(&sides.0, Hunk::old_lines) || hit(&sides.1, Hunk::new_lines)
}

/// The identity a pairing pass compares: qualified name and kind, then the arity
/// (`None` in the last pass: any arity) and the signature hash (first pass only).
type PairKey<'a> = (&'a str, &'a str, Option<Option<u32>>, Option<&'a str>);

fn pair_key(pass: usize, s: &SymbolFact) -> PairKey<'_> {
    let arity = (pass < 2).then_some(s.arity);
    let sig = (pass == 0).then_some(s.signature_hash.as_str());
    (s.qualified_name.as_str(), s.kind.as_str(), arity, sig)
}

/// Pair the symbols of a file's two sides (see the module doc): each new symbol with
/// its old partner, then the old symbols left without one.
pub fn pair(old: &[SymbolFact], new: &[SymbolFact]) -> Vec<(Option<usize>, Option<usize>)> {
    let mut partner: Vec<Option<usize>> = vec![None; new.len()];
    let mut taken = vec![false; old.len()];
    for pass in 0..3 {
        let mut free: HashMap<PairKey<'_>, VecDeque<usize>> = HashMap::new();
        for (i, s) in old.iter().enumerate().filter(|(i, _)| !taken[*i]) {
            free.entry(pair_key(pass, s)).or_default().push_back(i);
        }
        for (j, s) in new.iter().enumerate() {
            if partner[j].is_some() {
                continue;
            }
            if let Some(i) = free
                .get_mut(&pair_key(pass, s))
                .and_then(VecDeque::pop_front)
            {
                partner[j] = Some(i);
                taken[i] = true;
            }
        }
    }
    let mut out: Vec<(Option<usize>, Option<usize>)> = partner
        .into_iter()
        .enumerate()
        .map(|(j, i)| (i, Some(j)))
        .collect();
    out.extend(
        (0..old.len())
            .filter(|&i| !taken[i])
            .map(|i| (Some(i), None)),
    );
    out
}

/// How a symbol changed.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Class {
    Added,
    Removed,
    /// Signature and body hashes equal, bytes differ.
    Cosmetic,
    /// The body hash differs (or no body hash, and the bytes differ).
    Body,
    /// The signature hash differs.
    Signature,
    /// Removed in one place and added in another, matched uniquely.
    Moved,
}

impl Class {
    pub fn as_str(self) -> &'static str {
        match self {
            Class::Added => "added",
            Class::Removed => "removed",
            Class::Cosmetic => "cosmetic",
            Class::Body => "body",
            Class::Signature => "signature",
            Class::Moved => "moved",
        }
    }
}

/// A symbol on one side: the file's position in the parsed list and the symbol's
/// position in that side's [`SideFacts::symbols`].
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct At {
    pub file: usize,
    pub symbol: usize,
}

/// One changed symbol: its old place (none when added), its new place (none when
/// removed) and its class. A moved symbol's two places are in different files, or in
/// the same file under a different qualified name.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SymbolChange {
    pub class: Class,
    pub old: Option<At>,
    pub new: Option<At>,
}

impl SymbolChange {
    /// Its complexity on both sides: None unless both places exist and both sides
    /// measured it (a callable with a body in a parsed file). A side that parsed with
    /// errors is marked in [`ComplexityDelta::lower_bound`].
    pub fn complexity(&self, sides: &[Sides]) -> Option<ComplexityDelta> {
        let side = |at: At, new: bool| {
            let s = &sides[at.file];
            let f = if new { s.1.as_ref() } else { s.0.as_ref() };
            f.map_or((0, false), |f| {
                (f.symbols[at.symbol].metrics, f.parse_errors)
            })
        };
        let (before, before_errors) = side(self.old?, false);
        let (after, after_errors) = side(self.new?, true);
        let mut d = ComplexityDelta::of(before, after)?;
        d.lower_bound = match (before_errors, after_errors) {
            (false, false) => None,
            (true, false) => Some(LowerBound::Before),
            (false, true) => Some(LowerBound::After),
            (true, true) => Some(LowerBound::Both),
        };
        Some(d)
    }
}

/// A cognitive rise of at least this much, ending at least at `RISE_FLOOR`, is a
/// [`ComplexityDelta::rise`]: judged by the delta, not the absolute value, so a function
/// that was already complex is not flagged for an edit that left it as it was.
pub const RISE_DELTA: u32 = 5;
pub const RISE_FLOOR: u32 = 15;

/// Which side's numbers of a [`ComplexityDelta`] are lower bounds: that side's file
/// parsed with errors, and a branch inside an error region is not counted.
#[derive(Debug, Clone, Copy, PartialEq, Eq, serde::Serialize)]
#[serde(rename_all = "lowercase")]
pub enum LowerBound {
    Before,
    After,
    Both,
}

/// A callable's complexity before and after a diff.
#[derive(Debug, Clone, Copy, PartialEq, Eq, serde::Serialize)]
pub struct ComplexityDelta {
    pub before: Metrics,
    pub after: Metrics,
    /// The side (`before`, `after` or `both`) whose numbers are lower bounds, not
    /// measurements.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lower_bound: Option<LowerBound>,
}

impl ComplexityDelta {
    /// The delta of two packed values, both exact; None unless both sides measured the
    /// callable.
    pub fn of(before: u32, after: u32) -> Option<ComplexityDelta> {
        Some(ComplexityDelta {
            before: Metrics::unpack(before)?,
            after: Metrics::unpack(after)?,
            lower_bound: None,
        })
    }

    /// The edit made it much harder to reason about: a flag for review, never a block.
    /// Never set when `before` is a lower bound, since the true `before` may be higher
    /// and the rise smaller; a lower-bound `after` can only understate a rise, so a rise
    /// it shows is real.
    pub fn rise(&self) -> bool {
        !matches!(
            self.lower_bound,
            Some(LowerBound::Before | LowerBound::Both)
        ) && self.after.cognitive >= self.before.cognitive + RISE_DELTA
            && self.after.cognitive >= RISE_FLOOR
    }
}

/// The class of a touched pair, or None when its lines did not change.
fn compare(old: &SideFacts, a: usize, new: &SideFacts, b: usize) -> Option<Class> {
    let (so, sn) = (&old.symbols[a], &new.symbols[b]);
    if !so.signature_hash.is_empty()
        && !sn.signature_hash.is_empty()
        && so.signature_hash != sn.signature_hash
    {
        return Some(Class::Signature);
    }
    let same_bytes = old.text[a] == new.text[b];
    match (old.body_hash(a), new.body_hash(b)) {
        (Some(x), Some(y)) if x == y => (!same_bytes).then_some(Class::Cosmetic),
        _ if same_bytes => None,
        _ => Some(Class::Body),
    }
}

/// The changed symbols of the parsed entries (`list` and `sides` in step), moves
/// matched across the whole diff.
pub fn classify(list: &[(&Entry, Lang)], sides: &[Sides]) -> Vec<SymbolChange> {
    let mut out = classify_unmoved(list, sides);
    match_moves(&mut out, sides);
    out
}

/// [`classify`] without matching moves: a removed or added symbol stays one. A reader
/// that classifies one file at a time (and drops its sides) matches the moves of the
/// whole diff afterwards with [`move_pairs`].
pub fn classify_unmoved(list: &[(&Entry, Lang)], sides: &[Sides]) -> Vec<SymbolChange> {
    let empty = SideFacts::default();
    let mut out = Vec::new();
    for (k, ((e, _), (old, new))) in list.iter().zip(sides).enumerate() {
        let (old, new) = (
            old.as_ref().unwrap_or(&empty),
            new.as_ref().unwrap_or(&empty),
        );
        let t_old = touched(&old.symbols, e, Hunk::old_lines);
        let t_new = touched(&new.symbols, e, Hunk::new_lines);
        let at = |symbol: usize| At { file: k, symbol };
        for p in pair(&old.symbols, &new.symbols) {
            let row = match p {
                (Some(a), Some(b)) if t_old.contains(&a) || t_new.contains(&b) => {
                    compare(old, a, new, b).map(|class| (class, Some(at(a)), Some(at(b))))
                }
                (Some(a), None) if t_old.contains(&a) => Some((Class::Removed, Some(at(a)), None)),
                (None, Some(b)) if t_new.contains(&b) => Some((Class::Added, None, Some(at(b)))),
                _ => None,
            };
            if let Some((class, old, new)) = row {
                out.push(SymbolChange { class, old, new });
            }
        }
    }
    out
}

/// A removed or added symbol, as move matching compares it: its two move keys, each
/// hashed to 64 bits so a reader that holds candidates across a whole diff holds 24
/// bytes a symbol (C-HUNKGROUND), not its kind, name and signature hash.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct MoveCandidate {
    /// Removed (else added).
    pub removed: bool,
    /// Its kind and body hash, when its side was parsed with its grammar.
    pub by_body: Option<u64>,
    /// Its kind, name and signature hash.
    pub by_name: u64,
}

impl MoveCandidate {
    /// The candidate of a removed (`at` on the old side) or added (new side) symbol.
    pub fn of(side: &SideFacts, symbol: usize, removed: bool) -> Option<MoveCandidate> {
        use std::hash::{Hash, Hasher};
        let s = side.symbols.get(symbol)?;
        // a fixed-key SipHash: the same in every process, and `str`'s Hash ends each
        // field, so ("ab", "c") and ("a", "bc") never share a key
        let key = |fields: &dyn Fn(&mut std::hash::DefaultHasher)| {
            let mut h = std::hash::DefaultHasher::new();
            fields(&mut h);
            h.finish()
        };
        let by_body = side.body_hash(symbol).map(|body| {
            key(&|h| {
                0u8.hash(h);
                s.kind.hash(h);
                body.hash(h);
            })
        });
        let by_name = key(&|h| {
            1u8.hash(h);
            s.kind.hash(h);
            s.name.hash(h);
            s.signature_hash.hash(h);
        });
        Some(MoveCandidate {
            removed,
            by_body,
            by_name,
        })
    }
}

/// The moves among `candidates` (removed and added symbols, in row order): each
/// (removed, added) pair matched uniquely, first by kind and body hash, then among the
/// rest by kind, name and signature hash (see the module doc). It holds 16 bytes a
/// candidate besides them.
pub fn move_pairs(candidates: &[MoveCandidate]) -> Vec<(usize, usize)> {
    let mut matched = vec![false; candidates.len()];
    let mut pairs = Vec::new();
    for pass in 0..2 {
        // (key, removed, row), sorted so each key's rows sit together, added first
        let mut keyed: Vec<(u64, bool, u32)> = candidates
            .iter()
            .enumerate()
            .filter(|(i, _)| !matched[*i])
            .filter_map(|(i, c)| {
                let key = match pass {
                    0 => c.by_body?,
                    _ => c.by_name,
                };
                Some((key, c.removed, u32::try_from(i).ok()?))
            })
            .collect();
        keyed.sort_unstable();
        for bucket in keyed.chunk_by(|a, b| a.0 == b.0) {
            if let [(_, false, a), (_, true, r)] = bucket {
                let (r, a) = (*r as usize, *a as usize);
                pairs.push((r, a));
                (matched[r], matched[a]) = (true, true);
            }
        }
    }
    pairs.sort_unstable();
    pairs
}

/// Turn uniquely matched removed/added pairs into moves (see the module doc).
fn match_moves(out: &mut Vec<SymbolChange>, sides: &[Sides]) {
    let side = |at: At, new: bool| {
        let s = &sides[at.file];
        if new { s.1.as_ref() } else { s.0.as_ref() }
    };
    // the removed and added rows, and each one's candidate
    let mut rows = Vec::new();
    let mut candidates = Vec::new();
    for (i, c) in out.iter().enumerate() {
        let (at, removed) = match (c.class, c.old, c.new) {
            (Class::Removed, Some(at), None) => (at, true),
            (Class::Added, None, Some(at)) => (at, false),
            _ => continue,
        };
        if let Some(m) = side(at, !removed).and_then(|f| MoveCandidate::of(f, at.symbol, removed)) {
            rows.push(i);
            candidates.push(m);
        }
    }
    let mut merged: BTreeSet<usize> = BTreeSet::new(); // removed rows folded into a move
    for (r, a) in move_pairs(&candidates) {
        let (r, a) = (rows[r], rows[a]);
        out[a].class = Class::Moved;
        out[a].old = out[r].old;
        merged.insert(r);
    }
    let mut i = 0;
    out.retain(|_| {
        i += 1;
        !merged.contains(&(i - 1))
    });
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sym(q: &str, kind: &str, lines: (u32, u32), sig: &str, exported: bool) -> SymbolFact {
        SymbolFact {
            name: q.rsplit('.').next().unwrap().to_string(),
            qualified_name: q.to_string(),
            kind: kind.to_string(),
            container: None,
            arity: None,
            start_byte: 0,
            end_byte: 0,
            start_line: lines.0,
            end_line: lines.1,
            name_line: lines.0,
            name_col: 0,
            signature_hash: sig.to_string(),
            exported,
            depth: 0,
            local: false,
            uid_suffix: String::new(),
            metrics: 0,
            test: 0,
        }
    }

    /// Side facts of hand-made symbols: body hashes given, texts distinct unless equal
    /// bodies say otherwise.
    fn side(symbols: Vec<SymbolFact>, body: &[u64], text: &[u64]) -> SideFacts {
        SideFacts {
            orig: (0..symbols.len() as u32).collect(),
            body: Some(body.to_vec()),
            text: text.to_vec(),
            symbols,
            ..Default::default()
        }
    }

    fn entry(rel: &str, change: Change, hunks: &[(u32, u32, u32, u32)]) -> Entry {
        Entry {
            rel: rel.into(),
            full: rel.into(),
            change,
            hunks: hunks
                .iter()
                .map(|h| Hunk {
                    old_start: h.0,
                    old_len: h.1,
                    new_start: h.2,
                    new_len: h.3,
                })
                .collect(),
            whole: false,
            binary: false,
        }
    }

    fn classes(list: &[(&Entry, Lang)], sides: &[Sides]) -> Vec<(String, &'static str)> {
        let mut got: Vec<(String, &'static str)> = classify(list, sides)
            .into_iter()
            .map(|c| {
                let (at, new) = match c.new {
                    Some(at) => (at, true),
                    None => (c.old.unwrap(), false),
                };
                let s = &sides[at.file];
                let f = if new { s.1.as_ref() } else { s.0.as_ref() };
                (
                    f.unwrap().symbols[at.symbol].qualified_name.clone(),
                    c.class.as_str(),
                )
            })
            .collect();
        got.sort();
        got
    }

    // editing a method lists the method, not its class; a signature change, a body
    // change, a removed and an added symbol each keep their class
    #[test]
    fn hunks_map_to_innermost_symbols_by_class() {
        let old = vec![
            sym("Widget", "Class", (1, 20), "", true),
            sym("Widget.render", "Method", (3, 8), "h1", true),
            sym("Widget.size", "Method", (10, 12), "s1", true),
            sym("gone", "Function", (22, 25), "g", true),
        ];
        let new = vec![
            sym("Widget", "Class", (1, 21), "", true),
            sym("Widget.render", "Method", (3, 9), "h2", true),
            sym("Widget.size", "Method", (11, 13), "s1", true),
            sym("fresh", "Function", (23, 24), "f", false),
        ];
        let e = entry(
            "a.ts",
            Change::Modified,
            &[(4, 1, 4, 2), (11, 1, 12, 1), (22, 4, 23, 2)],
        );
        let sides = vec![(
            Some(side(old, &[1, 2, 3, 4], &[1, 2, 3, 4])),
            Some(side(new, &[11, 12, 13, 14], &[11, 12, 13, 14])),
        )];
        assert_eq!(
            classes(&[(&e, Lang::TypeScript)], &sides),
            vec![
                ("Widget.render".into(), "signature"),
                ("Widget.size".into(), "body"),
                ("fresh".into(), "added"),
                ("gone".into(), "removed"),
            ]
        );
    }

    #[test]
    fn equal_body_hashes_are_cosmetic_and_equal_bytes_are_left_out() {
        let old = vec![
            sym("a", "Function", (1, 3), "x", true),
            sym("b", "Function", (5, 7), "y", true),
        ];
        let new = old.clone();
        let mut e = entry("a.ts", Change::Modified, &[]);
        e.whole = true; // every symbol is touched; b's bytes did not change
        let sides = vec![(
            Some(side(old, &[7, 8], &[1, 2])),
            Some(side(new, &[7, 8], &[3, 2])),
        )];
        assert_eq!(
            classes(&[(&e, Lang::TypeScript)], &sides),
            vec![("a".into(), "cosmetic")]
        );
    }

    #[test]
    fn an_untracked_or_whole_file_change_lists_every_symbol_as_added() {
        let new = vec![sym("a", "Function", (1, 2), "x", true)];
        let mut e = entry("a.ts", Change::Added, &[]);
        e.whole = true;
        let sides = vec![(None, Some(side(new, &[1], &[1])))];
        assert_eq!(
            classes(&[(&e, Lang::TypeScript)], &sides),
            vec![("a".into(), "added")]
        );
    }

    // overloads: the partner whose signature did not change keeps it, so one gaining a
    // parameter is one signature change, never a removal plus an addition
    #[test]
    fn overloads_pair_by_signature_then_arity_then_name() {
        let mut f_int = sym("C.f", "Method", (2, 2), "int", true);
        f_int.arity = Some(1);
        let mut f_str = sym("C.f", "Method", (3, 3), "str", true);
        f_str.arity = Some(1);
        let mut f_two = sym("C.f", "Method", (2, 2), "int,int", true);
        f_two.arity = Some(2);
        let old = [f_int, f_str.clone()];
        let new = [f_two, f_str];
        // f(int) (old 0) pairs with f(int, int) (new 0), f(String) with itself
        let mut got = pair(&old, &new);
        got.sort();
        assert_eq!(got, vec![(Some(0), Some(0)), (Some(1), Some(1))]);
    }

    fn moved_fixture(bodies_old: &[u64], bodies_new: &[u64]) -> Vec<Sides> {
        let olds = bodies_old
            .iter()
            .enumerate()
            .map(|(i, b)| {
                let s = sym("helper", "Function", (1, 3), "()", true);
                (Some(side(vec![s], &[*b], &[i as u64])), None)
            })
            .collect::<Vec<Sides>>();
        let news = bodies_new.iter().map(|b| {
            let s = sym("helper", "Function", (1, 3), "()", true);
            (None, Some(side(vec![s], &[*b], &[99])))
        });
        olds.into_iter().chain(news).collect()
    }

    #[test]
    fn a_removed_and_an_added_symbol_with_one_body_are_moved() {
        let old = entry("a.ts", Change::Deleted, &[(1, 3, 0, 0)]);
        let new = entry("b.ts", Change::Added, &[(0, 0, 1, 3)]);
        let sides = moved_fixture(&[5], &[5]);
        let got = classify(
            &[(&old, Lang::TypeScript), (&new, Lang::TypeScript)],
            &sides,
        );
        assert_eq!(
            got,
            vec![SymbolChange {
                class: Class::Moved,
                old: Some(At { file: 0, symbol: 0 }),
                new: Some(At { file: 1, symbol: 0 }),
            }]
        );
    }

    // two identical bodies removed and one added: no unique partner, so no move, and
    // the second pass (kind, name, signature) is just as ambiguous
    #[test]
    fn two_identical_moved_bodies_are_not_paired() {
        let a = entry("a.ts", Change::Deleted, &[(1, 3, 0, 0)]);
        let b = entry("b.ts", Change::Deleted, &[(1, 3, 0, 0)]);
        let c = entry("c.ts", Change::Added, &[(0, 0, 1, 3)]);
        let sides = moved_fixture(&[5, 5], &[5]);
        let list = [
            (&a, Lang::TypeScript),
            (&b, Lang::TypeScript),
            (&c, Lang::TypeScript),
        ];
        let got: Vec<&str> = classify(&list, &sides)
            .iter()
            .map(|c| c.class.as_str())
            .collect();
        assert_eq!(got, vec!["removed", "removed", "added"]);
    }

    // a body edited on the way is matched by kind, name and signature when that is unique
    #[test]
    fn a_moved_and_edited_symbol_matches_on_its_signature() {
        let old = entry("a.ts", Change::Deleted, &[(1, 3, 0, 0)]);
        let new = entry("b.ts", Change::Added, &[(0, 0, 1, 3)]);
        let sides = moved_fixture(&[5], &[6]);
        let got = classify(
            &[(&old, Lang::TypeScript), (&new, Lang::TypeScript)],
            &sides,
        );
        assert_eq!(got.len(), 1);
        assert_eq!(got[0].class, Class::Moved);
    }

    // ---- real parses: the classes of comment, layout, docstring and body edits ----

    fn parsed(lang: Lang, text: &str) -> SideFacts {
        let cfg = IndexConfig::default();
        facts_of(
            lang,
            Some(text.as_bytes().to_vec()),
            &cfg,
            Retain::default(),
        )
        .unwrap()
    }

    /// The classes of `old` → `new` for one file, every symbol touched.
    fn classes_of(lang: Lang, rel: &str, old: &str, new: &str) -> Vec<(String, &'static str)> {
        let mut e = entry(rel, Change::Modified, &[]);
        e.whole = true;
        let sides = vec![(Some(parsed(lang, old)), Some(parsed(lang, new)))];
        classes(&[(&e, lang)], &sides)
    }

    #[test]
    fn comment_and_reindent_edits_are_cosmetic_and_code_edits_are_body() {
        let ts = "export function greet(name: string): string {\n  // say hi\n  return 'hi ' + name;\n}\n";
        let comment = "export function greet(name: string): string {\n  // say hello\n  return 'hi ' + name;\n}\n";
        let jsdoc = "/** Greets. */\nexport function greet(name: string): string {\n  // say hi\n  return 'hi ' + name;\n}\n";
        let indent = "export function greet(name: string): string {\n    // say hi\n    return 'hi ' +\n        name;\n}\n";
        let body = "export function greet(name: string): string {\n  // say hi\n  return 'hey ' + name;\n}\n";
        let spaced = "export function greet(name: string): string {\n  // say hi\n  return 'hi  ' + name;\n}\n";
        let sig = "export function greet(name: string, loud: boolean): string {\n  // say hi\n  return 'hi ' + name;\n}\n";
        for (new, want) in [
            (comment, "cosmetic"),
            (jsdoc, "cosmetic"),
            (indent, "cosmetic"),
            (body, "body"),
            (spaced, "body"),
            (sig, "signature"),
        ] {
            assert_eq!(
                classes_of(Lang::TypeScript, "a.ts", ts, new),
                vec![("greet".into(), want)],
                "{new}"
            );
        }
        // nothing changed: left out
        assert!(classes_of(Lang::TypeScript, "a.ts", ts, ts).is_empty());
    }

    #[test]
    fn python_docstring_and_reindent_edits_are_cosmetic_but_a_dedent_or_doctest_is_not() {
        let py = "def area(w, h):\n    \"\"\"The area.\"\"\"\n    if w:\n        x = w * h\n        return x\n    return 0\n";
        let doc = "def area(w, h):\n    \"\"\"The area of a rectangle.\"\"\"\n    if w:\n        x = w * h\n        return x\n    return 0\n";
        let reindent = "def area(w, h):\n  \"\"\"The area.\"\"\"\n  if w:\n      x = w * h\n      return x\n  return 0\n";
        let comment = "def area(w, h):\n    \"\"\"The area.\"\"\"\n    if w:  # wide\n        x = w * h\n        return x\n    return 0\n";
        // the same tokens, but `return x` leaves the if block
        let dedent = "def area(w, h):\n    \"\"\"The area.\"\"\"\n    if w:\n        x = w * h\n    return x\n    return 0\n";
        for (new, want) in [
            (doc, "cosmetic"),
            (reindent, "cosmetic"),
            (comment, "cosmetic"),
            (dedent, "body"),
        ] {
            assert_eq!(
                classes_of(Lang::Python, "a.py", py, new),
                vec![("area".into(), want)],
                "{new}"
            );
        }
        // a docstring holding a doctest is code a test runner executes: still listed,
        // and as a body change
        let doctest = "def double(x):\n    \"\"\"Twice x.\n\n    >>> double(2)\n    4\n    \"\"\"\n    return x * 2\n";
        let doctest_edit = "def double(x):\n    \"\"\"Twice x.\n\n    >>> double(3)\n    6\n    \"\"\"\n    return x * 2\n";
        assert_eq!(
            classes_of(Lang::Python, "a.py", doctest, doctest_edit),
            vec![("double".into(), "body")]
        );
    }

    #[test]
    fn rust_doc_comments_and_doc_attributes_are_cosmetic_but_other_attributes_are_not() {
        let rs = "pub struct S;\nimpl S {\n    /// Twice.\n    pub fn twice(&self, x: u32) -> u32 {\n        x * 2\n    }\n}\n";
        let doc = "pub struct S;\nimpl S {\n    /// Twice x.\n    #[doc = \"more\"]\n    pub fn twice(&self, x: u32) -> u32 {\n        x * 2\n    }\n}\n";
        let attr = "pub struct S;\nimpl S {\n    /// Twice.\n    #[cfg(test)]\n    pub fn twice(&self, x: u32) -> u32 {\n        x * 2\n    }\n}\n";
        let class_of = |new: &str| {
            classes_of(Lang::Rust, "a.rs", rs, new)
                .into_iter()
                .find(|(n, _)| n.ends_with("twice"))
                .map(|(_, c)| c)
        };
        assert_eq!(class_of(doc), Some("cosmetic"));
        assert_eq!(class_of(attr), Some("body"));
    }

    #[test]
    fn java_overloads_where_one_gains_a_parameter_give_one_signature_change() {
        let old = "public class Calc {\n  public int add(int a) { return a; }\n  public int add(String s) { return s.length(); }\n}\n";
        let new = "public class Calc {\n  public int add(int a, int b) { return a + b; }\n  public int add(String s) { return s.length(); }\n}\n";
        let e = entry("Calc.java", Change::Modified, &[(2, 1, 2, 1)]);
        let sides = vec![(Some(parsed(Lang::Java, old)), Some(parsed(Lang::Java, new)))];
        assert_eq!(
            classes(&[(&e, Lang::Java)], &sides),
            vec![("Calc.add".into(), "signature")]
        );
    }

    #[test]
    fn retained_references_and_imports_are_opt_in() {
        let cfg = IndexConfig::default();
        let src = b"import { b } from './b';\nexport function a() { return b(); }\n".to_vec();
        let none = facts_of(Lang::TypeScript, Some(src.clone()), &cfg, Retain::default()).unwrap();
        assert!(none.refs.is_empty() && none.imports.is_empty() && none.names.is_empty());
        let all = facts_of(
            Lang::TypeScript,
            Some(src),
            &cfg,
            Retain {
                refs: true,
                imports: true,
                ..Retain::default()
            },
        )
        .unwrap();
        assert!(!all.refs.is_empty() && !all.names.is_empty());
        assert_eq!(all.imports.len(), 1);
        assert_eq!(all.orig.len(), all.symbols.len());
        let names = facts_of(
            Lang::TypeScript,
            Some(b"export function a() { return b(); }\n".to_vec()),
            &cfg,
            Retain {
                names: true,
                ..Retain::default()
            },
        )
        .unwrap();
        assert!(names.refs.is_empty() && names.names.iter().any(|n| n == "b"));
        let uses = facts_of(
            Lang::TypeScript,
            Some(b"export function a() { return b() + c.b(); }\n".to_vec()),
            &cfg,
            Retain {
                uses: true,
                ..Retain::default()
            },
        )
        .unwrap();
        assert!(uses.refs.is_empty() && names.uses.is_empty());
        let name = |n: &str| uses.names.iter().position(|x| x == n).unwrap() as u32;
        assert!(uses.uses.contains(&(name("b"), None)), "{:?}", uses.uses);
        assert!(
            uses.uses.contains(&(name("b"), Some(name("c")))),
            "{:?}",
            uses.uses
        );
    }

    // both sides of every parsed file are held at once: each keeps only what its reader
    // asked for
    #[test]
    fn parse_sides_retains_each_side_as_asked() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().canonicalize().unwrap();
        let git = |args: &[&str]| {
            let st = std::process::Command::new("git")
                .current_dir(&root)
                .args(args)
                .status()
                .unwrap();
            assert!(st.success(), "git {args:?}");
        };
        git(&["init", "-q"]);
        git(&["config", "user.email", "t@t"]);
        git(&["config", "user.name", "t"]);
        let a = root.join("a.ts");
        std::fs::write(
            &a,
            "import { x } from './x';\nexport function f() { return x; }\n",
        )
        .unwrap();
        git(&["add", "-A"]);
        git(&["commit", "-qm", "c"]);
        std::fs::write(
            &a,
            "import { x } from './x';\nimport { y } from './y';\nexport function f() { return x + y; }\n",
        )
        .unwrap();
        let r = gitdiff::resolve(&root, gitdiff::Scope::All, None, None).unwrap();
        let listing = entries(&root, &r, "").unwrap();
        let list: Vec<(&Entry, Lang)> = listing
            .entries
            .iter()
            .map(|e| (e, Lang::TypeScript))
            .collect();
        assert_eq!(list.len(), 1);
        let keep = Retain {
            imports: true,
            uses: true,
            ..Retain::default()
        };
        let cfg = IndexConfig::default();
        let sides = parse_sides(&root, &r, &list, &cfg, (Retain::default(), keep)).unwrap();
        let (old, new) = (sides[0].0.as_ref().unwrap(), sides[0].1.as_ref().unwrap());
        assert_eq!(old.symbols.len(), 1);
        assert!(old.imports.is_empty() && old.names.is_empty() && old.uses.is_empty());
        assert_eq!(new.imports.len(), 2);
        assert!(new.names.iter().any(|n| n == "y") && !new.uses.is_empty());
    }

    // a directive comment is read by the compiler or a checker: editing one is a body
    // change, while a plain comment beside it stays cosmetic
    #[test]
    fn directive_comment_edits_are_body_changes() {
        let go = "package p\n\n//go:embed a.json\nvar data string\n\n// Run runs.\n//go:noinline\nfunc Run() int {\n\treturn 1\n}\n";
        let embed = go.replace("a.json", "b.json");
        let inline = go.replace("//go:noinline", "//go:nosplit");
        let doc = go.replace("Run runs.", "Run runs once.");
        let class_of = |new: &str, name: &str| {
            classes_of(Lang::Go, "p.go", go, new)
                .into_iter()
                .find(|(n, _)| n == name)
                .map(|(_, c)| c)
        };
        assert_eq!(class_of(&embed, "data"), Some("body"));
        assert_eq!(class_of(&inline, "Run"), Some("body"));
        assert_eq!(class_of(&doc, "Run"), Some("cosmetic"));
        let ts = "export function f(): number {\n  // @ts-ignore\n  return g();\n}\n";
        let pragma = ts.replace("@ts-ignore", "@ts-expect-error");
        let plain = ts.replace("@ts-ignore", "ignore");
        assert_eq!(
            classes_of(Lang::TypeScript, "a.ts", ts, &pragma),
            vec![("f".into(), "body")]
        );
        assert_eq!(
            classes_of(Lang::TypeScript, "a.ts", ts, &plain),
            vec![("f".into(), "body")]
        );
        let py = "def f(x):\n    y = g(x)  # type: int\n    return y\n";
        let typed = py.replace("# type: int", "# type: str");
        let note = "def f(x):\n    y = g(x)  # the value\n    return y\n";
        let note2 = "def f(x):\n    y = g(x)  # the result\n    return y\n";
        assert_eq!(
            classes_of(Lang::Python, "a.py", py, &typed),
            vec![("f".into(), "body")]
        );
        assert_eq!(
            classes_of(Lang::Python, "a.py", note, note2),
            vec![("f".into(), "cosmetic")]
        );
    }

    // ---- complexity (H-COMPLEX) ----

    /// The complexity deltas of `old` → `new` for one file, every symbol touched.
    fn deltas_of(
        lang: Lang,
        rel: &str,
        old: &str,
        new: &str,
    ) -> Vec<(String, Option<ComplexityDelta>)> {
        let mut e = entry(rel, Change::Modified, &[]);
        e.whole = true;
        let sides = vec![(Some(parsed(lang, old)), Some(parsed(lang, new)))];
        classify(&[(&e, lang)], &sides)
            .into_iter()
            .map(|c| {
                let at = c.new.or(c.old).unwrap();
                let s = &sides[at.file];
                let f = if c.new.is_some() { &s.1 } else { &s.0 };
                let name = f.as_ref().unwrap().symbols[at.symbol]
                    .qualified_name
                    .clone();
                (name, c.complexity(&sides))
            })
            .collect()
    }

    // the golden: a body edit that wraps the return in two nested ifs
    #[test]
    fn two_nested_ifs_carry_their_complexity_on_both_sides() {
        let flat = "package p\n\nfunc f(a, b bool) int {\n\treturn 0\n}\n";
        let nested = "package p\n\nfunc f(a, b bool) int {\n\tif a {\n\t\tif b {\n\t\t\treturn 2\n\t\t}\n\t\treturn 1\n\t}\n\treturn 0\n}\n";
        let m = |cyclomatic, cognitive, max_nesting| Metrics {
            cyclomatic,
            cognitive,
            max_nesting,
        };
        let got = deltas_of(Lang::Go, "p.go", flat, nested);
        let want = ComplexityDelta {
            before: m(1, 0, 0),
            after: m(3, 3, 2),
            lower_bound: None,
        };
        assert_eq!(got, vec![("f".into(), Some(want))]);
        // a rise of 3 to 3 is no rise: under both the delta and the floor
        assert!(!want.rise());
        // added and removed symbols have one side only
        let none = deltas_of(Lang::Go, "p.go", "package p\n", nested);
        assert_eq!(none, vec![("f".into(), None)]);
    }

    #[test]
    fn a_rise_needs_both_the_delta_and_the_floor() {
        let m = |cognitive| Metrics {
            cyclomatic: 1,
            cognitive,
            max_nesting: 0,
        };
        let d = |a, b| ComplexityDelta {
            before: m(a),
            after: m(b),
            lower_bound: None,
        };
        assert!(d(10, 15).rise());
        assert!(d(0, 20).rise());
        assert!(!d(11, 15).rise(), "a delta of 4");
        assert!(!d(5, 14).rise(), "under the floor");
        assert!(!d(30, 20).rise(), "a fall");
        // an unmeasured side gives no delta
        assert_eq!(ComplexityDelta::of(0, m(3).pack()), None);
        assert_eq!(ComplexityDelta::of(m(3).pack(), 0), None);
    }

    /// One file whose callable `f` has `before` and `after` cognitive complexity, each
    /// side parsed with errors or not.
    fn errored_delta(before: (u32, bool), after: (u32, bool)) -> Option<ComplexityDelta> {
        let one = |(cognitive, parse_errors): (u32, bool), body: u64| {
            let mut f = sym("f", "function", (1, 9), "s", false);
            f.metrics = Metrics {
                cyclomatic: 1,
                cognitive,
                max_nesting: 0,
            }
            .pack();
            SideFacts {
                parse_errors,
                ..side(vec![f], &[body], &[body])
            }
        };
        let sides = vec![(Some(one(before, 1)), Some(one(after, 2)))];
        let c = SymbolChange {
            class: Class::Body,
            old: Some(At { file: 0, symbol: 0 }),
            new: Some(At { file: 0, symbol: 0 }),
        };
        c.complexity(&sides)
    }

    // An old side that parsed with errors under-counts `before`, so the delta is
    // inflated: it is marked, and it is no rise.
    #[test]
    fn a_before_that_parsed_with_errors_is_a_lower_bound_and_no_rise() {
        let d = errored_delta((2, true), (20, false)).unwrap();
        assert_eq!(d.lower_bound, Some(LowerBound::Before));
        assert!(!d.rise(), "{d:?}");
        let d = errored_delta((2, true), (20, true)).unwrap();
        assert_eq!(d.lower_bound, Some(LowerBound::Both));
        assert!(!d.rise(), "{d:?}");
        // a lower-bound after can only understate a rise: one it shows is real
        let d = errored_delta((2, false), (20, true)).unwrap();
        assert_eq!(d.lower_bound, Some(LowerBound::After));
        assert!(d.rise(), "{d:?}");
        let d = errored_delta((2, false), (20, false)).unwrap();
        assert_eq!(d.lower_bound, None);
        assert!(d.rise(), "{d:?}");
        let json = serde_json::to_value(errored_delta((2, true), (3, false)).unwrap()).unwrap();
        assert_eq!(json["lower_bound"], "before", "{json}");
        let json = serde_json::to_value(errored_delta((2, false), (3, false)).unwrap()).unwrap();
        assert!(json.get("lower_bound").is_none(), "{json}");
    }

    // The same through real parses: a broken old side the edit fixes.
    #[test]
    fn a_real_old_side_with_a_syntax_error_marks_before_as_a_lower_bound() {
        let broken =
            "package p\n\nfunc f(a, b bool) int {\n\tif a {\n\t\treturn ) 1\n\t}\n\treturn 0\n}\n";
        let fixed =
            "package p\n\nfunc f(a, b bool) int {\n\tif a {\n\t\treturn 1\n\t}\n\treturn 0\n}\n";
        assert!(parsed(Lang::Go, broken).parse_errors);
        assert!(!parsed(Lang::Go, fixed).parse_errors);
        let got = deltas_of(Lang::Go, "p.go", broken, fixed);
        assert_eq!(got.len(), 1, "{got:?}");
        let d = got[0].1.expect("both sides measured f");
        assert_eq!(d.lower_bound, Some(LowerBound::Before), "{d:?}");
        let got = deltas_of(Lang::Go, "p.go", fixed, broken);
        let d = got[0].1.expect("both sides measured f");
        assert_eq!(d.lower_bound, Some(LowerBound::After), "{d:?}");
    }
}
