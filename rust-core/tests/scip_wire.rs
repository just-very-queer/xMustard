//! I-SCIPWIRE: the SCIP wire decoder streams a 50 MB synthetic `.scip` through the real
//! `xmustard-core index scip-scan` binary under the heavy slot's 25 MiB release line.
//!
//! The file holds one document past the 8 MiB buffer (read by seeking, with its
//! `position_encoding` written after its occurrences), one just under it, and enough
//! 1 MiB documents to pass 50 MB. Every occurrence is a UTF-16 range over a non-ASCII
//! line of a real source file, so the scan also converts every column. The source of
//! the document just under the buffer is padded with empty lines to 1 MiB, the most
//! lines a source file can hold, so its line index sits beside the full buffer.

use std::fs;
use std::io::{BufWriter, Write};
use std::path::Path;
use std::process::{Command, Stdio};

use serde_json::Value;
use tempfile::TempDir;

mod memprobe;

const BIN: &str = env!("CARGO_BIN_EXE_xmustard-core");

fn put_varint(out: &mut Vec<u8>, mut v: u64) {
    while v >= 0x80 {
        out.push((v as u8) | 0x80);
        v >>= 7;
    }
    out.push(v as u8);
}

fn put_len(out: &mut Vec<u8>, field: u64, body: &[u8]) {
    put_varint(out, field << 3 | 2);
    put_varint(out, body.len() as u64);
    out.extend_from_slice(body);
}

fn put_int(out: &mut Vec<u8>, field: u64, v: u64) {
    put_varint(out, field << 3);
    put_varint(out, v);
}

/// Lines of every source file: `    let café_N = naïve(N);`. UTF-16 columns 8..13 are
/// `café_` (bytes 8..14).
const SOURCE_LINES: u64 = 200;

fn source_text() -> String {
    (0..SOURCE_LINES)
        .map(|n| format!("    let café_{n} = naïve({n});\n"))
        .collect()
}

/// One occurrence field: a typed single-line UTF-16 range on line `k % 200`.
fn occurrence(out: &mut Vec<u8>, doc: usize, k: u64) {
    let mut range = Vec::with_capacity(8);
    put_int(&mut range, 1, k % SOURCE_LINES);
    put_int(&mut range, 2, 8);
    put_int(&mut range, 3, 13);
    let mut occ = Vec::with_capacity(64);
    put_len(
        &mut occ,
        2,
        format!("scip-rust cargo gen 0.1.0 f{doc}/sym_{}().", k % 5000).as_bytes(),
    );
    put_int(&mut occ, 3, if k.is_multiple_of(7) { 1 } else { 8 });
    put_len(&mut occ, 8, &range);
    put_len(out, 2, &occ);
}

/// A document body of about `target` bytes, handed to `sink` in small pieces so the
/// test process never holds a document: the scan's RSS is read from the kernel's
/// high-water mark, and the generator should not be the large process on the box.
/// Returns the occurrence count.
fn document(doc: usize, target: usize, encoding_last: bool, sink: &mut dyn FnMut(&[u8])) -> u64 {
    let mut size = 0;
    let mut piece = Vec::new();
    let mut emit = |piece: &mut Vec<u8>, size: &mut usize| {
        *size += piece.len();
        sink(piece);
        piece.clear();
    };
    put_len(&mut piece, 4, b"rust");
    put_len(&mut piece, 1, format!("src/f{doc}.rs").as_bytes());
    if !encoding_last {
        put_int(&mut piece, 6, 2);
    }
    emit(&mut piece, &mut size);
    let mut k = 0;
    while size < target {
        occurrence(&mut piece, doc, k);
        emit(&mut piece, &mut size);
        k += 1;
    }
    let mut sym = Vec::new();
    put_len(
        &mut sym,
        1,
        format!("scip-rust cargo gen 0.1.0 f{doc}/sym_0().").as_bytes(),
    );
    put_len(&mut piece, 3, &sym);
    if encoding_last {
        put_int(&mut piece, 6, 2);
    }
    emit(&mut piece, &mut size);
    k
}

