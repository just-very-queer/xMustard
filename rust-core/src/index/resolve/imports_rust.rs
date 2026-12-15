//! Rust import semantics: `use` paths, `pub use` re-exports and `mod x;` declarations.
//! A path starts at `crate` (the source root of the importing file's crate), `self`,
//! `super`, a workspace crate (found through the `Cargo.toml` files above the indexed
//! Rust files, by its `[lib] name` or else its package name, with `-` read as `_`) or a
//! child module of the current module; anything else is `std` or a dependency. A module
//! is a file (`a/b.rs` or `a/b/mod.rs`; the crate root is `lib.rs`/`main.rs`, or the
//! file `[lib] path` names, whose directory is then the crate's source root); a
//! `#[path = ".."] mod x;` declaration names its file relative to the declaring file's
//! directory. What follows the longest path that is a file names an inline module, a
//! type or an enum variant inside it. A path anchored at `crate` or a workspace crate
//! whose crate root no indexed file holds is in-repo but unplaced (G-PLACE). A library
//! with `[lib] path` never claims the package's other Cargo targets (`src/main.rs`,
//! `src/bin/`, `tests/`, `examples/`, `benches/`, `build.rs`): those keep their own
//! crate roots by layout.
//!
//!
//! A file reached through `#[path]` takes the module path of its mount: the declaring
//! file's module path plus the declared name (`lib/generated/gen_impl.rs` mounted as
//! `gen` by the crate root is `gen`), and the declaring file's crate, so `super::` and
//! `self::` inside it are read from the mount. A file mounted by more than one
//! declaration has no single module path and keeps its layout's. A known limit: a plain
//! `mod x;` inside a mounted file is still looked up by the mount's module path, not
//! beside the file as rustc does, so its items stay unresolved (a stored lower bound,
//! never a wrong edge).
//!
//! Each `super` names the parent of the module before it, read from the file's module.
//! A path written inside an inline `mod name { ... }` (a `mod tests`) reaches this
//! module already spelled from the file's module (`extract::rust_module_path`): a path
//! that leaves every inline module starts at `self` (`super::*` in a file-level `mod
//! tests` is `self::*`), and one that stays inside an inline module names it
//! (`self::x` there is `self::tests::x`, found in the file as the symbol `tests.x`). A
//! qualifier that is the module `self` alone (`self::f()`, or an absorbed `super::f()`)
//! is stored as `extract::RUST_SELF_MODULE`, the file's module wherever it is written,
//! inside an impl or trait too; only `self.f()` is the receiver. A known limit: a bare
//! name inside an inline module is looked up among the file's top-level items before
//! its imports, as before G-PLACE.

use std::collections::{BTreeSet, HashMap};
use std::path::{Path, PathBuf};

use rusqlite::{Connection, Result};

use super::scope::{Bind, Db, FileCtx, Import, Module, Scheme};
use crate::index::extract::RUST_SELF_MODULE;

/// Module lookups cached per run before the cache is cleared.
const CACHE_MAX: usize = 1024;

/// Path roots that need no import binding.
const ROOTS: &[&str] = &["crate", "self", "super"];

/// The crate root files of a crate without `[lib] path`.
const DEFAULT_ROOT_FILES: &[&str] = &["lib.rs", "main.rs"];

pub struct Rust {
    root: PathBuf,
    /// The workspace crates, discovered once.
    crates: Option<Crates>,
    cache: HashMap<(String, String), Module>,
}

/// Paths of a package's Cargo targets other than its library, relative to the
/// manifest's directory: a file, or a directory when it ends in `/`.
const OTHER_TARGETS: &[&str] = &[
    "build.rs",
    "src/main.rs",
    "src/bin/",
    "tests/",
    "examples/",
    "benches/",
];

/// A workspace crate's source directory and the names of its root files in it.
#[derive(Debug, Clone, PartialEq, Eq)]
struct Crate {
    src: String,
    roots: Vec<String>,
    /// The manifest's directory, for a library whose `[lib] path` names its root: its
    /// source directory may then hold the package's other targets.
    lib_of: Option<String>,
}

