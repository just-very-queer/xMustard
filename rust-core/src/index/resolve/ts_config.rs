//! TS/JS module resolution beyond relative specifiers (G-TSMOD): tsconfig/jsconfig
//! `paths` and `baseUrl`, and workspace packages (`package.json` `workspaces`,
//! `pnpm-workspace.yaml` `packages`) with their `exports`, `types` and `main`.
//!
//! The governing config of a file is the nearest `tsconfig.json` (else `jsconfig.json`)
//! in its directory or an ancestor, found by a walk up the tree that is cached per
//! directory. Config files are JSONC: comments and trailing commas are stripped, at most
//! [`MAX_CONFIG_BYTES`] of input, before `serde_json` parses them. Relative `extends`
//! (a string or, as TypeScript 5 allows, a list of at most [`MAX_EXTENDS_LIST`]) are
//! followed [`MAX_EXTENDS_DEPTH`] levels deep, each (config, depth) merged once, so a
//! cycle ends at the depth bound and a wide `extends` graph costs configs × depth. A
//! package `extends` (`@tsconfig/node20`) is not read: it lives in `node_modules`,
//! outside the index, and rarely sets `paths`.
//!
//! A non-relative specifier maps, in TypeScript's order, through:
//! 1. the governing config's `paths`: an exact pattern, else the `prefix*suffix`
//!    pattern with the longest prefix; its first target naming an indexed file, relative
//!    to `baseUrl` when one is set, else to the config that declares `paths`. When none
//!    does, the first target is the key (mapped but missing: `Unresolved`), except for a
//!    catch-all pattern (`*`, `*.js`) or a `node_modules` target: TypeScript then falls
//!    through to the next step, and so does this, so `"*": ["node_modules/*"]` leaves
//!    `react` a package;
//! 2. `baseUrl`: the specifier under it, only when an indexed file is there (otherwise
//!    a bare `react` would read as a broken in-repo import);
//! 3. a workspace package whose `name` is the specifier or its prefix: the subpath
//!    through `exports` (a string, a subpath map with `*` patterns, or conditions chosen
//!    `types` > `import` > `default` > `require`), else `types`/`typings`/`main`. A
//!    target is the in-repo file when it is indexed; else, for a target under `dist/`,
//!    its `src/` twin (`dist/index.d.ts` → `src/index`), so the indexed source stands in
//!    for the build output; else the target itself (mapped but missing: `Unresolved`).
//!
//! The result is a target key: a repository path before extension resolution, the same
//! form a relative specifier gets, so `writer::resolution_candidates` and
//! `writer::keys_resolving_to` treat it alike. Keys are computed at resolve time and
//! never enter the fact cache: facts stay independent of the configs. What is read here
//! (every config and package file, with a hash of its bytes) makes the fingerprint an
//! update compares to decide whether config edits moved any key.
//!
//! Written from the G-TSMOD design; no third-party code is used. The nearest-marker walk
//! follows the language-server root discovery that grok-cli describes, and the mapping
//! rules take ideas from code-review-graph's specifier resolution (NOTICE, design
//! references).

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::path::{Path, PathBuf};
use std::rc::Rc;

use rusqlite::{Connection, OptionalExtension};
use serde_json::Value;
use sha2::{Digest, Sha256};

use super::scope::Family;

/// Config and package files larger than this are not parsed (JSONC stripping input).
pub const MAX_CONFIG_BYTES: usize = 256 << 10;
/// `extends` levels followed from a governing config.
pub const MAX_EXTENDS_DEPTH: usize = 4;
/// Entries of one `extends` list followed.
pub const MAX_EXTENDS_LIST: usize = 16;
/// Targets of one `paths` pattern tried, in order.
const MAX_PATH_TARGETS: usize = 8;
/// Config files (that exist) parsed per run; past it a config reads as absent. Probes
/// for missing files do not count. Which configs fall past it depends on the probe
/// order, so a run that hits it says so in the fingerprint, and every later run reads
/// the configs in the same order (`prime`).
const MAX_CONFIGS: usize = 1024;
/// `extends` targets with names of their own kept as update triggers; past it every
/// JSON file is one.
const MAX_TRIGGERS: usize = 256;
/// `paths` patterns kept per config, workspace globs, packages and `exports` entries.
const MAX_PATH_RULES: usize = 512;
const MAX_WORKSPACE_GLOBS: usize = 128;
const MAX_PACKAGES: usize = 2048;
const MAX_EXPORTS: usize = 512;
/// Nested export conditions followed.
const MAX_CONDITION_DEPTH: usize = 8;
/// Lookups cached per run before the caches are cleared (bounded transient).
const LOOKUP_CACHE_MAX: usize = 8192;
/// Config file names, nearest first within a directory.
const CONFIG_NAMES: &[&str] = &["tsconfig.json", "jsconfig.json"];
/// The meta key holding the fingerprint of the configs the last build or update read.
pub const META_KEY: &str = "ts_module_configs";
/// The meta key holding the `extends` targets that last run followed whose names are not
/// a config's own (`configs/base.json`), one per line, or `*` past [`MAX_TRIGGERS`].
pub const TRIGGERS_KEY: &str = "ts_module_triggers";

/// Whether a changed path can be a config this module reads: a `tsconfig.json`,
/// `jsconfig.json`, `package.json` or `pnpm-workspace.yaml` anywhere, or a JSON file
/// the stored `triggers` name (an `extends` target may have any name). Without stored
/// triggers (an index from before them) every JSON file is one.
pub fn is_config_path(path: &str, triggers: Option<&str>) -> bool {
    let file = path.rsplit('/').next().unwrap_or(path);
    if matches!(
        file,
        "tsconfig.json" | "jsconfig.json" | "package.json" | "pnpm-workspace.yaml"
    ) {
        return true;
    }
    if !file.ends_with(".json") {
        return false;
    }
    match triggers {
        None | Some("*") => true,
        Some(t) => t.lines().any(|l| l == path),
    }
}

/// The flags after the hash of a stored fingerprint, `<sha>:<existence>:<capped>`.
fn fingerprint_flag(fp: &str, i: usize) -> bool {
    fp.split(':').nth(1 + i) == Some("1")
}

/// Whether a stored fingerprint says some key depends on which files exist (`baseUrl`,
/// a `paths` pattern with several targets or a fall-through one, workspace packages):
/// then an added or removed source file can move a key.
pub fn fingerprint_is_existence_dependent(fp: &str) -> bool {
    fingerprint_flag(fp, 0)
}

/// Whether the run that stored this fingerprint met more configs than [`MAX_CONFIGS`]:
/// a later run must then read them in the same order (`prime`) to drop the same ones.
pub fn fingerprint_is_capped(fp: &str) -> bool {
    fingerprint_flag(fp, 1)
}

/// Store a run's fingerprint and its triggers together.
pub fn save(conn: &Connection, fingerprint: &str, triggers: &str) -> rusqlite::Result<()> {
    super::super::meta::set(conn, META_KEY, fingerprint)?;
    super::super::meta::set(conn, TRIGGERS_KEY, triggers)
}

/// Whether `spec` is a specifier the configs can map (not relative, absolute, a
/// subpath import or a URL-like one).
fn mappable(spec: &str) -> bool {
    !(spec.is_empty()
        || spec.starts_with('.')
        || spec.starts_with('/')
        || spec.starts_with('#')
        || spec.contains(':')
        || spec.contains('\\'))
}

