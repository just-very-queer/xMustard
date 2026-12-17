// SPDX-License-Identifier: Apache-2.0
//
// Copyright the SCIP Code Intelligence Protocol contributors (Sourcegraph, Inc. and
// the scip-code contributors)
// Copyright (c) 2026 xMustard contributors
//
// Tests of the decoder in wire.rs, whose module they belong to and whose licence they
// keep. The fixtures encode messages by scip.proto's field numbers at upstream commit
// f07c097 (2026-10-02), cited as the wire contract; the tests themselves are written
// by xMustard contributors, and no upstream test code is translated.

//! Tests for the SCIP wire decoder: range precedence, the seeking path, the caps,
//! unknown fields, top-level damage, and a seeded fuzz of garbage and truncation.

use super::*;
use std::io::Cursor;

// ---- a minimal protobuf encoder for fixtures ---------------------------------------

fn put_varint(out: &mut Vec<u8>, mut v: u64) {
    while v >= 0x80 {
        out.push((v as u8) | 0x80);
        v >>= 7;
    }
    out.push(v as u8);
}

fn put_tag(out: &mut Vec<u8>, f: u32, wt: u8) {
    put_varint(out, (u64::from(f) << 3) | u64::from(wt));
}

fn put_len(out: &mut Vec<u8>, f: u32, body: &[u8]) {
    put_tag(out, f, WT_LEN);
    put_varint(out, body.len() as u64);
    out.extend_from_slice(body);
}

fn put_int(out: &mut Vec<u8>, f: u32, v: i64) {
    put_tag(out, f, WT_VARINT);
    put_varint(out, v as u64);
}

fn packed(vals: &[i32]) -> Vec<u8> {
    let mut b = Vec::new();
    for v in vals {
        put_varint(&mut b, i64::from(*v) as u64);
    }
    b
}

fn single(line: i32, s: i32, e: i32) -> Vec<u8> {
    let mut b = Vec::new();
    put_int(&mut b, 1, line.into());
    put_int(&mut b, 2, s.into());
    put_int(&mut b, 3, e.into());
    b
}

fn multi(sl: i32, sc: i32, el: i32, ec: i32) -> Vec<u8> {
    let mut b = Vec::new();
    put_int(&mut b, 1, sl.into());
    put_int(&mut b, 2, sc.into());
    put_int(&mut b, 3, el.into());
    put_int(&mut b, 4, ec.into());
    b
}

#[derive(Default, Clone)]
struct Occ {
    symbol: String,
    roles: i32,
    single: Option<(i32, i32, i32)>,
    multi: Option<(i32, i32, i32, i32)>,
    deprecated: Option<Vec<i32>>,
    deprecated_unpacked: bool,
    enclosing_single: Option<(i32, i32, i32)>,
    enclosing_deprecated: Option<Vec<i32>>,
}

impl Occ {
    fn encode(&self) -> Vec<u8> {
        let mut b = Vec::new();
        if let Some(d) = &self.deprecated {
            if self.deprecated_unpacked {
                for v in d {
                    put_int(&mut b, field::OCC_RANGE, (*v).into());
                }
            } else {
                put_len(&mut b, field::OCC_RANGE, &packed(d));
            }
        }
        if !self.symbol.is_empty() {
            put_len(&mut b, field::OCC_SYMBOL, self.symbol.as_bytes());
        }
        if self.roles != 0 {
            put_int(&mut b, field::OCC_ROLES, self.roles.into());
        }
        if let Some(d) = &self.enclosing_deprecated {
            put_len(&mut b, field::OCC_ENCLOSING_RANGE, &packed(d));
        }
        if let Some((l, s, e)) = self.single {
            put_len(&mut b, field::OCC_SINGLE_LINE_RANGE, &single(l, s, e));
        }
        if let Some((a, b2, c, d)) = self.multi {
            put_len(&mut b, field::OCC_MULTI_LINE_RANGE, &multi(a, b2, c, d));
        }
        if let Some((l, s, e)) = self.enclosing_single {
            put_len(&mut b, field::OCC_SINGLE_LINE_ENCLOSING, &single(l, s, e));
        }
        b
    }
}

fn rel(symbol: &str, implementation: bool) -> Vec<u8> {
    let mut b = Vec::new();
    put_len(&mut b, field::REL_SYMBOL, symbol.as_bytes());
    put_int(&mut b, field::REL_IS_REFERENCE, 1);
    if implementation {
        put_int(&mut b, field::REL_IS_IMPLEMENTATION, 1);
    }
    b
}

