//! The graph segment (PAR-IMP-02): a compact, immutable file derived from `index.db`
//! that the resident service reads instead of deserializing a JSON graph.
//!
//! # Layout
//!
//! `MAGIC`, then the sections (in any order), then a JSON footer, its length (u32 LE)
//! and `MAGIC` again. The footer names each section's byte range, the counts and the
//! string tables of the small closed sets (edge kinds, layers, provenances, symbol
//! kinds). Every integer is little-endian.
//!
//! - Files are dense ids `0..F` in path order, so sorting by id is sorting by path.
//!   A file row is [`FileRow`] (32 B); paths are a sorted string heap (`PathOff` holds
//!   `F + 1` offsets into `PathHeap`). `FileClass` holds one byte per file, its test
//!   class (`testkind`: 0 prod, 1 test, 2 fixture).
//! - Symbols are dense ids `0..S` in `index.db` id order; a row is [`SymRow`] (16 B),
//!   whose last two bytes are shared: bits 14-15 the symbol's test class, bits 0-13 a
//!   quantized rank (zero until a footer carries a `rank` key).
//!   Symbol names are a sorted, interned heap (`NameOff`/`NameHeap`); `NamePost` lists
//!   each name's symbols in (path, ord) order and `FileSyms` each file's symbols.
//! - Graph nodes are files `0..F` then symbols `F..F+S`. `Out`/`In` hold every edge of
//!   `index.db` as a forward and a reverse CSR (u32 offsets per node, 12-byte
//!   [`Edge`] records with kind, layer, provenance, confidence, reason and access). A
//!   symbol-level edge (WS-17) sits on its symbol nodes; a file-level one (the lexical
//!   layer, and a resolved edge from file-level code) on its file nodes. An edge's
//!   `via` (the name or module it was bound through) stays in `index.db`.
//! - `NameDrops` lists, per name, the resolver's drops of references to it (WS-17's
//!   `resolve_drops`: file, cause, occurrences), and `FileDrops` per file its drops by
//!   cause, so impact's completeness envelope (PAR-IMP-05) is read from the same
//!   generation as the graph it describes.
//! - `FileOut`/`FileIn` are the file projection of the `structure` layer: one 8-byte
//!   [`FileEdge`] per ordered file pair (self pairs dropped), weights summed. Impact,
//!   trace, clusters and hotspots walk it.
//!
//! # Storage
//!
//! A segment is either read into memory whole ([`GraphStorage::Mem`]) or kept on disk
//! and read with `pread` through one process-wide block cache of bounded size
//! ([`GraphStorage::File`], the default). The choice was measured, see
//! `docs/benchmarks/2026-09-26-ws14-resident-index.md`: in memory, a 100k-symbol graph
//! at five edges per symbol is ~18 MiB per snapshot and twice that while a swap
//! double-buffers; file-backed, the service's resident cost is the cache line whatever
//! the graph size and however many snapshots overlap.
//!
//! A segment is written once per index generation, by the index worker after a build
//! or update commits, to a temporary name and renamed into place; readers never write
//! one (a store without a segment is unreadable until its next update). A reader holds its file descriptor, so a later rename never changes the
//! bytes under it: snapshots are immutable.

use std::collections::{BTreeMap, HashMap};
use std::fs::{self, File};
use std::io::{self, BufWriter, Write};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, OnceLock};

use rusqlite::Connection;
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};

use super::meta;

const MAGIC: &[u8; 8] = b"XMCSR01\n";
/// Bump on any layout change; a segment of another version does not open, and the next
/// index update rewrites it. Version 2 (WS-35): reason and access in the edge record
/// (weight narrowed to u16), and the drop sections. Version 3 (C-TESTKIND): the test
/// class in symbol-row bits 14-15 (bits 0-13 reserved for the rank), and the
/// `FileClass` section.
pub const FORMAT_VERSION: u32 = 3;
const SEGMENT_PREFIX: &str = "graph.";
const SEGMENT_SUFFIX: &str = ".csr";

/// Sections, in file order.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) enum Sec {
    FileRows,
    PathOff,
    PathHeap,
    SymRows,
    NameOff,
    NameHeap,
    NamePostOff,
    NamePost,
    FileSymOff,
    FileSyms,
    OutOff,
    Out,
    InOff,
    In,
    FileOutOff,
    FileOut,
    FileInOff,
    FileIn,
    NameDropOff,
    NameDrops,
    FileDropOff,
    FileDrops,
    FileClass,
}
const SECTIONS: usize = Sec::FileClass as usize + 1;

/// One CSR direction: its per-node offsets and its records.
#[derive(Debug, Clone, Copy)]
pub struct Adj {
    off: Sec,
    rec: Sec,
}
pub const OUT: Adj = Adj {
    off: Sec::OutOff,
    rec: Sec::Out,
};
pub const IN: Adj = Adj {
    off: Sec::InOff,
    rec: Sec::In,
};
pub const FILE_OUT: Adj = Adj {
    off: Sec::FileOutOff,
    rec: Sec::FileOut,
};
pub const FILE_IN: Adj = Adj {
    off: Sec::FileInOff,
    rec: Sec::FileIn,
};
const NAME_DROPS: Adj = Adj {
    off: Sec::NameDropOff,
    rec: Sec::NameDrops,
};
const FILE_DROPS: Adj = Adj {
    off: Sec::FileDropOff,
    rec: Sec::FileDrops,
};

// ---------------------------------------------------------------------------
// Fixed-width rows
// ---------------------------------------------------------------------------

/// A fixed-width record of a section.
pub trait Row: Sized {
    const SIZE: usize;
    fn decode(b: &[u8]) -> Self;
    fn encode(&self, out: &mut Vec<u8>);
}

/// The widest [`Row::SIZE`].
const MAX_ROW: usize = 32;
/// Longest run of rows read through a stack buffer, in bytes.
const SHORT_RUN: usize = 256;

fn le32(b: &[u8], at: usize) -> u32 {
    u32::from_le_bytes(b[at..at + 4].try_into().unwrap_or_default())
}

fn le64(b: &[u8], at: usize) -> u64 {
    u64::from_le_bytes(b[at..at + 8].try_into().unwrap_or_default())
}

impl Row for u8 {
    const SIZE: usize = 1;
    fn decode(b: &[u8]) -> Self {
        b[0]
    }
    fn encode(&self, out: &mut Vec<u8>) {
        out.push(*self);
    }
}

impl Row for u32 {
    const SIZE: usize = 4;
    fn decode(b: &[u8]) -> Self {
        le32(b, 0)
    }
    fn encode(&self, out: &mut Vec<u8>) {
        out.extend_from_slice(&self.to_le_bytes());
    }
}