/// One `paths` pattern and its targets (relative to the config's paths base).
#[derive(Debug, Clone)]
struct Rule {
    prefix: String,
    /// None for an exact pattern (no `*`).
    suffix: Option<String>,
    /// At least one, at most [`MAX_PATH_TARGETS`].
    targets: Vec<String>,
}

impl Rule {
    /// A catch-all pattern: `*` with no prefix matches every bare specifier.
    fn catch_all(&self) -> bool {
        self.suffix.is_some() && self.prefix.is_empty()
    }

    /// Whether the key this rule gives depends on which files are indexed.
    fn existence_dependent(&self) -> bool {
        self.targets.len() > 1
            || self.catch_all()
            || self.targets.iter().any(|t| in_node_modules(t))
    }
}

/// Whether a target or key lies under a `node_modules` directory (never indexed).
fn in_node_modules(path: &str) -> bool {
    path.split('/').any(|s| s == "node_modules")
}

/// A config file's own settings, with `extends` and `baseUrl` already made repository
/// paths.
#[derive(Debug, Clone, Default)]
struct Raw {
    dir: String,
    extends: Vec<String>,
    base_url: Option<String>,
    paths: Option<Rc<Vec<Rule>>>,
}

/// The effective settings of a governing config after its `extends` chain.
#[derive(Debug, Clone, Default)]
struct Config {
    base_url: Option<String>,
    /// Shared: a config's rules are cloned into every config that extends it.
    paths: Rc<Vec<Rule>>,
    /// The directory of the config that declared `paths` (their base without baseUrl).
    paths_dir: String,
}

impl Config {
    fn overlay(&mut self, other: &Config) {
        if other.base_url.is_some() {
            self.base_url = other.base_url.clone();
        }
        if !other.paths.is_empty() {
            self.paths = other.paths.clone();
            self.paths_dir = other.paths_dir.clone();
        }
    }

    fn paths_base(&self) -> &str {
        self.base_url.as_deref().unwrap_or(&self.paths_dir)
    }

    /// The `paths` rule `spec` matches (an exact pattern wins, else the longest prefix)
    /// and its candidate keys in target order.
    fn paths_candidates(&self, spec: &str) -> Option<(&Rule, Vec<String>)> {
        let (rule, star) = match self
            .paths
            .iter()
            .find(|r| r.suffix.is_none() && r.prefix == spec)
        {
            Some(r) => (r, ""),
            None => self
                .paths
                .iter()
                .filter_map(|r| {
                    let suffix = r.suffix.as_deref()?;
                    let fits = spec.len() >= r.prefix.len() + suffix.len()
                        && spec.starts_with(r.prefix.as_str())
                        && spec.ends_with(suffix);
                    fits.then(|| (r, &spec[r.prefix.len()..spec.len() - suffix.len()]))
                })
                .max_by_key(|(r, _)| r.prefix.len())?,
        };
        let keys = rule
            .targets
            .iter()
            .filter_map(|t| join(self.paths_base(), &t.replacen('*', star, 1)))
            .collect();
        Some((rule, keys))
    }

    /// Whether a key this config gives depends on which files are indexed.
    fn existence_dependent(&self) -> bool {
        self.base_url.is_some() || self.paths.iter().any(Rule::existence_dependent)
    }
}

/// A workspace package.
#[derive(Debug, Clone)]
struct Package {
    name: String,
    dir: String,
    /// `exports` subpaths (`.`, `./sub`, `./*`) and their chosen targets; None without
    /// an `exports` field. A None target is a blocked subpath (`null`).
    exports: Option<Vec<(String, Option<String>)>>,
    /// `types`, `typings`, `main`, in that order of preference.
    entries: Vec<String>,
}

/// TS/JS module configs of one index root, read on demand and cached for the run.
pub struct TsModules {
    root: PathBuf,
    /// Directory → its governing config (index into `configs`).
    governing: HashMap<String, Option<usize>>,
    configs: Vec<Config>,
    /// Config file → its own settings (None: absent or past the bounds).
    raw: HashMap<String, Option<Raw>>,
    /// Config files that exist and were parsed (counted against [`MAX_CONFIGS`]).
    parsed: usize,
    /// An existing config read as absent because [`MAX_CONFIGS`] were parsed first.
    capped: bool,
    /// Every directory of an indexed TS/JS file was walked, in sorted order.
    primed: bool,
    /// `extends` targets followed (present or not).
    extends_seen: BTreeSet<String>,
    /// (config file, depth below a governing config) → its effective settings.
    merged: HashMap<(String, usize), Option<Config>>,
    packages: Option<Vec<Package>>,
    /// Every config or package file read: path → hash of its bytes (or why unread).
    read: BTreeMap<String, String>,
    /// Target key → an indexed file is among its resolution candidates.
    exists: HashMap<String, bool>,
    /// (governing config, specifier) → target key.
    keys: HashMap<(Option<usize>, String), Option<String>>,
}

impl TsModules {
    pub fn new(root: &Path) -> TsModules {
        TsModules {
            root: root.to_path_buf(),
            governing: HashMap::new(),
            configs: Vec::new(),
            raw: HashMap::new(),
            parsed: 0,
            capped: false,
            primed: false,
            extends_seen: BTreeSet::new(),
            merged: HashMap::new(),
            packages: None,
            read: BTreeMap::new(),
            exists: HashMap::new(),
            keys: HashMap::new(),
        }
    }

    /// Forget lookups that depend on the file table (call after files were written).
    pub fn clear_lookups(&mut self) {
        self.exists.clear();
        self.keys.clear();
    }

    /// Find the governing config of every directory of an indexed TS/JS file, in sorted
    /// order, before any lookup: the order a full build reads them in, so a run that
    /// meets more than [`MAX_CONFIGS`] drops the same ones whatever it resolves.
    pub fn prime(&mut self, conn: &Connection) -> rusqlite::Result<()> {
        if !self.primed {
            self.primed = true;
            for dir in ts_dirs(conn)? {
                self.governing(&dir);
            }
        }
        Ok(())
    }

    /// Read every config the indexed TS/JS files can see and hash what was read:
    /// `<sha-256>:<1 when a key depends on which files exist, else 0>:<1 when more than
    /// [`MAX_CONFIGS`] configs exist, else 0>`.
    pub fn fingerprint(&mut self, conn: &Connection) -> rusqlite::Result<String> {
        self.prime(conn)?;
        self.load_packages(conn)?;
        let mut h = Sha256::new();
        for (path, digest) in &self.read {
            h.update((path.len() as u64).to_le_bytes());
            h.update(path.as_bytes());
            h.update((digest.len() as u64).to_le_bytes());
            h.update(digest.as_bytes());
        }
        let existence = self.configs.iter().any(Config::existence_dependent)
            || self.packages.as_ref().is_some_and(|p| !p.is_empty());
        Ok(format!(
            "{:x}:{}:{}",
            h.finalize(),
            existence as u8,
            self.capped as u8
        ))
    }

