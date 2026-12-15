//! Go import semantics: an import path names a package directory inside a module of
//! the repository (found through the `go.mod` files above the indexed Go files), and
//! its qualifier is the alias or the path's last element (the wildcard leaf). A dot
//! import makes the package's exported names visible unqualified; a blank import binds
//! nothing. Paths outside every module are external (standard library, dependencies).
//! A `replace X => ./dir` directive of a module's go.mod maps `X` to that directory for
//! the module's own files (G-PLACE).

use std::collections::{BTreeSet, HashMap};
use std::path::{Path, PathBuf};

use rusqlite::Connection;

use super::scope::Import;

pub enum Qualifier<'i> {
    Name(&'i str),
    Dot,
    Blank,
}

/// How an import binds names in the importing file.
pub fn qualifier(imp: &Import) -> Qualifier<'_> {
    match imp.alias.as_deref() {
        Some(".") => Qualifier::Dot,
        Some("_") => Qualifier::Blank,
        Some(a) => Qualifier::Name(a),
        None => Qualifier::Name(leaf(&imp.module)),
    }
}

/// The package name a path's importers use by default: its last element, skipping a
/// major-version suffix (`example.com/m/v2` → `m`).
fn leaf(path: &str) -> &str {
    let mut parts = path.rsplit('/');
    let last = parts.next().unwrap_or(path);
    let is_major =
        last.len() > 1 && last.starts_with('v') && last[1..].bytes().all(|b| b.is_ascii_digit());
    match (is_major, parts.next()) {
        (true, Some(prev)) => prev,
        _ => last,
    }
}

/// Module roots of the repository, discovered once per run.
pub struct Modules {
    root: PathBuf,
    /// module path → directory (repo-relative, "" for the root), longest paths first.
    by_path: Option<Vec<(String, String)>>,
    /// Every go.mod directory with its directory replacements (module path → directory),
    /// longest directories first: a file's module is the first that holds it.
    replaces: Vec<(String, Vec<(String, String)>)>,
}

impl Modules {
    pub fn new(root: &Path) -> Modules {
        Modules {
            root: root.to_path_buf(),
            by_path: None,
            replaces: Vec::new(),
        }
    }

    /// The repo directory an import path names, read from a file in directory `from`:
    /// through a replacement of the module `from` belongs to, else when the path is
    /// inside one of the modules.
    pub fn package_dir(
        &mut self,
        conn: &Connection,
        from: &str,
        import: &str,
    ) -> rusqlite::Result<Option<String>> {
        if self.by_path.is_none() {
            self.by_path = Some(self.discover(conn)?);
        }
        let own = self.replaces.iter().find(|(dir, _)| {
            dir.is_empty()
                || from
                    .strip_prefix(dir.as_str())
                    .is_some_and(|r| r.is_empty() || r.starts_with('/'))
        });
        if let Some((_, replaced)) = own
            && let Some(dir) = beneath(replaced, import)
        {
            return Ok(Some(dir));
        }
        Ok(beneath(self.by_path.iter().flatten(), import))
    }

    /// Go files with an import that may name the package directory `dir`, below a module
    /// of the repository or through a replacement of any module: for when `dir` gains
    /// its first Go file or loses its last, which turns a binding through it between a
    /// placed package, `unresolved` and `unplaced_module` (G-PLACE).
    pub fn importers_of_dir(
        &mut self,
        conn: &Connection,
        dir: &str,
    ) -> rusqlite::Result<BTreeSet<i64>> {
        if self.by_path.is_none() {
            self.by_path = Some(self.discover(conn)?);
        }
        let pairs = self
            .by_path
            .iter()
            .flatten()
            .chain(self.replaces.iter().flat_map(|(_, r)| r.iter()));
        let mut paths = BTreeSet::new();
        for (module, mdir) in pairs {
            if let Some(path) = import_path(module, mdir, dir) {
                paths.insert(path);
            }
        }
        let mut st = conn.prepare_cached(
            "SELECT DISTINCT i.file_id FROM imports i JOIN files f ON f.id = i.file_id
             WHERE f.lang = 'go' AND i.module = ?1",
        )?;
        let mut out = BTreeSet::new();
        for path in &paths {
            for id in st.query_map([path], |r| r.get::<_, i64>(0))? {
                out.insert(id?);
            }
        }
        Ok(out)
    }

    /// The import path naming the package in the repo directory `dir` ("" for the root),
    /// through the innermost module holding it; `None` outside every module.
    pub fn import_path(
        &mut self,
        conn: &Connection,
        dir: &str,
    ) -> rusqlite::Result<Option<String>> {
        if self.by_path.is_none() {
            self.by_path = Some(self.discover(conn)?);
        }
        let innermost = self
            .by_path
            .iter()
            .flatten()
            .filter_map(|(module, mdir)| Some((mdir.len(), import_path(module, mdir, dir)?)))
            .max_by_key(|(len, _)| *len);
        Ok(innermost.map(|(_, path)| path))
    }