impl Crate {
    fn default_at(src: &str) -> Crate {
        Crate {
            src: src.to_string(),
            roots: DEFAULT_ROOT_FILES.iter().map(|s| s.to_string()).collect(),
            lib_of: None,
        }
    }

    /// `path` lies in this crate's source directory and belongs to it: not to another
    /// target of a package whose library is placed by `[lib] path`.
    fn holds(&self, path: &str) -> bool {
        if !below(path, &self.src) {
            return false;
        }
        let Some(dir) = &self.lib_of else {
            return true;
        };
        if self.roots.iter().any(|r| join(&self.src, r) == path) {
            return true;
        }
        // relative to the manifest; a file outside its directory is no target of it
        let rel = match dir.is_empty() {
            true => path,
            false => match path
                .strip_prefix(dir.as_str())
                .and_then(|r| r.strip_prefix('/'))
            {
                Some(rel) => rel,
                None => return true,
            },
        };
        !OTHER_TARGETS.iter().any(|t| match t.strip_suffix('/') {
            Some(d) => rel.strip_prefix(d).is_some_and(|r| r.starts_with('/')),
            None => rel == *t,
        })
    }
}

/// `path` is strictly below the directory `dir` ("" is the repository root).
fn below(path: &str, dir: &str) -> bool {
    match dir.is_empty() {
        true => !path.is_empty(),
        false => path.strip_prefix(dir).is_some_and(|r| r.starts_with('/')),
    }
}

#[derive(Debug, Default, Clone)]
struct Crates {
    /// Crate name (with `_` for `-`) → crate.
    by_name: HashMap<String, Crate>,
    /// Source directories of the crates, longest first.
    sources: Vec<Crate>,
    /// `#[path]` mounts: the file a declaration names → the declaring file and the
    /// declared module name, None when several declarations name the file.
    mounts: HashMap<String, Option<(String, String)>>,
}

/// Longest chain of `#[path]` mounts followed to a file's module path.
const MAX_MOUNT_DEPTH: usize = 16;

impl Crates {
    /// The crate a file belongs to: the crate whose source directory holds it (the
    /// longest), else the source root by layout ([`src_root`]).
    fn of(&self, path: &str) -> Crate {
        self.sources
            .iter()
            .find(|c| c.holds(path))
            .cloned()
            .unwrap_or_else(|| Crate::default_at(src_root(path)))
    }

    /// The crate and the module path of a file: through the `#[path]` declarations that
    /// mount it (and its declaring file, up to a file placed by its layout), else by its
    /// own layout.
    fn placed(&self, path: &str) -> (Crate, Vec<String>) {
        let mut names = Vec::new();
        let mut at = path;
        while let Some(Some((decl, name))) = self.mounts.get(at) {
            if names.len() == MAX_MOUNT_DEPTH {
                // a cycle, or a chain too deep to be real: the file's own layout
                names.clear();
                at = path;
                break;
            }
            names.push(name.clone());
            at = decl;
        }
        let krate = self.of(at);
        let mut module = module_of(at, &krate);
        module.extend(names.into_iter().rev());
        (krate, module)
    }
}

/// The files the `#[path]` declarations of the indexed Rust files name, with the
/// declaring file and module name ([`Crates::mounts`]).
fn mounts(conn: &Connection) -> Result<HashMap<String, Option<(String, String)>>> {
    let mut out: HashMap<String, Option<(String, String)>> = HashMap::new();
    let mut st = conn.prepare(
        "SELECT f.path, i.module, i.name FROM imports i JOIN files f ON f.id = i.file_id
         WHERE f.lang = 'rust' AND i.kind = 'mod' AND i.name IS NOT NULL",
    )?;
    let mut rows = st.query([])?;
    while let Some(r) = rows.next()? {
        let (decl, name, rel): (String, String, String) = (r.get(0)?, r.get(1)?, r.get(2)?);
        let Some(target) = mount_target(&decl, &rel) else {
            continue;
        };
        out.entry(target)
            .and_modify(|m| {
                if m.as_ref() != Some(&(decl.clone(), name.clone())) {
                    *m = None;
                }
            })
            .or_insert(Some((decl, name)));
    }
    Ok(out)
}