/// A file: its stat at indexing time (for dirty checks) and precomputed structure
/// stats (inbound weight and distinct dependents over the `structure` layer).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct FileRow {
    pub size: u64,
    pub mtime_ns: i64,
    pub inbound: u32,
    pub dependents: u32,
    /// Non-local symbols declared in the file.
    pub symbols: u32,
}

impl Row for FileRow {
    const SIZE: usize = 32;
    fn decode(b: &[u8]) -> Self {
        FileRow {
            size: le64(b, 0),
            mtime_ns: le64(b, 8) as i64,
            inbound: le32(b, 16),
            dependents: le32(b, 20),
            symbols: le32(b, 24),
        }
    }
    fn encode(&self, out: &mut Vec<u8>) {
        out.extend_from_slice(&self.size.to_le_bytes());
        out.extend_from_slice(&self.mtime_ns.to_le_bytes());
        for v in [self.inbound, self.dependents, self.symbols, 0] {
            out.extend_from_slice(&v.to_le_bytes());
        }
    }
}

/// A symbol: interned name, file, 1-based name line, kind (footer table), whether it
/// is local to a function body, and the shared u16 at bytes 14-15: its test class in
/// bits 14-15 and the rank in bits 0-13.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct SymRow {
    pub name: u32,
    pub file: u32,
    pub line: u32,
    pub kind: u8,
    pub local: bool,
    /// `testkind::TestClass` as stored: 0 prod, 1 test, 2 fixture.
    pub test: u8,
    /// A 14-bit log-quantized rank. Written as zero; meaningful only when the footer
    /// carries a `rank` key (R-RANK fills it without another format bump).
    pub rank: u16,
}

/// Mask of the rank bits of a symbol row's shared u16.
pub const SYM_RANK_MASK: u16 = (1 << 14) - 1;

impl Row for SymRow {
    const SIZE: usize = 16;
    fn decode(b: &[u8]) -> Self {
        let shared = u16::from_le_bytes([b[14], b[15]]);
        SymRow {
            name: le32(b, 0),
            file: le32(b, 4),
            line: le32(b, 8),
            kind: b[12],
            local: b[13] != 0,
            test: (shared >> 14) as u8,
            rank: shared & SYM_RANK_MASK,
        }
    }
    fn encode(&self, out: &mut Vec<u8>) {
        for v in [self.name, self.file, self.line] {
            out.extend_from_slice(&v.to_le_bytes());
        }
        out.extend_from_slice(&[self.kind, self.local as u8]);
        let shared = (u16::from(self.test & 3) << 14) | (self.rank & SYM_RANK_MASK);
        out.extend_from_slice(&shared.to_le_bytes());
    }
}

/// One edge as seen from a node: the other end, the weight (occurrences, saturating at
/// `u16::MAX`), and footer-table indexes of reason, access, kind, layer and provenance;
/// confidence is quantized to 0..=255.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default, PartialOrd, Ord, Hash)]
pub struct Edge {
    pub node: u32,
    pub weight: u16,
    pub reason: u8,
    /// Index into `accesses`; 0 is no access mode (every kind but ACCESSES).
    pub access: u8,
    pub kind: u8,
    pub layer: u8,
    pub provenance: u8,
    pub confidence: u8,
}

impl Row for Edge {
    const SIZE: usize = 12;
    fn decode(b: &[u8]) -> Self {
        Edge {
            node: le32(b, 0),
            weight: u16::from_le_bytes([b[4], b[5]]),
            reason: b[6],
            access: b[7],
            kind: b[8],
            layer: b[9],
            provenance: b[10],
            confidence: b[11],
        }
    }
    fn encode(&self, out: &mut Vec<u8>) {
        out.extend_from_slice(&self.node.to_le_bytes());
        out.extend_from_slice(&self.weight.to_le_bytes());
        out.extend_from_slice(&[
            self.reason,
            self.access,
            self.kind,
            self.layer,
            self.provenance,
            self.confidence,
        ]);
    }
}

/// A resolver drop (PAR-IMP-05). In `NameDrops` (grouped by name) `at` is the file of
/// the dropped references; in `FileDrops` (grouped by file) it is how many distinct
/// names were dropped for the cause. `count` is occurrences, saturating at `u16::MAX`;
/// `cause` indexes the footer's `drop_causes`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct DropRow {
    pub at: u32,
    pub count: u16,
    pub cause: u8,
}

impl Row for DropRow {
    const SIZE: usize = 8;
    fn decode(b: &[u8]) -> Self {
        DropRow {
            at: le32(b, 0),
            count: u16::from_le_bytes([b[4], b[5]]),
            cause: b[6],
        }
    }
    fn encode(&self, out: &mut Vec<u8>) {
        out.extend_from_slice(&self.at.to_le_bytes());
        out.extend_from_slice(&self.count.to_le_bytes());
        out.extend_from_slice(&[self.cause, 0]);
    }
}

/// One file-projection edge: the other file and the summed weight.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct FileEdge {
    pub file: u32,
    pub weight: u32,
}

impl Row for FileEdge {
    const SIZE: usize = 8;
    fn decode(b: &[u8]) -> Self {
        FileEdge {
            file: le32(b, 0),
            weight: le32(b, 4),
        }
    }
    fn encode(&self, out: &mut Vec<u8>) {
        out.extend_from_slice(&self.file.to_le_bytes());
        out.extend_from_slice(&self.weight.to_le_bytes());
    }
}

pub fn quantize_confidence(c: f64) -> u8 {
    (c.clamp(0.0, 1.0) * 255.0).round() as u8
}

/// The confidence a quantized value stands for. Edge confidences are two-decimal tier
/// values (0.95, 0.9, 0.5), and a 1/255 step is below half a hundredth, so rounding to
/// two decimals gives the stored value back exactly.
pub fn confidence_of(q: u8) -> f64 {
    (f64::from(q) / 255.0 * 100.0).round() / 100.0
}

fn clamp_u16(v: i64) -> u16 {
    v.clamp(0, u16::MAX as i64) as u16
}

// ---------------------------------------------------------------------------
// Footer
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, Serialize, Deserialize, Default, PartialEq, Eq)]
pub struct Counts {
    pub files: u32,
    pub symbols: u32,
    /// Symbols not local to a function body (the ones queries list).
    pub global_symbols: u32,
    pub names: u32,
    pub edges: u32,
    pub file_edges: u32,
    /// Rows of `NameDrops`.
    #[serde(default)]
    pub drops: u32,
}

