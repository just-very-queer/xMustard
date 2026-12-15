//! Python import semantics: `import a.b` binds `a` (`import a.b as x` binds `x` to
//! `a.b`), `from m import n as x` binds `x` to the item `n` of `m` (or to the submodule
//! `m.n`), a leading dot names a package relative to the importing file, and a
//! directory of modules without `__init__.py` is a namespace package.
//!
//! An absolute module path is placed through its first segment (G-PLACE). The package
//! roots of a run are the roots that held before G-PLACE (the repository root and `src`,
//! each holding its module files and its directories of Python code), the parents of the
//! top-level packages (a directory with `__init__.py` whose parent has none) and the
//! roots the manifests declare (`pyproject.toml`: setuptools `packages.find where` and
//! `package-dir`, poetry `packages`, hatch wheel `packages`; `setup.cfg`: `package_dir`
//! and `packages.find where`). A root places an import only when it is one of the old
//! roots, a declared root, or holds the importing file: a package found only by its
//! `__init__.py` outside the importer's root (a test fixture, a vendored copy of a
//! dependency, even under a directory the two share) never captures the imports of
//! other code. A root that a manifest in a sample directory declares (a test tree,
//! fixture, example or vendored project with its own `pyproject.toml`: a path component
//! such as `tests`, `fixtures`, `examples` or `vendor`) places imports only for the
//! files beneath that manifest. A segment under one such root is placed there; under
//! several, at the root nearest the importing file (the longest common directory
//! prefix; the repository root, then `src`, wins a tie, and a script's own directory
//! comes first), and with no single nearest root (two declared roots equally far) the
//! binding is ambiguous, never external. A path whose first segment no root places is
//! looked up under the repository root, `src` and (for a script, not a package member)
//! the importing file's ancestor directories. In both searches, as on the
//! interpreter's path, a module file or a regular package beats a namespace portion (a
//! directory without `__init__.py`) on an earlier one: a test tree mirroring
//! `src/myproj` as a bare `tests/myproj/` never captures `myproj`. What is found nowhere
//! is ambiguous when two or more package roots outside sample directories hold its first
//! segment (two `app` packages, neither on the importer's path), and in-repo but
//! unplaced (`unplaced_module`) when one does: a package of the repository that is not
//! on the importer's path is no proof that the path lies outside. Else it is external,
//! unless its first segment names a directory of Python code directly under a root
//! that places it: then it is unplaced too. So a namespace package (no
//! `__init__.py`) is placed where a manifest declares its root and, as before G-PLACE, at
//! the repository root, `src` and a script's own directories (the interpreter's path);
//! under any other root it is unplaced. Placing it at the old roots departs from the
//! plan's "only where a manifest declares it" on purpose: the resolver placed those
//! before G-PLACE, and the repository root is on the interpreter's path.
//!
//! A standard-library name (`json`, `http`, `types`) is a top-level package or an
//! unplaced directory only at the repository root or `src`, the roots that held before
//! G-PLACE: a package of that name deeper in the tree (a fixture, a vendored copy) never
//! captures the standard-library imports of the rest of the repository.
//!
//! Placement by a per-run index of first segments, which keeps a segment held by
//! several roots apart instead of picking one, follows the suffix-indexed placement of
//! code-review-graph (MIT), and the nearest-root rule the nearest-marker walk of
//! grok-cli (MIT); both as ideas only (NOTICE), no code is copied.

use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::path::{Path, PathBuf};

use rusqlite::{Connection, Result};

use super::scope::{Bind, Db, FileCtx, Import, Module, Scheme};

/// Module lookups cached per run before the cache is cleared.
const CACHE_MAX: usize = 1024;
/// Python manifests read per directory.
const MANIFESTS: [&str; 2] = ["pyproject.toml", "setup.cfg"];

/// Directory names that hold sample projects rather than the repository's own code:
/// test trees, fixtures, examples and vendored copies (compared lowercased, as whole
/// path components, so `packages/test_utils` is no sample directory).
const SAMPLE_DIRS: &[&str] = &[
    "__fixtures__",
    "__tests__",
    "example",
    "examples",
    "fixture",
    "fixtures",
    "sample",
    "samples",
    "test",
    "test_data",
    "testdata",
    "tests",
    "third_party",
    "vendor",
    "vendored",
];

/// `dir` lies in a sample directory ([`SAMPLE_DIRS`]): a manifest there declares a
/// project of its own (a fixture, an example, a vendored copy), not one of the
/// repository's packages, and a package root there is no candidate for code outside it.
fn in_sample_dir(dir: &str) -> bool {
    dir.split('/')
        .any(|c| SAMPLE_DIRS.contains(&c.to_ascii_lowercase().as_str()))
}

/// The roots that held before G-PLACE, in the order they were tried: the repository root
/// and `src`. They hold their module files and directories of Python code, place an
/// import from anywhere, win a tie for the nearest root, and are the only roots a
/// standard-library name may be placed at.
pub(crate) const OLD_ROOTS: [&str; 2] = ["", "src"];