    /// `go.mod` files in the directories of indexed Go files and their ancestors.
    fn discover(&mut self, conn: &Connection) -> rusqlite::Result<Vec<(String, String)>> {
        let mut dirs: BTreeSet<String> = BTreeSet::new();
        {
            let mut st = conn.prepare("SELECT path FROM files WHERE lang = 'go'")?;
            let mut rows = st.query([])?;
            while let Some(r) = rows.next()? {
                let path: String = r.get(0)?;
                let mut d = path.rsplit_once('/').map_or("", |(d, _)| d).to_string();
                loop {
                    if !dirs.insert(d.clone()) {
                        break; // this directory and its ancestors are known
                    }
                    match d.rsplit_once('/') {
                        Some((parent, _)) => d = parent.to_string(),
                        None if !d.is_empty() => d = String::new(),
                        None => break,
                    }
                }
            }
        }
        let mut seen: HashMap<String, String> = HashMap::new();
        let mut replaces: Vec<(String, Vec<(String, String)>)> = Vec::new();
        for dir in &dirs {
            let rel = if dir.is_empty() {
                "go.mod".to_string()
            } else {
                format!("{dir}/go.mod")
            };
            let Ok(text) = crate::symbolgraph::read_repo_file_beneath(&self.root, &rel) else {
                continue;
            };
            let Some(module) = module_path(&text) else {
                continue;
            };
            seen.entry(module).or_insert_with(|| dir.clone());
            let mut local = local_replacements(dir, &text);
            local.sort_by(|a, b| b.0.len().cmp(&a.0.len()).then_with(|| a.0.cmp(&b.0)));
            replaces.push((dir.clone(), local));
        }
        replaces.sort_by(|a, b| b.0.len().cmp(&a.0.len()).then_with(|| a.0.cmp(&b.0)));
        self.replaces = replaces;
        let mut out: Vec<(String, String)> = seen.into_iter().collect();
        out.sort_by(|a, b| b.0.len().cmp(&a.0.len()).then_with(|| a.0.cmp(&b.0)));
        Ok(out)
    }
}

/// The directory `import` names below the first `(module path, directory)` pair whose
/// module path is the import or one of its parents (pairs come longest first).
fn beneath<'p>(
    pairs: impl IntoIterator<Item = &'p (String, String)>,
    import: &str,
) -> Option<String> {
    pairs.into_iter().find_map(|(module, dir)| {
        let rest = import.strip_prefix(module.as_str())?;
        let rest = match rest {
            "" => "",
            r => r.strip_prefix('/')?,
        };
        Some(match (dir.as_str(), rest) {
            (d, "") => d.to_string(),
            ("", r) => r.to_string(),
            (d, r) => format!("{d}/{r}"),
        })
    })
}

/// The import path naming the directory `dir` below the module `module` at `mdir`, the
/// inverse of [`beneath`]; None when `dir` is outside it.
fn import_path(module: &str, mdir: &str, dir: &str) -> Option<String> {
    let rest = match mdir {
        "" => dir,
        m if m == dir => "",
        m => dir.strip_prefix(m)?.strip_prefix('/')?,
    };
    Some(match rest {
        "" => module.to_string(),
        r => format!("{module}/{r}"),
    })
}

/// The directory replacements of a go.mod file (`replace X [v] => ./dir`, single or in a
/// block): (module path, target as written). Replacements by another module version are
/// not directories and are left out.
fn replacements(gomod: &str) -> Vec<(String, String)> {
    let mut out = Vec::new();
    let mut block = false;
    for line in gomod.lines() {
        let line = line.split_once("//").map_or(line, |(l, _)| l).trim();
        let spec = match (block, line.strip_prefix("replace")) {
            (true, _) if line == ")" => {
                block = false;
                continue;
            }
            (true, _) => line,
            (false, Some(rest)) if rest.trim() == "(" => {
                block = true;
                continue;
            }
            (false, Some(rest)) if rest.starts_with(char::is_whitespace) => rest.trim(),
            _ => continue,
        };
        let Some((left, right)) = spec.split_once("=>") else {
            continue;
        };
        let Some(path) = left.split_whitespace().next() else {
            continue;
        };
        let mut target = right.split_whitespace();
        let (Some(dir), None) = (target.next(), target.next()) else {
            continue; // `=> module version`: not a directory
        };
        let dir = dir.trim_matches('"');
        if dir.starts_with("./") || dir.starts_with("../") || dir == "." || dir == ".." {
            out.push((path.trim_matches('"').to_string(), dir.to_string()));
        }
    }
    out
}

