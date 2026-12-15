//! EVAL-ROT: a generative incremental-equals-rebuild oracle for the code index.
//!
//! The hand-written sequences in `index_build.rs` and `refresh.rs` check a few edits each.
//! This test generates them: a seeded plan of steps over a five-language template
//! corpus (`tests/fixtures/fidelity`: Go, TypeScript, Python, Rust and Java, about a dozen
//! files each), where every step applies one of sixteen edit kinds and then brings the
//! index up to date through one of three update paths, in rotation:
//!
//! - `exact`: `index update --paths` naming every path whose tracked state or bytes
//!   changed (the watcher's contract: then the update equals a full build);
//! - `partial`: the same batch plus the edited language's top directory, which holds
//!   indexed files, so the batch cannot be decided from its paths and must list the tree
//!   (asserted through the report's `listing.scope`);
//! - `plain`: `index update` without paths.
//!
//! After every step `index stats --digest` of the updated index must equal the digest of
//! a fresh `index build --no-cache` of the same tree. (The plan has the digest cover
//! `ref_bindings` once G-OCC adds that table; it does not exist yet, so the digest's
//! tables are today's.) On a mismatch the test shrinks the
//! step list (shortest reproducing suffix, then delta debugging over the steps) and fails
//! with the shrunk sequence and a table-by-table diff of the two stores, using the
//! digest's own queries (`meta::DIGEST_TABLES`). The plan says an ATTACH diff; this one
//! reads both stores through the digest's queries instead, because those name rows by
//! path, qualified name and UID, where a raw `EXCEPT` over ATTACHed tables would report
//! every row whose file or symbol id an update numbered differently from the rebuild.
//!
//! `KNOWN_FAILURES` lists (edit kind, update mode) pairs whose mismatches are tolerated
//! (the index is rebuilt after one, so later steps start equal). The list may only
//! shrink: a listed pair exercised at least `MIN_EXERCISED` times in a run without
//! failing fails the test. The CI run's 40 steps spread over 48 pairs, so that rule
//! mostly bites in long runs. A same-size edit with its mtime restored is never listed: the
//! stat key holds ctime, inode and device, so the edit must be seen, and the test asserts
//! that directly (the digest equals the rebuild's and moved from the previous step's).
//!
//! The CI run is one seed and 40 steps. `long_generative_run` (ignored) takes
//! `XMUSTARD_FIDELITY_STEPS` (default 1000) and `XMUSTARD_FIDELITY_SEED`; both tests take
//! `XMUSTARD_FIDELITY_SEED`, and `XMUSTARD_FIDELITY_SHRINK_SECS` bounds the shrinking
//! (default 180, 0 turns it off). `XMUSTARD_FIDELITY_SURVEY=1` tolerates every mismatch
//! (rebuilding after each) and fails at the end with all of them, for triage.
//!
//! The edit kinds and the known-failures discipline come from the EVAL-ROT plan item,
//! which names code-review-graph's incremental fidelity test (MIT) and gitnexus's shadow
//! candidates as ideas only. Neither source was opened; no code was taken from either.

mod xorshift;

use std::collections::{BTreeMap, BTreeSet};
use std::fmt::Write as _;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::{Command, Output};
use std::sync::OnceLock;
use std::time::{Duration, Instant, SystemTime};

use regex::Regex;
use rusqlite::{Connection, OpenFlags};
use serde_json::Value;
use tempfile::TempDir;
use xmustard_core::index::meta::{DIGEST_FTS_TABLES, DIGEST_TABLES, DIGEST_VOCAB_QUERY};
use xorshift::Rng;

const BIN: &str = env!("CARGO_BIN_EXE_xmustard-core");

/// The CI plan: one seed, 40 steps.
const CI_SEED: u64 = 0x5EED_F1DE_117E_0001;
const CI_STEPS: usize = 40;
/// The ignored long run's default seed and length.
const LONG_SEED: u64 = 0x5EED_F1DE_117E_0002;
const LONG_STEPS: usize = 1000;

/// (edit kind, update mode) pairs whose incremental result is known to differ from a
/// rebuild. May only shrink; see the module comment.
const KNOWN_FAILURES: &[(&str, &str)] = &[];
/// A listed pair must have run this often in one run before its passing fails the test.
const MIN_EXERCISED: u32 = 3;

// ---------------------------------------------------------------------------------------
// plan

#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Debug)]
enum Kind {
    TrailingComment,
    RenameDef,
    RenameDefAndCallers,
    Delete,
    Add,
    MoveFunction,
    ChangeImport,
    Revert,
    ShadowAdd,
    ReexportRetarget,
    GoMethodMove,
    JavaPackageMove,
    SameSizeEditRestoreMtime,
    GitCommit,
    BranchSwitch,
    StageOnly,
}

const KINDS: [Kind; 16] = [
    Kind::TrailingComment,
    Kind::RenameDef,
    Kind::RenameDefAndCallers,
    Kind::Delete,
    Kind::Add,
    Kind::MoveFunction,
    Kind::ChangeImport,
    Kind::Revert,
    Kind::ShadowAdd,
    Kind::ReexportRetarget,
    Kind::GoMethodMove,
    Kind::JavaPackageMove,
    Kind::SameSizeEditRestoreMtime,
    Kind::GitCommit,
    Kind::BranchSwitch,
    Kind::StageOnly,
];

impl Kind {
    fn name(self) -> &'static str {
        match self {
            Kind::TrailingComment => "trailing_comment",
            Kind::RenameDef => "rename_def",
            Kind::RenameDefAndCallers => "rename_def_and_callers",
            Kind::Delete => "delete",
            Kind::Add => "add",
            Kind::MoveFunction => "move_function",
            Kind::ChangeImport => "change_import",
            Kind::Revert => "revert",
            Kind::ShadowAdd => "shadow_add",
            Kind::ReexportRetarget => "reexport_retarget",
            Kind::GoMethodMove => "go_method_move",
            Kind::JavaPackageMove => "java_package_move",
            Kind::SameSizeEditRestoreMtime => "same_size_edit_restore_mtime",
            Kind::GitCommit => "git_commit",
            Kind::BranchSwitch => "branch_switch",
            Kind::StageOnly => "stage_only",
        }
    }
}

#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Debug)]
enum Mode {
    Exact,
    Partial,
    Plain,
}

const MODES: [Mode; 3] = [Mode::Exact, Mode::Partial, Mode::Plain];

impl Mode {
    fn name(self) -> &'static str {
        match self {
            Mode::Exact => "exact",
            Mode::Partial => "partial",
            Mode::Plain => "plain",
        }
    }
}

/// One planned step: what to edit, how to update, and the edit's own seed (so a subset
/// of a plan replays each kept step with the same choices where the tree allows).
#[derive(Clone, Copy, Debug)]
struct Step {
    kind: Kind,
    mode: Mode,
    seed: u64,
}

/// `n` steps: every block of sixteen is a seeded permutation of the edit kinds, so 40
/// steps run each kind two or three times; update modes rotate step by step.
fn plan(seed: u64, n: usize) -> Vec<Step> {
    // splitmix64's finalizer, so nearby seeds give unrelated plans (and never zero)
    let mut z = seed.wrapping_add(0x9E37_79B9_7F4A_7C15);
    z = (z ^ (z >> 30)).wrapping_mul(0xBF58_476D_1CE4_E5B9);
    z = (z ^ (z >> 27)).wrapping_mul(0x94D0_49BB_1331_11EB);
    let mut g = Rng((z ^ (z >> 31)) | 1);
    let mut out = Vec::with_capacity(n);
    while out.len() < n {
        let mut block = KINDS;
        for i in (1..block.len()).rev() {
            let j = (g.next() % (i as u64 + 1)) as usize;
            block.swap(i, j);
        }
        for kind in block {
            if out.len() == n {
                break;
            }
            let mode = MODES[out.len() % MODES.len()];
            out.push(Step {
                kind,
                mode,
                seed: g.next() | 1,
            });
        }
    }
    out
}

