//! Streaming per-file fact extraction. Each language's pack (`lang::PACKS`) chooses the
//! extractor: the hand-written walker below for Go, Rust, TypeScript/TSX and
//! JavaScript/JSX, the tag-query engine (`lang::tags`) for the other grammar packs, and
//! the precompiled lexical fallback (`lexical`) for files no grammar parses.
//!
//! One file is parsed, walked once with a cursor, and its tree dropped before the next
//! file is read. The walk records:
//! - symbols with their full container path (`Outer.Inner.method`), byte and line
//!   ranges, arity and a signature hash;
//! - references: every identifier occurrence that is not a declaration name. Comments
//!   and string literals contain no identifier nodes, so they never produce references
//!   (the legacy lexical builder took every word of the file, including both);
//! - imports and re-exports;
//! - function-aligned chunks.

use std::borrow::Cow;
use std::collections::{HashMap, HashSet};

use sha2::{Digest, Sha256};
use tree_sitter::{Node, Parser, TreeCursor};

pub use super::lang::Lang;
use super::lang::{Extractor, tags};

use super::chunks;
use super::facts::{FileFacts, ImportFact, RefFact, SymbolFact, flow, ref_kind};
use super::lexical;
use super::metrics::Breakdown;
use super::testkind::{self, TestClass};
use super::uid;

mod hazards;
pub(crate) mod segment;

/// Symbols kept per file (same bound as the legacy extractor); more sets
/// `symbols_truncated`.
pub const MAX_SYMBOLS_PER_FILE: usize = crate::treesitter::MAX_SYMBOLS_PER_FILE;
/// References kept per file; a generated file past this is marked truncated. Only
/// lexically extracted files (above the parse bounds) come near it: 200,000 references
/// from a 1 MB single-line file peaked at 26.0 MiB, 100,000 at 22.9 MiB.
pub const MAX_REFS_PER_FILE: usize = 100_000;

/// Bump when extraction output changes for the same bytes. Part of the analyzer version.
///
/// 8 (G-UNTYPED, one above main's 7): Python and Java emit BIND refs for loop,
/// comprehension, `with`/`except` `as`, walrus, lambda, catch, resource and pattern
/// variables, and a binding scoped to one expression or block carries the
/// [`crate::index::facts::SCOPED_BIND`] qualifier prefix. The stored fact rows change;
/// the schema, the fact codec and the CSR layout do not (a qualifier is still a
/// string), so `SCHEMA_VERSION`, `CODEC_VERSION` and CSR `FORMAT_VERSION` stay.
///
/// 9 (H-COMPLEX, one above main's 8): per-callable complexity (`SymbolFact::metrics`).
///
/// 10 (C-TESTKIND, one above main's 9): symbols carry their declaration's test class.
///
/// 11 (G-PLACE, one above main's 10): Rust paths inside inline modules are spelled from
/// the file's module (`super::x` two modules deep is `self::a::x`), a module-`self`
/// qualifier is stored as [`RUST_SELF_MODULE`], and a file-level `#[path = "x.rs"] mod`
/// keeps its file as the import row's name. The stored fact rows change; the schema,
/// codec and CSR layout do not.
///
/// 12 (G-PYIMPORT, one above main's 11): a Python import inside a function body is
/// stored with kind `import_local` (`wildcard_local`), and one under
/// `if TYPE_CHECKING:` with `import_type_checking` (`wildcard_type_checking`;
/// [`crate::index::deadguard`]). A Python file past the parse bounds is read lexically,
/// and its indented imports are stored `import_indented`. The kind is still a string:
/// the schema, codec and CSR layout do not change.
///
/// 13 (G-SEGPARSE, one above main's 12): grammar files past `max_parse_bytes` and within
/// `max_segmented_bytes` (0, off, unless an operator sets it) are parsed in windows of
/// top-level units instead of extracted lexically, with the `segmented` and
/// `partial_lexical` file flags (and the fact codec's matching bits, `CODEC_VERSION` 6).
pub const EXTRACTOR_REVISION: u32 = 13;

/// Longest container prefix spelled out in a qualified name. A deeper prefix is replaced
/// by `~<hash of the prefix>`, so qualified names, UIDs and scope frames stay bounded
/// whatever the nesting depth (a file of 4,600 nested functions otherwise needs
/// quadratic memory: measured 167 MiB peak for one 64 KB file).
pub const MAX_QUALIFIED_BYTES: usize = 256;

/// Syntax-tree depth past which leading doc comments are not looked up (each lookup
/// walks the tree from the root: quadratic time on a deeply nested file).
pub(crate) const MAX_DOC_DEPTH: usize = 256;

/// Grammar identities for the analyzer version (a grammar bump, or a pack compiled in or
/// out, changes facts).
pub fn grammar_versions() -> String {
    format!(
        "ts-abi-{};{};extractor-{EXTRACTOR_REVISION};lexical-{}",
        tree_sitter::LANGUAGE_VERSION,
        super::lang::grammar_ids(),
        lexical::LEXICAL_REVISION
    )
}

/// Files larger than this are not given to tree-sitter whole: a parse tree costs about
/// 30 bytes per source byte (measured: 4.5 MiB of footprint for one 95 KB TypeScript
/// file), so the largest parsed file sets the worker's peak. At 64 KiB the cline fixture
/// builds at 22.7-24.9 MiB peak RSS; at 128 KiB it measured 24.5-25.8 MiB. Larger files
/// get the lexical extractor, reported as the `bound_exceeded` coverage count and the
/// `lexical_fallback` loss, unless an operator turns segmentation on: then files up to
/// `max_segmented_bytes` ([`MAX_SEGMENTED_BYTES`]) are parsed in windows of top-level
/// units ([`segment`]).
pub const DEFAULT_MAX_PARSE_BYTES: usize = 64 << 10;

/// The largest grammar file parsed in windows (G-SEGPARSE) when an operator turns
/// segmentation on (`XMUSTARD_INDEX_MAX_SEGMENTED_BYTES` or `index build
/// --max-segmented-bytes`): the parse peak is one window's tree, but the file's facts are
/// held whole, up to `MAX_REFS_PER_FILE` references. The syntax check, which runs in the
/// resident worker, never windows a larger file whatever the setting.
pub const MAX_SEGMENTED_BYTES: usize = 512 << 10;

/// Segmentation is off by default (lead ruling 12, 2026-12-18): no setting of the bound
/// or of the window size keeps the heavy slot's 25 MiB RSS line with margin on files
/// dense in references. Measured on Linux, release, twelve 512 KiB files at
/// `MAX_REFS_PER_FILE` (`tests/index_build.rs`): extracted lexically 21.7-22.2 MiB RSS,
/// in windows 25.7-26.2 (dirty +0.9-1.2 MiB; the rest is the grammars' clean,
/// file-backed code and tables, about +2.8 MiB at the peak); with the bound at 384 KiB
/// 24.7-26.8, at 256 KiB 24.7-25.6; windows of 3,000 tokens 24.6-25.6. Turned on, files
/// dense in tokens hold the line (the 5,000-file build with twenty 512 KiB files: 21.6-
/// 22.2 MiB) and those dense in references do not.
pub const DEFAULT_MAX_SEGMENTED_BYTES: usize = 0;

/// The size bounds of extraction: past `max_parse_bytes` a grammar file is parsed in
/// windows, past `max_segmented_bytes` it is extracted lexically.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
#[non_exhaustive]
pub struct ParseBounds {
    pub max_parse_bytes: usize,
    pub max_segmented_bytes: usize,
}

impl Default for ParseBounds {
    fn default() -> Self {
        ParseBounds {
            max_parse_bytes: DEFAULT_MAX_PARSE_BYTES,
            max_segmented_bytes: DEFAULT_MAX_SEGMENTED_BYTES,
        }
    }
}

impl ParseBounds {
    pub fn new(max_parse_bytes: usize, max_segmented_bytes: usize) -> Self {
        ParseBounds {
            max_parse_bytes,
            max_segmented_bytes,
        }
    }

    /// The default parse bound with segmentation on up to [`MAX_SEGMENTED_BYTES`]: what
    /// an operator's `XMUSTARD_INDEX_MAX_SEGMENTED_BYTES=524288` sets.
    pub fn segmented() -> Self {
        ParseBounds {
            max_parse_bytes: DEFAULT_MAX_PARSE_BYTES,
            max_segmented_bytes: MAX_SEGMENTED_BYTES,
        }
    }

    /// `max_parse_bytes` with the default segmented bound.
    pub fn with_parse_bytes(max_parse_bytes: usize) -> Self {
        ParseBounds {
            max_parse_bytes,
            ..ParseBounds::default()
        }
    }

    /// Whether a grammar file of `len` bytes past `max_parse_bytes` is parsed in windows.
    fn segments(&self, lang: Lang, len: usize) -> bool {
        lang.has_grammar() && len > self.max_parse_bytes && len <= self.max_segmented_bytes
    }

    /// The fact-cache mode of a file parsed in windows: `seg<max_parse_bytes>`. The
    /// windows, and so the facts, depend on `max_parse_bytes` (the window cap, the room
    /// left beside the prelude, the largest unit parsed alone), so facts made under one
    /// bound are never served under another.
    pub fn seg_mode(&self) -> String {
        format!("seg{}", self.max_parse_bytes)
    }
}

/// Nesting past which a grammar file is extracted lexically: brackets, `<` left open
/// in one statement (generic arguments, or comparisons that tree-sitter keeps
/// ambiguous), and runs of prefix-operator characters (`- ! ~ & * ^ + | <`). Tree-sitter's
/// parse stack and tree grow with nesting depth (measured on 64 KB files: 4,600 nested
/// functions 24 MiB, 64,000 `-` 53.9 MiB, 32,000 `a<` 68.1 MiB), while real code stays far
/// below this; deeper files are reported as `lexical_fallback` and `nesting_truncated`.
pub const MAX_PARSE_NESTING: usize = 256;

/// Tokens (an upper bound: operators count per character, literal and comment words
/// count too) past which a grammar file is extracted lexically, reported as
/// `lexical_fallback`. Tree memory grows with tokens whatever the shape: 32,000 `a;`
/// statements in 64 KB peaked at 26.2 MiB. Among 11,687 real Go, Rust, TS and JS files up
/// to 64 KB (cline, pi-mono, gitnexus, OpenHands, letta-code and this repository) the
/// densest has 19,508; the most expensive shapes the nesting guards admit peak at
/// 23-24 MiB at this bound in an otherwise empty repository.
pub const MAX_PARSE_TOKENS: usize = 24_000;

/// Why tree-sitter does not get a file, if it does not.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum ParseLimit {
    NoGrammar,
    /// Above `max_parse_bytes`.
    Size,
    Tokens,
    Nesting,
}

/// Why `lang` text of these bytes is extracted lexically; None when tree-sitter parses it.
fn parse_refusal(lang: Lang, bytes: &[u8], max_parse_bytes: usize) -> Option<ParseLimit> {
    match (lang.has_grammar(), bytes.len() <= max_parse_bytes) {
        (false, _) => Some(ParseLimit::NoGrammar),
        (true, false) => Some(ParseLimit::Size),
        (true, true) => parse_limit(bytes),
    }
}

/// Whether tree-sitter may parse `lang` text of these bytes whole under `max_parse_bytes`
/// and the parse guards.
pub fn within_bounds(lang: Lang, bytes: &[u8], max_parse_bytes: usize) -> bool {
    parse_refusal(lang, bytes, max_parse_bytes).is_none()
}

/// Whether tree-sitter may parse `lang` text of these bytes under the default bounds:
/// the legacy repo-map path (`treesitter`) shares the index's parse refusal, so neither
/// path parses a file past `DEFAULT_MAX_PARSE_BYTES`, `MAX_PARSE_TOKENS` or
/// `MAX_PARSE_NESTING`.
pub fn within_parse_bounds(lang: Lang, bytes: &[u8]) -> bool {
    parse_refusal(lang, bytes, DEFAULT_MAX_PARSE_BYTES).is_none()
}

/// One pass over `bytes` for the parse guards (`MAX_PARSE_TOKENS`, `MAX_PARSE_NESTING`);
/// stops at the first bound crossed.
fn parse_limit(bytes: &[u8]) -> Option<ParseLimit> {
    scan_limit(bytes, MAX_PARSE_TOKENS).err()
}

/// The tokens of `bytes` as the parse guards count them, or the first guard crossed
/// (`max_tokens`, `MAX_PARSE_NESTING`). Counts add up over text split at line starts.
pub(crate) fn scan_limit(bytes: &[u8], max_tokens: usize) -> Result<usize, ParseLimit> {
    let word = |c: u8| c.is_ascii_alphanumeric() || c == b'_' || c == b'$';
    let (mut tokens, mut depth, mut run) = (0usize, 0usize, 0usize);
    // `<` left open per bracket level (the stack is as deep as the brackets, so bounded)
    let mut angles: Vec<usize> = vec![0];
    let n = bytes.len();
    let mut i = 0;
    while i < n {
        let c = bytes[i];
        if c.is_ascii_whitespace() {
            i += 1;
            continue;
        }
        tokens += 1;
        if tokens > max_tokens {
            return Err(ParseLimit::Tokens);
        }
        if word(c) {
            while i < n && word(bytes[i]) {
                i += 1;
            }
            run = 0;
            continue;
        }
        if c >= 0x80 {
            // one token per character
            i += 1;
            while i < n && (0x80..0xc0).contains(&bytes[i]) {
                i += 1;
            }
            run = 0;
            continue;
        }
        let prev = if i > 0 { bytes[i - 1] } else { 0 };
        let next = bytes.get(i + 1).copied().unwrap_or(0);
        let open = angles.last_mut().expect("the root level is never popped");
        match c {
            b'{' | b'(' | b'[' => {
                depth += 1;
                if depth > MAX_PARSE_NESTING {
                    return Err(ParseLimit::Nesting);
                }
                angles.push(0);
                run = 0;
            }
            b'}' | b')' | b']' => {
                depth = depth.saturating_sub(1);
                if angles.len() > 1 {
                    angles.pop();
                }
                if c == b'}' {
                    *angles.last_mut().expect("root level") = 0;
                }
                run = 0;
            }
            b';' => {
                *open = 0;
                run = 0;
            }
            b'>' => {
                if !matches!(prev, b'=' | b'-') && next != b'=' {
                    *open = open.saturating_sub(1);
                }
                run = 0;
            }
            b'<' | b'-' | b'+' | b'!' | b'~' | b'&' | b'*' | b'^' | b'|' => {
                if c == b'<' && !matches!(next, b'=' | b'<' | b'-') && prev != b'<' {
                    *open += 1;
                    if *open > MAX_PARSE_NESTING {
                        return Err(ParseLimit::Nesting);
                    }
                }
                run += 1;
                if run > MAX_PARSE_NESTING {
                    return Err(ParseLimit::Nesting);
                }
            }
            _ => run = 0,
        }
        i += 1;
    }
    Ok(tokens)
}