/// Top-level module names of the Python standard library (CPython's
/// `sys.stdlib_module_names` without private names, plus modules removed since 3.11),
/// sorted for a binary search.
#[rustfmt::skip]
const STDLIB: &[&str] = &[
    "abc", "aifc", "annotationlib", "antigravity", "argparse", "array", "ast", "asynchat",
    "asyncio", "asyncore", "atexit", "audioop", "base64", "bdb", "binascii", "bisect",
    "builtins", "bz2", "cProfile", "calendar", "cgi", "cgitb", "chunk", "cmath", "cmd",
    "code", "codecs", "codeop", "collections", "colorsys", "compileall", "compression",
    "concurrent", "configparser", "contextlib", "contextvars", "copy", "copyreg", "crypt",
    "csv", "ctypes", "curses", "dataclasses", "datetime", "dbm", "decimal", "difflib",
    "dis", "distutils", "doctest", "email", "encodings", "ensurepip", "enum", "errno",
    "faulthandler", "fcntl", "filecmp", "fileinput", "fnmatch", "fractions", "ftplib",
    "functools", "gc", "genericpath", "getopt", "getpass", "gettext", "glob", "graphlib",
    "grp", "gzip", "hashlib", "heapq", "hmac", "html", "http", "idlelib", "imaplib",
    "imghdr", "imp", "importlib", "inspect", "io", "ipaddress", "itertools", "json",
    "keyword", "lib2to3", "linecache", "locale", "logging", "lzma", "mailbox", "mailcap",
    "marshal", "math", "mimetypes", "mmap", "modulefinder", "msilib", "msvcrt",
    "multiprocessing", "netrc", "nis", "nntplib", "nt", "ntpath", "nturl2path", "numbers",
    "opcode", "operator", "optparse", "os", "ossaudiodev", "pathlib", "pdb", "pickle",
    "pickletools", "pipes", "pkgutil", "platform", "plistlib", "poplib", "posix",
    "posixpath", "pprint", "profile", "pstats", "pty", "pwd", "py_compile", "pyclbr",
    "pydoc", "pydoc_data", "pyexpat", "queue", "quopri", "random", "re", "readline",
    "reprlib", "resource", "rlcompleter", "runpy", "sched", "secrets", "select",
    "selectors", "shelve", "shlex", "shutil", "signal", "site", "smtpd", "smtplib",
    "sndhdr", "socket", "socketserver", "spwd", "sqlite3", "sre_compile", "sre_constants",
    "sre_parse", "ssl", "stat", "statistics", "string", "stringprep", "struct",
    "subprocess", "sunau", "symtable", "sys", "sysconfig", "syslog", "tabnanny", "tarfile",
    "telnetlib", "tempfile", "termios", "textwrap", "this", "threading", "time", "timeit",
    "tkinter", "token", "tokenize", "tomllib", "trace", "traceback", "tracemalloc", "tty",
    "turtle", "turtledemo", "types", "typing", "unicodedata", "unittest", "urllib", "uu",
    "uuid", "venv", "warnings", "wave", "weakref", "webbrowser", "winreg", "winsound",
    "wsgiref", "xdrlib", "xml", "xmlrpc", "zipapp", "zipfile", "zipimport", "zlib",
    "zoneinfo",
];

/// `seg` may be placed at `root`: anything but a standard-library name, which only at
/// the repository root or `src`.
fn placeable(seg: &str, root: &str) -> bool {
    OLD_ROOTS.contains(&root) || STDLIB.binary_search(&seg).is_err()
}

pub struct Python {
    root: PathBuf,
    /// The run's package roots, computed on first use.
    places: Option<Places>,
    /// (importing directory, module path) → module.
    cache: HashMap<(String, String), Module>,
}

impl Python {
    pub fn new(root: &Path) -> Python {
        Python {
            root: root.to_path_buf(),
            places: None,
            cache: HashMap::new(),
        }
    }
}

impl Scheme for Python {
    fn module(&mut self, db: &Db<'_>, from: &FileCtx, path: &str) -> Result<Module> {
        let key = (from.dir().to_string(), path.to_string());
        if let Some(m) = self.cache.get(&key) {
            return Ok(m.clone());
        }
        if self.cache.len() >= CACHE_MAX {
            self.cache.clear();
        }
        if self.places.is_none() {
            self.places = Some(Places::load(db.conn, &self.root)?);
        }
        let places = self.places.as_ref().expect("loaded above");
        let m = locate(db, from, path, places)?;
        self.cache.insert(key, m.clone());
        Ok(m)
    }

    fn binding(&self, imports: &[Import], local: &str) -> Option<Bind> {
        // a later import rebinds the name
        imports.iter().rev().find_map(|imp| {
            let (bound, bind) = match (imp.kind.as_str(), imp.name.as_deref(), imp.alias.as_deref())
            {
                ("import", None, Some(alias)) => (alias, Bind::Module(imp.module.clone())),
                ("import", None, None) => {
                    let root = imp.module.split('.').next()?;
                    (root, Bind::Module(root.to_string()))
                }
                ("import", Some(name), alias) => (
                    alias.unwrap_or(name),
                    Bind::Item {
                        module: imp.module.clone(),
                        name: name.to_string(),
                    },
                ),
                _ => return None,
            };
            (bound == local).then_some(bind)
        })
    }

    fn is_wildcard(&self, imp: &Import) -> bool {
        imp.kind == "wildcard"
    }

    fn reexports(&self, _imp: &Import) -> bool {
        true
    }

    fn join(&self, base: &str, name: &str) -> String {
        match (base.ends_with('.') || base.is_empty(), name.is_empty()) {
            (_, true) => base.to_string(),
            (true, false) => format!("{base}{name}"),
            (false, false) => format!("{base}.{name}"),
        }
    }
}