    /// The `extends` targets read whose names are not a config's own: what, besides the
    /// usual names, an update must treat as a config file ([`TRIGGERS_KEY`]).
    pub fn triggers(&self) -> String {
        let named: Vec<&str> = self
            .extends_seen
            .iter()
            .map(String::as_str)
            .filter(|p| !is_config_path(p, Some("")))
            .collect();
        if named.len() > MAX_TRIGGERS {
            return "*".to_string();
        }
        named.join("\n")
    }

    /// The indexed TS/JS files with a non-relative import whose key may test whether a
    /// file named by one of `touched` keys exists (`writer::keys_resolving_to` of the
    /// paths added or removed): every other import's key is unchanged by them. Reads
    /// the configs, never the file table beyond the imports.
    pub fn files_testing(
        &mut self,
        conn: &Connection,
        touched: &std::collections::HashSet<String>,
    ) -> rusqlite::Result<Vec<i64>> {
        self.load_packages(conn)?;
        let sql = format!(
            "SELECT i.file_id, f.path, i.module FROM imports i JOIN files f ON f.id = i.file_id
             WHERE f.lang IN ({}) AND i.module NOT LIKE '.%' ORDER BY i.file_id",
            Family::Ts.rules().langs
        );
        let mut st = conn.prepare(&sql)?;
        let mut rows = st.query([])?;
        let mut tests: HashMap<(Option<usize>, String), bool> = HashMap::new();
        let mut out: Vec<i64> = Vec::new();
        while let Some(r) = rows.next()? {
            let fid: i64 = r.get(0)?;
            if out.last() == Some(&fid) {
                continue;
            }
            let path: String = r.get(1)?;
            let spec: String = r.get(2)?;
            if !mappable(&spec) {
                continue;
            }
            let cfg = self.governing(parent_dir(&path));
            let key = (cfg, spec);
            let hit = match tests.get(&key) {
                Some(&h) => h,
                None => {
                    let h = self
                        .tested_keys(cfg, &key.1)
                        .iter()
                        .any(|k| touched.contains(k));
                    if tests.len() >= LOOKUP_CACHE_MAX {
                        tests.clear();
                    }
                    tests.insert(key, h);
                    h
                }
            };
            if hit {
                out.push(fid);
            }
        }
        Ok(out)
    }

    /// Every key `compute_key` may test for an indexed file when mapping `spec` under
    /// governing config `cfg` (packages loaded): a superset, read off the configs alone.
    fn tested_keys(&self, cfg: Option<usize>, spec: &str) -> Vec<String> {
        let mut keys = Vec::new();
        if let Some(c) = cfg {
            let c = &self.configs[c];
            if let Some((_, ks)) = c.paths_candidates(spec) {
                keys.extend(ks);
            }
            if let Some(k) = c.base_url.as_deref().and_then(|b| join(b, spec)) {
                keys.push(k);
            }
        }
        if let Some((pkg, subpath)) = self.package_for(spec) {
            let targets: Vec<String> = match &pkg.exports {
                Some(ex) => export_target(ex, &subpath).into_iter().collect(),
                None if subpath == "." => pkg.entries.clone(),
                None => vec![subpath],
            };
            for t in targets {
                if let Some(k) = join(&pkg.dir, &t) {
                    keys.extend(src_twin(&pkg.dir, &k));
                    keys.push(k);
                }
            }
        }
        keys
    }

    /// The target key of a non-relative specifier imported by `from_path`, or None when
    /// no config or workspace maps it (a package, a builtin, an unmapped alias).
    pub fn target_key(
        &mut self,
        conn: &Connection,
        from_path: &str,
        spec: &str,
    ) -> rusqlite::Result<Option<String>> {
        if !mappable(spec) {
            return Ok(None);
        }
        let dir = parent_dir(from_path);
        let cfg = self.governing(dir);
        let cache_key = (cfg, spec.to_string());
        if let Some(k) = self.keys.get(&cache_key) {
            return Ok(k.clone());
        }
        let key = self.compute_key(conn, cfg, spec)?;
        if self.keys.len() >= LOOKUP_CACHE_MAX {
            self.keys.clear();
        }
        self.keys.insert(cache_key, key.clone());
        Ok(key)
    }

    fn compute_key(
        &mut self,
        conn: &Connection,
        cfg: Option<usize>,
        spec: &str,
    ) -> rusqlite::Result<Option<String>> {
        if let Some(c) = cfg {
            if let Some((rule, keys)) = self.configs[c].paths_candidates(spec) {
                let fall_through = rule.catch_all();
                for k in &keys {
                    if self.indexed(conn, k)? {
                        return Ok(Some(k.clone()));
                    }
                }
                // mapped but missing is a broken in-repo import, unless the pattern
                // catches every specifier or names `node_modules`: TypeScript then goes
                // on to `baseUrl` and the packages, and so does this
                if let Some(first) = keys.into_iter().next()
                    && !fall_through
                    && !in_node_modules(&first)
                {
                    return Ok(Some(first));
                }
            }
            if let Some(base) = self.configs[c].base_url.clone()
                && let Some(k) = join(&base, spec)
                && self.indexed(conn, &k)?
            {
                return Ok(Some(k));
            }
        }
        self.package_key(conn, spec)
    }

    /// The loaded workspace package `spec` names (the longest name first), and the
    /// subpath it asks for (`.`, `./sub`).
    fn package_for(&self, spec: &str) -> Option<(Package, String)> {
        let pkg = self.packages.iter().flatten().find(|p| {
            spec == p.name
                || spec
                    .strip_prefix(p.name.as_str())
                    .is_some_and(|r| r.starts_with('/'))
        })?;
        let rest = &spec[pkg.name.len()..];
        let subpath = if rest.is_empty() {
            ".".to_string()
        } else {
            format!(".{rest}")
        };
        Some((pkg.clone(), subpath))
    }

    /// A workspace package's target key for `spec`.
    fn package_key(&mut self, conn: &Connection, spec: &str) -> rusqlite::Result<Option<String>> {
        self.load_packages(conn)?;
        let Some((pkg, subpath)) = self.package_for(spec) else {
            return Ok(None);
        };
        if let Some(exports) = &pkg.exports {
            return match export_target(exports, &subpath) {
                Some(t) => self.place(conn, &pkg.dir, &t),
                // an in-repo package whose `exports` blocks (`null`) or omits the subpath:
                // a broken in-repo import, keyed by the path it names, never a package
                None => Ok(join(&pkg.dir, &subpath)),
            };
        }
        if subpath == "." {
            let mut first = None;
            for entry in &pkg.entries {
                let Some(k) = self.place(conn, &pkg.dir, entry)? else {
                    continue;
                };
                if self.indexed(conn, &k)? {
                    return Ok(Some(k));
                }
                first.get_or_insert(k);
            }
            return Ok(first.or_else(|| Some(pkg.dir.clone())));
        }
        self.place(conn, &pkg.dir, &subpath)
    }

    /// A package-relative target as a key: the in-repo file, else its `src/` twin of a
    /// `dist/` path, else the target itself.
    fn place(
        &mut self,
        conn: &Connection,
        dir: &str,
        target: &str,
    ) -> rusqlite::Result<Option<String>> {
        let Some(key) = join(dir, target) else {
            return Ok(None);
        };
        if self.indexed(conn, &key)? {
            return Ok(Some(key));
        }
        Ok(Some(src_twin(dir, &key).unwrap_or(key)))
    }