/// Extract the facts of one file under `max_parse_bytes` and the default segmented bound
/// (see [`extract_with_bounds`]).
pub fn extract(lang: Lang, text: &str, invalid_utf8: bool, max_parse_bytes: usize) -> FileFacts {
    extract_with_bounds(
        lang,
        text,
        invalid_utf8,
        ParseBounds::with_parse_bytes(max_parse_bytes),
    )
}

/// Extract the facts of one file. `text` is the decoded source (lossy when
/// `invalid_utf8`). Grammar files within `max_parse_bytes`, `MAX_PARSE_TOKENS` and
/// `MAX_PARSE_NESTING` are parsed with tree-sitter; larger ones within
/// `max_segmented_bytes` are parsed in windows ([`segment`]); the rest use the lexical
/// extractor.
pub fn extract_with_bounds(
    lang: Lang,
    text: &str,
    invalid_utf8: bool,
    bounds: ParseBounds,
) -> FileFacts {
    extract_impl(lang, text, invalid_utf8, bounds, Extras::INDEX).0
}

/// What an extraction computes beyond the symbols, references and imports.
#[derive(Debug, Clone, Copy)]
struct Extras {
    /// Each symbol's body hash ([`body_hashes`]), from the same parse tree (from the
    /// windows that declare them, for a file parsed in windows).
    body_hashes: bool,
    /// The complexity metrics (`SymbolFact::metrics`), the chunk plan and the
    /// references, which the index stores; a reader of symbols and signatures alone
    /// leaves them out.
    index_facts: bool,
}

impl Extras {
    const INDEX: Extras = Extras {
        body_hashes: false,
        index_facts: true,
    };
}

/// [`extract_with_bounds`], with the `extras` asked for: the body hashes of its symbols
/// (None when the file, or any window of a file parsed in windows, was extracted
/// lexically), and without the references, metrics and chunks unless asked.
fn extract_impl(
    lang: Lang,
    text: &str,
    invalid_utf8: bool,
    bounds: ParseBounds,
    extras: Extras,
) -> (FileFacts, Option<Vec<u64>>) {
    let refusal = parse_refusal(lang, text.as_bytes(), bounds.max_parse_bytes);
    let (mut facts, hashes) = match refusal {
        None => match extract_tree_sitter_with(lang, text, None, extras) {
            Some((facts, _, hashes)) => (facts, hashes),
            None => (lexical::extract(lang, text), None),
        },
        Some(ParseLimit::Size) if bounds.segments(lang, text.len()) => {
            match segment::extract(lang, text, bounds.max_parse_bytes, None) {
                Some(seg) => {
                    let mut facts = seg.facts;
                    // the windows are extracted with the index's facts; a reader of
                    // symbols alone gets them as a whole-file parse leaves them
                    if !extras.index_facts {
                        facts.refs = Vec::new();
                        for s in facts.symbols.iter_mut() {
                            s.metrics = 0;
                        }
                    }
                    (facts, None)
                }
                None => (lexical::extract(lang, text), None),
            }
        }
        Some(_) => (lexical::extract(lang, text), None),
    };
    facts.lexical_fallback = lang.has_grammar() && facts.engine != "tree_sitter";
    facts.nesting_truncated |= refusal == Some(ParseLimit::Nesting);
    facts.invalid_utf8 = invalid_utf8;
    uid::assign_suffixes(&mut facts.symbols);
    let starts = chunks::line_starts(text.as_bytes());
    facts.line_count = chunks::line_count(&starts);
    if extras.index_facts {
        facts.chunks = chunks::plan_chunks(&facts.symbols, text.as_bytes(), &starts);
    }
    // a file parsed in windows is hashed window by window, never parsed whole; one with
    // a lexical window has no hash for that window's symbols, so none at all
    let hashes = match (extras.body_hashes, facts.segmented) {
        (_, false) => hashes,
        (false, true) => None,
        (true, true) if facts.partial_lexical => None,
        (true, true) => segment::body_hashes(lang, text, &facts.symbols, bounds.max_parse_bytes),
    };
    let hashes = hashes.filter(|_| facts.engine == "tree_sitter");
    (facts, hashes)
}

/// Which extractor `extract` uses for this (decoded) text: part of the fact-cache key,
/// so a change of the bounds never serves facts made another way. In windows:
/// [`ParseBounds::seg_mode`], which names the bound the windows depend on.
pub fn extraction_mode(lang: Lang, text: &[u8], bounds: ParseBounds) -> Cow<'static, str> {
    match parse_refusal(lang, text, bounds.max_parse_bytes) {
        None => Cow::Borrowed("ts"),
        Some(ParseLimit::Size) if bounds.segments(lang, text.len()) => {
            Cow::Owned(bounds.seg_mode())
        }
        Some(_) => Cow::Borrowed("lex"),
    }
}

/// The facts of a whole-file parse whatever the file's size, tokens and nesting, with
/// UID suffixes and chunks: the oracle segmented parsing is tested against. Its memory
/// is unbounded; the index never calls it.
#[doc(hidden)]
pub fn oracle_whole_file(lang: Lang, text: &str) -> Option<FileFacts> {
    let (mut facts, ..) = extract_tree_sitter_with(lang, text, None, Extras::INDEX)?;
    uid::assign_suffixes(&mut facts.symbols);
    let starts = chunks::line_starts(text.as_bytes());
    facts.line_count = chunks::line_count(&starts);
    facts.chunks = chunks::plan_chunks(&facts.symbols, text.as_bytes(), &starts);
    Some(facts)
}

/// The tree-sitter facts, the complexity breakdown of the callable declared at `want`
/// (a byte range) when one is asked for, and with `extras.body_hashes` the symbols' body
/// hashes ([`body_hashes`]) from the same tree, so the changeset parses each side once.
/// Without `extras.index_facts` no complexity is measured (and none is broken down) and
/// no reference is kept.
fn extract_tree_sitter_with(
    lang: Lang,
    text: &str,
    want: Option<(u32, u32)>,
    extras: Extras,
) -> Option<(FileFacts, Option<Breakdown>, Option<Vec<u64>>)> {
    let (body, index_facts) = (extras.body_hashes, extras.index_facts);
    match lang.pack().extractor {
        Extractor::Walker => walk_file(lang, text, want, body, index_facts),
        Extractor::Tags => tags::extract_with(lang, text, want, body, index_facts),
    }
}

/// [`complexity_breakdown_with`] under the default parse bounds.
pub fn complexity_breakdown(
    lang: Lang,
    text: &str,
    start: u32,
    end: u32,
) -> Result<Breakdown, &'static str> {
    complexity_breakdown_with(lang, text, start, end, ParseBounds::default())
}

/// Re-extract `text` and return the complexity breakdown of the callable whose
/// declaration spans `start..end` (`explain symbol=`, H-COMPLEX), or why there is none:
/// the language has no grammar in this build, the text is past `bounds` (a file in the
/// segmented range is read in the windows the index used under the same bounds: past
/// them when it cannot be), the window holding the callable was extracted lexically, it
/// did not parse, or the range declares no callable with a body.
pub fn complexity_breakdown_with(
    lang: Lang,
    text: &str,
    start: u32,
    end: u32,
    bounds: ParseBounds,
) -> Result<Breakdown, &'static str> {
    let [
        no_grammar,
        past_bounds,
        no_parse,
        no_callable,
        lexical_window,
    ] = BREAKDOWN_UNAVAILABLE;
    match parse_refusal(lang, text.as_bytes(), bounds.max_parse_bytes) {
        None => {}
        Some(ParseLimit::NoGrammar) => return Err(no_grammar),
        Some(ParseLimit::Size) if bounds.segments(lang, text.len()) => {
            // a file that cannot be read in windows is extracted lexically whole: past
            // the bounds, as for any larger file
            let seg = segment::extract(lang, text, bounds.max_parse_bytes, Some((start, end)))
                .ok_or(past_bounds)?;
            return seg.breakdown.ok_or(match seg.want_lexical {
                true => lexical_window,
                false => no_callable,
            });
        }
        Some(_) => return Err(past_bounds),
    }
    extract_tree_sitter_with(lang, text, Some((start, end)), Extras::INDEX)
        .ok_or(no_parse)?
        .1
        .ok_or(no_callable)
}

/// Every reason [`complexity_breakdown`] gives for having none.
pub const BREAKDOWN_UNAVAILABLE: [&str; 5] = [
    "the language has no grammar in this build",
    "the file is past the parse bounds",
    "the file did not parse",
    "no callable with a body is declared at the indexed span",
    "the file was parsed in windows and the callable's window was extracted lexically",
];

fn walk_file(
    lang: Lang,
    text: &str,
    want: Option<(u32, u32)>,
    body: bool,
    index_facts: bool,
) -> Option<(FileFacts, Option<Breakdown>, Option<Vec<u64>>)> {
    // A fresh parser per file: its internal stack is freed with it, and only grammars
    // of files actually parsed are ever touched.
    let mut parser = Parser::new();
    parser.set_language(&lang.grammar()?).ok()?;
    // Retained-heap hooks (WS-N17): the probe owns the tree, so a tree moved into a
    // longer-lived owner stays registered and is reported live at the checkpoint.
    let tree = super::retained::TrackedTree::new(parser.parse(text, None)?);
    drop(parser);
    let root = tree.root_node();
    let file_test = match lang {
        Lang::Rust => testkind::rust_file_class(root, text.as_bytes()),
        _ => TestClass::Prod,
    };
    let (mut facts, file_level) =
        walk_tree(lang, text.as_bytes(), root, None, file_test, index_facts);
    file_level.apply(&mut facts);
    // complexity, before the tree drops (H-COMPLEX)
    let breakdown = index_facts
        .then(|| super::metrics::annotate(lang, root, text.as_bytes(), &mut facts, want))
        .flatten();
    let hashes = body.then(|| body_hashes_of(lang, text.as_bytes(), root, &facts.symbols));
    drop(tree);
    Some((facts, breakdown, hashes))
}

/// What the walker decides for the whole file only once every declaration is known: the
/// Go methods to attach to their receiver types and the names of local JS/TS `export {
/// ... }` clauses.
#[derive(Default)]
pub(crate) struct FileLevel {
    /// Method symbol index -> receiver type name.
    pub go_receivers: Vec<(u32, String)>,
    pub exported_names: HashSet<String>,
}

impl FileLevel {
    /// Go methods belong to their receiver type when it is declared in this file; local
    /// `export { name }` clauses export top-level declarations.
    pub(crate) fn apply(self, facts: &mut FileFacts) {
        // a receiver type declared in another file of the package stays unattached
        attach_go_receivers(facts, self.go_receivers);
        if !self.exported_names.is_empty() {
            for s in facts.symbols.iter_mut() {
                if s.depth == 0 && self.exported_names.contains(&s.name) {
                    s.exported = true;
                }
            }
        }
    }
}

/// Attach each Go method to the first top-level type of its receiver's name in `facts`;
/// returns the receivers that name no such type.
pub(crate) fn attach_go_receivers(
    facts: &mut FileFacts,
    receivers: Vec<(u32, String)>,
) -> Vec<(u32, String)> {
    let mut left = Vec::new();
    for (idx, recv) in receivers {
        match facts.symbols.iter().position(|s| {
            s.depth == 0
                && s.name == recv
                && matches!(s.kind.as_str(), "Struct" | "Interface" | "TypeAlias")
        }) {
            Some(t) => {
                let s = &mut facts.symbols[idx as usize];
                s.container = Some(t as u32);
                s.depth = 1;
            }
            None => left.push((idx, recv)),
        }
    }
    left
}

/// The walker's facts of one parsed tree, without the file-level decisions (returned
/// for the caller to apply). `skip`, a byte range, leaves out the root's children that
/// lie inside it: the prelude a window of a segmented parse repeats (G-SEGPARSE).
/// Without `keep_refs` no reference is recorded (`extract_symbols`).
pub(crate) fn walk_tree(
    lang: Lang,
    src: &[u8],
    root: Node<'_>,
    skip: Option<(usize, usize)>,
    file_test: TestClass,
    keep_refs: bool,
) -> (FileFacts, FileLevel) {
    let mut w = Walker::new(lang, src);
    w.keep_refs = keep_refs;
    w.parse_errors = root.has_error();
    w.file_test = file_test;
    w.walk(root.walk(), skip);
    w.finish()
}

/// What a scope frame contributes to the names and containers of nested nodes. Its
/// qualified prefix is its symbol's qualified name (never copied into the frame, so a
/// deep nesting costs one bounded name per symbol, not per frame).
struct Scope {
    node_id: usize,
    symbol: Option<u32>,
    callable: bool,
    /// Symbol kind that owns the scope (Impl/Trait/Class...), for method detection.
    kind: &'static str,
}

