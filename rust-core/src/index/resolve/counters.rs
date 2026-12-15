//! Drop causes and resolver counters: the inputs of the epistemic envelope
//! (PAR-IMP-05). A reference the resolver cannot bind exactly is recorded per file,
//! name and cause in `resolve_drops`, so a query about a symbol can say whether its
//! dependents are exact or a lower bound, and why. External bindings are only counted:
//! a name is External only when an import binds it to a module outside the repository,
//! or nothing in scope or in the repository names it. A member access through a value
//! whose type is unknown is `ReceiverUntyped` and kept: a dotted receiver whose head is
//! `self`, a parameter or local the extractor binds or a Python function assigns, a
//! field of an enclosing Java type
//! or any other in-repo name (`self.repo.save()`, `Repo.instance.save()`,
//! `config.settings.save()` after `import config`, a Java field `repo.save()`), and a
//! Java call through any other object (`get().save()`). A binding through an import the
//! resolver cannot map to a file is kept: its specifier may be a path alias for in-repo
//! code.

use std::collections::BTreeMap;

use rusqlite::{Connection, params};
use serde::Serialize;

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum Cause {
    /// A member access whose receiver's type is unknown (`x.f()` with `x` untyped, a
    /// dotted receiver `self.repo.f()` or `Repo.instance.f()`, a Java field `repo.f()`).
    ReceiverUntyped,
    /// Bound outside the index: the standard library, a builtin, a Go package outside
    /// the repository, a name nothing in scope or in the repository declares. Counted,
    /// never kept.
    External,
    /// Bound through a TS/JS import whose non-relative specifier no module config maps
    /// (tsconfig/jsconfig `paths` and `baseUrl`, workspace packages, see
    /// `ts_config`): a package, or an alias the resolver cannot read. Kept, since an
    /// alias hides in-repo dependents (WS-35). A mapped specifier naming no indexed file
    /// is `Unresolved`.
    UnresolvedModule,
    /// A name-only (global tier) match with several definers, or too common to bind; or
    /// a bare name that both a binding scoped to an expression or block (a comprehension
    /// target, a Java lambda or loop variable) and an enclosing declaration name.
    Ambiguous,
    /// An in-repo binding whose target was not found (missing member, unnamed default
    /// export, broken re-export chain).
    Unresolved,
    /// Bound to an interface member: the implementations that run are not enumerated.
    DispatchBoundary,
    /// A Go interface: which types satisfy it implicitly is not decided.
    UndecidedInterface,
    /// A function or method used as a value (callback): its calls happen elsewhere.
    CallableValue,
}

impl Cause {
    pub fn as_str(self) -> &'static str {
        match self {
            Cause::ReceiverUntyped => "receiver_untyped",
            Cause::External => "external",
            Cause::UnresolvedModule => "unresolved_module",
            Cause::Ambiguous => "ambiguous",
            Cause::Unresolved => "unresolved",
            Cause::DispatchBoundary => "dispatch_boundary",
            Cause::UndecidedInterface => "undecided_interface",
            Cause::CallableValue => "callable_value",
        }
    }
}

/// Resolver totals for one build or update, reported under `counters.resolve`.
#[derive(Debug, Clone, Serialize, Default)]
pub struct ResolveCounters {
    /// Files of the resolver's languages whose symbol edges were (re)computed.
    pub files: usize,
    /// The same by language family (`go`, `ts`, `rust`, `python`, `java`): coverage of
    /// the resolver, with the edges each family produced and the drops it recorded.
    pub languages: BTreeMap<&'static str, LanguageCounters>,
    /// Symbol-layer edges written.
    pub edges: usize,
    /// Edges by confidence tier: `same_file`, `import_scoped`, `global`.
    pub tiers: BTreeMap<&'static str, usize>,
    /// References bound to a local binding (never an edge, never a drop).
    pub locals: usize,
    /// Drops and boundaries by cause (occurrences).
    pub drops: BTreeMap<&'static str, usize>,
}

/// Resolver coverage of one language family.
#[derive(Debug, Clone, Serialize, Default)]
pub struct LanguageCounters {
    pub files: usize,
    pub edges: usize,
    /// Drops and boundaries by cause (occurrences), external bindings included.
    pub drops: BTreeMap<&'static str, usize>,
}

/// One file's drops: (name id, cause) → occurrences.
#[derive(Default)]
pub struct FileDrops(BTreeMap<(i64, Cause), i64>);

impl FileDrops {
    pub fn note(&mut self, name_id: i64, cause: Cause) {
        *self.0.entry((name_id, cause)).or_default() += 1;
    }

    pub fn write(
        self,
        conn: &Connection,
        fid: i64,
        totals: &mut ResolveCounters,
        family: &'static str,
    ) -> rusqlite::Result<()> {
        let mut ins = conn.prepare_cached(
            "INSERT INTO resolve_drops(file_id, name_id, cause, count) VALUES (?1, ?2, ?3, ?4)",
        )?;
        let by_language = totals.languages.entry(family).or_default();
        for ((name_id, cause), n) in self.0 {
            *by_language.drops.entry(cause.as_str()).or_default() += n as usize;
            *totals.drops.entry(cause.as_str()).or_default() += n as usize;
            // an external binding never hides an in-repo dependent: counted, not kept.
            if cause != Cause::External {
                ins.execute(params![fid, name_id, cause.as_str(), n])?;
            }
        }
        Ok(())
    }
}
