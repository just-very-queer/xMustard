// SPDX-License-Identifier: MIT
// Copyright (c) 2022 Herrington Darkholme
// Copyright (c) 2026 xMustard contributors
//
// The parse-a-byte-range call sequence ([`parse_window`]: `Parser::reset`, then
// `Parser::set_included_ranges`, then `Parser::parse` of the whole text) is
// re-expressed from ast-grep (https://github.com/ast-grep/ast-grep),
// crates/core/src/tree_sitter/mod.rs (`parse_lang` and `Root::get_injections`), at
// upstream commit 2533449 (2026-09-28); see NOTICE and third_party/ast-grep/LICENSE.
// Changes made by xMustard contributors: one parser is reused across the windows of one
// file instead of a thread-local cache per language, the included ranges are a
// file's prelude and one window of its top-level units rather than a language
// injection, and everything else in this file (cut points, windows, the merge) is
// xMustard's own. Preferring shallow, blank-line cut points is an idea from CocoIndex
// (rust/ops_text/src/split/recursive.rs); no CocoIndex code is used here.

//! Segmented parsing of large grammar files (G-SEGPARSE).
//!
//! A grammar file past `max_parse_bytes` (and up to `max_segmented_bytes`) is not given
//! to tree-sitter whole, whose tree costs about 30 bytes per source byte. Instead:
//!
//! 1. **Cut points.** One lexical pass ([`lexical::blank_with_multiline_spans`], the
//!    fallback extractor's comment and literal scanner) blanks comments and literals;
//!    bracket depth is tracked on the blanked text. A cut goes before a line that starts
//!    a new top-level unit: bracket depth 0 (and preprocessor depth 0 in C, C++ and C#),
//!    not inside a literal or comment, after a line that ends a statement in the
//!    language's terms, never after an attribute or decorator, never before a
//!    continuation (`else`, `.method()`, an operator). Comment lines directly above the
//!    unit move with it, so a declaration keeps its doc comment. Python, Go, Kotlin and
//!    Swift cut only before column-0 code; Ruby and Bash only before their top-level
//!    keywords. JavaScript never cuts before a line opening with `(`, `[` or a template
//!    unless a `;` ended the line before.
//! 2. **Windows.** Units are packed greedily into windows of at most [`WINDOW_BYTES`]
//!    and [`WINDOW_TOKENS`], preferring to end a window at a blank line; one unit
//!    larger than that is a window of its own, up to the whole-file guards
//!    (`max_parse_bytes` with the prelude, `MAX_PARSE_TOKENS`). The prelude
//!    (the leading package, namespace and import units, at most [`MAX_PRELUDE_BYTES`]
//!    from its first code line; a header comment above it is not repeated) is parsed
//!    again before every later window through `set_included_ranges`, so every window
//!    sees the file's opening (PHP needs its `<?php`); its facts come from the first
//!    window only. Coordinates stay file-global.
//! 3. **Per window,** one parser, `reset` between windows: the tree is extracted with
//!    the file's own extractor and dropped before the next window is parsed. A window
//!    past the parse guards, or whose tree the hazard scan finds unfit, is extracted
//!    lexically for its byte range only; a window of comments alone is skipped.
//! 4. **Merge.** Symbol, name and container indices continue across windows; the
//!    file-level decisions (Go receivers, `export { }` clauses) run once over the merged
//!    facts, and UID suffixes and chunks are assigned once per file by the caller. The
//!    repeated prelude is not deduplicated after the fact: a later window's extractor
//!    skips the root's children inside the prelude range, so its facts come from the
//!    first window only, as they would from a whole-file walk.
//!
//! Peak parse memory is one window's tree; the file's facts are held whole, and each
//! window's tree is dropped before its facts join them. Against the lexical path this
//! costs about one window's tree in dirty memory (measured on reference-dense files at
//! `MAX_REFS_PER_FILE`, Linux, release: the live heap peaks the same, the allocator keeps
//! the tree's pages); `tests/index_build.rs` bounds it.

use std::collections::HashMap;

use tree_sitter::{Node, Parser, Point, Range, Tree};

use super::super::deadguard::TypeChecking;
use super::super::facts::{FileFacts, RefFact, SymbolFact};
use super::super::lexical;
use super::super::metrics::Breakdown;
use super::super::retained::TrackedTree;
use super::super::testkind::{self, TestClass};
use super::{
    Extractor, FileLevel, Lang, MAX_PARSE_TOKENS, MAX_REFS_PER_FILE, MAX_SYMBOLS_PER_FILE,
    ParseLimit, attach_go_receivers, hazards, scan_limit, tags, walk_tree,
};

/// Largest window body: well inside the 64 KiB a whole-file parse may take, with room
/// for the prelude.
pub const WINDOW_BYTES: usize = 48 << 10;
/// Tokens a window is packed to: a quarter of the whole-file guard. A tree costs about
/// 200 bytes a token in dense code, so a window at the full guard holds a 5 MiB tree,
/// and a file of such windows holds one through its whole parse. Measured on the
/// 5,000-file build plus twenty token-heavy 512 KiB files (release, Linux): peak RSS
/// 25.8 MiB with windows packed to 24,000 tokens, 22.1 at 12,000, 20.2 at 6,000 (the
/// same tree extracted lexically: 20.2). One unit past it still gets a window of its
/// own, up to the whole-file guard: no parse is larger than one main already allows.
pub const WINDOW_TOKENS: usize = MAX_PARSE_TOKENS / 4;
/// Largest prelude repeated before every window after the first.
pub const MAX_PRELUDE_BYTES: usize = 8 << 10;

/// One window: a run of whole units.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct Window {
    pub start: usize,
    pub end: usize,
    /// Within the parse guards (bytes and tokens, prelude included; nesting).
    pub parse: bool,
    /// Blank lines and comments only: nothing to extract.
    pub trivia: bool,
    /// Refused by the nesting guard.
    pub nesting: bool,
    /// Holds a unit past the prelude that is not trivia: a window whose parse adds
    /// declarations of its own.
    pub body: bool,
}

/// How one file is parsed in windows.
#[derive(Debug)]
pub(crate) struct Plan {
    /// The prelude ends at `prelude_end`; 0 when there is none. A later window repeats
    /// `prelude_start..prelude_end`, from the prelude's first code line (a header
    /// comment above it is the first window's only), and skips `0..prelude_end`.
    pub prelude_end: usize,
    pub prelude_start: usize,
    pub windows: Vec<Window>,
    /// Byte offset of each line start, a trailing newline's end included.
    lines: Vec<usize>,
}

impl Plan {
    /// The prelude range a window after the first repeats, as a skip range for its
    /// extractor.
    fn skip(&self, w: &Window) -> Option<(usize, usize)> {
        (w.start > 0 && self.prelude_end > 0).then_some((0, self.prelude_end))
    }

    /// Whether the window's tree sees the file's opening (its first unit or the prelude).
    fn sees_start(&self, w: &Window) -> bool {
        w.start == 0 || self.skip(w).is_some()
    }

    fn point(&self, byte: usize) -> Point {
        let row = self.lines.partition_point(|&s| s <= byte).saturating_sub(1);
        Point {
            row,
            column: byte - self.lines.get(row).copied().unwrap_or(0),
        }
    }

    fn range(&self, start: usize, end: usize) -> Range {
        Range {
            start_byte: start,
            end_byte: end,
            start_point: self.point(start),
            end_point: self.point(end),
        }
    }

    /// The included ranges of a window: the prelude, then the window.
    fn ranges(&self, w: &Window) -> Vec<Range> {
        let mut r = Vec::with_capacity(2);
        if let Some((_, b)) = self.skip(w) {
            r.push(self.range(self.prelude_start, b));
        }
        r.push(self.range(w.start, w.end));
        r
    }

    /// The text of 1-based line `line`, its newline included.
    fn line_text<'t>(&self, text: &'t str, line: u32) -> &'t str {
        let at = |row: usize| self.lines.get(row).copied().unwrap_or(text.len());
        let row = (line as usize).saturating_sub(1);
        text.get(at(row)..at(row + 1)).unwrap_or("")
    }

    /// The 1-based line `byte` (a line start) begins.
    fn line_of(&self, byte: usize) -> u32 {
        self.point(byte).row as u32 + 1
    }
}

