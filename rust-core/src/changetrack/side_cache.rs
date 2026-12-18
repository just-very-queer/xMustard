//! The side-facts cache of change tracking (C-HUNKGROUND).
//!
//! A hunk pass parses both sides of each changed source file. Between two passes most
//! sides are the same bytes: an old side is a commit's blob, which changes only with a
//! commit, and most working-tree files are not edited between two `ground` calls. This
//! cache keeps each parsed side's facts by the side's content (Git's blob id), language
//! and parse bounds, so a pass parses only the sides it has not seen.
//!
//! It is one file per workspace, [`FILE_NAME`] beside the baseline, holding the sides
//! the latest pass read first and then those of earlier passes, at most [`MAX_ENTRIES`]
//! entries and [`MAX_BYTES`] bytes. A pass rewrites it (atomically) only when it parsed
//! a side the cache lacked and could keep it, so a pass over an unchanged tree writes
//! nothing, nor does one whose new sides fall past the bounds. A file of
//! another analyzer version or format, one past [`MAX_BYTES`], or one that does not
//! decode, is ignored and replaced; an entry that does not decode is parsed again; a
//! write that fails leaves the pass's answer as it is. The file is only written into an
//! existing workspace directory: a pass never creates one.
//!
//! Neither the file nor this pass's entries are held in memory. Opening the file reads
//! the entries' keys and the place of each payload (a few kilobytes); a payload is read
//! when a pass uses it. A side the pass parses is appended to an anonymous spill file in
//! the workspace directory as it is encoded, and only its key and place are kept (and
//! only while this pass's entries fit [`MAX_BYTES`] and [`MAX_ENTRIES`], which is all the
//! rewrite can write). The rewrite copies every entry, this pass's from where they sit and
//! then the unused ones, one at a time. A pass therefore holds the keys and places of at
//! most [`MAX_ENTRIES`] entries and one payload, whatever the number or size of the
//! sides it reads (opus and minimax-m4 round 5: a cold pass over 200 large files held
//! every side it parsed until the rewrite).

use std::cell::Cell;
use std::collections::HashMap;
use std::fs;
use std::io::{BufReader, Read, Seek, SeekFrom, Write};
use std::path::{Path, PathBuf};

use crate::index::changeset::{self, SideFacts};
use crate::index::config::IndexConfig;
use crate::index::facts::FileFacts;
use crate::index::lang::Lang;

pub const FILE_NAME: &str = "change_side_facts.bin";
/// The file's format: any change to what an entry holds, or to how the changeset
/// computes the body and line hashes it holds, changes it. The extraction's own changes
/// are covered by the analyzer version, and the symbols' codec by its version byte.
const MAGIC: &[u8] = b"xmustard-change-side-facts 1\n";
/// Entries kept at most: two sides of the symbol-file cap, twice over.
pub const MAX_ENTRIES: usize = 4 * super::ChangeBounds::DEFAULT.symbol_files;
/// Bytes the file holds at most, and the largest entry kept.
pub const MAX_BYTES: usize = 4 << 20;
const MAX_ENTRY_BYTES: usize = 256 << 10;
/// The longest key or version string a file may hold (a key is a language name, two parse
/// bounds and a blob id: well under this).
const MAX_KEY_BYTES: usize = 1 << 10;

thread_local! {
    static SIDES_PARSED: Cell<u64> = const { Cell::new(0) };
}

/// How many sides this thread's hunk passes parsed, rather than read from the cache.
pub fn sides_parsed_on_this_thread() -> u64 {
    SIDES_PARSED.with(Cell::get)
}

/// Where a stored entry's payload sits in the cache file.
#[derive(Clone, Copy)]
struct Place {
    offset: u64,
    len: u32,
}

/// Where an entry this pass used sits: in the cache file it opened, or in its spill.
#[derive(Clone, Copy)]
enum Src {
    Stored(Place),
    Spilled(Place),
}

impl Src {
    fn len(self) -> usize {
        match self {
            Src::Stored(p) | Src::Spilled(p) => p.len as usize,
        }
    }
}