/// The repository path a `#[path = "rel"]` declaration in the file `decl` names.
pub(crate) fn mount_target(decl: &str, rel: &str) -> Option<String> {
    normalize(decl.rsplit_once('/').map_or("", |(d, _)| d), rel)
}

impl Rust {
    pub fn new(root: &Path) -> Rust {
        Rust {
            root: root.to_path_buf(),
            crates: None,
            cache: HashMap::new(),
        }
    }

    /// `Cargo.toml` files in the directories of indexed Rust files and their ancestors.
    fn discover(&self, conn: &Connection) -> Result<Crates> {
        let mut dirs: BTreeSet<String> = BTreeSet::new();
        let mut st = conn.prepare("SELECT path FROM files WHERE lang = 'rust'")?;
        let mut rows = st.query([])?;
        while let Some(r) = rows.next()? {
            let path: String = r.get(0)?;
            let mut d = path.rsplit_once('/').map_or("", |(d, _)| d).to_string();
            while dirs.insert(d.clone()) {
                match d.rsplit_once('/') {
                    Some((parent, _)) => d = parent.to_string(),
                    None if !d.is_empty() => d = String::new(),
                    None => break,
                }
            }
        }
        let mut out = Crates::default();
        for dir in &dirs {
            let rel = join(dir, "Cargo.toml");
            let Ok(text) = crate::symbolgraph::read_repo_file_beneath(&self.root, &rel) else {
                continue;
            };
            let Some(m) = manifest(&text) else {
                continue;
            };
            let krate = match m.lib_path.as_deref().and_then(|p| normalize(dir, p)) {
                Some(p) => {
                    let (src, file) = p.rsplit_once('/').unwrap_or(("", &p));
                    Crate {
                        src: src.to_string(),
                        roots: vec![file.to_string()],
                        lib_of: Some(dir.clone()),
                    }
                }
                None => Crate::default_at(&join(dir, "src")),
            };
            let name = m.lib_name.unwrap_or(m.package).replace('-', "_");
            out.by_name.entry(name).or_insert_with(|| krate.clone());
            if !out.sources.contains(&krate) {
                out.sources.push(krate);
            }
        }
        out.sources.sort_by(|a, b| {
            b.src
                .len()
                .cmp(&a.src.len())
                .then_with(|| a.src.cmp(&b.src))
        });
        out.mounts = mounts(conn)?;
        Ok(out)
    }
}

impl Scheme for Rust {
    fn module(&mut self, db: &Db<'_>, from: &FileCtx, path: &str) -> Result<Module> {
        let key = (from.path.clone(), path.to_string());
        if let Some(m) = self.cache.get(&key) {
            return Ok(m.clone());
        }
        if self.cache.len() >= CACHE_MAX {
            self.cache.clear();
        }
        if self.crates.is_none() {
            self.crates = Some(self.discover(db.conn)?);
        }
        let crates = self.crates.as_ref().expect("discovered above");
        let m = locate(db, from, path, crates)?;
        self.cache.insert(key, m.clone());
        Ok(m)
    }
    fn binding(&self, imports: &[Import], local: &str) -> Option<Bind> {
        if ROOTS.contains(&local) {
            return Some(Bind::Module(local.to_string()));
        }
        if local == RUST_SELF_MODULE {
            return Some(Bind::Module("self".to_string()));
        }
        imports.iter().find_map(|imp| {
            let name = imp.name.as_deref();
            let (bound, bind) = match (imp.kind.as_str(), name, imp.alias.as_deref()) {
                ("mod", _, _) => (imp.module.as_str(), Bind::Module(imp.module.clone())),
                ("use" | "reexport", Some("self"), alias) => (
                    alias.unwrap_or_else(|| imp.module.rsplit("::").next().unwrap_or("")),
                    Bind::Module(imp.module.clone()),
                ),
                ("use" | "reexport", Some(n), alias) if n != "*" => (
                    alias.unwrap_or(n),
                    Bind::Item {
                        module: imp.module.clone(),
                        name: n.to_string(),
                    },
                ),
                _ => return None,
            };
            (bound == local).then_some(bind)
        })
    }

