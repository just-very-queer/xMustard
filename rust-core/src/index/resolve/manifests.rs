//! The manifests the import schemes read (G-PLACE): `Cargo.toml` above Rust files
//! (`[package]` and `[lib]` name, `[lib] path`), `go.mod` above Go files (`module`,
//! `replace`) and `pyproject.toml`/`setup.cfg` above Python files (package roots). They
//! are not indexed files, yet they decide where modules are placed, so a build stores
//! one digest over what the schemes read from every one of them that exists, and an
//! update that may have changed one (it names a manifest, adds or removes a file of
//! those languages, or lists the whole tree) compares the digest again: a different
//! digest rebuilds, which keeps an update equal to a full build. The digest covers the
//! parsed placement only (the same parsers the schemes run), so an edit that cannot move
//! a module (a dependency or version bump, `go mod tidy`, a tool section) rebuilds
//! nothing. A build computes it from its file rows before resolving anything: a manifest
//! edited while the build resolves can then cost one extra rebuild, never a missed one.

use std::collections::BTreeMap;
use std::path::Path;

use rusqlite::{Connection, Result};
use sha2::{Digest, Sha256};

use super::{imports_go, imports_python, imports_rust};

/// Meta key of the stored digest.
pub const META_KEY: &str = "resolver_manifests";

/// The languages whose scheme reads manifests, each with its bit and manifest names.
const LANGS: [(&str, u8, &[&str]); 3] = [
    ("rust", 1, &["Cargo.toml"]),
    ("go", 2, &["go.mod"]),
    ("python", 4, &["pyproject.toml", "setup.cfg"]),
];

fn bit(lang: &str) -> u8 {
    LANGS
        .iter()
        .find(|(l, _, _)| *l == lang)
        .map_or(0, |(_, b, _)| *b)
}

/// A file of `lang` can make a manifest one of those the schemes read.
pub fn reads_manifests(lang: &str) -> bool {
    bit(lang) != 0
}

/// `path` is named like a manifest some scheme reads.
pub fn is_manifest(path: &str) -> bool {
    let name = path.rsplit('/').next().unwrap_or(path);
    LANGS.iter().any(|(_, _, names)| names.contains(&name))
}

fn parent(path: &str) -> &str {
    path.rsplit_once('/').map_or("", |(d, _)| d)
}

/// What a scheme reads from the manifest `name`, as one comparable string.
fn placement(name: &str, text: &str) -> String {
    match name {
        "Cargo.toml" => imports_rust::manifest_key(text),
        "go.mod" => imports_go::manifest_key(text),
        _ => imports_python::manifest_key(name, text),
    }
}

/// The manifest paths the schemes may read for a set of files.
#[derive(Default)]
pub struct Wanted {
    /// Directory → the languages (bits) whose manifests are read in it.
    dirs: BTreeMap<String, u8>,
}

impl Wanted {
    /// Every manifest the scheme of `lang` reads for the file at `path`: in its
    /// directory and each ancestor up to the repository root.
    pub fn add(&mut self, lang: &str, path: &str) {
        let b = bit(lang);
        if b == 0 {
            return;
        }
        let mut dir = parent(path);
        loop {
            // a directory marked for `lang` has every ancestor marked too
            match self.dirs.get_mut(dir) {
                Some(m) if *m & b != 0 => break,
                Some(m) => *m |= b,
                None => {
                    self.dirs.insert(dir.to_string(), b);
                }
            }
            if dir.is_empty() {
                break;
            }
            dir = parent(dir);
        }
    }

    /// The stored files of the manifest-reading languages, except those `skip` names.
    pub fn add_stored(&mut self, conn: &Connection, skip: impl Fn(&str) -> bool) -> Result<()> {
        let mut st =
            conn.prepare("SELECT lang, path FROM files WHERE lang IN ('rust', 'go', 'python')")?;
        let mut rows = st.query([])?;
        while let Some(r) = rows.next()? {
            let (lang, path): (String, String) = (r.get(0)?, r.get(1)?);
            if !skip(&path) {
                self.add(&lang, &path);
            }
        }
        Ok(())
    }