/// Where the repository's top-level Python packages live: computed once per run from
/// the indexed paths and the manifests above them.
#[derive(Debug, Default, PartialEq, Eq)]
pub struct Places {
    /// First module segment → the roots that hold it: as a module file or a directory of
    /// Python code directly under an old root, as a top-level package, or as an entry of
    /// a root a manifest declares.
    tops: BTreeMap<String, Vec<String>>,
    /// First segments naming a directory of Python code directly under a root that is no
    /// top-level package (a namespace package no manifest declares, a scripts folder),
    /// with those roots: an absolute path through one is in-repo, but unplaced when no
    /// file holds it.
    dirs: BTreeMap<String, Vec<String>>,
    /// The roots a manifest declares, with the directories whose importers they reach:
    /// the repository root (everywhere) for most manifests, and only the manifest's own
    /// directory for a manifest in a sample directory (a fixture, an example, a vendored
    /// project: [`in_sample_dir`]).
    declared: BTreeMap<String, BTreeSet<String>>,
}

impl Places {
    /// The places of the Python files indexed in `conn`, with the manifests read from
    /// beneath `root`.
    pub fn load(conn: &Connection, root: &Path) -> Result<Places> {
        // directories holding Python files, and those that are packages
        let mut py_dirs: BTreeSet<String> = BTreeSet::new();
        let mut init_dirs: HashSet<String> = HashSet::new();
        // module files directly under the old roots: (root, stem)
        let mut old_modules: Vec<(&'static str, String)> = Vec::new();
        {
            let mut st = conn.prepare("SELECT path FROM files WHERE lang = 'python'")?;
            let mut rows = st.query([])?;
            while let Some(r) = rows.next()? {
                let path: String = r.get(0)?;
                let (dir, file) = split(&path);
                if file == "__init__.py" {
                    init_dirs.insert(dir.to_string());
                } else if let (Some(stem), Some(root)) = (
                    file.strip_suffix(".py"),
                    OLD_ROOTS.iter().find(|r| **r == dir),
                ) {
                    old_modules.push((*root, stem.to_string()));
                }
                if !py_dirs.contains(dir) {
                    py_dirs.insert(dir.to_string());
                }
            }
        }
        let mut tops: BTreeMap<String, Vec<String>> = BTreeMap::new();
        let add = |tops: &mut BTreeMap<String, Vec<String>>, seg: &str, root: &str| {
            if !placeable(seg, root) {
                return;
            }
            let roots = tops.entry(seg.to_string()).or_default();
            if !roots.iter().any(|r| r == root) {
                roots.push(root.to_string());
            }
        };
        // the old roots hold their modules and their directories of Python code (a
        // package, a namespace package, a scripts folder), as they did before G-PLACE
        for (root, stem) in &old_modules {
            add(&mut tops, stem, root);
        }
        for d in &py_dirs {
            for root in OLD_ROOTS.iter().filter(|r| under(d, r)) {
                add(&mut tops, first_below(d, root), root);
            }
        }
        // the parent of every top-level package is a root
        let mut root_dirs: BTreeSet<String> = BTreeSet::from([String::new(), "src".to_string()]);
        for dir in &init_dirs {
            let (parent, name) = split(dir);
            if !dir.is_empty() && !init_dirs.contains(parent) {
                add(&mut tops, name, parent);
                root_dirs.insert(parent.to_string());
            }
        }
        // manifest-declared roots and packages, in the directories above Python files
        let mut manifest_dirs: BTreeSet<String> = BTreeSet::new();
        for dir in &py_dirs {
            let mut d = dir.as_str();
            loop {
                if !manifest_dirs.insert(d.to_string()) || d.is_empty() {
                    break;
                }
                d = split(d).0;
            }
        }
        let db = Db { conn };
        let mut declared: BTreeMap<String, BTreeSet<String>> = BTreeMap::new();
        for dir in &manifest_dirs {
            for name in MANIFESTS {
                let rel = join_path(dir, name);
                // a sample project's manifest reaches only the importers beneath it
                let reach = match in_sample_dir(dir) {
                    true => dir.clone(),
                    false => String::new(),
                };
                let Ok(text) = crate::symbolgraph::read_repo_file_beneath(root, &rel) else {
                    continue;
                };
                let decls = match name {
                    "setup.cfg" => setup_cfg_decls(&text),
                    _ => pyproject_decls(&text),
                };
                for decl in decls {
                    match decl {
                        Decl::Root(r, modules) => {
                            let Some(r) = normalize(dir, &r) else {
                                continue;
                            };
                            // every directory of Python code directly under a declared
                            // root is an entry of it (`packages.find` finds namespace
                            // packages too); its modules only where the manifest maps
                            // the root itself (`package-dir`), not where it searches
                            // for packages
                            for d in py_dirs.iter().filter(|d| under(d, &r)) {
                                add(&mut tops, first_below(d, &r), &r);
                            }
                            if modules {
                                for (_, f) in db.files_in("python", &r)? {
                                    let stem = split(&f).1.trim_end_matches(".py");
                                    if stem != "__init__" && !f.ends_with(".pyi") {
                                        add(&mut tops, stem, &r);
                                    }
                                }
                            }
                            root_dirs.insert(r.clone());
                            declared.entry(r).or_default().insert(reach.clone());
                        }
                        Decl::Package(p) => {
                            let Some(p) = normalize(dir, &p) else {
                                continue;
                            };
                            let (parent, name) = split(&p);
                            if !name.is_empty() {
                                add(&mut tops, name, parent);
                                root_dirs.insert(parent.to_string());
                                declared
                                    .entry(parent.to_string())
                                    .or_default()
                                    .insert(reach.clone());
                            }
                        }
                    }
                }
            }
        }
        // in path order, whatever order the packages were found in, so two runs compare
        for roots in tops.values_mut() {
            roots.sort();
        }
        // directories of Python code directly under a root that no entry places
        let mut dirs: BTreeMap<String, Vec<String>> = BTreeMap::new();
        for d in &py_dirs {
            let mut a = d.as_str();
            while !a.is_empty() {
                let parent = split(a).0;
                if root_dirs.contains(parent) {
                    let seg = first_below(d, parent);
                    if !tops.contains_key(seg) && placeable(seg, parent) {
                        let roots = dirs.entry(seg.to_string()).or_default();
                        if !roots.iter().any(|r| r == parent) {
                            roots.push(parent.to_string());
                        }
                    }
                }
                a = parent;
            }
        }
        for roots in dirs.values_mut() {
            roots.sort();
        }
        Ok(Places {
            tops,
            dirs,
            declared,
        })
    }

    /// `root` may place an absolute import of a file in `dir`: an old root, a root a
    /// manifest declares (one in a sample directory only for the importers beneath it), or
    /// a root that holds the importer (`dir` is the root or below it). A package found
    /// only by its `__init__.py` anywhere else (a test fixture or a vendored copy of a
    /// dependency, even beside the importer under a shared directory) places nothing for
    /// it.
    fn reaches(&self, root: &str, dir: &str) -> bool {
        let within = |d: &str| dir == d || under(dir, d);
        OLD_ROOTS.contains(&root)
            || within(root)
            || self
                .declared
                .get(root)
                .is_some_and(|reach| reach.iter().any(|d| within(d)))
    }

    /// The roots of `seg` in `index` that may place an import of a file in `dir`.
    fn reaching<'p>(
        &'p self,
        index: &'p BTreeMap<String, Vec<String>>,
        seg: &str,
        dir: &str,
    ) -> Vec<&'p str> {
        index
            .get(seg)
            .into_iter()
            .flatten()
            .map(String::as_str)
            .filter(|r| self.reaches(r, dir))
            .collect()
    }

    /// How many roots of the repository's own code (no sample directory) hold `seg` as a
    /// top-level package or entry without reaching an importer in `dir`.
    fn unreached(&self, seg: &str, dir: &str) -> usize {
        self.tops
            .get(seg)
            .into_iter()
            .flatten()
            .filter(|r| !in_sample_dir(r) && !self.reaches(r, dir))
            .count()
    }

    /// The first segments whose placement differs between two runs.
    pub fn changed(&self, other: &Places) -> BTreeSet<String> {
        let mut out = BTreeSet::new();
        for k in self.tops.keys().chain(other.tops.keys()) {
            if self.tops.get(k) != other.tops.get(k) {
                out.insert(k.clone());
            }
        }
        for k in self.dirs.keys().chain(other.dirs.keys()) {
            if self.dirs.get(k) != other.dirs.get(k) {
                out.insert(k.clone());
            }
        }
        // a declared root reaches importers anywhere: every segment may move
        if self.declared != other.declared {
            out.extend(self.tops.keys().chain(other.tops.keys()).cloned());
            out.extend(self.dirs.keys().chain(other.dirs.keys()).cloned());
        }
        out
    }
}