/// Ancestor entry: which walk counters this node incremented (undone on leave).
#[derive(Default, Clone, Copy)]
struct Counters {
    ret: bool,
    cond: bool,
    import: bool,
    extends: bool,
    implements: bool,
    bind: bool,
    skip: bool,
    /// The body of a Rust inline `mod name { ... }`.
    inline_mod: bool,
}

struct Anc {
    id: usize,
    kind: &'static str,
    field: Option<&'static str>,
    counters: Counters,
}

/// A name bound to a function- or class-valued expression by its declarator.
#[derive(Clone)]
struct PendingName {
    name: String,
    /// Symbol kind to create for the value (Function/Method/Class).
    kind: &'static str,
    exported: bool,
    /// First line of the declaration including its doc comments.
    doc_line: u32,
}

struct Walker<'a> {
    lang: Lang,
    src: &'a [u8],
    parse_errors: bool,
    symbols: Vec<SymbolFact>,
    refs: Vec<RefFact>,
    names: Vec<String>,
    name_ix: HashMap<&'a str, u32>,
    imports: Vec<ImportFact>,
    truncated: bool,
    refs_truncated: bool,
    /// Some qualified name hit MAX_QUALIFIED_BYTES.
    nesting_truncated: bool,
    anc: Vec<Anc>,
    scopes: Vec<Scope>,
    def_names: HashSet<usize>,
    /// value node id → name for `const f = () => ...`, class fields with function
    /// values, and Go `f := func() {}`.
    pending: HashMap<usize, PendingName>,
    /// object-literal node id → owning symbol (its declarator), whose qualified name is
    /// the prefix of the object's members.
    object_scopes: HashMap<usize, u32>,
    /// Go method symbol index → receiver type name, resolved after the walk.
    go_receivers: Vec<(u32, String)>,
    /// Names listed in local `export { ... }` clauses (JS/TS).
    exported_names: HashSet<String>,
    /// Record references (off for a reader of symbols alone, `extract_symbols`; the
    /// export clauses are still read, since they mark symbols exported).
    keep_refs: bool,
    /// Identifier node id → qualifier name index for the reference it will become (see
    /// `RefFact`): set when the member expression or declaration above it is entered.
    quals: HashMap<usize, u32>,
    /// Interned names that are not source slices (see `intern_owned`).
    owned_ix: HashMap<String, u32>,
    n_ret: u32,
    n_cond: u32,
    n_import: u32,
    n_extends: u32,
    n_implements: u32,
    n_bind: u32,
    n_skip: u32,
    /// The qualified names of the Rust inline `mod name { ... }` bodies around the
    /// current node, outermost first.
    inline_mods: Vec<String>,
    /// The class every symbol of the file inherits when nothing closer gives one (a
    /// Rust file that opens with `#![cfg(test)]`).
    file_test: TestClass,
}

fn is_function_value(kind: &str) -> bool {
    matches!(
        kind,
        "arrow_function"
            | "function_expression"
            | "function"
            | "generator_function"
            | "closure_expression"
            | "func_literal"
    )
}

fn normalize_ws(s: &str) -> String {
    s.split_whitespace().collect::<Vec<_>>().join(" ")
}

/// `prefix.name`, with a prefix longer than MAX_QUALIFIED_BYTES replaced by
/// `~<16 hex of its hash>` (deterministic, so UIDs stay stable); sets `truncated` then.
pub(crate) fn qualify(prefix: &str, name: &str, truncated: &mut bool) -> String {
    if prefix.is_empty() {
        return name.to_string();
    }
    if prefix.len() + 1 + name.len() <= MAX_QUALIFIED_BYTES {
        return format!("{prefix}.{name}");
    }
    *truncated = true;
    let h = format!("{:x}", Sha256::digest(prefix.as_bytes()));
    format!("~{}.{name}", &h[..16])
}