    /// The wanted manifest paths, in order.
    fn paths(&self) -> impl Iterator<Item = (String, &'static str)> + '_ {
        self.dirs.iter().flat_map(|(dir, mask)| {
            LANGS
                .iter()
                .filter(move |(_, b, _)| mask & b != 0)
                .flat_map(|(_, _, names)| names.iter())
                .map(move |name| {
                    let rel = match dir.is_empty() {
                        true => name.to_string(),
                        false => format!("{dir}/{name}"),
                    };
                    (rel, *name)
                })
        })
    }

    /// One digest over the path and the parsed placement of every wanted manifest that
    /// exists; empty when none does (no hashing at all for a repository without them).
    pub fn digest(&self, root: &Path) -> String {
        let mut h: Option<Sha256> = None;
        for (rel, name) in self.paths() {
            if let Ok(text) = crate::symbolgraph::read_repo_file_beneath(root, &rel) {
                let h = h.get_or_insert_with(Sha256::new);
                h.update(rel.as_bytes());
                h.update([0]);
                h.update(placement(name, &text).as_bytes());
                h.update(b"\n");
            }
        }
        h.map(|h| format!("{:x}", h.finalize())).unwrap_or_default()
    }
}

/// The digest of the manifests read for the files stored in `conn`.
pub fn stored_digest(conn: &Connection, root: &Path) -> Result<String> {
    let mut w = Wanted::default();
    w.add_stored(conn, |_| false)?;
    Ok(w.digest(root))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn manifests_are_wanted_up_to_the_root() {
        let mut w = Wanted::default();
        w.add("rust", "crates/a/src/lib.rs");
        w.add("python", "svc/src/pkg/m.py");
        w.add("go", "main.go");
        w.add("ts", "web/x.ts");
        let paths: Vec<String> = w.paths().map(|(p, _)| p).collect();
        let got: Vec<&str> = paths.iter().map(String::as_str).collect();
        for want in [
            "Cargo.toml",
            "crates/Cargo.toml",
            "crates/a/Cargo.toml",
            "crates/a/src/Cargo.toml",
            "go.mod",
            "pyproject.toml",
            "setup.cfg",
            "svc/pyproject.toml",
            "svc/src/pkg/setup.cfg",
        ] {
            assert!(got.contains(&want), "{want}: {got:?}");
        }
        assert!(!got.iter().any(|p| p.starts_with("web")), "{got:?}");
        assert!(is_manifest("a/b/Cargo.toml") && is_manifest("go.mod"));
        assert!(!is_manifest("a/Cargo.lock") && !is_manifest("pyproject.toml.bak"));
        assert!(!got.contains(&"crates/a/src/go.mod") && !got.contains(&"svc/Cargo.toml"));
    }

    #[test]
    fn placement_ignores_what_no_scheme_reads() {
        let cargo = "[package]\nname = \"a-b\"\nversion = \"0.1.0\"\n\n[dependencies]\nx = \"1\"\n";
        let bumped = cargo
            .replace("0.1.0", "0.2.0")
            .replace("x = \"1\"", "x = \"2\"\ny = \"1\"");
        assert_eq!(
            placement("Cargo.toml", cargo),
            placement("Cargo.toml", &bumped)
        );
        let renamed = format!("{cargo}\n[lib]\nname = \"other\"\n");
        assert_ne!(
            placement("Cargo.toml", cargo),
            placement("Cargo.toml", &renamed)
        );
        let gomod = "module example.com/a\n\ngo 1.22\n\nrequire example.com/x v1.0.0\n";
        let tidied = gomod.replace("v1.0.0", "v1.1.0");
        assert_eq!(placement("go.mod", gomod), placement("go.mod", &tidied));
        let replaced = format!("{gomod}replace example.com/x => ./x\n");
        assert_ne!(placement("go.mod", gomod), placement("go.mod", &replaced));
        let py = "[project]\nname = \"x\"\n\n[tool.setuptools.packages.find]\nwhere = [\"src\"]\n";
        let linted = format!("{py}\n[tool.ruff]\nline-length = 100\n");
        assert_eq!(
            placement("pyproject.toml", py),
            placement("pyproject.toml", &linted)
        );
        let moved = py.replace("\"src\"", "\"lib\"");
        assert_ne!(
            placement("pyproject.toml", py),
            placement("pyproject.toml", &moved)
        );
    }
}