fn symbol_info(symbol: &str, rels: &[(&str, bool)]) -> Vec<u8> {
    let mut b = Vec::new();
    put_len(&mut b, field::SYM_SYMBOL, symbol.as_bytes());
    put_len(&mut b, field::SYM_DOCUMENTATION, b"docs are skipped");
    for (s, i) in rels {
        put_len(&mut b, field::SYM_RELATIONSHIPS, &rel(s, *i));
    }
    put_len(&mut b, field::SYM_ENCLOSING_SYMBOL, b"local 0");
    b
}

/// A document; `encoding` is written after the occurrences when `encoding_last`.
fn doc(path: &str, encoding: i64, encoding_last: bool, occs: &[Occ], syms: &[Vec<u8>]) -> Vec<u8> {
    let mut b = Vec::new();
    put_len(&mut b, field::DOC_LANGUAGE, b"rust");
    put_len(&mut b, field::DOC_RELATIVE_PATH, path.as_bytes());
    if !encoding_last {
        put_int(&mut b, field::DOC_POSITION_ENCODING, encoding);
    }
    for o in occs {
        put_len(&mut b, field::DOC_OCCURRENCES, &o.encode());
    }
    for s in syms {
        put_len(&mut b, field::DOC_SYMBOLS, s);
    }
    put_len(&mut b, field::DOC_TEXT, b"text is skipped");
    if encoding_last {
        put_int(&mut b, field::DOC_POSITION_ENCODING, encoding);
    }
    b
}

fn metadata(tool: &str) -> Vec<u8> {
    let mut t = Vec::new();
    put_len(&mut t, field::TOOL_NAME, tool.as_bytes());
    put_len(&mut t, field::TOOL_VERSION, b"1.2.3");
    put_len(&mut t, field::TOOL_ARGUMENTS, b"--flag");
    let mut b = Vec::new();
    put_int(&mut b, field::METADATA_VERSION, 0);
    put_len(&mut b, field::METADATA_TOOL_INFO, &t);
    put_len(&mut b, field::METADATA_PROJECT_ROOT, b"file:///repo");
    put_int(&mut b, field::METADATA_TEXT_ENCODING, 1);
    b
}

/// An index from its top-level fields, and the offsets where each field ends.
fn index(fields: &[(u32, Vec<u8>)]) -> (Vec<u8>, Vec<usize>) {
    let mut out = Vec::new();
    let mut ends = Vec::new();
    for (f, body) in fields {
        put_len(&mut out, *f, body);
        ends.push(out.len());
    }
    (out, ends)
}

// ---- a recording visitor -----------------------------------------------------------

#[derive(Default)]
struct Log {
    events: Vec<String>,
}

impl Visitor for Log {
    fn metadata(&mut self, m: &Metadata<'_>) {
        self.events.push(format!(
            "meta {} {} {} {}",
            m.tool_name, m.tool_version, m.project_root, m.text_document_encoding
        ));
    }
    fn begin_document(&mut self, d: &Document<'_>) -> bool {
        self.events.push(format!(
            "doc {} {} {} occ={} sym={}",
            d.relative_path,
            d.language,
            d.position_encoding.name(),
            d.occurrences,
            d.symbols
        ));
        true
    }
    fn occurrence(&mut self, d: &Document<'_>, o: &Occurrence<'_>) {
        self.events.push(format!(
            "occ {} {} {} {:?} {:?} {:?} {}",
            d.position_encoding.name(),
            o.symbol,
            o.symbol_roles,
            o.range,
            o.range_form,
            o.enclosing_range,
            o.is_definition()
        ));
    }
    fn symbol(&mut self, _d: &Document<'_>, s: &SymbolInfo<'_>) {
        let rels: Vec<String> = s
            .relationships()
            .map(|r| format!("{}:{}:{}", r.symbol, r.is_reference, r.is_implementation))
            .collect();
        self.events.push(format!(
            "sym {} {} {:?}",
            s.symbol, s.enclosing_symbol, rels
        ));
    }
    fn end_document(&mut self, d: &Document<'_>) {
        self.events.push(format!("end {}", d.relative_path));
    }
    fn refused_document(&mut self, path: Option<&str>, why: Refusal) {
        self.events.push(format!("refused {path:?} {}", why.code()));
    }
    fn external_symbol(&mut self, s: &SymbolInfo<'_>) {
        self.events.push(format!("ext {}", s.symbol));
    }
}