/// Python files with an absolute import whose first segment is `seg` (compared by
/// prefix, not LIKE: `_` in a module name is no wildcard).
pub fn importers_of_segment(conn: &Connection, seg: &str) -> Result<BTreeSet<i64>> {
    conn.prepare_cached(
        "SELECT DISTINCT i.file_id FROM imports i JOIN files f ON f.id = i.file_id
         WHERE f.lang = 'python'
           AND (i.module = ?1 OR substr(i.module, 1, length(?1) + 1) = ?1 || '.')",
    )?
    .query_map([seg], |r| r.get::<_, i64>(0))?
    .collect()
}

/// What [`Places::load`] reads from the manifest `name` (`pyproject.toml` or
/// `setup.cfg`), as one comparable string (the manifest digest, [`super::manifests`]).
pub(crate) fn manifest_key(name: &str, text: &str) -> String {
    match name {
        "setup.cfg" => format!("{:?}", setup_cfg_decls(text)),
        _ => format!("{:?}", pyproject_decls(text)),
    }
}

/// What a manifest declares, relative to its directory.
#[derive(Debug, PartialEq, Eq)]
enum Decl {
    /// A directory whose entries are top-level packages, and its modules too when the
    /// flag is set (a `package-dir` root; `packages.find` finds packages only).
    Root(String, bool),
    /// A package directory (its last component is the package name).
    Package(String),
}

/// `(directory, last component)` of a path.
fn split(path: &str) -> (&str, &str) {
    path.rsplit_once('/').unwrap_or(("", path))
}

fn join_path(dir: &str, rel: &str) -> String {
    match dir.is_empty() {
        true => rel.to_string(),
        false => format!("{dir}/{rel}"),
    }
}