/// Write the synthetic index and its source files; returns (documents, occurrences).
fn synthetic(root: &Path, scip: &Path) -> (u64, u64) {
    let mut w = BufWriter::new(fs::File::create(scip).unwrap());
    let mut top = Vec::new();
    let mut tool = Vec::new();
    put_len(&mut tool, 1, b"synthetic");
    let mut meta = Vec::new();
    put_len(&mut meta, 2, &tool);
    put_len(&mut top, 1, &meta);
    w.write_all(&top).unwrap();
    fs::create_dir_all(root.join("src")).unwrap();
    let text = source_text();
    // past the buffer, just under it, then 1 MiB documents up to 50 MB
    let mut sizes = vec![(12 << 20, true), ((8 << 20) - 4096, false)];
    let mut total = (20 << 20) as usize;
    while total < 50_000_000 {
        sizes.push((1 << 20, sizes.len() % 2 == 0));
        total += 1 << 20;
    }
    let mut occurrences = 0;
    for (doc, (size, encoding_last)) in sizes.iter().enumerate() {
        // first pass: the body's length; second: the field itself
        let mut len = 0u64;
        document(doc, *size, *encoding_last, &mut |p| len += p.len() as u64);
        let mut head = Vec::new();
        put_varint(&mut head, 2 << 3 | 2);
        put_varint(&mut head, len);
        w.write_all(&head).unwrap();
        occurrences += document(doc, *size, *encoding_last, &mut |p| w.write_all(p).unwrap());
        if doc == 1 {
            // beside the largest buffered document, the worst source for the line
            // index: padded with empty lines to the 1 MiB max_file_size
            let mut dense = text.clone().into_bytes();
            dense.resize(1 << 20, b'\n');
            fs::write(root.join(format!("src/f{doc}.rs")), &dense).unwrap();
        } else {
            fs::write(root.join(format!("src/f{doc}.rs")), &text).unwrap();
        }
    }
    for i in 0..100 {
        let mut ext = Vec::new();
        put_len(
            &mut ext,
            1,
            format!("scip-rust cargo std 1.0 ext{i}#").as_bytes(),
        );
        let mut framed = Vec::new();
        put_len(&mut framed, 3, &ext);
        w.write_all(&framed).unwrap();
    }
    w.flush().unwrap();
    (sizes.len() as u64, occurrences)
}

/// Memory bounds of the 50 MB scan, in MiB (see `memprobe`). The decoder holds one
/// document of at most 8 MiB, one source file with its sparse line index (at most
/// lines / 64 + bytes / 4096 entries of 8 bytes) and a 64 KiB read buffer. On the Linux
/// build box (2026-12-17, load average 9), with the 1 MiB newline-dense source beside
/// the near-8 MiB document, the scan's own anonymous memory peaked at 9.8 MiB with the
/// release binary and 10.3 MiB with the debug one, and its RSS at 14.6-14.8 and 21.0-24.0
/// MiB. With 200-line sources it had peaked at 8.6 and 9.2 MiB.
///
/// - Dirty peak (Linux `RssAnon + RssShmem`), the strict bound in both profiles:
///   11 MiB, so the 8 MiB buffer cannot grow to hold the 12 MiB document unnoticed
///   (buffering it measured 12+ MiB). The test binary must not live on tmpfs: its
///   mapped pages would count as `RssShmem`.
/// - RSS peak: the heavy slot's 25 MiB line in a release build; 32 MiB in a debug
///   build, whose code pages count in RSS. On Linux it is the scan's own high-water
///   mark (VmHWM), not `tree_rss`: the scan starts no children, and Linux carries the
///   spawning test process's high-water mark into the wait4 maximum of a child
///   started by vfork and exec, so `tree_rss` measures the test harness too. macOS
///   keeps no high-water mark (`peaks.rss` is a sampled maximum, a lower bound), so
///   there the bound is the exact wait4 maximum, `tree_rss`, as in the other guards.
const SCAN_DIRTY_MIB: Option<f64> = if cfg!(target_os = "linux") {
    Some(11.0)
} else {
    None
};
const SCAN_DEBUG_RSS_MIB: f64 = 32.0;