#[derive(Debug, Clone, Serialize, Deserialize, Default)]
pub struct Footer {
    pub version: u32,
    pub generation: i64,
    pub counts: Counts,
    /// `[offset, length]` per section, in [`Sec`] order.
    sections: Vec<[u64; 2]>,
    pub edge_kinds: Vec<String>,
    pub layers: Vec<String>,
    pub provenances: Vec<String>,
    pub symbol_kinds: Vec<String>,
    #[serde(default)]
    pub reasons: Vec<String>,
    /// Access modes; index 0 is the empty string (no mode).
    #[serde(default)]
    pub accesses: Vec<String>,
    #[serde(default)]
    pub drop_causes: Vec<String>,
}

// ---------------------------------------------------------------------------
// Storage and the block cache
// ---------------------------------------------------------------------------

/// Where a segment's bytes live while it is resident.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum GraphStorage {
    /// Read whole into the heap on open.
    Mem,
    /// Read on demand with `pread` through the process-wide block cache.
    File,
}

impl GraphStorage {
    /// `XMUSTARD_GRAPH_STORAGE=mem|file`; `file` by default (measured, see module doc).
    pub fn from_env() -> Self {
        match std::env::var("XMUSTARD_GRAPH_STORAGE").as_deref() {
            Ok("mem") => GraphStorage::Mem,
            _ => GraphStorage::File,
        }
    }
}

/// Block size of the cache.
pub const BLOCK: u64 = 16 << 10;
/// Default cache size: the component's steady line leaves room for this, the footer
/// and per-query working sets.
pub const DEFAULT_CACHE_KIB: u64 = 2048;

struct CacheEntry {
    data: Arc<[u8]>,
    used: u64,
}

/// Blocks of every file-backed segment, bounded in total: snapshots that overlap
/// during a swap share it, so a swap never doubles the resident graph.
pub struct BlockCache {
    cap_blocks: usize,
    map: Mutex<HashMap<(u64, u64), CacheEntry>>,
    tick: AtomicU64,
    hits: AtomicU64,
    misses: AtomicU64,
}

impl BlockCache {
    fn new(cap_bytes: u64) -> Self {
        BlockCache {
            cap_blocks: (cap_bytes / BLOCK).max(4) as usize,
            map: Mutex::new(HashMap::new()),
            tick: AtomicU64::new(0),
            hits: AtomicU64::new(0),
            misses: AtomicU64::new(0),
        }
    }

    fn lock(&self) -> MutexGuard<'_, HashMap<(u64, u64), CacheEntry>> {
        self.map.lock().unwrap_or_else(|e| e.into_inner())
    }

    fn get(
        &self,
        key: (u64, u64),
        load: impl FnOnce() -> io::Result<Vec<u8>>,
    ) -> io::Result<Arc<[u8]>> {
        let used = self.tick.fetch_add(1, Ordering::Relaxed);
        if let Some(e) = self.lock().get_mut(&key) {
            e.used = used;
            self.hits.fetch_add(1, Ordering::Relaxed);
            return Ok(e.data.clone());
        }
        self.misses.fetch_add(1, Ordering::Relaxed);
        let data: Arc<[u8]> = load()?.into();
        let mut map = self.lock();
        if map.len() >= self.cap_blocks
            && let Some(old) = map.iter().min_by_key(|(_, e)| e.used).map(|(k, _)| *k)
        {
            map.remove(&old);
        }
        map.insert(
            key,
            CacheEntry {
                data: data.clone(),
                used,
            },
        );
        Ok(data)
    }

    fn purge(&self, segment: u64) {
        self.lock().retain(|(s, _), _| *s != segment);
    }

    pub fn resident_bytes(&self) -> u64 {
        self.lock().values().map(|e| e.data.len() as u64).sum()
    }

    pub fn stats(&self) -> serde_json::Value {
        serde_json::json!({
            "blocks": self.lock().len(),
            "cap_blocks": self.cap_blocks,
            "block_bytes": BLOCK,
            "hits": self.hits.load(Ordering::Relaxed),
            "misses": self.misses.load(Ordering::Relaxed),
        })
    }
}

/// The process-wide block cache (`XMUSTARD_GRAPH_CACHE_KIB`, default 2 MiB, [`DEFAULT_CACHE_KIB`]).
pub fn block_cache() -> &'static BlockCache {
    static CACHE: OnceLock<BlockCache> = OnceLock::new();
    CACHE.get_or_init(|| {
        let kib = std::env::var("XMUSTARD_GRAPH_CACHE_KIB")
            .ok()
            .and_then(|v| v.trim().parse::<u64>().ok())
            .unwrap_or(DEFAULT_CACHE_KIB);
        BlockCache::new(kib << 10)
    })
}

#[cfg(unix)]
fn pread(f: &File, buf: &mut [u8], off: u64) -> io::Result<()> {
    use std::os::unix::fs::FileExt;
    f.read_exact_at(buf, off)
}

#[cfg(windows)]
fn pread(f: &File, mut buf: &mut [u8], mut off: u64) -> io::Result<()> {
    use std::os::windows::fs::FileExt;
    while !buf.is_empty() {
        match f.seek_read(buf, off)? {
            0 => return Err(io::ErrorKind::UnexpectedEof.into()),
            n => {
                buf = &mut buf[n..];
                off += n as u64;
            }
        }
    }
    Ok(())
}

enum Bytes {
    Mem(Vec<u8>),
    File { file: File, len: u64, uid: u64 },
}

impl Bytes {
    fn read(&self, off: u64, buf: &mut [u8]) -> io::Result<()> {
        match self {
            Bytes::Mem(v) => {
                let end = off as usize + buf.len();
                let src = v
                    .get(off as usize..end)
                    .ok_or(io::ErrorKind::UnexpectedEof)?;
                buf.copy_from_slice(src);
                Ok(())
            }
            // a range of a block or more is a scan (search walks whole sections):
            // read it straight, so scans never evict the blocks random walks reuse
            Bytes::File { file, .. } if buf.len() as u64 >= BLOCK => pread(file, buf, off),
            Bytes::File { file, len, uid } => {
                let cache = block_cache();
                let mut done = 0usize;
                while done < buf.len() {
                    let pos = off + done as u64;
                    let block = pos / BLOCK;
                    let start = block * BLOCK;
                    let data = cache.get((*uid, block), || {
                        let n = BLOCK.min(len.saturating_sub(start)) as usize;
                        let mut b = vec![0u8; n];
                        pread(file, &mut b, start)?;
                        Ok(b)
                    })?;
                    let from = (pos - start) as usize;
                    let take = (data.len().saturating_sub(from)).min(buf.len() - done);
                    if take == 0 {
                        return Err(io::ErrorKind::UnexpectedEof.into());
                    }
                    buf[done..done + take].copy_from_slice(&data[from..from + take]);
                    done += take;
                }
                Ok(())
            }
        }
    }