/// `dir` is strictly below `root`.
fn under(dir: &str, root: &str) -> bool {
    match root.is_empty() {
        true => !dir.is_empty(),
        false => dir
            .strip_prefix(root)
            .is_some_and(|rest| rest.starts_with('/')),
    }
}

/// The first component of `dir` below `root` (`dir` is strictly below it).
fn first_below<'d>(dir: &'d str, root: &str) -> &'d str {
    let rest = match root.is_empty() {
        true => dir,
        false => &dir[root.len() + 1..],
    };
    rest.split('/').next().unwrap_or(rest)
}

/// `rel` (a manifest's path, relative to its directory `dir`) as a repository path;
/// None when it is absolute or leaves the repository.
fn normalize(dir: &str, rel: &str) -> Option<String> {
    let rel = rel.trim().trim_end_matches('/');
    if rel.starts_with('/') || rel.contains('\\') || rel.contains('*') {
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
    Some(parts.join("/"))
}

/// Common leading directory components of two repository paths.
fn common_components(a: &str, b: &str) -> usize {
    a.split('/')
        .zip(b.split('/'))
        .take_while(|(x, y)| !x.is_empty() && x == y)
        .count()
}

/// The root nearest the importing directory (the longest common prefix); None when
/// several are equally near, unless one of those is an old root: the repository root
/// (the interpreter's working directory), then `src`, wins the tie, in the order they
/// were tried before G-PLACE.
fn nearest<'r>(roots: &[&'r str], dir: &str) -> Option<&'r str> {
    let scored: Vec<(usize, &'r str)> = roots
        .iter()
        .map(|r| (common_components(r, dir), *r))
        .collect();
    let best = scored.iter().map(|(s, _)| *s).max()?;
    let at_best: Vec<&str> = scored
        .iter()
        .filter(|(s, _)| *s == best)
        .map(|(_, r)| *r)
        .collect();
    match at_best.as_slice() {
        [one] => Some(one),
        many => OLD_ROOTS.into_iter().find(|r| many.contains(r)),
    }
}

/// The directories an absolute module path may be rooted at when no root places its
/// first segment: the repository root, `src`, then (for a script, not a package
/// member) the importing file's ancestors. A package member imports through the
/// interpreter's path, so an ancestor directory is no root: `import json` in package
/// `app` is the standard library, not `app/json.py`.
fn roots(db: &Db<'_>, from: &FileCtx) -> Result<Vec<String>> {
    let mut out = vec![String::new(), "src".to_string()];
    let member = is_member(db, from)?;
    let mut dir = from.dir();
    while !member && !dir.is_empty() {
        out.push(dir.to_string());
        dir = dir.rsplit_once('/').map_or("", |(d, _)| d);
    }
    out.dedup();
    Ok(out)
}

/// The importing file is a member of a package (its directory has `__init__.py`).
fn is_member(db: &Db<'_>, from: &FileCtx) -> Result<bool> {
    let init = join_path(from.dir(), "__init__.py");
    Ok(!from.dir().is_empty() && db.file_at(&init)?.is_some())
}

/// The module `segments` names below `root`: a module file, a package, or a namespace
/// package (a directory holding modules, without `__init__.py`).
fn at_root(db: &Db<'_>, root: &str, segments: &[&str]) -> Result<Option<Module>> {
    let base = [root, &segments.join("/")]
        .into_iter()
        .filter(|s| !s.is_empty())
        .collect::<Vec<_>>()
        .join("/");
    let files = [format!("{base}.py"), format!("{base}/__init__.py")];
    let file = match base.is_empty() {
        true => db.file_at("__init__.py")?,
        false => files
            .iter()
            .find_map(|f| db.file_at(f).transpose())
            .transpose()?,
    };
    if let Some(id) = file {
        return Ok(Some(Module::Files(vec![id], String::new())));
    }
    if !base.is_empty() && !db.files_in("python", &base)?.is_empty() {
        return Ok(Some(Module::Files(Vec::new(), String::new())));
    }
    Ok(None)
}

/// What a search of the interpreter's path finds for an absolute module path.
enum Search {
    /// A directory on the path holds the whole module path.
    Found(Module),
    /// The first segment is found (as a module file or a regular package when
    /// `regular`, else only as namespace portions), but no file holds the whole path.
    Held { regular: bool },
    /// No directory on the path holds the first segment.
    Nowhere,
}

/// The interpreter's search for `segments` along `candidates` (its path, in order): a
/// module file or a regular package beats a namespace portion on an earlier entry, so
/// the directories where the first segment is one are searched first, in order, for the
/// whole path; only with none are the namespace portions searched, in order. Searching
/// past the first regular package keeps what the resolver bound before G-PLACE when two
/// of them share a name; a namespace portion never captures a path a regular package
/// holds (`tests/myproj/` mirroring `src/myproj/`). With `regular_only`, namespace
/// portions are left out.
fn search(
    db: &Db<'_>,
    candidates: &[&str],
    segments: &[&str],
    regular_only: bool,
) -> Result<Search> {
    let Some(first) = segments.first() else {
        for c in candidates {
            if let Some(m) = at_root(db, c, segments)? {
                return Ok(Search::Found(m));
            }
        }
        return Ok(Search::Nowhere);
    };
    let mut regular: Vec<&str> = Vec::new();
    let mut portions: Vec<&str> = Vec::new();
    for c in candidates {
        match at_root(db, c, std::slice::from_ref(first))? {
            Some(Module::Files(ids, _)) if !ids.is_empty() => regular.push(c),
            Some(_) if !regular_only => portions.push(c),
            _ => {}
        }
    }
    for c in regular.iter().chain(&portions) {
        if let Some(m) = at_root(db, c, segments)? {
            return Ok(Search::Found(m));
        }
    }
    Ok(match (regular.is_empty(), portions.is_empty()) {
        (true, true) => Search::Nowhere,
        (no_regular, _) => Search::Held {
            regular: !no_regular,
        },
    })
}

