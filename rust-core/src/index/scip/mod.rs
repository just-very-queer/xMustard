// SPDX-License-Identifier: Apache-2.0
//
// Copyright the SCIP Code Intelligence Protocol contributors (Sourcegraph, Inc. and
// the scip-code contributors)
// Copyright (c) 2026 xMustard contributors
//
// Position-encoding and path semantics follow scip.proto at upstream commit f07c097
// (2026-10-02): `PositionEncoding` (UTF-8, UTF-16 and UTF-32 code-unit offsets from
// the line start) and `Document.relative_path`. Changes made by xMustard
// contributors: the conversion to byte columns over a line's lossy UTF-8 text, the
// refusal of columns that split a character or are ambiguous, and the `scip-scan`
// report are xMustard's own; no upstream code is translated in this file.

//! SCIP input (I-SCIPWIRE): the streaming wire decoder ([`wire`]), position
//! conversion to byte columns, and `xmustard-core index scip-scan`.
//!
//! SCIP is used as truth and as an overlay, never as identity: nothing here touches
//! the index. `scip-scan` decodes a `.scip` file in bounded memory and reports what it
//! holds and how much of it maps onto the checkout's bytes; it is the internal probe
//! the memory gate runs and the base of `index scip-compare` (EVAL-TRUTH.B) and
//! `index import-scip` (G-SCIP).
//!
//! Columns: an occurrence's `character` counts code units of the document's
//! `position_encoding`. [`byte_column`] turns it into a byte offset in the line's
//! lossy UTF-8 text, the text the index stores (`String::from_utf8_lossy`): each
//! maximal invalid sequence is one U+FFFD, which is one UTF-16 or UTF-32 code unit and
//! three UTF-8 code units and bytes. Both the units counted and the offset returned are
//! over that text, so a byte column indexes the index's stored file text and chunk
//! offsets, not the raw file bytes, once a line holds invalid UTF-8. A column inside a
//! character (inside a multi-byte UTF-8 sequence, between the halves of a surrogate
//! pair, or inside the U+FFFD standing for an invalid sequence), past the end of its
//! line, or on a line that does not exist is refused, never clamped. With no encoding
//! (`UnspecifiedPositionEncoding`) or an unknown one, a column is converted only when
//! the line is ASCII up to it, where every encoding agrees; otherwise it is
//! `ambiguous_encoding`.
//!
//! Lines follow the index's model (`chunks::line_starts`, `chunks::line_count`): a
//! line ends at `\n`, and a trailing `\n` does not start another line.

pub mod wire;

use std::collections::BTreeMap;
use std::fs::File;
use std::path::Path;

use serde_json::{Value, json};

pub use wire::{PositionEncoding, Range};

/// A checkpoint every this many lines...
const CHECKPOINT_LINES: u32 = 64;
/// ...or at the first line start at least this many bytes past the previous one.
const CHECKPOINT_BYTES: usize = 4096;

/// A source file's text and a sparse line index, for column conversion.
///
/// Lines follow the index's model: a line ends at `\n` (kept out of the line), a
/// trailing `\n` does not start another line, and an empty file has no lines. A line's
/// bytes are the raw file's; [`byte_column`] measures them as lossy UTF-8. The lines of
/// the raw and the lossy text are the same lines, since `\n` never belongs to an invalid
/// sequence.
///
/// Memory: no table of every line start (a 1 MiB file of empty lines would need about
/// a million). A checkpoint (line, start byte) is kept for line 0 and for the first line
/// start at least `CHECKPOINT_LINES` lines or `CHECKPOINT_BYTES` bytes past the
/// previous checkpoint: at most `lines / 64 + bytes / 4096 + 1` entries of 8 bytes, 128
/// KiB for that file. Finding a line scans forward from its checkpoint over fewer than
/// 64 newlines and 4 KiB.
pub struct Lines {
    text: Vec<u8>,
    checkpoints: Vec<(u32, u32)>,
    count: u32,
}

impl Lines {
    /// `None` for a text of 4 GiB or more: byte offsets are `u32`, as in the index.
    pub fn new(text: Vec<u8>) -> Option<Lines> {
        let len = u32::try_from(text.len()).ok()?;
        let mut checkpoints = Vec::new();
        let mut count = 0u32;
        if len > 0 {
            checkpoints.push((0, 0));
            count = 1;
            let (mut last_line, mut last_byte) = (0u32, 0usize);
            for i in memchr::memchr_iter(b'\n', &text) {
                let start = i + 1;
                if start >= text.len() {
                    break;
                }
                let line = count;
                count += 1;
                if line - last_line >= CHECKPOINT_LINES || start - last_byte >= CHECKPOINT_BYTES {
                    // `start < len <= u32::MAX`
                    checkpoints.push((line, start as u32));
                    (last_line, last_byte) = (line, start);
                }
            }
        }
        checkpoints.shrink_to_fit();
        Some(Lines {
            text,
            checkpoints,
            count,
        })
    }