// ---------------------------------------------------------------------------------------
// languages of the corpus

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
enum Lang {
    Go,
    Ts,
    Py,
    Rust,
    Java,
}

const LANGS: [Lang; 5] = [Lang::Go, Lang::Ts, Lang::Py, Lang::Rust, Lang::Java];

impl Lang {
    /// Directory every source file of the language sits under.
    fn root(self) -> &'static str {
        match self {
            Lang::Go => "go/",
            Lang::Ts => "ts/src/",
            Lang::Py => "py/",
            Lang::Rust => "rust/src/",
            Lang::Java => "java/src/main/java/",
        }
    }

    /// The top directory: it holds indexed files, so naming it makes a batch list the
    /// tree.
    fn top(self) -> &'static str {
        self.root().split('/').next().unwrap()
    }

    fn ext(self) -> &'static str {
        match self {
            Lang::Go => ".go",
            Lang::Ts => ".ts",
            Lang::Py => ".py",
            Lang::Rust => ".rs",
            Lang::Java => ".java",
        }
    }

    fn comment(self) -> &'static str {
        match self {
            Lang::Py => "#",
            _ => "//",
        }
    }

    fn of(path: &str) -> Option<Lang> {
        LANGS
            .into_iter()
            .find(|l| path.starts_with(l.root()) && path.ends_with(l.ext()))
    }

    fn idx(self) -> usize {
        self as usize
    }
}

struct Rx {
    /// A definition, by language: group `n` is the name; Go's group `r` is a receiver.
    def: [Regex; 5],
    /// An import, by language: group `m` is the module (Java: the class).
    import: [Regex; 5],
    /// A re-export (TS, Python `__init__.py`, Rust): group `m` is the module.
    reexport: [Option<Regex>; 5],
    go_package: Regex,
    java_package: Regex,
}

fn rx() -> &'static Rx {
    static RX: OnceLock<Rx> = OnceLock::new();
    RX.get_or_init(|| {
        let r = |s: &str| Regex::new(s).unwrap();
        Rx {
            def: [
                r(r"(?m)^func (?P<r>\([^)\n]*\) )?(?P<n>[A-Za-z_]\w*)\("),
                r(r"(?m)^(?:(?:export )?function |  )(?P<n>[a-z]\w*)\("),
                r(r"(?m)^ *def (?P<n>[A-Za-z_]\w*)\("),
                r(r"(?m)^ *(?:pub(?:\([^)\n]*\))? )?fn (?P<n>[A-Za-z_]\w*)"),
                r(
                    r"(?m)^    (?:(?:public|private|protected|static|final) )*[\w<>\[\]]+ (?P<n>[a-z]\w*)\(",
                ),
            ],
            import: [
                r(r#"(?m)^\s*(?:import )?"(?P<m>example\.com/fid[^"\n]*)""#),
                r(r"(?m)^import [^\n]* from '(?P<m>[^'\n]+)';$"),
                r(r"(?m)^from (?P<m>[\w.]+) import "),
                r(r"(?m)^use (?P<m>\w+(?:::\w+)*)::(?:\{|\w)"),
                r(r"(?m)^import (?P<m>com\.fid(?:\.\w+)+);"),
            ],
            reexport: [
                None,
                Some(r(
                    r"(?m)^export (?:\{[^}\n]*\}|\*) from '(?P<m>[^'\n]+)';$",
                )),
                Some(r(r"(?m)^from (?P<m>[\w.]+) import ")),
                Some(r(r"(?m)^pub use (?P<m>\w+(?:::\w+)*)::(?:\{|\w)")),
                None,
            ],
            go_package: r(r"(?m)^package (\w+)"),
            java_package: r(r"(?m)^package [\w.]+;"),
        }
    })
}

/// Names no edit renames.
const PROTECTED: &[&str] = &["main", "init", "__init__", "constructor"];

/// One definition found in a file.
struct Def {
    file: String,
    name: String,
    /// Byte range of the name.
    name_at: (usize, usize),
    /// Start of the definition's line.
    line_start: usize,
    indent: usize,
    method: bool,
}

fn defs_in(lang: Lang, file: &str, text: &str) -> Vec<Def> {
    rx().def[lang.idx()]
        .captures_iter(text)
        .filter_map(|c| {
            let n = c.name("n")?;
            if PROTECTED.contains(&n.as_str()) || n.as_str().starts_with("__") {
                return None;
            }
            let line_start = text[..n.start()].rfind('\n').map_or(0, |i| i + 1);
            let indent = text[line_start..]
                .bytes()
                .take_while(|b| *b == b' ')
                .count();
            Some(Def {
                file: file.to_string(),
                name: n.as_str().to_string(),
                name_at: (n.start(), n.end()),
                line_start,
                indent,
                method: c.name("r").is_some(),
            })
        })
        .collect()
}

/// End (exclusive, past its newline) of the definition starting at `d.line_start`.
fn block_end(lang: Lang, text: &str, d: &Def) -> Option<usize> {
    if lang == Lang::Py {
        let mut end = text[d.line_start..]
            .find('\n')
            .map_or(text.len(), |i| d.line_start + i + 1);
        let mut at = end;
        while at < text.len() {
            let line_end = text[at..].find('\n').map_or(text.len(), |i| at + i + 1);
            let line = &text[at..line_end];
            if !line.trim().is_empty() {
                let indent = line.bytes().take_while(|b| *b == b' ').count();
                if indent <= d.indent {
                    break;
                }
                end = line_end;
            }
            at = line_end;
        }
        return Some(end);
    }
    let open = d.name_at.1 + text[d.name_at.1..].find('{')?;
    let mut depth = 0i32;
    for (i, ch) in text[open..].char_indices() {
        match ch {
            '{' => depth += 1,
            '}' => {
                depth -= 1;
                if depth == 0 {
                    let close = open + i + 1;
                    return Some(match text[close..].find('\n') {
                        Some(j) => close + j + 1,
                        None => text.len(),
                    });
                }
            }
            _ => {}
        }
    }
    None
}

/// How `importer` names the module of `target`, or None when it cannot.
fn module_spec(lang: Lang, importer: &str, target: &str) -> Option<String> {
    let rel = target.strip_prefix(lang.root())?;
    let stem = rel.strip_suffix(lang.ext())?;
    match lang {
        Lang::Go => {
            let dir = Path::new(rel).parent()?.to_str()?;
            (!dir.is_empty()).then(|| format!("example.com/fid/{dir}"))
        }
        Lang::Ts => {
            let stem = stem.strip_suffix("/index").unwrap_or(stem);
            let from: Vec<&str> = importer.strip_prefix(lang.root())?.split('/').collect();
            let from = &from[..from.len() - 1];
            let to: Vec<&str> = stem.split('/').collect();
            let common = from.iter().zip(&to).take_while(|(a, b)| a == b).count();
            let ups = from.len() - common;
            let rest = to[common..].join("/");
            if rest.is_empty() {
                return None;
            }
            Some(match ups {
                0 => format!("./{rest}"),
                n => format!("{}{rest}", "../".repeat(n)),
            })
        }
        Lang::Py => {
            let stem = stem.strip_suffix("/__init__").unwrap_or(stem);
            (stem != "__init__").then(|| stem.replace('/', "."))
        }
        Lang::Rust => {
            let stem = stem.strip_suffix("/mod").unwrap_or(stem);
            Some(match stem {
                "lib" | "main" => "crate".to_string(),
                s => format!("crate::{}", s.replace('/', "::")),
            })
        }
        Lang::Java => Some(stem.replace('/', ".")),
    }
}

// ---------------------------------------------------------------------------------------
// the repository and its edits

fn git_out(root: &Path, args: &[&str]) -> Output {
    Command::new("git")
        .arg("-C")
        .arg(root)
        .args(args)
        .output()
        .unwrap()
}

fn git(root: &Path, args: &[&str]) {
    let out = git_out(root, args);
    assert!(
        out.status.success(),
        "git {args:?}: {}",
        String::from_utf8_lossy(&out.stderr)
    );
}