fn locate(db: &Db<'_>, from: &FileCtx, path: &str, places: &Places) -> Result<Module> {
    let dots = path.bytes().take_while(|b| *b == b'.').count();
    let rest = &path[dots..];
    let segments: Vec<&str> = rest.split('.').filter(|s| !s.is_empty()).collect();
    if dots > 0 {
        // one dot is the importing file's package, each more its parent
        let mut dir = from.dir();
        for _ in 1..dots {
            dir = dir.rsplit_once('/').map_or("", |(d, _)| d);
        }
        return Ok(at_root(db, dir, &segments)?.unwrap_or(Module::Missing));
    }
    let first = segments.first().copied().unwrap_or("");
    let package_roots = places.reaching(&places.tops, first, from.dir());
    if !package_roots.is_empty() {
        let near = nearest(&package_roots, from.dir());
        // a script's own directory comes first, before every package root, the nearest
        // too (the interpreter puts the script's directory first on its path; for a
        // script at the repository root that is the root itself), then its ancestors
        // nearer than every package root
        let best = near.map_or(0, |r| common_components(r, from.dir()));
        let mut path: Vec<&str> = Vec::new();
        if !is_member(db, from)? {
            path.push(from.dir());
            let mut dir = split(from.dir()).0;
            while !dir.is_empty() && dir.split('/').count() > best {
                path.push(dir);
                dir = split(dir).0;
            }
        }
        let Some(root) = near else {
            // no single nearest root: only a module or a regular package on the
            // script's own path decides, since one under either root would beat a
            // namespace portion there
            return Ok(match search(db, &path, &segments, true)? {
                Search::Found(m) => m,
                Search::Held { .. } => Module::Unplaced,
                Search::Nowhere => Module::Ambiguous,
            });
        };
        // the nearest root next, then the old roots that hold the segment too, in the
        // order the resolver tried them before G-PLACE
        for r in std::iter::once(root).chain(OLD_ROOTS) {
            if (r == root || package_roots.contains(&r)) && !path.contains(&r) {
                path.push(r);
            }
        }
        return Ok(match search(db, &path, &segments, false)? {
            Search::Found(m) => m,
            Search::Held { .. } | Search::Nowhere => Module::Unplaced,
        });
    }
    let candidates = roots(db, from)?;
    let candidates: Vec<&str> = candidates.iter().map(String::as_str).collect();
    match search(db, &candidates, &segments, false)? {
        Search::Found(m) => return Ok(m),
        // a module or a regular package on the script's path shadows any other of the
        // name, and holds no such path
        Search::Held { regular: true } => return Ok(Module::Unplaced),
        // a namespace portion loses to a regular package further along the path (the
        // standard library, a dependency): no answer yet
        Search::Held { regular: false } | Search::Nowhere => {}
    }
    // a top-level package of the repository's own code (no sample directory) holds the
    // segment, but its root reaches no importer here: two or more such packages are
    // in-repo with no rule to choose one, so ambiguous; a single one is in-repo but not
    // on the importer's path, so unplaced, never external. A package in a sample
    // directory (a fixture or vendored copy of a dependency) places nothing for code
    // outside it, as before G-PLACE
    match places.unreached(first, from.dir()) {
        0 => {}
        1 => return Ok(Module::Unplaced),
        _ => return Ok(Module::Ambiguous),
    }
    Ok(
        match places.reaching(&places.dirs, first, from.dir()).is_empty() {
            false => Module::Unplaced,
            true => Module::External,
        },
    )
}

// ---- manifest scanners (line based: no TOML or INI parser) ----

/// `line` without a trailing `#` comment (outside quotes).
fn strip_comment(line: &str) -> &str {
    let mut quote: Option<char> = None;
    for (i, c) in line.char_indices() {
        match (quote, c) {
            (None, '"' | '\'') => quote = Some(c),
            (Some(q), c) if c == q => quote = None,
            (None, '#') => return &line[..i],
            _ => {}
        }
    }
    line
}

/// Open brackets and braces of `text` (outside quotes) minus closed ones.
fn depth(text: &str) -> i32 {
    let mut quote: Option<char> = None;
    let mut d = 0;
    for c in text.chars() {
        match (quote, c) {
            (None, '"' | '\'') => quote = Some(c),
            (Some(q), c) if c == q => quote = None,
            (None, '[' | '{') => d += 1,
            (None, ']' | '}') => d -= 1,
            _ => {}
        }
    }
    d
}

/// The quoted strings of a TOML value, in order.
fn strings(value: &str) -> Vec<String> {
    let mut out = Vec::new();
    let mut quote: Option<(char, usize)> = None;
    for (i, c) in value.char_indices() {
        match quote {
            None if c == '"' || c == '\'' => quote = Some((c, i + 1)),
            Some((q, start)) if c == q => {
                out.push(value[start..i].to_string());
                quote = None;
            }
            _ => {}
        }
    }
    out
}

