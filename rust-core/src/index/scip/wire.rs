// SPDX-License-Identifier: Apache-2.0
//
// Copyright the SCIP Code Intelligence Protocol contributors (Sourcegraph, Inc. and
// the scip-code contributors)
// Copyright (c) 2026 xMustard contributors
//
// Translated from scip bindings/go/scip/parse.go at upstream commit f07c097
// (2026-10-02): the streaming loop over the Index's length-delimited fields
// (`ParseStreaming`) and the bounded varint read (`readVarint`, at most 10 bytes).
// Field numbers and their meaning follow scip.proto at the same commit (Index,
// Metadata, ToolInfo, Document, Occurrence, SingleLineRange, MultiLineRange,
// SymbolInformation, Relationship, PositionEncoding), cited as the wire contract.
//
// Changes made by xMustard contributors: the loop is Rust with no protobuf runtime,
// and it decodes the messages itself instead of handing them to proto.Unmarshal. An
// unknown field at any level is skipped and counted instead of failing the stream
// (upstream returns an error for a new Index field). The reader is buffered and
// capped: a document is held in memory only up to `Limits::max_doc_bytes`, a larger
// one is validated and then visited in two seeking passes, and strings, occurrence
// counts and message sizes are bounded, with an offending document refused by name
// (`Refusal`) while the rest of the stream continues. Occurrences prefer the typed
// range fields (8, 9; enclosing 10, 11) over the deprecated packed ones (1, 7), and
// both packed and unpacked encodings of the deprecated fields are accepted.

//! The SCIP wire decoder (I-SCIPWIRE): a hand-written, bounded, streaming protobuf
//! reader for `index.scip` files, with no protobuf dependency.
//!
//! [`decode`] walks the top-level `Index` message one field at a time and calls a
//! [`Visitor`] for its metadata, each document (its header, occurrences and symbols)
//! and each external symbol. Everything it hands out borrows the decoder's one
//! reusable buffer, so memory stays at one document however large the file is.
//!
//! Bounds ([`Limits::DEFAULT`]):
//! - a document of at most 8 MiB is read into the buffer and decoded there;
//! - a larger document is read by seeking: a first pass validates it and finds its
//!   header (path, language and `position_encoding`, which may follow the
//!   occurrences), a second pass visits its occurrences and symbols one message at a
//!   time. A single message inside it larger than 8 MiB refuses the document as
//!   `scip_doc_too_large`;
//! - a string the decoder reads is at most 64 KiB, and a document holds at most 2M
//!   occurrences;
//! - a varint is at most 10 bytes, and every length must fit inside its enclosing
//!   message;
//! - nesting is fixed by the schema, at most [`MAX_DEPTH`] messages deep: the decoder
//!   never descends into a message it does not know, it skips it by length.
//!
//! A document is visited only after it validated completely, so a visitor never sees
//! half a document. A malformed or oversized document is refused ([`Refusal`]) and
//! skipped by its length; the stream goes on. Damage to the top-level framing (a
//! truncated tag or length, a length past the end of the file, a group or reserved
//! wire type) cannot be skipped and fails the whole decode ([`WireError`]).
//!
//! Unknown fields with wire types 0, 1, 2 and 5 are skipped and counted
//! ([`Summary::unknown_fields`]); wire types 3, 4 (groups, absent from SCIP), 6 and 7
//! are malformed. A field this decoder reads with the wrong wire type is malformed.

use std::collections::BTreeMap;
use std::fmt;
use std::io::{self, BufRead, BufReader, Read, Seek, SeekFrom};

/// The most bytes a varint takes (a 64-bit value in 7-bit groups).
pub const MAX_VARINT_BYTES: usize = 10;

/// The deepest message nesting the decoder enters: Index > Document > Occurrence >
/// range, and Index > Document > SymbolInformation > Relationship. Fixed by the code
/// (unknown messages are skipped by length, never entered), so untrusted input cannot
/// deepen it.
pub const MAX_DEPTH: usize = 4;

/// The decoder's bounds. [`Limits::DEFAULT`] is the shipped one; tests lower them to
/// drive the seeking path with small inputs.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[non_exhaustive]
pub struct Limits {
    /// A document up to this size is buffered; a larger one is read by seeking, and a
    /// single message inside it larger than this refuses the document.
    pub max_doc_bytes: usize,
    /// The longest string the decoder reads (paths, symbols, languages, tool fields).
    pub max_string_bytes: usize,
    /// The most occurrences one document may hold.
    pub max_occurrences: u32,
}

impl Limits {
    pub const DEFAULT: Limits = Limits {
        max_doc_bytes: 8 << 20,
        max_string_bytes: 64 << 10,
        max_occurrences: 2_000_000,
    };

    /// Limits with the given document buffer, the default string and occurrence caps.
    pub const fn with_doc_bytes(max_doc_bytes: usize) -> Limits {
        Limits {
            max_doc_bytes,
            ..Limits::DEFAULT
        }
    }
}

/// Re-parsing a message that already validated under the caller's limits.
const REPARSE: Limits = Limits {
    max_doc_bytes: usize::MAX,
    max_string_bytes: usize::MAX,
    max_occurrences: u32::MAX,
};

impl Default for Limits {
    fn default() -> Self {
        Limits::DEFAULT
    }
}

/// Field numbers from scip.proto.
mod field {
    pub const INDEX_METADATA: u32 = 1;
    pub const INDEX_DOCUMENTS: u32 = 2;
    pub const INDEX_EXTERNAL_SYMBOLS: u32 = 3;

    pub const METADATA_VERSION: u32 = 1;
    pub const METADATA_TOOL_INFO: u32 = 2;
    pub const METADATA_PROJECT_ROOT: u32 = 3;
    pub const METADATA_TEXT_ENCODING: u32 = 4;
    pub const TOOL_NAME: u32 = 1;
    pub const TOOL_VERSION: u32 = 2;
    pub const TOOL_ARGUMENTS: u32 = 3;