fn run(bytes: &[u8], lim: Limits) -> (Result<Summary, WireError>, Vec<String>) {
    let mut log = Log::default();
    let r = decode(Cursor::new(bytes.to_vec()), lim, &mut log);
    (r, log.events)
}

fn ok(bytes: &[u8], lim: Limits) -> (Summary, Vec<String>) {
    let (r, events) = run(bytes, lim);
    (r.expect("decode"), events)
}

fn sample_index() -> Vec<u8> {
    let occ = |sym: &str, line: i32| Occ {
        symbol: sym.into(),
        roles: if line == 0 { ROLE_DEFINITION } else { 8 },
        single: Some((line, 4, 9)),
        ..Occ::default()
    };
    let (out, _) = index(&[
        (field::INDEX_METADATA, metadata("scip-test")),
        (
            field::INDEX_DOCUMENTS,
            doc(
                "src/a.rs",
                2,
                true,
                &[
                    occ("pkg a/f().", 0),
                    occ("pkg a/g().", 3),
                    occ("pkg b/h().", 7),
                ],
                &[symbol_info(
                    "pkg a/f().",
                    &[("pkg i/F#", true), ("pkg a/g().", false)],
                )],
            ),
        ),
        (
            field::INDEX_DOCUMENTS,
            doc(
                "src/b.rs",
                1,
                false,
                &[occ("pkg b/h().", 0)],
                &[symbol_info("pkg b/h().", &[])],
            ),
        ),
        (
            field::INDEX_EXTERNAL_SYMBOLS,
            symbol_info("ext std/Vec#", &[]),
        ),
    ]);
    out
}

// ---- tests --------------------------------------------------------------------------

#[test]
fn typed_ranges_win_over_deprecated_and_deprecated_is_the_fallback() {
    let occs = [
        // both forms: the typed one wins
        Occ {
            symbol: "both".into(),
            single: Some((1, 2, 5)),
            deprecated: Some(vec![9, 9, 9]),
            ..Occ::default()
        },
        // only deprecated, three elements: single line
        Occ {
            symbol: "dep3".into(),
            deprecated: Some(vec![4, 1, 6]),
            ..Occ::default()
        },
        // only deprecated, four elements, unpacked on the wire
        Occ {
            symbol: "dep4".into(),
            deprecated: Some(vec![4, 1, 6, 2]),
            deprecated_unpacked: true,
            ..Occ::default()
        },
        // typed multi-line
        Occ {
            symbol: "multi".into(),
            multi: Some((2, 0, 5, 1)),
            deprecated: Some(vec![0, 0, 0]),
            ..Occ::default()
        },
        // deprecated with five elements is invalid
        Occ {
            symbol: "dep5".into(),
            deprecated: Some(vec![1, 2, 3, 4, 5]),
            ..Occ::default()
        },
        // a negative typed range is invalid even though the deprecated one is fine
        Occ {
            symbol: "negative".into(),
            single: Some((-1, 0, 1)),
            deprecated: Some(vec![1, 0, 1]),
            ..Occ::default()
        },
        // end before start is invalid
        Occ {
            symbol: "backwards".into(),
            single: Some((3, 5, 2)),
            ..Occ::default()
        },
        // no range at all; enclosing typed wins over deprecated
        Occ {
            symbol: "bare".into(),
            enclosing_single: Some((7, 0, 3)),
            enclosing_deprecated: Some(vec![9, 9, 9]),
            ..Occ::default()
        },
        // deprecated enclosing only
        Occ {
            symbol: "encl".into(),
            single: Some((0, 0, 1)),
            enclosing_deprecated: Some(vec![0, 0, 2, 0]),
            ..Occ::default()
        },
    ];
    let (bytes, _) = index(&[(field::INDEX_DOCUMENTS, doc("a.rs", 1, false, &occs, &[]))]);
    let mut seen = Vec::new();
    struct Grab<'v>(&'v mut Vec<(String, Option<Range>, RangeForm, Option<Range>)>);
    impl Visitor for Grab<'_> {
        fn occurrence(&mut self, _d: &Document<'_>, o: &Occurrence<'_>) {
            self.0.push((
                o.symbol.to_string(),
                o.range,
                o.range_form,
                o.enclosing_range,
            ));
        }
    }
    let sum = decode(Cursor::new(bytes), Limits::DEFAULT, &mut Grab(&mut seen)).unwrap();
    let r = |a, b, c, d| Range::new(a, b, c, d);
    let want = vec![
        ("both".to_string(), r(1, 2, 1, 5), RangeForm::Typed, None),
        ("dep3".into(), r(4, 1, 4, 6), RangeForm::Deprecated, None),
        ("dep4".into(), r(4, 1, 6, 2), RangeForm::Deprecated, None),
        ("multi".into(), r(2, 0, 5, 1), RangeForm::Typed, None),
        ("dep5".into(), None, RangeForm::Deprecated, None),
        ("negative".into(), None, RangeForm::Typed, None),
        ("backwards".into(), None, RangeForm::Typed, None),
        ("bare".into(), None, RangeForm::Missing, r(7, 0, 7, 3)),
        (
            "encl".into(),
            r(0, 0, 0, 1),
            RangeForm::Typed,
            r(0, 0, 2, 0),
        ),
    ];
    assert_eq!(seen, want);
    assert_eq!(sum.occurrences, 9);
    assert_eq!(sum.typed_ranges, 5);
    assert_eq!(sum.deprecated_ranges, 3);
    assert_eq!(sum.missing_ranges, 1);
    assert_eq!(sum.invalid_ranges, 3);
}