    fn resident_bytes(&self) -> u64 {
        match self {
            Bytes::Mem(v) => v.capacity() as u64,
            Bytes::File { .. } => 0,
        }
    }
}

impl Drop for Bytes {
    fn drop(&mut self) {
        if let Bytes::File { uid, .. } = self {
            block_cache().purge(*uid);
        }
    }
}

// ---------------------------------------------------------------------------
// Reading
// ---------------------------------------------------------------------------

/// An open, immutable graph segment.
pub struct Segment {
    bytes: Bytes,
    pub footer: Footer,
    pub path: PathBuf,
    pub storage: GraphStorage,
}

fn corrupt(path: &Path, what: &str) -> String {
    format!("graph segment {} is corrupt: {what}", path.display())
}

impl Segment {
    pub fn open(path: &Path, storage: GraphStorage) -> Result<Segment, String> {
        let err = |e: io::Error| format!("{}: {e}", path.display());
        let file = File::open(path).map_err(err)?;
        let len = file.metadata().map_err(err)?.len();
        let tail_len = (MAGIC.len() + 4) as u64;
        if len < MAGIC.len() as u64 + tail_len {
            return Err(corrupt(path, "too short"));
        }
        let mut tail = vec![0u8; tail_len as usize];
        pread(&file, &mut tail, len - tail_len).map_err(err)?;
        let mut head = [0u8; 8];
        pread(&file, &mut head, 0).map_err(err)?;
        if &tail[4..] != MAGIC || &head != MAGIC {
            return Err(corrupt(path, "bad magic"));
        }
        let footer_len = le32(&tail, 0) as u64;
        let footer_at = (len - tail_len)
            .checked_sub(footer_len)
            .ok_or_else(|| corrupt(path, "footer length"))?;
        let mut raw = vec![0u8; footer_len as usize];
        pread(&file, &mut raw, footer_at).map_err(err)?;
        let footer: Footer =
            serde_json::from_slice(&raw).map_err(|e| corrupt(path, &e.to_string()))?;
        if footer.version != FORMAT_VERSION || footer.sections.len() != SECTIONS {
            return Err(corrupt(path, "unsupported version"));
        }
        if footer.sections.iter().any(|[o, l]| o + l > footer_at) {
            return Err(corrupt(path, "section out of range"));
        }
        let bytes = match storage {
            GraphStorage::Mem => {
                let mut all = vec![0u8; footer_at as usize];
                pread(&file, &mut all, 0).map_err(err)?;
                Bytes::Mem(all)
            }
            GraphStorage::File => {
                static NEXT_UID: AtomicU64 = AtomicU64::new(1);
                Bytes::File {
                    file,
                    len,
                    uid: NEXT_UID.fetch_add(1, Ordering::Relaxed),
                }
            }
        };
        Ok(Segment {
            bytes,
            footer,
            path: path.to_path_buf(),
            storage,
        })
    }

    /// Heap bytes this segment holds itself (not the shared block cache).
    pub fn resident_bytes(&self) -> u64 {
        self.bytes.resident_bytes()
    }

    fn range(&self, sec: Sec) -> [u64; 2] {
        self.footer.sections[sec as usize]
    }

    /// Fill `buf` from `at` within `sec`.
    fn read_into(&self, sec: Sec, at: u64, buf: &mut [u8]) -> Result<(), String> {
        let [off, len] = self.range(sec);
        if at + buf.len() as u64 > len {
            return Err(corrupt(&self.path, "read past a section"));
        }
        self.bytes
            .read(off + at, buf)
            .map_err(|e| format!("{}: {e}", self.path.display()))
    }

    /// `n` bytes at `at` within `sec`.
    pub(super) fn bytes(&self, sec: Sec, at: u64, n: usize) -> Result<Vec<u8>, String> {
        // checked before the buffer is allocated: `n` may come from a corrupt offset
        if at + n as u64 > self.range(sec)[1] {
            return Err(corrupt(&self.path, "read past a section"));
        }
        let mut buf = vec![0u8; n];
        self.read_into(sec, at, &mut buf)?;
        Ok(buf)
    }

    /// Rows `first..first + n` of a section. A short run (one node's edges) is read
    /// through a stack buffer, so it allocates only its result.
    pub(super) fn rows<T: Row>(&self, sec: Sec, first: u64, n: usize) -> Result<Vec<T>, String> {
        let at = first * T::SIZE as u64;
        let mut short = [0u8; SHORT_RUN];
        let long;
        let raw = match short.get_mut(..n * T::SIZE) {
            Some(raw) => {
                self.read_into(sec, at, raw)?;
                &*raw
            }
            None => {
                long = self.bytes(sec, at, n * T::SIZE)?;
                &long
            }
        };
        Ok(raw.chunks_exact(T::SIZE).map(T::decode).collect())
    }

    pub(super) fn row<T: Row>(&self, sec: Sec, i: u64) -> Result<T, String> {
        const { assert!(T::SIZE <= MAX_ROW) };
        let mut buf = [0u8; MAX_ROW];
        let raw = &mut buf[..T::SIZE];
        self.read_into(sec, i * T::SIZE as u64, raw)?;
        Ok(T::decode(raw))
    }

    /// The `[start, end)` record range of entry `i` of an offsets section.
    pub(super) fn span(&self, off: Sec, i: u32) -> Result<(u64, usize), String> {
        let mut o = [0u8; 8];
        self.read_into(off, u64::from(i) * 4, &mut o)?;
        let (start, end) = (le32(&o, 0), le32(&o, 4));
        let n = end
            .checked_sub(start)
            .ok_or_else(|| corrupt(&self.path, "offsets not monotonic"))?;
        Ok((u64::from(start), n as usize))
    }

    /// The records of node `i` in one CSR direction.
    pub fn neighbours<T: Row>(&self, adj: Adj, i: u32) -> Result<Vec<T>, String> {
        let (start, n) = self.span(adj.off, i)?;
        self.rows(adj.rec, start, n)
    }

    /// How many records node `i` has in one CSR direction, read off the offsets alone.
    pub fn degree(&self, adj: Adj, i: u32) -> Result<u64, String> {
        Ok(self.span(adj.off, i)?.1 as u64)
    }

    pub fn counts(&self) -> &Counts {
        &self.footer.counts
    }

    pub fn node_count(&self) -> u32 {
        self.footer.counts.files + self.footer.counts.symbols
    }