    pub const DOC_RELATIVE_PATH: u32 = 1;
    pub const DOC_OCCURRENCES: u32 = 2;
    pub const DOC_SYMBOLS: u32 = 3;
    pub const DOC_LANGUAGE: u32 = 4;
    pub const DOC_TEXT: u32 = 5;
    pub const DOC_POSITION_ENCODING: u32 = 6;

    pub const OCC_RANGE: u32 = 1;
    pub const OCC_SYMBOL: u32 = 2;
    pub const OCC_ROLES: u32 = 3;
    pub const OCC_OVERRIDE_DOCUMENTATION: u32 = 4;
    pub const OCC_SYNTAX_KIND: u32 = 5;
    pub const OCC_DIAGNOSTICS: u32 = 6;
    pub const OCC_ENCLOSING_RANGE: u32 = 7;
    pub const OCC_SINGLE_LINE_RANGE: u32 = 8;
    pub const OCC_MULTI_LINE_RANGE: u32 = 9;
    pub const OCC_SINGLE_LINE_ENCLOSING: u32 = 10;
    pub const OCC_MULTI_LINE_ENCLOSING: u32 = 11;

    pub const SYM_SYMBOL: u32 = 1;
    pub const SYM_DOCUMENTATION: u32 = 3;
    pub const SYM_RELATIONSHIPS: u32 = 4;
    pub const SYM_KIND: u32 = 5;
    pub const SYM_DISPLAY_NAME: u32 = 6;
    pub const SYM_SIGNATURE_DOCUMENTATION: u32 = 7;
    pub const SYM_ENCLOSING_SYMBOL: u32 = 8;

    pub const REL_SYMBOL: u32 = 1;
    pub const REL_IS_REFERENCE: u32 = 2;
    pub const REL_IS_IMPLEMENTATION: u32 = 3;
    pub const REL_IS_TYPE_DEFINITION: u32 = 4;
    pub const REL_IS_DEFINITION: u32 = 5;
}

const WT_VARINT: u8 = 0;
const WT_I64: u8 = 1;
const WT_LEN: u8 = 2;
const WT_I32: u8 = 5;

/// `SymbolRole.Definition` (scip.proto).
pub const ROLE_DEFINITION: i32 = 0x1;

/// A document's `position_encoding`: what an occurrence's `character` counts.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[non_exhaustive]
pub enum PositionEncoding {
    /// 0: the producer did not say. Columns are unambiguous only over ASCII.
    Unspecified,
    /// 1: UTF-8 code units (bytes).
    Utf8,
    /// 2: UTF-16 code units.
    Utf16,
    /// 3: UTF-32 code units (Unicode scalar values).
    Utf32,
    /// A value this decoder does not know; treated like `Unspecified`.
    Unknown(i32),
}

impl PositionEncoding {
    pub fn from_wire(v: i32) -> Self {
        match v {
            0 => PositionEncoding::Unspecified,
            1 => PositionEncoding::Utf8,
            2 => PositionEncoding::Utf16,
            3 => PositionEncoding::Utf32,
            other => PositionEncoding::Unknown(other),
        }
    }

    pub fn name(self) -> &'static str {
        match self {
            PositionEncoding::Unspecified => "unspecified",
            PositionEncoding::Utf8 => "utf8",
            PositionEncoding::Utf16 => "utf16",
            PositionEncoding::Utf32 => "utf32",
            PositionEncoding::Unknown(_) => "unknown",
        }
    }
}

/// A half-open `[start, end)` source range, 0-based lines, columns in the document's
/// [`PositionEncoding`] (convert them with `scip::byte_range`).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[non_exhaustive]
pub struct Range {
    pub start_line: u32,
    pub start_character: u32,
    pub end_line: u32,
    pub end_character: u32,
}

impl Range {
    /// A range from wire integers, or `None` when a value is negative or the end
    /// precedes the start.
    pub fn new(
        start_line: i32,
        start_character: i32,
        end_line: i32,
        end_character: i32,
    ) -> Option<Range> {
        let r = Range {
            start_line: u32::try_from(start_line).ok()?,
            start_character: u32::try_from(start_character).ok()?,
            end_line: u32::try_from(end_line).ok()?,
            end_character: u32::try_from(end_character).ok()?,
        };
        ((r.end_line, r.end_character) >= (r.start_line, r.start_character)).then_some(r)
    }
}

/// Which field an occurrence's range came from.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[non_exhaustive]
pub enum RangeForm {
    /// `single_line_range` (8) or `multi_line_range` (9); preferred when present.
    Typed,
    /// The deprecated packed `range` (1), used only when no typed range is present.
    Deprecated,
    /// Neither field was present.
    Missing,
}

/// One occurrence, borrowed from the decoder's buffer for the visitor call.
#[derive(Clone, Copy, Debug)]
#[non_exhaustive]
pub struct Occurrence<'a> {
    pub symbol: &'a str,
    pub symbol_roles: i32,
    /// The range, `None` when it is missing or invalid (wrong element count, negative,
    /// end before start). `range_form` says which field it came from.
    pub range: Option<Range>,
    pub range_form: RangeForm,
    /// The typed enclosing range (10, 11), else the deprecated one (7).
    pub enclosing_range: Option<Range>,
}

impl Occurrence<'_> {
    pub fn is_definition(&self) -> bool {
        self.symbol_roles & ROLE_DEFINITION != 0
    }
}

/// One relationship of a [`SymbolInfo`].
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[non_exhaustive]
pub struct Relationship<'a> {
    pub symbol: &'a str,
    pub is_reference: bool,
    pub is_implementation: bool,
    pub is_type_definition: bool,
    pub is_definition: bool,
}