pub(super) struct SideCache {
    /// None: nothing is read or written (no workspace directory).
    path: Option<PathBuf>,
    /// The cache file as it was opened, read one payload at a time. A later rewrite
    /// replaces the path, not this file, so its places stay valid.
    file: Option<fs::File>,
    /// The stored entries' keys and payload places, in the file's order, and each key's
    /// place among them. An entry a pass used is taken out (its place left None).
    stored: Vec<(String, Option<Place>)>,
    at: HashMap<String, usize>,
    /// The entries this pass used and the rewrite will write first, in first-use order,
    /// with where each payload sits, and each key's place among them; and the bytes they
    /// take in the rewritten file (header included).
    used: Vec<(String, Src)>,
    used_at: HashMap<String, usize>,
    used_bytes: usize,
    /// The anonymous file the sides this pass parsed are appended to, opened at the
    /// first one, and its length.
    spill: Option<fs::File>,
    spill_len: u64,
    /// Sides this pass parsed, and of them those it kept for the rewrite.
    parsed: usize,
    kept_new: usize,
}

impl SideCache {
    /// The cache of `workspace_id` under `data_dir`, its entries indexed when its file
    /// is current.
    pub(super) fn open(data_dir: &Path, workspace_id: &str) -> Self {
        let dir = super::workspace_dir_ct(data_dir, workspace_id);
        let path = dir.is_dir().then(|| dir.join(FILE_NAME));
        let (file, stored) = match path.as_deref().and_then(index_file) {
            Some((file, stored)) => (Some(file), stored),
            None => (None, Vec::new()),
        };
        let at = stored
            .iter()
            .enumerate()
            .map(|(i, (k, _))| (k.clone(), i))
            .collect();
        SideCache {
            path,
            file,
            stored,
            at,
            used: Vec::new(),
            used_at: HashMap::new(),
            used_bytes: MAGIC.len() + 4 + version().len(),
            spill: None,
            spill_len: 0,
            parsed: 0,
            kept_new: 0,
        }
    }

    /// Whether one more entry of `key` with a `len`-byte payload fits what the rewrite
    /// writes; nothing fits when there is no file to write.
    fn fits(&self, key: &str, len: usize) -> bool {
        self.path.is_some()
            && self.used.len() < MAX_ENTRIES
            && self.used_bytes + 8 + key.len() + len <= MAX_BYTES
    }

    fn keep(&mut self, key: String, src: Src) {
        self.used_bytes += 8 + key.len() + src.len();
        self.used_at.insert(key.clone(), self.used.len());
        self.used.push((key, src));
    }

    /// Read the payload at `src` into `buf`.
    fn read(&self, src: Src, buf: &mut Vec<u8>) -> bool {
        match (src, &self.file, &self.spill) {
            (Src::Stored(p), Some(f), _) | (Src::Spilled(p), _, Some(f)) => read_payload(f, p, buf),
            _ => false,
        }
    }

    /// Append a payload this pass encoded to the spill file: its place, or None when it
    /// cannot be written (the side is then not cached).
    fn spill(&mut self, payload: &[u8]) -> Option<Place> {
        if self.spill.is_none() {
            let dir = self.path.as_deref()?.parent()?;
            self.spill = Some(tempfile::tempfile_in(dir).ok()?);
        }
        let mut f = self.spill.as_ref()?;
        let place = Place {
            offset: self.spill_len,
            len: u32::try_from(payload.len()).ok()?,
        };
        if f.seek(SeekFrom::Start(place.offset)).is_err() || f.write_all(payload).is_err() {
            // a short write leaves bytes past spill_len that the next append overwrites
            return None;
        }
        self.spill_len += payload.len() as u64;
        Some(place)
    }