/// `key = "value"` pairs of a TOML inline table or table body.
fn pairs(text: &str) -> Vec<(String, String)> {
    text.trim()
        .trim_start_matches('{')
        .trim_end_matches('}')
        .split(',')
        .filter_map(|p| {
            let (k, v) = p.split_once('=')?;
            let k = k.trim().trim_matches(|c| c == '"' || c == '\'');
            let v = strings(v).into_iter().next()?;
            Some((k.to_string(), v))
        })
        .collect()
}

/// A `package-dir` / `package_dir` entry: `""` maps the root, a name its package.
fn package_dir(key: &str, value: &str) -> Option<Decl> {
    match key {
        "" => Some(Decl::Root(value.to_string(), true)),
        k => {
            // only a mapping that keeps the package's own directory name is placeable
            let name = value.trim_end_matches('/').rsplit('/').next()?;
            (name == k).then(|| Decl::Package(value.to_string()))
        }
    }
}

/// The package roots and packages a `pyproject.toml` declares.
fn pyproject_decls(text: &str) -> Vec<Decl> {
    let mut out = Vec::new();
    let mut table = String::new();
    let mut lines = text.lines();
    while let Some(line) = lines.next() {
        let line = strip_comment(line).trim();
        if line.starts_with('[') {
            table = line
                .trim_matches(|c| c == '[' || c == ']')
                .trim()
                .to_string();
            continue;
        }
        let Some((key, value)) = line.split_once('=') else {
            continue;
        };
        let key = key.trim().trim_matches(|c| c == '"' || c == '\'');
        let mut value = value.trim().to_string();
        // arrays and inline tables may span lines
        while depth(&value) > 0 {
            match lines.next() {
                Some(l) => {
                    value.push(' ');
                    value.push_str(strip_comment(l).trim());
                }
                None => break,
            }
        }
        match (table.as_str(), key) {
            ("tool.setuptools.packages.find", "where") => {
                out.extend(strings(&value).into_iter().map(|r| Decl::Root(r, false)));
            }
            ("tool.setuptools.package-dir", k) => {
                out.extend(strings(&value).first().and_then(|v| package_dir(k, v)));
            }
            ("tool.setuptools", "package-dir") => {
                out.extend(pairs(&value).iter().filter_map(|(k, v)| package_dir(k, v)));
            }
            ("tool.poetry", "packages") => {
                for group in value.split('{').skip(1) {
                    let group = group.split('}').next().unwrap_or("");
                    let fields: HashMap<String, String> = pairs(group).into_iter().collect();
                    let Some(include) = fields.get("include") else {
                        continue;
                    };
                    let from = fields.get("from").map_or("", String::as_str);
                    out.push(Decl::Package(join_path(from, include)));
                }
            }
            ("tool.hatch.build.targets.wheel" | "tool.hatch.build", "packages") => {
                out.extend(strings(&value).into_iter().map(Decl::Package));
            }
            _ => {}
        }
    }
    out
}