/// Parse `text` restricted to `ranges`: positions in the tree stay file-global.
pub(crate) fn parse_window(parser: &mut Parser, text: &str, ranges: &[Range]) -> Option<Tree> {
    // a failed parse can leave resumable state behind; every window starts clean
    parser.reset();
    parser.set_included_ranges(ranges).ok()?;
    parser.parse(text, None)
}

// ---------------------------------------------------------------------------------------
// Cut points
// ---------------------------------------------------------------------------------------

/// One line, as the cut-point rules read it.
#[derive(Clone, Copy, Default)]
struct Line {
    start: usize,
    /// Whitespace only in the source.
    blank: bool,
    /// Holds code once comments and literals are blanked.
    code: bool,
    /// Starts strictly inside a literal or comment that spans lines.
    in_literal: bool,
    /// Bracket depth (plus preprocessor-conditional depth) at the line start is 0.
    top: bool,
}

/// Statement-end rules by language family.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Family {
    /// `;` or `}` ends a statement (Rust, C, C++, Java, C#, PHP).
    Semi,
    /// A newline ends a statement after a value (Go, Kotlin, Swift).
    Newline,
    /// `;` or `}`, or automatic semicolon insertion before a declaration (JS, TS).
    Js,
    Python,
    Ruby,
    Bash,
}

fn family(lang: Lang) -> Family {
    match lang {
        Lang::Go | Lang::Kotlin | Lang::Swift => Family::Newline,
        Lang::TypeScript | Lang::Tsx | Lang::JavaScript => Family::Js,
        Lang::Python => Family::Python,
        Lang::Ruby => Family::Ruby,
        Lang::Bash => Family::Bash,
        Lang::Rust | Lang::C | Lang::Cpp | Lang::Java | Lang::CSharp | Lang::Php => Family::Semi,
    }
}

fn is_word(c: u8) -> bool {
    c.is_ascii_alphanumeric() || c == b'_' || c == b'$'
}

/// The first word of `s` (after leading blanks).
fn first_word(s: &[u8]) -> &[u8] {
    let s = s.trim_ascii_start();
    let n = s.iter().position(|&c| !is_word(c)).unwrap_or(s.len());
    &s[..n]
}

/// Words that continue the statement before them when they start a line.
const CONTINUATION_WORDS: &[&[u8]] = &[
    b"else",
    b"catch",
    b"finally",
    b"while",
    b"where",
    b"as",
    b"satisfies",
    b"extends",
    b"implements",
    b"throws",
    b"instanceof",
    b"in",
    b"of",
    b"elif",
    b"except",
    b"then",
    b"do",
    b"and",
    b"or",
    b"rescue",
    b"ensure",
    b"when",
];

/// Kotlin words that continue a property declaration when they start a line: its
/// accessors and its delegate.
const KOTLIN_CONTINUATION_WORDS: &[&[u8]] = &[b"get", b"set", b"by"];

/// Characters that continue the statement before them when they start a line.
const CONTINUATION_CHARS: &[u8] = b".,?:&|+-*/%=)]}{><!^~";

/// Declaration keywords after which JavaScript's automatic semicolon insertion ends the
/// statement before.
const JS_DECLARATION_WORDS: &[&[u8]] = &[
    b"export",
    b"import",
    b"function",
    b"class",
    b"const",
    b"let",
    b"var",
    b"interface",
    b"type",
    b"enum",
    b"declare",
    b"async",
    b"abstract",
    b"namespace",
    b"module",
];

/// Ruby top-level keywords a unit may start with.
const RUBY_UNIT_WORDS: &[&[u8]] = &[b"class", b"module", b"def", b"require", b"require_relative"];

/// The first words of a prelude line, by language.
fn prelude_words(lang: Lang) -> &'static [&'static [u8]] {
    match lang {
        Lang::Rust => &[b"use", b"extern"],
        Lang::Go => &[b"package", b"import"],
        Lang::TypeScript | Lang::Tsx | Lang::JavaScript => &[b"import"],
        Lang::Python => &[b"import", b"from"],
        Lang::Java | Lang::Kotlin => &[b"package", b"import"],
        Lang::Swift => &[b"import"],
        Lang::CSharp => &[b"using", b"namespace", b"extern"],
        Lang::C => &[],
        Lang::Cpp => &[b"using", b"import"],
        Lang::Php => &[
            b"namespace",
            b"use",
            b"require",
            b"require_once",
            b"include",
            b"include_once",
            b"declare",
        ],
        Lang::Ruby => &[b"require", b"require_relative"],
        Lang::Bash => &[],
    }
}

/// Whether a line (blanked) that starts at depth 0 opens an attribute, annotation or
/// decorator, which belongs to the declaration after it.
fn is_attribute(lang: Lang, t: &[u8]) -> bool {
    let t = t.trim_ascii_start();
    match lang {
        Lang::Rust | Lang::Php => t.starts_with(b"#[") || t.starts_with(b"#!["),
        Lang::CSharp => t.starts_with(b"["),
        Lang::C | Lang::Cpp => t.starts_with(b"[["),
        Lang::Bash | Lang::Go | Lang::Ruby => false,
        _ => t.starts_with(b"@") && !t.starts_with(b"@interface"),
    }
}

/// Whether a code line (blanked) at depth 0 is part of the prelude.
fn is_prelude_line(lang: Lang, t: &[u8]) -> bool {
    let t = t.trim_ascii();
    match lang {
        Lang::Rust if t.starts_with(b"#!") => return true,
        Lang::C | Lang::Cpp if t.starts_with(b"#") => {
            let d = first_word(&t[1..]);
            return d == b"include" || d == b"pragma";
        }
        Lang::Php if t.starts_with(b"<?php") => return true,
        _ => {}
    }
    let mut w = first_word(t);
    let mut rest = &t[w.len()..];
    // Rust `pub use`, `pub(crate) use`
    if lang == Lang::Rust && w == b"pub" {
        rest = rest.trim_ascii_start();
        if rest.starts_with(b"(") {
            let close = rest
                .iter()
                .position(|&c| c == b')')
                .unwrap_or(rest.len() - 1);
            rest = &rest[close + 1..];
        }
        w = first_word(rest);
    }
    if !prelude_words(lang).contains(&w) {
        return false;
    }
    // a namespace with a body holds everything after it
    match (lang, w) {
        (Lang::CSharp | Lang::Php, b"namespace") => t.ends_with(b";"),
        _ => true,
    }
}

/// The last non-blank byte of `s` and its offset, if any.
fn last_byte(s: &[u8]) -> Option<(usize, u8)> {
    s.iter()
        .rposition(|c| !c.is_ascii_whitespace())
        .map(|i| (i, s[i]))
}

/// Whether the previous code line `p` (blanked, and as written) ends a statement, so a
/// unit may start at the line `l` (blanked, `l_raw` as written) after it.
fn ends_statement(lang: Lang, p_blank: &[u8], p_raw: &[u8], l: &[u8], l_raw: &[u8]) -> bool {
    let Some((at, last)) = last_byte(p_blank) else {
        return false;
    };
    // a literal blanked at the line's end is a value; a trailing comment is not, and the
    // last code byte decides (`a + // note` continues on the next line)
    let literal_end = last_byte(p_raw).is_some_and(|(raw_at, _)| raw_at > at) && {
        let tail = p_raw[at + 1..].trim_ascii_start();
        !(tail.starts_with(b"//") || tail.starts_with(b"/*"))
    };
    let value_end = |last: u8| {
        is_word(last)
            || matches!(last, b')' | b']' | b'}')
            || literal_end
            || (matches!(last, b'+' | b'-') && at > 0 && p_blank[at - 1] == last)
    };
    match family(lang) {
        Family::Semi => {
            matches!(last, b';' | b'}')
                || (matches!(lang, Lang::C | Lang::Cpp | Lang::CSharp)
                    && p_blank.trim_ascii_start().starts_with(b"#")
                    && last != b'\\')
                || (lang == Lang::Php && p_blank.trim_ascii() == b"<?php")
        }
        Family::Newline => last == b';' || value_end(last),
        Family::Js => {
            // a line opening with `(`, `[` or a template continues the one before it
            // (`}` then `(async () => {})()` is a call), unless a `;` ended it: JavaScript
            // inserts no semicolon there
            let opens_expression = matches!(l.trim_ascii_start().first(), Some(b'(' | b'['))
                || l_raw.trim_ascii_start().starts_with(b"`");
            last == b';'
                || (!opens_expression
                    && (last == b'}'
                        || (value_end(last)
                            && (JS_DECLARATION_WORDS.contains(&first_word(l))
                                || l.trim_ascii_start().starts_with(b"@")))))
        }
        Family::Python => last != b'\\' && last != b':' && last != b',',
        Family::Ruby => {
            let w = first_word(p_blank);
            !p_blank.first().is_some_and(|c| c.is_ascii_whitespace())
                && (w == b"end" || w == b"require" || w == b"require_relative")
        }
        Family::Bash => p_blank == b"}" || p_blank.trim_ascii_end() == b"}",
    }
}

