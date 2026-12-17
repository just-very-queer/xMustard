//! Scope and import resolver for Go, TS/JS, Rust, Python and Java (WS-17 and WS-39,
//! PAR-IMP-01, PAR-IMP-05).
//!
//! For each file of those languages it binds the file's references to symbols and writes typed
//! symbol edges (`edges.layer = 'symbol'`): CALLS, USES, ACCESSES (read/write), EXTENDS,
//! IMPLEMENTS, IMPORTS, HAS_METHOD and HAS_PROPERTY. Each edge carries a confidence
//! tier (same-file 0.95, import-scoped 0.9, global 0.5), a provenance (`scope` for
//! scope-proven bindings, `lexical` for the global name-only fallback) and a reason.
//! The lexical file edges (`structure`/`flow` layers) stay as the fallback for every
//! language.
//!
//! Binding order for a plain name: local binding (no edge; a Java call never names one,
//! and a binding scoped to one expression or block, such as a Python comprehension
//! target or a Java enhanced-for variable, leaves an enclosing declaration of the name
//! ambiguous), same file, then the language's import scope (TS named/default imports,
//! a default one by the export named `default` first, and re-export chains, with
//! non-relative specifiers mapped by tsconfig `paths`/`baseUrl` and workspace packages
//! in `ts_config`; the Go
//! package's other files and dot imports; for Rust, Python and Java the names their
//! `use`/`import` rows bind, wildcard imports, re-exports and Java's own package), then
//! a unique top-level definition anywhere in the family (global tier, every family but
//! Go). A member access (`q.name`) is
//! typed through its qualifier: `this`/`super`, a local whose declaration names or
//! constructs its type (receivers, typed parameters, `new T()`, `&T{}`, `NewT()`), a
//! namespace import or Go package qualifier, or a declared type (static access).
//! Members are searched along the type's method resolution order (`mro`): first-wins
//! depth-first for Go, TS/JS, Rust (own impls, then implemented traits) and Java (class
//! chain, then interfaces), C3 for Python. `self`/`this` name the enclosing type (a Rust
//! `impl` block stands for its type); a Java bare name may be a member of an enclosing
//! class. A dotted qualifier is typed through its head: member types reached from a
//! type are static accesses (`Outer.Inner.f()`, `models.User.get()` after
//! `from app import models`), and a Java fully qualified name binds through its package
//! (`com.acme.Util.f()`). A qualifier whose type is not known leaves its member untyped
//! (`receiver_untyped`, kept): its head is `self`, a parameter or a local the extractor
//! binds (`self.repo`, `x.repo`), a field of an enclosing Java type (`repo`), or, for a
//! dotted qualifier, any other in-repo name in scope (`Repo.instance`, a module-level
//! `settings.db`, `config.settings.db` after `import config`). A binding scoped to an
//! expression or block types its receiver only where no enclosing declaration names it
//! (a Java field `o` and `for (Order o : os) {} o.ship()` leave `ship` untyped). A
//! member reached through a head only the global tier names keeps that tier. Only a
//! head an import binds outside the repository (`os.path`), or that nothing declares,
//! is External.
//!
//! What cannot be bound exactly is counted per file, name and cause in
//! `resolve_drops` (see `counters`): the epistemic envelope of impact queries.
//!
//! Names inside comments and string literals never reach the resolver: extraction
//! records no references for them.
//!
//! This is a reimplementation from public design descriptions of scope-resolving code
//! graphs; no third-party resolver code is used.

pub mod counters;
pub mod emit;
pub mod imports_go;
pub mod imports_java;
pub mod imports_python;
pub mod imports_rust;
pub mod imports_ts;
pub mod manifests;
pub mod mro;
pub mod scope;
pub mod ts_config;

use std::collections::{BTreeSet, HashMap, HashSet};
use std::path::Path;
use std::rc::Rc;

use rusqlite::{Connection, params};

use counters::{Cause, FileDrops, ResolveCounters};
use emit::{Edges, Target, edge_kind, member_kind};
use imports_go::{Modules, Qualifier};
use imports_ts::Binding;
use scope::{Bare, Bind, Db, Family, FileCtx, Found, Local, Module, Names, Ref, Scheme, Sym, Tier};

use super::edges::STOPWORD_SYMBOLS;
use super::facts::ref_kind;
use super::meta;
use super::testkind::go_outside_package_build;

/// Bump when resolution output changes for the same facts. Part of the analyzer
/// version, so a change forces a full rebuild.
///
/// 5 (G-UNTYPED, one above main's 4): a dotted or field receiver whose type is not
/// known gives a kept `receiver_untyped` drop instead of an uncounted External, dotted
/// qualifiers are typed through in-repo modules and Java fully qualified names, and a
/// binding scoped to one expression or block leaves an enclosing declaration of its
/// name ambiguous. The stored edges and drops change for the same facts.
///
/// 6 (C-TESTKIND, one above main's 5): Go package lookups skip exactly the files the
/// Go toolchain leaves out of a package's build
/// (`testkind::go_outside_package_build`: `_test.go` and `testdata/`), so a
/// `test_utils.go` or a package under `test/` is an import target again.
///
/// 7 (EVAL-ROT, one above main's 6): an incremental update re-resolves what a full
/// build would (Go importers by import path, Java and leading-segment importers of an
/// added module, calls typed through a renamed type), so an index updated in place
/// matches its rebuild; indexes written by revision 6 updates may not.
///
/// 8 (G-PLACE, one above main's 7): in-repo modules are placed through manifest and
/// layout roots (an unplaced one gives a kept `unplaced_module` drop, two equal roots an
/// `ambiguous` one), and the Rust module-`self` qualifier binds the file's module.
///
/// 9 (G-PYIMPORT, one above main's 8): a Python import in a function or under
/// `if TYPE_CHECKING:` gives IMPORTS edges with reason `lazy-import` or `type-import`
/// (an indented one in a lexically read file `indented-import`) instead of `py-import`,
/// and two import rows binding the same edge keep the reason that forces initialization
/// (and its module) whichever came first, in every language with IMPORTS edges.
pub const RESOLVER_REVISION: u32 = 9;

/// Global-tier names shorter than this are too common to bind by name alone.
const MIN_GLOBAL_NAME: usize = 4;
/// Global lookups cached per run before the cache is cleared (bounded transient).
const GLOBAL_CACHE_MAX: usize = 4096;
/// Base-type levels searched for a member, and types in one hierarchy.
const MAX_INHERITANCE_DEPTH: usize = 4;
const MAX_HIERARCHY: usize = 32;
/// Re-export chains followed at most this deep (Rust `pub use`, Python `__init__`).
const MAX_REEXPORT_DEPTH: usize = 6;
/// Hierarchies cached per run before the cache is cleared.
/// Same-named impl methods of other types read before those of the type are picked out.
const IMPL_CANDIDATES: usize = 16;
const HIERARCHY_CACHE_MAX: usize = 256;
/// Heads of Java fully qualified names cached per run before the cache is cleared.
const JAVA_HEADS_MAX: usize = 1024;
/// Files of one imported Go package that get a file-level IMPORTS edge.
const MAX_PACKAGE_IMPORT_EDGES: usize = 64;

/// Reference kinds that can bind to a symbol (bindings, import and export names and
/// lexical-scanner words cannot).
const RESOLVED_KINDS: &[u8] = &[
    ref_kind::CALL,
    ref_kind::MEMBER_CALL,
    ref_kind::READ,
    ref_kind::MEMBER,
    ref_kind::TYPE,
    ref_kind::WRITE,
    ref_kind::EXTENDS,
    ref_kind::IMPLEMENTS,
];

/// Languages the resolver owns (`files.lang`).
pub fn resolves(lang: &str) -> bool {
    Family::of(lang).is_some()
}

/// Symbol kinds that name a type.
const TYPE_KINDS: &[&str] = &[
    "Class",
    "Struct",
    "Interface",
    "Enum",
    "TypeAlias",
    "Namespace",
    "Trait",
    "Impl",
];

fn is_type(s: &Sym) -> bool {
    TYPE_KINDS.contains(&s.kind.as_str())
}

fn retag(found: Found, reason: &'static str) -> Found {
    match found {
        Found::Hit(s, tier, _) => Found::Hit(s, tier, reason),
        other => other,
    }
}

/// Per-file state of one resolution.
struct FileRun {
    ctx: FileCtx,
    local: Local,
    edges: Edges,
    drops: FileDrops,
    /// Plain-name lookups from this file's scope.
    lookups: HashMap<String, Found>,
    /// (type id, member name) → member.
    members: HashMap<(i64, String), Option<Member>>,
    /// (type id, name) → the non-callable member a bare qualifier names (`value_member`).
    values: HashMap<(i64, String), Option<Sym>>,
}

/// A member found on a type, and whether the search was ambiguous (overloads, an
/// inconsistent C3 order).
#[derive(Clone)]
struct Member {
    sym: Sym,
    ambiguous: bool,
}

/// What an otherwise unbound qualifier names in scope (`value_head`, `module_head`).
enum Head {
    /// A value whose type is not known here: its members are untyped.
    Value,
    /// A type reached through the qualifier, with the binding's reason: a static access
    /// through it (`Outer.Inner`, `models.User`), or a Java `Outer.this`; and the tier
    /// that bound the qualifier's head, which caps the member's (a head only the global
    /// tier names is a name match, and so is a member reached through it).
    Type(Sym, &'static str, Tier),
    /// A head the resolver could not bind exactly, for a kept cause (`Unresolved`,
    /// `Ambiguous`, `UnresolvedModule`): the member fails with the same cause, as it
    /// does through a one-segment qualifier.
    Unbound(Cause),
    /// The member itself, when the whole qualifier names a module (a Java fully
    /// qualified package or class).
    Found(Found),
}

/// A type's search order: itself, then its bases as the family's rules order them.
struct Hierarchy {
    order: Vec<Sym>,
    consistent: bool,
}

/// The module systems of the families that have module files.
type Schemes = HashMap<Family, Box<dyn Scheme>>;

pub struct Resolver<'c> {
    db: Db<'c>,
    modules: Modules,
    schemes: Schemes,
    globals: HashMap<(Family, String), Global>,
    hierarchies: HashMap<i64, Rc<Hierarchy>>,
    /// First segments of Java dotted qualifiers nothing binds, and whether a Java file
    /// lies below a directory of that name: a fully qualified name is looked up as a
    /// package only then (`module_head`), so `java.util.Objects.f()` in a repository
    /// without a `java` directory costs one bounded query per distinct head, not one
    /// path scan per prefix.
    java_heads: HashMap<String, bool>,
    pub counters: ResolveCounters,
}