    fn is_wildcard(&self, imp: &Import) -> bool {
        matches!(imp.kind.as_str(), "use" | "reexport") && imp.name.as_deref() == Some("*")
    }

    fn reexports(&self, imp: &Import) -> bool {
        imp.kind == "reexport"
    }

    fn join(&self, base: &str, name: &str) -> String {
        let name = name.replace('.', "::");
        match (base.is_empty(), name.is_empty()) {
            (_, true) => base.to_string(),
            (true, false) => name,
            (false, false) => format!("{base}::{name}"),
        }
    }
}

/// What a Cargo manifest says about its library target.
#[derive(Debug, PartialEq, Eq)]
struct Manifest {
    package: String,
    lib_name: Option<String>,
    lib_path: Option<String>,
}

/// The `[package]` name and the `[lib]` name and path of a Cargo manifest; None without
/// a package (a virtual workspace manifest).
fn manifest(text: &str) -> Option<Manifest> {
    let mut table = "";
    let (mut package, mut lib_name, mut lib_path) = (None, None, None);
    for line in text.lines().map(str::trim) {
        if line.starts_with('[') {
            table = line;
            continue;
        }
        let Some((key, value)) = line.split_once('=') else {
            continue;
        };
        let value = || {
            let v = value.trim();
            let v = v.split_once('#').map_or(v, |(v, _)| v).trim();
            v.trim_matches('"').trim_matches('\'').to_string()
        };
        match (table, key.trim()) {
            ("[package]", "name") if package.is_none() => package = Some(value()),
            ("[lib]", "name") => lib_name = Some(value()),
            ("[lib]", "path") => lib_path = Some(value()),
            _ => {}
        }
    }
    Some(Manifest {
        package: package?,
        lib_name,
        lib_path,
    })
}

/// What [`Rust::discover`] reads from a Cargo manifest, as one comparable string (the
/// manifest digest, [`super::manifests`]).
pub(crate) fn manifest_key(text: &str) -> String {
    format!("{:?}", manifest(text))
}

/// The `name` of a Cargo manifest's `[package]` table.
#[cfg(test)]
fn package_name(text: &str) -> Option<String> {
    manifest(text).map(|m| m.package)
}

fn join(dir: &str, rel: &str) -> String {
    match dir.is_empty() {
        true => rel.to_string(),
        false => format!("{dir}/{rel}"),
    }
}

/// `rel` (a manifest's or a `#[path]`'s path, relative to the directory `dir`) as a
/// repository path; None when it is absolute or leaves the repository.
fn normalize(dir: &str, rel: &str) -> Option<String> {
    if rel.starts_with('/') || rel.contains('\\') {
        return None;
    }
    let mut parts: Vec<&str> = dir.split('/').filter(|s| !s.is_empty()).collect();
    for c in rel.split('/') {
        match c {
            "" | "." => {}
            ".." => {
                parts.pop()?;
            }
            c => parts.push(c),
        }
    }
    (!parts.is_empty()).then(|| parts.join("/"))
}

/// The source directory of the crate `path` belongs to by layout: up to its first `src`
/// directory, else its own directory (tests, examples and build scripts are crates of
/// their own).
pub fn src_root(path: &str) -> &str {
    let dir = path.rsplit_once('/').map_or("", |(d, _)| d);
    match path
        .match_indices("src/")
        .find(|(i, _)| *i == 0 || path.as_bytes()[i - 1] == b'/')
    {
        Some((i, _)) => path[..i + 3].trim_end_matches('/'),
        None => dir,
    }
}