    /// The graph node of a symbol.
    pub fn symbol_node(&self, sym: u32) -> u32 {
        self.footer.counts.files + sym
    }

    pub fn file_row(&self, f: u32) -> Result<FileRow, String> {
        self.row(Sec::FileRows, f as u64)
    }

    pub fn file_rows(&self) -> Result<Vec<FileRow>, String> {
        self.rows(Sec::FileRows, 0, self.footer.counts.files as usize)
    }

    /// Every file's test class (`testkind`: 0 prod, 1 test, 2 fixture), in file order.
    pub fn file_classes(&self) -> Result<Vec<u8>, String> {
        self.rows(Sec::FileClass, 0, self.footer.counts.files as usize)
    }

    pub fn symbol(&self, s: u32) -> Result<SymRow, String> {
        self.row(Sec::SymRows, s as u64)
    }

    pub fn file_symbols(&self, f: u32) -> Result<Vec<u32>, String> {
        let (start, n) = self.span(Sec::FileSymOff, f)?;
        self.rows(Sec::FileSyms, start, n)
    }

    fn table(list: &[String], i: u8) -> &str {
        list.get(i as usize).map(String::as_str).unwrap_or("")
    }

    pub fn edge_kind(&self, i: u8) -> &str {
        Self::table(&self.footer.edge_kinds, i)
    }

    pub fn layer(&self, i: u8) -> &str {
        Self::table(&self.footer.layers, i)
    }

    pub fn provenance(&self, i: u8) -> &str {
        Self::table(&self.footer.provenances, i)
    }

    pub fn symbol_kind(&self, i: u8) -> &str {
        Self::table(&self.footer.symbol_kinds, i)
    }

    pub fn reason(&self, i: u8) -> &str {
        Self::table(&self.footer.reasons, i)
    }

    pub fn access(&self, i: u8) -> &str {
        Self::table(&self.footer.accesses, i)
    }

    pub fn drop_cause(&self, i: u8) -> &str {
        Self::table(&self.footer.drop_causes, i)
    }

    /// The footer-table index of `name` in a closed set, when the segment has it.
    pub fn table_index(list: &[String], name: &str) -> Option<u8> {
        list.iter().position(|s| s == name).map(|i| i as u8)
    }

    /// Resolver drops of references to name `n`, in (file, cause) order.
    pub fn name_drops(&self, n: u32) -> Result<Vec<DropRow>, String> {
        self.neighbours(NAME_DROPS, n)
    }

    /// Resolver drops in file `f` by cause.
    pub fn file_drops(&self, f: u32) -> Result<Vec<DropRow>, String> {
        self.neighbours(FILE_DROPS, f)
    }
}

// ---------------------------------------------------------------------------
// Writing
// ---------------------------------------------------------------------------

/// A new segment file name for `generation`: unique per write, so a segment left by a
/// failed update is never taken for a later one (readers follow `meta::GRAPH_SEGMENT`).
fn segment_name(generation: i64) -> String {
    static WRITES: AtomicU64 = AtomicU64::new(0);
    let mut h = Sha256::new();
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap_or_default();
    h.update(now.as_nanos().to_le_bytes());
    h.update(std::process::id().to_le_bytes());
    h.update(WRITES.fetch_add(1, Ordering::Relaxed).to_le_bytes());
    let nonce = format!("{:x}", h.finalize());
    format!(
        "{SEGMENT_PREFIX}{generation}.{}{SEGMENT_SUFFIX}",
        &nonce[..16]
    )
}

/// Interns the strings of a closed set into footer-table indexes.
#[derive(Default)]
struct Table {
    names: Vec<String>,
    index: HashMap<String, u8>,
}

impl Table {
    fn id(&mut self, s: &str) -> Result<u8, String> {
        if let Some(i) = self.index.get(s) {
            return Ok(*i);
        }
        let i = u8::try_from(self.names.len())
            .map_err(|_| "more than 256 distinct values in a graph table".to_string())?;
        self.names.push(s.to_string());
        self.index.insert(s.to_string(), i);
        Ok(i)
    }
}

/// Section writer: appends sections in any order and records each one's range.
struct SegWriter {
    out: BufWriter<File>,
    pos: u64,
    ranges: [[u64; 2]; SECTIONS],
}

impl SegWriter {
    fn put(&mut self, b: &[u8]) -> Result<(), String> {
        self.out.write_all(b).map_err(|e| e.to_string())?;
        self.pos += b.len() as u64;
        Ok(())
    }

    /// Write section `sec` from records produced by `fill`, streaming; returns the
    /// record count.
    fn stream<T: Row>(
        &mut self,
        sec: Sec,
        fill: impl FnOnce(&mut dyn FnMut(T) -> Result<(), String>) -> Result<(), String>,
    ) -> Result<u32, String> {
        let start = self.pos;
        let mut buf = Vec::with_capacity(64 << 10);
        let mut n = 0u32;
        {
            let mut push = |rec: T| -> Result<(), String> {
                rec.encode(&mut buf);
                n += 1;
                if buf.len() >= 64 << 10 {
                    self.put(&buf)?;
                    buf.clear();
                }
                Ok(())
            };
            fill(&mut push)?;
        }
        self.put(&buf)?;
        self.ranges[sec as usize] = [start, self.pos - start];
        Ok(n)
    }

    fn rows<T: Row + Copy>(&mut self, sec: Sec, rows: &[T]) -> Result<(), String> {
        self.stream(sec, |push| rows.iter().try_for_each(|r| push(*r)))
            .map(drop)
    }

    /// Write one grouped posting: `items` arrive as `(group, record)` in ascending
    /// group order; the records go to `rec`, and `groups + 1` offsets to `off`.
    fn grouped<T: Row>(
        &mut self,
        off: Sec,
        rec: Sec,
        groups: u32,
        fill: impl FnOnce(&mut dyn FnMut(u32, T) -> Result<(), String>) -> Result<(), String>,
    ) -> Result<u32, String> {
        let mut counts = vec![0u32; groups as usize + 1];
        let mut last = 0u32;
        let n = self.stream(rec, |push| {
            fill(&mut |group: u32, r: T| {
                if group < last || group >= groups {
                    return Err(format!(
                        "group {group} out of order (after {last}, of {groups})"
                    ));
                }
                last = group;
                counts[group as usize + 1] += 1;
                push(r)
            })
        })?;
        for i in 1..counts.len() {
            counts[i] += counts[i - 1];
        }
        self.rows(off, &counts)?;
        Ok(n)
    }
}

fn sql(e: rusqlite::Error) -> String {
    format!("index store: {e}")
}