    /// Whether any resolution candidate of `key` is an indexed file.
    fn indexed(&mut self, conn: &Connection, key: &str) -> rusqlite::Result<bool> {
        if let Some(&e) = self.exists.get(key) {
            return Ok(e);
        }
        let mut st = conn.prepare_cached("SELECT 1 FROM files WHERE path = ?1")?;
        let mut found = false;
        for cand in crate::index::writer::resolution_candidates(key) {
            if st.query_row([&cand], |_| Ok(())).optional()?.is_some() {
                found = true;
                break;
            }
        }
        if self.exists.len() >= LOOKUP_CACHE_MAX {
            self.exists.clear();
        }
        self.exists.insert(key.to_string(), found);
        Ok(found)
    }

    // ---- configs ----

    /// The governing config of a directory: the nearest tsconfig/jsconfig upward.
    fn governing(&mut self, dir: &str) -> Option<usize> {
        let mut chain: Vec<String> = Vec::new();
        let mut d = dir.to_string();
        let found = loop {
            if let Some(&g) = self.governing.get(&d) {
                break g;
            }
            chain.push(d.clone());
            if let Some(idx) = self.config_in(&d) {
                break Some(idx);
            }
            match parent_of_dir(&d) {
                Some(p) => d = p.to_string(),
                None => break None,
            }
        };
        for c in chain {
            self.governing.insert(c, found);
        }
        found
    }

    /// The config file of exactly this directory, merged through its `extends`.
    fn config_in(&mut self, dir: &str) -> Option<usize> {
        for name in CONFIG_NAMES {
            let rel = file_in(dir, name);
            if let Some(cfg) = self.merged(&rel, 0) {
                self.configs.push(cfg);
                return Some(self.configs.len() - 1);
            }
        }
        None
    }

    /// The effective settings of config file `rel`, `depth` levels below a governing
    /// config; None when the file is absent. A function of (`rel`, `depth`) alone, so
    /// it is merged once: a cycle runs to the depth bound (TypeScript rejects one), and
    /// a wide `extends` graph costs at most configs × depth merges, not its paths.
    fn merged(&mut self, rel: &str, depth: usize) -> Option<Config> {
        let memo = (rel.to_string(), depth);
        if let Some(c) = self.merged.get(&memo) {
            return c.clone();
        }
        let cfg = self.raw_config(rel).map(|raw| {
            let mut cfg = Config {
                paths_dir: raw.dir.clone(),
                ..Config::default()
            };
            if depth < MAX_EXTENDS_DEPTH {
                for parent in &raw.extends {
                    self.extends_seen.insert(parent.clone());
                    if let Some(p) = self.merged(parent, depth + 1) {
                        cfg.overlay(&p);
                    }
                }
            }
            if raw.base_url.is_some() {
                cfg.base_url = raw.base_url.clone();
            }
            if let Some(rules) = &raw.paths {
                cfg.paths = Rc::clone(rules);
                cfg.paths_dir = raw.dir.clone();
            }
            cfg
        });
        self.merged.insert(memo, cfg.clone());
        cfg
    }

    fn raw_config(&mut self, rel: &str) -> Option<Raw> {
        if let Some(r) = self.raw.get(rel) {
            return r.clone();
        }
        let parsed = if self.parsed >= MAX_CONFIGS {
            // past the bound a config reads as absent; one that exists marks the run
            if self.root.join(rel).exists() {
                self.capped = true;
            }
            None
        } else {
            let parsed = self.read_json(rel).map(|v| {
                let dir = parent_dir(rel).to_string();
                parse_raw(&dir, v.as_ref())
            });
            // only a file that exists counts: probes for missing ones are memoized free
            self.parsed += parsed.is_some() as usize;
            parsed
        };
        self.raw.insert(rel.to_string(), parsed.clone());
        parsed
    }

    /// Read and parse a JSONC file: None when absent; Some(None) when present but past
    /// the size bound or not JSON (it still governs, with no settings).
    fn read_json(&mut self, rel: &str) -> Option<Option<Value>> {
        let text = self.read_text(rel)?;
        Some(text.and_then(|t| parse_jsonc(&t)))
    }

    /// The text of `rel` beneath the root, recorded in the fingerprint: None when
    /// absent, Some(None) when present but unreadable or oversized.
    fn read_text(&mut self, rel: &str) -> Option<Option<String>> {
        use crate::symbolgraph::{SourceReadFailure, read_source_beneath};
        match read_source_beneath(&self.root, Path::new(rel), MAX_CONFIG_BYTES as u64) {
            Ok(bytes) => {
                self.read
                    .insert(rel.to_string(), format!("{:x}", Sha256::digest(&bytes)));
                Some(String::from_utf8(bytes).ok())
            }
            Err(SourceReadFailure::Missing) => None,
            Err(e) => {
                self.read
                    .insert(rel.to_string(), format!("unread:{}", e.reason()));
                Some(None)
            }
        }
    }

    // ---- workspaces ----

    fn load_packages(&mut self, conn: &Connection) -> rusqlite::Result<()> {
        if self.packages.is_some() {
            return Ok(());
        }
        let mut globs: Vec<String> = Vec::new();
        if let Some(Some(v)) = self.read_json("package.json") {
            let list = match v.get("workspaces") {
                Some(Value::Array(a)) => Some(a),
                Some(Value::Object(o)) => o.get("packages").and_then(Value::as_array),
                _ => None,
            };
            globs.extend(
                list.into_iter()
                    .flatten()
                    .filter_map(Value::as_str)
                    .map(str::to_string),
            );
        }
        if let Some(Some(text)) = self.read_text("pnpm-workspace.yaml") {
            globs.extend(pnpm_packages(&text));
        }
        globs.truncate(MAX_WORKSPACE_GLOBS);
        let (include, exclude): (Vec<String>, Vec<String>) = globs
            .into_iter()
            .map(|g| g.trim().to_string())
            .partition(|g| !g.starts_with('!'));
        let include: Vec<String> = include.iter().filter_map(|g| clean_glob(g)).collect();
        let exclude: Vec<String> = exclude.iter().filter_map(|g| clean_glob(&g[1..])).collect();
        let mut packages: Vec<Package> = Vec::new();
        if !include.is_empty() {
            for dir in ts_dirs(conn)? {
                if dir.is_empty()
                    || !include.iter().any(|g| glob_match(g, &dir))
                    || exclude.iter().any(|g| glob_match(g, &dir))
                {
                    continue;
                }
                if packages.len() >= MAX_PACKAGES {
                    break;
                }
                let Some(Some(v)) = self.read_json(&file_in(&dir, "package.json")) else {
                    continue;
                };
                if let Some(p) = parse_package(&dir, &v) {
                    packages.push(p);
                }
            }
        }
        // one directory per name (the first by path), longest names first
        let mut seen = BTreeSet::new();
        packages.retain(|p| seen.insert(p.name.clone()));
        packages.sort_by(|a, b| b.name.len().cmp(&a.name.len()).then(a.name.cmp(&b.name)));
        self.packages = Some(packages);
        Ok(())
    }
}