/// Whether the code line `l` (blanked, `raw` as written) may start a unit in `lang`.
fn may_start_unit(lang: Lang, l: &[u8], raw: &[u8]) -> bool {
    let t = l.trim_ascii_start();
    let Some(&c) = t.first() else {
        return false;
    };
    let w = first_word(t);
    if CONTINUATION_CHARS.contains(&c) || CONTINUATION_WORDS.contains(&w) {
        // `@` and `#` never continue; `<?php` opens a PHP file
        return lang == Lang::Php && t.starts_with(b"<?php");
    }
    let column0 = raw.first().is_some_and(|c| !c.is_ascii_whitespace());
    match family(lang) {
        // gofmt, Kotlin and Swift style put top-level declarations at column 0; an
        // indented line after one continues it (a Kotlin accessor or `by` delegate)
        Family::Python => column0,
        Family::Newline => {
            column0 && !(lang == Lang::Kotlin && KOTLIN_CONTINUATION_WORDS.contains(&w))
        }
        Family::Ruby => column0 && RUBY_UNIT_WORDS.contains(&w),
        Family::Bash => {
            if !column0 {
                return false;
            }
            if w == b"function" {
                return true;
            }
            // `name()` / `name ()`
            let rest = t[w.len()..].trim_ascii_start();
            !w.is_empty() && rest.starts_with(b"()")
        }
        _ => true,
    }
}

/// A cut before a unit: its byte offset, and whether a blank line precedes it.
#[derive(Debug, Clone, Copy)]
struct Cut {
    at: usize,
    blank_before: bool,
}

/// The lines of `text` and the cut points between its top-level units. None when the
/// blanked text's brackets do not balance (a construct the scanner misread, or a file
/// that does not parse), when a PHP file leaves PHP mode, or when no cut exists.
fn cut_points(lang: Lang, text: &str) -> Option<(Vec<Line>, Vec<Cut>, Vec<u8>)> {
    let raw = text.as_bytes();
    let (blanked, spans) = lexical::blank_with_multiline_spans(text, lang);
    if lang == Lang::Php && blanked.windows(2).any(|w| w == b"?>") {
        return None;
    }
    let preproc = matches!(lang, Lang::C | Lang::Cpp | Lang::CSharp);
    let mut lines: Vec<Line> = Vec::with_capacity(raw.len() / 32 + 1);
    let (mut depth, mut pp) = (0i64, 0i64);
    let mut span_ix = 0usize;
    let mut covered_to = 0usize;
    let mut start = 0usize;
    while start < raw.len() {
        let end = raw[start..]
            .iter()
            .position(|&c| c == b'\n')
            .map_or(raw.len(), |p| start + p);
        while span_ix < spans.len() && spans[span_ix].0 < start {
            covered_to = covered_to.max(spans[span_ix].1);
            span_ix += 1;
        }
        let b = &blanked[start..end];
        let code = b.iter().any(|c| !c.is_ascii_whitespace());
        lines.push(Line {
            start,
            blank: raw[start..end].iter().all(|c| c.is_ascii_whitespace()),
            code,
            in_literal: covered_to > start,
            top: depth == 0 && pp == 0,
        });
        for &c in b {
            match c {
                b'{' | b'(' | b'[' => depth += 1,
                b'}' | b')' | b']' => {
                    depth -= 1;
                    if depth < 0 {
                        if lang != Lang::Bash {
                            return None;
                        }
                        // Bash `case` patterns close parentheses they never opened
                        depth = 0;
                    }
                }
                _ => {}
            }
        }
        if preproc && code {
            let t = b.trim_ascii_start();
            if let Some(d) = t.strip_prefix(b"#") {
                match first_word(d) {
                    b"if" | b"ifdef" | b"ifndef" => pp += 1,
                    b"endif" => pp = (pp - 1).max(0),
                    _ => {}
                }
            }
        }
        start = end + 1;
    }
    if depth != 0 || pp != 0 {
        return None;
    }
    let text_of = |i: usize| {
        let s = lines[i].start;
        let e = lines
            .get(i + 1)
            .map_or(raw.len(), |l| l.start.saturating_sub(1));
        (&blanked[s..e.max(s)], &raw[s..e.max(s)])
    };
    // the line where the multi-line span holding `line`'s start begins
    let span_start_line = |line: usize| -> Option<usize> {
        let at = lines[line].start;
        let k = spans.partition_point(|s| s.0 < at);
        let (a, _) = spans[..k].iter().rev().take(8).find(|s| s.1 > at)?;
        Some(lines.partition_point(|l| l.start <= *a).saturating_sub(1))
    };
    let mut cuts = Vec::new();
    let mut prev_code: Option<usize> = None;
    let mut after_attribute = false;
    for i in 0..lines.len() {
        let l = lines[i];
        if !l.code {
            continue;
        }
        let (lb, lr) = text_of(i);
        if let Some(p) = prev_code
            && l.top
            && !l.in_literal
            && !after_attribute
            && may_start_unit(lang, lb, lr)
        {
            let (pb, pr) = text_of(p);
            if ends_statement(lang, pb, pr, lb, lr) {
                // comment lines directly above the unit move with it; a JavaScript line
                // that opens with a template literal is not a comment but the tagged
                // template of the statement before it (`gql` then the template on its
                // own line), even when it blanks to nothing
                let mut at = i;
                let mut k = i;
                while k > p + 1 {
                    let c = lines[k - 1];
                    if c.blank || c.code {
                        break;
                    }
                    let template = matches!(family(lang), Family::Js)
                        && !c.in_literal
                        && text_of(k - 1).1.trim_ascii_start().starts_with(b"`");
                    if template {
                        break;
                    }
                    if c.in_literal {
                        match span_start_line(k - 1) {
                            Some(s) if s > p => {
                                k = s + 1;
                                continue;
                            }
                            _ => break,
                        }
                    }
                    k -= 1;
                    at = k;
                }
                let blank_before = at > 0 && lines[at - 1].blank;
                cuts.push(Cut {
                    at: lines[at].start,
                    blank_before,
                });
            }
        }
        if l.top && !l.in_literal {
            after_attribute = is_attribute(lang, lb);
        }
        prev_code = Some(i);
    }
    if cuts.is_empty() {
        return None;
    }
    Some((lines, cuts, blanked))
}

// ---------------------------------------------------------------------------------------
// Units and windows
// ---------------------------------------------------------------------------------------

#[derive(Debug, Clone, Copy)]
struct Unit {
    start: usize,
    end: usize,
    blank_before: bool,
    trivia: bool,
    prelude: bool,
    /// Start of the unit's first code line (comments above it move with the unit).
    code_start: usize,
    /// Tokens, or the guard the unit alone crosses.
    tokens: Result<usize, ParseLimit>,
}