    /// The symbol facts of one side ([`changeset::symbol_facts_of`]): from the cache when
    /// it holds this content, else parsed and kept.
    pub(super) fn facts(
        &mut self,
        lang: Lang,
        bytes: Option<Vec<u8>>,
        cfg: &IndexConfig,
    ) -> Option<SideFacts> {
        let bytes = bytes?;
        let key = side_key(lang, &bytes, cfg);
        let mut payload = Vec::new();
        if let Some(&i) = self.used_at.get(&key)
            && self.read(self.used[i].1, &mut payload)
            && let Some(facts) = decode_side(&payload)
        {
            return Some(facts); // the same content twice in one pass
        }
        if let Some(&i) = self.at.get(&key)
            && let Some(place) = self.stored[i].1
            && self.read(Src::Stored(place), &mut payload)
        {
            let facts = decode_side(&payload);
            let keep = facts.is_some() && self.fits(&key, place.len as usize);
            if keep || facts.is_none() {
                // kept: written first by the rewrite, so no longer among the unused ones;
                // undecodable: parsed again below, and never copied
                self.stored[i].1 = None;
                self.at.remove(&key);
            }
            if keep {
                self.keep(key.clone(), Src::Stored(place));
            }
            if facts.is_some() {
                return facts; // past the bound it stays where it is, copied as unused
            }
        }
        SIDES_PARSED.with(|n| n.set(n.get() + 1));
        self.parsed += 1;
        let facts = changeset::symbol_facts_of(lang, Some(bytes), cfg)?;
        let payload = encode_side(&facts);
        // an entry this pass used whose payload did not read back or decode is replaced
        // in place, never kept twice
        let again = self.used_at.get(&key).copied();
        let fits = match again {
            Some(i) => self.used_bytes - self.used[i].1.len() + payload.len() <= MAX_BYTES,
            None => self.fits(&key, payload.len()),
        };
        if payload.len() <= MAX_ENTRY_BYTES
            && fits
            && let Some(place) = self.spill(&payload)
        {
            match again {
                Some(i) => {
                    self.used_bytes = self.used_bytes - self.used[i].1.len() + payload.len();
                    self.used[i].1 = Src::Spilled(place);
                }
                None => self.keep(key, Src::Spilled(place)),
            }
            self.kept_new += 1;
        }
        Some(facts)
    }

    /// Write the cache when this pass parsed a side it could keep: this pass's entries,
    /// then the earlier ones it did not use, each copied from where it sits one at a
    /// time, within the bounds. A pass whose parsed sides all fell past the bounds writes
    /// nothing (opus round 6: a working set past [`MAX_BYTES`] rewrote the whole file on
    /// every pass, for no entry gained).
    pub(super) fn store(self) {
        debug_assert!(self.kept_new <= self.parsed);
        let Some(path) = self.path.as_deref().filter(|_| self.kept_new > 0) else {
            return;
        };
        let version = version();
        let _ = crate::indexcache::atomic_write_with(path, |w| {
            w.write_all(MAGIC)?;
            put_bytes(w, version.as_bytes())?;
            let mut size = MAGIC.len() + 4 + version.len();
            let mut count = 0;
            let fits =
                |size: usize, count: usize, n: usize| count < MAX_ENTRIES && size + n <= MAX_BYTES;
            let mut payload = Vec::new();
            for &(ref k, src) in &self.used {
                if !self.read(src, &mut payload) {
                    continue;
                }
                let n = 8 + k.len() + payload.len();
                if !fits(size, count, n) {
                    return Ok(());
                }
                put_bytes(w, k.as_bytes())?;
                put_bytes(w, &payload)?;
                (size, count) = (size + n, count + 1);
            }
            let Some(file) = &self.file else {
                return Ok(());
            };
            for (k, place) in &self.stored {
                let Some(place) = place.filter(|p| p.len > 0 && !k.is_empty()) else {
                    continue;
                };
                let n = 8 + k.len() + place.len as usize;
                if !fits(size, count, n) {
                    break;
                }
                if !read_payload(file, place, &mut payload) {
                    continue;
                }
                put_bytes(w, k.as_bytes())?;
                put_bytes(w, &payload)?;
                (size, count) = (size + n, count + 1);
            }
            Ok(())
        });
    }
}

/// Read one stored payload into `buf` (its earlier content replaced).
fn read_payload(file: &fs::File, place: Place, buf: &mut Vec<u8>) -> bool {
    let mut f = file;
    buf.clear();
    buf.resize(place.len as usize, 0);
    f.seek(SeekFrom::Start(place.offset)).is_ok() && f.read_exact(buf).is_ok()
}