/// The directories of indexed TS/JS files and all their ancestors ("" is the root).
fn ts_dirs(conn: &Connection) -> rusqlite::Result<BTreeSet<String>> {
    let mut dirs = BTreeSet::new();
    let sql = format!(
        "SELECT path FROM files WHERE lang IN ({})",
        Family::Ts.rules().langs
    );
    let mut st = conn.prepare(&sql)?;
    let mut rows = st.query([])?;
    while let Some(r) = rows.next()? {
        let path: String = r.get(0)?;
        let mut d = parent_dir(&path);
        loop {
            if !dirs.insert(d.to_string()) {
                break; // this directory and its ancestors are known
            }
            match parent_of_dir(d) {
                Some(p) => d = p,
                None => break,
            }
        }
    }
    Ok(dirs)
}

fn parse_raw(dir: &str, v: Option<&Value>) -> Raw {
    let mut raw = Raw {
        dir: dir.to_string(),
        ..Raw::default()
    };
    let Some(v) = v else {
        return raw;
    };
    let extends: Vec<&str> = match v.get("extends") {
        Some(Value::String(s)) => vec![s.as_str()],
        Some(Value::Array(a)) => a.iter().filter_map(Value::as_str).collect(),
        _ => Vec::new(),
    };
    for e in extends.into_iter().take(MAX_EXTENDS_LIST) {
        // only relative extends: a package config lives outside the index
        if !(e.starts_with("./") || e.starts_with("../")) {
            continue;
        }
        let with_ext = if e.ends_with(".json") {
            e.to_string()
        } else {
            format!("{e}.json")
        };
        if let Some(p) = join(dir, &with_ext) {
            raw.extends.push(p);
        }
    }
    let Some(opts) = v.get("compilerOptions") else {
        return raw;
    };
    if let Some(b) = opts.get("baseUrl").and_then(Value::as_str) {
        raw.base_url = join(dir, b);
    }
    if let Some(Value::Object(paths)) = opts.get("paths") {
        let mut rules = Vec::new();
        for (pattern, targets) in paths.iter().take(MAX_PATH_RULES) {
            let targets: Vec<String> = targets
                .as_array()
                .into_iter()
                .flatten()
                .filter_map(Value::as_str)
                .take(MAX_PATH_TARGETS)
                .map(str::to_string)
                .collect();
            if targets.is_empty() {
                continue;
            }
            let rule = match pattern.matches('*').count() {
                0 => Rule {
                    prefix: pattern.clone(),
                    suffix: None,
                    targets,
                },
                1 => {
                    let (p, s) = pattern.split_once('*').unwrap_or((pattern, ""));
                    Rule {
                        prefix: p.to_string(),
                        suffix: Some(s.to_string()),
                        targets,
                    }
                }
                _ => continue, // TypeScript rejects more than one `*`
            };
            rules.push(rule);
        }
        raw.paths = Some(Rc::new(rules));
    }
    raw
}

fn parse_package(dir: &str, v: &Value) -> Option<Package> {
    let name = v.get("name")?.as_str()?.trim();
    if name.is_empty() {
        return None;
    }
    let exports = v.get("exports").and_then(|e| {
        let entries: Vec<(String, Option<String>)> = match e {
            Value::Object(m) if m.keys().any(|k| k.starts_with('.')) => m
                .iter()
                .filter(|(k, _)| k.starts_with('.'))
                .take(MAX_EXPORTS)
                .map(|(k, t)| (k.clone(), choose_condition(t, 0)))
                .collect(),
            Value::Null => return None,
            other => vec![(".".to_string(), choose_condition(other, 0))],
        };
        Some(entries)
    });
    let entries = ["types", "typings", "main"]
        .iter()
        .filter_map(|k| v.get(*k).and_then(Value::as_str))
        .map(str::to_string)
        .collect();
    Some(Package {
        name: name.to_string(),
        dir: dir.to_string(),
        exports,
        entries,
    })
}

/// The target an `exports` value selects: a string; the first usable element of a
/// fallback list; of a conditions object, `types` > `import` > `default` > `require`.
fn choose_condition(v: &Value, depth: usize) -> Option<String> {
    if depth > MAX_CONDITION_DEPTH {
        return None;
    }
    match v {
        Value::String(s) => Some(s.clone()),
        Value::Array(a) => a.iter().find_map(|x| choose_condition(x, depth + 1)),
        Value::Object(m) => ["types", "import", "default", "require"]
            .iter()
            .filter_map(|c| m.get(*c))
            .find_map(|x| choose_condition(x, depth + 1)),
        _ => None,
    }
}

/// The `exports` target of a subpath: an exact key, else the `*` pattern with the
/// longest prefix, its `*` substituted.
fn export_target(exports: &[(String, Option<String>)], subpath: &str) -> Option<String> {
    if let Some((_, t)) = exports.iter().find(|(k, _)| k == subpath) {
        return t.clone();
    }
    let (target, star) = exports
        .iter()
        .filter_map(|(k, t)| {
            let (p, s) = k.split_once('*')?;
            let fits = subpath.len() >= p.len() + s.len()
                && subpath.starts_with(p)
                && subpath.ends_with(s);
            fits.then(|| (p.len(), t, &subpath[p.len()..subpath.len() - s.len()]))
        })
        .max_by_key(|(len, _, _)| *len)
        .map(|(_, t, star)| (t, star))?;
    target.as_ref().map(|t| t.replace('*', star))
}

/// For a key under the package's `dist/`, the same path under `src/` without a type
/// declaration extension (`dist/index.d.ts` → `src/index`; `dist/a.js` → `src/a.js`,
/// which the `.js` → `.ts` candidates resolve).
fn src_twin(dir: &str, key: &str) -> Option<String> {
    let inner = match dir {
        "" => key,
        d => key.strip_prefix(d)?.strip_prefix('/')?,
    };
    let rest = inner.strip_prefix("dist/")?;
    let rest = [".d.ts", ".d.mts", ".d.cts"]
        .iter()
        .find_map(|ext| rest.strip_suffix(ext))
        .unwrap_or(rest);
    Some(file_in(dir, &format!("src/{rest}")))
}

/// `packages:` items of a pnpm-workspace.yaml (a line scanner, not a YAML parser).
fn pnpm_packages(text: &str) -> Vec<String> {
    // a quoted scalar ends at its closing quote (a ` #` inside it is text); a plain
    // one at a ` #` comment
    let unquote = |s: &str| {
        let s = s.trim();
        match s.chars().next() {
            Some(q @ ('\'' | '"')) => {
                let inner = &s[1..];
                inner.find(q).map_or(inner, |i| &inner[..i]).to_string()
            }
            _ => s.find(" #").map_or(s, |i| &s[..i]).trim().to_string(),
        }
    };
    let mut out = Vec::new();
    let mut inside = false;
    for line in text.lines() {
        let t = line.trim_end();
        let body = t.trim_start();
        if body.is_empty() || body.starts_with('#') {
            continue;
        }
        let indented = body.len() != t.len();
        if inside && let Some(item) = body.strip_prefix('-') {
            out.push(unquote(item));
            continue;
        }
        if indented {
            continue;
        }
        inside = false;
        if let Some(rest) = body.strip_prefix("packages:") {
            let rest = rest.trim();
            match rest.strip_prefix('[') {
                Some(flow) => {
                    let flow = flow.split(']').next().unwrap_or("");
                    out.extend(flow.split(',').map(unquote).filter(|s| !s.is_empty()));
                }
                None => inside = rest.is_empty() || rest.starts_with('#'),
            }
        }
    }
    out.retain(|s| !s.is_empty());
    out
}