/// The windows `text` is parsed in, each at most `min(WINDOW_BYTES, max_parse_bytes)`
/// with the prelude; None when the file has no usable cut points.
pub(crate) fn plan(lang: Lang, text: &str, max_parse_bytes: usize) -> Option<Plan> {
    let (lines, cuts, blanked) = cut_points(lang, text)?;
    let raw = text.as_bytes();
    let mut bounds: Vec<(usize, bool)> = vec![(0, false)];
    bounds.extend(cuts.iter().map(|c| (c.at, c.blank_before)));
    bounds.dedup_by_key(|b| b.0);
    let mut units = Vec::with_capacity(bounds.len());
    for (k, &(start, blank_before)) in bounds.iter().enumerate() {
        let end = bounds.get(k + 1).map_or(raw.len(), |b| b.0);
        let first = lines.partition_point(|l| l.start < start);
        let last = lines.partition_point(|l| l.start < end);
        let unit_lines = &lines[first..last];
        let trivia = unit_lines.iter().all(|l| !l.code);
        let prelude = !trivia
            && unit_lines.iter().enumerate().all(|(j, l)| {
                if !(l.code && l.top && !l.in_literal) {
                    return true;
                }
                let s = l.start;
                let e = unit_lines.get(j + 1).map_or(end, |n| n.start).min(end);
                is_prelude_line(lang, &blanked[s..e])
            });
        units.push(Unit {
            start,
            end,
            blank_before,
            trivia,
            prelude,
            code_start: unit_lines
                .iter()
                .find(|l| l.code)
                .map_or(start, |l| l.start),
            tokens: scan_limit(&raw[start..end], usize::MAX),
        });
    }
    drop(blanked);
    // the prelude: the leading prelude units (comments between them included), bounded
    // from its first code line, so a licence banner or generated header above the
    // `package` or first import neither counts against it nor is repeated
    let (mut prelude_start, mut prelude_end) = (0usize, 0usize);
    for u in &units {
        if !(u.prelude || u.trivia) {
            break;
        }
        if u.prelude {
            let from = match prelude_end {
                0 => u.code_start,
                _ => prelude_start,
            };
            if u.end - from > MAX_PRELUDE_BYTES {
                break;
            }
            (prelude_start, prelude_end) = (from, u.end);
        }
    }
    let mut prelude_tokens = match prelude_end {
        0 => 0,
        _ => scan_limit(&raw[prelude_start..prelude_end], usize::MAX).unwrap_or(usize::MAX / 4),
    };
    let cap = WINDOW_BYTES.min(max_parse_bytes);
    if prelude_end - prelude_start > cap || prelude_tokens > WINDOW_TOKENS / 2 {
        (prelude_start, prelude_end, prelude_tokens) = (0, 0, 0);
    }
    // the first window holds the header above the prelude and the whole prelude, however
    // the packing caps fall: every later window repeats `prelude_start..prelude_end` as
    // its first included range and skips `0..prelude_end`, so none may start inside it.
    // The header is not repeated, so only the whole-file guards bound it; a header and
    // prelude past them leave the file without a prelude.
    let mut prelude_units = units.partition_point(|u| u.end <= prelude_end);
    if prelude_end > 0
        && (prelude_end > max_parse_bytes
            || scan_limit(&raw[..prelude_end], MAX_PARSE_TOKENS).is_err()
            || units[..prelude_units].iter().any(|u| u.tokens.is_err()))
    {
        (prelude_start, prelude_end, prelude_tokens, prelude_units) = (0, 0, 0, 0);
    }
    // the bytes every window after the first repeats
    let prelude_len = prelude_end - prelude_start;
    // PHP code starts at its `<?php`: a window without it would read as HTML
    if lang == Lang::Php && prelude_end == 0 {
        return None;
    }
    let body_cap = cap.min(max_parse_bytes.saturating_sub(prelude_len));
    let mut windows: Vec<Window> = Vec::new();
    let mut i = 0usize;
    while i < units.len() {
        // a window after the first repeats the prelude: the packing caps, and the
        // whole-file guards a unit alone may reach, leave room for it
        let (bcap, pack, alone, alone_bytes) = match windows.is_empty() {
            true => (cap, WINDOW_TOKENS, MAX_PARSE_TOKENS, max_parse_bytes),
            false => (
                body_cap,
                WINDOW_TOKENS - prelude_tokens,
                MAX_PARSE_TOKENS - prelude_tokens,
                max_parse_bytes.saturating_sub(prelude_len),
            ),
        };
        let u = units[i];
        let first = windows.is_empty() && prelude_units > 0;
        // a unit past the whole-file guards is extracted lexically, for its range only
        if !first && (!matches!(u.tokens, Ok(t) if t <= alone) || u.end - u.start > alone_bytes) {
            windows.push(Window {
                start: u.start,
                end: u.end,
                parse: false,
                trivia: u.trivia,
                nesting: u.tokens == Err(ParseLimit::Nesting),
                body: !u.trivia && !u.prelude,
            });
            i += 1;
            continue;
        }
        // the unit opens the window, however large it is within those guards (the first
        // window opens with the header and the whole prelude, checked against them
        // above); the units after it join while the window stays within the bytes and
        // the packing budget
        let (mut j, mut bytes, mut tokens) = match first {
            true => (
                prelude_units,
                prelude_end - u.start,
                units[..prelude_units]
                    .iter()
                    .map(|u| u.tokens.unwrap_or(0))
                    .sum(),
            ),
            false => (i + 1, u.end - u.start, u.tokens.unwrap_or(0)),
        };
        while let Some(n) = units.get(j) {
            let fits = matches!(n.tokens, Ok(t) if tokens + t <= pack)
                && bytes + (n.end - n.start) <= bcap;
            if !fits {
                break;
            }
            bytes += n.end - n.start;
            tokens += n.tokens.unwrap_or(0);
            j += 1;
        }
        // end at a blank line when one lies in the window's second half, never inside
        // the prelude: every later window repeats it whole, as its first included range
        if j < units.len() && !units[j].blank_before {
            let from = units[i].start;
            if let Some(k) = (i + 1..j).rev().find(|&k| {
                units[k].blank_before
                    && units[k].start - from >= bytes / 2
                    && units[k].start >= prelude_end
            }) {
                j = k;
            }
        }
        windows.push(Window {
            start: units[i].start,
            end: units[j - 1].end,
            parse: true,
            trivia: units[i..j].iter().all(|u| u.trivia),
            nesting: false,
            body: units[i..j].iter().any(|u| !u.trivia && !u.prelude),
        });
        i = j;
    }
    let mut line_starts = Vec::with_capacity(lines.len() + 1);
    line_starts.extend(lines.iter().map(|l| l.start));
    if raw.ends_with(b"\n") {
        line_starts.push(raw.len());
    }
    // held by construction: the first window opens through `prelude_end`, and a window
    // never ends before a later unit it already holds
    debug_assert!(windows.iter().skip(1).all(|w| w.start >= prelude_end));
    Some(Plan {
        prelude_end,
        prelude_start,
        windows,
        lines: line_starts,
    })
}

// ---------------------------------------------------------------------------------------
// Extraction
// ---------------------------------------------------------------------------------------

/// The facts of one window's tree, the file-level decisions it leaves (receivers its
/// window does not declare, export clauses), and the breakdown asked for.
type WindowFacts = (FileFacts, FileLevel, Option<Breakdown>);

fn window_facts(
    lang: Lang,
    src: &[u8],
    root: Node<'_>,
    skip: Option<(usize, usize)>,
    file_test: TestClass,
    type_checking: tags::Carry<'_>,
    want: Option<(u32, u32)>,
) -> Option<WindowFacts> {
    match lang.pack().extractor {
        Extractor::Walker => {
            let (mut facts, mut level) = walk_tree(lang, src, root, skip, file_test, true);
            // receivers the window declares attach before complexity is counted, as in a
            // whole-file parse; the rest wait for the merged file
            level.go_receivers = attach_go_receivers(&mut facts, level.go_receivers);
            let breakdown = super::super::metrics::annotate(lang, root, src, &mut facts, want);
            Some((facts, level, breakdown))
        }
        Extractor::Tags => {
            let (facts, breakdown) =
                tags::tree_facts(lang, src, root, skip, Some(type_checking), want, true)?;
            Some((facts, FileLevel::default(), breakdown))
        }
    }
}

/// Accumulates the windows' facts into one file's, re-indexing symbols and names.
struct Merger {
    out: FileFacts,
    name_ix: HashMap<String, u32>,
    level: FileLevel,
}