#[test]
fn a_document_decodes_with_its_header_symbols_relationships_and_metadata() {
    let (sum, events) = ok(&sample_index(), Limits::DEFAULT);
    assert_eq!(
        events,
        vec![
            "meta scip-test 1.2.3 file:///repo 1",
            "doc src/a.rs rust utf16 occ=3 sym=1",
            "occ utf16 pkg a/f(). 1 Some(Range { start_line: 0, start_character: 4, end_line: 0, end_character: 9 }) Typed None true",
            "occ utf16 pkg a/g(). 8 Some(Range { start_line: 3, start_character: 4, end_line: 3, end_character: 9 }) Typed None false",
            "occ utf16 pkg b/h(). 8 Some(Range { start_line: 7, start_character: 4, end_line: 7, end_character: 9 }) Typed None false",
            "sym pkg a/f(). local 0 [\"pkg i/F#:true:true\", \"pkg a/g().:true:false\"]",
            "end src/a.rs",
            "doc src/b.rs rust utf8 occ=1 sym=1",
            "occ utf8 pkg b/h(). 1 Some(Range { start_line: 0, start_character: 4, end_line: 0, end_character: 9 }) Typed None true",
            "sym pkg b/h(). local 0 []",
            "end src/b.rs",
            "ext ext std/Vec#",
        ]
    );
    assert_eq!(sum.documents, 2);
    assert_eq!(sum.buffered_documents, 2);
    assert_eq!(sum.seeked_documents, 0);
    assert_eq!(sum.symbols, 2);
    assert_eq!(sum.relationships, 2);
    assert_eq!(sum.external_symbols, 1);
    assert_eq!(sum.metadata, 1);
    assert_eq!(sum.unknown_fields, 0);
}

#[test]
fn a_seeked_document_visits_exactly_what_the_buffer_would() {
    let bytes = sample_index();
    let (buffered, want) = ok(&bytes, Limits::DEFAULT);
    // both documents are larger than 80 bytes, every message inside is smaller
    let (seeked, got) = ok(&bytes, Limits::with_doc_bytes(80));
    assert_eq!(
        got, want,
        "the encoding written after the occurrences still applies"
    );
    assert_eq!(seeked.seeked_documents, 2);
    assert_eq!(seeked.buffered_documents, 0);
    let normalize = |mut s: Summary| {
        s.buffered_documents = 0;
        s.seeked_documents = 0;
        s
    };
    assert_eq!(normalize(seeked), normalize(buffered));
}

#[test]
fn a_message_larger_than_the_buffer_refuses_only_its_document() {
    let big = Occ {
        symbol: "x".repeat(200),
        single: Some((0, 0, 1)),
        ..Occ::default()
    };
    let small = Occ {
        symbol: "y".into(),
        single: Some((0, 0, 1)),
        ..Occ::default()
    };
    let (bytes, _) = index(&[
        (
            field::INDEX_DOCUMENTS,
            doc("big.rs", 1, false, &[small.clone(), big], &[]),
        ),
        (
            field::INDEX_DOCUMENTS,
            doc("ok.rs", 1, false, &[small], &[]),
        ),
    ]);
    let (sum, events) = ok(&bytes, Limits::with_doc_bytes(128));
    assert_eq!(events[0], "refused Some(\"big.rs\") scip_doc_too_large");
    assert_eq!(events[1], "doc ok.rs rust utf8 occ=1 sym=0");
    assert_eq!(sum.documents, 1);
    assert_eq!(sum.refused_documents.get("scip_doc_too_large"), Some(&1));
    // refused documents contribute no counts
    assert_eq!(sum.occurrences, 1);
}