fn clean_glob(g: &str) -> Option<String> {
    let g = g.trim().trim_start_matches("./").trim_end_matches('/');
    (!g.is_empty() && !g.starts_with('/') && !g.split('/').any(|s| s == ".."))
        .then(|| g.to_string())
}

/// Workspace glob match on directory segments: `**` spans any number of segments, `*`
/// and `?` stay inside one. Both levels use the iterative wildcard match, so a glob with
/// many stars costs pattern × input steps, never a backtracking blow-up.
fn glob_match(glob: &str, dir: &str) -> bool {
    let p: Vec<&str> = glob.split('/').collect();
    let d: Vec<&str> = dir.split('/').collect();
    wildcard(
        &p,
        &d,
        |s| *s == "**",
        |ps, ds| {
            wildcard(
                ps.as_bytes(),
                ds.as_bytes(),
                |c| *c == b'*',
                |pc, dc| *pc == b'?' || pc == dc,
            )
        },
    )
}

/// Whether `pat` matches all of `input`, where a star element matches any run of
/// input elements and every other element matches one: the greedy match that
/// backtracks only to the last star, O(pattern × input).
fn wildcard<P, I>(
    pat: &[P],
    input: &[I],
    is_star: impl Fn(&P) -> bool,
    one: impl Fn(&P, &I) -> bool,
) -> bool {
    let (mut pi, mut ii) = (0, 0);
    // (pattern index after the last star, input index it was tried at)
    let mut star: Option<(usize, usize)> = None;
    while ii < input.len() {
        if pi < pat.len() && is_star(&pat[pi]) {
            star = Some((pi + 1, ii));
            pi += 1;
        } else if pi < pat.len() && one(&pat[pi], &input[ii]) {
            pi += 1;
            ii += 1;
        } else if let Some((sp, si)) = star {
            // the last star takes one more input element
            star = Some((sp, si + 1));
            pi = sp;
            ii = si + 1;
        } else {
            return false;
        }
    }
    pat[pi..].iter().all(&is_star)
}

/// Strip JSONC comments and trailing commas; None past [`MAX_CONFIG_BYTES`].
pub fn strip_jsonc(input: &str) -> Option<String> {
    if input.len() > MAX_CONFIG_BYTES {
        return None;
    }
    let input = input.strip_prefix('\u{feff}').unwrap_or(input);
    let b = input.as_bytes();
    let mut out = String::with_capacity(input.len());
    let mut i = 0;
    while i < b.len() {
        match b[i] {
            b'"' => {
                let start = i;
                i += 1;
                while i < b.len() {
                    match b[i] {
                        b'\\' => i += 2,
                        b'"' => {
                            i += 1;
                            break;
                        }
                        _ => i += 1,
                    }
                }
                let end = i.min(b.len());
                out.push_str(&input[start..end]);
                i = end;
            }
            b'/' if b.get(i + 1) == Some(&b'/') => {
                while i < b.len() && b[i] != b'\n' {
                    i += 1;
                }
            }
            b'/' if b.get(i + 1) == Some(&b'*') => {
                i += 2;
                while i < b.len() && !(b[i] == b'*' && b.get(i + 1) == Some(&b'/')) {
                    i += 1;
                }
                i = (i + 2).min(b.len());
                out.push(' ');
            }
            c @ (b'}' | b']') => {
                let kept = out.trim_end().len();
                if out[..kept].ends_with(',') {
                    out.truncate(kept - 1);
                }
                out.push(c as char);
                i += 1;
            }
            _ => {
                let start = i;
                while i < b.len() && !matches!(b[i], b'"' | b'/' | b'}' | b']') {
                    i += 1;
                }
                if i == start {
                    // a lone `/`: not a comment
                    i += 1;
                }
                out.push_str(&input[start..i]);
            }
        }
    }
    Some(out)
}

/// Parse a JSONC document (comments, trailing commas) within the size bound.
pub fn parse_jsonc(input: &str) -> Option<Value> {
    serde_json::from_str(&strip_jsonc(input)?).ok()
}

/// The directory part of a repository path ("" at the root).
fn parent_dir(path: &str) -> &str {
    path.rsplit_once('/').map_or("", |(d, _)| d)
}

/// The parent of a repository directory; None for the root.
fn parent_of_dir(dir: &str) -> Option<&str> {
    match dir {
        "" => None,
        d => Some(parent_dir(d)),
    }
}

fn file_in(dir: &str, name: &str) -> String {
    match dir {
        "" => name.to_string(),
        d => format!("{d}/{name}"),
    }
}