impl<'c> Resolver<'c> {
    pub fn new(conn: &'c Connection, root: &Path) -> Resolver<'c> {
        Resolver {
            db: Db { conn },
            modules: Modules::new(root),
            schemes: HashMap::from([
                (
                    Family::Rust,
                    Box::new(imports_rust::Rust::new(root)) as Box<dyn Scheme>,
                ),
                (Family::Python, Box::new(imports_python::Python::new(root))),
                (Family::Java, Box::new(imports_java::Java::default())),
            ]),
            globals: HashMap::new(),
            hierarchies: HashMap::new(),
            java_heads: HashMap::new(),
            counters: ResolveCounters::default(),
        }
    }

    /// Recompute file `fid`'s symbol edges and drops. Returns edges written (0 for
    /// languages the resolver does not own and for files without facts).
    pub fn resolve_file(&mut self, fid: i64) -> rusqlite::Result<usize> {
        let conn = self.db.conn;
        conn.prepare_cached("DELETE FROM edges WHERE src_file = ?1 AND layer = 'symbol'")?
            .execute([fid])?;
        conn.prepare_cached("DELETE FROM resolve_drops WHERE file_id = ?1")?
            .execute([fid])?;
        let Some((ctx, status)) = self.db.file_ctx(fid)? else {
            return Ok(0);
        };
        if !meta::INDEXED_STATUSES.contains(&status.as_str()) {
            return Ok(0);
        }
        let mut names = Names::default();
        let kinds: &[u8] = match ctx.family {
            Family::Python => &[ref_kind::BIND, ref_kind::WRITE],
            _ => &[ref_kind::BIND],
        };
        let binds = self.db.file_refs(fid, kinds, &mut names)?;
        let scoped_nest = ctx.family == Family::Java;
        let mut f = FileRun {
            ctx,
            local: Local::new(self.db.file_symbols(fid)?, binds, scoped_nest),
            edges: Edges::default(),
            drops: FileDrops::default(),
            lookups: HashMap::new(),
            members: HashMap::new(),
            values: HashMap::new(),
        };
        self.declarations(&mut f)?;
        self.imports(&mut f)?;
        // streamed: a file's references are never all in memory at once
        let mut st = conn.prepare_cached(&scope::refs_sql(RESOLVED_KINDS))?;
        let mut rows = st.query([fid])?;
        while let Some(row) = rows.next()? {
            let r = names.read(row)?;
            self.reference(&mut f, &r)?;
        }
        drop(rows);
        drop(st);
        let family = f.ctx.family.rules().name;
        let n = f.edges.write(conn, fid, &mut self.counters)?;
        f.drops.write(conn, fid, &mut self.counters, family)?;
        let language = self.counters.languages.entry(family).or_default();
        language.files += 1;
        language.edges += n;
        self.counters.files += 1;
        Ok(n)
    }

    // ---- declarations: HAS_METHOD / HAS_PROPERTY, Go interface boundaries ----

    fn declarations(&mut self, f: &mut FileRun) -> rusqlite::Result<()> {
        let mut ids: Vec<i64> = f.local.symbols.keys().copied().collect();
        ids.sort_unstable();
        for id in ids {
            let s = &f.local.symbols[&id].clone();
            if let Some(c) = s.container.and_then(|c| f.local.symbols.get(&c)).cloned()
                && is_type(&c)
                && let Some(kind) = member_kind(s)
            {
                // an `impl` block's methods belong to the type it names
                let owner = self.impl_type(f, &c)?.map_or(c.id, |t| t.id);
                let t = Target {
                    file: s.file,
                    symbol: Some(s.id),
                    tier: Tier::SameFile,
                    reason: "declaration",
                    via: &s.name,
                };
                f.edges.add(Some(owner), kind, None, t);
            }
            if f.ctx.family != Family::Go || s.container.is_some() || s.qname != s.name {
                continue;
            }
            if s.is_interface() {
                f.drops.note(s.name_id, Cause::UndecidedInterface);
            }
            if is_type(s) {
                // methods declared on this type in the package's other files
                for m in self.db.go_methods_elsewhere(f.ctx.dir(), &s.name, s.file)? {
                    let t = Target {
                        file: m.file,
                        symbol: Some(m.id),
                        tier: Tier::ImportScoped,
                        reason: "same-package",
                        via: &m.name,
                    };
                    f.edges.add(Some(s.id), "HAS_METHOD", None, t);
                }
            }
        }
        Ok(())
    }

    // ---- import rows: IMPORTS edges ----

    fn imports(&mut self, f: &mut FileRun) -> rusqlite::Result<()> {
        let imports = std::mem::take(&mut f.ctx.imports);
        for imp in &imports {
            match f.ctx.family {
                Family::Ts => self.ts_import(f, imp)?,
                Family::Rust | Family::Python | Family::Java => self.module_import(f, imp)?,
                Family::Go => {
                    let from = f.ctx.dir().to_string();
                    let Some(dir) = self.modules.package_dir(self.db.conn, &from, &imp.module)?
                    else {
                        continue; // standard library or a dependency
                    };
                    let files = self.db.go_files_in(&dir)?;
                    if files.is_empty() {
                        // inside a module of the repository, but no directory holds it
                        self.counters.note_unplaced("go", &imp.module);
                    }
                    let targets = files
                        .iter()
                        .filter(|(_, p)| !go_outside_package_build(p))
                        .take(MAX_PACKAGE_IMPORT_EDGES);
                    for (id, _) in targets {
                        f.edges.add(
                            None,
                            "IMPORTS",
                            None,
                            Target {
                                file: *id,
                                symbol: None,
                                tier: Tier::ImportScoped,
                                reason: "package",
                                via: &imp.module,
                            },
                        );
                    }
                }
            }
        }
        f.ctx.imports = imports;
        Ok(())
    }

    fn ts_import(&mut self, f: &mut FileRun, imp: &scope::Import) -> rusqlite::Result<()> {
        // the export this row names: `import { a }`, `export { a } from`, a default
        // import (the export named `default`, else one named like the local alias);
        // None for namespace, side-effect and `export *`.
        let default = matches!(
            (imp.kind.as_str(), imp.name.as_deref()),
            ("import", Some("default"))
        );
        let named = match (imp.kind.as_str(), imp.name.as_deref()) {
            ("import", Some("default")) => imp.alias.as_deref(),
            ("import" | "reexport", Some(n)) if n != "*" => Some(n),
            _ => None,
        };
        let Some(target) = imp.resolved else {
            if imp.target_key.is_some()
                && let Some(n) = named
                && let Some(id) = self.db.name_id(n)?
            {
                f.drops.note(id, Cause::Unresolved);
            }
            return Ok(());
        };
        let found = match (default, named) {
            (true, n) => match imports_ts::find_export(&self.db, target, "default")? {
                Some(hit) => Some(hit),
                None => match n {
                    Some(n) => imports_ts::find_export(&self.db, target, n)?,
                    None => None,
                },
            },
            (false, Some(n)) => imports_ts::find_export(&self.db, target, n)?,
            (false, None) => None,
        };
        if found.is_none()
            && let Some(n) = named
            && let Some(id) = self.db.name_id(n)?
        {
            f.drops.note(id, Cause::Unresolved);
        }
        // an import bound through a re-export chain forces the chain's modules too
        let reason = match (&found, imp.reason) {
            (Some((_, true)), "import") => "re-export",
            (_, reason) => reason,
        };
        f.edges.add(
            None,
            "IMPORTS",
            None,
            Target {
                file: found.as_ref().map_or(target, |(s, _)| s.file),
                symbol: found.as_ref().map(|(s, _)| s.id),
                tier: Tier::ImportScoped,
                reason,
                via: &imp.module,
            },
        );
        Ok(())
    }

    // ---- module files: Rust, Python, Java ----

    /// The files a module path names, read from `from`.
    fn module_of(&mut self, from: &FileCtx, path: &str) -> rusqlite::Result<Module> {
        let db = Db { conn: self.db.conn };
        Ok(match self.schemes.get_mut(&from.family) {
            Some(scheme) => scheme.module(&db, from, path)?,
            None => Module::External,
        })
    }

    /// [`Resolver::module_of`] for a path meant as a module (an import row, a wildcard
    /// import, a qualifier left unplaced after head typing): an unplaced one is counted
    /// in the build report. A qualifier's prefixes tried on the way (`app.models.User`
    /// of `app.models.User.objects`) are attribute chains, not module paths, and are not.
    fn module_noted(&mut self, from: &FileCtx, path: &str) -> rusqlite::Result<Module> {
        let m = self.module_of(from, path)?;
        if m == Module::Unplaced {
            self.counters.note_unplaced(from.family.rules().name, path);
        }
        Ok(m)
    }

    fn scheme(&self, family: Family) -> Option<&dyn Scheme> {
        self.schemes.get(&family).map(|s| s.as_ref())
    }

    /// The top-level (or `prefix`-nested) symbol `name` exported by `files`: declared in
    /// one of them, else re-exported by an import or a wildcard import of theirs.
    fn export_of(
        &mut self,
        family: Family,
        files: &[i64],
        prefix: &str,
        name: &str,
        depth: usize,
    ) -> rusqlite::Result<Option<Sym>> {
        self.find_export(family, files, prefix, name, depth, &mut BTreeSet::new())
    }

    /// `export_of` with the files whose re-exports were already searched (a chain of
    /// wildcard re-exports may be cyclic, and would otherwise be walked once per path).
    fn find_export(
        &mut self,
        family: Family,
        files: &[i64],
        prefix: &str,
        name: &str,
        depth: usize,
        seen: &mut BTreeSet<i64>,
    ) -> rusqlite::Result<Option<Sym>> {
        let qname = match prefix.is_empty() {
            true => name.to_string(),
            false => format!("{prefix}.{name}"),
        };
        for &fid in files {
            if let Some(s) = self.db.in_file(fid, name, &qname)?.into_iter().next() {
                return Ok(Some(s));
            }
        }
        if depth >= MAX_REEXPORT_DEPTH || !prefix.is_empty() {
            return Ok(None);
        }
        for &fid in files {
            if !seen.insert(fid) {
                continue;
            }
            let Some((ctx, _)) = self.db.file_ctx(fid)? else {
                continue;
            };
            let Some(scheme) = self.scheme(family) else {
                continue;
            };
            // only imports the file re-exports: named ones by their bound name
            let reexported: Vec<scope::Import> = ctx
                .imports
                .iter()
                .filter(|i| scheme.reexports(i))
                .cloned()
                .collect();
            let via: Vec<(String, Option<String>)> = match scheme.binding(&reexported, name) {
                Some(Bind::Item { module, name: orig }) => vec![(module, Some(orig))],
                Some(Bind::Module(_)) => continue,
                None => reexported
                    .iter()
                    .filter(|i| scheme.is_wildcard(i))
                    .map(|i| (i.module.clone(), None))
                    .collect(),
            };
            for (module, orig) in via {
                let Module::Files(next, p) = self.module_of(&ctx, &module)? else {
                    continue;
                };
                let wanted = orig.as_deref().unwrap_or(name);
                if let Some(s) = self.find_export(family, &next, &p, wanted, depth + 1, seen)? {
                    return Ok(Some(s));
                }
            }
        }
        Ok(None)
    }

    /// `item` of module `module`, as an import row or a qualifier names it: a symbol, or
    /// a submodule (`Found::Module`).
    fn module_item(
        &mut self,
        ctx: &FileCtx,
        module: &str,
        item: &str,
        reason: &'static str,
    ) -> rusqlite::Result<Found> {
        let (files, prefix) = match self.module_of(ctx, module)? {
            Module::Files(files, prefix) => (files, prefix),
            Module::External => return Ok(Found::Drop(Cause::External)),
            Module::Missing => return Ok(Found::Drop(Cause::Unresolved)),
            Module::Unplaced => return Ok(Found::Drop(Cause::Unplaced)),
            Module::Ambiguous => return Ok(Found::Drop(Cause::Ambiguous)),
        };
        // a `mod` declaration names a module, which is bound as a module below
        if let Some(s) = self
            .export_of(ctx.family, &files, &prefix, item, 0)?
            .filter(|s| s.kind != "Module")
        {
            return Ok(Found::Hit(s, Tier::ImportScoped, reason));
        }
        let sub = self.scheme(ctx.family).map(|sc| sc.join(module, item));
        Ok(match sub {
            Some(path) if matches!(self.module_of(ctx, &path)?, Module::Files(..)) => Found::Module,
            _ => Found::Drop(Cause::Unresolved),
        })
    }

    /// IMPORTS edges of one `use`/`import` row: to the symbol it names, else to the
    /// module's files.
    fn module_import(&mut self, f: &mut FileRun, imp: &scope::Import) -> rusqlite::Result<()> {
        let family = f.ctx.family;
        let Some(scheme) = self.scheme(family) else {
            return Ok(());
        };
        // a lazy or type-only Python row keeps its own reason (an import in a function,
        // under `if TYPE_CHECKING:` or indented in a lexically read file,
        // `scope::IMPORT_KINDS`); every other row the family's, as before G-PYIMPORT
        let reason = match family == Family::Python
            && !scope::FORCING_IMPORT_REASONS.contains(&imp.reason)
        {
            true => imp.reason,
            false => family.rules().import_reason,
        };
        // the item this row names; none for a module import or a wildcard
        let item = match (
            imp.name.as_deref(),
            scheme.is_wildcard(imp),
            imp.kind.as_str(),
        ) {
            (_, true, _) | (Some("self"), ..) | (_, _, "mod" | "extern_crate") => None,
            (name, ..) => name,
        };
        if imp.kind == "extern_crate" {
            return Ok(());
        }
        let module = self.module_noted(&f.ctx, &imp.module)?;
        let files = match (&module, item) {
            (Module::Files(files, _), _) => files.clone(),
            (Module::Missing, Some(n)) => {
                self.note_unresolved(f, n)?;
                return Ok(());
            }
            (Module::Unplaced, Some(n)) => {
                self.note_name(f, n, Cause::Unplaced)?;
                return Ok(());
            }
            (Module::Ambiguous, Some(n)) => {
                self.note_name(f, n, Cause::Ambiguous)?;
                return Ok(());
            }
            _ => return Ok(()),
        };
        let mut found = None;
        if let Some(n) = item {
            found = match self.module_item(&f.ctx, &imp.module, n, reason)? {
                Found::Hit(s, ..) => Some(vec![(s.file, Some(s.id))]),
                Found::Module => {
                    let sub = self.scheme(family).map(|sc| sc.join(&imp.module, n));
                    match sub.map(|p| self.module_of(&f.ctx, &p)).transpose()? {
                        Some(Module::Files(ids, _)) => {
                            Some(ids.into_iter().map(|id| (id, None)).collect())
                        }
                        _ => None,
                    }
                }
                _ => {
                    self.note_unresolved(f, n)?;
                    None
                }
            };
        }
        let targets = found.unwrap_or_else(|| files.iter().map(|id| (*id, None)).collect());
        for (file, symbol) in targets.into_iter().take(MAX_PACKAGE_IMPORT_EDGES) {
            if symbol.is_none() && file == f.ctx.id {
                continue;
            }
            f.edges.add(
                None,
                "IMPORTS",
                None,
                Target {
                    file,
                    symbol,
                    tier: Tier::ImportScoped,
                    reason,
                    via: &imp.module,
                },
            );
        }
        Ok(())
    }

    fn note_unresolved(&mut self, f: &mut FileRun, name: &str) -> rusqlite::Result<()> {
        self.note_name(f, name, Cause::Unresolved)
    }

    fn note_name(&mut self, f: &mut FileRun, name: &str, cause: Cause) -> rusqlite::Result<()> {
        if let Some(id) = self.db.name_id(name)? {
            f.drops.note(id, cause);
        }
        Ok(())
    }

    /// The module path a qualifier `q` (`a`, `a.b`) names through the file's imports;
    /// None when it names no module (a type, a local, an unbound name).
    fn qualifier_path(&mut self, ctx: &FileCtx, q: &str) -> rusqlite::Result<Option<String>> {
        let (head, rest) = q.split_once('.').unwrap_or((q, ""));
        let Some(scheme) = self.scheme(ctx.family) else {
            return Ok(None);
        };
        Ok(match scheme.binding(&ctx.imports, head) {
            Some(Bind::Module(p)) => Some(scheme.join(&p, rest)),
            Some(Bind::Item { module, name }) => {
                // an item that is a symbol is a type or a value: the type route serves it
                let sub = scheme.join(&scheme.join(&module, &name), rest);
                match self.module_item(ctx, &module, &name, "import")? {
                    Found::Module => Some(sub),
                    _ => None,
                }
            }
            None => None,
        })
    }

    /// `q.name` where `q` names a module of the file's imports; None when it does not.
    fn scheme_member(
        &mut self,
        ctx: &FileCtx,
        q: &str,
        name: &str,
    ) -> rusqlite::Result<Option<Found>> {
        let Some(path) = self.qualifier_path(ctx, q)? else {
            return Ok(None);
        };
        Ok(Some(self.module_item(ctx, &path, name, "module-import")?))
    }

    /// A name bound by an import row or a wildcard import of a Rust, Python or Java
    /// file, else the file's own Java package.
    fn lookup_scheme(&mut self, ctx: &FileCtx, name: &str) -> rusqlite::Result<Found> {
        let family = ctx.family;
        let Some(scheme) = self.scheme(family) else {
            return Ok(Found::Drop(Cause::External));
        };
        // explicit imports, then the file's own package, then wildcard imports
        match scheme.binding(&ctx.imports, name) {
            Some(Bind::Item { module, name: item }) => {
                return self.module_item(ctx, &module, &item, "import");
            }
            Some(Bind::Module(_)) => return Ok(Found::Module),
            None => {}
        }
        if let Some(s) = scheme.package_scope(&self.db, ctx, name)? {
            return Ok(Found::Hit(s, Tier::ImportScoped, "same-package"));
        }
        let wildcards: Vec<String> = ctx
            .imports
            .iter()
            .filter(|i| scheme.is_wildcard(i))
            .map(|i| i.module.clone())
            .collect();
        // a wildcard import of an in-repo module that no file holds, or that several
        // roots hold with no rule to choose one, may be what binds the name: a name
        // nothing else binds is then unplaced or ambiguous (unplaced first), never
        // external
        let mut unplaced_wildcard = false;
        let mut ambiguous_wildcard = false;
        for module in wildcards {
            match self.module_noted(ctx, &module)? {
                Module::Files(files, prefix) => {
                    if let Some(s) = self.export_of(family, &files, &prefix, name, 0)? {
                        return Ok(Found::Hit(s, Tier::ImportScoped, "wildcard-import"));
                    }
                }
                Module::Unplaced => unplaced_wildcard = true,
                Module::Ambiguous => ambiguous_wildcard = true,
                _ => {}
            }
        }
        Ok(match self.global(ctx, name)? {
            Found::Drop(Cause::External) if unplaced_wildcard => Found::Drop(Cause::Unplaced),
            Found::Drop(Cause::External) if ambiguous_wildcard => Found::Drop(Cause::Ambiguous),
            found => found,
        })
    }

    // ---- type hierarchy ----

    /// The type an `impl` block names, resolved from `f`'s scope; None for any other
    /// symbol, or when the type is not found.
    fn impl_type(&mut self, f: &mut FileRun, sym: &Sym) -> rusqlite::Result<Option<Sym>> {
        if sym.kind != "Impl" {
            return Ok(None);
        }
        Ok(match self.lookup_here(f, &sym.name)? {
            Found::Hit(t, ..) if t.kind != "Impl" && is_type(&t) => Some(t),
            _ => None,
        })
    }

    /// The impl block `block` is `ty`'s: its type name resolves, from the block's own file,
    /// to `ty` (an unresolved or ambiguous name is not decided: not the type's).
    fn impl_block_of(&mut self, block: i64, ty: &Sym) -> rusqlite::Result<bool> {
        let Some(imp) = self.db.symbol(block)? else {
            return Ok(false);
        };
        let Some((ctx, _)) = self.db.file_ctx(imp.file)? else {
            return Ok(false);
        };
        Ok(matches!(self.lookup(&ctx, &imp.name)?, Found::Hit(t, ..) if t.id == ty.id))
    }

    /// Where a Rust type's impl blocks are searched: its crate's source directory.
    fn impl_scope(family: Family, path: &str) -> Option<String> {
        family
            .rules()
            .crate_impls
            .then(|| imports_rust::src_root(path).to_string())
    }

    /// The order a member is searched in on `ty`: its bases resolved through the scope
    /// of the file that declares each, arranged by the family's rules (cached).
    fn hierarchy(&mut self, family: Family, ty: &Sym) -> rusqlite::Result<Rc<Hierarchy>> {
        if let Some(h) = self.hierarchies.get(&ty.id) {
            return Ok(h.clone());
        }
        if self.hierarchies.len() >= HIERARCHY_CACHE_MAX {
            self.hierarchies.clear();
        }
        let mut syms: HashMap<i64, Sym> = HashMap::from([(ty.id, ty.clone())]);
        let mut parents: HashMap<i64, Vec<i64>> = HashMap::new();
        let mut level = vec![ty.clone()];
        for _ in 0..MAX_INHERITANCE_DEPTH {
            let mut next = Vec::new();
            for t in level {
                if parents.contains_key(&t.id) || syms.len() >= MAX_HIERARCHY {
                    continue;
                }
                let Some((tctx, _)) = self.db.file_ctx(t.file)? else {
                    continue;
                };
                let src = Self::impl_scope(family, &tctx.path);
                let mut ids = Vec::new();
                for (hint, file, block) in self.db.base_hints(&t, src.as_deref())? {
                    // an impl block found by the type's simple name may be another type's
                    if let Some(block) = block
                        && !self.impl_block_of(block, &t)?
                    {
                        continue;
                    }
                    let ctx = match file == tctx.id {
                        true => tctx.clone(),
                        false => match self.db.file_ctx(file)? {
                            Some((c, _)) => c,
                            None => continue,
                        },
                    };
                    if let Found::Hit(b, ..) = self.hint_in(&ctx, &hint)?
                        && b.id != t.id
                        && !ids.contains(&b.id)
                    {
                        ids.push(b.id);
                        if syms.insert(b.id, b.clone()).is_none() {
                            next.push(b);
                        }
                    }
                }
                parents.insert(t.id, ids);
            }
            level = next;
        }
        let (ids, consistent) = mro::linearize(ty.id, family.rules().order, &parents);
        let order = ids.iter().filter_map(|id| syms.remove(id)).collect();
        let h = Rc::new(Hierarchy { order, consistent });
        self.hierarchies.insert(ty.id, h.clone());
        Ok(h)
    }

    /// Members `name` declared on `ty` itself.
    fn own_members(&mut self, family: Family, ty: &Sym, name: &str) -> rusqlite::Result<Vec<Sym>> {
        let qname = format!("{}.{name}", ty.qname);
        let Some((ctx, _)) = self.db.file_ctx(ty.file)? else {
            return Ok(Vec::new());
        };
        Ok(match family {
            Family::Go => self
                .db
                .in_go_dir(ctx.dir(), name, &qname)?
                .into_iter()
                .map(|(s, _)| s)
                .collect(),
            Family::Rust => {
                // impl blocks of the type in other files of the crate: one is the member,
                // several are ambiguous (a rebinding by module is not decided)
                let own = self.db.in_file(ty.file, name, &qname)?;
                if !own.is_empty() {
                    return Ok(own);
                }
                let mut found = Vec::new();
                for m in self.db.impl_methods(
                    imports_rust::src_root(&ctx.path),
                    &ty.name,
                    name,
                    ty.file,
                    IMPL_CANDIDATES,
                )? {
                    // the query matches by the type's simple name: keep the blocks of `ty`
                    if let Some(block) = m.container
                        && self.impl_block_of(block, ty)?
                    {
                        found.push(m);
                    }
                }
                found.truncate(2);
                found
            }
            Family::Ts | Family::Python | Family::Java => self.db.in_file(ty.file, name, &qname)?,
        })
    }

    // ---- references ----

    fn reference(&mut self, f: &mut FileRun, r: &Ref) -> rusqlite::Result<()> {
        use ref_kind::*;
        let found = match (&r.qual, r.kind) {
            (Some(q), _) => self.qualified(f, r, q)?,
            (None, MEMBER | MEMBER_CALL) => Found::Drop(Cause::ReceiverUntyped),
            // a Java call or `new` names a method or a type, never a variable: methods
            // and variables are separate namespaces (`Runnable run; run();`)
            (None, CALL) if f.ctx.family == Family::Java => self.bare(f, r)?,
            (None, _) => match f.local.bare(r.symbol, &r.name) {
                Bare::Free => self.bare(f, r)?,
                Bare::Local => {
                    self.counters.locals += 1;
                    return Ok(());
                }
                // the binding inside its expression or block, what the enclosing scopes
                // name elsewhere: with no block positions, a name they declare is
                // neither bound (it may be the local) nor left local (it may be theirs),
                // and a kept cause of the enclosing scopes (an ambiguous name, an import
                // that does not resolve) stays as it is without the binding; only a name
                // nothing in the repository declares is the local
                Bare::Scoped => match self.bare(f, r)? {
                    Found::Hit(..) => Found::Drop(Cause::Ambiguous),
                    Found::Drop(Cause::External) | Found::Module => {
                        self.counters.locals += 1;
                        return Ok(());
                    }
                    kept @ Found::Drop(_) => kept,
                },
            },
        };
        match found {
            Found::Hit(target, tier, reason) => self.bind(f, r, &target, tier, reason)?,
            Found::Module => {}
            Found::Drop(cause) => f.drops.note(r.name_id, cause),
        }
        Ok(())
    }

    /// A bare name that is no local: a member of an enclosing type (Java), else a name
    /// of the file's scope.
    fn bare(&mut self, f: &mut FileRun, r: &Ref) -> rusqlite::Result<Found> {
        match self.implicit_member(f, r)? {
            Some(found) => Ok(found),
            None => self.lookup_here(f, &r.name),
        }
    }

    fn bind(
        &mut self,
        f: &mut FileRun,
        r: &Ref,
        target: &Sym,
        tier: Tier,
        reason: &'static str,
    ) -> rusqlite::Result<()> {
        let Some((kind, access)) = edge_kind(r.kind, target) else {
            return Ok(());
        };
        if target.is_callable() && !matches!(r.kind, ref_kind::CALL | ref_kind::MEMBER_CALL) {
            f.drops.note(r.name_id, Cause::CallableValue);
        }
        let mut src = f.local.source(r.symbol);
        // a reference in an `impl` header (its trait) belongs to the type
        if let Some(header) = src.and_then(|id| f.local.symbols.get(&id)).cloned() {
            src = self.impl_type(f, &header)?.map_or(src, |t| Some(t.id));
        }
        f.edges.add(
            src,
            kind,
            access,
            Target {
                file: target.file,
                symbol: Some(target.id),
                tier,
                reason,
                via: &r.name,
            },
        );
        Ok(())
    }

    /// A bare name inside a type that is one of its members (Java): the members of the
    /// enclosing types, innermost first.
    fn implicit_member(&mut self, f: &mut FileRun, r: &Ref) -> rusqlite::Result<Option<Found>> {
        let rules = f.ctx.family.rules();
        if !rules.implicit_this {
            return Ok(None);
        }
        let enclosing: Vec<Sym> = f
            .local
            .classes(r.symbol, rules.self_kinds)
            .cloned()
            .collect();
        for ty in enclosing {
            let recv = Found::Hit(ty, Tier::SameFile, "implicit-this");
            if let found @ Found::Hit(..) = self.member_found(f, r, recv)? {
                return Ok(Some(found));
            }
        }
        Ok(None)
    }

    /// An enclosing declaration names `name` where `r` is: a field, constant or member
    /// type of an enclosing type (Java), or a name of the file's scope. What a bare
    /// `name` resolves to when no local binds it.
    fn declared_outside(&mut self, f: &mut FileRun, r: &Ref, name: &str) -> rusqlite::Result<bool> {
        let rules = f.ctx.family.rules();
        if rules.implicit_this {
            let enclosing: Vec<Sym> = f
                .local
                .classes(r.symbol, rules.self_kinds)
                .cloned()
                .collect();
            for ty in enclosing {
                if self.value_member(f, &ty, name)?.is_some() {
                    return Ok(true);
                }
            }
        }
        Ok(matches!(self.lookup_here(f, name)?, Found::Hit(..)))
    }

    /// `q.name`: type the qualifier, then find the member.
    fn qualified(&mut self, f: &mut FileRun, r: &Ref, q: &str) -> rusqlite::Result<Found> {
        let rules = f.ctx.family.rules();
        let flags = (
            rules.self_names.contains(&q),
            rules.super_names.contains(&q),
        );
        let enclosing = match flags {
            (false, false) => None,
            _ => f.local.class(r.symbol, rules.self_kinds).cloned(),
        };
        let recv = match flags {
            (true, _) => match enclosing {
                // an `impl` block stands for the type it names
                Some(c) => match self.impl_type(f, &c)? {
                    Some(t) => Found::Hit(t, Tier::SameFile, "this"),
                    None => Found::Hit(c, Tier::SameFile, "this"),
                },
                // (a Rust module path `self::f` is stored as `RUST_SELF_MODULE`, no
                // receiver name, so it reaches `through_qualifier` below)
                None => Found::Drop(Cause::ReceiverUntyped),
            },
            (_, true) => match enclosing {
                Some(c) => self.first_base(&c)?,
                None => Found::Drop(Cause::ReceiverUntyped),
            },
            _ => match f.local.binding(r.symbol, q) {
                // a binding scoped to an expression or block types its receiver only
                // where nothing enclosing declares the name: without block positions a
                // use outside the block (`for (Order o : os) {} o.ship();` with a field
                // `o`) would otherwise be typed through the wrong binding
                Some(Some(_))
                    if f.local.bare(r.symbol, q) == Bare::Scoped
                        && self.declared_outside(f, r, q)? =>
                {
                    Found::Drop(Cause::ReceiverUntyped)
                }
                Some(Some(hint)) => retag(self.lookup_hint(f, &hint)?, "receiver-typed"),
                Some(None) => Found::Drop(Cause::ReceiverUntyped),
                None => return self.through_qualifier(f, r, q),
            },
        };
        self.member_found(f, r, recv)
    }

    /// A qualifier that is no local binding: a package or namespace import, or a
    /// declared type or object (static access). A qualifier neither of those binds is a
    /// value in scope when its head is one (see `value_head`): its member is then
    /// untyped, never External, since External is never stored and would leave the
    /// envelope of the member's callers `exact`.
    fn through_qualifier(&mut self, f: &mut FileRun, r: &Ref, q: &str) -> rusqlite::Result<Found> {
        // a parameter or local shadows an import of the same name (`def f(os): os.path`),
        // as it does for a one-segment qualifier (`qualified`); a Rust dotted qualifier
        // is a path (`a::b::f()`), which a `let a` never shadows
        if f.ctx.family != Family::Rust
            && let Some((head, _)) = q.split_once('.')
            && f.local.binding(r.symbol, head).is_some()
        {
            return Ok(Found::Drop(Cause::ReceiverUntyped));
        }
        if let Some(found) = self.import_member(&f.ctx, q, &r.name)? {
            // an import binds the head, but the whole qualifier names no module: the
            // head's module may still be in the repository (`config.settings.save()`
            // after `import config`), and then the qualifier is typed through it. Since
            // G-PLACE such a path is unplaced rather than external when its first
            // segment is in-repo code (`config` is `config.py`, which holds no
            // `config.settings`): it is typed the same way when a leading run of it is a
            // module holding the next segment, and else stays unplaced (`app.missing`
            // after `import app.missing`, where `app` holds no `missing`)
            let head = match found {
                Found::Drop(Cause::External) if q.contains('.') => {
                    self.module_head(f, r, q, true)?
                }
                Found::Drop(Cause::Unplaced) if q.contains('.') => self
                    .module_head(f, r, q, true)?
                    .filter(|h| !matches!(h, Head::Unbound(_))),
                _ => None,
            };
            return match head {
                Some(head) => self.through_head(f, r, head),
                None => {
                    // unplaced after head typing too: the qualifier is meant as a module
                    if matches!(found, Found::Drop(Cause::Unplaced))
                        && let Some(path) = self.qualifier_path(&f.ctx, q)?
                    {
                        self.module_noted(&f.ctx, &path)?;
                    }
                    Ok(found)
                }
            };
        }
        let recv = retag(self.lookup_here(f, q)?, "static-member");
        if let Found::Drop(_) = recv
            && let Some(head) = self.value_head(f, r, q)?
        {
            return self.through_head(f, r, head);
        }
        self.member_found(f, r, recv)
    }

    /// The member `r.name` of what a qualifier's head names.
    fn through_head(&mut self, f: &mut FileRun, r: &Ref, head: Head) -> rusqlite::Result<Found> {
        match head {
            Head::Value => Ok(Found::Drop(Cause::ReceiverUntyped)),
            Head::Unbound(cause) => Ok(Found::Drop(cause)),
            Head::Found(found) => Ok(found),
            Head::Type(ty, reason, head) => {
                let tier = match ty.file == f.ctx.id {
                    true => Tier::SameFile,
                    false => Tier::ImportScoped,
                }
                .min(head);
                self.member_found(f, r, Found::Hit(ty, tier, reason))
            }
        }
    }

    /// What the head of a qualifier no import and no declared type binds names in the
    /// reference's scope:
    /// - `self`, `this`, `cls` or `super`, a parameter or a local binding (`self.repo`,
    ///   `x.repo` in Python);
    /// - where a bare name may name a member of an enclosing type (Java), one of its
    ///   fields or constants, or a member type (a static access through it);
    /// - for a dotted qualifier, a head that names anything in the repository through
    ///   the file's scope: an imported or same-package class (`Repo.instance`,
    ///   `Registry.INSTANCE`, `Outer.Inner`), a module-level variable (`settings.db`), a
    ///   symbol of an in-repo Go package (`pkg.Var`); the rest of the qualifier is typed
    ///   through it (`type_through`);
    /// - for a Java dotted qualifier whose lower-case head nothing declares, a fully
    ///   qualified in-repo package or class (`com.acme.Util.LIMIT`, `module_head`).
    ///
    /// None when the head is bound by an import to a module outside the repository, or
    /// names nothing in scope or in the repository: External stays for those.
    ///
    /// The enclosing-member rule applies to Java alone: a Python, TS/JS, Rust or Go
    /// bare name never reaches a member of its enclosing type (that takes `self.`,
    /// `this.` or a receiver), so there a bare head is a local, a parameter or a
    /// file-scope name, which the other rules cover.
    fn value_head(&mut self, f: &mut FileRun, r: &Ref, q: &str) -> rusqlite::Result<Option<Head>> {
        let rules = f.ctx.family.rules();
        let segs: Vec<&str> = q.split('.').collect();
        let (head, rest) = (segs[0], &segs[1..]);
        // a Rust qualifier that reaches here is a path (`self::a::f()`, `a::b::f()`):
        // its head is a module, never a value
        if f.ctx.family != Family::Rust
            && (rules.self_names.contains(&head)
                || rules.super_names.contains(&head)
                || f.local.binding(r.symbol, head).is_some())
        {
            return Ok(Some(Head::Value));
        }
        if rules.implicit_this {
            let enclosing: Vec<Sym> = f
                .local
                .classes(r.symbol, rules.self_kinds)
                .cloned()
                .collect();
            for ty in enclosing {
                if let Some(m) = self.value_member(f, &ty, head)? {
                    return Ok(Some(self.type_through(f, m, rest, Tier::SameFile)?));
                }
            }
        }
        if rest.is_empty() {
            return Ok(None);
        }
        // the head as a one-segment qualifier of the next segment would be resolved: an
        // import names that segment's item, else the head is a name of the file's scope
        let (found, after) = match self.import_member(&f.ctx, head, rest[0])? {
            Some(found) => (found, &rest[1..]),
            None => (self.lookup_here(f, head)?, rest),
        };
        Ok(match found {
            Found::Hit(s, tier, _) => Some(self.type_through(f, s, after, tier)?),
            Found::Module => Some(Head::Value),
            Found::Drop(Cause::External)
                if f.ctx.family == Family::Java && head.starts_with(|c: char| c.is_lowercase()) =>
            {
                self.module_head(f, r, q, false)?
            }
            Found::Drop(Cause::External) => None,
            Found::Drop(cause) => Some(Head::Unbound(cause)),
        })
    }

    /// A dotted qualifier through the longest leading run of its segments that names an
    /// in-repo module: through the import that binds its head (`imported`; `config` of
    /// `config.settings.db` after `import config`), else as a Java fully qualified
    /// package or class of at least two segments (`com.acme` of `com.acme.Util.LIMIT`).
    /// The next segment is an item of that module, and the rest is typed through it
    /// (`type_through`); a missing item fails as Unresolved. A Java qualifier that is
    /// itself a package or class names `r.name` directly. None when no run is in the
    /// repository (`os.path`, `java.util.List`): External stays.
    fn module_head(
        &mut self,
        f: &mut FileRun,
        r: &Ref,
        q: &str,
        imported: bool,
    ) -> rusqlite::Result<Option<Head>> {
        let segs: Vec<&str> = q.split('.').collect();
        if !imported && !self.java_head_in_repo(segs[0])? {
            return Ok(None);
        }
        // an import already answered for the whole qualifier
        let (last, first) = match imported {
            true => (segs.len() - 1, 1),
            false => (segs.len(), 2),
        };
        for k in (first..=last).rev() {
            let prefix = segs[..k].join(".");
            let path = match imported {
                true => match self.qualifier_path(&f.ctx, &prefix)? {
                    Some(path) => path,
                    None => continue,
                },
                false => prefix,
            };
            if !matches!(self.module_of(&f.ctx, &path)?, Module::Files(..)) {
                continue;
            }
            let item = segs.get(k).copied().unwrap_or(&*r.name);
            let found = self.module_item(&f.ctx, &path, item, "qualified-name")?;
            return Ok(Some(match (found, k == segs.len()) {
                (found, true) => Head::Found(found),
                (Found::Hit(s, tier, _), false) => self.type_through(f, s, &segs[k + 1..], tier)?,
                (Found::Module, false) => Head::Value,
                (Found::Drop(cause), false) => Head::Unbound(cause),
            }));
        }
        Ok(None)
    }

    /// A Java file lies below a directory named `head` (cached per run).
    fn java_head_in_repo(&mut self, head: &str) -> rusqlite::Result<bool> {
        if let Some(&known) = self.java_heads.get(head) {
            return Ok(known);
        }
        if self.java_heads.len() >= JAVA_HEADS_MAX {
            self.java_heads.clear();
        }
        let known = self.db.has_dir_named("java", head)?;
        self.java_heads.insert(head.to_string(), known);
        Ok(known)
    }

    /// What `sym.rest` names: through member types (`Outer.Inner`), a type is a static
    /// access through it, and a Java `Outer.this` the enclosing instance; anything else
    /// (a field, a variable, a member not found) is a value whose type is not known.
    fn type_through(
        &mut self,
        f: &mut FileRun,
        sym: Sym,
        rest: &[&str],
        tier: Tier,
    ) -> rusqlite::Result<Head> {
        let mut ty = sym;
        for (i, seg) in rest.iter().enumerate() {
            if !is_type(&ty) {
                return Ok(Head::Value);
            }
            if f.ctx.family == Family::Java && *seg == "this" && i + 1 == rest.len() {
                return Ok(Head::Type(ty, "this", tier));
            }
            match self.value_member(f, &ty, seg)? {
                Some(m) => ty = m,
                None => return Ok(Head::Value),
            }
        }
        Ok(match is_type(&ty) {
            true => Head::Type(ty, "static-member", tier),
            false => Head::Value,
        })
    }

    /// The non-callable member `name` of `ty` or of its bases (a field, a constant, a
    /// member type), as a bare qualifier in a Java type body or a segment of a dotted
    /// qualifier (`Outer.Inner`) names it: fields and methods do not shadow each other
    /// (`int size; int size()`), and a field obscures a member type of the same name.
    /// Cached per file.
    fn value_member(
        &mut self,
        f: &mut FileRun,
        ty: &Sym,
        name: &str,
    ) -> rusqlite::Result<Option<Sym>> {
        let key = (ty.id, name.to_string());
        if let Some(m) = f.values.get(&key) {
            return Ok(m.clone());
        }
        let family = f.ctx.family;
        let h = self.hierarchy(family, ty)?;
        let mut found = None;
        for t in &h.order {
            let own = self.own_members(family, t, name)?;
            let value = own.iter().find(|s| !s.is_callable() && !is_type(s));
            if let Some(s) = value.or_else(|| own.iter().find(|s| !s.is_callable())) {
                found = Some(s.clone());
                break;
            }
        }
        f.values.insert(key, found.clone());
        Ok(found)
    }

    /// `q.name` where `q` is a Go package qualifier or a TS namespace import; None when
    /// `q` is neither.
    fn import_member(
        &mut self,
        ctx: &FileCtx,
        q: &str,
        name: &str,
    ) -> rusqlite::Result<Option<Found>> {
        let found = match ctx.family {
            Family::Rust | Family::Python | Family::Java => {
                return self.scheme_member(ctx, q, name);
            }
            Family::Go => {
                let Some(imp) = ctx
                    .imports
                    .iter()
                    .find(|i| matches!(imports_go::qualifier(i), Qualifier::Name(n) if n == q))
                else {
                    return Ok(None);
                };
                match self
                    .modules
                    .package_dir(self.db.conn, ctx.dir(), &imp.module)?
                {
                    Some(dir) => match self.package_export(&dir, name)? {
                        Some(s) => Found::Hit(s, Tier::ImportScoped, "package"),
                        // a path inside a module of the repository that no directory holds
                        None if self.db.go_files_in(&dir)?.is_empty() => {
                            Found::Drop(Cause::Unplaced)
                        }
                        None => Found::Drop(Cause::Unresolved),
                    },
                    None => Found::Drop(Cause::External),
                }
            }
            Family::Ts => {
                let Some((Binding::Namespace, imp)) = imports_ts::binding(&ctx.imports, q) else {
                    return Ok(None);
                };
                match imp.resolved {
                    Some(t) => match imports_ts::find_export(&self.db, t, name)? {
                        Some((s, _)) => Found::Hit(s, Tier::ImportScoped, "namespace-import"),
                        None => Found::Drop(Cause::Unresolved),
                    },
                    None if imp.target_key.is_some() => Found::Drop(Cause::Unresolved),
                    None => Found::Drop(Cause::External),
                }
            }
        };
        Ok(Some(found))
    }

    /// A binding's type hint: `T` from the file scope, `q.T` through a package, module
    /// or namespace import or as a member of a declared `q`.
    fn lookup_hint(&mut self, f: &mut FileRun, hint: &str) -> rusqlite::Result<Found> {
        match hint.contains('.') {
            true => self.hint_in(&f.ctx, hint),
            false => self.lookup_here(f, hint),
        }
    }

    /// `hint` resolved from the scope of the file `ctx`.
    fn hint_in(&mut self, ctx: &FileCtx, hint: &str) -> rusqlite::Result<Found> {
        let Some((q, t)) = hint.rsplit_once('.') else {
            return self.lookup(ctx, hint);
        };
        if let Some(found) = self.import_member(ctx, q, t)? {
            return Ok(found);
        }
        Ok(match self.lookup(ctx, q)? {
            Found::Hit(ty, tier, reason) => match self.member_of(ctx.family, &ty, t)? {
                Some(m) => Found::Hit(m.sym, tier, reason),
                None => Found::Drop(Cause::Unresolved),
            },
            other => other,
        })
    }

    /// The member `r.name` of a typed receiver.
    fn member_found(&mut self, f: &mut FileRun, r: &Ref, recv: Found) -> rusqlite::Result<Found> {
        let (ty, tier, reason) = match recv {
            Found::Hit(t, tier, reason) => (t, tier, reason),
            Found::Module => return Ok(Found::Drop(Cause::ReceiverUntyped)),
            drop => return Ok(drop),
        };
        let key = (ty.id, r.name.to_string());
        let member = match f.members.get(&key) {
            Some(m) => m.clone(),
            None => {
                let m = self.member_of(f.ctx.family, &ty, &r.name)?;
                f.members.insert(key, m.clone());
                m
            }
        };
        Ok(match member {
            Some(Member { sym: m, ambiguous }) => {
                if ty.is_interface() {
                    f.drops.note(r.name_id, Cause::DispatchBoundary);
                }
                if ambiguous {
                    f.drops.note(r.name_id, Cause::Ambiguous);
                }
                let tier = if m.file == f.ctx.id {
                    tier
                } else {
                    tier.min(Tier::ImportScoped)
                };
                Found::Hit(m, tier, reason)
            }
            None if is_type(&ty) => Found::Drop(Cause::Unresolved),
            None => Found::Drop(Cause::ReceiverUntyped),
        })
    }

    /// Member `name` of `ty`: declared on it (for Go, in any file of its package; for
    /// Rust, in any of its impl blocks), else on its bases in the family's search order.
    /// Several declarations of the name on one type (overloads) or an inconsistent C3
    /// order make the answer ambiguous.
    fn member_of(
        &mut self,
        family: Family,
        ty: &Sym,
        name: &str,
    ) -> rusqlite::Result<Option<Member>> {
        let h = self.hierarchy(family, ty)?;
        for t in &h.order {
            let mut own = self.own_members(family, t, name)?.into_iter();
            if let Some(sym) = own.next() {
                let ambiguous = own.next().is_some() || !h.consistent;
                return Ok(Some(Member { sym, ambiguous }));
            }
        }
        Ok(None)
    }

    /// The first base type of a class (`super`).
    fn first_base(&mut self, class: &Sym) -> rusqlite::Result<Found> {
        let Some((ctx, _)) = self.db.file_ctx(class.file)? else {
            return Ok(Found::Drop(Cause::Unresolved));
        };
        let Some((hint, ..)) = self.db.base_hints(class, None)?.into_iter().next() else {
            return Ok(Found::Drop(Cause::Unresolved));
        };
        Ok(retag(self.hint_in(&ctx, &hint)?, "super"))
    }

    // ---- plain-name lookup ----

    fn lookup_here(&mut self, f: &mut FileRun, name: &str) -> rusqlite::Result<Found> {
        if let Some(found) = f.lookups.get(name) {
            return Ok(found.clone());
        }
        // this file's own declarations are already in memory
        let found = match f.local.top_level(name) {
            Some(s) => Found::Hit(s.clone(), Tier::SameFile, "same-file"),
            None => self.lookup(&f.ctx, name)?,
        };
        f.lookups.insert(name.to_string(), found.clone());
        Ok(found)
    }

    /// Bind a plain name from `ctx`'s file scope (locals are the caller's concern).
    fn lookup(&mut self, ctx: &FileCtx, name: &str) -> rusqlite::Result<Found> {
        if let Some(s) = self.db.in_file(ctx.id, name, name)?.into_iter().next() {
            return Ok(Found::Hit(s, Tier::SameFile, "same-file"));
        }
        match ctx.family {
            Family::Go => self.lookup_go(ctx, name),
            Family::Ts => match imports_ts::binding(&ctx.imports, name) {
                Some((b, imp)) => self.through_import(b, imp, name),
                None => self.global(ctx, name),
            },
            Family::Rust | Family::Python | Family::Java => self.lookup_scheme(ctx, name),
        }
    }

    fn lookup_go(&mut self, ctx: &FileCtx, name: &str) -> rusqlite::Result<Found> {
        // the package's other files; a test file also sees the package's test files
        let same_package = self
            .db
            .in_go_dir(ctx.dir(), name, name)?
            .into_iter()
            .find(|(s, p)| s.file != ctx.id && (ctx.is_test() || !go_outside_package_build(p)));
        if let Some((s, _)) = same_package {
            return Ok(Found::Hit(s, Tier::ImportScoped, "same-package"));
        }
        let mut unplaced_dot = false;
        for imp in &ctx.imports {
            if !matches!(imports_go::qualifier(imp), Qualifier::Dot) {
                continue;
            }
            let Some(dir) = self
                .modules
                .package_dir(self.db.conn, ctx.dir(), &imp.module)?
            else {
                continue;
            };
            if let Some(s) = self.package_export(&dir, name)? {
                return Ok(Found::Hit(s, Tier::ImportScoped, "dot-import"));
            }
            unplaced_dot |= self.db.go_files_in(&dir)?.is_empty();
        }
        // a package qualifier names the package itself
        if ctx
            .imports
            .iter()
            .any(|i| matches!(imports_go::qualifier(i), Qualifier::Name(n) if n == name))
        {
            return Ok(Found::Module);
        }
        // a dot import that no directory holds may declare the name, if it is exported
        // (a dot import brings in nothing else: `len`, `nil` and lowercase names stay
        // external)
        if unplaced_dot && name.starts_with(char::is_uppercase) {
            return Ok(Found::Drop(Cause::Unplaced));
        }
        // predeclared identifiers, or a name no scope declares
        Ok(Found::Drop(Cause::External))
    }

    /// An exported top-level name of the (non-test) files of a Go package.
    fn package_export(&self, dir: &str, name: &str) -> rusqlite::Result<Option<Sym>> {
        Ok(self
            .db
            .in_go_dir(dir, name, name)?
            .into_iter()
            .find(|(s, p)| s.exported && !go_outside_package_build(p))
            .map(|(s, _)| s))
    }

    fn through_import(
        &self,
        b: Binding<'_>,
        imp: &scope::Import,
        local: &str,
    ) -> rusqlite::Result<Found> {
        let Some(target) = imp.resolved else {
            // a specifier with a target key (relative, or mapped by a tsconfig `paths`
            // alias, `baseUrl` or a workspace package) naming no indexed file is a broken
            // in-repo binding; one no config maps is a package or an unmapped alias
            let cause = match imp.target_key {
                Some(_) => Cause::Unresolved,
                None => Cause::UnresolvedModule,
            };
            return Ok(Found::Drop(cause));
        };
        let found = match b {
            Binding::Namespace => return Ok(Found::Module),
            Binding::Named(n) => imports_ts::find_export(&self.db, target, n)?,
            // the export named `default` (an anonymous default declaration, or one
            // forwarded by `export { default } from` or `export { x as default } from`)
            // first; the local alias is the fallback, for `export default function
            // name()` imported under its own name
            Binding::Default => match imports_ts::find_export(&self.db, target, "default")? {
                Some(hit) => Some(hit),
                None => imports_ts::find_export(&self.db, target, local)?,
            },
        };
        Ok(match found {
            Some((s, crossed)) => {
                let reason = if crossed { "re-export" } else { "import" };
                Found::Hit(s, Tier::ImportScoped, reason)
            }
            None => Found::Drop(Cause::Unresolved),
        })
    }

    /// TS/JS global tier: a name defined at top level by exactly one file. (The
    /// referencing file defines no top-level `name`: the same-file tier came first.)
    fn global(&mut self, ctx: &FileCtx, name: &str) -> rusqlite::Result<Found> {
        let common = name.len() < MIN_GLOBAL_NAME
            || STOPWORD_SYMBOLS.contains(&name.to_lowercase().as_str());
        if !ctx.family.rules().global {
            return Ok(Found::Drop(Cause::External));
        }
        let key = (ctx.family, name.to_string());
        let unique = match self.globals.get(&key) {
            Some(u) => *u,
            None => {
                if self.globals.len() >= GLOBAL_CACHE_MAX {
                    self.globals.clear();
                }
                // two definer files make the name ambiguous
                let u = match self.db.top_level_files(ctx.family, name, 2)?[..] {
                    [] => Global::None,
                    [file] => match self.db.in_file(file, name, name)?.first() {
                        Some(s) => Global::One { id: s.id, file },
                        None => Global::None,
                    },
                    _ => Global::Many,
                };
                self.globals.insert(key, u);
                u
            }
        };
        Ok(match (unique, common) {
            (Global::None, _) => Found::Drop(Cause::External),
            (Global::One { id, file }, false) if file != ctx.id => match self.db.symbol(id)? {
                Some(s) => Found::Hit(s, Tier::Global, "global-unique-name"),
                None => Found::Drop(Cause::Unresolved),
            },
            _ => Found::Drop(Cause::Ambiguous),
        })
    }
}

/// Global-tier definers of a name (ids only: the cache outlives many files).
#[derive(Clone, Copy)]
enum Global {
    None,
    One { id: i64, file: i64 },
    Many,
}

// ---- incremental dependencies ----

/// One entry of a file's export signature: what other files' resolution reads.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
pub enum Export {
    Symbol {
        name_id: i64,
        qname: String,
        kind: String,
        exported: bool,
    },
    Reexport {
        module: String,
        name: Option<String>,
        alias: Option<String>,
    },
    /// The base names (`extends`/`implements`, Go embedding) of a type: members bind
    /// through them.
    Bases { qname: String, bases: Vec<String> },
    /// The file uses ES export syntax, so its unexported declarations are not exports.
    EsModule,
    /// A Rust `#[path = ".."] mod name;` declaration: paths through `name` lead to
    /// another file.
    ModPath { module: String, path: String },
}

pub type Signature = BTreeSet<Export>;

/// The export signature of a file: its non-local declarations and re-exports.
pub fn signature(conn: &Connection, fid: i64) -> rusqlite::Result<Signature> {
    let mut out = Signature::new();
    let mut st = conn.prepare_cached(
        "SELECT name_id, qualified_name, kind, exported FROM symbols WHERE file_id = ?1 AND local = 0",
    )?;
    for row in st.query_map([fid], |r| {
        Ok(Export::Symbol {
            name_id: r.get(0)?,
            qname: r.get(1)?,
            kind: r.get(2)?,
            exported: r.get(3)?,
        })
    })? {
        out.insert(row?);
    }
    let mut st = conn.prepare_cached(
        "SELECT module, name, alias FROM imports
         WHERE file_id = ?1 AND (kind IN ('reexport', 'reexport_type', 'reexport_all')
               OR (kind IN ('import', 'wildcard', 'import_local', 'import_type_checking',
                            'wildcard_local', 'wildcard_type_checking', 'import_indented')
                   AND EXISTS (SELECT 1 FROM files WHERE id = ?1 AND lang = 'python')))",
    )?;
    for row in st.query_map([fid], |r| {
        Ok(Export::Reexport {
            module: r.get(0)?,
            name: r.get(1)?,
            alias: r.get(2)?,
        })
    })? {
        out.insert(row?);
    }
    let mut st = conn.prepare_cached(
        "SELECT s.qualified_name, n.name FROM refs r
         JOIN symbols s ON s.id = r.symbol_id JOIN names n ON n.id = r.name_id
         WHERE r.file_id = ?1 AND r.kind IN (?2, ?3) AND s.local = 0
         ORDER BY s.qualified_name, r.start_byte",
    )?;
    let mut bases: HashMap<String, Vec<String>> = HashMap::new();
    for row in st.query_map(params![fid, ref_kind::EXTENDS, ref_kind::IMPLEMENTS], |r| {
        Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?))
    })? {
        let (qname, base) = row?;
        bases.entry(qname).or_default().push(base);
    }
    out.extend(
        bases
            .into_iter()
            .map(|(qname, bases)| Export::Bases { qname, bases }),
    );
    if (Db { conn }).has_es_exports(fid)? {
        out.insert(Export::EsModule);
    }
    let mut st = conn.prepare_cached(
        "SELECT module, name FROM imports WHERE file_id = ?1 AND kind = 'mod' AND name IS NOT NULL",
    )?;
    for row in st.query_map([fid], |r| {
        Ok(Export::ModPath {
            module: r.get(0)?,
            path: r.get(1)?,
        })
    })? {
        out.insert(row?);
    }
    Ok(out)
}