fn backdate(path: &Path) {
    let an_hour_ago = SystemTime::now() - Duration::from_secs(3600);
    fs::File::options()
        .write(true)
        .open(path)
        .unwrap()
        .set_modified(an_hour_ago)
        .unwrap();
}

/// Files under `root` (outside `.git`), as sorted relative paths.
fn walk(root: &Path) -> Vec<String> {
    let mut out: Vec<String> = walkdir::WalkDir::new(root)
        .into_iter()
        .filter_entry(|e| e.file_name() != ".git")
        .filter_map(Result::ok)
        .filter(|e| e.file_type().is_file())
        .map(|e| {
            e.path()
                .strip_prefix(root)
                .unwrap()
                .to_string_lossy()
                .replace('\\', "/")
        })
        .collect();
    out.sort();
    out
}

fn tracked(root: &Path) -> BTreeSet<String> {
    let out = git_out(root, &["ls-files", "-z"]);
    assert!(out.status.success());
    out.stdout
        .split(|b| *b == 0)
        .filter(|p| !p.is_empty())
        .map(|p| String::from_utf8_lossy(p).into_owned())
        .collect()
}

/// What an index of the tree can see of each path: tracked or not, and its bytes.
type Snapshot = BTreeMap<String, (bool, Option<Vec<u8>>)>;

fn snapshot(root: &Path) -> Snapshot {
    let tracked = tracked(root);
    let mut paths: BTreeSet<String> = walk(root).into_iter().collect();
    paths.extend(tracked.iter().cloned());
    paths
        .into_iter()
        .map(|p| {
            let bytes = fs::read(root.join(&p)).ok();
            let t = tracked.contains(&p);
            (p, (t, bytes))
        })
        .collect()
}

fn changed_paths(before: &Snapshot, after: &Snapshot) -> Vec<String> {
    let keys: BTreeSet<&String> = before.keys().chain(after.keys()).collect();
    keys.into_iter()
        .filter(|k| before.get(*k) != after.get(*k))
        .cloned()
        .collect()
}

/// A disposable repository built from the template corpus, with a second branch.
struct World {
    _dir: TempDir,
    root: PathBuf,
    nonce: u32,
    /// (path, its bytes before an edit), newest last: what `revert` restores.
    history: Vec<(String, Option<Vec<u8>>)>,
    branch: &'static str,
    other: &'static str,
}

fn fixture_root() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/fidelity")
}

impl World {
    fn new() -> World {
        let dir = TempDir::new().unwrap();
        let root = dir.path().to_path_buf();
        let src = fixture_root();
        for rel in walk(&src) {
            let to = root.join(&rel);
            fs::create_dir_all(to.parent().unwrap()).unwrap();
            fs::copy(src.join(&rel), &to).unwrap();
            backdate(&to);
        }
        git(&root, &["init", "-q"]);
        git(&root, &["symbolic-ref", "HEAD", "refs/heads/main"]);
        git(&root, &["config", "user.email", "t@t"]);
        git(&root, &["config", "user.name", "t"]);
        git(&root, &["add", "-A"]);
        git(&root, &["commit", "-qm", "corpus"]);
        let w = World {
            _dir: dir,
            root,
            nonce: 0,
            history: Vec::new(),
            branch: "main",
            other: "alt",
        };
        // the other branch differs in a comment, a rename, a deletion and a new file
        git(&w.root, &["checkout", "-q", "-b", "alt"]);
        w.append("go/util/math.go", "\n// alt branch\n");
        let math = w.read("ts/src/util/math.ts").unwrap();
        fs::write(
            w.root.join("ts/src/util/math.ts"),
            math.replace("function sum(", "function sumAlt("),
        )
        .unwrap();
        git(&w.root, &["rm", "-q", "py/app/helpers.py"]);
        fs::write(
            w.root.join("rust/src/util/extra.rs"),
            "use super::math::clamp;\n\npub fn extra(n: i64) -> i64 {\n    clamp(n) + 1\n}\n",
        )
        .unwrap();
        git(&w.root, &["add", "-A"]);
        git(&w.root, &["commit", "-qm", "alt"]);
        git(&w.root, &["checkout", "-q", "main"]);
        for rel in walk(&w.root) {
            backdate(&w.root.join(rel));
        }
        w
    }

    fn read(&self, rel: &str) -> Option<String> {
        fs::read(self.root.join(rel))
            .ok()
            .map(|b| String::from_utf8_lossy(&b).into_owned())
    }

    fn append(&self, rel: &str, tail: &str) {
        let mut s = self.read(rel).unwrap();
        s.push_str(tail);
        fs::write(self.root.join(rel), s).unwrap();
    }

    fn files(&self, lang: Lang) -> Vec<String> {
        walk(&self.root)
            .into_iter()
            .filter(|p| Lang::of(p) == Some(lang))
            .collect()
    }

    fn is_tracked(&self, rel: &str) -> bool {
        git_out(&self.root, &["ls-files", "--error-unmatch", "--", rel])
            .status
            .success()
    }

    fn next_nonce(&mut self) -> u32 {
        self.nonce += 1;
        self.nonce
    }

    /// Write a file and remember its previous bytes; half the writes are backdated, so
    /// both trusted and racy stat keys occur.
    fn put(&mut self, g: &mut Rng, rel: &str, content: &str) {
        let path = self.root.join(rel);
        self.history.push((rel.to_string(), fs::read(&path).ok()));
        fs::create_dir_all(path.parent().unwrap()).unwrap();
        fs::write(&path, content).unwrap();
        if g.next() % 2 == 0 {
            backdate(&path);
        }
    }

    /// Delete a file (half the time through `git rm` when it is tracked).
    fn remove(&mut self, g: &mut Rng, rel: &str) -> &'static str {
        let path = self.root.join(rel);
        self.history.push((rel.to_string(), fs::read(&path).ok()));
        if self.is_tracked(rel) && g.next() % 2 == 0 {
            git(&self.root, &["rm", "-q", "-f", "--", rel]);
            "git rm"
        } else {
            fs::remove_file(&path).unwrap();
            "worktree"
        }
    }

    fn stage(&self, rel: &str) {
        git(&self.root, &["add", "-A", "--", rel]);
    }

    /// Defining files of a language with their definitions.
    fn defs(&self, lang: Lang) -> Vec<Def> {
        self.files(lang)
            .iter()
            .flat_map(|f| defs_in(lang, f, &self.read(f).unwrap_or_default()))
            .collect()
    }
}

/// What one step did.
struct Applied {
    kind: Kind,
    lang: Option<Lang>,
    desc: String,
    /// The path a same-size edit changed (its digest must move).
    same_size: Option<String>,
}

fn pick_lang(g: &mut Rng, among: &[Lang]) -> Lang {
    *g.pick(among)
}

fn edit_trailing_comment(w: &mut World, g: &mut Rng) -> Option<Applied> {
    let lang = pick_lang(g, &LANGS);
    let files = w.files(lang);
    let f = g.pick(&files).clone();
    let n = w.next_nonce();
    let text = w.read(&f)?;
    w.put(g, &f, &format!("{text}{} edit {n}\n", lang.comment()));
    Some(applied(Kind::TrailingComment, lang, f))
}

fn edit_rename(w: &mut World, g: &mut Rng, callers: bool) -> Option<Applied> {
    let lang = pick_lang(g, &LANGS);
    let defs = w.defs(lang);
    if defs.is_empty() {
        return None;
    }
    let d = g.pick(&defs);
    let new = format!("{}R{}", d.name, w.next_nonce());
    let (kind, desc) = if callers {
        let word = Regex::new(&format!(r"\b{}\b", regex::escape(&d.name))).unwrap();
        let mut touched = 0;
        for f in w.files(lang) {
            let text = w.read(&f).unwrap();
            let out = word.replace_all(&text, new.as_str());
            if out != text {
                let out = out.into_owned();
                w.put(g, &f, &out);
                touched += 1;
            }
        }
        (
            Kind::RenameDefAndCallers,
            format!("{} -> {new} in {touched} files", d.name),
        )
    } else {
        let text = w.read(&d.file).unwrap();
        let out = format!("{}{new}{}", &text[..d.name_at.0], &text[d.name_at.1..]);
        let file = d.file.clone();
        w.put(g, &file, &out);
        (Kind::RenameDef, format!("{file}: {} -> {new}", d.name))
    };
    Some(applied(kind, lang, desc))
}