/// One `SymbolInformation` (fields 1, 4 and 8), borrowed for the visitor call.
#[derive(Clone, Copy, Debug)]
#[non_exhaustive]
pub struct SymbolInfo<'a> {
    pub symbol: &'a str,
    pub enclosing_symbol: &'a str,
    raw: &'a [u8],
}

impl<'a> SymbolInfo<'a> {
    /// Its relationships, decoded lazily from the validated message (no allocation, so
    /// a symbol with millions of relationships costs no memory).
    pub fn relationships(&self) -> Relationships<'a> {
        Relationships {
            cur: Cur::new(self.raw),
        }
    }
}

/// Iterator over a validated `SymbolInformation`'s relationships.
pub struct Relationships<'a> {
    cur: Cur<'a>,
}

impl<'a> Iterator for Relationships<'a> {
    type Item = Relationship<'a>;

    fn next(&mut self) -> Option<Relationship<'a>> {
        // The message validated before the visitor saw it; an error here cannot
        // happen, and ends the iteration rather than panicking if it did.
        while !self.cur.done() {
            let (f, wt) = self.cur.tag().ok()?;
            if f == field::SYM_RELATIONSHIPS && wt == WT_LEN {
                let body = self.cur.len_bytes().ok()?;
                return parse_relationship(body, &REPARSE, &mut DocCounts::default()).ok();
            }
            self.cur.skip(wt).ok()?;
        }
        None
    }
}

/// The index's `Metadata`.
#[derive(Clone, Copy, Debug, Default)]
#[non_exhaustive]
pub struct Metadata<'a> {
    pub protocol_version: i32,
    pub tool_name: &'a str,
    pub tool_version: &'a str,
    pub project_root: &'a str,
    pub text_document_encoding: i32,
}

/// A validated document's header, handed to every visitor call for that document.
#[derive(Clone, Copy, Debug)]
#[non_exhaustive]
pub struct Document<'a> {
    pub relative_path: &'a str,
    pub language: &'a str,
    pub position_encoding: PositionEncoding,
    pub occurrences: u32,
    pub symbols: u32,
    /// The encoded size of the document message.
    pub bytes: u64,
    /// Read by seeking (larger than the buffer) rather than from the buffer.
    pub seeked: bool,
}

/// Why a document (or metadata or external symbol) was refused.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
#[non_exhaustive]
pub enum Refusal {
    /// A message inside it is larger than the buffer, or it is larger than the buffer
    /// and cannot be read by seeking.
    DocTooLarge,
    /// More than `Limits::max_occurrences` occurrences.
    TooManyOccurrences,
    /// A string the decoder reads is longer than `Limits::max_string_bytes`.
    StringTooLong,
    /// Bad varint, length, wire type or UTF-8 inside the message.
    Malformed,
    /// `relative_path` is empty or not canonical (scip.proto `Document.relative_path`:
    /// relative, '/'-separated, no empty, '.' or '..' components).
    BadPath,
}

impl Refusal {
    pub fn code(self) -> &'static str {
        match self {
            Refusal::DocTooLarge => "scip_doc_too_large",
            Refusal::TooManyOccurrences => "scip_too_many_occurrences",
            Refusal::StringTooLong => "scip_string_too_long",
            Refusal::Malformed => "scip_malformed",
            Refusal::BadPath => "scip_bad_path",
        }
    }
}

/// The decoder's callbacks. Every method has a no-op default.
pub trait Visitor {
    fn metadata(&mut self, _m: &Metadata<'_>) {}
    /// A document validated. Return `false` to skip its occurrences and symbols (a
    /// seeked document then costs no second pass).
    fn begin_document(&mut self, _d: &Document<'_>) -> bool {
        true
    }
    fn occurrence(&mut self, _d: &Document<'_>, _o: &Occurrence<'_>) {}
    fn symbol(&mut self, _d: &Document<'_>, _s: &SymbolInfo<'_>) {}
    fn end_document(&mut self, _d: &Document<'_>) {}
    /// A document was refused; `path` is its `relative_path` when that was read
    /// before the problem.
    fn refused_document(&mut self, _path: Option<&str>, _why: Refusal) {}
    fn external_symbol(&mut self, _s: &SymbolInfo<'_>) {}
}

/// Counts over one decode. Occurrence, symbol and unknown-field counts cover the
/// documents that were accepted, not refused ones.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
#[non_exhaustive]
pub struct Summary {
    /// The input's size.
    pub bytes: u64,
    pub metadata: u64,
    pub refused_metadata: BTreeMap<&'static str, u64>,
    pub documents: u64,
    pub buffered_documents: u64,
    pub seeked_documents: u64,
    pub refused_documents: BTreeMap<&'static str, u64>,
    pub occurrences: u64,
    pub typed_ranges: u64,
    pub deprecated_ranges: u64,
    pub missing_ranges: u64,
    pub invalid_ranges: u64,
    pub symbols: u64,
    pub relationships: u64,
    pub external_symbols: u64,
    pub refused_external_symbols: BTreeMap<&'static str, u64>,
    pub unknown_fields: u64,
}

/// A failure of the stream itself: the top-level framing is damaged, or the input
/// could not be read.
#[derive(Debug)]
#[non_exhaustive]
pub enum WireError {
    Io(io::Error),
    Malformed { offset: u64, what: &'static str },
}

impl fmt::Display for WireError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            WireError::Io(e) => write!(f, "scip_io: {e}"),
            WireError::Malformed { offset, what } => {
                write!(f, "scip_malformed at byte {offset}: {what}")
            }
        }
    }
}

impl std::error::Error for WireError {}

impl From<io::Error> for WireError {
    fn from(e: io::Error) -> Self {
        WireError::Io(e)
    }
}

/// A problem inside a message.
#[derive(Debug)]
enum Bad {
    Malformed(&'static str),
    StringTooLong,
    TooManyOccurrences,
    TooLarge,
}

impl Bad {
    fn refusal(&self) -> Refusal {
        match self {
            Bad::Malformed(_) => Refusal::Malformed,
            Bad::StringTooLong => Refusal::StringTooLong,
            Bad::TooManyOccurrences => Refusal::TooManyOccurrences,
            Bad::TooLarge => Refusal::DocTooLarge,
        }
    }