/// Hash of the whitespace-normalized text of `parts`; empty when there are none.
pub(crate) fn signature_hash(src: &[u8], parts: &[Option<Node<'_>>]) -> String {
    let mut s = String::new();
    for p in parts.iter().flatten() {
        s.push_str(&normalize_ws(
            std::str::from_utf8(&src[p.byte_range()]).unwrap_or(""),
        ));
        s.push('|');
    }
    if s.is_empty() {
        return String::new();
    }
    format!("{:x}", Sha256::digest(s.as_bytes()))[..16].to_string()
}

/// Last line of a declaration node (one ending at column 0 ends on the previous line).
pub(crate) fn decl_end_line(decl: Node<'_>) -> u32 {
    let end = decl.end_position();
    if end.column == 0 && end.row > decl.start_position().row {
        end.row as u32
    } else {
        end.row as u32 + 1
    }
}

/// Leading doc comments and attributes directly above `outer`: the first line of the
/// contiguous run, or `outer`'s own line. `too_deep` skips the lookup: tree-sitter's
/// sibling lookups walk down from the root, so they cost O(depth) each, and past
/// MAX_DOC_DEPTH a declaration starts at its own line.
pub(crate) fn doc_start_line(outer: Node<'_>, too_deep: bool) -> u32 {
    let mut line = outer.start_position().row as u32 + 1;
    if too_deep {
        return line;
    }
    let mut prev = outer.prev_sibling();
    while let Some(p) = prev {
        let is_doc = matches!(
            p.kind(),
            "comment"
                | "line_comment"
                | "block_comment"
                | "attribute_item"
                | "decorator"
                | "attribute_list"
        );
        let end = p.end_position().row as u32 + 1;
        // a line comment's node may end at column 0 of the next line.
        let end = if p.end_position().column == 0 && end > 1 {
            end - 1
        } else {
            end
        };
        if !is_doc || end + 1 < line {
            break;
        }
        line = p.start_position().row as u32 + 1;
        prev = p.prev_sibling();
    }
    line
}

/// Nodes that wrap a write target without being written themselves: the thing assigned
/// is inside them. Go writes `m[k] = v` through an `index_expression`, so a selector under
/// one is written whenever the index expression is.
const WRITE_WRAPPERS: &[&str] = &[
    "index_expression",
    "parenthesized_expression",
    "tuple_pattern",
];

impl<'a> Walker<'a> {
    fn new(lang: Lang, src: &'a [u8]) -> Self {
        Walker {
            lang,
            src,
            parse_errors: false,
            symbols: Vec::new(),
            refs: Vec::new(),
            names: Vec::new(),
            name_ix: HashMap::new(),
            imports: Vec::new(),
            truncated: false,
            refs_truncated: false,
            nesting_truncated: false,
            anc: Vec::with_capacity(64),
            scopes: Vec::with_capacity(16),
            def_names: HashSet::new(),
            pending: HashMap::new(),
            object_scopes: HashMap::new(),
            go_receivers: Vec::new(),
            exported_names: HashSet::new(),
            keep_refs: true,
            quals: HashMap::new(),
            owned_ix: HashMap::new(),
            n_ret: 0,
            n_cond: 0,
            n_import: 0,
            n_extends: 0,
            n_implements: 0,
            n_bind: 0,
            n_skip: 0,
            inline_mods: Vec::new(),
            file_test: TestClass::Prod,
        }
    }

    fn text(&self, n: Node) -> &'a str {
        std::str::from_utf8(&self.src[n.byte_range()]).unwrap_or("")
    }

    /// Walk the tree under the cursor; a child of the root inside `skip` is not entered.
    fn walk(&mut self, mut cursor: TreeCursor<'_>, skip: Option<(usize, usize)>) {
        let mut depth = 0usize;
        loop {
            let node = cursor.node();
            let skipped = depth == 1
                && skip.is_some_and(|(a, b)| node.start_byte() >= a && node.end_byte() <= b);
            if !skipped {
                let field = cursor.field_name();
                self.enter(node, field);
                if cursor.goto_first_child() {
                    depth += 1;
                    continue;
                }
                self.leave(node);
            }
            loop {
                if cursor.goto_next_sibling() {
                    break;
                }
                if !cursor.goto_parent() {
                    return;
                }
                depth -= 1;
                self.leave(cursor.node());
            }
        }
    }

    fn parent(&self) -> Option<&Anc> {
        // the current node is on top of `anc` once pushed; its parent is below it.
        let n = self.anc.len();
        (n >= 2).then(|| &self.anc[n - 2])
    }

    fn grandparent(&self) -> Option<&Anc> {
        self.ancestor(2)
    }

    /// The ancestor `up` levels above the current node (1 = parent).
    fn ancestor(&self, up: usize) -> Option<&Anc> {
        let n = self.anc.len();
        (n > up).then(|| &self.anc[n - 1 - up])
    }

    /// The ancestor `up - 1` levels above the current node (0: the node itself), held
    /// in slot `field` of the ancestor at `up`, is written by an assignment or increment.
    /// Wrapper nodes between the two are transparent: `m[k] = v` writes `m`.
    fn is_write_target(&self, up: usize, field: &str) -> bool {
        let at = |k: usize| {
            self.ancestor(k)
                .map_or(("", ""), |a| (a.kind, a.field.unwrap_or("")))
        };
        // skip wrapper levels between the node and the assignment, remembering the field the
        // outermost wrapper is held in
        let mut up = up;
        let mut field = field.to_string();
        loop {
            let (kind, pf) = at(up);
            // `items[key] = v` writes the INDEX, not the subscript: in
            // `items[b.Count] = v` the key `b.Count` is read. Only the base child of an
            // index expression carries the write, so a reference that arrived through
            // the subscript stops here.
            if kind == "index_expression" && field != "operand" && field != "object" {
                break;
            }
            if !WRITE_WRAPPERS.contains(&kind) {
                break;
            }
            up += 1;
            field = pf.to_string();
        }
        let (pk, pf) = at(up);
        let gk = at(up + 1).0;
        match (pk, field.as_str()) {
            (
                "assignment_expression"
                | "augmented_assignment_expression"
                | "compound_assignment_expr"
                | "assignment_statement",
                "left",
            )
            | ("update_expression" | "inc_statement" | "dec_statement", _) => true,
            // Go: `a, s.N = ...` puts the targets in an expression_list
            ("expression_list", _) => pf == "left" && gk == "assignment_statement",
            _ => false,
        }
    }

    fn in_callable(&self) -> bool {
        self.scopes.iter().any(|s| s.callable)
    }

    fn container_symbol(&self) -> Option<u32> {
        self.scopes.iter().rev().find_map(|s| s.symbol)
    }

    fn owner_kind(&self) -> &'static str {
        self.scopes
            .iter()
            .rev()
            .find(|s| s.symbol.is_some())
            .map(|s| s.kind)
            .unwrap_or("")
    }

    fn qual_prefix(&self) -> &str {
        self.scopes
            .last()
            .and_then(|s| s.symbol)
            .and_then(|i| self.symbols.get(i as usize))
            .map(|s| s.qualified_name.as_str())
            .unwrap_or("")
    }

    fn enter(&mut self, node: Node<'_>, field: Option<&'static str>) {
        let kind = node.kind();
        let parent_kind = self.anc.last().map(|a| a.kind).unwrap_or("");
        let mut c = Counters::default();
        match kind {
            "return_statement" | "return_expression" => c.ret = true,
            "import_statement"
            | "import_declaration"
            | "use_declaration"
            | "extern_crate_declaration" => c.import = true,
            "export_statement" if node.child_by_field_name("source").is_some() => c.import = true,
            "class_heritage" if self.lang == Lang::JavaScript => c.extends = true,
            "extends_clause" | "extends_type_clause" => c.extends = true,
            "implements_clause" => c.implements = true,
            "package_clause"
            | "lifetime"
            | "label_name"
            | "statement_identifier"
            | "metavariable" => c.skip = true,
            _ => {}
        }
        if field == Some("condition")
            || (field == Some("value")
                && matches!(
                    parent_kind,
                    "match_expression" | "switch_statement" | "expression_switch_statement"
                ))
        {
            c.cond = true;
        }
        if field == Some("trait") && parent_kind == "impl_item" {
            c.implements = true;
        }
        if self.lang == Lang::Rust && field == Some("body") && parent_kind == "mod_item" {
            c.inline_mod = true;
        }
        if field == Some("bounds") && parent_kind == "trait_item" {
            c.extends = true;
        }
        if self.binding_position(node, field, parent_kind) {
            c.bind = true;
        }
        self.bump(c, 1);
        if c.inline_mod {
            // the module's own scope is the innermost: it was opened by the `mod_item`
            let q = self.qual_prefix().to_string();
            self.inline_mods.push(q);
        }
        self.anc.push(Anc {
            id: node.id(),
            kind,
            field,
            counters: c,
        });

        if node.is_named() {
            self.note_quals(node, kind);
            self.declare(node, kind, field);
            self.maybe_import(node, kind);
            self.maybe_ref(node, kind, field);
        }
    }

    /// Record the qualifiers of `node`'s identifier children: the object name of a
    /// member access, or the type a declaration gives its binding names.
    fn note_quals(&mut self, node: Node<'_>, kind: &str) {
        if !(matches!(self.lang, Lang::Go | Lang::Rust) || self.lang.is_js_family()) {
            return;
        }
        if let Some((object, member)) = member_fields(kind) {
            if let (Some(o), Some(m)) = (
                node.child_by_field_name(object),
                node.child_by_field_name(member),
            ) && is_simple_qualifier(o)
            {
                let path = self.lang == Lang::Rust
                    && matches!(kind, "scoped_identifier" | "scoped_type_identifier");
                let q = self.qualifier_index(o, path);
                self.quals.insert(m.id(), q);
            }
            return;
        }
        let Some((bindings, ty)) = self.binding_type(node, kind) else {
            return;
        };
        let hint = self.intern_owned(ty);
        let mut c = node.walk();
        for b in node.children_by_field_name(bindings, &mut c) {
            // Go's short declaration binds through an expression list.
            let b = match b.kind() {
                "expression_list" => b.named_child(0).unwrap_or(b),
                // Rust `let mut x`
                "mut_pattern" => {
                    let mut c = b.walk();
                    b.named_children(&mut c)
                        .find(|n| n.kind() == "identifier")
                        .unwrap_or(b)
                }
                _ => b,
            };
            if b.kind() == "identifier" {
                self.quals.insert(b.id(), hint);
            }
        }
    }

    /// The qualifier name of an access object; a Rust path is spelled with dots
    /// (`a::b` → `a.b`), like every other language's. `module_path` marks the path of a
    /// Rust scoped name (`x::f`), whose `self` is the module, against a field access
    /// (`self.f`), whose `self` is the receiver: a path that is the module `self` alone
    /// is spelled [`RUST_SELF_MODULE`], so the resolver never reads it as the receiver.
    fn qualifier_index(&mut self, object: Node<'_>, module_path: bool) -> u32 {
        let t = self.text(object);
        // the receiver `self` of a field access is no path
        let respelled = match !module_path && t.trim() == "self" {
            true => None,
            false => self.rust_file_path(t),
        };
        let path = respelled.as_deref().unwrap_or(t);
        if module_path && path.trim() == "self" {
            return self.intern_owned(RUST_SELF_MODULE.to_string());
        }
        match respelled.is_some() || t.contains("::") {
            true => self.intern_owned(path.replace("::", ".")),
            false => self.intern(t),
        }
    }

    /// For a declaration that types its binding names: the field holding them and the
    /// type name, package- or namespace-qualified when written so (`pkg.T`).
    fn binding_type(&self, node: Node<'_>, kind: &str) -> Option<(&'static str, String)> {
        let (bindings, declared) = match kind {
            "parameter_declaration" | "variadic_parameter_declaration" | "var_spec" => {
                ("name", node.child_by_field_name("type"))
            }
            "required_parameter" | "optional_parameter" | "parameter" | "let_declaration" => {
                ("pattern", node.child_by_field_name("type"))
            }
            "variable_declarator" => ("name", node.child_by_field_name("type")),
            "short_var_declaration" => ("left", None),
            _ => return None,
        };
        if let Some(t) = declared {
            return type_name_node(t).map(|n| (bindings, self.type_text(n)));
        }
        let value = match kind {
            "variable_declarator" | "let_declaration" => node.child_by_field_name("value")?,
            "short_var_declaration" => {
                let (left, right) = (
                    node.child_by_field_name("left")?,
                    node.child_by_field_name("right")?,
                );
                if left.named_child_count() != 1 || right.named_child_count() != 1 {
                    return None;
                }
                right.named_child(0)?
            }
            _ => return None,
        };
        Some((bindings, self.constructed_type(value)?))
    }

    /// A type name as written, without whitespace (`pkg.T`, `ns.Widget`).
    fn type_text(&self, n: Node<'_>) -> String {
        let t = self.text(n).split_whitespace().collect::<String>();
        self.rust_file_path(&t).unwrap_or(t).replace("::", ".")
    }

    /// A Rust path written inside inline `mod name { ... }` bodies, re-spelled from the
    /// file's own module (see [`rust_module_path`]); None when it needs no change.
    fn rust_file_path(&self, path: &str) -> Option<String> {
        match self.lang == Lang::Rust {
            true => rust_module_path(path, &self.inline_mods),
            false => None,
        }
    }

    /// The type an initializer constructs: `new T()`, `T{...}`, `&T{...}`, `new(T)`,
    /// and Go's `NewT(...)` / `pkg.NewT(...)` constructor convention.
    fn constructed_type(&self, value: Node<'_>) -> Option<String> {
        let named = |n: Option<Node<'_>>| n.and_then(type_name_node).map(|t| self.type_text(t));
        match value.kind() {
            "new_expression" => named(value.child_by_field_name("constructor")),
            "composite_literal" => named(value.child_by_field_name("type")),
            "unary_expression" => self.constructed_type(value.child_by_field_name("operand")?),
            "struct_expression" => named(value.child_by_field_name("name")),
            "call_expression" => {
                let f = value.child_by_field_name("function")?;
                if f.kind() == "scoped_identifier" {
                    return self.rust_constructed(f);
                }
                let (package, callee) = match f.kind() {
                    "selector_expression" => (
                        f.child_by_field_name("operand")
                            .filter(|o| o.kind() == "identifier")
                            .map(|o| self.text(o)),
                        f.child_by_field_name("field")?,
                    ),
                    _ => (None, f),
                };
                let name = self.text(callee);
                if name == "new" {
                    let args = value.child_by_field_name("arguments")?;
                    return named(args.named_child(0));
                }
                let ty = name
                    .strip_prefix("New")
                    .filter(|t| t.starts_with(|c: char| c.is_ascii_uppercase()))?;
                Some(match package {
                    Some(p) => format!("{p}.{ty}"),
                    None => ty.to_string(),
                })
            }
            _ => None,
        }
    }

    /// `T::new(..)` / `T::default()`: the type a Rust constructor path names.
    fn rust_constructed(&self, path: Node<'_>) -> Option<String> {
        let name = self.text(path.child_by_field_name("name")?);
        let ty = path.child_by_field_name("path").and_then(type_name_node)?;
        matches!(name, "new" | "default").then(|| self.type_text(ty))
    }

    fn leave(&mut self, node: Node<'_>) {
        self.quals.remove(&node.id());
        if let Some(a) = self.anc.pop() {
            debug_assert_eq!(a.id, node.id());
            let c = a.counters;
            self.bump(c, -1);
            if c.inline_mod {
                self.inline_mods.pop();
            }
        }
        while self.scopes.last().is_some_and(|s| s.node_id == node.id()) {
            self.scopes.pop();
        }
    }

    fn bump(&mut self, c: Counters, d: i32) {
        let apply = |v: &mut u32, on: bool| {
            if on {
                *v = (*v as i32 + d).max(0) as u32;
            }
        };
        apply(&mut self.n_ret, c.ret);
        apply(&mut self.n_cond, c.cond);
        apply(&mut self.n_import, c.import);
        apply(&mut self.n_extends, c.extends);
        apply(&mut self.n_implements, c.implements);
        apply(&mut self.n_bind, c.bind);
        apply(&mut self.n_skip, c.skip);
    }

    /// Whether `node` (reached through `field` of a `parent_kind` node) is a pattern that
    /// declares local names.
    fn binding_position(&self, node: Node<'_>, field: Option<&str>, parent_kind: &str) -> bool {
        let f = field.unwrap_or("");
        match self.lang {
            Lang::Rust => {
                matches!(
                    (parent_kind, f),
                    ("let_declaration", "pattern")
                        | ("parameter", "pattern")
                        | ("for_expression", "pattern")
                        | ("let_condition", "pattern")
                        | ("match_pattern", _)
                ) || parent_kind == "closure_parameters"
            }
            Lang::Go => {
                matches!(
                    (parent_kind, f),
                    ("parameter_declaration", "name")
                        | ("variadic_parameter_declaration", "name")
                        | ("range_clause", "left")
                ) || (parent_kind == "short_var_declaration" && f == "left")
                    || (matches!(parent_kind, "var_spec" | "const_spec")
                        && f == "name"
                        && self.in_callable())
            }
            _ => {
                matches!(
                    (parent_kind, f),
                    ("required_parameter", "pattern")
                        | ("optional_parameter", "pattern")
                        | ("catch_clause", "parameter")
                        | ("arrow_function", "parameter")
                        | ("for_in_statement", "left")
                ) || (parent_kind == "formal_parameters"
                    && matches!(
                        node.kind(),
                        "identifier" | "object_pattern" | "array_pattern" | "rest_pattern"
                            | "assignment_pattern"
                    ))
                    // a declarator's name binds a local; names that declare symbols are
                    // recorded as definitions and never reach `maybe_ref`.
                    || (parent_kind == "variable_declarator" && f == "name")
            }
        }
    }

    /// Intern a name that is not a slice of the source (a qualified type hint).
    fn intern_owned(&mut self, name: String) -> u32 {
        if let Some(&i) = self.name_ix.get(name.as_str()) {
            return i;
        }
        if let Some(&i) = self.owned_ix.get(&name) {
            return i;
        }
        let i = self.names.len() as u32;
        self.names.push(name.clone());
        self.owned_ix.insert(name, i);
        i
    }

    fn intern(&mut self, name: &'a str) -> u32 {
        if let Some(&i) = self.name_ix.get(name).or_else(|| self.owned_ix.get(name)) {
            return i;
        }
        let i = self.names.len() as u32;
        self.names.push(name.to_string());
        self.name_ix.insert(name, i);
        i
    }

    fn maybe_ref(&mut self, node: Node<'_>, kind: &'static str, field: Option<&'static str>) {
        let is_ident = match self.lang {
            Lang::Rust => matches!(
                kind,
                "identifier"
                    | "type_identifier"
                    | "field_identifier"
                    | "shorthand_field_identifier"
            ),
            Lang::Go => matches!(
                kind,
                "identifier" | "type_identifier" | "field_identifier" | "package_identifier"
            ),
            _ => matches!(
                kind,
                "identifier"
                    | "type_identifier"
                    | "property_identifier"
                    | "shorthand_property_identifier"
                    | "shorthand_property_identifier_pattern"
                    | "private_property_identifier"
            ),
        };
        if !is_ident || self.n_skip > 0 || self.def_names.contains(&node.id()) {
            return;
        }
        let name = self.text(node).trim();
        if name.is_empty() || name == "_" {
            return;
        }
        if !self.keep_refs {
            if self.parent().is_some_and(|p| p.kind == "export_specifier")
                && self.ref_kind(kind, field) == ref_kind::EXPORT
            {
                self.exported_names.insert(name.to_string());
            }
            return;
        }
        if self.refs.len() >= MAX_REFS_PER_FILE {
            self.refs_truncated = true;
            return;
        }
        let rk = self.ref_kind(kind, field);
        let fl = flow::classify(self.n_ret > 0, self.n_cond > 0, rk == ref_kind::WRITE);
        let pos = node.start_position();
        let container = self.container_symbol().map(|s| s as i32).unwrap_or(-1);
        let ni = self.intern(name);
        let qual = self.quals.remove(&node.id()).map_or(-1, |q| q as i32);
        if rk == ref_kind::EXPORT {
            self.exported_names.insert(name.to_string());
        }
        self.refs.push(RefFact(
            ni,
            pos.row as u32 + 1,
            pos.column as u32,
            node.start_byte() as u32,
            container,
            rk,
            fl,
            qual,
        ));
    }

    fn ref_kind(&self, kind: &str, field: Option<&str>) -> u8 {
        if self.n_import > 0 {
            return ref_kind::IMPORT;
        }
        if self.n_extends > 0 {
            return ref_kind::EXTENDS;
        }
        if self.n_implements > 0 {
            return ref_kind::IMPLEMENTS;
        }
        if self.n_bind > 0 {
            return ref_kind::BIND;
        }
        let parent = self.parent();
        let pk = parent.map(|p| p.kind).unwrap_or("");
        let pf = parent.and_then(|p| p.field).unwrap_or("");
        let gk = self.grandparent().map(|g| g.kind).unwrap_or("");
        let f = field.unwrap_or("");
        if (pk == "call_expression" && f == "function")
            || (pk == "new_expression" && f == "constructor")
            || (pk == "macro_invocation" && f == "macro")
        {
            return ref_kind::CALL;
        }
        let member = (pk == "member_expression" && f == "property")
            || (pk == "field_expression" && f == "field")
            || (pk == "selector_expression" && f == "field")
            || (pk == "scoped_identifier" && f == "name");
        if member {
            if (pf == "function" && gk == "call_expression")
                || (pf == "constructor" && gk == "new_expression")
            {
                return ref_kind::MEMBER_CALL;
            }
            if self.is_write_target(2, pf) {
                return ref_kind::WRITE;
            }
            return ref_kind::MEMBER;
        }
        if pk == "scoped_type_identifier" && f == "name" {
            return ref_kind::TYPE;
        }
        if self.is_write_target(1, f) {
            return ref_kind::WRITE;
        }
        if pk == "export_specifier" {
            return ref_kind::EXPORT;
        }
        if kind == "type_identifier" {
            return ref_kind::TYPE;
        }
        ref_kind::READ
    }

    /// Leading doc comments and attributes directly above `outer`: the first line of the
    /// contiguous run, or `outer`'s own line.
    fn doc_start_line(&self, outer: Node<'_>) -> u32 {
        doc_start_line(outer, self.anc.len() > MAX_DOC_DEPTH)
    }

    fn arity_of(&self, params: Option<Node<'_>>) -> u32 {
        let Some(p) = params else { return 0 };
        let mut c = p.walk();
        match p.kind() {
            // an arrow function's bare `x => ...` parameter
            "identifier" => 1,
            "parameters" => p
                .named_children(&mut c)
                .filter(|n| matches!(n.kind(), "parameter" | "variadic_parameter"))
                .count() as u32,
            "parameter_list" => p
                .named_children(&mut c)
                .map(|n| match n.kind() {
                    "parameter_declaration" => {
                        let mut c2 = n.walk();
                        let names = n.children_by_field_name("name", &mut c2).count() as u32;
                        names.max(1)
                    }
                    "variadic_parameter_declaration" => 1,
                    _ => 0,
                })
                .sum(),
            "closure_parameters" => p
                .named_children(&mut c)
                .filter(|n| !matches!(n.kind(), "line_comment" | "block_comment"))
                .count() as u32,
            _ => p
                .named_children(&mut c)
                .filter(|n| {
                    // TypeScript's `this: T` is a type annotation, not a parameter.
                    let this_param = n.kind() == "required_parameter"
                        && n.child_by_field_name("pattern")
                            .is_some_and(|pat| pat.kind() == "this");
                    n.kind() != "comment" && !this_param
                })
                .count() as u32,
        }
    }

    fn signature_hash(&self, parts: &[Option<Node<'_>>]) -> String {
        signature_hash(self.src, parts)
    }

    #[allow(clippy::too_many_arguments)]
    fn add_symbol(
        &mut self,
        decl: Node<'_>,
        start_line: u32,
        name_node: Option<Node<'_>>,
        name: String,
        kind: &'static str,
        arity: Option<u32>,
        sig: String,
        exported: bool,
        push_scope: bool,
        qual_override: Option<String>,
    ) -> Option<u32> {
        if let Some(n) = name_node {
            self.def_names.insert(n.id());
        }
        if name.is_empty() {
            return None;
        }
        if self.symbols.len() >= MAX_SYMBOLS_PER_FILE {
            self.truncated = true;
            return None;
        }
        let qualified = match qual_override {
            Some(q) => q,
            None => {
                let prefix = self.qual_prefix().to_string();
                self.qualify(&prefix, &name)
            }
        };
        let at = name_node.unwrap_or(decl);
        let pos = at.start_position();
        let idx = self.symbols.len() as u32;
        let callable = matches!(kind, "Function" | "Method" | "Constructor");
        let depth = self.scopes.iter().filter(|s| s.symbol.is_some()).count() as u32;
        let end_line = decl_end_line(decl);
        // the declaration's own attributes, else its container's class (a `#[cfg(test)]`
        // module's items); sibling lookups walk from the root, so skipped when too deep
        let own = if self.anc.len() > MAX_DOC_DEPTH {
            TestClass::Prod
        } else {
            testkind::decl_class(self.lang, decl, self.src)
        };
        let inherited = self.container_symbol().map_or(self.file_test, |c| {
            TestClass::from_u8(self.symbols[c as usize].test)
        });
        let test = testkind::symbol_class(inherited, own).as_u8();
        self.symbols.push(SymbolFact {
            name,
            qualified_name: qualified,
            kind: kind.to_string(),
            container: self.container_symbol(),
            arity: if callable {
                Some(arity.unwrap_or(0))
            } else {
                None
            },
            start_byte: decl.start_byte() as u32,
            end_byte: decl.end_byte() as u32,
            start_line: start_line.min(pos.row as u32 + 1),
            end_line,
            name_line: pos.row as u32 + 1,
            name_col: pos.column as u32,
            signature_hash: sig,
            exported,
            depth,
            local: self.in_callable(),
            uid_suffix: String::new(),
            metrics: 0,
            test,
        });
        if push_scope {
            self.scopes.push(Scope {
                node_id: decl.id(),
                symbol: Some(idx),
                callable,
                kind,
            });
        }
        Some(idx)
    }

    /// `prefix.name`, with a prefix longer than MAX_QUALIFIED_BYTES replaced by
    /// `~<16 hex of its hash>` (deterministic, so UIDs stay stable).
    fn qualify(&mut self, prefix: &str, name: &str) -> String {
        qualify(prefix, name, &mut self.nesting_truncated)
    }

    fn name_of<'t>(&self, node: Node<'t>, field: &str) -> Option<(Node<'t>, String)> {
        let n = node.child_by_field_name(field)?;
        let t = self.text(n).trim().to_string();
        (!t.is_empty()).then_some((n, t))
    }
}