/// The package roots and packages a `setup.cfg` declares.
fn setup_cfg_decls(text: &str) -> Vec<Decl> {
    let mut out = Vec::new();
    let mut section = String::new();
    let mut lines = text.lines().peekable();
    while let Some(line) = lines.next() {
        let trimmed = strip_comment(line).trim();
        if trimmed.starts_with('[') {
            section = trimmed
                .trim_matches(|c| c == '[' || c == ']')
                .trim()
                .to_string();
            continue;
        }
        let Some((key, first)) = trimmed.split_once('=') else {
            continue;
        };
        // a value continues on the indented lines that follow
        let mut values = vec![first.trim().to_string()];
        while let Some(next) = lines.peek() {
            if next.starts_with([' ', '\t']) && !next.trim().is_empty() {
                values.push(strip_comment(next).trim().to_string());
                lines.next();
            } else {
                break;
            }
        }
        let values = values.into_iter().filter(|v| !v.is_empty());
        match (section.as_str(), key.trim()) {
            ("options", "package_dir") => {
                for v in values {
                    if let Some((k, d)) = v.split_once('=') {
                        out.extend(package_dir(k.trim(), d.trim()));
                    }
                }
            }
            ("options.packages.find", "where") => {
                out.extend(values.map(|r| Decl::Root(r, false)));
            }
            _ => {}
        }
    }
    out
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
    fn import_forms_bind_names() {
        let imports = [
            imp("import", "a.b.c", None, None),
            imp("import", "x.y", None, Some("z")),
            imp("import", ".pkg", Some("helper"), Some("h")),
            imp("import", "m", Some("n"), None),
            imp("wildcard", "w", None, None),
        ];
        let p = Python::new(Path::new("."));
        assert_eq!(p.binding(&imports, "a"), Some(Bind::Module("a".into())));
        assert_eq!(p.binding(&imports, "z"), Some(Bind::Module("x.y".into())));
        assert_eq!(
            p.binding(&imports, "h"),
            Some(Bind::Item {
                module: ".pkg".into(),
                name: "helper".into()
            })
        );
        assert!(p.binding(&imports, "n").is_some());
        assert_eq!(p.binding(&imports, "w"), None);
        assert_eq!(p.join(".", "x"), ".x");
        assert_eq!(p.join("a", "b"), "a.b");
    }

    #[test]
    fn manifests_declare_roots_and_packages() {
        let pyproject = r#"
[project]
name = "x"   # where = ["no"]

[tool.setuptools.packages.find]
where = [
  "src",  # the code
  "lib",
]

[tool.setuptools]
package-dir = {"" = "src", "vendored" = "third/vendored"}

[tool.poetry]
packages = [
    { include = "acme", from = "py" },
    { include = "tools" },
]

[tool.hatch.build.targets.wheel]
packages = ["pkgs/hatched"]
"#;
        assert_eq!(
            pyproject_decls(pyproject),
            [
                Decl::Root("src".into(), false),
                Decl::Root("lib".into(), false),
                Decl::Root("src".into(), true),
                Decl::Package("third/vendored".into()),
                Decl::Package("py/acme".into()),
                Decl::Package("tools".into()),
                Decl::Package("pkgs/hatched".into()),
            ]
        );
        assert_eq!(
            pyproject_decls(
                "[tool.setuptools.package-dir]\n\"\" = \"code\"\nrenamed = \"lib/other\"\n"
            ),
            [Decl::Root("code".into(), true)]
        );
        let cfg = "[metadata]\nname = x\n\n[options]\npackage_dir =\n    =src\n    extra = vendor/extra\n\n[options.packages.find]\nwhere = lib\n";
        assert_eq!(
            setup_cfg_decls(cfg),
            [
                Decl::Root("src".into(), true),
                Decl::Package("vendor/extra".into()),
                Decl::Root("lib".into(), false),
            ]
        );
        assert_eq!(
            setup_cfg_decls("[options]\npackage_dir = =src\n"),
            [Decl::Root("src".into(), true)]
        );
    }

    #[test]
    fn paths_roots_and_nearness() {
        assert_eq!(normalize("svc", "./src").as_deref(), Some("svc/src"));
        assert_eq!(normalize("svc", "../lib/").as_deref(), Some("lib"));
        assert_eq!(normalize("", "."), Some(String::new()));
        assert_eq!(normalize("", "../x"), None);
        assert_eq!(normalize("", "/abs"), None);
        assert!(under("backend/app", "backend") && under("backend", ""));
        assert!(!under("backend2/app", "backend") && !under("backend", "backend"));
        assert_eq!(first_below("backend/app/models", "backend"), "app");
        assert_eq!(first_below("backend/app", ""), "backend");
        let roots = ["backend", "tools"];
        assert_eq!(nearest(&roots, "backend/app"), Some("backend"));
        assert_eq!(nearest(&roots, "tools"), Some("tools"));
        // equally far from both: no single nearest root
        assert_eq!(nearest(&roots, "scripts"), None);
        assert_eq!(nearest(&roots[..1], "scripts"), Some("backend"));
        // the repository root wins a tie, then `src`
        let with_root = ["", "backend"];
        assert_eq!(nearest(&with_root, "scripts"), Some(""));
        assert_eq!(nearest(&with_root, "backend/app"), Some("backend"));
        assert_eq!(nearest(&["backend", "src"], "scripts"), Some("src"));
        assert_eq!(nearest(&["", "src"], "scripts"), Some(""));
        assert_eq!(nearest(&["", "src"], "src/pkg"), Some("src"));
        // a root that does not hold the importer reaches it only when it is old or
        // declared: sharing a directory with it is not enough
        let places = Places {
            declared: BTreeMap::from([
                ("svc/src".to_string(), BTreeSet::from([String::new()])),
                (
                    "tests/fixtures/pkgproj/src".to_string(),
                    BTreeSet::from(["tests/fixtures/pkgproj".to_string()]),
                ),
            ]),
            ..Places::default()
        };
        assert!(places.reaches("", "a/b") && places.reaches("src", "a/b"));
        assert!(places.reaches("svc/src", "scripts"));
        assert!(places.reaches("backend", "backend/app") && places.reaches("backend", "backend"));
        assert!(!places.reaches("backend", "scripts") && !places.reaches("backend", "backend2"));
        assert!(!places.reaches("tests/fixtures/proj", "scripts"));
        assert!(!places.reaches("tests/fixtures/proj", "tests"));
        assert!(!places.reaches("tests/fixtures/proj", "tests/unit"));
        assert!(places.reaches("tests/fixtures/proj", "tests/fixtures/proj/pkg"));
        // a root a fixture project's manifest declares reaches only the project's files
        let fixture = "tests/fixtures/pkgproj/src";
        assert!(places.reaches(fixture, "tests/fixtures/pkgproj"));
        assert!(places.reaches(fixture, "tests/fixtures/pkgproj/tools"));
        assert!(!places.reaches(fixture, "scripts") && !places.reaches(fixture, ""));
        assert!(!places.reaches(fixture, "tests/fixtures"));
        assert_eq!(common_components("", "a/b"), 0);
        assert_eq!(common_components("a/b", "a/bc"), 1);
    }

    #[test]
    fn stdlib_names_are_placed_only_at_the_old_roots() {
        assert!(
            STDLIB.windows(2).all(|w| w[0] < w[1]),
            "sorted for binary search"
        );
        assert!(!placeable("http", "tests/fixtures") && !placeable("types", "svc/src"));
        assert!(placeable("http", "") && placeable("json", "src"));
        assert!(placeable("app", "backend") && placeable("test", "backend"));
    }
}