#[test]
fn strings_past_the_cap_refuse_the_document() {
    let long = Occ {
        symbol: "s".repeat(Limits::DEFAULT.max_string_bytes + 1),
        ..Occ::default()
    };
    let fine = Occ {
        symbol: "s".repeat(Limits::DEFAULT.max_string_bytes),
        ..Occ::default()
    };
    let (bytes, _) = index(&[
        (
            field::INDEX_DOCUMENTS,
            doc("long.rs", 1, false, &[long], &[]),
        ),
        (
            field::INDEX_DOCUMENTS,
            doc("fine.rs", 1, false, &[fine], &[]),
        ),
        (
            field::INDEX_DOCUMENTS,
            doc(&"p".repeat(70_000), 1, false, &[], &[]),
        ),
    ]);
    let (sum, events) = ok(&bytes, Limits::DEFAULT);
    assert_eq!(events[0], "refused Some(\"long.rs\") scip_string_too_long");
    assert!(events[1].starts_with("doc fine.rs"));
    assert_eq!(events.last().unwrap(), "refused None scip_string_too_long");
    assert_eq!(sum.refused_documents.get("scip_string_too_long"), Some(&2));
}

#[test]
fn more_than_two_million_occurrences_refuse_the_document() {
    // an empty occurrence is two bytes, so 2M+1 of them fit the 8 MiB buffer
    let mut body = Vec::new();
    put_len(&mut body, field::DOC_RELATIVE_PATH, b"many.rs");
    for _ in 0..=Limits::DEFAULT.max_occurrences {
        put_len(&mut body, field::DOC_OCCURRENCES, &[]);
    }
    let (bytes, _) = index(&[(field::INDEX_DOCUMENTS, body)]);
    let (sum, events) = ok(&bytes, Limits::DEFAULT);
    assert_eq!(
        events,
        vec!["refused Some(\"many.rs\") scip_too_many_occurrences"]
    );
    assert_eq!(sum.documents, 0);
    // exactly the cap is accepted (a smaller cap keeps the test fast)
    let mut lim = Limits::with_doc_bytes(1 << 20);
    lim.max_occurrences = 3;
    let mut body = Vec::new();
    put_len(&mut body, field::DOC_RELATIVE_PATH, b"three.rs");
    for _ in 0..3 {
        put_len(&mut body, field::DOC_OCCURRENCES, &[]);
    }
    let (bytes, _) = index(&[(field::INDEX_DOCUMENTS, body)]);
    let (sum, _) = ok(&bytes, lim);
    assert_eq!(
        (sum.documents, sum.occurrences, sum.missing_ranges),
        (1, 3, 3)
    );
}

#[test]
fn non_canonical_paths_are_refused() {
    for p in [
        "",
        "/abs.rs",
        "../up.rs",
        "a/../b.rs",
        "./a.rs",
        "a//b.rs",
        "a\\b.rs",
        "a/",
    ] {
        let (bytes, _) = index(&[(field::INDEX_DOCUMENTS, doc(p, 1, false, &[], &[]))]);
        let (sum, events) = ok(&bytes, Limits::DEFAULT);
        assert_eq!(
            events,
            vec![format!("refused Some({p:?}) scip_bad_path")],
            "{p:?}"
        );
        assert_eq!(sum.documents, 0);
    }
    assert!(is_canonical_relative_path("src/a.rs"));
    assert!(is_canonical_relative_path("..hidden/x.rs"));
}