    /// The number of lines (the index's `chunks::line_count`).
    pub fn count(&self) -> u32 {
        self.count
    }

    /// Line `n` (0-based) without its `\n`.
    pub fn line(&self, n: u32) -> Option<&[u8]> {
        if n >= self.count {
            return None;
        }
        // the last checkpoint at or before `n`; checkpoint 0 is line 0
        let k = self.checkpoints.partition_point(|&(l, _)| l <= n) - 1;
        let (from, at) = self.checkpoints[k];
        let mut start = at as usize;
        for _ in from..n {
            // line `n` exists, so every line before it ends in `\n`
            start += memchr::memchr(b'\n', &self.text[start..])? + 1;
        }
        let end = memchr::memchr(b'\n', &self.text[start..]).map_or(self.text.len(), |e| start + e);
        Some(&self.text[start..end])
    }

    /// Heap bytes the line index holds beyond the text.
    pub fn index_bytes(&self) -> usize {
        self.checkpoints.capacity() * std::mem::size_of::<(u32, u32)>()
    }
}

/// Why a column could not be converted.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
#[non_exhaustive]
pub enum ColumnIssue {
    NoSuchLine,
    PastEndOfLine,
    /// The column falls inside one character (for UTF-16, between the halves of a
    /// surrogate pair).
    SplitsCharacter,
    /// No or an unknown encoding, and non-ASCII text before the column.
    Ambiguous,
}

impl ColumnIssue {
    pub fn code(self) -> &'static str {
        match self {
            ColumnIssue::NoSuchLine => "no_such_line",
            ColumnIssue::PastEndOfLine => "past_end_of_line",
            ColumnIssue::SplitsCharacter => "splits_character",
            ColumnIssue::Ambiguous => "ambiguous_encoding",
        }
    }
}

/// The byte offset, in `line`'s lossy UTF-8 text, of code-unit column `character`.
pub fn byte_column(line: &[u8], character: u32, enc: PositionEncoding) -> Result<u32, ColumnIssue> {
    let width: fn(char) -> u64 = match enc {
        PositionEncoding::Utf8 => |ch| ch.len_utf8() as u64,
        PositionEncoding::Utf16 => |ch| ch.len_utf16() as u64,
        PositionEncoding::Utf32 => |_| 1,
        // an ASCII prefix reads the same raw and lossy, in every encoding
        PositionEncoding::Unspecified | PositionEncoding::Unknown(_) => {
            return match line.get(..character as usize) {
                None => Err(ColumnIssue::PastEndOfLine),
                Some(prefix) if prefix.is_ascii() => Ok(character),
                Some(_) => Err(ColumnIssue::Ambiguous),
            };
        }
    };
    unit_column(line, character, width)
}

/// Code units of `width` each to a byte offset, both over the lossy UTF-8 text of
/// `line`: each maximal invalid sequence reads as one U+FFFD.
fn unit_column(line: &[u8], character: u32, width: fn(char) -> u64) -> Result<u32, ColumnIssue> {
    let target = u64::from(character);
    let mut units: u64 = 0;
    let mut byte: usize = 0;
    let chars = line.utf8_chunks().flat_map(|chunk| {
        let invalid = (!chunk.invalid().is_empty()).then_some(char::REPLACEMENT_CHARACTER);
        chunk.valid().chars().chain(invalid)
    });
    for ch in chars {
        if units >= target {
            break;
        }
        let w = width(ch);
        if units + w > target {
            return Err(ColumnIssue::SplitsCharacter);
        }
        units += w;
        byte += ch.len_utf8();
    }
    if units == target {
        u32::try_from(byte).map_err(|_| ColumnIssue::PastEndOfLine)
    } else {
        Err(ColumnIssue::PastEndOfLine)
    }
}

/// A range in byte columns: 0-based lines, byte offsets within each line.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[non_exhaustive]
pub struct ByteRange {
    pub start_line: u32,
    pub start_byte: u32,
    pub end_line: u32,
    pub end_byte: u32,
}