/// What an update must re-resolve beyond the changed files themselves.
#[derive(Debug, Default)]
pub struct Dependents {
    /// Names whose binding may have changed: files referencing them re-resolve.
    pub names: BTreeSet<i64>,
    /// Files that depend on a changed export without naming it.
    pub files: BTreeSet<i64>,
    /// Type names whose members, and their bases' members, may rebind: folded into
    /// `names` once per update by `finish`, so a batch of many types costs a few scans
    /// of the store rather than a few per type.
    types: BTreeSet<String>,
    /// (file, export) pairs of JS/TS modules whose export changed: their importers
    /// through renaming barrels are walked again once the batch's imports are resolved
    /// ([`Dependents::after_resolve`]).
    renamed: BTreeSet<(i64, String)>,
}

impl Dependents {
    /// Record the difference between a file's signature before and after an update
    /// (`path` is the file's path; a deleted file has an empty `after`).
    pub fn note_change(
        &mut self,
        conn: &Connection,
        fid: i64,
        path: &str,
        before: &Signature,
        after: &Signature,
    ) -> rusqlite::Result<()> {
        // exports bound without being named here: re-exports, CommonJS declarations
        let mut importers_changed = false;
        for e in before.symmetric_difference(after) {
            match e {
                Export::Symbol {
                    name_id,
                    qname,
                    kind,
                    ..
                } => {
                    self.names.insert(*name_id);
                    // a type renamed or removed while its members stay (Go methods
                    // declared beside it): calls typed through it rebind by member name,
                    // which the caller may name without naming the type (EVAL-ROT).
                    if TYPE_KINDS.contains(&kind.as_str()) {
                        self.types.insert(qname.clone());
                    }
                    // importers that bind this export without naming it: a default
                    // import binds the export named `default` before its local alias,
                    // and a barrel can forward the export under another name
                    // (`export { foo as default } from`, `export { default as x } from`)
                    if super::writer::is_module_path(path) {
                        self.files.extend(renamed_importers(conn, fid, qname)?);
                        self.renamed.insert((fid, qname.clone()));
                    }
                    // a Go method declared away from its type: the type's file owns
                    // the HAS_METHOD edge.
                    if kind == "Method"
                        && path.ends_with(".go")
                        && let Some((ty, _)) = qname.split_once('.')
                    {
                        self.files.extend(go_type_files(conn, path, ty)?);
                    }
                }
                // members bound through the old or the new bases may rebind: every
                // member name of either hierarchy
                Export::Bases { bases, .. } => {
                    self.types.extend(bases.iter().cloned());
                }
                Export::EsModule => importers_changed = true,
                // paths through the module now lead elsewhere: files importing it by name;
                // and the file it names (with the files mounted below it) takes or loses
                // the module path of the mount
                Export::ModPath { module, path: rel } => {
                    let dir = path.rsplit_once('/').map_or("", |(d, _)| d);
                    let at = match dir {
                        "" => format!("{module}.rs"),
                        d => format!("{d}/{module}.rs"),
                    };
                    self.files.extend(importers_of(
                        conn,
                        &at,
                        ImporterRule::Update {
                            added_or_removed: false,
                        },
                    )?);
                    self.files.extend(mounted_below(conn, path, rel)?);
                }
                Export::Reexport { name, alias, .. } => {
                    importers_changed = true;
                    // a module-file language names the module by path, not by resolved id
                    // (the file stays: what only its existence decides is not re-read)
                    self.files.extend(importers_of(
                        conn,
                        path,
                        ImporterRule::Update {
                            added_or_removed: false,
                        },
                    )?);
                    for n in [name, alias].into_iter().flatten() {
                        if let Some(id) = (Db { conn }).name_id(n)? {
                            self.names.insert(id);
                        }
                    }
                }
            }
        }
        if importers_changed {
            // anything bound through this file's exports without naming them: its importers
            let mut st = conn.prepare_cached(
                "SELECT DISTINCT file_id FROM imports WHERE resolved_file_id = ?1",
            )?;
            for f in st.query_map([fid], |r| r.get::<_, i64>(0))? {
                self.files.insert(f?);
            }
        }
        Ok(())
    }