fn edit_delete(w: &mut World, g: &mut Rng) -> Option<Applied> {
    let lang = pick_lang(g, &LANGS);
    let files = w.files(lang);
    if files.len() <= 6 {
        return None;
    }
    let f = g.pick(&files).clone();
    let how = w.remove(g, &f);
    Some(applied(Kind::Delete, lang, format!("{f} ({how})")))
}

/// A target module and a definition in it, for a new import or a new call.
fn import_target(w: &World, g: &mut Rng, lang: Lang, importer: &str) -> Option<(String, Def)> {
    let defs: Vec<Def> = w
        .defs(lang)
        .into_iter()
        .filter(|d| d.file != importer && module_spec(lang, importer, &d.file).is_some())
        .collect();
    if defs.is_empty() {
        return None;
    }
    let i = (g.next() % defs.len() as u64) as usize;
    let d = defs.into_iter().nth(i)?;
    Some((module_spec(lang, importer, &d.file)?, d))
}

fn edit_add(w: &mut World, g: &mut Rng) -> Option<Applied> {
    let lang = pick_lang(g, &LANGS);
    let files = w.files(lang);
    let dirs: BTreeSet<String> = files
        .iter()
        .filter_map(|f| Some(Path::new(f).parent()?.to_str()?.to_string()))
        .collect();
    let dirs: Vec<String> = dirs.into_iter().collect();
    let dir = g.pick(&dirs).clone();
    let n = w.next_nonce();
    let path = match lang {
        Lang::Java => format!("{dir}/Gen{n}.java"),
        _ => format!("{dir}/gen_{n}{}", lang.ext()),
    };
    let (m, callee) = import_target(w, g, lang, &path)?;
    let content = match lang {
        Lang::Go => {
            let pkg = files
                .iter()
                .filter(|f| Path::new(f).parent().and_then(Path::to_str) == Some(&dir))
                .find_map(|f| {
                    let t = w.read(f)?;
                    Some(rx().go_package.captures(&t)?[1].to_string())
                })
                .unwrap_or_else(|| "main".to_string());
            let q = m.rsplit('/').next().unwrap();
            format!(
                "package {pkg}\n\nimport \"{m}\"\n\n// GenFn{n} is generated.\nfunc GenFn{n}() {{\n\t{q}.{}()\n}}\n",
                callee.name
            )
        }
        Lang::Ts => format!(
            "import {{ {c} }} from '{m}';\n\nexport function genFn{n}(): void {{\n  {c}();\n}}\n",
            c = callee.name
        ),
        Lang::Py => format!(
            "from {m} import {c}\n\n\ndef gen_fn_{n}():\n    return {c}()\n",
            c = callee.name
        ),
        Lang::Rust => format!(
            "use {m}::{c};\n\npub fn gen_fn_{n}() {{\n    {c}();\n}}\n",
            c = callee.name
        ),
        Lang::Java => {
            let pkg = dir.strip_prefix(lang.root())?.replace('/', ".");
            let class = m.rsplit('.').next().unwrap();
            format!(
                "package {pkg};\n\nimport {m};\n\npublic class Gen{n} {{\n    public static void genFn{n}() {{\n        {class}.{}();\n    }}\n}}\n",
                callee.name
            )
        }
    };
    w.put(g, &path, &content);
    let staged = g.next() % 4 != 0;
    if staged {
        w.stage(&path);
    }
    Some(applied(
        Kind::Add,
        lang,
        format!(
            "{path} calls {} ({})",
            callee.name,
            if staged { "staged" } else { "untracked" }
        ),
    ))
}

/// Move one definition's block from its file into `target` (Java: into the target
/// class, before its closing brace).
fn move_block(w: &mut World, g: &mut Rng, lang: Lang, d: &Def, target: &str) -> Option<()> {
    let text = w.read(&d.file)?;
    let end = block_end(lang, &text, d)?;
    let block = text[d.line_start..end].to_string();
    let rest = format!("{}{}", &text[..d.line_start], &text[end..]);
    let into = w.read(target)?;
    let out = if lang == Lang::Java {
        let close = into.rfind('}')?;
        let at = into[..close].rfind('\n').map_or(0, |i| i + 1);
        format!("{}\n{block}{}", &into[..at], &into[at..])
    } else {
        let sep = if into.ends_with('\n') { "\n" } else { "\n\n" };
        format!("{into}{sep}{block}")
    };
    let file = d.file.clone();
    w.put(g, &file, &rest);
    w.put(g, target, &out);
    Some(())
}

fn edit_move_function(w: &mut World, g: &mut Rng) -> Option<Applied> {
    let lang = pick_lang(g, &LANGS);
    let movable: Vec<Def> = w
        .defs(lang)
        .into_iter()
        .filter(|d| match lang {
            Lang::Java => d.indent == 4,
            Lang::Go => d.indent == 0 && !d.method,
            _ => d.indent == 0,
        })
        .collect();
    if movable.is_empty() {
        return None;
    }
    let i = (g.next() % movable.len() as u64) as usize;
    let d = &movable[i];
    let targets: Vec<String> = w.files(lang).into_iter().filter(|f| *f != d.file).collect();
    if targets.is_empty() {
        return None;
    }
    let target = g.pick(&targets).clone();
    move_block(w, g, lang, d, &target)?;
    Some(applied(
        Kind::MoveFunction,
        lang,
        format!("{} from {} to {target}", d.name, d.file),
    ))
}

fn edit_go_method_move(w: &mut World, g: &mut Rng) -> Option<Applied> {
    let methods: Vec<Def> = w.defs(Lang::Go).into_iter().filter(|d| d.method).collect();
    if methods.is_empty() {
        return None;
    }
    let i = (g.next() % methods.len() as u64) as usize;
    let d = &methods[i];
    let dir = Path::new(&d.file).parent()?.to_path_buf();
    let siblings: Vec<String> = w
        .files(Lang::Go)
        .into_iter()
        .filter(|f| *f != d.file && Path::new(f).parent() == Some(dir.as_path()))
        .collect();
    if siblings.is_empty() {
        return None;
    }
    let target = g.pick(&siblings).clone();
    move_block(w, g, Lang::Go, d, &target)?;
    Some(applied(
        Kind::GoMethodMove,
        Lang::Go,
        format!("{} from {} to {target}", d.name, d.file),
    ))
}

/// Point one import (or re-export) match at another module of the language.
fn retarget(w: &mut World, g: &mut Rng, lang: Lang, re: &Regex, init_only: bool) -> Option<String> {
    let mut sites: Vec<(String, usize, usize, String)> = Vec::new();
    for f in w.files(lang) {
        if init_only && !f.ends_with("__init__.py") {
            continue;
        }
        let text = w.read(&f).unwrap_or_default();
        for c in re.captures_iter(&text) {
            let m = c.name("m").unwrap();
            sites.push((f.clone(), m.start(), m.end(), m.as_str().to_string()));
        }
    }
    if sites.is_empty() {
        return None;
    }
    let (file, start, end, old) = g.pick(&sites).clone();
    let specs: BTreeSet<String> = w
        .files(lang)
        .iter()
        .filter(|t| **t != file)
        .filter_map(|t| module_spec(lang, &file, t))
        .filter(|s| *s != old)
        .collect();
    let specs: Vec<String> = specs.into_iter().collect();
    if specs.is_empty() {
        return None;
    }
    let new = g.pick(&specs).clone();
    let text = w.read(&file)?;
    let out = format!("{}{new}{}", &text[..start], &text[end..]);
    w.put(g, &file, &out);
    Some(format!("{file}: {old} -> {new}"))
}

fn edit_change_import(w: &mut World, g: &mut Rng) -> Option<Applied> {
    let lang = pick_lang(g, &LANGS);
    let re = &rx().import[lang.idx()];
    let desc = retarget(w, g, lang, re, false)?;
    Some(applied(Kind::ChangeImport, lang, desc))
}