#[test]
fn unknown_fields_are_skipped_and_counted_at_every_level() {
    let mut occ = Occ {
        symbol: "s".into(),
        ..Occ::default()
    }
    .encode();
    put_int(&mut occ, 50, 7); // unknown varint
    let mut range = single(1, 0, 2);
    put_tag(&mut range, 9, WT_I32);
    range.extend_from_slice(&[1, 2, 3, 4]); // unknown fixed32
    put_len(&mut occ, field::OCC_SINGLE_LINE_RANGE, &range);
    let mut relb = rel("r", false);
    put_tag(&mut relb, 9, WT_I64);
    relb.extend_from_slice(&[0; 8]); // unknown fixed64
    let mut sym = Vec::new();
    put_len(&mut sym, field::SYM_SYMBOL, b"s");
    put_len(&mut sym, field::SYM_RELATIONSHIPS, &relb);
    put_len(&mut sym, 60, b"unknown bytes");
    let mut d = Vec::new();
    put_len(&mut d, field::DOC_RELATIVE_PATH, b"u.rs");
    put_len(&mut d, field::DOC_OCCURRENCES, &occ);
    put_len(&mut d, field::DOC_SYMBOLS, &sym);
    put_int(&mut d, 99, 1);
    let mut meta = metadata("t");
    put_int(&mut meta, 30, 1);
    let mut bytes = Vec::new();
    put_len(&mut bytes, field::INDEX_METADATA, &meta);
    put_int(&mut bytes, 15, 1);
    put_tag(&mut bytes, 16, WT_I64);
    bytes.extend_from_slice(&[0; 8]);
    put_len(&mut bytes, 17, b"later Index field");
    put_tag(&mut bytes, 18, WT_I32);
    bytes.extend_from_slice(&[0; 4]);
    put_len(&mut bytes, field::INDEX_DOCUMENTS, &d);
    let (sum, events) = ok(&bytes, Limits::DEFAULT);
    // meta 1, index 4, document 1, occurrence 1, range 1, symbol 1, relationship 1
    assert_eq!(sum.unknown_fields, 10);
    assert_eq!(sum.documents, 1);
    assert!(
        events
            .iter()
            .any(|e| e.starts_with("occ unspecified s 0 Some(Range { start_line: 1")),
        "{events:?}"
    );
    // the same through the seeking path
    let (seeked, _) = ok(&bytes, Limits::with_doc_bytes(48));
    assert_eq!(seeked.seeked_documents, 1);
    assert_eq!(seeked.unknown_fields, 10);
}

#[test]
fn damage_to_the_top_level_framing_fails_the_stream() {
    let cases: Vec<(&str, Vec<u8>)> = vec![
        ("group wire type", vec![(5 << 3) | 3]),
        ("reserved wire type", vec![(5 << 3) | 6]),
        ("field number zero", vec![2]),
        ("eleven-byte varint", vec![0x80; 11]),
        ("tenth varint byte past 64 bits", {
            let mut v = vec![0xff; 9];
            v.push(0x02);
            v
        }),
        ("truncated tag", vec![0x80]),
        ("length past the end", vec![0x12, 0x05, 0x0a]),
        ("document not length-delimited", vec![0x10, 0x01]),
        ("truncated fixed64", vec![(15 << 3) | 1, 0, 0]),
    ];
    for (name, bytes) in cases {
        let (r, events) = run(&bytes, Limits::DEFAULT);
        assert!(
            matches!(r, Err(WireError::Malformed { .. })),
            "{name}: {r:?}"
        );
        assert!(events.is_empty(), "{name}");
    }
    // an empty file is an empty index
    let (sum, _) = ok(&[], Limits::DEFAULT);
    assert_eq!(sum.documents, 0);
}

#[test]
fn damage_inside_a_document_refuses_only_that_document() {
    let mut bad = Vec::new();
    put_len(&mut bad, field::DOC_RELATIVE_PATH, b"bad.rs");
    put_tag(&mut bad, field::DOC_OCCURRENCES, WT_LEN);
    put_varint(&mut bad, 40); // past the document's end
    bad.push(0);
    let mut bad_utf8 = Vec::new();
    put_len(&mut bad_utf8, field::DOC_RELATIVE_PATH, b"\xff.rs");
    let mut wrong_type = Vec::new();
    put_len(&mut wrong_type, field::DOC_RELATIVE_PATH, b"wt.rs");
    put_int(&mut wrong_type, field::DOC_OCCURRENCES, 1);
    let (bytes, _) = index(&[
        (field::INDEX_DOCUMENTS, bad),
        (field::INDEX_DOCUMENTS, bad_utf8),
        (field::INDEX_DOCUMENTS, wrong_type),
        (field::INDEX_DOCUMENTS, doc("ok.rs", 1, false, &[], &[])),
    ]);
    for lim in [Limits::DEFAULT, Limits::with_doc_bytes(8)] {
        let (sum, events) = ok(&bytes, lim);
        assert_eq!(
            events,
            vec![
                "refused Some(\"bad.rs\") scip_malformed",
                "refused None scip_malformed",
                "refused Some(\"wt.rs\") scip_malformed",
                "doc ok.rs rust utf8 occ=0 sym=0",
                "end ok.rs",
            ],
            "{lim:?}"
        );
        assert_eq!(sum.refused_documents.get("scip_malformed"), Some(&3));
    }
}