    /// Fold the member names of the noted types' hierarchies into `names`. Call once,
    /// after every changed file is written, so the hierarchies are read in their new
    /// state (the old state's members were noted with their own files).
    pub fn finish(&mut self, conn: &Connection) -> rusqlite::Result<()> {
        let types = std::mem::take(&mut self.types);
        self.names.extend(hierarchy_member_names(conn, &types)?);
        Ok(())
    }

    /// The renaming-barrel walk of every changed JS/TS export again, now that the
    /// batch's imports are resolved. `note_change` runs inside the write loop, where a
    /// barrel the batch rewrote before this file has its import rows unresolved, so
    /// the walk there cannot see through it; this one can. Call it after
    /// `writer::resolve_imports` and before the dependents are read.
    pub fn after_resolve(&mut self, conn: &Connection) -> rusqlite::Result<()> {
        for (fid, name) in std::mem::take(&mut self.renamed) {
            self.files.extend(renamed_importers(conn, fid, &name)?);
        }
        Ok(())
    }
}

/// The files that bind through these barrels' re-exports: each one's importers, and,
/// through further barrels that re-export from it, theirs,
/// [`imports_ts::MAX_REEXPORT_DEPTH`] levels deep. When a barrel's `export ... from`
/// row comes to name another module (a config edit moved its alias key), any of them
/// can rebind without naming what moved: a default or namespace import, a renamed
/// forward, or `export *`.
pub fn forwarding_importers(conn: &Connection, barrels: &[i64]) -> rusqlite::Result<BTreeSet<i64>> {
    let mut importers = conn.prepare_cached(
        "SELECT file_id, MAX(kind IN ('reexport', 'reexport_type', 'reexport_all'))
         FROM imports WHERE resolved_file_id = ?1 GROUP BY file_id",
    )?;
    let mut out = BTreeSet::new();
    let mut seen: BTreeSet<i64> = barrels.iter().copied().collect();
    let mut level: Vec<i64> = barrels.to_vec();
    for _ in 0..=imports_ts::MAX_REEXPORT_DEPTH {
        let mut next = Vec::new();
        for b in &level {
            let rows: Vec<(i64, bool)> = importers
                .query_map([b], |r| Ok((r.get(0)?, r.get(1)?)))?
                .collect::<rusqlite::Result<_>>()?;
            for (f, forwards) in rows {
                out.insert(f);
                if forwards && seen.insert(f) {
                    next.push(f);
                }
            }
        }
        if next.is_empty() {
            break;
        }
        level = next;
    }
    Ok(out)
}