/// Convert a SCIP range to byte columns over `lines`.
pub fn byte_range(
    lines: &Lines,
    r: &Range,
    enc: PositionEncoding,
) -> Result<ByteRange, ColumnIssue> {
    let col = |line: u32, character: u32| {
        let text = lines.line(line).ok_or(ColumnIssue::NoSuchLine)?;
        byte_column(text, character, enc)
    };
    Ok(ByteRange {
        start_line: r.start_line,
        start_byte: col(r.start_line, r.start_character)?,
        end_line: r.end_line,
        end_byte: col(r.end_line, r.end_character)?,
    })
}

/// `scip-scan`'s visitor: counts, plus column conversion against the checkout.
struct Scan<'r> {
    root: &'r Path,
    max_file_size: u64,
    lines: Option<Lines>,
    encodings: BTreeMap<&'static str, u64>,
    sources_read: u64,
    sources_unread: BTreeMap<&'static str, u64>,
    definitions: u64,
    converted: u64,
    unconverted: BTreeMap<&'static str, u64>,
}

impl wire::Visitor for Scan<'_> {
    fn begin_document(&mut self, d: &wire::Document<'_>) -> bool {
        *self
            .encodings
            .entry(d.position_encoding.name())
            .or_default() += 1;
        self.lines = None;
        if d.occurrences == 0 {
            return true;
        }
        // `Lines` offsets are u32: refuse a larger source before reading it
        let cap = self.max_file_size.min(u64::from(u32::MAX));
        match crate::symbolgraph::read_source_beneath(self.root, Path::new(d.relative_path), cap) {
            Ok(text) => {
                self.sources_read += 1;
                self.lines = Lines::new(text);
            }
            Err(e) => *self.sources_unread.entry(e.reason()).or_default() += 1,
        }
        true
    }

    fn occurrence(&mut self, d: &wire::Document<'_>, o: &wire::Occurrence<'_>) {
        if o.is_definition() {
            self.definitions += 1;
        }
        let why = match (&o.range, &self.lines) {
            (None, _) => "no_range",
            (Some(_), None) => "source_unread",
            (Some(r), Some(lines)) => match byte_range(lines, r, d.position_encoding) {
                Ok(_) => {
                    self.converted += 1;
                    return;
                }
                Err(e) => e.code(),
            },
        };
        *self.unconverted.entry(why).or_default() += 1;
    }

    fn end_document(&mut self, _d: &wire::Document<'_>) {
        self.lines = None;
    }
}