/// The cache file at `path`, open, with its entries' keys and payload places: None when
/// it is absent, past [`MAX_BYTES`] (refused before anything is read), of another format
/// or version, or does not decode.
fn index_file(path: &Path) -> Option<(fs::File, Vec<(String, Option<Place>)>)> {
    let file = fs::File::open(path).ok()?;
    let len = file.metadata().ok()?.len();
    if len > MAX_BYTES as u64 {
        return None;
    }
    let mut r = BufReader::with_capacity(8 << 10, &file);
    let mut magic = [0u8; MAGIC.len()];
    r.read_exact(&mut magic).ok()?;
    if magic != MAGIC {
        return None;
    }
    let written_by = read_field(&mut r, MAX_KEY_BYTES)?;
    if written_by != version().as_bytes() {
        return None;
    }
    let mut pos = (MAGIC.len() + 4 + written_by.len()) as u64;
    let mut out = Vec::new();
    while pos < len && out.len() < MAX_ENTRIES {
        let key = String::from_utf8(read_field(&mut r, MAX_KEY_BYTES)?).ok()?;
        let n = read_u32(&mut r)?;
        let offset = pos + 8 + key.len() as u64;
        if n as usize > MAX_ENTRY_BYTES || offset + u64::from(n) > len {
            return None;
        }
        r.seek_relative(i64::from(n)).ok()?;
        pos = offset + u64::from(n);
        out.push((key, Some(Place { offset, len: n })));
    }
    drop(r);
    Some((file, out))
}

fn read_u32(r: &mut impl Read) -> Option<u32> {
    let mut b = [0u8; 4];
    r.read_exact(&mut b).ok()?;
    Some(u32::from_le_bytes(b))
}

/// A length-prefixed field of at most `max` bytes.
fn read_field(r: &mut impl Read, max: usize) -> Option<Vec<u8>> {
    let n = read_u32(r)? as usize;
    if n > max {
        return None;
    }
    let mut b = vec![0u8; n];
    r.read_exact(&mut b).ok()?;
    Some(b)
}

/// The cache key of one side: its language, the parse bounds its facts depend on (the
/// whole-file bound and the segmented one, G-SEGPARSE) and its blob id.
fn side_key(lang: Lang, bytes: &[u8], cfg: &IndexConfig) -> String {
    format!(
        "{}\u{1f}{}\u{1f}{}\u{1f}{}",
        lang.name(),
        cfg.max_parse_bytes,
        cfg.max_segmented_bytes,
        crate::index::scan::blob_id(bytes)
    )
}

/// What a cache file must have been written by: this core's version and analyzer.
fn version() -> String {
    format!(
        "{};{}",
        env!("CARGO_PKG_VERSION"),
        crate::index::analyzer_version()
    )
}

fn put_bytes(w: &mut dyn Write, b: &[u8]) -> std::io::Result<()> {
    w.write_all(&(b.len() as u32).to_le_bytes())?;
    w.write_all(b)
}

struct Reader<'a>(&'a [u8]);

impl<'a> Reader<'a> {
    fn take(&mut self, n: usize) -> Option<&'a [u8]> {
        let (head, rest) = self.0.split_at_checked(n)?;
        self.0 = rest;
        Some(head)
    }

    fn u32(&mut self) -> Option<u32> {
        Some(u32::from_le_bytes(self.take(4)?.try_into().ok()?))
    }

    fn u64(&mut self) -> Option<u64> {
        Some(u64::from_le_bytes(self.take(8)?.try_into().ok()?))
    }
}

/// One side as an entry: flags, the per-symbol vectors, then the symbols in the fact
/// cache's codec ([`FileFacts::encode`]).
fn encode_side(f: &SideFacts) -> Vec<u8> {
    let n = f.symbols.len();
    let mut out = Vec::with_capacity(8 + n * 28);
    out.push(u8::from(f.parse_errors) | u8::from(f.body.is_some()) << 1);
    out.extend_from_slice(&(n as u32).to_le_bytes());
    for &o in &f.orig {
        out.extend_from_slice(&o.to_le_bytes());
    }
    for &t in &f.text {
        out.extend_from_slice(&t.to_le_bytes());
    }
    for &b in f.body.iter().flatten() {
        out.extend_from_slice(&b.to_le_bytes());
    }
    let symbols = FileFacts {
        symbols: f.symbols.clone(),
        ..FileFacts::default()
    };
    out.extend_from_slice(&symbols.encode());
    out
}