/// The files that may bind `fid`'s export `name` without naming it: for `default`, the
/// files importing `fid`; and, through barrels forwarding it (`export { name } from`,
/// `export { name as alias } from`, `export * from` for any name but `default`), the
/// importers of every barrel that exports it under a name other than `name`, or as
/// `default`, [`imports_ts::MAX_REEXPORT_DEPTH`] levels deep. Importers naming `name`
/// itself are found by that name.
fn renamed_importers(conn: &Connection, fid: i64, name: &str) -> rusqlite::Result<BTreeSet<i64>> {
    let mut importers =
        conn.prepare_cached("SELECT DISTINCT file_id FROM imports WHERE resolved_file_id = ?1")?;
    let mut forwards = conn.prepare_cached(
        "SELECT DISTINCT file_id, kind, alias FROM imports
         WHERE resolved_file_id = ?1
           AND ((kind = 'reexport' AND name = ?2)
                OR (kind = 'reexport_all' AND alias IS NULL AND ?2 != 'default'))",
    )?;
    let mut out = BTreeSet::new();
    if name == "default" {
        for i in importers.query_map([fid], |r| r.get::<_, i64>(0))? {
            out.insert(i?);
        }
    }
    let mut seen: BTreeSet<(i64, String)> = BTreeSet::from([(fid, name.to_string())]);
    let mut level = vec![(fid, name.to_string())];
    for _ in 0..=imports_ts::MAX_REEXPORT_DEPTH {
        let mut next = Vec::new();
        for (f, n) in &level {
            let rows: Vec<(i64, String, Option<String>)> = forwards
                .query_map(params![f, n], |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)))?
                .collect::<rusqlite::Result<_>>()?;
            for (barrel, kind, alias) in rows {
                let exported = match (kind.as_str(), alias) {
                    ("reexport", Some(a)) => a,
                    _ => n.clone(),
                };
                if !seen.insert((barrel, exported.clone())) {
                    continue;
                }
                if exported != name || exported == "default" {
                    for i in importers.query_map([barrel], |r| r.get::<_, i64>(0))? {
                        out.insert(i?);
                    }
                }
                next.push((barrel, exported));
            }
        }
        if next.is_empty() {
            break;
        }
        level = next;
    }
    out.remove(&fid);
    Ok(out)
}