/// xorshift64*, as in the integration tests' generator.
struct Rng(u64);

impl Rng {
    fn next(&mut self) -> u64 {
        self.0 ^= self.0 >> 12;
        self.0 ^= self.0 << 25;
        self.0 ^= self.0 >> 27;
        self.0.wrapping_mul(0x2545_F491_4F6C_DD1D)
    }

    fn below(&mut self, n: u64) -> u64 {
        self.next() % n.max(1)
    }
}

fn random_index(rng: &mut Rng) -> (Vec<u8>, Vec<usize>) {
    let mut fields = vec![(field::INDEX_METADATA, metadata("fuzz"))];
    for d in 0..rng.below(5) {
        let mut occs = Vec::new();
        for i in 0..rng.below(12) {
            let line = rng.below(50) as i32;
            let mut o = Occ {
                symbol: format!("pkg m/s{}().", rng.below(9)),
                roles: rng.below(3) as i32,
                ..Occ::default()
            };
            match (i + rng.below(4)) % 4 {
                0 => o.single = Some((line, 1, 4)),
                1 => o.multi = Some((line, 0, line + 1, 2)),
                2 => o.deprecated = Some(vec![line, 2, 5]),
                _ => o.deprecated = Some(vec![line, 2, line + 2, 5]),
            }
            occs.push(o);
        }
        let syms: Vec<Vec<u8>> = (0..rng.below(3))
            .map(|s| symbol_info(&format!("pkg m/s{s}()."), &[("pkg m/I#", s % 2 == 0)]))
            .collect();
        fields.push((
            field::INDEX_DOCUMENTS,
            doc(
                &format!("src/f{d}.rs"),
                rng.below(4) as i64,
                rng.below(2) == 0,
                &occs,
                &syms,
            ),
        ));
    }
    if rng.below(2) == 0 {
        fields.push((field::INDEX_EXTERNAL_SYMBOLS, symbol_info("ext x/Y#", &[])));
    }
    index(&fields)
}

/// The top level of an Index as the protobuf encoding defines it, written from the
/// encoding rules rather than from the decoder: the field numbers in order, or the
/// offset of the first field whose framing is damaged (a varint of more than 10 bytes
/// or past 64 bits, field number 0 or past 2^29 - 1, a group or reserved wire type,
/// Index fields 1-3 not length-delimited, or a field running past the end).
fn top_level_framing(b: &[u8]) -> Result<Vec<u64>, u64> {
    fn varint(b: &[u8], p: &mut usize) -> Option<u64> {
        let mut v = 0u64;
        for i in 0..10 {
            let byte = *b.get(*p)?;
            *p += 1;
            if i == 9 && byte > 1 {
                return None;
            }
            v |= u64::from(byte & 0x7f) << (7 * i);
            if byte < 0x80 {
                return Some(v);
            }
        }
        None
    }
    let mut fields = Vec::new();
    let mut p = 0;
    while p < b.len() {
        let at = p as u64;
        let tag = varint(b, &mut p).ok_or(at)?;
        let (f, wt) = (tag >> 3, tag & 7);
        if f == 0 || f >= 1 << 29 || ((1..=3).contains(&f) && wt != 2) {
            return Err(at);
        }
        let n = match wt {
            0 => varint(b, &mut p).map(|_| 0).ok_or(at)?,
            1 => 8,
            2 => varint(b, &mut p).ok_or(at)?,
            5 => 4,
            _ => return Err(at),
        };
        if n > (b.len() - p) as u64 {
            return Err(at);
        }
        p += n as usize;
        fields.push(f);
    }
    Ok(fields)
}