#[test]
fn a_50_mb_scip_file_streams_under_the_25_mib_line() {
    let dir = TempDir::new().unwrap();
    let root = dir.path().join("repo");
    let scip = dir.path().join("index.scip");
    let (documents, occurrences) = synthetic(&root, &scip);
    let bytes = fs::metadata(&scip).unwrap().len();
    assert!(bytes >= 50_000_000, "synthetic index is {bytes} bytes");
    let out_path = dir.path().join("report.json");
    let peaks = memprobe::child_peaks(
        Command::new(BIN)
            .args([
                "index",
                "scip-scan",
                root.to_str().unwrap(),
                "--scip",
                scip.to_str().unwrap(),
            ])
            .stdout(Stdio::from(fs::File::create(&out_path).unwrap()))
            .stderr(Stdio::inherit()),
    );
    assert!(
        peaks.status.success(),
        "scip-scan failed: {:?}",
        peaks.status
    );
    let rss_peak = if cfg!(target_os = "linux") {
        peaks.rss
    } else {
        peaks.tree_rss
    };
    let (dirty, rss) = (memprobe::mib(peaks.dirty), memprobe::mib(rss_peak));
    peaks.assert_sampled_dirty("scip-scan of 50 MB");
    eprintln!(
        "scip-scan of {:.1} MB ({documents} documents, {occurrences} occurrences): dirty \
         peak {dirty:.1} MiB, RSS peak {rss:.1} MiB (wait4 maximum {:.1})",
        bytes as f64 / 1e6,
        memprobe::mib(peaks.tree_rss),
    );
    if let Some(line) = SCAN_DIRTY_MIB {
        assert!(
            dirty <= line,
            "dirty peak {dirty:.1} MiB exceeds the {line} MiB bound"
        );
    }
    let line = memprobe::rss_line(25.0, SCAN_DEBUG_RSS_MIB);
    assert!(
        rss <= line,
        "peak RSS {rss:.1} MiB exceeds the {line} MiB bound"
    );
    let rep: Value = serde_json::from_slice(&fs::read(&out_path).unwrap()).unwrap();
    assert_eq!(rep["bytes"], bytes);
    assert_eq!(rep["documents"]["visited"], documents, "{rep:#}");
    assert_eq!(rep["documents"]["seeked"], 1, "{rep:#}");
    assert_eq!(rep["documents"]["buffered"], documents - 1, "{rep:#}");
    assert_eq!(
        rep["documents"]["refused"],
        serde_json::json!({}),
        "{rep:#}"
    );
    assert_eq!(rep["documents"]["position_encodings"]["utf16"], documents);
    assert_eq!(rep["occurrences"]["total"], occurrences);
    assert_eq!(rep["occurrences"]["typed_ranges"], occurrences);
    assert_eq!(rep["occurrences"]["converted"], occurrences, "{rep:#}");
    assert_eq!(rep["occurrences"]["unconverted"], serde_json::json!({}));
    assert_eq!(rep["symbols"], documents);
    assert_eq!(rep["external_symbols"]["read"], 100);
    assert_eq!(rep["sources"]["read"], documents);
    assert_eq!(rep["unknown_fields"], 0);
}

#[test]
fn scip_scan_refuses_a_damaged_stream_and_needs_a_file() {
    let dir = TempDir::new().unwrap();
    let scip = dir.path().join("bad.scip");
    // a document whose length runs past the end of the file
    fs::write(&scip, [0x12, 0x40, 0x0a]).unwrap();
    let out = Command::new(BIN)
        .args([
            "index",
            "scip-scan",
            dir.path().to_str().unwrap(),
            "--scip",
            scip.to_str().unwrap(),
        ])
        .output()
        .unwrap();
    assert!(!out.status.success());
    let err = String::from_utf8_lossy(&out.stderr);
    assert!(err.contains("scip_malformed at byte 0"), "{err}");
    let out = Command::new(BIN)
        .args(["index", "scip-scan", dir.path().to_str().unwrap()])
        .output()
        .unwrap();
    assert!(!out.status.success());
}