/// Name ids of the members of the types named `bases` and of their own bases, up to
/// `MAX_INHERITANCE_DEPTH`. Types are matched by name across the repository (and an
/// aliased named import by its original name): an over-approximation, so a rebinding
/// through a base is never missed. Each level is one pass over the aliased imports and
/// two over the symbols, however many types it holds.
fn hierarchy_member_names(
    conn: &Connection,
    bases: &BTreeSet<String>,
) -> rusqlite::Result<BTreeSet<i64>> {
    let mut out = BTreeSet::new();
    if bases.is_empty() {
        return Ok(out);
    }
    let mut seen: HashSet<String> = HashSet::new();
    let mut level: Vec<String> = bases.iter().cloned().collect();
    let mut original = conn.prepare_cached(
        "SELECT DISTINCT name FROM imports
         WHERE alias IN (SELECT value FROM json_each(?1)) AND name IS NOT NULL",
    )?;
    let mut types = conn.prepare_cached(&format!(
        "SELECT {} FROM symbols s JOIN names n ON n.id = s.name_id
         WHERE s.qualified_name IN (SELECT value FROM json_each(?1)) AND s.local = 0",
        scope::SYM_COLS
    ))?;
    let mut members = conn.prepare_cached(
        "SELECT name_id, qualified_name FROM symbols
         WHERE local = 0 AND instr(qualified_name, '.') > 0",
    )?;
    let json = |names: &[String]| serde_json::Value::from(names.to_vec()).to_string();
    let db = Db { conn };
    for _ in 0..=MAX_INHERITANCE_DEPTH {
        let aliased = original
            .query_map([json(&level)], |r| r.get::<_, String>(0))?
            .collect::<rusqlite::Result<Vec<_>>>()?;
        let fresh: Vec<String> = level
            .into_iter()
            .chain(aliased)
            .filter(|t| seen.insert(t.clone()))
            .collect();
        if fresh.is_empty() {
            break;
        }
        let wanted: HashSet<&str> = fresh.iter().map(String::as_str).collect();
        // a member of `ty` is any symbol whose qualified name starts with `ty.`
        let mut rows = members.query([])?;
        while let Some(r) = rows.next()? {
            let qname: String = r.get(1)?;
            let is_member = qname
                .match_indices('.')
                .any(|(i, _)| wanted.contains(&qname[..i]));
            if is_member {
                out.insert(r.get::<_, i64>(0)?);
            }
        }
        let mut next = Vec::new();
        for s in types.query_map([json(&fresh)], scope::sym)? {
            next.extend(db.bases(&s?)?);
        }
        level = next;
    }
    Ok(out)
}