    fn what(&self) -> &'static str {
        match self {
            Bad::Malformed(w) => w,
            Bad::StringTooLong => "string longer than the cap",
            Bad::TooManyOccurrences => "too many occurrences",
            Bad::TooLarge => "message larger than the buffer",
        }
    }
}

/// A source-level failure: I/O (fatal) or a problem in the bytes.
enum SBad {
    Io(io::Error),
    Bad(Bad),
}

impl From<Bad> for SBad {
    fn from(b: Bad) -> Self {
        SBad::Bad(b)
    }
}

impl From<io::Error> for SBad {
    fn from(e: io::Error) -> Self {
        SBad::Io(e)
    }
}

/// Per-document counts, merged into the summary only when the document is accepted.
#[derive(Default)]
struct DocCounts {
    unknown: u64,
    occurrences: u64,
    typed: u64,
    deprecated: u64,
    missing: u64,
    invalid: u64,
    symbols: u64,
    relationships: u64,
}

impl Summary {
    fn merge(&mut self, c: &DocCounts) {
        self.unknown_fields += c.unknown;
        self.occurrences += c.occurrences;
        self.typed_ranges += c.typed;
        self.deprecated_ranges += c.deprecated;
        self.missing_ranges += c.missing;
        self.invalid_ranges += c.invalid;
        self.symbols += c.symbols;
        self.relationships += c.relationships;
    }
}

fn bump(map: &mut BTreeMap<&'static str, u64>, why: Refusal) {
    *map.entry(why.code()).or_default() += 1;
}

// ---- in-memory cursor ---------------------------------------------------------------

/// A cursor over one message held in memory.
struct Cur<'a> {
    b: &'a [u8],
    pos: usize,
}

impl<'a> Cur<'a> {
    fn new(b: &'a [u8]) -> Self {
        Cur { b, pos: 0 }
    }

    fn done(&self) -> bool {
        self.pos >= self.b.len()
    }

    fn varint(&mut self) -> Result<u64, Bad> {
        let mut v: u64 = 0;
        for i in 0..MAX_VARINT_BYTES {
            let Some(&byte) = self.b.get(self.pos) else {
                return Err(Bad::Malformed("truncated varint"));
            };
            self.pos += 1;
            if i == MAX_VARINT_BYTES - 1 && byte > 1 {
                return Err(Bad::Malformed("varint overflows 64 bits"));
            }
            v |= u64::from(byte & 0x7f) << (7 * i);
            if byte < 0x80 {
                return Ok(v);
            }
        }
        Err(Bad::Malformed("varint longer than 10 bytes"))
    }

    fn tag(&mut self) -> Result<(u32, u8), Bad> {
        split_tag(self.varint()?)
    }

    fn fixed(&mut self, n: usize) -> Result<(), Bad> {
        if self.b.len() - self.pos < n {
            return Err(Bad::Malformed("truncated fixed-width field"));
        }
        self.pos += n;
        Ok(())
    }

    fn len_bytes(&mut self) -> Result<&'a [u8], Bad> {
        let n = self.varint()?;
        let rest = (self.b.len() - self.pos) as u64;
        if n > rest {
            return Err(Bad::Malformed("length past the end of its message"));
        }
        let start = self.pos;
        self.pos += n as usize;
        Ok(&self.b[start..self.pos])
    }

    fn string(&mut self, lim: &Limits) -> Result<&'a str, Bad> {
        let b = self.len_bytes()?;
        as_str(b, lim)
    }

    fn skip(&mut self, wt: u8) -> Result<(), Bad> {
        match wt {
            WT_VARINT => self.varint().map(drop),
            WT_I64 => self.fixed(8),
            WT_LEN => self.len_bytes().map(drop),
            WT_I32 => self.fixed(4),
            _ => Err(Bad::Malformed("unsupported wire type")),
        }
    }
}

fn split_tag(v: u64) -> Result<(u32, u8), Bad> {
    let wt = (v & 7) as u8;
    let f = v >> 3;
    if f == 0 || f > (1 << 29) - 1 {
        return Err(Bad::Malformed("field number out of range"));
    }
    if !matches!(wt, WT_VARINT | WT_I64 | WT_LEN | WT_I32) {
        return Err(Bad::Malformed("group or reserved wire type"));
    }
    Ok((f as u32, wt))
}

fn as_str<'a>(b: &'a [u8], lim: &Limits) -> Result<&'a str, Bad> {
    if b.len() > lim.max_string_bytes {
        return Err(Bad::StringTooLong);
    }
    std::str::from_utf8(b).map_err(|_| Bad::Malformed("string is not UTF-8"))
}

/// protobuf `int32`: the low 32 bits of the varint (negative values are sign-extended
/// to ten bytes on the wire).
fn int32(v: u64) -> i32 {
    v as u32 as i32
}

fn expect(wt: u8, want: u8) -> Result<(), Bad> {
    if wt == want {
        Ok(())
    } else {
        Err(Bad::Malformed("known field with the wrong wire type"))
    }
}

// ---- message parsers ----------------------------------------------------------------

/// Up to four values of a deprecated `repeated int32` range.
#[derive(Default)]
struct Ints {
    v: [i32; 4],
    n: usize,
}

impl Ints {
    fn push(&mut self, x: i32) {
        if let Some(slot) = self.v.get_mut(self.n) {
            *slot = x;
        }
        self.n = self.n.saturating_add(1);
    }