/// The `parse_status` values a segment covers, as a SQL IN-list. `pub(crate)` because
/// `Snapshot::exported_by_symbol` reads the store's exported flags through the SAME
/// predicate, so the two cannot drift: a positional read of `symbols` would put another
/// symbol's flag in a segment slot as soon as one file were skipped.
pub(crate) fn indexed_status_list() -> String {
    meta::INDEXED_STATUSES
        .iter()
        .map(|s| format!("'{s}'"))
        .collect::<Vec<_>>()
        .join(",")
}

/// Dense ids as temporary tables (`rowid - 1` is the dense id), so remapping and every
/// ordering run inside SQLite with a small page cache and spill to temporary files
/// instead of growing the writer: files in path order, the names their symbols use in
/// name order, symbols in store-id order.
fn dense_tables(conn: &Connection) -> Result<(), String> {
    let statuses = indexed_status_list();
    conn.execute_batch(&format!(
        "DROP TABLE IF EXISTS temp.seg_files;
         DROP TABLE IF EXISTS temp.seg_names;
         DROP TABLE IF EXISTS temp.seg_syms;
         CREATE TEMP TABLE seg_files(dense INTEGER PRIMARY KEY, fid INTEGER NOT NULL UNIQUE);
         INSERT INTO seg_files(fid) SELECT id FROM files WHERE parse_status IN ({statuses}) ORDER BY path;
         CREATE TEMP TABLE seg_names(dense INTEGER PRIMARY KEY, nid INTEGER NOT NULL UNIQUE);
         INSERT INTO seg_names(nid) SELECT n.id FROM names n WHERE n.id IN
           (SELECT s.name_id FROM symbols s JOIN seg_files f ON f.fid = s.file_id) ORDER BY n.name;
         CREATE TEMP TABLE seg_syms(dense INTEGER PRIMARY KEY, sid INTEGER NOT NULL UNIQUE,
           file INTEGER NOT NULL, name INTEGER NOT NULL, ord INTEGER NOT NULL,
           line INTEGER NOT NULL, kind TEXT NOT NULL, local INTEGER NOT NULL,
           test INTEGER NOT NULL);
         INSERT INTO seg_syms(sid, file, name, ord, line, kind, local, test)
           SELECT s.id, f.dense - 1, n.dense - 1, s.ord, max(s.name_line, 0), s.kind, s.local,
             s.test
           FROM symbols s JOIN seg_files f ON f.fid = s.file_id JOIN seg_names n ON n.nid = s.name_id
           ORDER BY s.id;"
    ))
    .map_err(sql)
}

fn drop_dense_tables(conn: &Connection) {
    let _ = conn.execute_batch(
        "DROP TABLE IF EXISTS temp.seg_files; DROP TABLE IF EXISTS temp.seg_names;
         DROP TABLE IF EXISTS temp.seg_syms;",
    );
}

/// One CSR direction over every edge: the node of the `from` end, then the other end,
/// in dense order (files first, symbols after `files`).
fn edge_query(from: &str, to: &str) -> String {
    let node = |end: &str, f: &str, s: &str| {
        format!("CASE WHEN e.{end}_symbol IS NULL THEN {f}.dense - 1 ELSE ?1 + {s}.dense - 1 END")
    };
    format!(
        "SELECT {a} AS na, {b} AS nb, e.kind, e.layer, e.weight, e.confidence, e.provenance,
           e.reason, e.access
         FROM edges e JOIN seg_files fa ON fa.fid = e.{from}_file JOIN seg_files fb ON fb.fid = e.{to}_file
         LEFT JOIN seg_syms sa ON sa.sid = e.{from}_symbol LEFT JOIN seg_syms sb ON sb.sid = e.{to}_symbol
         WHERE (e.{from}_symbol IS NULL OR sa.dense IS NOT NULL)
           AND (e.{to}_symbol IS NULL OR sb.dense IS NOT NULL)
         ORDER BY na, nb, e.kind, e.layer",
        a = node(from, "fa", "sa"),
        b = node(to, "fb", "sb"),
    )
}

/// One direction of the file projection of the structure layer.
fn file_edge_query(from: &str, to: &str) -> String {
    format!(
        "SELECT fa.dense - 1, fb.dense - 1, sum(e.weight) FROM edges e
         JOIN seg_files fa ON fa.fid = e.{from}_file JOIN seg_files fb ON fb.fid = e.{to}_file
         WHERE e.layer = 'structure' AND e.src_file != e.dst_file
         GROUP BY 1, 2 ORDER BY 1, 2"
    )
}

/// Write the segment of the state `conn` sees into `dir` and return its file name. Inside
/// the caller's open transaction it sees that transaction's writes (an update writes
/// the segment before it commits, so readers never meet a generation without one);
/// otherwise it runs in its own transaction. Either way the segment is one
/// generation's graph. Remapping and ordering run in SQLite temporary tables with a
/// small page cache, so the writer's own memory is per-file and per-name counters.
/// Only index writers call this: readers never write.
pub fn write_segment(conn: &Connection, dir: &Path) -> Result<String, String> {
    // small page caches while the segment's sorts and groupings run: they spill to
    // temporary files instead of growing the worker (restored after)
    let cache: i64 = conn
        .query_row("PRAGMA cache_size", [], |r| r.get(0))
        .map_err(sql)?;
    conn.execute_batch(&format!(
        "PRAGMA cache_size=-{SEGMENT_CACHE_KIB}; PRAGMA temp.cache_size=-{SEGMENT_CACHE_KIB};"
    ))
    .map_err(sql)?;
    let res = if conn.is_autocommit() {
        conn.execute_batch("BEGIN").map_err(sql)?;
        let res = write_segment_in_tx(conn, dir);
        let _ = conn.execute_batch("COMMIT");
        res
    } else {
        write_segment_in_tx(conn, dir)
    };
    drop_dense_tables(conn);
    let _ = conn.execute_batch(&format!("PRAGMA cache_size={cache};"));
    res
}

/// Page cache while a segment is written, in KiB.
const SEGMENT_CACHE_KIB: i64 = 256;

fn write_segment_in_tx(conn: &Connection, dir: &Path) -> Result<String, String> {
    let generation: i64 = meta::get(conn, "generation")
        .map_err(sql)?
        .and_then(|g| g.parse().ok())
        .unwrap_or(0);
    let name = segment_name(generation);
    let final_path = dir.join(&name);
    let tmp = dir.join(format!("{name}.tmp"));
    let file = {
        let mut o = fs::OpenOptions::new();
        o.create(true).write(true).truncate(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            o.mode(0o600);
        }
        o.open(&tmp)
            .map_err(|e| format!("{}: {e}", tmp.display()))?
    };
    let mut w = SegWriter {
        out: BufWriter::with_capacity(64 << 10, file),
        pos: 0,
        ranges: [[0; 2]; SECTIONS],
    };
    let result = dense_tables(conn).and_then(|()| write_body(conn, &mut w, generation));
    let result = result.and_then(|()| {
        w.out.flush().map_err(|e| e.to_string())?;
        fs::rename(&tmp, &final_path).map_err(|e| format!("{}: {e}", final_path.display()))
    });
    if let Err(e) = result {
        let _ = fs::remove_file(&tmp);
        return Err(e);
    }
    Ok(name)
}