/// `rel` joined to the repository directory `base`, normalized; None when it is absolute
/// or climbs out of the repository.
fn join(base: &str, rel: &str) -> Option<String> {
    if rel.starts_with('/') || rel.contains('\\') {
        return None;
    }
    let mut parts: Vec<&str> = base.split('/').filter(|s| !s.is_empty()).collect();
    for seg in rel.split('/') {
        match seg {
            "" | "." => {}
            ".." => {
                parts.pop()?;
            }
            s => parts.push(s),
        }
    }
    Some(parts.join("/"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn jsonc_comments_and_trailing_commas_are_stripped() {
        let text = r#"{
  // a line comment with "quotes" and a , comma
  "compilerOptions": {
    /* a block
       comment */ "baseUrl": ".",
    "paths": { "~/*": ["src/*",], },
    "url": "http://example.com/a//b", // not a comment inside the string
    "esc": "a \" // still a string",
  },
}"#;
        let v = parse_jsonc(text).expect("parses");
        assert_eq!(v["compilerOptions"]["baseUrl"], ".");
        assert_eq!(v["compilerOptions"]["paths"]["~/*"][0], "src/*");
        assert_eq!(v["compilerOptions"]["url"], "http://example.com/a//b");
        assert_eq!(v["compilerOptions"]["esc"], "a \" // still a string");
        // a comma inside a string before a closing bracket stays
        assert_eq!(parse_jsonc(r#"["a,"]"#).unwrap()[0], "a,");
        assert_eq!(parse_jsonc("\u{feff}{\"a\": 1}").unwrap()["a"], 1);
        // an unterminated comment or string does not panic
        assert!(parse_jsonc("{\"a\": 1 /* open").is_none());
        assert!(parse_jsonc("{\"a").is_none());
    }

    #[test]
    fn jsonc_input_past_the_size_bound_is_not_parsed() {
        let big = format!("{{\"a\": \"{}\"}}", "x".repeat(MAX_CONFIG_BYTES));
        assert!(strip_jsonc(&big).is_none());
        let fits = format!("{{\"a\": \"{}\"}}", "x".repeat(MAX_CONFIG_BYTES - 16));
        assert!(parse_jsonc(&fits).is_some());
    }

    /// The key a `paths` match gives when no target is indexed (its first target).
    fn first_key(cfg: &Config, spec: &str) -> Option<String> {
        cfg.paths_candidates(spec)
            .and_then(|(_, keys)| keys.into_iter().next())
    }

    fn write(root: &Path, rel: &str, text: &str) {
        let p = root.join(rel);
        std::fs::create_dir_all(p.parent().unwrap()).unwrap();
        std::fs::write(p, text).unwrap();
    }

    #[test]
    fn extends_chains_merge_and_a_cycle_stops() {
        let dir = tempfile::TempDir::new().unwrap();
        let root = dir.path();
        // a → b → a: the cycle runs to the depth bound; b's paths and a's own baseUrl
        // survive
        write(
            root,
            "app/tsconfig.json",
            r#"{ "extends": "../base/b", "compilerOptions": { "baseUrl": "." } }"#,
        );
        write(
            root,
            "base/b.json",
            r#"{ "extends": "../app/tsconfig.json", "compilerOptions": { "paths": { "@x/*": ["lib/*"] } } }"#,
        );
        let mut m = TsModules::new(root);
        let g = m.governing("app/src/deep").expect("governed");
        let cfg = m.configs[g].clone();
        assert_eq!(cfg.base_url.as_deref(), Some("app"));
        // paths resolve against the effective baseUrl
        assert_eq!(first_key(&cfg, "@x/y").as_deref(), Some("app/lib/y"));
        // the walk is cached for every directory it passed
        assert_eq!(m.governing.get("app/src"), Some(&Some(g)));
        assert_eq!(m.governing("other"), None);
    }

    #[test]
    fn extends_stop_at_the_depth_bound() {
        let dir = tempfile::TempDir::new().unwrap();
        let root = dir.path();
        // c0 → c1 → ... → c6; only c6 sets paths, past the bound
        write(root, "tsconfig.json", r#"{ "extends": "./c1.json" }"#);
        for i in 1..6 {
            write(
                root,
                &format!("c{i}.json"),
                &format!(r#"{{ "extends": "./c{}.json" }}"#, i + 1),
            );
        }
        write(
            root,
            "c6.json",
            r#"{ "compilerOptions": { "paths": { "deep": ["d.ts"] } } }"#,
        );
        let mut m = TsModules::new(root);
        let g = m.governing("").unwrap();
        assert!(m.configs[g].paths.is_empty());
        // c4 is within the bound from the root config
        write(
            root,
            "c4.json",
            r#"{ "compilerOptions": { "paths": { "deep": ["d4.ts"] } } }"#,
        );
        let mut m = TsModules::new(root);
        let g = m.governing("").unwrap();
        assert_eq!(first_key(&m.configs[g], "deep").as_deref(), Some("d4.ts"));
    }

    #[test]
    fn a_wide_extends_graph_is_merged_once_per_config_and_depth() {
        let dir = tempfile::TempDir::new().unwrap();
        let root = dir.path();
        // 40 configs, each extending all 40 in a list: unbounded, 40^4 merges; capped at
        // 16 entries a list and merged once per (config, depth), at most 40 × 5
        let list = (0..40)
            .map(|i| format!("\"./c{i}.json\""))
            .collect::<Vec<_>>()
            .join(",");
        write(
            root,
            "tsconfig.json",
            &format!(r#"{{ "extends": [{list}] }}"#),
        );
        for i in 0..40 {
            write(
                root,
                &format!("c{i}.json"),
                &format!(
                    r#"{{ "extends": [{list}], "compilerOptions": {{ "paths": {{ "p{i}": ["t{i}"] }} }} }}"#
                ),
            );
        }
        let mut m = TsModules::new(root);
        let t = std::time::Instant::now();
        let g = m.governing("").unwrap();
        assert!(
            t.elapsed() < std::time::Duration::from_secs(2),
            "{:?}",
            t.elapsed()
        );
        assert!(
            m.merged.len() <= 41 * (MAX_EXTENDS_DEPTH + 1),
            "{}",
            m.merged.len()
        );
        // the last listed parent within the cap wins: c15
        assert_eq!(first_key(&m.configs[g], "p15").as_deref(), Some("t15"));
        assert_eq!(first_key(&m.configs[g], "p16"), None);
    }

    #[test]
    fn paths_patterns_pick_exact_then_the_longest_prefix() {
        let raw = parse_raw(
            "web",
            Some(&serde_json::json!({
                "compilerOptions": { "paths": {
                    "@app/*": ["src/*"],
                    "@app/core/*": ["core/src/*"],
                    "@app/core": ["core/src/index.ts"],
                    "a*b*": ["never"],
                } }
            })),
        );
        let cfg = Config {
            base_url: None,
            paths: raw.paths.unwrap(),
            paths_dir: "web".into(),
        };
        assert_eq!(cfg.paths.len(), 3);
        assert_eq!(
            first_key(&cfg, "@app/core").as_deref(),
            Some("web/core/src/index.ts")
        );
        assert_eq!(
            first_key(&cfg, "@app/core/x").as_deref(),
            Some("web/core/src/x")
        );
        assert_eq!(first_key(&cfg, "@app/ui").as_deref(), Some("web/src/ui"));
        assert_eq!(first_key(&cfg, "react"), None);
        assert!(!cfg.existence_dependent());

        // every target is a candidate, in order; a catch-all or a node_modules target
        // makes the key depend on which files are indexed
        let raw = parse_raw(
            "",
            Some(&serde_json::json!({
                "compilerOptions": { "paths": {
                    "*": ["node_modules/*", "src/types/*"],
                    "@x/*": ["a/*", "b/*"],
                } }
            })),
        );
        let cfg = Config {
            base_url: None,
            paths: raw.paths.unwrap(),
            paths_dir: String::new(),
        };
        let (rule, keys) = cfg.paths_candidates("react").unwrap();
        assert!(rule.catch_all());
        assert_eq!(keys, vec!["node_modules/react", "src/types/react"]);
        let (rule, keys) = cfg.paths_candidates("@x/y").unwrap();
        assert!(!rule.catch_all());
        assert_eq!(keys, vec!["a/y", "b/y"]);
        assert!(cfg.existence_dependent());
    }

    #[test]
    fn exports_conditions_and_patterns() {
        let pkg = parse_package(
            "packages/core",
            &serde_json::json!({
                "name": "@acme/core",
                "exports": {
                    ".": { "require": "./dist/index.cjs", "import": "./dist/index.js", "types": "./dist/index.d.ts" },
                    "./feature/*": { "default": "./dist/feature/*.js" },
                    "./internal/*": null,
                    "./package.json": "./package.json"
                }
            }),
        )
        .unwrap();
        let ex = pkg.exports.as_ref().unwrap();
        assert_eq!(export_target(ex, ".").as_deref(), Some("./dist/index.d.ts"));
        assert_eq!(
            export_target(ex, "./feature/a").as_deref(),
            Some("./dist/feature/a.js")
        );
        assert_eq!(export_target(ex, "./internal/x"), None);
        assert_eq!(export_target(ex, "./missing"), None);
        let sugar = parse_package(
            "p",
            &serde_json::json!({"name": "p", "exports": "./main.js"}),
        )
        .unwrap();
        assert_eq!(
            export_target(sugar.exports.as_ref().unwrap(), ".").as_deref(),
            Some("./main.js")
        );
        let conds = parse_package(
            "p",
            &serde_json::json!({"name": "p", "exports": {"node": "./n.js", "default": "./d.js"}}),
        )
        .unwrap();
        assert_eq!(
            export_target(conds.exports.as_ref().unwrap(), ".").as_deref(),
            Some("./d.js")
        );
        assert_eq!(
            src_twin("packages/core", "packages/core/dist/index.d.ts").as_deref(),
            Some("packages/core/src/index")
        );
        assert_eq!(src_twin("packages/core", "packages/core/lib/x.js"), None);
    }

    #[test]
    fn workspace_globs_and_pnpm_lists() {
        assert!(glob_match("packages/*", "packages/core"));
        assert!(!glob_match("packages/*", "packages/core/src"));
        assert!(glob_match("apps/**", "apps/web/next"));
        assert!(glob_match("libs/ui-*", "libs/ui-kit"));
        assert!(!glob_match("libs/ui-*", "libs/core"));
        assert!(glob_match("**", "a/b/c"));
        assert!(glob_match("a/**/c", "a/c"));
        assert!(glob_match("a/**/c", "a/x/y/c"));
        assert!(!glob_match("a/**/c", "a/x/y/d"));
        assert!(glob_match("p?ck*/*-ui", "packages/web-ui"));
        assert!(glob_match("*a*b*", "xaybz"));
        assert!(!glob_match("*a*b*", "xbya"));
        // many stars against a long non-match stay linear-ish, not exponential
        let stars = format!("{}b", "a*".repeat(40));
        let long = "a".repeat(4000);
        let t = std::time::Instant::now();
        assert!(!glob_match(&stars, &long));
        let deep = format!("{}x", "**/".repeat(40));
        let dir = vec!["d"; 200].join("/");
        assert!(!glob_match(&deep, &dir));
        assert!(
            t.elapsed() < std::time::Duration::from_secs(2),
            "{:?}",
            t.elapsed()
        );
        let yaml = "# comment\npackages:\n  - 'packages/*'\n  - \"apps/**\" # trailing\n  - '!**/test/**'\ncatalog:\n  - nope\n";
        assert_eq!(
            pnpm_packages(yaml),
            vec!["packages/*", "apps/**", "!**/test/**"]
        );
        assert_eq!(
            pnpm_packages("packages: ['a/*', \"b\"]\n"),
            vec!["a/*", "b"]
        );
        assert_eq!(pnpm_packages("packages:\n- libs/*\n"), vec!["libs/*"]);
        // a ` #` inside a quoted scalar is text; after it, a comment
        assert_eq!(
            pnpm_packages("packages:\n  - 'tools/a #b' # c\n  - \"x #y\"\n  - plain #z\n"),
            vec!["tools/a #b", "x #y", "plain"]
        );
        assert_eq!(
            pnpm_packages("packages: ['a #1', \"b\"] # done\n"),
            vec!["a #1", "b"]
        );
    }

    #[test]
    fn joins_stay_inside_the_repository() {
        assert_eq!(join("a/b", "../c").as_deref(), Some("a/c"));
        assert_eq!(join("", "./src/x").as_deref(), Some("src/x"));
        assert_eq!(join("a", "../../x"), None);
        assert_eq!(join("a", "/etc/passwd"), None);
        // the usual names anywhere; another JSON file only when a stored trigger names
        // it, or when no triggers are stored (an older index)
        let t = Some("tsconfig.base.json\nconfigs/base.json");
        assert!(is_config_path("packages/core/package.json", t));
        assert!(is_config_path("apps/web/tsconfig.json", Some("")));
        assert!(is_config_path("tsconfig.base.json", t));
        assert!(is_config_path("configs/base.json", t));
        assert!(is_config_path("pnpm-workspace.yaml", Some("")));
        assert!(!is_config_path("src/a.ts", None));
        assert!(!is_config_path("package-lock.json", t));
        assert!(!is_config_path("test/fixtures/data.json", t));
        assert!(!is_config_path("tsconfig.base.json", Some("")));
        assert!(is_config_path("test/fixtures/data.json", None));
        assert!(is_config_path("test/fixtures/data.json", Some("*")));
    }

    /// A files table holding these TS paths.
    fn files_db(paths: &[String]) -> Connection {
        let conn = Connection::open_in_memory().unwrap();
        conn.execute_batch("CREATE TABLE files (id INTEGER PRIMARY KEY, path TEXT, lang TEXT)")
            .unwrap();
        for p in paths {
            conn.execute(
                "INSERT INTO files (path, lang) VALUES (?1, 'typescript')",
                [p],
            )
            .unwrap();
        }
        conn
    }

    #[test]
    fn missing_config_probes_do_not_spend_the_config_bound() {
        let dir = tempfile::TempDir::new().unwrap();
        let root = dir.path();
        // far more config-less directories than the bound, then one config sorting last
        let mut paths: Vec<String> = (0..MAX_CONFIGS + 100)
            .map(|i| format!("d{i:05}/m.ts"))
            .collect();
        paths.push("zz/src/a.ts".into());
        write(
            root,
            "zz/tsconfig.json",
            r#"{ "compilerOptions": { "paths": { "@z/*": ["lib/*"] } } }"#,
        );
        let conn = files_db(&paths);
        let mut m = TsModules::new(root);
        let fp = m.fingerprint(&conn).unwrap();
        assert!(!fingerprint_is_capped(&fp), "{fp}");
        let g = m.governing("zz/src").expect("zz's config governs");
        assert_eq!(
            first_key(&m.configs[g], "@z/b").as_deref(),
            Some("zz/lib/b")
        );
        assert_eq!(m.parsed, 1);
    }

    #[test]
    fn configs_past_the_bound_read_as_absent_and_mark_the_fingerprint() {
        let dir = tempfile::TempDir::new().unwrap();
        let root = dir.path();
        let mut paths = Vec::new();
        for i in 0..MAX_CONFIGS + 2 {
            paths.push(format!("d{i:05}/m.ts"));
            write(root, &format!("d{i:05}/tsconfig.json"), "{}");
        }
        let conn = files_db(&paths);
        let mut m = TsModules::new(root);
        let fp = m.fingerprint(&conn).unwrap();
        assert!(fingerprint_is_capped(&fp), "{fp}");
        assert!(!fingerprint_is_existence_dependent(&fp), "{fp}");
        assert_eq!(m.parsed, MAX_CONFIGS);
        // the last directories in sorted order are past the bound
        assert!(m.governing("d00000").is_some());
        assert_eq!(m.governing(&format!("d{:05}", MAX_CONFIGS + 1)), None);
        // a run that looks up the last directory alone would find its config; primed,
        // it drops the same ones a full build drops
        let mut lazy = TsModules::new(root);
        assert!(
            lazy.governing(&format!("d{:05}", MAX_CONFIGS + 1))
                .is_some()
        );
        let mut primed = TsModules::new(root);
        primed.prime(&conn).unwrap();
        assert_eq!(primed.governing(&format!("d{:05}", MAX_CONFIGS + 1)), None);
    }

    #[test]
    fn extends_targets_with_names_of_their_own_are_triggers() {
        let dir = tempfile::TempDir::new().unwrap();
        let root = dir.path();
        write(
            root,
            "app/tsconfig.json",
            r#"{ "extends": ["../configs/base", "../tsconfig.json", "../configs/missing.json"] }"#,
        );
        write(root, "configs/base.json", "{}");
        let mut m = TsModules::new(root);
        m.governing("app/src");
        // a missing target is a trigger too: its creation must re-read the configs
        assert_eq!(m.triggers(), "configs/base.json\nconfigs/missing.json");
    }
}