    /// Packed (wire type 2) or unpacked (wire type 0) elements.
    fn read(&mut self, cur: &mut Cur<'_>, wt: u8) -> Result<(), Bad> {
        match wt {
            WT_VARINT => {
                let v = cur.varint()?;
                self.push(int32(v));
            }
            WT_LEN => {
                let mut packed = Cur::new(cur.len_bytes()?);
                while !packed.done() {
                    let v = packed.varint()?;
                    self.push(int32(v));
                }
            }
            _ => return Err(Bad::Malformed("known field with the wrong wire type")),
        }
        Ok(())
    }

    /// Three elements `[line, start, end]` or four `[start_line, start, end_line, end]`.
    fn range(&self) -> Option<Range> {
        let v = self.v;
        match self.n {
            3 => Range::new(v[0], v[1], v[0], v[2]),
            4 => Range::new(v[0], v[1], v[2], v[3]),
            _ => None,
        }
    }
}

/// `SingleLineRange` (multi = false) or `MultiLineRange`.
fn parse_typed_range(b: &[u8], multi: bool, c: &mut DocCounts) -> Result<Option<Range>, Bad> {
    let mut cur = Cur::new(b);
    let mut v = [0i32; 4];
    let fields: u32 = if multi { 4 } else { 3 };
    while !cur.done() {
        let (f, wt) = cur.tag()?;
        if (1..=fields).contains(&f) {
            expect(wt, WT_VARINT)?;
            v[(f - 1) as usize] = int32(cur.varint()?);
        } else {
            cur.skip(wt)?;
            c.unknown += 1;
        }
    }
    Ok(if multi {
        Range::new(v[0], v[1], v[2], v[3])
    } else {
        Range::new(v[0], v[1], v[0], v[2])
    })
}

fn parse_occurrence<'a>(
    b: &'a [u8],
    lim: &Limits,
    c: &mut DocCounts,
) -> Result<Occurrence<'a>, Bad> {
    let mut cur = Cur::new(b);
    let mut symbol = "";
    let mut roles = 0i32;
    let mut deprecated = Ints::default();
    let mut deprecated_enclosing = Ints::default();
    // oneof typed_range / typed_enclosing_range: the last member seen wins
    let mut typed: Option<Option<Range>> = None;
    let mut typed_enclosing: Option<Option<Range>> = None;
    while !cur.done() {
        let (f, wt) = cur.tag()?;
        match f {
            field::OCC_RANGE => deprecated.read(&mut cur, wt)?,
            field::OCC_ENCLOSING_RANGE => deprecated_enclosing.read(&mut cur, wt)?,
            field::OCC_SYMBOL => {
                expect(wt, WT_LEN)?;
                symbol = cur.string(lim)?;
            }
            field::OCC_ROLES => {
                expect(wt, WT_VARINT)?;
                roles = int32(cur.varint()?);
            }
            field::OCC_SINGLE_LINE_RANGE | field::OCC_MULTI_LINE_RANGE => {
                expect(wt, WT_LEN)?;
                let body = cur.len_bytes()?;
                typed = Some(parse_typed_range(
                    body,
                    f == field::OCC_MULTI_LINE_RANGE,
                    c,
                )?);
            }
            field::OCC_SINGLE_LINE_ENCLOSING | field::OCC_MULTI_LINE_ENCLOSING => {
                expect(wt, WT_LEN)?;
                let body = cur.len_bytes()?;
                typed_enclosing = Some(parse_typed_range(
                    body,
                    f == field::OCC_MULTI_LINE_ENCLOSING,
                    c,
                )?);
            }
            field::OCC_OVERRIDE_DOCUMENTATION | field::OCC_SYNTAX_KIND | field::OCC_DIAGNOSTICS => {
                cur.skip(wt)?;
            }
            _ => {
                cur.skip(wt)?;
                c.unknown += 1;
            }
        }
    }
    let (range, range_form) = match typed {
        Some(r) => (r, RangeForm::Typed),
        None if deprecated.n > 0 => (deprecated.range(), RangeForm::Deprecated),
        None => (None, RangeForm::Missing),
    };
    match range_form {
        RangeForm::Typed => c.typed += 1,
        RangeForm::Deprecated => c.deprecated += 1,
        RangeForm::Missing => c.missing += 1,
    }
    if range.is_none() && range_form != RangeForm::Missing {
        c.invalid += 1;
    }
    let enclosing_range = match typed_enclosing {
        Some(r) => r,
        None => deprecated_enclosing.range(),
    };
    Ok(Occurrence {
        symbol,
        symbol_roles: roles,
        range,
        range_form,
        enclosing_range,
    })
}

fn parse_bool(cur: &mut Cur<'_>, wt: u8) -> Result<bool, Bad> {
    expect(wt, WT_VARINT)?;
    Ok(cur.varint()? != 0)
}

fn parse_relationship<'a>(
    b: &'a [u8],
    lim: &Limits,
    c: &mut DocCounts,
) -> Result<Relationship<'a>, Bad> {
    let mut cur = Cur::new(b);
    let mut r = Relationship {
        symbol: "",
        is_reference: false,
        is_implementation: false,
        is_type_definition: false,
        is_definition: false,
    };
    while !cur.done() {
        let (f, wt) = cur.tag()?;
        match f {
            field::REL_SYMBOL => {
                expect(wt, WT_LEN)?;
                r.symbol = cur.string(lim)?;
            }
            field::REL_IS_REFERENCE => r.is_reference = parse_bool(&mut cur, wt)?,
            field::REL_IS_IMPLEMENTATION => r.is_implementation = parse_bool(&mut cur, wt)?,
            field::REL_IS_TYPE_DEFINITION => r.is_type_definition = parse_bool(&mut cur, wt)?,
            field::REL_IS_DEFINITION => r.is_definition = parse_bool(&mut cur, wt)?,
            _ => {
                cur.skip(wt)?;
                c.unknown += 1;
            }
        }
    }
    Ok(r)
}