impl Merger {
    fn intern(&mut self, name: &str) -> u32 {
        if let Some(&i) = self.name_ix.get(name) {
            return i;
        }
        let i = self.out.names.len() as u32;
        self.out.names.push(name.to_string());
        self.name_ix.insert(name.to_string(), i);
        i
    }

    /// The merged index of the window's name `k`.
    fn name_of(&mut self, window: &[String], names: &mut [Option<u32>], k: usize) -> u32 {
        if let Some(g) = names[k] {
            return g;
        }
        let g = self.intern(&window[k]);
        names[k] = Some(g);
        g
    }

    fn add(&mut self, w: FileFacts, level: FileLevel) {
        let FileFacts {
            names: window_names,
            symbols,
            refs,
            imports,
            parse_errors,
            nesting_truncated,
            symbols_truncated,
            ..
        } = w;
        self.out.parse_errors |= parse_errors;
        self.out.nesting_truncated |= nesting_truncated;
        self.out.symbols_truncated |= symbols_truncated;
        // a symbol past the file's bound is dropped; what it contained belongs to its
        // nearest kept container, as when the bound stops a whole-file walk
        let mut map: Vec<Option<u32>> = Vec::with_capacity(symbols.len());
        for s in symbols {
            let container = s
                .container
                .and_then(|c| map.get(c as usize).copied().flatten());
            if self.out.symbols.len() >= MAX_SYMBOLS_PER_FILE {
                self.out.symbols_truncated = true;
                map.push(container);
                continue;
            }
            map.push(Some(self.out.symbols.len() as u32));
            self.out.symbols.push(SymbolFact { container, ..s });
        }
        // names in the window's order of first use, so the merged table is the one a
        // whole-file walk builds; past the reference bound only names still used enter
        let mut names: Vec<Option<u32>> = vec![None; window_names.len()];
        if self.out.refs.len() + refs.len() <= MAX_REFS_PER_FILE {
            for k in 0..window_names.len() {
                self.name_of(&window_names, &mut names, k);
            }
        }
        for r in refs {
            if self.out.refs.len() >= MAX_REFS_PER_FILE {
                self.out.symbols_truncated = true;
                break;
            }
            let name = self.name_of(&window_names, &mut names, r.0 as usize);
            let qual = match r.7 {
                q if q >= 0 => self.name_of(&window_names, &mut names, q as usize) as i32,
                q => q,
            };
            let container = match r.4 {
                c if c >= 0 => map
                    .get(c as usize)
                    .copied()
                    .flatten()
                    .map_or(-1, |g| g as i32),
                c => c,
            };
            self.out
                .refs
                .push(RefFact(name, r.1, r.2, r.3, container, r.5, r.6, qual));
        }
        self.out.imports.extend(imports);
        for (i, recv) in level.go_receivers {
            if let Some(Some(g)) = map.get(i as usize) {
                self.level.go_receivers.push((*g, recv));
            }
        }
        self.level.exported_names.extend(level.exported_names);
    }
}

/// A file extracted in windows.
pub(crate) struct Segmented {
    pub facts: FileFacts,
    /// The breakdown of the callable at `want`, from the window that declares it.
    pub breakdown: Option<Breakdown>,
    /// `want` starts in a window that was extracted lexically.
    pub want_lexical: bool,
}

/// Extract a file in windows; None when it cannot be segmented or no window past the
/// prelude parsed (the caller then extracts the whole file lexically).
pub(crate) fn extract(
    lang: Lang,
    text: &str,
    max_parse_bytes: usize,
    want: Option<(u32, u32)>,
) -> Option<Segmented> {
    extract_planned(lang, text, &plan(lang, text, max_parse_bytes)?, want)
}

fn extract_planned(
    lang: Lang,
    text: &str,
    plan: &Plan,
    want: Option<(u32, u32)>,
) -> Option<Segmented> {
    if !plan.windows.iter().any(|w| w.parse && w.body) {
        return None;
    }
    let mut parser = Parser::new();
    parser.set_language(&lang.grammar()?).ok()?;
    let src = text.as_bytes();
    let mut m = Merger {
        out: FileFacts {
            engine: "tree_sitter".into(),
            segmented: true,
            ..Default::default()
        },
        name_ix: HashMap::new(),
        level: FileLevel::default(),
    };
    let mut file_test: Option<TestClass> = None;
    // a Python module's `TYPE_CHECKING` names, carried from window to window; until a
    // window that parsed has read the prelude (window 0 can be unfit and go lexical), the
    // next one reads it from its own tree rather than skip it
    let mut type_checking = TypeChecking::default();
    let mut prelude_read = false;
    let mut breakdown = None;
    let mut want_lexical = false;
    // a window past the prelude parsed: one that parsed the prelude alone gives the file
    // no tree-sitter declarations of its own
    let mut parsed = false;
    for w in &plan.windows {
        if w.trivia {
            // comments and blank lines: no facts either way
            continue;
        }
        if w.parse {
            let tree = parse_window(&mut parser, text, &plan.ranges(w)).map(TrackedTree::new);
            if let Some(tree) = tree.filter(|t| !hazards::unfit(t.root_node())) {
                let root = tree.root_node();
                let test = match (lang, file_test) {
                    (Lang::Rust, Some(t)) => t,
                    (Lang::Rust, None) => {
                        let t = testkind::rust_file_class(root, src);
                        if plan.sees_start(w) {
                            file_test = Some(t);
                        }
                        t
                    }
                    _ => TestClass::Prod,
                };
                let carry_skip = plan.skip(w).filter(|_| prelude_read);
                let got = window_facts(
                    lang,
                    src,
                    root,
                    plan.skip(w),
                    test,
                    (&mut type_checking, carry_skip),
                    want,
                );
                // the tree goes before the merge grows the file's tables
                drop(tree);
                if let Some((facts, level, b)) = got {
                    prelude_read |= plan.sees_start(w);
                    m.add(facts, level);
                    breakdown = breakdown.or(b);
                    parsed |= w.body;
                    continue;
                }
            }
        }
        // past the guards, unfit or unextractable: this window's bytes, lexically
        want_lexical |= want.is_some_and(|(s, _)| (w.start..w.end).contains(&(s as usize)));
        m.out.partial_lexical = true;
        m.out.nesting_truncated |= w.nesting;
        let f = lexical::extract_range(lang, text, w.start, w.end, plan.line_of(w.start));
        if lang == Lang::Python {
            // its module-level typing imports still guard the windows after it
            type_checking
                .add_lexical_imports(f.imports.iter().map(|i| (i, plan.line_text(text, i.line))));
        }
        m.add(f, FileLevel::default());
    }
    if !parsed {
        return None;
    }
    let Merger { mut out, level, .. } = m;
    level.apply(&mut out);
    Some(Segmented {
        facts: out,
        breakdown,
        want_lexical,
    })
}