fn edit_reexport_retarget(w: &mut World, g: &mut Rng) -> Option<Applied> {
    let lang = pick_lang(g, &[Lang::Ts, Lang::Py, Lang::Rust]);
    let re = rx().reexport[lang.idx()].as_ref().unwrap();
    let desc = retarget(w, g, lang, re, lang == Lang::Py)?;
    Some(applied(Kind::ReexportRetarget, lang, desc))
}

fn edit_revert(w: &mut World, g: &mut Rng) -> Option<Applied> {
    let (rel, before) = w.history.pop()?;
    let path = w.root.join(&rel);
    let desc = match before {
        Some(bytes) => {
            fs::create_dir_all(path.parent().unwrap()).unwrap();
            fs::write(&path, bytes).unwrap();
            if g.next() % 2 == 0 {
                backdate(&path);
            }
            if !w.is_tracked(&rel) {
                w.stage(&rel);
            }
            format!("{rel} restored")
        }
        None => {
            let _ = fs::remove_file(&path);
            format!("{rel} removed again")
        }
    };
    Some(Applied {
        kind: Kind::Revert,
        lang: Lang::of(&rel),
        desc,
        same_size: None,
    })
}

/// The module file a path shadows or is shadowed by: `foo.py` / `foo/__init__.py`,
/// `foo.rs` / `foo/mod.rs`, `foo.ts` / `foo/index.ts`.
fn shadow_of(lang: Lang, path: &str) -> Option<String> {
    let (file, dir_file) = match lang {
        Lang::Py => (".py", "/__init__.py"),
        Lang::Rust => (".rs", "/mod.rs"),
        Lang::Ts => (".ts", "/index.ts"),
        _ => return None,
    };
    if let Some(stem) = path.strip_suffix(dir_file) {
        return Some(format!("{stem}{file}"));
    }
    let stem = path.strip_suffix(file)?;
    let base = stem.rsplit('/').next()?;
    if matches!(base, "lib" | "main" | "mod" | "index" | "__init__") {
        return None;
    }
    Some(format!("{stem}{dir_file}"))
}

fn edit_shadow_add(w: &mut World, g: &mut Rng) -> Option<Applied> {
    let lang = pick_lang(g, &[Lang::Py, Lang::Rust, Lang::Ts]);
    let pairs: Vec<(String, String)> = w
        .files(lang)
        .into_iter()
        .filter_map(|f| {
            let s = shadow_of(lang, &f)?;
            (!w.root.join(&s).exists()).then_some((f, s))
        })
        .collect();
    if pairs.is_empty() {
        return None;
    }
    let (from, to) = g.pick(&pairs).clone();
    let n = w.next_nonce();
    let text = w.read(&from)?;
    w.put(g, &to, &format!("{text}{} shadow {n}\n", lang.comment()));
    w.stage(&to);
    Some(applied(
        Kind::ShadowAdd,
        lang,
        format!("{to} beside {from}"),
    ))
}

fn edit_java_package_move(w: &mut World, g: &mut Rng) -> Option<Applied> {
    let lang = Lang::Java;
    let files = w.files(lang);
    let f = g.pick(&files).clone();
    let name = Path::new(&f).file_name()?.to_str()?.to_string();
    let from_dir = Path::new(&f).parent()?.to_str()?.to_string();
    let mut dirs: BTreeSet<String> = files
        .iter()
        .filter_map(|p| Some(Path::new(p).parent()?.to_str()?.to_string()))
        .collect();
    let n = w.next_nonce();
    dirs.insert(format!("{}com/fid/moved{n}", lang.root()));
    dirs.remove(&from_dir);
    let dirs: Vec<String> = dirs
        .into_iter()
        .filter(|d| !w.root.join(d).join(&name).exists())
        .collect();
    if dirs.is_empty() {
        return None;
    }
    let to_dir = g.pick(&dirs).clone();
    let to = format!("{to_dir}/{name}");
    let pkg = |d: &str| d.strip_prefix(lang.root()).unwrap().replace('/', ".");
    let class = name.strip_suffix(".java")?;
    let (old_fqn, new_fqn) = (
        format!("{}.{class}", pkg(&from_dir)),
        format!("{}.{class}", pkg(&to_dir)),
    );
    let text = w.read(&f)?;
    let moved = rx()
        .java_package
        .replace(&text, format!("package {};", pkg(&to_dir)).as_str())
        .into_owned();
    w.remove(g, &f);
    w.put(g, &to, &moved);
    w.stage(&to);
    let mut importers = 0;
    if g.next() % 2 == 0 {
        let old_import = format!("import {old_fqn};");
        for p in w.files(lang) {
            let t = w.read(&p).unwrap();
            if t.contains(&old_import) {
                w.put(
                    g,
                    &p,
                    &t.replace(&old_import, &format!("import {new_fqn};")),
                );
                importers += 1;
            }
        }
    }
    Some(applied(
        Kind::JavaPackageMove,
        lang,
        format!("{f} -> {to}, {importers} importers updated"),
    ))
}

fn edit_same_size(w: &mut World, g: &mut Rng) -> Option<Applied> {
    let tracked = tracked(&w.root);
    let files: Vec<String> = walk(&w.root)
        .into_iter()
        .filter(|p| Lang::of(p).is_some() && tracked.contains(p))
        .collect();
    if files.is_empty() {
        return None;
    }
    let f = g.pick(&files).clone();
    let path = w.root.join(&f);
    let mut bytes = fs::read(&path).ok()?;
    let letters: Vec<usize> = bytes
        .iter()
        .enumerate()
        .filter(|(_, b)| b.is_ascii_alphabetic())
        .map(|(i, _)| i)
        .collect();
    if letters.is_empty() {
        return None;
    }
    let at = *g.pick(&letters);
    let mtime = fs::metadata(&path).ok()?.modified().ok()?;
    w.history.push((f.clone(), Some(bytes.clone())));
    bytes[at] ^= 0x20;
    fs::write(&path, &bytes).unwrap();
    fs::File::options()
        .write(true)
        .open(&path)
        .unwrap()
        .set_modified(mtime)
        .unwrap();
    Some(Applied {
        kind: Kind::SameSizeEditRestoreMtime,
        lang: Lang::of(&f),
        desc: format!("{f} byte {at}"),
        same_size: Some(f),
    })
}

fn edit_git_commit(w: &mut World, _: &mut Rng) -> Option<Applied> {
    let n = w.next_nonce();
    git(&w.root, &["add", "-A"]);
    git(
        &w.root,
        &["commit", "-q", "--allow-empty", "-m", &format!("step {n}")],
    );
    Some(Applied {
        kind: Kind::GitCommit,
        lang: None,
        desc: format!("on {}", w.branch),
        same_size: None,
    })
}

fn edit_branch_switch(w: &mut World, _: &mut Rng) -> Option<Applied> {
    let n = w.next_nonce();
    git(&w.root, &["add", "-A"]);
    git(
        &w.root,
        &["commit", "-q", "--allow-empty", "-m", &format!("wip {n}")],
    );
    git(&w.root, &["checkout", "-q", w.other]);
    std::mem::swap(&mut w.branch, &mut w.other);
    Some(Applied {
        kind: Kind::BranchSwitch,
        lang: None,
        desc: format!("{} -> {}", w.other, w.branch),
        same_size: None,
    })
}

fn edit_stage_only(w: &mut World, g: &mut Rng) -> Option<Applied> {
    let out = git_out(
        &w.root,
        &[
            "ls-files",
            "-z",
            "--modified",
            "--others",
            "--deleted",
            "--exclude-standard",
        ],
    );
    let pending: BTreeSet<String> = out
        .stdout
        .split(|b| *b == 0)
        .filter(|p| !p.is_empty())
        .map(|p| String::from_utf8_lossy(p).into_owned())
        .collect();
    let pending: Vec<String> = pending.into_iter().collect();
    let desc = if pending.is_empty() {
        git(&w.root, &["add", "-A"]);
        "nothing pending".to_string()
    } else {
        let p = g.pick(&pending).clone();
        w.stage(&p);
        p
    };
    Some(Applied {
        kind: Kind::StageOnly,
        lang: None,
        desc,
        same_size: None,
    })
}