fn parse_symbol<'a>(b: &'a [u8], lim: &Limits, c: &mut DocCounts) -> Result<SymbolInfo<'a>, Bad> {
    let mut cur = Cur::new(b);
    let mut s = SymbolInfo {
        symbol: "",
        enclosing_symbol: "",
        raw: b,
    };
    while !cur.done() {
        let (f, wt) = cur.tag()?;
        match f {
            field::SYM_SYMBOL => {
                expect(wt, WT_LEN)?;
                s.symbol = cur.string(lim)?;
            }
            field::SYM_ENCLOSING_SYMBOL => {
                expect(wt, WT_LEN)?;
                s.enclosing_symbol = cur.string(lim)?;
            }
            field::SYM_RELATIONSHIPS => {
                expect(wt, WT_LEN)?;
                parse_relationship(cur.len_bytes()?, lim, c)?;
                c.relationships += 1;
            }
            field::SYM_DOCUMENTATION
            | field::SYM_KIND
            | field::SYM_DISPLAY_NAME
            | field::SYM_SIGNATURE_DOCUMENTATION => cur.skip(wt)?,
            _ => {
                cur.skip(wt)?;
                c.unknown += 1;
            }
        }
    }
    Ok(s)
}

fn parse_metadata<'a>(b: &'a [u8], lim: &Limits, c: &mut DocCounts) -> Result<Metadata<'a>, Bad> {
    let mut cur = Cur::new(b);
    let mut m = Metadata::default();
    while !cur.done() {
        let (f, wt) = cur.tag()?;
        match f {
            field::METADATA_VERSION => {
                expect(wt, WT_VARINT)?;
                m.protocol_version = int32(cur.varint()?);
            }
            field::METADATA_TOOL_INFO => {
                expect(wt, WT_LEN)?;
                let mut tool = Cur::new(cur.len_bytes()?);
                while !tool.done() {
                    let (f, wt) = tool.tag()?;
                    match f {
                        field::TOOL_NAME => {
                            expect(wt, WT_LEN)?;
                            m.tool_name = tool.string(lim)?;
                        }
                        field::TOOL_VERSION => {
                            expect(wt, WT_LEN)?;
                            m.tool_version = tool.string(lim)?;
                        }
                        field::TOOL_ARGUMENTS => tool.skip(wt)?,
                        _ => {
                            tool.skip(wt)?;
                            c.unknown += 1;
                        }
                    }
                }
            }
            field::METADATA_PROJECT_ROOT => {
                expect(wt, WT_LEN)?;
                m.project_root = cur.string(lim)?;
            }
            field::METADATA_TEXT_ENCODING => {
                expect(wt, WT_VARINT)?;
                m.text_document_encoding = int32(cur.varint()?);
            }
            _ => {
                cur.skip(wt)?;
                c.unknown += 1;
            }
        }
    }
    Ok(m)
}

/// scip.proto `Document.relative_path`: relative, '/'-separated, canonical.
pub fn is_canonical_relative_path(p: &str) -> bool {
    !p.is_empty()
        && !p.contains('\\')
        && !p.contains('\0')
        && p.split('/').all(|c| !c.is_empty() && c != "." && c != "..")
}

// ---- message sources ----------------------------------------------------------------

/// Where a document's fields come from: the in-memory buffer, or the seekable stream.
/// One document routine runs over both, so the two paths cannot drift apart.
trait Source {
    fn pos(&self) -> u64;
    fn varint(&mut self, end: u64) -> Result<u64, SBad>;
    /// `n` bytes, which the caller checked fit before `end`. The slice lives until the
    /// next call.
    fn take(&mut self, n: u64, lim: &Limits) -> Result<&[u8], SBad>;
    fn advance(&mut self, n: u64) -> Result<(), SBad>;
    fn rewind(&mut self, to: u64) -> Result<(), SBad>;

    fn tag(&mut self, end: u64) -> Result<(u32, u8), SBad> {
        Ok(split_tag(self.varint(end)?)?)
    }

    /// A length prefix, checked against `end`.
    fn len_prefix(&mut self, end: u64) -> Result<u64, SBad> {
        let n = self.varint(end)?;
        if n > end - self.pos() {
            return Err(Bad::Malformed("length past the end of its message").into());
        }
        Ok(n)
    }

    fn skip_field(&mut self, wt: u8, end: u64) -> Result<(), SBad> {
        let n = match wt {
            WT_VARINT => return self.varint(end).map(drop),
            WT_I64 => 8,
            WT_I32 => 4,
            WT_LEN => self.len_prefix(end)?,
            _ => return Err(Bad::Malformed("unsupported wire type").into()),
        };
        if n > end - self.pos() {
            return Err(Bad::Malformed("truncated fixed-width field").into());
        }
        self.advance(n)
    }
}

/// A buffered document.
struct SliceSource<'b> {
    b: &'b [u8],
    pos: u64,
}

impl Source for SliceSource<'_> {
    fn pos(&self) -> u64 {
        self.pos
    }

    fn varint(&mut self, end: u64) -> Result<u64, SBad> {
        let end = (end as usize).min(self.b.len());
        let mut cur = Cur::new(&self.b[..end]);
        cur.pos = self.pos as usize;
        let v = cur.varint()?;
        self.pos = cur.pos as u64;
        Ok(v)
    }

    fn take(&mut self, n: u64, lim: &Limits) -> Result<&[u8], SBad> {
        if n > lim.max_doc_bytes as u64 {
            return Err(Bad::TooLarge.into());
        }
        let start = self.pos as usize;
        self.pos += n;
        Ok(&self.b[start..self.pos as usize])
    }

    fn advance(&mut self, n: u64) -> Result<(), SBad> {
        self.pos += n;
        Ok(())
    }

    fn rewind(&mut self, to: u64) -> Result<(), SBad> {
        self.pos = to;
        Ok(())
    }
}

/// The input file, read through one buffered reader and one reusable message buffer.
struct Stream<R> {
    r: BufReader<R>,
    pos: u64,
    len: u64,
    buf: Vec<u8>,
}