fn decode_side(payload: &[u8]) -> Option<SideFacts> {
    let mut r = Reader(payload);
    let flags = *r.take(1)?.first()?;
    let n = r.u32()? as usize;
    if n > payload.len() {
        return None;
    }
    let orig = (0..n).map(|_| r.u32()).collect::<Option<Vec<u32>>>()?;
    let text = (0..n).map(|_| r.u64()).collect::<Option<Vec<u64>>>()?;
    let body = match flags & 2 != 0 {
        true => Some((0..n).map(|_| r.u64()).collect::<Option<Vec<u64>>>()?),
        false => None,
    };
    let symbols = FileFacts::decode(r.0)?.symbols;
    if symbols.len() != n || orig.len() != n || text.len() != n {
        return None;
    }
    Some(SideFacts {
        symbols,
        orig,
        body,
        text,
        parse_errors: flags & 1 != 0,
        ..SideFacts::default()
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_side_round_trips_and_damage_is_refused() {
        let cfg = IndexConfig::default();
        let src = b"package p\n\n// F doc.\nfunc F(a int) int { return a }\n\ntype T struct{}\n\nfunc (t *T) M() {}\n";
        let side = changeset::symbol_facts_of(Lang::Go, Some(src.to_vec()), &cfg).unwrap();
        assert!(side.symbols.len() >= 3 && side.body.is_some());
        let payload = encode_side(&side);
        let back = decode_side(&payload).unwrap();
        assert_eq!(back.symbols, side.symbols);
        assert_eq!(
            (back.orig, back.text, back.body),
            (side.orig, side.text, side.body)
        );
        assert_eq!(back.parse_errors, side.parse_errors);
        for cut in [0, 1, 5, payload.len() / 2, payload.len() - 1] {
            assert!(decode_side(&payload[..cut]).is_none(), "cut at {cut}");
        }
    }

    fn workspace(data: &Path) -> PathBuf {
        let dir = super::super::workspace_dir_ct(data, "ws");
        fs::create_dir_all(&dir).unwrap();
        dir.join(FILE_NAME)
    }

    /// A cache file of this build's version holding `entries`.
    fn cache_file(path: &Path, entries: &[(String, Vec<u8>)]) {
        let mut out = MAGIC.to_vec();
        put_bytes(&mut out, version().as_bytes()).unwrap();
        for (k, p) in entries {
            put_bytes(&mut out, k.as_bytes()).unwrap();
            put_bytes(&mut out, p).unwrap();
        }
        fs::write(path, out).unwrap();
    }

    fn entries(n: usize, size: usize) -> Vec<(String, Vec<u8>)> {
        (0..n)
            .map(|i| (format!("go\u{1f}1\u{1f}{i:040}"), vec![i as u8; size]))
            .collect()
    }

    // Opening reads keys and places only; a damaged or foreign file is ignored.
    #[test]
    fn opening_indexes_the_entries_without_their_payloads() {
        let data = tempfile::TempDir::new().unwrap();
        let path = workspace(data.path());
        let stored = entries(3, 1000);
        cache_file(&path, &stored);
        let cache = SideCache::open(data.path(), "ws");
        assert_eq!(cache.stored.len(), 3);
        let mut payload = Vec::new();
        for ((k, p), (key, place)) in stored.iter().zip(&cache.stored) {
            assert_eq!(k, key);
            assert!(read_payload(
                cache.file.as_ref().unwrap(),
                place.unwrap(),
                &mut payload
            ));
            assert_eq!(&payload, p);
        }
        for damaged in [&b"not a cache"[..], &fs::read(&path).unwrap()[..200]] {
            fs::write(&path, damaged).unwrap();
            let cache = SideCache::open(data.path(), "ws");
            assert!(cache.stored.is_empty() && cache.file.is_none());
        }
    }

    // A file past the byte bound is refused before it is read (minimax-m4 round 4: the
    // bound was enforced only on write, so an oversized file was read whole first).
    #[test]
    fn a_file_past_the_byte_bound_is_refused_unread() {
        let data = tempfile::TempDir::new().unwrap();
        let path = workspace(data.path());
        cache_file(&path, &entries(20, 220 << 10));
        assert!(fs::metadata(&path).unwrap().len() > MAX_BYTES as u64);
        let cache = SideCache::open(data.path(), "ws");
        assert!(cache.stored.is_empty() && cache.file.is_none());
        cache_file(&path, &entries(18, 220 << 10));
        assert!(fs::metadata(&path).unwrap().len() <= MAX_BYTES as u64);
        assert_eq!(SideCache::open(data.path(), "ws").stored.len(), 18);
    }

    /// A Go side of `n` functions, distinct per `i`.
    fn go_side(i: usize, n: usize) -> Vec<u8> {
        let mut src = String::from("package p\n\n");
        for j in 0..n {
            src.push_str(&format!("func F{i}x{j}(a int) int {{ return a + {j} }}\n"));
        }
        src.into_bytes()
    }

    // A pass holds no payload: a side it parses goes to the spill file, and only while
    // this pass's entries fit what the rewrite can write (opus and minimax-m4 round 5:
    // every parsed side was held in memory until the rewrite, past the 4 MiB it writes).
    #[test]
    fn a_pass_spills_its_sides_and_keeps_only_what_the_rewrite_can_write() {
        let data = tempfile::TempDir::new().unwrap();
        workspace(data.path());
        let cfg = IndexConfig::default();
        let mut cache = SideCache::open(data.path(), "ws");
        let one = encode_side(
            &changeset::symbol_facts_of(Lang::Go, Some(go_side(0, 900)), &cfg).unwrap(),
        )
        .len();
        assert!(
            one > 32 << 10 && one <= MAX_ENTRY_BYTES,
            "{one} bytes a side"
        );
        let sides = MAX_BYTES / one + 6;
        for i in 0..sides {
            assert!(cache.facts(Lang::Go, Some(go_side(i, 900)), &cfg).is_some());
        }
        assert_eq!(cache.parsed, sides);
        let kept = cache.used.len();
        assert!(kept < sides && kept + 12 > sides, "{kept} of {sides} kept");
        assert!(cache.used_bytes <= MAX_BYTES, "{}", cache.used_bytes);
        assert!(cache.used.iter().all(|(_, s)| matches!(s, Src::Spilled(_))));
        let keys: usize = cache.used.iter().map(|(k, _)| 8 + k.len()).sum();
        let header = MAGIC.len() + 4 + version().len();
        assert_eq!(cache.used_bytes, header + keys + cache.spill_len as usize);
        // a side read again in the same pass comes back from the spill, unparsed
        assert!(cache.facts(Lang::Go, Some(go_side(1, 900)), &cfg).is_some());
        assert_eq!(cache.parsed, sides);
        cache.store();

        let mut cache = SideCache::open(data.path(), "ws");
        assert_eq!(cache.stored.len(), kept);
        for i in 0..kept {
            let back = cache.facts(Lang::Go, Some(go_side(i, 900)), &cfg).unwrap();
            assert_eq!(back.symbols.len(), 900);
        }
        assert_eq!(cache.parsed, 0, "every kept side reads back");
        // a cache hit past this pass's bound is decoded and left where it is, so the
        // rewrite copies it among the unused entries: new sides first, then the stored
        // ones, more than the bound holds
        let mut late = SideCache::open(data.path(), "ws");
        for i in kept..sides {
            assert!(late.facts(Lang::Go, Some(go_side(i, 900)), &cfg).is_some());
        }
        for i in 1..kept {
            assert!(late.facts(Lang::Go, Some(go_side(i, 900)), &cfg).is_some());
        }
        assert_eq!(late.parsed, sides - kept, "every stored side was a hit");
        let left = late.stored[1..].iter().filter(|(_, p)| p.is_some()).count();
        assert!(left >= 1, "the hits past the bound keep their place");
        assert_eq!(late.used.len() + left, sides - 1, "each side kept once");
        assert!(late.used_bytes <= MAX_BYTES);
    }

    // No workspace directory: nothing is kept or spilled.
    #[test]
    fn without_a_workspace_nothing_is_kept() {
        let data = tempfile::TempDir::new().unwrap();
        let cfg = IndexConfig::default();
        let mut cache = SideCache::open(data.path(), "ws");
        assert!(cache.facts(Lang::Go, Some(go_side(0, 10)), &cfg).is_some());
        assert!(cache.used.is_empty() && cache.spill.is_none());
    }

    // The rewrite puts this pass's entries first and copies the unused ones from the
    // file it opened, in their order, within the bounds.
    #[test]
    fn the_rewrite_copies_the_unused_entries_from_the_open_file() {
        let data = tempfile::TempDir::new().unwrap();
        let path = workspace(data.path());
        let stored = entries(4, 100);
        cache_file(&path, &stored);
        let cfg = IndexConfig::default();
        let mut cache = SideCache::open(data.path(), "ws");
        let src = b"package p\n\nfunc F() {}\n".to_vec();
        assert!(cache.facts(Lang::Go, Some(src.clone()), &cfg).is_some());
        assert_eq!(cache.parsed, 1);
        cache.store();
        let cache = SideCache::open(data.path(), "ws");
        let keys: Vec<&str> = cache.stored.iter().map(|(k, _)| k.as_str()).collect();
        assert_eq!(keys.len(), 5);
        assert!(keys[0].starts_with("go\u{1f}"));
        let mut payload = Vec::new();
        for ((k, p), (key, place)) in stored.iter().zip(&cache.stored[1..]) {
            assert_eq!(k, key);
            assert!(read_payload(
                cache.file.as_ref().unwrap(),
                place.unwrap(),
                &mut payload
            ));
            assert_eq!(&payload, p);
        }
        // the side it parsed is read back, not parsed again
        let mut cache = cache;
        assert!(cache.facts(Lang::Go, Some(src), &cfg).is_some());
        assert_eq!(cache.parsed, 0);
    }

    // A pass whose parsed sides all fall past the bounds does not rewrite the file (opus
    // round 6: a working set past MAX_BYTES rewrote and fsynced the whole file on every
    // warm pass, gaining no entry).
    #[test]
    fn a_pass_that_keeps_no_new_side_does_not_rewrite() {
        use std::os::unix::fs::MetadataExt;
        let data = tempfile::TempDir::new().unwrap();
        let path = workspace(data.path());
        let cfg = IndexConfig::default();
        let one = encode_side(
            &changeset::symbol_facts_of(Lang::Go, Some(go_side(0, 900)), &cfg).unwrap(),
        )
        .len();
        let sides = MAX_BYTES / one + 6;
        let mut cache = SideCache::open(data.path(), "ws");
        for i in 0..sides {
            cache.facts(Lang::Go, Some(go_side(i, 900)), &cfg).unwrap();
        }
        cache.store();
        let written = fs::metadata(&path).unwrap();
        // the same working set again: the stored sides are hits and fill the bound, the
        // rest are parsed and fall past it
        let mut cache = SideCache::open(data.path(), "ws");
        for i in 0..sides {
            cache.facts(Lang::Go, Some(go_side(i, 900)), &cfg).unwrap();
        }
        assert!(cache.parsed > 0 && cache.kept_new == 0, "{}", cache.parsed);
        cache.store();
        let now = fs::metadata(&path).unwrap();
        assert_eq!(
            (now.ino(), now.mtime_nsec()),
            (written.ino(), written.mtime_nsec()),
            "rewritten for no new entry"
        );
    }

    // A stored entry that does not decode is parsed again and written once: the bad copy
    // is not copied among the unused entries (opus round 6: it was, after the good one,
    // and the next open resolved the key to it, so the side was parsed on every pass).
    #[test]
    fn an_undecodable_entry_is_replaced_not_duplicated() {
        let data = tempfile::TempDir::new().unwrap();
        let path = workspace(data.path());
        let cfg = IndexConfig::default();
        let src = go_side(7, 3);
        let key = side_key(Lang::Go, &src, &cfg);
        cache_file(&path, &[(key.clone(), vec![0xee; 64])]);
        let mut cache = SideCache::open(data.path(), "ws");
        assert_eq!(cache.stored.len(), 1);
        assert!(cache.facts(Lang::Go, Some(src.clone()), &cfg).is_some());
        assert_eq!((cache.parsed, cache.kept_new), (1, 1));
        cache.store();
        let mut cache = SideCache::open(data.path(), "ws");
        let copies = cache.stored.iter().filter(|(k, _)| *k == key).count();
        assert_eq!(copies, 1, "the key is written once");
        assert_eq!(
            cache
                .facts(Lang::Go, Some(src), &cfg)
                .unwrap()
                .symbols
                .len(),
            3
        );
        assert_eq!(cache.parsed, 0, "the replacement reads back");
    }
}