/// Files in `path`'s Go package that declare the top-level type `ty`.
fn go_type_files(conn: &Connection, path: &str, ty: &str) -> rusqlite::Result<Vec<i64>> {
    let dir = path.rsplit_once('/').map_or("", |(d, _)| d);
    Ok(Db { conn }
        .in_go_dir(dir, ty, ty)?
        .into_iter()
        .map(|(s, _)| s.file)
        .collect())
}

/// Which imports [`importers_of`] counts as naming a module file. Each caller says
/// which rule it wants; the two differ on purpose.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ImporterRule {
    /// Every file whose resolution the file's appearing or disappearing can change: what
    /// an incremental update must re-resolve so it matches a full build (EVAL-ROT found
    /// the Java, leading-segment and package-root cases; G-PLACE the mount and package
    /// member cases). Wider than `NamedOnly`; a file too many costs a re-resolution,
    /// never a wrong answer:
    ///
    /// - a module is also named by its stem as the first segment of an import's module
    ///   (`app/__init__.py` decides how `app.report` resolves; a top-level package or
    ///   crate as an import's first segment, G-PLACE);
    /// - a Rust `#[path]` declaration names the file it mounts;
    /// - a Java package is named by its directory, not only by a wildcard import, but by
    ///   any import whose module is that package and whose class no other Java file of
    ///   the directory declares at top level: such an import links every file of the
    ///   package, while one bound to a declared class is unmoved by a sibling's coming
    ///   or going (a file declaring the class itself is found by name);
    /// - when `added_or_removed`, an `__init__.py` decides whether the Python files
    ///   beside it are package members, which decides where their absolute imports are
    ///   looked up (a package member has no script roots), and it is what a relative
    ///   import from below (`from .. import x`) resolves through: those files re-resolve
    ///   too, the modules beside it whether or not they import anything. Its content
    ///   decides neither, so an edit does not.
    ///   A repository-root `__init__.py` decides no package root (a root file is never a
    ///   package member); only relative imports resolve through it (`from . import x` in
    ///   a root file, `from .. import x` one level down), and its stem is empty, so the
    ///   first-segment clause (`'' || '.%'`) already names every relative import.
    Update { added_or_removed: bool },
    /// The imports that name the module itself: its stem (the directory for
    /// `__init__.py` and `mod.rs`) as the imported name, as the whole import module, or
    /// as any segment after the first of a longer module, and its directory only through
    /// a wildcard import. (The stem as the first segment of a longer module, `pkg` in
    /// `pkg.svc`, is `Update`'s addition: it names a same-named package elsewhere, never
    /// this file.) This is the rule `detect_changes`' `import_use` mirrors, for the old
    /// importers of a file a fresh index has dropped
    /// ([`super::reader::Snapshot::importers_of_path`]).
    NamedOnly,
}