/// Decode `bytes` and check the outcome against [`top_level_framing`]: damaged framing
/// is refused as `scip_malformed` at the damaged field's offset, and in a well-framed
/// stream every Index message is either read (and so validated) or refused, never
/// dropped or counted twice. Returns (top-level refusal, messages refused).
fn check_refusal(bytes: &[u8], lim: Limits) -> (bool, u64) {
    let total = |m: &BTreeMap<&'static str, u64>| m.values().sum::<u64>();
    match (top_level_framing(bytes), run(bytes, lim).0) {
        (Err(at), Err(WireError::Malformed { offset, what })) => {
            assert_eq!(offset, at, "{what}: {bytes:02x?}");
            (true, 0)
        }
        (Ok(fields), Ok(s)) => {
            let count = |f: u64| fields.iter().filter(|&&x| x == f).count() as u64;
            assert_eq!(
                s.metadata + total(&s.refused_metadata),
                count(field::INDEX_METADATA.into()),
                "{s:?}"
            );
            assert_eq!(
                s.documents + total(&s.refused_documents),
                count(field::INDEX_DOCUMENTS.into()),
                "{s:?}"
            );
            assert_eq!(
                s.external_symbols + total(&s.refused_external_symbols),
                count(field::INDEX_EXTERNAL_SYMBOLS.into()),
                "{s:?}"
            );
            let unknown = fields.iter().filter(|&&f| f > 3).count() as u64;
            assert!(s.unknown_fields >= unknown, "{s:?}");
            let refused = total(&s.refused_metadata)
                + total(&s.refused_documents)
                + total(&s.refused_external_symbols);
            (false, refused)
        }
        (want, got) => panic!("framing {want:?} but decode {got:?}: {bytes:02x?}"),
    }
}

#[test]
fn seeded_fuzz_refuses_garbage_and_truncation_and_never_panics() {
    let limits = [Limits::DEFAULT, Limits::with_doc_bytes(40)];
    let mut rng = Rng(0x5c1b_0001_d0c5_eed5);
    let (mut truncations, mut mutations) = (0, 0);
    // (garbage streams refused at the top level, garbage messages refused inside
    // well-framed streams)
    let (mut garbage_streams, mut garbage_messages, mut framed_messages) = (0u64, 0u64, 0u64);
    for _ in 0..400 {
        let (bytes, ends) = random_index(&mut rng);
        for lim in limits {
            ok(&bytes, lim);
            // a cut inside a top-level field is refused; a cut on a boundary is a
            // shorter, valid index
            for _ in 0..8 {
                let cut = rng.below(bytes.len() as u64) as usize;
                let (r, _) = run(&bytes[..cut], lim);
                if cut == 0 || ends.contains(&cut) {
                    assert!(r.is_ok(), "cut {cut} on a boundary: {r:?}");
                } else {
                    assert!(
                        matches!(r, Err(WireError::Malformed { .. })),
                        "cut {cut} of {}: {r:?}",
                        bytes.len()
                    );
                }
                truncations += 1;
            }
            // flipped bytes: damaged framing is refused where it is damaged, and a
            // stream that still frames accounts for every message
            for _ in 0..8 {
                let mut m = bytes.clone();
                for _ in 0..=rng.below(6) {
                    let at = rng.below(m.len() as u64) as usize;
                    m[at] = rng.next() as u8;
                }
                check_refusal(&m, lim);
                mutations += 1;
            }
        }
        // pure garbage, and garbage bodies in well-framed Index fields
        let n = rng.below(300) as usize;
        let garbage: Vec<u8> = (0..n).map(|_| rng.next() as u8).collect();
        let mut framed = Vec::new();
        for _ in 0..1 + rng.below(4) {
            let f = 1 + rng.below(3) as u32;
            let body: Vec<u8> = (0..1 + rng.below(80)).map(|_| rng.next() as u8).collect();
            put_tag(&mut framed, f, WT_LEN);
            put_varint(&mut framed, body.len() as u64);
            framed.extend_from_slice(&body);
            framed_messages += limits.len() as u64;
        }
        for lim in limits {
            let (top, _) = check_refusal(&garbage, lim);
            garbage_streams += u64::from(top);
            let (top, refused) = check_refusal(&framed, lim);
            assert!(!top, "{framed:02x?}");
            garbage_messages += refused;
        }
    }
    assert!(truncations > 0 && mutations > 0);
    // With this seed 798 of the 800 garbage streams fail their framing (the other two
    // frame, and check_refusal accounted for their messages), and 1,958 garbage bodies
    // in Index fields are refused as messages. Hold both to 95%.
    eprintln!(
        "garbage: {garbage_streams} of 800 streams and {garbage_messages} of \
         {framed_messages} messages refused"
    );
    assert!(
        garbage_streams * 100 >= 800 * 95,
        "{garbage_streams} of 800 garbage streams refused"
    );
    assert!(
        garbage_messages * 100 >= framed_messages * 95,
        "{garbage_messages} of {framed_messages} garbage messages refused"
    );
}