fn applied(kind: Kind, lang: Lang, desc: String) -> Applied {
    Applied {
        kind,
        lang: Some(lang),
        desc,
        same_size: None,
    }
}

/// Apply a step's edit; an edit the tree cannot take falls back to a trailing comment.
fn apply(w: &mut World, step: &Step) -> Applied {
    let mut g = Rng(step.seed);
    let done = match step.kind {
        Kind::TrailingComment => edit_trailing_comment(w, &mut g),
        Kind::RenameDef => edit_rename(w, &mut g, false),
        Kind::RenameDefAndCallers => edit_rename(w, &mut g, true),
        Kind::Delete => edit_delete(w, &mut g),
        Kind::Add => edit_add(w, &mut g),
        Kind::MoveFunction => edit_move_function(w, &mut g),
        Kind::ChangeImport => edit_change_import(w, &mut g),
        Kind::Revert => edit_revert(w, &mut g),
        Kind::ShadowAdd => edit_shadow_add(w, &mut g),
        Kind::ReexportRetarget => edit_reexport_retarget(w, &mut g),
        Kind::GoMethodMove => edit_go_method_move(w, &mut g),
        Kind::JavaPackageMove => edit_java_package_move(w, &mut g),
        Kind::SameSizeEditRestoreMtime => edit_same_size(w, &mut g),
        Kind::GitCommit => edit_git_commit(w, &mut g),
        Kind::BranchSwitch => edit_branch_switch(w, &mut g),
        Kind::StageOnly => edit_stage_only(w, &mut g),
    };
    match done {
        Some(a) => a,
        None => {
            let mut a = edit_trailing_comment(w, &mut g).unwrap();
            a.desc = format!("({} not applicable) {}", step.kind.name(), a.desc);
            a
        }
    }
}

// ---------------------------------------------------------------------------------------
// the index under test

fn index(root: &Path, args: &[&str]) -> Result<Value, String> {
    let out = Command::new(BIN)
        .arg("index")
        .arg(args[0])
        .arg(root)
        .args(&args[1..])
        .output()
        .unwrap();
    if !out.status.success() {
        return Err(format!(
            "index {args:?} exited {:?}: {}",
            out.status,
            String::from_utf8_lossy(&out.stderr)
        ));
    }
    serde_json::from_slice(&out.stdout).map_err(|e| format!("index {args:?}: {e}"))
}

fn digest(root: &Path, extra: &[&str]) -> Result<String, String> {
    let mut args = vec!["stats", "--digest"];
    args.extend_from_slice(extra);
    let v = index(root, &args)?;
    // an absent digest would compare equal to another absent one
    match v["content_digest"].as_str() {
        Some(d) if !d.is_empty() => Ok(d.to_string()),
        _ => Err(format!(
            "index stats --digest {extra:?} gave no content_digest: {v}"
        )),
    }
}

/// A fresh `--no-cache` build of the tree in a scratch directory: its digest and store.
struct Fresh {
    _dir: TempDir,
    db: PathBuf,
    digest: String,
}

fn fresh(root: &Path) -> Result<Fresh, String> {
    let dir = TempDir::new().unwrap();
    let idx = dir.path().join("idx");
    let idx = idx.to_str().unwrap();
    let rep = index(root, &["build", "--index-dir", idx, "--no-cache"])?;
    let db = PathBuf::from(rep["index_path"].as_str().unwrap_or_default());
    let digest = digest(root, &["--index-dir", idx])?;
    Ok(Fresh {
        _dir: dir,
        db,
        digest,
    })
}

/// Rows of one digest query, rendered the way the digest reads them.
fn rows(conn: &Connection, sql: &str) -> rusqlite::Result<Vec<String>> {
    let mut st = conn.prepare(sql)?;
    let cols = st.column_count();
    let mut out = Vec::new();
    let mut rows = st.query([])?;
    while let Some(r) = rows.next()? {
        let mut line = String::new();
        for i in 0..cols {
            let v: rusqlite::types::Value = r.get(i)?;
            let s = match v {
                rusqlite::types::Value::Null => "NULL".to_string(),
                rusqlite::types::Value::Integer(n) => n.to_string(),
                rusqlite::types::Value::Real(f) => format!("{f:.6}"),
                rusqlite::types::Value::Text(t) => format!("{t:?}"),
                rusqlite::types::Value::Blob(b) => format!("<{} bytes>", b.len()),
            };
            if i > 0 {
                line.push_str(" | ");
            }
            line.push_str(&s);
        }
        out.push(line);
    }
    Ok(out)
}

/// Each digest table's rows: the store's tables, then the FTS5 term statistics.
fn tables(db: &Path) -> rusqlite::Result<Vec<(String, Vec<String>)>> {
    let conn = Connection::open_with_flags(db, OpenFlags::SQLITE_OPEN_READ_ONLY)?;
    let mut out = Vec::new();
    for (name, sql) in DIGEST_TABLES {
        out.push((name.to_string(), rows(&conn, sql)?));
    }
    for table in DIGEST_FTS_TABLES {
        conn.execute_batch(&format!(
            "CREATE VIRTUAL TABLE IF NOT EXISTS temp.vocab USING fts5vocab(main, {table}, col);"
        ))?;
        out.push((
            format!("{table} vocabulary"),
            rows(&conn, DIGEST_VOCAB_QUERY)?,
        ));
        conn.execute_batch("DROP TABLE IF EXISTS temp.vocab;")?;
    }
    Ok(out)
}

fn count(rs: &[String]) -> BTreeMap<&str, i64> {
    let mut m: BTreeMap<&str, i64> = BTreeMap::new();
    for r in rs {
        *m.entry(r.as_str()).or_default() += 1;
    }
    m
}

/// Table by table, the rows only the updated store has and the rows only the rebuild has.
fn table_diff(updated: &Path, rebuilt: &Path) -> String {
    let (a, b) = match (tables(updated), tables(rebuilt)) {
        (Ok(a), Ok(b)) => (a, b),
        (a, b) => return format!("cannot read the stores: {:?} {:?}", a.err(), b.err()),
    };
    let mut out = String::new();
    for ((name, ra), (_, rb)) in a.iter().zip(&b) {
        let (ca, cb) = (count(ra), count(rb));
        let only = |x: &BTreeMap<&str, i64>, y: &BTreeMap<&str, i64>| -> Vec<String> {
            x.iter()
                .filter_map(|(r, n)| {
                    let extra = n - y.get(r).copied().unwrap_or(0);
                    (extra > 0).then(|| format!("{r} (x{extra})"))
                })
                .collect()
        };
        let (ia, ib) = (only(&ca, &cb), only(&cb, &ca));
        let ordered = ra == rb;
        if ia.is_empty() && ib.is_empty() && ordered {
            continue;
        }
        let _ = writeln!(
            out,
            "  table {name}: {} rows only in the update, {} only in the rebuild{}",
            ia.len(),
            ib.len(),
            if ia.is_empty() && ib.is_empty() {
                " (same rows, different order)"
            } else {
                ""
            }
        );
        for r in ia.iter().take(12) {
            let _ = writeln!(out, "    - update:  {r}");
        }
        for r in ib.iter().take(12) {
            let _ = writeln!(out, "    + rebuild: {r}");
        }
    }
    if out.is_empty() {
        out.push_str("  no row differs (meta or term statistics outside the listed tables)\n");
    }
    out
}

// ---------------------------------------------------------------------------------------
// the oracle

struct Failure {
    step: usize,
    kind: Kind,
    mode: Mode,
    detail: String,
}

#[derive(Default)]
struct Outcome {
    failure: Option<Failure>,
    /// Runs per (applied kind, mode).
    exercised: BTreeMap<(Kind, Mode), u32>,
    /// Tolerated mismatches per listed pair.
    known_seen: BTreeMap<(Kind, Mode), u32>,
    log: Vec<String>,
}