/// The import kind of a TS/JS import: `import_type` when it is type-only (erased at
/// compile time), else `import`.
fn import_kind(type_only: bool) -> &'static str {
    match type_only {
        true => "import_type",
        false => "import",
    }
}

fn has_child_kind(node: Node<'_>, kind: &str) -> bool {
    let mut c = node.walk();
    node.children(&mut c).any(|n| n.kind() == kind)
}

fn strip_quotes(s: &str) -> String {
    s.trim()
        .trim_matches(|c| c == '"' || c == '\'' || c == '`')
        .to_string()
}

/// The qualifier a Rust path that is the module `self` alone (`self::f`, or a
/// `super::f` whose `super` an inline module absorbs) is stored as: unlike the receiver
/// `self` (`self.f`), it names the file's module, inside an impl or trait too.
pub const RUST_SELF_MODULE: &str = "self::";

/// `path` without a leading path segment `kw` (`kw`, `kw::rest`); None when it does
/// not start with that segment (`superb::x`).
fn strip_segment<'p>(path: &'p str, kw: &str) -> Option<&'p str> {
    let after = path.strip_prefix(kw)?.trim_start();
    match after.strip_prefix("::") {
        Some(rest) => Some(rest.trim_start()),
        None => after.is_empty().then_some(after),
    }
}

/// A Rust path written inside inline `mod name { ... }` bodies, re-spelled from the
/// module of the file, which is how the resolver places paths: `mods` holds the
/// qualified names of the enclosing inline modules, outermost first. Each leading
/// `super` leaves one inline module, and a leading `self` stays in the innermost:
/// - a path that leaves every inline module starts at the file's module: `self`, then
///   a `super` per further level (`super::x` in a file-level `mod tests` is `self::x`,
///   `super::super::x` there is `super::x`);
/// - a path that stays inside one names that module from the file's: `self::` and its
///   qualified name (`super::x` inside `mod a { mod b { .. } }` is `self::a::x`, and
///   `self::x` in `mod tests` is `self::tests::x`), which the resolver finds in the file
///   as the symbol qualified `a.x`.
///
/// None outside inline modules and for a path with no leading `self` or `super`.
fn rust_module_path(path: &str, mods: &[String]) -> Option<String> {
    if mods.is_empty() {
        return None;
    }
    let mut rest = path.trim();
    let mut supers = 0usize;
    let anchored_self = match strip_segment(rest, "self") {
        Some(after) => {
            rest = after;
            true
        }
        None => false,
    };
    if !anchored_self {
        while let Some(after) = strip_segment(rest, "super") {
            rest = after;
            supers += 1;
        }
    }
    if !anchored_self && supers == 0 {
        return None;
    }
    let depth = mods.len();
    let mut segs: Vec<&str> = Vec::new();
    match supers.checked_sub(depth) {
        Some(0) => segs.push("self"),
        Some(left) => segs.extend(std::iter::repeat_n("super", left)),
        None => {
            segs.push("self");
            segs.extend(mods[depth - supers - 1].split('.'));
        }
    }
    if !rest.is_empty() {
        segs.push(rest);
    }
    Some(segs.join("::"))
}

/// The file a `#[path = ...]` attribute names: a plain (`"x.rs"`) or raw (`r"x.rs"`,
/// `r#"x.rs"#`) string literal; None for anything else, an empty value or a quote in it.
fn path_attribute_value(literal: &str) -> Option<String> {
    let literal = literal.trim();
    let value = match literal.strip_prefix('r') {
        Some(raw) => {
            let hashes = raw.len() - raw.trim_start_matches('#').len();
            let close = format!("\"{}", "#".repeat(hashes));
            raw[hashes..]
                .strip_prefix('"')?
                .strip_suffix(close.as_str())?
        }
        None => literal.strip_prefix('"')?.strip_suffix('"')?,
    };
    (!value.is_empty() && !value.contains('"')).then(|| value.to_string())
}

/// (object field, member field) of the member-access nodes the resolver types through.
fn member_fields(kind: &str) -> Option<(&'static str, &'static str)> {
    Some(match kind {
        "member_expression" => ("object", "property"),
        "selector_expression" => ("operand", "field"),
        "field_expression" => ("value", "field"),
        "scoped_identifier" | "scoped_type_identifier" => ("path", "name"),
        "qualified_type" => ("package", "name"),
        "nested_type_identifier" => ("module", "name"),
        _ => return None,
    })
}

/// A member access's object is a plain name (`a`, `pkg`, `this`, `super`, `self`) or a
/// Rust path of them (`crate::a`).
fn is_simple_qualifier(object: Node<'_>) -> bool {
    matches!(
        object.kind(),
        "identifier"
            | "package_identifier"
            | "type_identifier"
            | "this"
            | "super"
            | "self"
            | "crate"
    ) || (object.kind() == "scoped_identifier"
        && object
            .child_by_field_name("path")
            .is_none_or(is_simple_qualifier))
}

/// The named type a type expression is about: `T`, `*T`, `pkg.T`, `T<A>`, `: T`,
/// `ns.T`; None for composite types (slices, maps, unions, functions).
fn type_name_node(n: Node<'_>) -> Option<Node<'_>> {
    match n.kind() {
        "type_identifier" | "identifier" => Some(n),
        "pointer_type" | "type_annotation" | "parenthesized_type" => {
            n.named_child(0).and_then(type_name_node)
        }
        "generic_type" => n.child_by_field_name("type").and_then(type_name_node),
        "reference_type" => n.child_by_field_name("type").and_then(type_name_node),
        "qualified_type" | "nested_type_identifier" | "scoped_type_identifier" => Some(n),
        "member_expression" => match n.child_by_field_name("object")?.kind() {
            "identifier" => Some(n),
            _ => n.child_by_field_name("property"),
        },
        _ => None,
    }
}

fn go_exported(name: &str) -> bool {
    name.chars().next().is_some_and(|c| c.is_uppercase())
}

/// The type name an impl block or Go receiver is about: `Foo` for `Foo`, `Foo<T>`,
/// `&mut Foo`, `*Foo`, `a::b::Foo`.
fn base_type_name<'t>(n: Node<'t>, src: &[u8]) -> String {
    let text = |n: Node<'t>| {
        std::str::from_utf8(&src[n.byte_range()])
            .unwrap_or("")
            .trim()
            .to_string()
    };
    match n.kind() {
        "type_identifier" | "identifier" => text(n),
        "generic_type" => n
            .child_by_field_name("type")
            .map(|t| base_type_name(t, src))
            .unwrap_or_else(|| text(n)),
        "scoped_type_identifier" | "qualified_type" => n
            .child_by_field_name("name")
            .map(|t| base_type_name(t, src))
            .unwrap_or_else(|| text(n)),
        "pointer_type" | "reference_type" => {
            let mut c = n.walk();
            let inner = n
                .named_children(&mut c)
                .find(|ch| ch.kind() != "mutable_specifier" && ch.kind() != "lifetime");
            inner
                .map(|t| base_type_name(t, src))
                .unwrap_or_else(|| text(n))
        }
        _ => normalize_ws(&text(n)),
    }
}

impl<'a> Walker<'a> {
    fn declare(&mut self, node: Node<'_>, kind: &'static str, field: Option<&'static str>) {
        if let Some(p) = self.pending.remove(&node.id()) {
            let params = node
                .child_by_field_name("parameters")
                .or_else(|| node.child_by_field_name("parameter"));
            let callable = p.kind != "Class";
            let sig = if callable {
                self.signature_hash(&[
                    params,
                    node.child_by_field_name("return_type"),
                    node.child_by_field_name("result"),
                ])
            } else {
                String::new()
            };
            let arity = callable.then(|| self.arity_of(params));
            self.add_symbol(
                node, p.doc_line, None, p.name, p.kind, arity, sig, p.exported, true, None,
            );
            return;
        }
        if let Some(sym) = self.object_scopes.remove(&node.id()) {
            self.scopes.push(Scope {
                node_id: node.id(),
                symbol: Some(sym),
                callable: false,
                kind: "Const",
            });
            return;
        }
        match self.lang {
            Lang::Rust => self.declare_rust(node, kind, field),
            Lang::Go => self.declare_go(node, kind, field),
            _ => self.declare_js(node, kind, field),
        }
    }