/// The module path of a file below its crate's source directory (`a/b.rs`, `a/b/mod.rs`
/// → `a::b`; a crate root file → the root).
fn module_of(path: &str, krate: &Crate) -> Vec<String> {
    let rel = path
        .strip_prefix(krate.src.as_str())
        .unwrap_or(path)
        .trim_start_matches('/');
    let stem = rel.strip_suffix(".rs").unwrap_or(rel);
    let mut segs: Vec<String> = stem.split('/').map(str::to_string).collect();
    if matches!(segs.last().map(String::as_str), Some("mod")) {
        segs.pop();
    }
    if segs.len() == 1 && krate.roots.iter().any(|r| *r == format!("{}.rs", segs[0])) {
        segs.clear();
    }
    segs
}

/// Follow `#[path]` module declarations from the file `fid` at `path` through the
/// leading segments of `rest`: the file reached and how many segments it consumed.
fn follow_paths(db: &Db<'_>, mut fid: i64, path: &str, rest: &[String]) -> Result<(i64, usize)> {
    let mut path = path.to_string();
    let mut used = 0;
    while let Some(seg) = rest.get(used) {
        let Some(rel) = db.mod_path(fid, seg)? else {
            break;
        };
        let Some(target) = mount_target(&path, &rel) else {
            break;
        };
        let Some(id) = db.file_at(&target)? else {
            break;
        };
        (fid, path, used) = (id, target, used + 1);
    }
    Ok((fid, used))
}

/// How a path is anchored.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Anchor {
    /// A child module of the current module.
    None,
    /// `self` or `super`.
    Relative,
    /// `crate` or a workspace crate's name.
    Crate,
}