/// `XMUSTARD_FIDELITY_SURVEY=1`: tolerate every mismatch like a known failure, so one
/// run lists them all (the run still fails on any that is not listed).
fn survey() -> bool {
    std::env::var_os("XMUSTARD_FIDELITY_SURVEY").is_some_and(|v| v == "1")
}

fn known(kind: Kind, mode: Mode) -> bool {
    KNOWN_FAILURES
        .iter()
        .any(|(k, m)| *k == kind.name() && *m == mode.name())
}

/// Replay `steps` on a fresh corpus, checking the updated index against a rebuild after
/// each one. Stops at the first mismatch that is not a known failure.
fn run(steps: &[Step]) -> Outcome {
    let mut out = Outcome::default();
    let mut w = World::new();
    let root = w.root.clone();
    let fail = |out: &mut Outcome, step, kind, mode, detail: String| {
        out.failure = Some(Failure {
            step,
            kind,
            mode,
            detail,
        });
    };
    let built = index(&root, &["build"]).and_then(|_| Ok((digest(&root, &[])?, fresh(&root)?)));
    let mut last = match built {
        Ok((d, f)) if d == f.digest => d,
        Ok((_, f)) => {
            let db = index(&root, &["stats"]).map(|v| v["index_path"].as_str().map(PathBuf::from));
            let diff = match db {
                Ok(Some(db)) => table_diff(&db, &f.db),
                _ => String::new(),
            };
            fail(
                &mut out,
                0,
                Kind::TrailingComment,
                Mode::Plain,
                format!("the first build differs from a rebuild\n{diff}"),
            );
            return out;
        }
        Err(e) => {
            fail(&mut out, 0, Kind::TrailingComment, Mode::Plain, e);
            return out;
        }
    };
    for (i, step) in steps.iter().enumerate() {
        let before = snapshot(&root);
        let a = apply(&mut w, step);
        let changed = changed_paths(&before, &snapshot(&root));
        let mut args: Vec<String> = vec!["update".into()];
        let top = a.lang.unwrap_or(LANGS[i % LANGS.len()]).top().to_string();
        match step.mode {
            Mode::Exact => {
                args.push("--paths".into());
                args.extend(changed.iter().cloned());
            }
            Mode::Partial => {
                args.push("--paths".into());
                args.extend(changed.iter().cloned());
                args.push(top.clone());
            }
            Mode::Plain => {}
        }
        out.log.push(format!(
            "step {i}: {} [{}] {} ({} changed)",
            a.kind.name(),
            step.mode.name(),
            a.desc,
            changed.len()
        ));
        *out.exercised.entry((a.kind, step.mode)).or_default() += 1;
        let argv: Vec<&str> = args.iter().map(String::as_str).collect();
        let checked = index(&root, &argv).and_then(|rep| {
            let inc = digest(&root, &[])?;
            Ok((rep, inc, fresh(&root)?))
        });
        let (rep, inc, f) = match checked {
            Ok(x) => x,
            Err(e) => {
                fail(&mut out, i, a.kind, step.mode, e);
                return out;
            }
        };
        if step.mode == Mode::Partial && rep["listing"]["scope"] != "tree" {
            fail(
                &mut out,
                i,
                a.kind,
                step.mode,
                format!(
                    "a batch naming the directory {top} was decided from its paths: {}",
                    rep["listing"]
                ),
            );
            return out;
        }
        if inc != f.digest {
            let db = PathBuf::from(rep["index_path"].as_str().unwrap_or_default());
            let diff = table_diff(&db, &f.db);
            if known(a.kind, step.mode) || survey() {
                *out.known_seen.entry((a.kind, step.mode)).or_default() += 1;
                out.log.push(format!(
                    "  MISMATCH{}; rebuilt\n{diff}",
                    if known(a.kind, step.mode) {
                        " (known)"
                    } else {
                        ""
                    }
                ));
                // start the next step equal again
                let rebuilt = index(&root, &["build"]).and_then(|_| digest(&root, &[]));
                match rebuilt {
                    Ok(d) if d == f.digest => last = d,
                    Ok(_) => {
                        fail(
                            &mut out,
                            i,
                            a.kind,
                            step.mode,
                            "a cached full build differs from a --no-cache rebuild".into(),
                        );
                        return out;
                    }
                    Err(e) => {
                        fail(&mut out, i, a.kind, step.mode, e);
                        return out;
                    }
                }
                continue;
            }
            fail(
                &mut out,
                i,
                a.kind,
                step.mode,
                format!(
                    "updated digest {inc} != rebuilt {}\nreport: mode {} reason {} listing {}\n{diff}",
                    f.digest, rep["mode"], rep["reason"], rep["listing"]
                ),
            );
            return out;
        }
        if let Some(path) = &a.same_size
            && inc == last
        {
            fail(
                &mut out,
                i,
                a.kind,
                step.mode,
                format!("a same-size edit of {path} with its mtime restored was not seen"),
            );
            return out;
        }
        last = inc;
    }
    out
}

/// The shortest failing tail of `steps` (replayed on a fresh corpus), then delta
/// debugging over it; within `budget`.
fn shrink(steps: &[Step], budget: Duration) -> (Vec<Step>, usize) {
    let t0 = Instant::now();
    let mut replays = 0;
    let fails = |s: &[Step], replays: &mut usize| {
        *replays += 1;
        run(s).failure.is_some()
    };
    let mut cur: Vec<Step> = steps.to_vec();
    let mut k = 1;
    while k < cur.len() && t0.elapsed() < budget {
        let tail = cur[cur.len() - k..].to_vec();
        if fails(&tail, &mut replays) {
            cur = tail;
            break;
        }
        k *= 2;
    }
    let mut n = 2;
    while cur.len() > 1 && t0.elapsed() < budget {
        let chunk = cur.len().div_ceil(n);
        let mut reduced = false;
        for start in (0..cur.len()).step_by(chunk) {
            if t0.elapsed() >= budget {
                break;
            }
            let mut rest = cur[..start].to_vec();
            rest.extend_from_slice(&cur[(start + chunk).min(cur.len())..]);
            if !rest.is_empty() && fails(&rest, &mut replays) {
                cur = rest;
                n = (n - 1).max(2);
                reduced = true;
                break;
            }
        }
        if !reduced {
            if n >= cur.len() {
                break;
            }
            n = (n * 2).min(cur.len());
        }
    }
    (cur, replays)
}

fn env_num(key: &str) -> Option<u64> {
    let v = std::env::var(key).ok()?;
    let v = v.trim();
    match v.strip_prefix("0x") {
        Some(hex) => u64::from_str_radix(hex, 16).ok(),
        None => v.parse().ok(),
    }
}