impl<R: Read + Seek> Stream<R> {
    fn new(mut r: R) -> io::Result<Self> {
        let len = r.seek(SeekFrom::End(0))?;
        r.seek(SeekFrom::Start(0))?;
        Ok(Stream {
            r: BufReader::with_capacity(64 << 10, r),
            pos: 0,
            len,
            buf: Vec::new(),
        })
    }

    fn byte(&mut self) -> io::Result<Option<u8>> {
        if self.pos >= self.len {
            return Ok(None);
        }
        let Some(&b) = self.r.fill_buf()?.first() else {
            return Ok(None);
        };
        self.r.consume(1);
        self.pos += 1;
        Ok(Some(b))
    }

    /// Read `n` bytes into the shared buffer.
    fn fill(&mut self, n: usize) -> io::Result<()> {
        self.buf.clear();
        self.buf.resize(n, 0);
        self.r.read_exact(&mut self.buf)?;
        self.pos += n as u64;
        Ok(())
    }

    fn seek_to(&mut self, to: u64) -> io::Result<()> {
        if to != self.pos {
            let delta = i64::try_from(to as i128 - self.pos as i128)
                .map_err(|_| io::Error::other("seek out of range"))?;
            self.r.seek_relative(delta)?;
            self.pos = to;
        }
        Ok(())
    }
}

impl<R: Read + Seek> Source for Stream<R> {
    fn pos(&self) -> u64 {
        self.pos
    }

    fn varint(&mut self, end: u64) -> Result<u64, SBad> {
        let mut v: u64 = 0;
        for i in 0..MAX_VARINT_BYTES {
            if self.pos >= end {
                return Err(Bad::Malformed("truncated varint").into());
            }
            let Some(byte) = self.byte()? else {
                return Err(Bad::Malformed("truncated varint").into());
            };
            if i == MAX_VARINT_BYTES - 1 && byte > 1 {
                return Err(Bad::Malformed("varint overflows 64 bits").into());
            }
            v |= u64::from(byte & 0x7f) << (7 * i);
            if byte < 0x80 {
                return Ok(v);
            }
        }
        Err(Bad::Malformed("varint longer than 10 bytes").into())
    }

    fn take(&mut self, n: u64, lim: &Limits) -> Result<&[u8], SBad> {
        if n > lim.max_doc_bytes as u64 {
            return Err(Bad::TooLarge.into());
        }
        self.fill(n as usize)?;
        Ok(&self.buf)
    }

    fn advance(&mut self, n: u64) -> Result<(), SBad> {
        Ok(self.seek_to(self.pos + n)?)
    }

    fn rewind(&mut self, to: u64) -> Result<(), SBad> {
        Ok(self.seek_to(to)?)
    }
}

// ---- documents ----------------------------------------------------------------------

/// A validated document's header, owned so the second pass can borrow the source.
struct DocHead {
    path: String,
    language: String,
    encoding: PositionEncoding,
    occurrences: u32,
    symbols: u32,
}

/// First pass over the document at `start..end`: read its header and validate every
/// message the second pass will visit. On failure, the path when it was read first.
fn validate_document<S: Source>(
    src: &mut S,
    end: u64,
    lim: &Limits,
    c: &mut DocCounts,
) -> Result<DocHead, (Option<String>, SBad)> {
    let mut head = DocHead {
        path: String::new(),
        language: String::new(),
        encoding: PositionEncoding::Unspecified,
        occurrences: 0,
        symbols: 0,
    };
    let mut seen_path = false;
    let fail = |head: &DocHead, seen: bool, e: SBad| (seen.then(|| head.path.clone()), e);
    while src.pos() < end {
        let step = (|| -> Result<(), SBad> {
            let (f, wt) = src.tag(end)?;
            match f {
                field::DOC_RELATIVE_PATH | field::DOC_LANGUAGE => {
                    expect(wt, WT_LEN)?;
                    let n = src.len_prefix(end)?;
                    if n > lim.max_string_bytes as u64 {
                        return Err(Bad::StringTooLong.into());
                    }
                    let s = as_str(src.take(n, lim)?, lim)?.to_owned();
                    if f == field::DOC_RELATIVE_PATH {
                        head.path = s;
                        seen_path = true;
                    } else {
                        head.language = s;
                    }
                }
                field::DOC_POSITION_ENCODING => {
                    expect(wt, WT_VARINT)?;
                    head.encoding = PositionEncoding::from_wire(int32(src.varint(end)?));
                }
                field::DOC_OCCURRENCES => {
                    expect(wt, WT_LEN)?;
                    let n = src.len_prefix(end)?;
                    parse_occurrence(src.take(n, lim)?, lim, c)?;
                    head.occurrences += 1;
                    c.occurrences += 1;
                    if head.occurrences > lim.max_occurrences {
                        return Err(Bad::TooManyOccurrences.into());
                    }
                }
                field::DOC_SYMBOLS => {
                    expect(wt, WT_LEN)?;
                    let n = src.len_prefix(end)?;
                    parse_symbol(src.take(n, lim)?, lim, c)?;
                    // uncapped (symbols are streamed, never held), so saturate
                    head.symbols = head.symbols.saturating_add(1);
                    c.symbols += 1;
                }
                field::DOC_TEXT => src.skip_field(wt, end)?,
                _ => {
                    src.skip_field(wt, end)?;
                    c.unknown += 1;
                }
            }
            Ok(())
        })();
        if let Err(e) = step {
            return Err(fail(&head, seen_path, e));
        }
    }
    Ok(head)
}