    fn declare_rust(&mut self, node: Node<'_>, kind: &'static str, _field: Option<&'static str>) {
        let exported = has_child_kind(node, "visibility_modifier");
        let doc = self.doc_start_line(node);
        let simple = |k: &'static str| -> Option<&'static str> { Some(k) };
        let (sym_kind, scope) = match kind {
            "function_item" | "function_signature_item" => {
                let k = if matches!(self.owner_kind(), "Impl" | "Trait") {
                    "Method"
                } else {
                    "Function"
                };
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let params = node.child_by_field_name("parameters");
                let sig = self.signature_hash(&[params, node.child_by_field_name("return_type")]);
                let arity = self.arity_of(params);
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    k,
                    Some(arity),
                    sig,
                    exported,
                    kind == "function_item",
                    None,
                );
                return;
            }
            "struct_item" => (simple("Struct"), true),
            "enum_item" => (simple("Enum"), true),
            "union_item" => (simple("Union"), true),
            "trait_item" => (simple("Trait"), true),
            "type_item" => (simple("TypeAlias"), false),
            "const_item" => (simple("Const"), false),
            "static_item" => (simple("Variable"), false),
            "macro_definition" => (simple("Macro"), false),
            "mod_item" => {
                let has_body = node.child_by_field_name("body").is_some();
                if !has_body && let Some((_, name)) = self.name_of(node, "name") {
                    // `#[path = "x.rs"] mod name;` at file level: the file, relative to
                    // this file's directory, is kept as the row's name (G-PLACE)
                    let at_file_level = node.parent().is_some_and(|p| p.kind() == "source_file");
                    let path = match at_file_level && self.anc.len() <= MAX_DOC_DEPTH {
                        true => self.rust_path_attribute(node),
                        false => None,
                    };
                    self.imports.push(ImportFact {
                        line: node.start_position().row as u32 + 1,
                        kind: "mod".into(),
                        module: name,
                        name: path,
                        alias: None,
                    });
                }
                (simple("Module"), has_body)
            }
            "impl_item" => {
                let Some(ty) = node.child_by_field_name("type") else {
                    return;
                };
                let name = base_type_name(ty, self.src);
                let sig = self.signature_hash(&[node.child_by_field_name("trait"), Some(ty)]);
                self.add_symbol(node, doc, None, name, "Impl", None, sig, false, true, None);
                return;
            }
            "field_declaration" => {
                if self.parent().map(|p| p.kind) != Some("field_declaration_list") {
                    return;
                }
                (simple("Property"), false)
            }
            "enum_variant" => (simple("EnumMember"), false),
            "let_declaration" => {
                if let (Some(pat), Some(val)) = (
                    node.child_by_field_name("pattern"),
                    node.child_by_field_name("value"),
                ) && pat.kind() == "identifier"
                    && val.kind() == "closure_expression"
                {
                    self.def_names.insert(pat.id());
                    self.pending.insert(
                        val.id(),
                        PendingName {
                            name: self.text(pat).to_string(),
                            kind: "Function",
                            exported: false,
                            doc_line: doc,
                        },
                    );
                }
                return;
            }
            _ => return,
        };
        let Some(sym_kind) = sym_kind else { return };
        let Some((name_n, name)) = self.name_of(node, "name") else {
            return;
        };
        self.add_symbol(
            node,
            doc,
            Some(name_n),
            name,
            sym_kind,
            None,
            String::new(),
            exported,
            scope,
            None,
        );
    }

    fn declare_go(&mut self, node: Node<'_>, kind: &'static str, _field: Option<&'static str>) {
        let doc = self.doc_start_line(node);
        match kind {
            "function_declaration" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let params = node.child_by_field_name("parameters");
                let sig = self.signature_hash(&[params, node.child_by_field_name("result")]);
                let arity = self.arity_of(params);
                let exported = go_exported(&name);
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    "Function",
                    Some(arity),
                    sig,
                    exported,
                    true,
                    None,
                );
            }
            "method_declaration" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let recv = node
                    .child_by_field_name("receiver")
                    .and_then(|r| {
                        let mut c = r.walk();
                        r.named_children(&mut c)
                            .find(|p| p.kind() == "parameter_declaration")
                    })
                    .and_then(|p| p.child_by_field_name("type"))
                    .map(|t| base_type_name(t, self.src))
                    .unwrap_or_default();
                let params = node.child_by_field_name("parameters");
                let sig = self.signature_hash(&[params, node.child_by_field_name("result")]);
                let arity = self.arity_of(params);
                let exported = go_exported(&name);
                let qual = self.qualify(&recv, &name);
                if let Some(idx) = self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    "Method",
                    Some(arity),
                    sig,
                    exported,
                    true,
                    Some(qual),
                ) && !recv.is_empty()
                {
                    self.go_receivers.push((idx, recv));
                }
            }
            "type_spec" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let k = match node.child_by_field_name("type").map(|t| t.kind()) {
                    Some("struct_type") => "Struct",
                    Some("interface_type") => "Interface",
                    _ => "TypeAlias",
                };
                let exported = go_exported(&name);
                // doc comments sit above the enclosing `type` declaration.
                let doc = self.doc_start_line(self_parent_or(node));
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    k,
                    None,
                    String::new(),
                    exported,
                    true,
                    None,
                );
            }
            "type_alias" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let exported = go_exported(&name);
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    "TypeAlias",
                    None,
                    String::new(),
                    exported,
                    false,
                    None,
                );
            }
            "field_declaration" => {
                if self.parent().map(|p| p.kind) != Some("field_declaration_list") {
                    return;
                }
                let mut c = node.walk();
                let names: Vec<Node<'_>> = node.children_by_field_name("name", &mut c).collect();
                for n in names {
                    let name = self.text(n).trim().to_string();
                    let exported = go_exported(&name);
                    self.add_symbol(
                        node,
                        doc,
                        Some(n),
                        name,
                        "Property",
                        None,
                        String::new(),
                        exported,
                        false,
                        None,
                    );
                }
            }
            "method_elem" | "method_spec" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let params = node.child_by_field_name("parameters");
                let sig = self.signature_hash(&[params, node.child_by_field_name("result")]);
                let arity = self.arity_of(params);
                let exported = go_exported(&name);
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    "Method",
                    Some(arity),
                    sig,
                    exported,
                    false,
                    None,
                );
            }
            "const_spec" | "var_spec" => {
                let mut c = node.walk();
                let names: Vec<Node<'_>> = node.children_by_field_name("name", &mut c).collect();
                let value = node.child_by_field_name("value");
                let single_func = value.and_then(|v| {
                    let mut c2 = v.walk();
                    let items: Vec<Node<'_>> = v.named_children(&mut c2).collect();
                    (items.len() == 1 && items[0].kind() == "func_literal").then(|| items[0])
                });
                if names.len() == 1
                    && let Some(f) = single_func
                {
                    let name = self.text(names[0]).trim().to_string();
                    self.def_names.insert(names[0].id());
                    let exported = go_exported(&name) && !self.in_callable();
                    self.pending.insert(
                        f.id(),
                        PendingName {
                            name,
                            kind: "Function",
                            exported,
                            doc_line: doc,
                        },
                    );
                    return;
                }
                if self.in_callable() {
                    return; // locals are binding references
                }
                let k = if kind == "const_spec" {
                    "Const"
                } else {
                    "Variable"
                };
                let doc = self.doc_start_line(self_parent_or(node));
                for n in names {
                    let name = self.text(n).trim().to_string();
                    let exported = go_exported(&name);
                    self.add_symbol(
                        node,
                        doc,
                        Some(n),
                        name,
                        k,
                        None,
                        String::new(),
                        exported,
                        false,
                        None,
                    );
                }
            }
            "short_var_declaration" => {
                let (Some(left), Some(right)) = (
                    node.child_by_field_name("left"),
                    node.child_by_field_name("right"),
                ) else {
                    return;
                };
                let mut c1 = left.walk();
                let lhs: Vec<Node<'_>> = left.named_children(&mut c1).collect();
                let mut c2 = right.walk();
                let rhs: Vec<Node<'_>> = right.named_children(&mut c2).collect();
                if lhs.len() == 1
                    && rhs.len() == 1
                    && lhs[0].kind() == "identifier"
                    && rhs[0].kind() == "func_literal"
                {
                    self.def_names.insert(lhs[0].id());
                    self.pending.insert(
                        rhs[0].id(),
                        PendingName {
                            name: self.text(lhs[0]).trim().to_string(),
                            kind: "Function",
                            exported: false,
                            doc_line: doc,
                        },
                    );
                }
            }
            _ => {}
        }
    }

    fn js_exported(&self) -> bool {
        // the declaration's parent (or the declarator list's parent) is `export ...`
        let n = self.anc.len();
        (n >= 2 && self.anc[n - 2].kind == "export_statement")
            || (n >= 3
                && matches!(
                    self.anc[n - 2].kind,
                    "lexical_declaration" | "variable_declaration"
                )
                && self.anc[n - 3].kind == "export_statement")
    }

    fn js_outer_doc(&self, node: Node<'_>) -> u32 {
        if self.anc.len() > MAX_DOC_DEPTH {
            return self.doc_start_line(node);
        }
        // comments sit above `export ...` / `const ...`, not above the inner node.
        let mut outer = node;
        for _ in 0..2 {
            match outer.parent() {
                Some(p)
                    if matches!(
                        p.kind(),
                        "export_statement"
                            | "lexical_declaration"
                            | "variable_declaration"
                            | "ambient_declaration"
                    ) =>
                {
                    outer = p
                }
                _ => break,
            }
        }
        self.doc_start_line(outer)
    }

    fn declare_js(&mut self, node: Node<'_>, kind: &'static str, field: Option<&'static str>) {
        let exported = self.js_exported();
        match kind {
            "function_declaration" | "generator_function_declaration" | "function_signature" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let params = node.child_by_field_name("parameters");
                let sig = self.signature_hash(&[params, node.child_by_field_name("return_type")]);
                let arity = self.arity_of(params);
                let doc = self.js_outer_doc(node);
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    "Function",
                    Some(arity),
                    sig,
                    exported,
                    kind != "function_signature",
                    None,
                );
            }
            // anonymous `export default function () {}` and `export default () => ...`:
            // the module's default export, named `default` like an anonymous default
            // class (a named one is a `function_declaration`).
            "function_expression" | "function" | "generator_function" | "arrow_function"
                if self.parent().map(|p| p.kind) == Some("export_statement")
                    && node.child_by_field_name("name").is_none() =>
            {
                let params = node
                    .child_by_field_name("parameters")
                    .or_else(|| node.child_by_field_name("parameter"));
                let sig = self.signature_hash(&[params, node.child_by_field_name("return_type")]);
                let arity = self.arity_of(params);
                let doc = self.js_outer_doc(node);
                self.add_symbol(
                    node,
                    doc,
                    None,
                    "default".into(),
                    "Function",
                    Some(arity),
                    sig,
                    true,
                    true,
                    None,
                );
            }
            "class_declaration" | "abstract_class_declaration" | "class" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    // anonymous `export default class {}`: members still get a scope.
                    if kind == "class" && self.parent().map(|p| p.kind) == Some("export_statement")
                    {
                        let doc = self.js_outer_doc(node);
                        self.add_symbol(
                            node,
                            doc,
                            None,
                            "default".into(),
                            "Class",
                            None,
                            String::new(),
                            true,
                            true,
                            None,
                        );
                    }
                    return;
                };
                let doc = self.js_outer_doc(node);
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    "Class",
                    None,
                    String::new(),
                    exported,
                    true,
                    None,
                );
            }
            "method_definition" | "method_signature" | "abstract_method_signature" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let private = name.starts_with('#') || {
                    let mut c = node.walk();
                    node.children(&mut c).any(|ch| {
                        ch.kind() == "accessibility_modifier"
                            && matches!(self.text(ch).trim(), "private" | "protected")
                    })
                };
                let k = if name == "constructor" {
                    "Constructor"
                } else {
                    "Method"
                };
                let params = node.child_by_field_name("parameters");
                let sig = self.signature_hash(&[params, node.child_by_field_name("return_type")]);
                let arity = self.arity_of(params);
                let doc = self.doc_start_line(node);
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    k,
                    Some(arity),
                    sig,
                    !private,
                    kind == "method_definition",
                    None,
                );
            }
            "public_field_definition" | "field_definition" | "property_signature" => {
                let name_field = if kind == "field_definition" {
                    "property"
                } else {
                    "name"
                };
                let Some((name_n, name)) = self.name_of(node, name_field) else {
                    return;
                };
                let private = name.starts_with('#') || {
                    let mut c = node.walk();
                    node.children(&mut c).any(|ch| {
                        ch.kind() == "accessibility_modifier"
                            && matches!(self.text(ch).trim(), "private" | "protected")
                    })
                };
                let doc = self.doc_start_line(node);
                if let Some(v) = node.child_by_field_name("value")
                    && is_function_value(v.kind())
                {
                    self.def_names.insert(name_n.id());
                    self.pending.insert(
                        v.id(),
                        PendingName {
                            name,
                            kind: "Method",
                            exported: !private,
                            doc_line: doc,
                        },
                    );
                    return;
                }
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    "Property",
                    None,
                    String::new(),
                    !private,
                    false,
                    None,
                );
            }
            "interface_declaration" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let doc = self.js_outer_doc(node);
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    "Interface",
                    None,
                    String::new(),
                    exported,
                    true,
                    None,
                );
            }
            "type_alias_declaration" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let doc = self.js_outer_doc(node);
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    "TypeAlias",
                    None,
                    String::new(),
                    exported,
                    false,
                    None,
                );
            }
            "enum_declaration" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let doc = self.js_outer_doc(node);
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    "Enum",
                    None,
                    String::new(),
                    exported,
                    true,
                    None,
                );
            }
            "enum_assignment" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let doc = self.doc_start_line(node);
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    "EnumMember",
                    None,
                    String::new(),
                    true,
                    false,
                    None,
                );
            }
            "property_identifier"
                if field == Some("name") && self.parent().map(|p| p.kind) == Some("enum_body") =>
            {
                let name = self.text(node).trim().to_string();
                let doc = self.doc_start_line(node);
                self.add_symbol(
                    node,
                    doc,
                    Some(node),
                    name,
                    "EnumMember",
                    None,
                    String::new(),
                    true,
                    false,
                    None,
                );
            }
            "internal_module" | "module" => {
                let Some((name_n, name)) = self.name_of(node, "name") else {
                    return;
                };
                let doc = self.js_outer_doc(node);
                self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    strip_quotes(&name),
                    "Namespace",
                    None,
                    String::new(),
                    exported,
                    true,
                    None,
                );
            }
            "variable_declarator" => {
                let Some(name_n) = node.child_by_field_name("name") else {
                    return;
                };
                if name_n.kind() != "identifier" {
                    return; // destructuring: binding references only
                }
                let name = self.text(name_n).trim().to_string();
                let value = node.child_by_field_name("value");
                let doc = self.js_outer_doc(node);
                let in_callable = self.in_callable();
                if let Some(v) = value {
                    if is_function_value(v.kind()) {
                        self.def_names.insert(name_n.id());
                        self.pending.insert(
                            v.id(),
                            PendingName {
                                name,
                                kind: "Function",
                                exported,
                                doc_line: doc,
                            },
                        );
                        return;
                    }
                    if v.kind() == "class" {
                        self.def_names.insert(name_n.id());
                        self.pending.insert(
                            v.id(),
                            PendingName {
                                name,
                                kind: "Class",
                                exported,
                                doc_line: doc,
                            },
                        );
                        return;
                    }
                }
                if in_callable {
                    return; // a local: its name is a binding reference
                }
                let is_const = node
                    .parent()
                    .and_then(|p| p.child(0))
                    .is_some_and(|k| self.text(k) == "const");
                let k = if is_const { "Const" } else { "Variable" };
                let idx = self.add_symbol(
                    node,
                    doc,
                    Some(name_n),
                    name,
                    k,
                    None,
                    String::new(),
                    exported,
                    false,
                    None,
                );
                if let Some(v) = value
                    && v.kind() == "object"
                    && let Some(i) = idx
                {
                    self.object_scopes.insert(v.id(), i);
                }
            }
            _ => {}
        }
    }

    fn maybe_import(&mut self, node: Node<'_>, kind: &'static str) {
        let line = node.start_position().row as u32 + 1;
        match (self.lang, kind) {
            (l, "import_statement") if l.is_js_family() => {
                let source = node
                    .child_by_field_name("source")
                    .map(|s| strip_quotes(self.text(s)));
                // `import type ...` is erased at compile time: it never runs the module
                let statement = import_kind(has_child_kind(node, "type"));
                let mut c = node.walk();
                let mut any = false;
                for ch in node.named_children(&mut c) {
                    match ch.kind() {
                        "import_clause" => {
                            let Some(module) = source.clone() else {
                                continue;
                            };
                            let mut c2 = ch.walk();
                            for part in ch.named_children(&mut c2) {
                                match part.kind() {
                                    "identifier" => {
                                        any = true;
                                        self.imports.push(ImportFact {
                                            line,
                                            kind: statement.into(),
                                            module: module.clone(),
                                            name: Some("default".into()),
                                            alias: Some(self.text(part).to_string()),
                                        });
                                    }
                                    "namespace_import" => {
                                        any = true;
                                        let mut c3 = part.walk();
                                        let alias = part
                                            .named_children(&mut c3)
                                            .next()
                                            .map(|n| self.text(n).to_string());
                                        self.imports.push(ImportFact {
                                            line,
                                            kind: statement.into(),
                                            module: module.clone(),
                                            name: Some("*".into()),
                                            alias,
                                        });
                                    }
                                    "named_imports" => {
                                        let mut c3 = part.walk();
                                        for spec in part.named_children(&mut c3) {
                                            if spec.kind() != "import_specifier" {
                                                continue;
                                            }
                                            any = true;
                                            let name = spec
                                                .child_by_field_name("name")
                                                .map(|n| strip_quotes(self.text(n)));
                                            let alias = spec
                                                .child_by_field_name("alias")
                                                .map(|n| self.text(n).to_string());
                                            // `import { type A }`: this name only
                                            let kind = match has_child_kind(spec, "type") {
                                                true => import_kind(true),
                                                false => statement,
                                            };
                                            self.imports.push(ImportFact {
                                                line,
                                                kind: kind.into(),
                                                module: module.clone(),
                                                name,
                                                alias,
                                            });
                                        }
                                    }
                                    _ => {}
                                }
                            }
                        }
                        "import_require_clause" => {
                            let module = ch
                                .child_by_field_name("source")
                                .map(|s| strip_quotes(self.text(s)))
                                .unwrap_or_default();
                            let mut c2 = ch.walk();
                            let alias = ch
                                .named_children(&mut c2)
                                .find(|n| n.kind() == "identifier")
                                .map(|n| self.text(n).to_string());
                            any = true;
                            self.imports.push(ImportFact {
                                line,
                                kind: "require".into(),
                                module,
                                name: None,
                                alias,
                            });
                        }
                        _ => {}
                    }
                }
                if !any && let Some(module) = source {
                    self.imports.push(ImportFact {
                        line,
                        kind: statement.into(),
                        module,
                        name: None,
                        alias: None,
                    });
                }
            }
            (l, "export_statement") if l.is_js_family() => {
                let Some(src) = node.child_by_field_name("source") else {
                    return;
                };
                let module = strip_quotes(self.text(src));
                // `export type { A } from` re-exports a type only
                let reexport = match has_child_kind(node, "type") {
                    true => "reexport_type",
                    false => "reexport",
                };
                let mut c = node.walk();
                let mut any = false;
                for ch in node.named_children(&mut c) {
                    match ch.kind() {
                        "export_clause" => {
                            let mut c2 = ch.walk();
                            for spec in ch.named_children(&mut c2) {
                                if spec.kind() != "export_specifier" {
                                    continue;
                                }
                                any = true;
                                self.imports.push(ImportFact {
                                    line,
                                    kind: reexport.into(),
                                    module: module.clone(),
                                    name: spec
                                        .child_by_field_name("name")
                                        .map(|n| strip_quotes(self.text(n))),
                                    alias: spec
                                        .child_by_field_name("alias")
                                        .map(|n| strip_quotes(self.text(n))),
                                });
                            }
                        }
                        "namespace_export" => {
                            any = true;
                            let mut c2 = ch.walk();
                            let alias = ch
                                .named_children(&mut c2)
                                .next()
                                .map(|n| strip_quotes(self.text(n)));
                            self.imports.push(ImportFact {
                                line,
                                kind: "reexport_all".into(),
                                module: module.clone(),
                                name: Some("*".into()),
                                alias,
                            });
                        }
                        _ => {}
                    }
                }
                if !any {
                    self.imports.push(ImportFact {
                        line,
                        kind: "reexport_all".into(),
                        module,
                        name: Some("*".into()),
                        alias: None,
                    });
                }
            }
            (l, "call_expression") if l.is_js_family() => {
                let Some(f) = node.child_by_field_name("function") else {
                    return;
                };
                let dynamic = f.kind() == "import";
                if !(dynamic || (f.kind() == "identifier" && self.text(f) == "require")) {
                    return;
                }
                let Some(args) = node.child_by_field_name("arguments") else {
                    return;
                };
                let mut c = args.walk();
                let Some(first) = args.named_children(&mut c).next() else {
                    return;
                };
                if first.kind() != "string" {
                    return;
                }
                // a `require` inside a function runs when the function does
                let kind = match (dynamic, self.in_callable()) {
                    (true, _) => "dynamic",
                    (false, true) => "require_local",
                    (false, false) => "require",
                };
                self.imports.push(ImportFact {
                    line,
                    kind: kind.into(),
                    module: strip_quotes(self.text(first)),
                    name: None,
                    alias: None,
                });
            }
            (Lang::Go, "import_spec") => {
                let Some(path) = node.child_by_field_name("path") else {
                    return;
                };
                let module = strip_quotes(self.text(path));
                let alias = node
                    .child_by_field_name("name")
                    .map(|n| self.text(n).to_string());
                let name = module.rsplit('/').next().map(str::to_string);
                self.imports.push(ImportFact {
                    line,
                    kind: "import".into(),
                    module,
                    name,
                    alias,
                });
            }
            (Lang::Rust, "use_declaration") => {
                let kind = if has_child_kind(node, "visibility_modifier") {
                    "reexport"
                } else {
                    "use"
                };
                if let Some(arg) = node.child_by_field_name("argument") {
                    let start = self.imports.len();
                    self.rust_use_tree(arg, "", kind, line);
                    // inside an inline module the rows are read from the file's module
                    for i in start..self.imports.len() {
                        if let Some(m) = self.rust_file_path(&self.imports[i].module) {
                            self.imports[i].module = m;
                        }
                    }
                }
            }
            (Lang::Rust, "extern_crate_declaration") => {
                if let Some((_, name)) = self.name_of(node, "name") {
                    self.imports.push(ImportFact {
                        line,
                        kind: "extern_crate".into(),
                        module: name,
                        name: None,
                        alias: None,
                    });
                }
            }
            _ => {}
        }
    }

    /// The value of a `#[path = "..."]` attribute among the attributes directly above
    /// `item` (its preceding sibling attributes and comments).
    fn rust_path_attribute(&self, item: Node<'_>) -> Option<String> {
        let mut prev = item.prev_sibling();
        while let Some(p) = prev {
            match p.kind() {
                "attribute_item" => {
                    let text = self.text(p);
                    let inner = text.strip_prefix("#[")?.strip_suffix(']')?.trim();
                    if let Some(rest) = inner.strip_prefix("path")
                        && let Some(value) = rest.trim_start().strip_prefix('=')
                    {
                        return path_attribute_value(value);
                    }
                }
                "line_comment" | "block_comment" => {}
                _ => return None,
            }
            prev = p.prev_sibling();
        }
        None
    }

    fn rust_use_tree(&mut self, n: Node<'_>, prefix: &str, kind: &str, line: u32) {
        let join = |a: &str, b: &str| {
            if a.is_empty() {
                b.to_string()
            } else if b.is_empty() {
                a.to_string()
            } else {
                format!("{a}::{b}")
            }
        };
        match n.kind() {
            "scoped_use_list" => {
                let path = n
                    .child_by_field_name("path")
                    .map(|p| normalize_ws(self.text(p)))
                    .unwrap_or_default();
                let full = join(prefix, &path);
                if let Some(list) = n.child_by_field_name("list") {
                    self.rust_use_tree(list, &full, kind, line);
                }
            }
            "use_list" => {
                let mut c = n.walk();
                let items: Vec<Node<'_>> = n.named_children(&mut c).collect();
                for it in items {
                    self.rust_use_tree(it, prefix, kind, line);
                }
            }
            "use_as_clause" => {
                let path = n
                    .child_by_field_name("path")
                    .map(|p| normalize_ws(self.text(p)))
                    .unwrap_or_default();
                let alias = n
                    .child_by_field_name("alias")
                    .map(|a| self.text(a).to_string());
                let full = join(prefix, &path);
                let (module, name) = match full.rsplit_once("::") {
                    Some((m, nm)) => (m.to_string(), nm.to_string()),
                    None => (String::new(), full.clone()),
                };
                self.imports.push(ImportFact {
                    line,
                    kind: kind.into(),
                    module,
                    name: Some(name),
                    alias,
                });
            }
            "use_wildcard" => {
                let text = normalize_ws(self.text(n));
                let path = text
                    .trim_end_matches('*')
                    .trim_end_matches("::")
                    .to_string();
                self.imports.push(ImportFact {
                    line,
                    kind: kind.into(),
                    module: join(prefix, &path),
                    name: Some("*".into()),
                    alias: None,
                });
            }
            _ => {
                let full = join(prefix, &normalize_ws(self.text(n)));
                let (module, name) = match full.rsplit_once("::") {
                    Some((m, nm)) => (m.to_string(), nm.to_string()),
                    None => (String::new(), full.clone()),
                };
                self.imports.push(ImportFact {
                    line,
                    kind: kind.into(),
                    module,
                    name: Some(name),
                    alias: None,
                });
            }
        }
    }

    /// The walked facts, and the file-level decisions left to the caller
    /// ([`FileLevel::apply`]).
    fn finish(self) -> (FileFacts, FileLevel) {
        let facts = FileFacts {
            engine: "tree_sitter".into(),
            parse_errors: self.parse_errors,
            invalid_utf8: false,
            symbols_truncated: self.truncated || self.refs_truncated,
            lexical_fallback: false,
            nesting_truncated: self.nesting_truncated,
            segmented: false,
            partial_lexical: false,
            line_count: 0,
            names: self.names,
            symbols: self.symbols,
            refs: self.refs,
            imports: self.imports,
            chunks: Vec::new(),
        };
        let level = FileLevel {
            go_receivers: self.go_receivers,
            exported_names: self.exported_names,
        };
        (facts, level)
    }
}

