//! Java import semantics: an import names a class by its fully qualified name
//! (`import a.b.C;` binds `C`), a static or nested member (`import a.b.C.m;`), or a whole
//! package (`import a.b.*;`). A package is a directory below a source root, so a name is
//! matched against the tail of a file's path (`a/b/C.java`); the classes of a file's own
//! directory are in scope without an import; anything else is the JDK or a dependency,
//! unless a leading run of at least two of its segments is a package directory of the
//! repository (one holding Java files, `com/acme`): then it is in-repo but unplaced
//! (G-PLACE). One segment would not do (`com`, `org` are shared with dependencies), and
//! the JDK's own packages (`java.`, `javax.`, `jdk.`, `sun.`, `com.sun.`, `org.w3c.`,
//! `org.xml.`, `org.ietf.`) stay external even when the repository vendors a package of
//! theirs.

use std::collections::{BTreeSet, HashMap, HashSet};

use rusqlite::{Connection, Result};

use super::scope::{Bind, Db, FileCtx, Import, Module, Scheme, Sym};

/// Module lookups cached per run before the cache is cleared.
const CACHE_MAX: usize = 1024;

/// Leading segments of the JDK's packages: an import under one is never unplaced.
const JDK: &[&[&str]] = &[
    &["java"],
    &["javax"],
    &["jdk"],
    &["sun"],
    &["com", "sun"],
    &["org", "w3c"],
    &["org", "xml"],
    &["org", "ietf"],
];

fn is_jdk(segs: &[&str]) -> bool {
    JDK.iter().any(|p| segs.starts_with(p))
}

/// The directories of the indexed Java files: the package directories an unplaced
/// decision reads (G-PLACE), compared around an update.
pub fn dirs(conn: &Connection) -> Result<BTreeSet<String>> {
    let mut out = BTreeSet::new();
    let mut st = conn.prepare("SELECT path FROM files WHERE lang = 'java'")?;
    let mut rows = st.query([])?;
    while let Some(r) = rows.next()? {
        let path: String = r.get(0)?;
        let dir = path.rsplit_once('/').map_or("", |(d, _)| d);
        if !out.contains(dir) {
            out.insert(dir.to_string());
        }
    }
    Ok(out)
}

/// Java files with an import that may be placed through the package directory `dir`:
/// a module that starts with one of its tails of at least two components (`com/acme`
/// of `src/main/java/com/acme`), compared by prefix.
pub fn importers_of_dir(conn: &Connection, dir: &str) -> Result<BTreeSet<i64>> {
    let parts: Vec<&str> = dir.split('/').filter(|s| !s.is_empty()).collect();
    let mut out = BTreeSet::new();
    let mut st = conn.prepare_cached(
        "SELECT DISTINCT i.file_id FROM imports i JOIN files f ON f.id = i.file_id
         WHERE f.lang = 'java'
           AND (i.module = ?1 OR substr(i.module, 1, length(?1) + 1) = ?1 || '.')",
    )?;
    for k in 0..parts.len().saturating_sub(1) {
        let prefix = parts[k..].join(".");
        for id in st.query_map([&prefix], |r| r.get::<_, i64>(0))? {
            out.insert(id?);
        }
    }
    Ok(out)
}

#[derive(Default)]
pub struct Java {
    cache: HashMap<String, Module>,
    /// `a/b` for each two consecutive directories of an indexed Java file, computed on
    /// first use.
    pairs: Option<HashSet<String>>,
}

impl Java {
    fn load_pairs(conn: &Connection) -> Result<HashSet<String>> {
        let mut out = HashSet::new();
        let mut st = conn.prepare("SELECT path FROM files WHERE lang = 'java' ORDER BY path")?;
        let mut rows = st.query([])?;
        let mut last_dir = String::new();
        while let Some(r) = rows.next()? {
            let path: String = r.get(0)?;
            let dir = path.rsplit_once('/').map_or("", |(d, _)| d);
            if dir == last_dir {
                continue;
            }
            let parts: Vec<&str> = dir.split('/').collect();
            for w in parts.windows(2) {
                out.insert(format!("{}/{}", w[0], w[1]));
            }
            last_dir = dir.to_string();
        }
        Ok(out)
    }
}