/// `xmustard-core index scip-scan <root> --scip FILE`: decode `FILE` in bounded memory
/// and report its contents and how many occurrence ranges convert to byte columns
/// against the checkout at `root` (source files read confined beneath `root`, at most
/// `max_file_size` bytes each).
pub fn scan(root: &Path, scip: &Path, max_file_size: u64) -> Result<Value, String> {
    let file = File::open(scip).map_err(|e| format!("{}: {e}", scip.display()))?;
    let mut v = Scan {
        root,
        max_file_size,
        lines: None,
        encodings: BTreeMap::new(),
        sources_read: 0,
        sources_unread: BTreeMap::new(),
        definitions: 0,
        converted: 0,
        unconverted: BTreeMap::new(),
    };
    let s = wire::decode(file, wire::Limits::DEFAULT, &mut v).map_err(|e| e.to_string())?;
    Ok(json!({
        "command": "scip-scan",
        "bytes": s.bytes,
        "metadata": {"read": s.metadata, "refused": s.refused_metadata},
        "documents": {
            "visited": s.documents,
            "buffered": s.buffered_documents,
            "seeked": s.seeked_documents,
            "refused": s.refused_documents,
            "position_encodings": v.encodings,
        },
        "occurrences": {
            "total": s.occurrences,
            "definitions": v.definitions,
            "typed_ranges": s.typed_ranges,
            "deprecated_ranges": s.deprecated_ranges,
            "missing_ranges": s.missing_ranges,
            "invalid_ranges": s.invalid_ranges,
            "converted": v.converted,
            "unconverted": v.unconverted,
        },
        "symbols": s.symbols,
        "relationships": s.relationships,
        "external_symbols": {"read": s.external_symbols, "refused": s.refused_external_symbols},
        "unknown_fields": s.unknown_fields,
        "sources": {"read": v.sources_read, "unread": v.sources_unread},
        "limits": {
            "max_doc_bytes": wire::Limits::DEFAULT.max_doc_bytes,
            "max_string_bytes": wire::Limits::DEFAULT.max_string_bytes,
            "max_occurrences": wire::Limits::DEFAULT.max_occurrences,
        },
    }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::index::chunks;

    fn lines(text: &[u8]) -> Lines {
        Lines::new(text.to_vec()).unwrap()
    }

    #[test]
    fn utf16_columns_convert_over_non_ascii_text() {
        // "🚀 Woo": scip.proto's own example; 'W' is UTF-16 column 3, UTF-32 column 2,
        // byte 5.
        let line = "🚀 Woo".as_bytes();
        assert_eq!(byte_column(line, 3, PositionEncoding::Utf16), Ok(5));
        assert_eq!(byte_column(line, 2, PositionEncoding::Utf32), Ok(5));
        assert_eq!(byte_column(line, 5, PositionEncoding::Utf8), Ok(5));
        // column 1 is between the surrogate halves of the rocket
        assert_eq!(
            byte_column(line, 1, PositionEncoding::Utf16),
            Err(ColumnIssue::SplitsCharacter)
        );
        // end of line is a valid half-open end; one past is not
        assert_eq!(byte_column(line, 6, PositionEncoding::Utf16), Ok(8));
        assert_eq!(
            byte_column(line, 7, PositionEncoding::Utf16),
            Err(ColumnIssue::PastEndOfLine)
        );
        // BMP non-ASCII: "é" is one UTF-16 unit and two bytes
        let line = "let café = naïve;".as_bytes();
        assert_eq!(byte_column(line, 11, PositionEncoding::Utf16), Ok(12));
        assert_eq!(byte_column(line, 16, PositionEncoding::Utf16), Ok(18));
        // a whole range on a later line
        let lines = lines("fn main() {\n    let 名前 = \"x\";\n}\n".as_bytes());
        let r = Range::new(1, 8, 1, 10).unwrap();
        assert_eq!(
            byte_range(&lines, &r, PositionEncoding::Utf16),
            Ok(ByteRange {
                start_line: 1,
                start_byte: 8,
                end_line: 1,
                end_byte: 14
            })
        );
        assert_eq!(
            byte_range(
                &lines,
                &Range::new(9, 0, 9, 1).unwrap(),
                PositionEncoding::Utf16
            ),
            Err(ColumnIssue::NoSuchLine)
        );
    }

    #[test]
    fn unspecified_encoding_converts_only_over_ascii() {
        let line = "a = \"é\"; b".as_bytes();
        assert_eq!(byte_column(line, 4, PositionEncoding::Unspecified), Ok(4));
        assert_eq!(
            byte_column(line, 9, PositionEncoding::Unspecified),
            Err(ColumnIssue::Ambiguous)
        );
        assert_eq!(byte_column(line, 4, PositionEncoding::from_wire(9)), Ok(4));
    }

    #[test]
    fn utf8_columns_inside_a_character_are_refused() {
        let line = "let é".as_bytes();
        assert_eq!(byte_column(line, 4, PositionEncoding::Utf8), Ok(4));
        // the second byte of 'é'
        assert_eq!(
            byte_column(line, 5, PositionEncoding::Utf8),
            Err(ColumnIssue::SplitsCharacter)
        );
        assert_eq!(byte_column(line, 6, PositionEncoding::Utf8), Ok(6));
        assert_eq!(
            byte_column(line, 7, PositionEncoding::Utf8),
            Err(ColumnIssue::PastEndOfLine)
        );
        assert_eq!(
            byte_column("é".as_bytes(), 1, PositionEncoding::Utf8),
            Err(ColumnIssue::SplitsCharacter)
        );
        // the rocket is four bytes: columns 1-3 fall inside it
        let line = "🚀 Woo".as_bytes();
        for c in 1..4 {
            assert_eq!(
                byte_column(line, c, PositionEncoding::Utf8),
                Err(ColumnIssue::SplitsCharacter),
                "column {c}"
            );
        }
        assert_eq!(byte_column(line, 4, PositionEncoding::Utf8), Ok(4));
    }

    #[test]
    fn invalid_utf8_reads_as_one_replacement_character_of_the_stored_text() {
        // 0xff, and the truncated sequence e2 82, are each one maximal invalid
        // sequence: one U+FFFD, one UTF-16 or UTF-32 unit, three UTF-8 units and bytes.
        // The offsets index the lossy text the index stores, not the raw bytes.
        for line in [&b"\xffx"[..], &b"\xe2\x82x"[..]] {
            let stored = String::from_utf8_lossy(line).into_owned().into_bytes();
            let x = stored.iter().position(|b| *b == b'x').unwrap();
            assert_eq!(x, 3);
            assert_eq!(byte_column(line, 1, PositionEncoding::Utf16), Ok(3));
            assert_eq!(byte_column(line, 1, PositionEncoding::Utf32), Ok(3));
            assert_eq!(byte_column(line, 3, PositionEncoding::Utf8), Ok(3));
            assert_eq!(byte_column(line, 2, PositionEncoding::Utf16), Ok(4));
            assert_eq!(byte_column(line, 4, PositionEncoding::Utf8), Ok(4));
            // inside the U+FFFD
            assert_eq!(
                byte_column(line, 1, PositionEncoding::Utf8),
                Err(ColumnIssue::SplitsCharacter)
            );
            assert_eq!(
                byte_column(line, 3, PositionEncoding::Utf16),
                Err(ColumnIssue::PastEndOfLine)
            );
        }
        // a column after the invalid sequence and a valid non-ASCII character
        let line = b"\xff\xc3\xa9y";
        let stored = String::from_utf8_lossy(line).into_owned().into_bytes();
        let y = stored.iter().position(|b| *b == b'y').unwrap() as u32;
        assert_eq!(byte_column(line, 2, PositionEncoding::Utf16), Ok(y));
        assert_eq!(byte_column(line, 5, PositionEncoding::Utf8), Ok(y));
        // no encoding: only an ASCII prefix converts
        assert_eq!(
            byte_column(b"ab\xff", 2, PositionEncoding::Unspecified),
            Ok(2)
        );
        assert_eq!(
            byte_column(b"ab\xff", 3, PositionEncoding::Unspecified),
            Err(ColumnIssue::Ambiguous)
        );
    }

    #[test]
    fn lines_follow_the_index_line_model() {
        let l = lines(b"ab\r\ncd\n");
        assert_eq!(l.count(), 2);
        assert_eq!(l.line(0), Some(&b"ab\r"[..]));
        assert_eq!(l.line(1), Some(&b"cd"[..]));
        // a trailing newline does not start a line
        assert_eq!(l.line(2), None);
        assert_eq!(
            byte_range(&l, &Range::new(2, 0, 2, 0).unwrap(), PositionEncoding::Utf8),
            Err(ColumnIssue::NoSuchLine)
        );
        for text in [
            &b""[..],
            b"\n",
            b"\n\n",
            b"a",
            b"a\n",
            b"a\nb",
            b"a\n\nb\n",
            b"\xff\n\xfe",
        ] {
            let l = lines(text);
            let want = chunks::line_count(&chunks::line_starts(text));
            assert_eq!(l.count(), want, "{text:?}");
            assert_eq!(l.line(want), None, "{text:?}");
            if want > 0 {
                assert!(l.line(want - 1).is_some(), "{text:?}");
            }
        }
    }

    #[test]
    fn sparse_line_index_finds_every_line() {
        // short lines past the 64-line checkpoints and long ones past the 4 KiB ones
        let mut text = Vec::new();
        let mut want: Vec<Vec<u8>> = Vec::new();
        for n in 0..3000usize {
            let len = match n % 97 {
                0 => 9000,
                1 => 4095,
                2 => 4096,
                _ => n % 13,
            };
            let line: Vec<u8> = (0..len).map(|i| b'a' + ((i + n) % 26) as u8).collect();
            text.extend_from_slice(&line);
            text.push(b'\n');
            want.push(line);
        }
        text.extend_from_slice(b"tail");
        want.push(b"tail".to_vec());
        let l = lines(&text);
        assert_eq!(l.count() as usize, want.len());
        for (n, w) in want.iter().enumerate() {
            assert_eq!(l.line(n as u32), Some(&w[..]), "line {n}");
        }
        assert_eq!(l.line(want.len() as u32), None);
        // backwards too: lookups do not depend on order
        for n in (0..want.len()).rev().step_by(7) {
            assert_eq!(l.line(n as u32), Some(&want[n][..]), "line {n}");
        }
    }

    #[test]
    fn line_index_of_a_newline_dense_source_stays_small() {
        // A 1 MiB source (the default max_file_size) of empty lines: a start per line
        // would be a million entries, 8 MiB as usize, beside the decoder's 8 MiB document.
        let text = vec![b'\n'; 1 << 20];
        let l = lines(&text);
        let bytes = l.index_bytes();
        assert!(bytes <= 160 << 10, "line index holds {bytes} bytes");
        assert_eq!(l.count(), 1 << 20);
        assert_eq!(l.line((1 << 20) - 1), Some(&b""[..]));
    }
}