/// The tree of every window of `text` in turn, with the byte its own content starts at
/// (errors before it belong to the repeated prelude); false, having stopped, when the
/// file cannot be segmented or a window is past the guards or unfit (syntax checks must
/// not report a cut's damage as the file's).
pub(crate) fn each_tree(
    lang: Lang,
    text: &str,
    max_parse_bytes: usize,
    mut f: impl FnMut(Node<'_>, usize),
) -> bool {
    let Some(plan) = plan(lang, text, max_parse_bytes) else {
        return false;
    };
    let Some(grammar) = lang.grammar() else {
        return false;
    };
    let mut parser = Parser::new();
    if parser.set_language(&grammar).is_err() {
        return false;
    }
    for w in &plan.windows {
        if w.trivia {
            continue;
        }
        if !w.parse {
            return false;
        }
        let Some(tree) = parse_window(&mut parser, text, &plan.ranges(w)).map(TrackedTree::new)
        else {
            return false;
        };
        if hazards::unfit(tree.root_node()) {
            return false;
        }
        f(tree.root_node(), w.start);
    }
    true
}

/// Each symbol's body hash ([`super::body_hashes`]) from the windows that declare them;
/// None unless every symbol lies in a window that parsed.
pub(crate) fn body_hashes(
    lang: Lang,
    text: &str,
    symbols: &[SymbolFact],
    max_parse_bytes: usize,
) -> Option<Vec<u64>> {
    let src = text.as_bytes();
    let starts = super::chunks::line_starts(src);
    let mut out: Vec<Option<u64>> = vec![None; symbols.len()];
    let complete = each_tree(lang, text, max_parse_bytes, |root, from| {
        let to = root.end_byte();
        for (i, s) in symbols.iter().enumerate() {
            let at = s.start_byte as usize;
            if at < from || at >= to || out[i].is_some() {
                continue;
            }
            let line = starts
                .get(s.start_line.saturating_sub(1) as usize)
                .map_or(s.start_byte, |&b| b.min(s.start_byte));
            let end = (s.end_byte as usize).min(src.len());
            out[i] = Some(super::body_hash(lang, src, root, line as usize, end));
        }
    });
    if !complete {
        return None;
    }
    out.into_iter().collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn go_file(n: usize) -> String {
        let mut s = String::from("package p\n\nimport \"fmt\"\n\n");
        for i in 0..n {
            s.push_str(&format!(
                "// F{i} prints.\nfunc F{i}(a int) int {{\n\tif a > {i} {{\n\t\tfmt.Println(a)\n\t}}\n\treturn a + {i}\n}}\n\n"
            ));
        }
        s
    }

    #[test]
    fn cuts_fall_between_top_level_units_and_keep_doc_comments() {
        let text = go_file(3);
        let (_, cuts, _) = cut_points(Lang::Go, &text).unwrap();
        let at: Vec<&str> = cuts
            .iter()
            .map(|c| text[c.at..].lines().next().unwrap())
            .collect();
        assert_eq!(
            at,
            [
                "import \"fmt\"",
                "// F0 prints.",
                "// F1 prints.",
                "// F2 prints."
            ]
        );
        assert!(cuts.iter().all(|c| c.blank_before));
    }

    #[test]
    fn no_cut_inside_literals_attributes_or_continuations() {
        let rs = "use a::b;\n\nconst S: &str = \"\nfn ghost() {}\n\";\n\n#[derive(Debug)]\n\nstruct A;\n\nfn f() {}\n";
        let (_, cuts, _) = cut_points(Lang::Rust, rs).unwrap();
        let at: Vec<&str> = cuts
            .iter()
            .map(|c| rs[c.at..].lines().next().unwrap())
            .collect();
        assert_eq!(at, ["const S: &str = \"", "#[derive(Debug)]", "fn f() {}"]);
        let ts =
            "const a = b\n  .c()\nexport function f() {}\nif (x) {\n}\nelse {\n}\nlet y = 1;\n";
        let (_, cuts, _) = cut_points(Lang::TypeScript, ts).unwrap();
        let at: Vec<&str> = cuts
            .iter()
            .map(|c| ts[c.at..].lines().next().unwrap())
            .collect();
        assert_eq!(at, ["export function f() {}", "if (x) {", "let y = 1;"]);
        let py = "import os\n\n@dec\ndef f():\n    return 1\n# note\n    \ndef g():\n    pass\ntry:\n    pass\nexcept E:\n    pass\n";
        let (_, cuts, _) = cut_points(Lang::Python, py).unwrap();
        let at: Vec<&str> = cuts
            .iter()
            .map(|c| py[c.at..].lines().next().unwrap())
            .collect();
        assert_eq!(at, ["@dec", "def g():", "try:"]);
    }

    fn cut_lines<'t>(lang: Lang, text: &'t str) -> Vec<&'t str> {
        let (_, cuts, _) = cut_points(lang, text).unwrap();
        cuts.iter()
            .map(|c| text[c.at..].lines().next().unwrap())
            .collect()
    }

    // A trailing comment is not a value: `a + // note` continues on the next line, in Go
    // and Swift, whose statements a newline ends; a string at the line's end still is.
    #[test]
    fn a_trailing_comment_does_not_end_a_statement() {
        let go = "package p\n\nvar x = a + // note\n\tb\n\nvar y = \"s\" // c\nfunc g() {}\n";
        assert_eq!(
            cut_lines(Lang::Go, go),
            ["var x = a + // note", "var y = \"s\" // c", "func g() {}"]
        );
        let swift =
            "import A\n\nlet x = a + // note\n    b\n\nlet y = \"s\" /* c */\nfunc f() {}\n";
        assert_eq!(
            cut_lines(Lang::Swift, swift),
            [
                "let x = a + // note",
                "let y = \"s\" /* c */",
                "func f() {}"
            ]
        );
    }

    // Go, Kotlin and Swift cut only before column-0 code: an indented Kotlin accessor or
    // delegate after a property whose line ends in a word stays with it. JavaScript
    // inserts no semicolon before a line opening with `(`, `[` or a template, so no cut
    // goes there unless a `;` ended the line before.
    #[test]
    fn continuation_lines_after_a_value_stay_with_their_statement() {
        let kt = "package p\n\nval String.lastChar: Char\n    get() = this[length - 1]\nval x: Int\n    by lazy { 1 }\nvar y: Int = 0\n    set(v) { field = v }\nval z: Int\nby lazy { 2 }\nfun f() {}\n";
        assert_eq!(
            cut_lines(Lang::Kotlin, kt),
            [
                "val String.lastChar: Char",
                "val x: Int",
                "var y: Int = 0",
                "val z: Int",
                "fun f() {}"
            ]
        );
        let go = "package p\n\nvar a = 1\n  var b = 2\nfunc g() {}\n";
        assert_eq!(cut_lines(Lang::Go, go), ["var a = 1", "func g() {}"]);
        let js = "import a from 'a';\nfunction f() {\n}\n(async () => {\n})()\nfunction g() {\n}\n[a, b].forEach(h)\nfunction k() {\n}\n`t`.trim()\nlet x = 1;\n(function () {})();\nconst y = 2;\n[y].map(h);\n";
        assert_eq!(
            cut_lines(Lang::JavaScript, js),
            [
                "function f() {",
                "function g() {",
                "function k() {",
                "let x = 1;",
                "(function () {})();",
                "const y = 2;",
                "[y].map(h);"
            ]
        );
        // a tagged template on its own line, one line or several, stays with its tag:
        // the cut before the next unit does not move above it as if it were a comment
        let tagged = "import gql from 'gql';\nconst q = gql\n`\n  query { a }\n`\nexport function m() {\n}\nconst r = gql\n`b`\nexport function n() {\n}\n// n2 doc\nexport function n2() {\n}\n";
        for lang in [Lang::JavaScript, Lang::TypeScript] {
            assert_eq!(
                cut_lines(lang, tagged),
                [
                    "const q = gql",
                    "export function m() {",
                    "const r = gql",
                    "export function n() {",
                    "// n2 doc"
                ],
                "{lang:?}"
            );
        }
    }

    // Ruby cuts only before a column-0 unit keyword after an `end` or a `require`; Bash
    // only before a column-0 function after a closing brace.
    #[test]
    fn ruby_and_bash_cut_at_their_top_level_keywords() {
        let rb = "require 'a'\n\nclass A\n  def f\n  end\nend\n\nmodule M\nend\nputs 1\ndef g\nend\n# h\ndef h\nend\n";
        assert_eq!(cut_lines(Lang::Ruby, rb), ["class A", "module M", "# h"]);
        let sh = "#!/bin/bash\nset -e\n\nfunction a {\n  echo a\n}\n\nb() {\n  echo b\n}\nc ()\n{\n  :\n}\necho done\nd() { :; }\n";
        assert_eq!(cut_lines(Lang::Bash, sh), ["b() {", "c ()"]);
    }

    // A window never ends inside the prelude, whatever its blank lines: every later
    // window repeats the prelude as its first included range, which must not overlap
    // the window's own.
    #[test]
    fn the_first_window_holds_the_whole_prelude() {
        let mut ts = String::from(
            "import { a } from 'a';\nimport { b } from 'b';\n\nimport { c } from 'c';\nimport { d } from 'd';\n",
        );
        let prelude = ts.len();
        ts.push_str("export class Big {\n");
        let mut i = 0;
        while scan_limit(ts.as_bytes(), usize::MAX).unwrap() < WINDOW_TOKENS + 1_000 {
            ts.push_str(&format!(
                "  m{i}(): number {{ return this.x + a + {i}; }}\n"
            ));
            i += 1;
        }
        ts.push_str("}\n");
        let plan = plan(Lang::TypeScript, &ts, 64 << 10).unwrap();
        assert_eq!(plan.prelude_end, prelude);
        assert_eq!(plan.windows[0].end, prelude, "{:?}", plan.windows);
        assert!(plan.windows[1..].iter().all(|w| w.start >= prelude));
        let facts = extract_planned(Lang::TypeScript, &ts, &plan, None)
            .unwrap()
            .facts;
        assert!(!facts.partial_lexical);
        let whole = super::super::oracle_whole_file(Lang::TypeScript, &ts).unwrap();
        let mut seg = facts.symbols.clone();
        super::super::uid::assign_suffixes(&mut seg);
        assert_eq!(seg, whole.symbols);
    }

    // A licence banner or generated header above `package` is the first window's only:
    // the prelude is bounded from its first code line, so a 12 KiB banner neither drops
    // the prelude (every later window would lose `package p`) nor is repeated before
    // every later window.
    #[test]
    fn a_header_comment_above_the_prelude_neither_drops_nor_joins_it() {
        let mut text = String::new();
        while text.len() < 12 << 10 {
            text.push_str("// Licensed under the Apache License, Version 2.0; see LICENSE.\n");
        }
        let banner = text.len();
        let head = "package p\n\nimport \"fmt\"\n\n";
        text.push_str(&go_file(1500));
        let plan = plan(Lang::Go, &text, 64 << 10).unwrap();
        assert_eq!(
            (plan.prelude_start, plan.prelude_end),
            (banner, banner + head.len())
        );
        assert!(plan.windows.len() >= 4);
        for w in &plan.windows[1..] {
            let r = plan.ranges(w);
            assert_eq!(
                (r[0].start_byte, r[0].end_byte),
                (banner, banner + head.len())
            );
        }
        let facts = extract_planned(Lang::Go, &text, &plan, None).unwrap().facts;
        assert!(!facts.partial_lexical);
        let whole = super::super::oracle_whole_file(Lang::Go, &text).unwrap();
        let mut seg = facts.symbols.clone();
        super::super::uid::assign_suffixes(&mut seg);
        assert_eq!(seg, whole.symbols);
        assert_eq!(facts.imports, whole.imports);
    }

    /// Plans `text`, checks that no window after the first starts inside the prelude and
    /// that no window's included ranges overlap, then extracts it and compares the facts
    /// with the whole-file parse. Returns the plan and whether the file went lexical.
    fn planned_like_the_whole_file(lang: Lang, text: &str, max_parse_bytes: usize) -> (Plan, bool) {
        let plan = plan(lang, text, max_parse_bytes).unwrap();
        assert!(
            plan.windows[0].end >= plan.prelude_end,
            "{:?}",
            plan.windows
        );
        for w in &plan.windows[1..] {
            assert!(w.start >= plan.prelude_end, "{w:?}");
        }
        for w in &plan.windows {
            let r = plan.ranges(w);
            assert!(
                r.windows(2).all(|p| p[0].end_byte <= p[1].start_byte),
                "{w:?}: {r:?}"
            );
            if w.parse {
                let mut parser = Parser::new();
                parser.set_language(&lang.grammar().unwrap()).unwrap();
                assert!(parse_window(&mut parser, text, &r).is_some(), "{w:?}");
            }
        }
        let facts = extract_planned(lang, text, &plan, None).unwrap().facts;
        let whole = super::super::oracle_whole_file(lang, text).unwrap();
        if !facts.partial_lexical {
            let mut seg = facts.symbols.clone();
            super::super::uid::assign_suffixes(&mut seg);
            assert_eq!(seg, whole.symbols);
            assert_eq!(facts.imports, whole.imports);
        }
        (plan, facts.partial_lexical)
    }

    // A header past the first window's packing budget (tokens or bytes) still leaves the
    // whole prelude in the first window: every later window repeats it as its first
    // included range, and a window starting inside it would overlap that range, which
    // tree-sitter refuses. A header and prelude past the whole-file guards leave the
    // file without a prelude instead.
    #[test]
    fn a_header_past_the_first_windows_budget_keeps_the_prelude_whole() {
        let banner = |bytes: usize, line: &str| {
            let mut s = String::new();
            while s.len() < bytes {
                s.push_str(line);
            }
            s
        };
        let licence = "// Licensed under the Apache License, Version 2.0; see LICENSE.\n";
        // tokens: 24 KiB of banner is past WINDOW_TOKENS, within WINDOW_BYTES
        let header = banner(24 << 10, licence);
        assert!(scan_limit(header.as_bytes(), usize::MAX).unwrap() > WINDOW_TOKENS);
        let go = format!("{header}{}", go_file(1500));
        let (plan, lexical) = planned_like_the_whole_file(Lang::Go, &go, 64 << 10);
        assert_eq!(plan.prelude_start, header.len());
        assert!(plan.windows.len() >= 4 && !lexical);
        // bytes: a 50 KiB banner is past WINDOW_BYTES, within the whole-file bound
        let header = banner(50 << 10, licence);
        let go = format!("{header}{}", go_file(1500));
        let (plan, lexical) = planned_like_the_whole_file(Lang::Go, &go, 64 << 10);
        assert_eq!(plan.prelude_start, header.len());
        assert!(plan.windows[0].end - plan.windows[0].start > WINDOW_BYTES);
        assert!(!lexical);
        // Rust crate docs above the first `use`
        let header = banner(
            24 << 10,
            "//! The crate wires the parser to the store, one file at a time.\n",
        );
        let mut rs = format!("{header}use std::fmt;\nuse std::io::Write;\n\n");
        for i in 0..1500 {
            rs.push_str(&format!(
                "/// F{i} adds.\npub fn f{i}(a: u32) -> u32 {{\n    if a > {i} {{\n        println!(\"{{}}\", a);\n    }}\n    a + {i}\n}}\n\n"
            ));
        }
        let (plan, lexical) = planned_like_the_whole_file(Lang::Rust, &rs, 64 << 10);
        assert_eq!(plan.prelude_start, header.len());
        assert!(plan.windows.len() >= 4 && !lexical);
        // past the whole-file bound: no prelude, and no window overlaps another's range
        let header = banner(16 << 10, licence);
        let go = format!("{header}{}", go_file(300));
        let (plan, _) = planned_like_the_whole_file(Lang::Go, &go, 16 << 10);
        assert_eq!((plan.prelude_start, plan.prelude_end), (0, 0));
    }

    // Attributes, decorators and annotations directly above a cut candidate move with
    // their declaration, so its span opens at them in every window, as in a whole-file
    // parse.
    #[test]
    fn attributes_and_decorators_at_window_edges_open_their_declarations() {
        let mut rs = String::from("use std::fmt;\n\n");
        let mut py = String::from("import functools\n\n");
        let mut java =
            String::from("package p;\n\nimport java.util.List;\n\npublic class A {}\n\n");
        let mut ts = String::from("import { Component } from 'core';\n\n");
        for i in 0..1200 {
            rs.push_str(&format!(
                "#[derive(Debug, Clone)]\n#[allow(dead_code)]\npub struct S{i} {{\n    a: u32,\n    b: String,\n}}\n\n#[inline]\n#[must_use]\npub fn f{i}(a: u32) -> u32 {{\n    a + {i}\n}}\n\n"
            ));
            py.push_str(&format!(
                "@functools.lru_cache(maxsize=None)\n@staticmethod\ndef f{i}(a):\n    if a > {i}:\n        return a\n    return a + {i}\n\n\n"
            ));
            java.push_str(&format!(
                "@Deprecated\n@SuppressWarnings(\"unchecked\")\nclass C{i} {{\n    int f(int a) {{ return a + {i}; }}\n}}\n\n"
            ));
            ts.push_str(&format!(
                "@Component({{ selector: 's{i}' }})\nexport class C{i} {{\n  f(a: number): number {{ return a + {i}; }}\n}}\n\n"
            ));
        }
        for (lang, text) in [
            (Lang::Rust, &rs),
            (Lang::Python, &py),
            (Lang::Java, &java),
            (Lang::TypeScript, &ts),
        ] {
            let (plan, lexical) = planned_like_the_whole_file(lang, text, 64 << 10);
            assert!(plan.windows.len() >= 4 && !lexical, "{lang:?}");
            for w in &plan.windows[1..] {
                let first = text[w.start..].trim_start();
                assert!(
                    first.starts_with("#[") || first.starts_with('@'),
                    "{lang:?} {w:?}"
                );
            }
        }
    }

    // A doc comment directly above a unit moves with it, so the declaration's span
    // starts at its comment in every window, as in a whole-file parse; a window that
    // starts right after the prelude sees the prelude's nodes before its unit, as the
    // whole file does.
    #[test]
    fn doc_comments_at_window_edges_open_their_declarations() {
        let text = go_file(1500);
        let plan = plan(Lang::Go, &text, 64 << 10).unwrap();
        assert!(plan.windows.len() >= 4);
        let facts = extract_planned(Lang::Go, &text, &plan, None).unwrap().facts;
        let whole = super::super::oracle_whole_file(Lang::Go, &text).unwrap();
        for w in &plan.windows[1..] {
            let first = |f: &FileFacts| -> (String, u32) {
                let s = f
                    .symbols
                    .iter()
                    .filter(|s| s.start_byte as usize >= w.start)
                    .min_by_key(|s| s.start_byte)
                    .unwrap();
                (s.name.clone(), s.start_line)
            };
            assert!(text[w.start..].starts_with("// F"), "{w:?}");
            assert_eq!(first(&facts).1, plan.line_of(w.start));
            assert_eq!(first(&facts), first(&whole));
        }
        let mut big = String::from("package p\n\nimport \"fmt\"\n// Big prints.\nfunc Big() {\n");
        while scan_limit(big.as_bytes(), usize::MAX).unwrap() < WINDOW_TOKENS * 2 {
            big.push_str("\tfmt.Println(1, 2, 3)\n");
        }
        big.push_str("}\n");
        let plan = super::plan(Lang::Go, &big, 64 << 10).unwrap();
        assert_eq!(plan.windows.len(), 2, "{:?}", plan.windows);
        assert_eq!(plan.windows[1].start, plan.prelude_end);
        let facts = extract_planned(Lang::Go, &big, &plan, None).unwrap().facts;
        let whole = super::super::oracle_whole_file(Lang::Go, &big).unwrap();
        let line = |f: &FileFacts| {
            f.symbols
                .iter()
                .find(|s| s.name == "Big")
                .unwrap()
                .start_line
        };
        assert_eq!((line(&facts), line(&whole)), (4, 4));
    }

    // A unit past the window cap but within the whole-file bound is a window of its own,
    // parsed; one past the whole-file bound is extracted lexically, and when no window
    // past the prelude parsed, the file is lexical whole.
    #[test]
    fn a_unit_parses_alone_up_to_the_whole_file_bound() {
        let head = "package p\n\nimport \"fmt\"\n\n";
        let body = |bytes: usize| -> String {
            let mut f = String::from("func Mid() {\n");
            while f.len() < bytes {
                f.push_str("\tsomeRatherLongVariableName := anotherRatherLongFunctionName\n");
            }
            f.push_str("}\n\n");
            f
        };
        let mut text = format!("{head}{}", body(56 << 10));
        let mid_end = text.len();
        for i in 0..200 {
            text.push_str(&format!(
                "func G{i}(x int) int {{\n\treturn fmt.Sprint(x) + {i}\n}}\n\n"
            ));
        }
        let plan = plan(Lang::Go, &text, 64 << 10).unwrap();
        let w = plan.windows.iter().find(|w| w.end == mid_end).unwrap();
        assert!(w.parse && w.end - w.start > WINDOW_BYTES, "{w:?}");
        let facts = extract_planned(Lang::Go, &text, &plan, None).unwrap().facts;
        assert!(!facts.partial_lexical);
        let mid = facts.symbols.iter().find(|s| s.name == "Mid").unwrap();
        assert!(!mid.signature_hash.is_empty());
        // past the whole-file bound alone, after a prelude-only window: lexical whole
        let huge = format!("{head}{}", body(70 << 10));
        let plan = super::plan(Lang::Go, &huge, 64 << 10).unwrap();
        assert!(
            plan.windows[0].parse && !plan.windows[0].body,
            "{:?}",
            plan.windows
        );
        assert!(extract_planned(Lang::Go, &huge, &plan, None).is_none());
    }

    #[test]
    fn windows_respect_the_caps_and_cover_the_file() {
        let text = go_file(2000);
        assert!(text.len() > 150_000);
        let plan = plan(Lang::Go, &text, 64 << 10).unwrap();
        assert!(plan.prelude_end > 0 && plan.prelude_end < 40);
        let mut at = 0;
        for w in &plan.windows {
            assert_eq!(w.start, at);
            assert!(w.parse && !w.trivia);
            assert!(w.end - w.start <= WINDOW_BYTES);
            let tokens = scan_limit(&text.as_bytes()[w.start..w.end], usize::MAX).unwrap();
            assert!(tokens <= WINDOW_TOKENS, "{tokens}");
            at = w.end;
        }
        // one unit past the packing budget is a window of its own, parsed
        let head = "package p\n\nimport \"fmt\"\n\n";
        let mut big = format!("{head}func big() {{\n");
        let from = head.len();
        while scan_limit(big.as_bytes(), usize::MAX).unwrap() < WINDOW_TOKENS * 2 {
            big.push_str("\tx := fmt.Sprint(1, 2, 3)\n");
        }
        big.push_str("}\n\n");
        let split = big.len();
        big.push_str(&go_file(1500)[head.len()..]);
        let big_plan = super::plan(Lang::Go, &big, 64 << 10).unwrap();
        assert_eq!(big_plan.prelude_end, from);
        let w = big_plan.windows.iter().find(|w| w.start == from).unwrap();
        assert!(w.parse && w.end == split, "{:?}", &big_plan.windows[..3]);
        assert_eq!(at, text.len());
        assert!(plan.windows.len() >= 4);
    }

    #[test]
    fn a_bad_cut_trips_the_hazard_scan_and_only_its_window_goes_lexical() {
        let text = go_file(1500);
        let mut plan = plan(Lang::Go, &text, 64 << 10).unwrap();
        // move the second window's start into the middle of a function body
        let w1 = plan.windows[1].clone();
        let mid = w1.start + text[w1.start..].find("\treturn").unwrap();
        plan.windows[0].end = mid;
        plan.windows[1].start = mid;
        let mut parser = Parser::new();
        parser.set_language(&Lang::Go.grammar().unwrap()).unwrap();
        let unfit: Vec<bool> = plan
            .windows
            .iter()
            .map(|w| {
                let t = parse_window(&mut parser, &text, &plan.ranges(w)).unwrap();
                hazards::unfit(t.root_node())
            })
            .collect();
        assert!(unfit[0] && unfit[1], "{unfit:?}");
        assert!(unfit[2..].iter().all(|u| !u), "{unfit:?}");
        // extracted with that plan: the two windows the cut bounds go lexical (no
        // signature hashes, no receivers' containers), every other window parses
        let facts = extract_planned(Lang::Go, &text, &plan, None).unwrap().facts;
        assert!(facts.partial_lexical && facts.segmented);
        let (lexical, parsed): (Vec<&SymbolFact>, Vec<&SymbolFact>) = facts
            .symbols
            .iter()
            .partition(|s| (s.start_byte as usize) < plan.windows[1].end);
        assert!(!lexical.is_empty() && !parsed.is_empty());
        assert!(lexical.iter().all(|s| s.signature_hash.is_empty()));
        assert!(parsed.iter().all(|s| !s.signature_hash.is_empty()));
        let whole = super::super::oracle_whole_file(Lang::Go, &text).unwrap();
        let tail = |f: &FileFacts| -> Vec<(String, u32, u32)> {
            f.symbols
                .iter()
                .filter(|s| (s.start_byte as usize) >= plan.windows[1].end)
                .map(|s| (s.qualified_name.clone(), s.start_line, s.end_line))
                .collect()
        };
        assert_eq!(tail(&facts), tail(&whole));
    }
}