/// Files of the module-file languages (Rust, Python, Java) with an import that may name
/// the file at `path`, by `rule`. Both rules match a module named by its stem as the
/// imported name, as the whole import module or as a later segment of a longer one, and
/// a package directory named by a wildcard import; [`ImporterRule::Update`] adds the rest.
pub fn importers_of(
    conn: &Connection,
    path: &str,
    rule: ImporterRule,
) -> rusqlite::Result<BTreeSet<i64>> {
    let (dir, file) = path.rsplit_once('/').unwrap_or(("", path));
    let stem = file.rsplit_once('.').map_or(file, |(s, _)| s);
    let stem = match stem {
        "__init__" | "mod" => dir.rsplit('/').next().unwrap_or(dir),
        s => s,
    };
    let added_or_removed = match rule {
        ImporterRule::NamedOnly => {
            let mut st = conn.prepare_cached(
                "SELECT DISTINCT i.file_id FROM imports i JOIN files f ON f.id = i.file_id
                 WHERE f.lang IN ('rust', 'python', 'java')
                   AND (i.name = ?1 OR i.module = ?1 OR i.module LIKE '%.' || ?1
                        OR i.module LIKE '%::' || ?1 OR i.module LIKE '%.' || ?1 || '.%'
                        OR i.module LIKE '%::' || ?1 || '::%'
                        OR (i.kind IN ('wildcard', 'wildcard_local', 'wildcard_type_checking')
                            AND ?2 LIKE '%' || replace(i.module, '.', '/')))",
            )?;
            let rows = st.query_map(params![stem, dir], |r| r.get::<_, i64>(0))?;
            return rows.collect();
        }
        ImporterRule::Update { added_or_removed } => added_or_removed,
    };
    let mut st = conn.prepare_cached(
        "SELECT DISTINCT i.file_id FROM imports i JOIN files f ON f.id = i.file_id
         WHERE (f.lang IN ('rust', 'python', 'java')
           AND (i.name = ?1 OR i.module = ?1 OR i.module LIKE '%.' || ?1
                OR i.module LIKE '%::' || ?1 OR i.module LIKE '%.' || ?1 || '.%'
                OR i.module LIKE '%::' || ?1 || '::%'
                OR i.module LIKE ?1 || '.%' OR i.module LIKE ?1 || '::%'
                OR (i.kind = 'mod' AND (i.name = ?5 OR substr(i.name, -length(?5) - 1) = '/' || ?5))
                OR (i.kind IN ('wildcard', 'wildcard_local', 'wildcard_type_checking')
                    AND ?2 LIKE '%' || replace(i.module, '.', '/'))
                OR (f.lang = 'java' AND ?2 LIKE '%' || replace(i.module, '.', '/')
                    AND NOT EXISTS (
                        SELECT 1 FROM names n JOIN symbols s ON s.name_id = n.id
                        JOIN files g ON g.id = s.file_id
                        WHERE n.name = i.name AND s.qualified_name = i.name AND s.local = 0
                          AND g.lang = 'java' AND g.path != ?4
                          AND substr(g.path, 1, length(?2) + 1) = ?2 || '/'
                          AND instr(substr(g.path, length(?2) + 2), '/') = 0))))
            OR (?3 AND f.lang = 'python' AND substr(f.path, 1, length(?2) + 1) = ?2 || '/'
                AND (instr(substr(f.path, length(?2) + 2), '/') = 0 OR i.module LIKE '.%'))",
    )?;
    let package_root = added_or_removed && file == "__init__.py";
    let rows = st.query_map(params![stem, dir, package_root, path, file], |r| {
        r.get::<_, i64>(0)
    })?;
    let mut out: BTreeSet<i64> = rows.collect::<rusqlite::Result<_>>()?;
    if package_root {
        // the modules beside it, with or without an import row (G-PLACE)
        out.extend(
            (Db { conn })
                .files_in("python", dir)?
                .into_iter()
                .map(|(id, _)| id),
        );
    }
    Ok(out)
}

/// Go files importing the package of the Go file at `path`, for when the file is added
/// or removed: a Go import binds every file of the package, so its importers re-link.
/// The package is named by its import path, from the innermost module holding its
/// directory (a module-root package by the module path itself), and, for a package no
/// module was found for, by its directory as the import path's last element.
pub fn go_importers_of(
    conn: &Connection,
    modules: &mut Modules,
    path: &str,
) -> rusqlite::Result<BTreeSet<i64>> {
    let dir = path.rsplit_once('/').map_or("", |(d, _)| d);
    let package = dir.rsplit('/').next().unwrap_or(dir);
    let import = modules.import_path(conn, dir)?;
    let mut st = conn.prepare_cached(
        "SELECT DISTINCT i.file_id FROM imports i JOIN files f ON f.id = i.file_id
         WHERE f.lang = 'go'
           AND (i.module = ?1 OR (?2 != '' AND (i.module = ?2 OR i.module LIKE '%/' || ?2)))",
    )?;
    let rows = st.query_map(params![import, package], |r| r.get::<_, i64>(0))?;
    rows.collect()
}

/// Files whose resolution a Rust file at `path` mounted by a `#[path = ".."] mod name;`
/// declaration changes when it is added or removed: the importers of the declaring
/// module's name (`a::name::item` leads into the file, or back to the declaring file)
/// and the files mounted below it. The declaration itself is unchanged, so the
/// declaring file's signature names none of them ([`Export::ModPath`]).
pub fn mount_importers(conn: &Connection, path: &str) -> rusqlite::Result<BTreeSet<i64>> {
    let mut out = BTreeSet::new();
    if !path.ends_with(".rs") {
        return Ok(out);
    }
    let file = path.rsplit('/').next().unwrap_or(path);
    let decls: Vec<(String, String, String)> = conn
        .prepare_cached(
            "SELECT f.path, i.module, i.name FROM imports i JOIN files f ON f.id = i.file_id
             WHERE f.lang = 'rust' AND i.kind = 'mod'
               AND (i.name = ?1 OR substr(i.name, -length(?1) - 1) = '/' || ?1)",
        )?
        .query_map([file], |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)))?
        .collect::<rusqlite::Result<_>>()?;
    for (decl, module, rel) in decls {
        if imports_rust::mount_target(&decl, &rel).as_deref() != Some(path) {
            continue;
        }
        let at = match decl.rsplit_once('/') {
            None => format!("{module}.rs"),
            Some((d, _)) => format!("{d}/{module}.rs"),
        };
        out.extend(importers_of(
            conn,
            &at,
            ImporterRule::Update {
                added_or_removed: true,
            },
        )?);
        out.extend(mounted_below(conn, &decl, &rel)?);
    }
    Ok(out)
}

/// The file a `#[path = "rel"]` declaration in the file at `decl` names, and the files
/// mounted through it in turn: their module paths follow the declaration.
fn mounted_below(conn: &Connection, decl: &str, rel: &str) -> rusqlite::Result<BTreeSet<i64>> {
    let db = Db { conn };
    let mut st = conn.prepare_cached(
        "SELECT name FROM imports WHERE file_id = ?1 AND kind = 'mod' AND name IS NOT NULL",
    )?;
    let mut out = BTreeSet::new();
    let mut queue: Vec<String> = imports_rust::mount_target(decl, rel).into_iter().collect();
    while let Some(target) = queue.pop() {
        let Some(id) = db.file_at(&target)? else {
            continue;
        };
        if !out.insert(id) {
            continue;
        }
        for r in st.query_map([id], |r| r.get::<_, String>(0))? {
            queue.extend(imports_rust::mount_target(&target, &r?));
        }
    }
    Ok(out)
}

/// Name ids of the Java packages that `touched` (paths added or deleted by an update)
/// made appear or disappear: directories whose direct Java files are now none, or only
/// touched ones. A fully qualified name through such a package (`com.acme.sub.Helper`)
/// names no file that changed, but each of its segments is a reference of the file that
/// writes it, so the files referencing the package's last segment re-resolve.
pub fn package_names(conn: &Connection, touched: &[String]) -> rusqlite::Result<BTreeSet<i64>> {
    let touched_set: BTreeSet<&str> = touched.iter().map(String::as_str).collect();
    let dirs: BTreeSet<&str> = touched
        .iter()
        .filter(|p| p.ends_with(".java"))
        .filter_map(|p| p.rsplit_once('/').map(|(d, _)| d))
        .collect();
    let db = Db { conn };
    let mut out = BTreeSet::new();
    for dir in dirs {
        let now: Vec<String> = conn
            .prepare_cached("SELECT path FROM files WHERE lang = 'java' AND path LIKE ?1 || '/%'")?
            .query_map([dir], |r| r.get::<_, String>(0))?
            .collect::<rusqlite::Result<_>>()?;
        let appeared_or_gone = now
            .iter()
            .filter(|p| scope::in_dir(p, dir))
            .all(|p| touched_set.contains(p.as_str()));
        let last = dir.rsplit('/').next().unwrap_or(dir);
        if appeared_or_gone && let Some(id) = db.name_id(last)? {
            out.insert(id);
        }
    }
    Ok(out)
}

/// Symbol ids by UID of a file, taken before its rows are rewritten.
pub fn symbol_ids(conn: &Connection, fid: i64) -> rusqlite::Result<Vec<(String, i64)>> {
    conn.prepare_cached("SELECT uid, id FROM symbols WHERE file_id = ?1")?
        .query_map([fid], |r| Ok((r.get(0)?, r.get(1)?)))?
        .collect()
}

/// After a file's rows were rewritten, point other files' symbol edges at the new
/// ids of the same UIDs. Edges to a UID that is gone are deleted; their source files
/// are returned (they must re-resolve).
pub fn remap_symbol_ids(
    conn: &Connection,
    fid: i64,
    old: &[(String, i64)],
) -> rusqlite::Result<BTreeSet<i64>> {
    let new: HashMap<String, i64> = symbol_ids(conn, fid)?.into_iter().collect();
    let mut owners = BTreeSet::new();
    let mut src_of =
        conn.prepare_cached("SELECT DISTINCT src_file FROM edges WHERE dst_symbol = ?1")?;
    let mut upd = conn.prepare_cached("UPDATE edges SET dst_symbol = ?2 WHERE dst_symbol = ?1")?;
    let mut del = conn.prepare_cached("DELETE FROM edges WHERE dst_symbol = ?1")?;
    for (uid, old_id) in old {
        match new.get(uid) {
            Some(n) if n == old_id => {}
            Some(n) => {
                upd.execute(params![old_id, n])?;
            }
            None => {
                for f in src_of.query_map([old_id], |r| r.get::<_, i64>(0))? {
                    owners.insert(f?);
                }
                del.execute([old_id])?;
            }
        }
    }
    owners.remove(&fid);
    Ok(owners)
}

#[cfg(test)]
mod importer_rule_tests {
    use super::*;

    /// Python importers of `pkg/svc.py` under each rule, over a store holding one import
    /// row per file.
    fn importers(rule: ImporterRule) -> BTreeSet<i64> {
        let conn = Connection::open_in_memory().unwrap();
        conn.execute_batch(
            "CREATE TABLE files (id INTEGER PRIMARY KEY, path TEXT, lang TEXT);
             CREATE TABLE imports (file_id INTEGER, kind TEXT, module TEXT, name TEXT);
             CREATE TABLE names (id INTEGER PRIMARY KEY, name TEXT);
             CREATE TABLE symbols (id INTEGER PRIMARY KEY, name_id INTEGER, file_id INTEGER,
                                   qualified_name TEXT, local INTEGER);",
        )
        .unwrap();
        for (id, kind, module, name) in [
            // `from pkg import *` in a function, and under `if TYPE_CHECKING:`
            (1, "wildcard_local", "pkg", None),
            (2, "wildcard_type_checking", "pkg", None),
            // the stem as the leading segment: a same-named package elsewhere
            (3, "import", "svc.other", Some("x")),
            // `import pkg.svc` in a function
            (4, "import_local", "pkg.svc", None),
            (5, "import", "pkg", Some("other")),
        ] {
            conn.execute(
                "INSERT INTO files (id, path, lang) VALUES (?1, ?2, 'python')",
                params![id, format!("app/m{id}.py")],
            )
            .unwrap();
            conn.execute(
                "INSERT INTO imports VALUES (?1, ?2, ?3, ?4)",
                params![id, kind, module, name],
            )
            .unwrap();
        }
        importers_of(&conn, "pkg/svc.py", rule).unwrap()
    }

    #[test]
    fn lazy_and_type_checking_python_imports_name_a_module_as_their_plain_forms_do() {
        // G-PYIMPORT renamed main's `wildcard` and `import` rows by where they run; both
        // rules still read them, and only the update's adds the leading-segment row
        assert_eq!(
            importers(ImporterRule::NamedOnly),
            BTreeSet::from([1, 2, 4])
        );
        assert_eq!(
            importers(ImporterRule::Update {
                added_or_removed: false
            }),
            BTreeSet::from([1, 2, 3, 4])
        );
    }
}