/// The directory replacements of the go.mod file in `dir` whose target lies in the
/// repository: (module path, repository directory).
fn local_replacements(dir: &str, gomod: &str) -> Vec<(String, String)> {
    replacements(gomod)
        .into_iter()
        .filter_map(|(path, target)| Some((path, relative_dir(dir, &target)?)))
        .collect()
}

/// `target` relative to the go.mod directory `dir` as a repository directory; None when
/// it leaves the repository.
fn relative_dir(dir: &str, target: &str) -> Option<String> {
    let mut parts: Vec<&str> = dir.split('/').filter(|s| !s.is_empty()).collect();
    for c in target.split('/') {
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

/// What [`Modules::discover`] reads from a go.mod file (its `module` directive and its
/// directory replacements), as one comparable string (the manifest digest,
/// [`super::manifests`]).
pub(crate) fn manifest_key(gomod: &str) -> String {
    format!("{:?} {:?}", module_path(gomod), replacements(gomod))
}

/// The `module` directive of a go.mod file.
fn module_path(gomod: &str) -> Option<String> {
    gomod.lines().find_map(|l| {
        let rest = l.trim().strip_prefix("module")?;
        let m = rest.trim().trim_matches('"');
        (rest.starts_with(char::is_whitespace) && !m.is_empty()).then(|| m.to_string())
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn leaf_and_module_directive() {
        assert_eq!(leaf("net/http"), "http");
        assert_eq!(leaf("example.com/m/v2"), "m");
        assert_eq!(leaf("fmt"), "fmt");
        assert_eq!(
            module_path("// c\nmodule example.com/x\n\ngo 1.22\n").as_deref(),
            Some("example.com/x")
        );
        assert_eq!(module_path("modulex y\n"), None);
    }

    #[test]
    fn replace_directives_map_directories() {
        let gomod = "module example.com/app\n\nreplace example.com/lib => ../lib // local\n\
                     replace (\n\texample.com/a v1.2.0 => ./third/a\n\texample.com/b => example.com/c v1.0.0\n)\n";
        assert_eq!(
            replacements(gomod),
            [
                ("example.com/lib".to_string(), "../lib".to_string()),
                ("example.com/a".to_string(), "./third/a".to_string()),
            ]
        );
        assert_eq!(
            relative_dir("apps/web", "../lib").as_deref(),
            Some("apps/lib")
        );
        assert_eq!(relative_dir("", "../lib"), None);
        let pairs = [("example.com/lib".to_string(), "apps/lib".to_string())];
        assert_eq!(
            beneath(&pairs, "example.com/lib/x").as_deref(),
            Some("apps/lib/x")
        );
        assert_eq!(beneath(&pairs, "example.com/library"), None);
    }

    /// A replacement may point anywhere in the repository, inside the replacing module
    /// or beside it (`../lib` from `apps/web` is `apps/lib`): an import through it is
    /// placed there, or unplaced when no Go file is there. A target that leaves the
    /// repository is no repository code: it is dropped here, and the import is placed
    /// by the modules of the repository or else is external, as a dependency's is.
    #[test]
    fn import_paths_invert_the_directory_lookup() {
        let pairs = [
            ("example.com/app".to_string(), "go/app".to_string()),
            ("example.com/root".to_string(), String::new()),
        ];
        for (dir, import) in [
            ("go/app/missing", "example.com/app/missing"),
            ("go/app", "example.com/app"),
            ("tools/x", "example.com/root/tools/x"),
        ] {
            let path = pairs
                .iter()
                .find_map(|(m, d)| import_path(m, d, dir))
                .unwrap();
            assert_eq!(path, import, "{dir}");
            assert_eq!(beneath(&pairs, &path).as_deref(), Some(dir));
        }
        assert_eq!(import_path("example.com/app", "go/app", "go/apple"), None);
        assert_eq!(import_path("example.com/app", "go/app", ""), None);
        assert_eq!(import_path("m", "", "").as_deref(), Some("m"));
    }

    #[test]
    fn replace_targets_outside_the_module_or_the_repository() {
        assert_eq!(
            relative_dir("apps/web", "../lib").as_deref(),
            Some("apps/lib")
        );
        assert_eq!(
            relative_dir("apps/web", "../../lib").as_deref(),
            Some("lib")
        );
        assert_eq!(relative_dir("apps/web", "../../../lib"), None);
        let gomod = "module example.com/web\n\nreplace example.com/far => ../../../far\n\
                     replace example.com/near => ../lib\n";
        assert_eq!(
            local_replacements("apps/web", gomod),
            [("example.com/near".to_string(), "apps/lib".to_string())]
        );
    }
}