fn self_parent_or(node: Node<'_>) -> Node<'_> {
    match node.parent() {
        Some(p)
            if matches!(
                p.kind(),
                "type_declaration" | "const_declaration" | "var_declaration"
            ) =>
        {
            p
        }
        _ => node,
    }
}

// ---------------------------------------------------------------------------
// Body hashes (C-CLASSES): what a symbol's code is, apart from its layout and comments
// ---------------------------------------------------------------------------

/// Separates the tokens a body hash reads.
const BODY_SEP: u8 = 0x1F;
/// Closes a syntax node in a body hash (its kind opened it).
const BODY_CLOSE: u8 = 0x1E;

/// [`extract`], plus one body hash per symbol when the file was parsed with its grammar
/// (None when it was extracted lexically). Only the diff-to-symbol changeset calls this:
/// the index build calls [`extract`], which never computes them, and no body hash is
/// stored, so the index and the fact cache are unchanged.
pub fn extract_with_body_hashes(
    lang: Lang,
    text: &str,
    invalid_utf8: bool,
    bounds: ParseBounds,
) -> (FileFacts, Option<Vec<u64>>) {
    let extras = Extras {
        body_hashes: true,
        index_facts: true,
    };
    extract_impl(lang, text, invalid_utf8, bounds, extras)
}

/// The symbols and imports of [`extract_with_bounds`], and with `body_hashes` the
/// symbols' body hashes, without the references, the complexity metrics
/// (`SymbolFact::metrics` stays 0) or the chunk plan: for a reader of symbols and
/// signatures alone (change tracking), which then skips the metrics' walk of the tree
/// and the references' upkeep. The symbols are those [`extract_with_bounds`] gives under
/// the same bounds. Never stored in the index.
pub fn extract_symbols(
    lang: Lang,
    text: &str,
    invalid_utf8: bool,
    bounds: ParseBounds,
    body_hashes: bool,
) -> (FileFacts, Option<Vec<u64>>) {
    let extras = Extras {
        body_hashes,
        index_facts: false,
    };
    extract_impl(lang, text, invalid_utf8, bounds, extras)
}

/// One FNV-1a-64 body hash per symbol of `symbols`, from a fresh parse whose tree is
/// dropped before returning; None when the grammar does not parse the text. A symbol's
/// span runs from the start of its first line (`start_line`, which takes in its doc
/// comments, attributes and decorators) to its end byte.
///
/// The hash reads the span's syntax in order, with `0x1F` after every token:
/// - the text of every leaf token, and of every string or character literal whole (so
///   the whitespace inside a literal counts);
/// - the kind of every named node with children inside the span when it opens, and
///   `0x1E` when it closes, so a statement moved out of a block (a Python dedent) changes the hash
///   although its tokens do not;
/// - any non-blank text between tokens that no leaf covers, split on whitespace.
///
/// It skips comments (JS/TS JSDoc and Rust `///` doc comments are comments), Rust
/// `#[doc]` attributes, Python line continuations and a Python docstring (the first
/// statement of a function or class body when it is a lone string), except a docstring
/// holding a doctest (`>>>`), which a test runner executes. A directive comment, which a
/// compiler or checker reads, is a token like code: Go `//go:` directives (`go:embed`,
/// `go:linkname`, `go:noinline`, ...), `//export`, `//line` and `// +build` lines and
/// comments holding cgo `#cgo` or `#include` lines; TS/JS `@ts-` pragmas and `///
/// <reference` lines; Python `# type:` comments. Whitespace between tokens is never
/// read. So a comment, docstring or indentation edit leaves the hash unchanged, and any
/// edit to code or a directive changes it.
///
/// Memory invalidation (`api-go/internal/workspaceops/memory_invalidation.go`, baseline
/// kind `symbol_body`) deliberately hashes the declaration's raw lines instead: a memory
/// may quote a comment or docstring, so for memory any byte edit is drift, while for
/// change impact a comment or layout edit is cosmetic.
pub fn body_hashes(lang: Lang, text: &str, symbols: &[SymbolFact]) -> Option<Vec<u64>> {
    let mut parser = Parser::new();
    parser.set_language(&lang.grammar()?).ok()?;
    let tree = parser.parse(text, None)?;
    drop(parser);
    Some(body_hashes_of(
        lang,
        text.as_bytes(),
        tree.root_node(),
        symbols,
    ))
}

/// [`body_hashes`] over a tree already parsed from `src` (the extractor's own).
pub(crate) fn body_hashes_of(
    lang: Lang,
    src: &[u8],
    root: Node<'_>,
    symbols: &[SymbolFact],
) -> Vec<u64> {
    let starts = chunks::line_starts(src);
    symbols
        .iter()
        .map(|s| {
            // from the start of its first line, so the attributes, decorators and
            // annotations above the declaration count (doc comments are skipped)
            let line = starts
                .get(s.start_line.saturating_sub(1) as usize)
                .map_or(s.start_byte, |&b| b.min(s.start_byte));
            let end = (s.end_byte as usize).min(src.len());
            body_hash(lang, src, root, line as usize, end)
        })
        .collect()
}

/// FNV-1a-64 over the tokens of a body.
struct BodyHasher {
    h: u64,
    /// The byte up to which the source has been read (tokens, skipped trivia, gaps).
    read: usize,
    end: usize,
}

impl BodyHasher {
    fn bytes(&mut self, b: &[u8]) {
        for &x in b {
            self.h ^= u64::from(x);
            self.h = self.h.wrapping_mul(0x0100_0000_01b3);
        }
    }

    fn token(&mut self, b: &[u8]) {
        self.bytes(b);
        self.bytes(&[BODY_SEP]);
    }

    /// Read the text between the last token and `to` that no leaf covers: blank in
    /// every grammar but a few node kinds that keep text outside their children.
    fn gap(&mut self, src: &[u8], to: usize) {
        let to = to.min(self.end);
        if to > self.read {
            for w in src[self.read..to].split(|b| b.is_ascii_whitespace()) {
                if !w.is_empty() {
                    self.token(w);
                }
            }
            self.read = to;
        }
    }

    fn leaf(&mut self, src: &[u8], n: Node<'_>) {
        self.gap(src, n.start_byte());
        let (a, b) = (n.start_byte().max(self.read), n.end_byte().min(self.end));
        if b > a {
            self.token(&src[a..b]);
        } else {
            self.token(&[]);
        }
        self.read = self.read.max(b);
    }

    fn skip(&mut self, src: &[u8], n: Node<'_>) {
        self.gap(src, n.start_byte());
        self.read = self.read.max(n.end_byte().min(self.end));
    }
}

/// A literal read whole, whitespace included.
fn is_literal(kind: &str) -> bool {
    kind.contains("string") || kind.contains("char_literal") || kind.contains("heredoc")
}

/// What a body hash skips: comments but directives, Rust doc attributes, Python line
/// continuations and docstrings without a doctest.
fn is_body_trivia(lang: Lang, src: &[u8], n: Node<'_>) -> bool {
    let kind = n.kind();
    if kind.contains("comment") {
        return !is_directive_comment(lang, &src[n.byte_range()]);
    }
    match lang {
        Lang::Rust if matches!(kind, "attribute_item" | "inner_attribute_item") => {
            let t = &src[n.byte_range()];
            let t = t.strip_prefix(b"#").unwrap_or(t);
            let t = t.strip_prefix(b"!").unwrap_or(t);
            let t = t.strip_prefix(b"[").unwrap_or(t);
            let t = t.trim_ascii_start();
            t.starts_with(b"doc")
                && !t
                    .get(3)
                    .is_some_and(|c| c.is_ascii_alphanumeric() || *c == b'_')
        }
        Lang::Python => kind == "line_continuation" || is_python_docstring(src, n),
        _ => false,
    }
}

/// A comment a compiler, linker or checker reads (see [`body_hashes`]): hashed as code.
fn is_directive_comment(lang: Lang, text: &[u8]) -> bool {
    let has = |needle: &[u8]| text.windows(needle.len()).any(|w| w == needle);
    match lang {
        Lang::Go => {
            text.starts_with(b"//go:")
                || text.starts_with(b"//export ")
                || text.starts_with(b"//line ")
                || text.starts_with(b"/*line ")
                || text.starts_with(b"// +build")
                || has(b"#cgo")
                || has(b"#include")
        }
        l if l.is_js_family() => has(b"@ts-") || text.starts_with(b"/// <reference"),
        Lang::Python => text
            .strip_prefix(b"#")
            .is_some_and(|t| t.trim_ascii_start().starts_with(b"type:")),
        _ => false,
    }
}

/// The first statement of a function or class body when it is a lone string without a
/// doctest.
fn is_python_docstring(src: &[u8], n: Node<'_>) -> bool {
    if n.kind() != "expression_statement" || n.named_child_count() != 1 {
        return false;
    }
    if !n
        .named_child(0)
        .is_some_and(|c| matches!(c.kind(), "string" | "concatenated_string"))
    {
        return false;
    }
    let Some(block) = n.parent().filter(|p| p.kind() == "block") else {
        return false;
    };
    if block.named_child(0).map(|c| c.id()) != Some(n.id()) {
        return false;
    }
    if !block
        .parent()
        .is_some_and(|d| matches!(d.kind(), "function_definition" | "class_definition"))
    {
        return false;
    }
    !src[n.byte_range()].windows(3).any(|w| w == b">>>")
}

/// A named node inside the span opens and closes in the hash; one reaching past it (the
/// file, or a block a comment line widened the span into) is context, not content.
fn structural(n: Node<'_>, start: usize, end: usize) -> bool {
    n.is_named() && n.start_byte() >= start && n.end_byte() <= end
}

/// The body hash of the bytes `start..end` (see [`body_hashes`]).
fn body_hash(lang: Lang, src: &[u8], root: Node<'_>, start: usize, end: usize) -> u64 {
    let mut h = BodyHasher {
        h: 0xcbf2_9ce4_8422_2325,
        read: start,
        end,
    };
    if end <= start {
        return h.h;
    }
    let top = root.descendant_for_byte_range(start, end).unwrap_or(root);
    let mut c = top.walk();
    let mut depth = 0usize;
    'walk: loop {
        let n = c.node();
        let overlaps = n.start_byte() < end && n.end_byte() > start;
        if overlaps {
            if is_body_trivia(lang, src, n) {
                h.skip(src, n);
            } else if n.child_count() == 0 || is_literal(n.kind()) {
                h.leaf(src, n);
            } else {
                h.gap(src, n.start_byte());
                if structural(n, start, end) {
                    h.token(n.kind().as_bytes());
                }
                if c.goto_first_child() {
                    depth += 1;
                    continue 'walk;
                }
            }
        }
        // the next node: a sibling, or close the parents left
        loop {
            if depth == 0 {
                break 'walk;
            }
            if c.goto_next_sibling() {
                continue 'walk;
            }
            c.goto_parent();
            depth -= 1;
            let p = c.node();
            h.gap(src, p.end_byte());
            if structural(p, start, end) {
                h.token(&[BODY_CLOSE]);
            }
        }
    }
    h.gap(src, end);
    h.h
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;

    use super::*;

    #[test]
    fn inline_module_paths_are_spelled_from_the_file_module() {
        let at = |path: &str, mods: &[&str]| {
            let mods: Vec<String> = mods.iter().map(|m| m.to_string()).collect();
            rust_module_path(path, &mods)
        };
        // a file-level `mod tests { ... }`: `super` is the file's own module
        assert_eq!(at("super", &["tests"]).as_deref(), Some("self"));
        assert_eq!(
            at("super::helper", &["tests"]).as_deref(),
            Some("self::helper")
        );
        assert_eq!(
            at("super::super::origin", &["tests"]).as_deref(),
            Some("super::origin")
        );
        assert_eq!(at("super :: super", &["tests"]).as_deref(), Some("super"));
        // `self` stays in the innermost inline module
        assert_eq!(
            at("self::setup", &["tests"]).as_deref(),
            Some("self::tests::setup")
        );
        assert_eq!(at("self", &["tests"]).as_deref(), Some("self::tests"));
        // two inline modules deep: one `super` reaches the outer one, two the file's
        assert_eq!(at("super::x", &["a", "a.b"]).as_deref(), Some("self::a::x"));
        assert_eq!(at("super", &["a", "a.b"]).as_deref(), Some("self::a"));
        assert_eq!(
            at("self::x", &["a", "a.b"]).as_deref(),
            Some("self::a::b::x")
        );
        assert_eq!(
            at("super::super::x", &["a", "a.b"]).as_deref(),
            Some("self::x")
        );
        assert_eq!(
            at("super::super::super::x", &["a", "a.b"]).as_deref(),
            Some("super::x")
        );
        // a module inside a function body keeps its qualified name
        assert_eq!(
            at("self::x", &["f.inner"]).as_deref(),
            Some("self::f::inner::x")
        );
        // no leading `self` or `super`, or at file level: unchanged
        assert_eq!(at("superb::x", &["tests"]), None);
        assert_eq!(at("selfish::x", &["tests"]), None);
        assert_eq!(at("crate::a::super_x", &["tests"]), None);
        assert_eq!(at("super::x", &[]), None);
        assert_eq!(at("self::x", &[]), None);
    }

    #[test]
    fn path_attributes_take_plain_and_raw_strings() {
        assert_eq!(
            path_attribute_value(" \"gen/a.rs\"").as_deref(),
            Some("gen/a.rs")
        );
        assert_eq!(
            path_attribute_value("r\"gen/a.rs\"").as_deref(),
            Some("gen/a.rs")
        );
        assert_eq!(
            path_attribute_value("r#\"gen/a.rs\"#").as_deref(),
            Some("gen/a.rs")
        );
        assert_eq!(path_attribute_value("r#\"gen/a.rs\""), None);
        assert_eq!(path_attribute_value("\"\""), None);
        assert_eq!(path_attribute_value("concat!(\"a\")"), None);
    }

    #[test]
    fn rust_paths_inside_inline_modules_are_read_from_the_file_module() {
        let src = "use super::outer;\n\
                   fn helper() {}\n\
                   #[path = r\"gen/a.rs\"]\nmod gen;\n\
                   #[cfg(test)]\n\
                   mod tests {\n\
                       use super::*;\n\
                       use super::super::origin;\n\
                       use self::local::thing;\n\
                       fn t() { super::helper(); super::super::origin(); self::setup(); }\n\
                   }\n\
                   mod imp {\n\
                       pub struct Foo;\n\
                       impl Foo { fn len(&self) -> usize { self.size() + super::len(self) } }\n\
                   }\n\
                   mod a { mod b { use super::x; fn f() { super::x(); } } }\n\
                   impl Bar { fn g(&self) { self::helper(); } }\n";
        let (facts, ..) =
            extract_tree_sitter_with(Lang::Rust, src, None, Extras::INDEX).expect("parsed");
        let rows: Vec<(&str, Option<&str>)> = facts
            .imports
            .iter()
            .map(|i| (i.module.as_str(), i.name.as_deref()))
            .collect();
        assert!(rows.contains(&("super", Some("outer"))), "{rows:?}");
        assert!(rows.contains(&("gen", Some("gen/a.rs"))), "{rows:?}");
        assert!(rows.contains(&("self", Some("*"))), "{rows:?}");
        assert!(rows.contains(&("super", Some("origin"))), "{rows:?}");
        assert!(
            rows.contains(&("self::tests::local", Some("thing"))),
            "{rows:?}"
        );
        assert!(rows.contains(&("self::a", Some("x"))), "{rows:?}");
        let quals: BTreeMap<&str, Vec<&str>> =
            facts.refs.iter().fold(BTreeMap::new(), |mut m, r| {
                if let Some(q) = r.qual_idx() {
                    m.entry(facts.names[r.name_idx()].as_str())
                        .or_default()
                        .push(facts.names[q].as_str());
                }
                m
            });
        // `super::helper()` in `mod tests` and `super::len(self)` in an impl inside
        // `mod imp` name the file's module, never the receiver; so does `self::helper()`
        // in a file-level impl. `self.size()` is the receiver.
        let only = |name: &str, q: &str| {
            let got = quals.get(name).cloned().unwrap_or_default();
            assert!(
                !got.is_empty() && got.iter().all(|g| *g == q),
                "{name}: {quals:?}"
            );
        };
        only("helper", RUST_SELF_MODULE);
        assert_eq!(quals["helper"].len(), 2, "{quals:?}");
        only("len", RUST_SELF_MODULE);
        only("size", "self");
        only("origin", "super");
        only("setup", "self.tests");
        only("x", "self.a");
    }
}