fn locate(db: &Db<'_>, from: &FileCtx, path: &str, crates: &Crates) -> Result<Module> {
    let mut segs = path.split("::").filter(|s| !s.is_empty()).peekable();
    let (mut krate, mut module) = crates.placed(&from.path);
    // a path is anchored at a root or a workspace crate; else it names a child module
    // `crate`, `self` and `super` stay in the importing file's own crate: for a crate
    // root file (a `main.rs` beside a `lib.rs`) that is the file itself, never another
    // root of the package; a crate name names the library
    let mut own_crate = true;
    let anchor = match segs.peek().copied() {
        Some("crate") => {
            module.clear();
            Anchor::Crate
        }
        Some("self" | "super") => Anchor::Relative,
        Some(name) if crates.by_name.contains_key(name) => {
            krate = crates.by_name[name].clone();
            module.clear();
            own_crate = false;
            Anchor::Crate
        }
        _ => Anchor::None,
    };
    // `crate`, `self` and a crate name are consumed here; each `super` (the first one
    // too) names the parent of the module before it
    if anchor != Anchor::None && segs.peek() != Some(&"super") {
        segs.next();
    }
    while segs.next_if_eq(&"super").is_some() {
        module.pop();
    }
    let start = module.len();
    module.extend(segs.map(str::to_string));
    // the longest path that is a file; a child module needs at least its own segment
    let floor = start + usize::from(anchor == Anchor::None);
    for k in (floor..=module.len()).rev() {
        let at = |leaf: &str| {
            [krate.src.as_str(), &module[..k].join("/"), leaf]
                .into_iter()
                .filter(|s| !s.is_empty())
                .collect::<Vec<_>>()
                .join("/")
        };
        let files: Vec<String> = match k {
            0 => {
                let mut roots: Vec<String> = krate.roots.iter().map(|r| at(r)).collect();
                if own_crate && let Some(i) = roots.iter().position(|f| *f == from.path) {
                    let own = roots.remove(i);
                    roots.insert(0, own);
                }
                roots
            }
            _ => vec![at("").to_string() + ".rs", at("mod.rs")],
        };
        for f in files {
            if let Some(id) = db.file_at(&f)? {
                let (id, used) = follow_paths(db, id, &f, &module[k..])?;
                return Ok(Module::Files(vec![id], module[k + used..].join(".")));
            }
        }
    }
    // a child module the importing file declares with `#[path]`
    if anchor == Anchor::None {
        let (id, used) = follow_paths(db, from.id, &from.path, &module[start..])?;
        if used > 0 {
            return Ok(Module::Files(vec![id], module[start + used..].join(".")));
        }
    }
    Ok(match anchor {
        Anchor::Crate => Module::Unplaced,
        Anchor::Relative => Module::Missing,
        Anchor::None => Module::External,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn imp(kind: &str, module: &str, name: Option<&str>, alias: Option<&str>) -> Import {
        Import {
            kind: kind.into(),
            reason: "import",
            module: module.into(),
            name: name.map(Into::into),
            alias: alias.map(Into::into),
            target_key: None,
            resolved: None,
        }
    }

    #[test]
    fn module_paths_and_roots() {
        assert_eq!(src_root("rust-core/src/index/mod.rs"), "rust-core/src");
        assert_eq!(src_root("src/lib.rs"), "src");
        assert_eq!(src_root("tests/x.rs"), "tests");
        let src = Crate::default_at("src");
        assert_eq!(module_of("src/a/b.rs", &src), ["a", "b"]);
        assert_eq!(module_of("src/a/b/mod.rs", &src), ["a", "b"]);
        assert!(module_of("src/lib.rs", &src).is_empty());
        assert_eq!(
            package_name("[package]\nname = \"my-crate\"\nversion = \"1\"\n").as_deref(),
            Some("my-crate")
        );
        assert_eq!(package_name("[dependencies]\nname = \"x\"\n"), None);
        let m = manifest(
            "[package]\nname = \"my-core\"\n\n[lib]\nname = \"core_lib\" # renamed\npath = \"lib/entry.rs\"\n",
        )
        .unwrap();
        assert_eq!(m.lib_name.as_deref(), Some("core_lib"));
        assert_eq!(m.lib_path.as_deref(), Some("lib/entry.rs"));
        assert_eq!(manifest("[workspace]\nmembers = [\"a\"]\n"), None);
        let custom = Crate {
            src: "crates/core/lib".into(),
            roots: vec!["entry.rs".into()],
            lib_of: Some("crates/core".into()),
        };
        assert!(module_of("crates/core/lib/entry.rs", &custom).is_empty());
        assert_eq!(module_of("crates/core/lib/a/b.rs", &custom), ["a", "b"]);
        let crates = Crates {
            by_name: HashMap::new(),
            sources: vec![custom.clone(), Crate::default_at("crates/core/src")],
            mounts: HashMap::new(),
        };
        assert_eq!(crates.of("crates/core/lib/a/b.rs"), custom);
        assert_eq!(crates.of("crates/other/src/x.rs").src, "crates/other/src");
        // `[lib] path = "src/lib.rs"`: `src/main.rs` keeps its own crate root
        let lib_in_src = Crate {
            src: "x/src".into(),
            roots: vec!["lib.rs".into()],
            lib_of: Some("x".into()),
        };
        assert!(lib_in_src.holds("x/src/lib.rs") && lib_in_src.holds("x/src/util.rs"));
        assert!(!lib_in_src.holds("x/src/main.rs") && !lib_in_src.holds("x/src/bin/t.rs"));
        let crates = Crates {
            by_name: HashMap::new(),
            sources: vec![lib_in_src.clone()],
            mounts: HashMap::new(),
        };
        let main = crates.of("x/src/main.rs");
        assert!(module_of("x/src/main.rs", &main).is_empty(), "{main:?}");
        assert_eq!(crates.of("x/src/util.rs"), lib_in_src);
        // `path = "lib.rs"` beside the manifest: tests, examples and build scripts are
        // targets of their own
        let at_manifest = Crate {
            src: "y".into(),
            roots: vec!["lib.rs".into()],
            lib_of: Some("y".into()),
        };
        assert!(at_manifest.holds("y/lib.rs") && at_manifest.holds("y/inner/m.rs"));
        for other in [
            "y/tests/t.rs",
            "y/examples/e.rs",
            "y/benches/b.rs",
            "y/build.rs",
        ] {
            assert!(!at_manifest.holds(other), "{other}");
        }
        // a crate at the repository root
        let root = Crate {
            src: String::new(),
            roots: vec!["lib.rs".into()],
            lib_of: Some(String::new()),
        };
        assert!(root.holds("lib.rs") && root.holds("m.rs") && !root.holds("tests/t.rs"));
        assert_eq!(
            normalize("src", "gen/../out/x.rs").as_deref(),
            Some("src/out/x.rs")
        );
        assert_eq!(normalize("", "../x.rs"), None);
    }

    #[test]
    fn mounted_files_take_the_module_path_of_their_mount() {
        let lib = Crate {
            src: "c/lib".into(),
            roots: vec!["entry.rs".into()],
            lib_of: Some("c".into()),
        };
        let mount = |decl: &str, name: &str| Some((decl.to_string(), name.to_string()));
        let crates = Crates {
            by_name: HashMap::new(),
            sources: vec![lib.clone()],
            mounts: HashMap::from([
                (
                    "c/lib/generated/gen_impl.rs".into(),
                    mount("c/lib/entry.rs", "gen"),
                ),
                (
                    "c/lib/generated/inner.rs".into(),
                    mount("c/lib/generated/gen_impl.rs", "inner"),
                ),
                ("c/lib/twice.rs".into(), None),
                ("c/lib/a.rs".into(), mount("c/lib/b.rs", "a")),
                ("c/lib/b.rs".into(), mount("c/lib/a.rs", "b")),
            ]),
        };
        assert_eq!(
            crates.placed("c/lib/generated/gen_impl.rs"),
            (lib.clone(), vec!["gen".to_string()])
        );
        assert_eq!(
            crates.placed("c/lib/generated/inner.rs").1,
            ["gen", "inner"]
        );
        // mounted twice: its layout
        assert_eq!(crates.placed("c/lib/twice.rs").1, ["twice"]);
        // a cycle: its layout
        assert_eq!(crates.placed("c/lib/a.rs").1, ["a"]);
        assert_eq!(crates.placed("c/lib/other.rs").1, ["other"]);
        // a mount outside the crate's source directory belongs to the declaring crate
        let out = Crates {
            mounts: HashMap::from([("c/gen/x.rs".into(), mount("c/lib/entry.rs", "x"))]),
            ..crates
        };
        assert_eq!(out.placed("c/gen/x.rs"), (lib, vec!["x".to_string()]));
        assert_eq!(
            mount_target("c/lib/entry.rs", "../gen/x.rs").as_deref(),
            Some("c/gen/x.rs")
        );
    }

    #[test]
    fn use_forms_bind_names() {
        let imports = [
            imp("use", "crate::a", Some("Item"), Some("I")),
            imp("use", "crate::b", Some("self"), None),
            imp("use", "crate::c", Some("*"), None),
            imp("mod", "child", None, None),
        ];
        let r = Rust::new(Path::new("."));
        assert_eq!(
            r.binding(&imports, "I"),
            Some(Bind::Item {
                module: "crate::a".into(),
                name: "Item".into()
            })
        );
        assert_eq!(
            r.binding(&imports, "b"),
            Some(Bind::Module("crate::b".into()))
        );
        assert_eq!(
            r.binding(&imports, "child"),
            Some(Bind::Module("child".into()))
        );
        assert_eq!(
            r.binding(&imports, "crate"),
            Some(Bind::Module("crate".into()))
        );
        assert_eq!(r.binding(&imports, "c"), None);
        assert!(r.is_wildcard(&imports[2]));
        assert_eq!(r.join("crate::a", "b.C"), "crate::a::b::C");
    }
}