/// Run the plan and fail on any mismatch; returns the edit kinds actually applied (an
/// edit the tree cannot take falls back to a trailing comment).
fn check(seed: u64, n: usize) -> BTreeSet<Kind> {
    assert!(
        !KNOWN_FAILURES
            .iter()
            .any(|(k, _)| *k == Kind::SameSizeEditRestoreMtime.name()),
        "a same-size edit is asserted directly and never listed"
    );
    let t0 = Instant::now();
    let steps = plan(seed, n);
    let out = run(&steps);
    let elapsed = t0.elapsed();
    let kinds: BTreeSet<Kind> = out.exercised.keys().map(|(k, _)| *k).collect();
    eprintln!(
        "index_fidelity: seed {seed:#x}, {} steps in {:.1}s, {}/16 edit kinds and {} (kind, mode) pairs exercised, {} known failures seen, KNOWN_FAILURES {:?}",
        out.exercised.values().sum::<u32>(),
        elapsed.as_secs_f64(),
        kinds.len(),
        out.exercised.len(),
        out.known_seen.values().sum::<u32>(),
        KNOWN_FAILURES
    );
    if let Some(f) = &out.failure {
        let budget = Duration::from_secs(env_num("XMUSTARD_FIDELITY_SHRINK_SECS").unwrap_or(180));
        let failing = &steps[..=f.step.min(steps.len().saturating_sub(1))];
        let (shrunk, replays) = if budget.is_zero() {
            (failing.to_vec(), 0)
        } else {
            shrink(failing, budget)
        };
        let again = run(&shrunk);
        let mut msg = format!(
            "index fidelity: incremental update != rebuild at step {} of seed {seed:#x} ({} / {})\n{}\nsteps:\n{}\n",
            f.step,
            f.kind.name(),
            f.mode.name(),
            f.detail,
            out.log.join("\n"),
        );
        let _ = writeln!(
            msg,
            "shrunk to {} steps after {replays} replays (Step {{ kind, mode, seed }}):",
            shrunk.len()
        );
        for s in &shrunk {
            let _ = writeln!(
                msg,
                "  ({}, {}, {:#x})",
                s.kind.name(),
                s.mode.name(),
                s.seed
            );
        }
        let _ = writeln!(msg, "shrunk replay:\n{}", again.log.join("\n"));
        if let Some(g) = again.failure {
            let _ = writeln!(msg, "shrunk failure at step {}:\n{}", g.step, g.detail);
        }
        panic!("{msg}");
    }
    let unlisted: Vec<String> = out
        .known_seen
        .keys()
        .filter(|(k, m)| !known(*k, *m))
        .map(|(k, m)| format!("({}, {})", k.name(), m.name()))
        .collect();
    assert!(
        unlisted.is_empty(),
        "survey: mismatches outside KNOWN_FAILURES: {unlisted:?}\n{}",
        out.log.join("\n")
    );
    for (k, m) in KNOWN_FAILURES {
        let pair = out
            .exercised
            .iter()
            .find(|((kk, mm), _)| kk.name() == *k && mm.name() == *m);
        if let Some(((kind, mode), runs)) = pair {
            let seen = out.known_seen.get(&(*kind, *mode)).copied().unwrap_or(0);
            assert!(
                *runs < MIN_EXERCISED || seen > 0,
                "known failure ({k}, {m}) passed all {runs} runs: remove it from KNOWN_FAILURES"
            );
        }
    }
    kinds
}

#[test]
fn incremental_updates_equal_a_rebuild_over_generated_edits() {
    let applied = check(
        env_num("XMUSTARD_FIDELITY_SEED").unwrap_or(CI_SEED),
        CI_STEPS,
    );
    // the plan names every kind; the corpus must also take every one of them
    let missing: Vec<&str> = KINDS
        .iter()
        .filter(|k| !applied.contains(k))
        .map(|k| k.name())
        .collect();
    assert!(missing.is_empty(), "edit kinds never applied: {missing:?}");
}

#[test]
#[ignore = "long generative run: XMUSTARD_FIDELITY_STEPS (default 1000), XMUSTARD_FIDELITY_SEED"]
fn long_generative_run() {
    let n = env_num("XMUSTARD_FIDELITY_STEPS").map_or(LONG_STEPS, |n| n as usize);
    check(env_num("XMUSTARD_FIDELITY_SEED").unwrap_or(LONG_SEED), n);
}

/// Sequences the shrinker printed for divergences the oracle found, replayed as they
/// were printed (each failed before its fix; the named regressions in `index_build.rs`
/// pin the same bugs by hand):
///
/// - a Go file added to an imported package, with the Go importer fix disabled: seed
///   0x2, step 267, shrunk to 1 step in 1 replay
///   (`a_go_file_added_to_an_imported_package_links_its_importers`);
/// - a Java class moved into a package an importer names through a missing class, on
///   the pre-EVAL-ROT resolver: the CI seed, step 16, shrunk to 2 steps in 4 replays
///   (`a_java_class_moved_into_an_imported_package_links_its_importers`).
const SHRUNK: &[&[(Kind, Mode, u64)]] = &[
    &[(Kind::Add, Mode::Exact, 0x9f89_2e7e_0289_c28d)],
    &[
        (Kind::JavaPackageMove, Mode::Exact, 0xda80_36a8_5b7c_95db),
        (Kind::JavaPackageMove, Mode::Partial, 0x3991_2800_0462_deff),
    ],
];

#[test]
fn shrunk_sequences_replay_equal_to_a_rebuild() {
    for seq in SHRUNK {
        let steps: Vec<Step> = seq
            .iter()
            .map(|&(kind, mode, seed)| Step { kind, mode, seed })
            .collect();
        let out = run(&steps);
        if let Some(f) = out.failure {
            panic!(
                "shrunk sequence {seq:?} diverged at step {} ({} / {}):\n{}\n{}",
                f.step,
                f.kind.name(),
                f.mode.name(),
                f.detail,
                out.log.join("\n")
            );
        }
        // the edits still apply as they did when shrunk, not as a fallback
        let applied: Vec<Kind> = out.exercised.keys().map(|(k, _)| *k).collect();
        assert!(
            seq.iter().all(|(k, ..)| applied.contains(k)),
            "{seq:?} applied {applied:?}"
        );
    }
}

/// The plan covers every edit kind and update mode in its first 40 steps, and replays
/// the same way from the same seed.
#[test]
fn the_ci_plan_covers_every_kind_and_mode() {
    let p = plan(CI_SEED, CI_STEPS);
    let kinds: BTreeSet<Kind> = p.iter().map(|s| s.kind).collect();
    let modes: BTreeSet<Mode> = p.iter().map(|s| s.mode).collect();
    assert_eq!(kinds.len(), KINDS.len());
    assert_eq!(modes.len(), MODES.len());
    let again = plan(CI_SEED, CI_STEPS);
    assert!(
        p.iter()
            .zip(&again)
            .all(|(a, b)| a.kind == b.kind && a.mode == b.mode && a.seed == b.seed)
    );
}

/// The corpus has what the edits need: about a dozen files per language, definitions to
/// rename and move, imports and re-exports to retarget, Go methods with siblings, and
/// module files with a free shadow slot.
#[test]
fn the_corpus_offers_every_edit() {
    let w = World::new();
    for lang in LANGS {
        let files = w.files(lang);
        assert!((12..=13).contains(&files.len()), "{lang:?}: {files:?}");
        assert!(w.defs(lang).len() >= 8, "{lang:?} definitions");
        let imports: usize = files
            .iter()
            .map(|f| {
                rx().import[lang.idx()]
                    .find_iter(&w.read(f).unwrap())
                    .count()
            })
            .sum();
        assert!(imports >= 4, "{lang:?} imports: {imports}");
        if let Some(re) = &rx().reexport[lang.idx()] {
            let n: usize = files
                .iter()
                .map(|f| re.find_iter(&w.read(f).unwrap()).count())
                .sum();
            assert!(n >= 2, "{lang:?} re-exports: {n}");
            assert!(
                files
                    .iter()
                    .any(|f| shadow_of(lang, f).is_some_and(|s| !w.root.join(s).exists())),
                "{lang:?} shadow slot"
            );
        }
        for d in w.defs(lang) {
            let text = w.read(&d.file).unwrap();
            let end = block_end(lang, &text, &d).unwrap_or_else(|| panic!("{}", d.name));
            assert!(text[d.line_start..end].contains(&d.name));
        }
    }
    assert!(w.defs(Lang::Go).iter().any(|d| d.method));
    assert_eq!(
        module_spec(Lang::Ts, "ts/src/app.ts", "ts/src/util/index.ts").as_deref(),
        Some("./util")
    );
    assert_eq!(
        module_spec(Lang::Ts, "ts/src/util/parse.ts", "ts/src/ledger/entry.ts").as_deref(),
        Some("../ledger/entry")
    );
    assert_eq!(
        module_spec(Lang::Py, "py/main.py", "py/app/util/__init__.py").as_deref(),
        Some("app.util")
    );
    assert_eq!(
        module_spec(Lang::Rust, "rust/src/api.rs", "rust/src/util/mod.rs").as_deref(),
        Some("crate::util")
    );
    assert_eq!(
        module_spec(
            Lang::Java,
            "java/src/main/java/com/fid/App.java",
            "java/src/main/java/com/fid/util/Parse.java"
        )
        .as_deref(),
        Some("com.fid.util.Parse")
    );
}