impl Scheme for Java {
    fn module(&mut self, db: &Db<'_>, _from: &FileCtx, path: &str) -> Result<Module> {
        if let Some(m) = self.cache.get(path) {
            return Ok(m.clone());
        }
        if self.cache.len() >= CACHE_MAX {
            self.cache.clear();
        }
        let mut m = locate(db, path)?;
        if m == Module::External {
            if self.pairs.is_none() {
                self.pairs = Some(Java::load_pairs(db.conn)?);
            }
            let segs: Vec<&str> = path.split('.').collect();
            // the pair filter is cheap; a candidate is confirmed by its package directory
            let candidate = segs.len() >= 2
                && !is_jdk(&segs)
                && self
                    .pairs
                    .as_ref()
                    .is_some_and(|p| p.contains(&format!("{}/{}", segs[0], segs[1])));
            if candidate {
                for k in (2..=segs.len()).rev() {
                    if !db.files_in_tail("java", &segs[..k].join("/"))?.is_empty() {
                        m = Module::Unplaced;
                        break;
                    }
                }
            }
        }
        self.cache.insert(path.to_string(), m.clone());
        Ok(m)
    }

    fn binding(&self, imports: &[Import], local: &str) -> Option<Bind> {
        imports.iter().find_map(|imp| {
            let name = imp.name.as_deref().filter(|n| *n == local)?;
            Some(Bind::Item {
                module: imp.module.clone(),
                name: name.to_string(),
            })
        })
    }

    fn is_wildcard(&self, imp: &Import) -> bool {
        imp.kind == "wildcard"
    }

    fn reexports(&self, _imp: &Import) -> bool {
        false
    }

    fn package_scope(&self, db: &Db<'_>, from: &FileCtx, name: &str) -> Result<Option<Sym>> {
        Ok(db
            .in_lang_dir("java", from.dir(), name, name)?
            .into_iter()
            .find(|(s, _)| s.file != from.id)
            .map(|(s, _)| s))
    }

    fn join(&self, base: &str, name: &str) -> String {
        match name.is_empty() {
            true => base.to_string(),
            false => format!("{base}.{name}"),
        }
    }
}

/// A package (its directory's files), else the class a path names with its nested
/// segments as the qualified prefix; a path outside the repository is external.
fn locate(db: &Db<'_>, path: &str) -> Result<Module> {
    let segments: Vec<&str> = path.split('.').collect();
    let package = db.files_in_tail("java", &segments.join("/"))?;
    if !package.is_empty() {
        return Ok(Module::Files(
            package.into_iter().map(|(id, _)| id).collect(),
            String::new(),
        ));
    }
    // the longest leading run of segments that is a class's file
    for k in (1..=segments.len()).rev() {
        let tail = format!("{}.java", segments[..k].join("/"));
        if let Some(id) = db.file_ending("java", &tail)? {
            return Ok(Module::Files(vec![id], segments[k - 1..].join(".")));
        }
    }
    Ok(Module::External)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn import_binds_the_class_name() {
        let imp = Import {
            kind: "import".into(),
            reason: "import",
            module: "com.acme".into(),
            name: Some("Widget".into()),
            alias: None,
            target_key: None,
            resolved: None,
        };
        let j = Java::default();
        assert_eq!(
            j.binding(&[imp], "Widget"),
            Some(Bind::Item {
                module: "com.acme".into(),
                name: "Widget".into()
            })
        );
        assert_eq!(j.join("com.acme", "Widget"), "com.acme.Widget");
    }

    #[test]
    fn jdk_packages_are_never_unplaced() {
        for jdk in [
            "java.util.List",
            "javax.annotation.Nullable",
            "com.sun.net.X",
        ] {
            assert!(is_jdk(&jdk.split('.').collect::<Vec<_>>()), "{jdk}");
        }
        for repo in ["com.acme.gone.Thing", "org.other.Lib", "com.sunrise.X"] {
            assert!(!is_jdk(&repo.split('.').collect::<Vec<_>>()), "{repo}");
        }
    }
}