/// Second pass: visit the occurrences and symbols of a validated document.
fn visit_document<S: Source, V: Visitor>(
    src: &mut S,
    end: u64,
    lim: &Limits,
    doc: &Document<'_>,
    v: &mut V,
) -> Result<(), SBad> {
    let mut scratch = DocCounts::default();
    while src.pos() < end {
        let (f, wt) = src.tag(end)?;
        match (f, wt) {
            (field::DOC_OCCURRENCES, WT_LEN) => {
                let n = src.len_prefix(end)?;
                let occ = parse_occurrence(src.take(n, lim)?, lim, &mut scratch)?;
                v.occurrence(doc, &occ);
            }
            (field::DOC_SYMBOLS, WT_LEN) => {
                let n = src.len_prefix(end)?;
                let sym = parse_symbol(src.take(n, lim)?, lim, &mut scratch)?;
                v.symbol(doc, &sym);
            }
            _ => src.skip_field(wt, end)?,
        }
    }
    Ok(())
}

/// Validate, then visit, the document at `start..end` of `src`. Only I/O is fatal.
fn document<S: Source, V: Visitor>(
    src: &mut S,
    start: u64,
    end: u64,
    lim: &Limits,
    v: &mut V,
    sum: &mut Summary,
    seeked: bool,
) -> io::Result<()> {
    let mut c = DocCounts::default();
    let refuse = |v: &mut V, sum: &mut Summary, path: Option<&str>, why: Refusal| {
        bump(&mut sum.refused_documents, why);
        v.refused_document(path, why);
    };
    let head = match validate_document(src, end, lim, &mut c) {
        Ok(h) => h,
        Err((_, SBad::Io(e))) => return Err(e),
        Err((path, SBad::Bad(b))) => {
            refuse(v, sum, path.as_deref(), b.refusal());
            return Ok(());
        }
    };
    if !is_canonical_relative_path(&head.path) {
        refuse(v, sum, Some(&head.path), Refusal::BadPath);
        return Ok(());
    }
    sum.merge(&c);
    sum.documents += 1;
    if seeked {
        sum.seeked_documents += 1;
    } else {
        sum.buffered_documents += 1;
    }
    let doc = Document {
        relative_path: &head.path,
        language: &head.language,
        position_encoding: head.encoding,
        occurrences: head.occurrences,
        symbols: head.symbols,
        bytes: end - start,
        seeked,
    };
    if v.begin_document(&doc) {
        src.rewind(start).map_err(sbad_io)?;
        // The first pass validated these bytes, so only I/O can fail here, or a file
        // rewritten between a seeked document's two passes: that fails the decode
        // rather than ending the document early.
        visit_document(src, end, lim, &doc, v).map_err(sbad_io)?;
    }
    v.end_document(&doc);
    Ok(())
}

fn sbad_io(e: SBad) -> io::Error {
    match e {
        SBad::Io(e) => e,
        SBad::Bad(b) => io::Error::other(format!(
            "scip input changed while it was read: {}",
            b.what()
        )),
    }
}

// ---- the index stream ---------------------------------------------------------------

/// Decode a SCIP index from `r`, calling `v` for its metadata, documents and external
/// symbols in stream order.
pub fn decode<R: Read + Seek, V: Visitor>(
    r: R,
    lim: Limits,
    v: &mut V,
) -> Result<Summary, WireError> {
    let mut s = Stream::new(r)?;
    let mut sum = Summary {
        bytes: s.len,
        ..Summary::default()
    };
    let len = s.len;
    while s.pos < len {
        let at = s.pos;
        let malformed = |what: &'static str| WireError::Malformed { offset: at, what };
        let top = |e: SBad| match e {
            SBad::Io(e) => WireError::Io(e),
            SBad::Bad(b) => malformed(b.what()),
        };
        let (f, wt) = s.tag(len).map_err(top)?;
        match f {
            field::INDEX_METADATA | field::INDEX_DOCUMENTS | field::INDEX_EXTERNAL_SYMBOLS => {
                if wt != WT_LEN {
                    return Err(malformed("Index field is not length-delimited"));
                }
                let n = s.len_prefix(len).map_err(top)?;
                let start = s.pos;
                let end = start + n;
                if f == field::INDEX_DOCUMENTS {
                    if n <= lim.max_doc_bytes as u64 {
                        s.fill(n as usize)?;
                        let mut buf = std::mem::take(&mut s.buf);
                        let res = document(
                            &mut SliceSource { b: &buf, pos: 0 },
                            0,
                            n,
                            &lim,
                            v,
                            &mut sum,
                            false,
                        );
                        buf.clear();
                        s.buf = buf;
                        res?;
                    } else {
                        document(&mut s, start, end, &lim, v, &mut sum, true)?;
                    }
                } else if n > lim.max_doc_bytes as u64 {
                    let map = if f == field::INDEX_METADATA {
                        &mut sum.refused_metadata
                    } else {
                        &mut sum.refused_external_symbols
                    };
                    bump(map, Refusal::DocTooLarge);
                } else {
                    s.fill(n as usize)?;
                    let mut c = DocCounts::default();
                    let lim_ref = &lim;
                    if f == field::INDEX_METADATA {
                        match parse_metadata(&s.buf, lim_ref, &mut c) {
                            Ok(m) => {
                                sum.metadata += 1;
                                sum.unknown_fields += c.unknown;
                                v.metadata(&m);
                            }
                            Err(b) => bump(&mut sum.refused_metadata, b.refusal()),
                        }
                    } else {
                        match parse_symbol(&s.buf, lim_ref, &mut c) {
                            Ok(sym) => {
                                sum.external_symbols += 1;
                                sum.unknown_fields += c.unknown;
                                sum.relationships += c.relationships;
                                v.external_symbol(&sym);
                            }
                            Err(b) => bump(&mut sum.refused_external_symbols, b.refusal()),
                        }
                    }
                }
                s.seek_to(end)?;
            }
            _ => {
                s.skip_field(wt, len).map_err(top)?;
                sum.unknown_fields += 1;
            }
        }
    }
    Ok(sum)
}

#[cfg(test)]
mod tests;