/// Stream the rows of `query` (bound to `params`) into `f`.
fn each_row(
    conn: &Connection,
    query: &str,
    params: impl rusqlite::Params,
    mut f: impl FnMut(&rusqlite::Row<'_>) -> Result<(), String>,
) -> Result<(), String> {
    let mut st = conn.prepare(query).map_err(sql)?;
    let mut rows = st.query(params).map_err(sql)?;
    while let Some(r) = rows.next().map_err(sql)? {
        f(r)?;
    }
    Ok(())
}

fn count(conn: &Connection, table: &str) -> Result<u32, String> {
    conn.query_row(&format!("SELECT count(*) FROM temp.{table}"), [], |r| {
        r.get::<_, i64>(0)
    })
    .map(|n| n as u32)
    .map_err(sql)
}

fn clamp_u32(v: i64) -> u32 {
    v.clamp(0, u32::MAX as i64) as u32
}

/// Write a string heap from `query`'s first column, in order: the bytes, then the
/// offsets.
fn heap(
    conn: &Connection,
    w: &mut SegWriter,
    bytes: Sec,
    off: Sec,
    query: &str,
) -> Result<u32, String> {
    let mut offsets = vec![0u32];
    let start = w.pos;
    each_row(conn, query, [], |r| {
        let s = r
            .get_ref(0)
            .map_err(sql)?
            .as_bytes()
            .map_err(|e| e.to_string())?;
        w.put(s)?;
        let end = u32::try_from(w.pos - start).map_err(|_| "string heap over 4 GiB")?;
        offsets.push(end);
        Ok(())
    })?;
    w.ranges[bytes as usize] = [start, w.pos - start];
    w.rows(off, &offsets)?;
    Ok(offsets.len() as u32 - 1)
}

fn write_body(conn: &Connection, w: &mut SegWriter, generation: i64) -> Result<(), String> {
    w.put(MAGIC)?;
    let files = count(conn, "seg_files")?;
    let names = count(conn, "seg_names")?;
    let symbols = count(conn, "seg_syms")?;

    // ---- files: stats, then the path heap ----
    w.stream::<FileRow>(Sec::FileRows, |push| {
        each_row(
            conn,
            "SELECT f.size, f.mtime_ns, coalesce(st.w, 0), coalesce(st.d, 0), coalesce(sc.n, 0)
             FROM temp.seg_files sf JOIN files f ON f.id = sf.fid
             LEFT JOIN (SELECT dst_file, sum(weight) AS w, count(DISTINCT src_file) AS d FROM edges
                        WHERE layer = 'structure' AND src_file != dst_file GROUP BY dst_file) st
               ON st.dst_file = sf.fid
             LEFT JOIN (SELECT file, count(*) AS n FROM temp.seg_syms WHERE local = 0 GROUP BY file) sc
               ON sc.file = sf.dense - 1
             ORDER BY sf.dense",
            [],
            |r| {
                push(FileRow {
                    size: r.get::<_, i64>(0).map_err(sql)?.max(0) as u64,
                    mtime_ns: r.get(1).map_err(sql)?,
                    inbound: clamp_u32(r.get(2).map_err(sql)?),
                    dependents: clamp_u32(r.get(3).map_err(sql)?),
                    symbols: clamp_u32(r.get(4).map_err(sql)?),
                })
            },
        )
    })?;
    heap(
        conn,
        w,
        Sec::PathHeap,
        Sec::PathOff,
        "SELECT f.path FROM temp.seg_files sf JOIN files f ON f.id = sf.fid ORDER BY sf.dense",
    )?;
    // the stored role is the file's class (`testkind`), so readers never reclassify
    w.stream::<u8>(Sec::FileClass, |push| {
        each_row(
            conn,
            "SELECT CASE f.role WHEN 'test' THEN 1 WHEN 'fixture' THEN 2 ELSE 0 END
             FROM temp.seg_files sf JOIN files f ON f.id = sf.fid ORDER BY sf.dense",
            [],
            |r| push(r.get::<_, i64>(0).map_err(sql)? as u8),
        )
    })?;

    // ---- symbols, the name heap and the postings ----
    let mut kinds = Table::default();
    let mut global_symbols = 0u32;
    w.stream::<SymRow>(Sec::SymRows, |push| {
        each_row(
            conn,
            "SELECT name, file, line, kind, local, test FROM temp.seg_syms ORDER BY dense",
            [],
            |r| {
                let local = r.get::<_, i64>(4).map_err(sql)? != 0;
                let test = r.get::<_, i64>(5).map_err(sql)?.clamp(0, 3) as u8;
                global_symbols += u32::from(!local);
                let kind: String = r.get(3).map_err(sql)?;
                push(SymRow {
                    name: clamp_u32(r.get(0).map_err(sql)?),
                    file: clamp_u32(r.get(1).map_err(sql)?),
                    line: clamp_u32(r.get(2).map_err(sql)?),
                    kind: kinds.id(&kind)?,
                    local,
                    test,
                    rank: 0,
                })
            },
        )
    })?;
    heap(
        conn,
        w,
        Sec::NameHeap,
        Sec::NameOff,
        "SELECT n.name FROM temp.seg_names sn JOIN names n ON n.id = sn.nid ORDER BY sn.dense",
    )?;
    // name -> symbols and file -> symbols, both in (path, ord) order within a group
    for (off, rec, groups, group, order) in [
        (
            Sec::NamePostOff,
            Sec::NamePost,
            names,
            "name",
            "name, file, ord",
        ),
        (Sec::FileSymOff, Sec::FileSyms, files, "file", "file, ord"),
    ] {
        w.grouped::<u32>(off, rec, groups, |push| {
            each_row(
                conn,
                &format!("SELECT {group}, dense - 1 FROM temp.seg_syms ORDER BY {order}"),
                [],
                |r| {
                    push(
                        clamp_u32(r.get(0).map_err(sql)?),
                        clamp_u32(r.get(1).map_err(sql)?),
                    )
                },
            )
        })?;
    }

    // ---- every edge, forward and reverse ----
    let nodes = files + symbols;
    let (mut edge_kinds, mut layers, mut provs, mut reasons, mut accesses) = (
        Table::default(),
        Table::default(),
        Table::default(),
        Table::default(),
        Table::default(),
    );
    accesses.id("")?; // index 0: no access mode
    let mut edge_dir = |w: &mut SegWriter, adj: Adj, from: &str, to: &str| -> Result<u32, String> {
        w.grouped::<Edge>(adj.off, adj.rec, nodes, |push| {
            each_row(conn, &edge_query(from, to), [files], |r| {
                let kind: String = r.get(2).map_err(sql)?;
                let layer: String = r.get(3).map_err(sql)?;
                let prov: String = r.get(6).map_err(sql)?;
                let reason: String = r.get(7).map_err(sql)?;
                let access: Option<String> = r.get(8).map_err(sql)?;
                push(
                    clamp_u32(r.get(0).map_err(sql)?),
                    Edge {
                        node: clamp_u32(r.get(1).map_err(sql)?),
                        weight: clamp_u16(r.get(4).map_err(sql)?),
                        reason: reasons.id(&reason)?,
                        access: accesses.id(access.as_deref().unwrap_or(""))?,
                        kind: edge_kinds.id(&kind)?,
                        layer: layers.id(&layer)?,
                        provenance: provs.id(&prov)?,
                        confidence: quantize_confidence(r.get(5).map_err(sql)?),
                    },
                )
            })
        })
    };
    let edges = edge_dir(w, OUT, "src", "dst")?;
    let reverse = edge_dir(w, IN, "dst", "src")?;
    if edges != reverse {
        return Err(format!(
            "forward and reverse edge counts differ ({edges} != {reverse})"
        ));
    }

    // ---- file projection of the structure layer ----
    let file_dir = |w: &mut SegWriter, adj: Adj, from: &str, to: &str| -> Result<u32, String> {
        w.grouped::<FileEdge>(adj.off, adj.rec, files, |push| {
            each_row(conn, &file_edge_query(from, to), [], |r| {
                push(
                    clamp_u32(r.get(0).map_err(sql)?),
                    FileEdge {
                        file: clamp_u32(r.get(1).map_err(sql)?),
                        weight: clamp_u32(r.get(2).map_err(sql)?),
                    },
                )
            })
        })
    };
    let file_edges = file_dir(w, FILE_OUT, "src", "dst")?;
    file_dir(w, FILE_IN, "dst", "src")?;

    // ---- resolver drops, by name and by file ----
    let mut causes = Table::default();
    let drops = w.grouped::<DropRow>(NAME_DROPS.off, NAME_DROPS.rec, names, |push| {
        each_row(
            conn,
            "SELECT sn.dense - 1, sf.dense - 1, r.cause, r.count FROM resolve_drops r
             JOIN temp.seg_names sn ON sn.nid = r.name_id JOIN temp.seg_files sf ON sf.fid = r.file_id
             ORDER BY 1, 2, 3",
            [],
            |r| {
                let cause: String = r.get(2).map_err(sql)?;
                push(
                    clamp_u32(r.get(0).map_err(sql)?),
                    DropRow {
                        at: clamp_u32(r.get(1).map_err(sql)?),
                        count: clamp_u16(r.get(3).map_err(sql)?),
                        cause: causes.id(&cause)?,
                    },
                )
            },
        )
    })?;
    w.grouped::<DropRow>(FILE_DROPS.off, FILE_DROPS.rec, files, |push| {
        each_row(
            conn,
            "SELECT sf.dense - 1, r.cause, count(*), sum(r.count) FROM resolve_drops r
             JOIN temp.seg_files sf ON sf.fid = r.file_id GROUP BY 1, 2 ORDER BY 1, 2",
            [],
            |r| {
                let cause: String = r.get(1).map_err(sql)?;
                push(
                    clamp_u32(r.get(0).map_err(sql)?),
                    DropRow {
                        at: clamp_u32(r.get(2).map_err(sql)?),
                        count: clamp_u16(r.get(3).map_err(sql)?),
                        cause: causes.id(&cause)?,
                    },
                )
            },
        )
    })?;

    let footer = Footer {
        version: FORMAT_VERSION,
        generation,
        counts: Counts {
            files,
            symbols,
            global_symbols,
            names,
            edges,
            file_edges,
            drops,
        },
        sections: w.ranges.to_vec(),
        edge_kinds: edge_kinds.names,
        layers: layers.names,
        provenances: provs.names,
        symbol_kinds: kinds.names,
        reasons: reasons.names,
        accesses: accesses.names,
        drop_causes: causes.names,
    };
    let raw = serde_json::to_vec(&footer).map_err(|e| e.to_string())?;
    w.put(&raw)?;
    w.put(&(raw.len() as u32).to_le_bytes())?;
    w.put(MAGIC)
}

/// Remove segments other than `keep`, the flow indexes stored for them
/// (`<segment>.flows`, C-FLOWS), and temporaries older than ten minutes (index writers
/// call this after their commit). Readers keep their open descriptors, so removing a
/// segment in use is safe; a reader that has not opened it yet rereads meta, and one that
/// has not read its flow index yet answers that flows are pending.
pub fn sweep_segments(dir: &Path, keep: &str) {
    let Ok(rd) = fs::read_dir(dir) else { return };
    let now = std::time::SystemTime::now();
    let keep_flows = format!("{keep}{}", super::flows::STORED_SUFFIX);
    for e in rd.flatten() {
        let name = e.file_name().to_string_lossy().into_owned();
        if !name.starts_with(SEGMENT_PREFIX) || name == keep || name == keep_flows {
            continue;
        }
        if name.ends_with(super::flows::STORED_SUFFIX) {
            let _ = fs::remove_file(e.path());
            continue;
        }
        let stale_tmp = name.ends_with(".tmp")
            && e.metadata()
                .ok()
                .and_then(|m| m.modified().ok())
                .and_then(|m| now.duration_since(m).ok())
                .is_some_and(|age| age.as_secs() > 600);
        if name.ends_with(SEGMENT_SUFFIX) || stale_tmp {
            let _ = fs::remove_file(e.path());
        }
    }
}

/// The edges of a segment as `(from node, edge)` in forward order, for checks.
pub fn all_edges(seg: &Segment, adj: Adj) -> Result<BTreeMap<u32, Vec<Edge>>, String> {
    let mut out = BTreeMap::new();
    for n in 0..seg.node_count() {
        let e = seg.neighbours::<Edge>(adj, n)?;
        if !e.is_empty() {
            out.insert(n, e);
        }
    }
    Ok(out)
}
