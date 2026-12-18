//! Tree-sitter syntax errors of files an agent just changed (WS-23): the first layer
//! of the post-edit diagnostics delta. The Claude Code hook service asks the resident
//! worker for the errors of a file before an `Edit`/`Write` and again after it, and
//! reports only the errors the edit introduced (Cline's `getNewDiagnostics`, SWE-agent's
//! lint-on-edit). Compiler and language-server diagnostics are later layers.
//!
//! No file content leaves this module: an error is reported by position, by the node
//! tree-sitter could not parse or found missing, and by a digest of its trimmed source
//! line, which lets the caller match an error across line shifts. Paths are confined to
//! the root (no absolute path, no `..`, no symlink escape), secret-shaped paths are
//! never read, and the parse bounds of the index apply. A file within the default bounds
//! is parsed whole, as before G-SEGPARSE. A file past them and within the segmented
//! bound is parsed in the index's windows, and answers `too_large` whenever a window
//! cannot be trusted (its brackets do not balance, it is past the guards, or a cut landed
//! inside a construct), rather than report a cut's damage as the file's errors.
//! Segmentation is off by default (`extract::DEFAULT_MAX_SEGMENTED_BYTES`), so such a
//! file answers `too_large`, as before G-SEGPARSE, unless the operator turned it on with
//! `XMUSTARD_INDEX_MAX_SEGMENTED_BYTES`, which the check reads as the index does (capped
//! at `extract::MAX_SEGMENTED_BYTES`: the check runs in the resident worker). The
//! repository's `.xmustard.json` may lower the parse bound, never raise it, and cannot
//! turn segmentation on; the operator's environment overrides the file. The index's
//! `--max-parse-bytes` and `--max-segmented-bytes` flags are not seen here.

use std::fs;
use std::hash::Hasher;
use std::path::{Component, Path};

use serde::Serialize;
use tree_sitter::{Node, Parser};

use crate::index::config::IndexConfig;
use crate::index::extract::{
    DEFAULT_MAX_PARSE_BYTES, MAX_SEGMENTED_BYTES, ParseBounds, segment, within_parse_bounds,
};
use crate::index::lang::Lang;

/// Files one call may check.
pub const MAX_FILES: usize = 16;
/// Errors reported per file; `truncated` says when more exist.
pub const MAX_ERRORS_PER_FILE: usize = 20;
/// Largest file read. The index's parse bounds (size, tokens, nesting) apply too.
pub const MAX_FILE_BYTES: u64 = 2 << 20;

/// The syntax errors of each requested file.
#[derive(Debug, Serialize)]
pub struct SyntaxReport {
    pub files: Vec<FileSyntax>,
}

/// One file's result. `status` is `checked` when the file was parsed; otherwise it says
/// why not, and `errors` is empty.
#[derive(Debug, Serialize)]
pub struct FileSyntax {
    pub path: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub language: Option<&'static str>,
    pub status: &'static str,
    pub errors: Vec<SyntaxError>,
    pub truncated: bool,
}

/// One syntax error: an `ERROR` node (text tree-sitter could not parse) or a `MISSING`
/// node (a token the grammar expected, such as a closing brace).
#[derive(Debug, Serialize, PartialEq, Eq)]
pub struct SyntaxError {
    /// 1-based line and column of the error's start.
    pub line: usize,
    pub column: usize,
    pub end_line: usize,
    /// `error` or `missing`.
    pub kind: &'static str,
    /// The missing node's kind, or the kind of the first child of an error node.
    pub node: String,
    /// FNV-1a (hex) of the trimmed source line the error starts on.
    pub line_hash: String,
}

/// Checks each relative path under `root`.
pub fn check(root: &Path, paths: &[String]) -> SyntaxReport {
    check_with_env(root, paths, |k| std::env::var(k).ok())
}

/// [`check`] with the environment read through `get`.
fn check_with_env(
    root: &Path,
    paths: &[String],
    get: impl Fn(&str) -> Option<String>,
) -> SyntaxReport {
    let root = fs::canonicalize(root).unwrap_or_else(|_| root.to_path_buf());
    let bounds = check_bounds(&root, get);
    SyntaxReport {
        files: paths
            .iter()
            .take(MAX_FILES)
            .map(|p| check_file(&root, p, bounds))
            .collect(),
    }
}

/// The bounds the windows of a file past the default bounds are planned under: the
/// index configuration's (`.xmustard.json`, then the operator's
/// `XMUSTARD_INDEX_MAX_SEGMENTED_BYTES`; segmentation is off by default), never above
/// the default parse bound or [`MAX_SEGMENTED_BYTES`], since the check runs in the
/// resident worker, whose memory line those keep.
fn check_bounds(root: &Path, get: impl Fn(&str) -> Option<String>) -> ParseBounds {
    let b = IndexConfig::load_with_env(root, get)
        .map(|c| c.parse_bounds())
        .unwrap_or_default();
    ParseBounds::new(
        b.max_parse_bytes.min(DEFAULT_MAX_PARSE_BYTES),
        b.max_segmented_bytes.min(MAX_SEGMENTED_BYTES),
    )
}

fn check_file(root: &Path, rel: &str, bounds: ParseBounds) -> FileSyntax {
    let rel = rel.trim_start_matches("./").replace('\\', "/");
    let mut out = FileSyntax {
        path: rel.clone(),
        language: None,
        status: "checked",
        errors: Vec::new(),
        truncated: false,
    };
    let lang = Lang::for_path(&rel);
    out.language = lang.map(Lang::name);
    let refusal = refusal(root, &rel, lang);
    if let Some(status) = refusal {
        out.status = status;
        return out;
    }
    let (Some(lang), Some(bytes)) = (lang, read_confined(root, &rel)) else {
        out.status = "unreadable";
        return out;
    };
    let Some(grammar) = lang.grammar() else {
        out.status = "unsupported";
        return out;
    };
    // within the default bounds the file is parsed whole, as it always was: a lowered
    // repository bound only shapes the windows of a larger file, and a window plan
    // refuses a file whose brackets do not balance, the commonest broken edit
    if !within_parse_bounds(lang, &bytes) {
        match check_segmented(lang, &bytes, bounds) {
            Some((errors, truncated)) => {
                out.errors = errors;
                out.truncated = truncated;
            }
            None => out.status = "too_large",
        }
        return out;
    }
    let mut parser = Parser::new();
    let tree = parser
        .set_language(&grammar)
        .ok()
        .and_then(|()| parser.parse(&bytes, None));
    let Some(tree) = tree else {
        out.status = "unreadable";
        return out;
    };
    let lines: Vec<&[u8]> = bytes.split(|&b| b == b'\n').collect();
    out.truncated = collect(tree.root_node(), 0, &lines, &mut out.errors);
    out
}

/// The errors of a file in the segmented range, window by window; None when it is out
/// of that range, not UTF-8, or any window cannot be trusted.
fn check_segmented(
    lang: Lang,
    bytes: &[u8],
    bounds: ParseBounds,
) -> Option<(Vec<SyntaxError>, bool)> {
    if bytes.len() <= bounds.max_parse_bytes || bytes.len() > bounds.max_segmented_bytes {
        return None;
    }
    let text = std::str::from_utf8(bytes).ok()?;
    let lines: Vec<&[u8]> = bytes.split(|&b| b == b'\n').collect();
    let (mut errors, mut truncated) = (Vec::new(), false);
    let trusted = segment::each_tree(lang, text, bounds.max_parse_bytes, |root, from| {
        truncated |= !truncated && collect(root, from, &lines, &mut errors);
    });
    trusted.then_some((errors, truncated))
}

/// Why a path is not checked, before anything is read.
fn refusal(root: &Path, rel: &str, lang: Option<Lang>) -> Option<&'static str> {
    let escapes = Path::new(rel)
        .components()
        .any(|c| !matches!(c, Component::Normal(_)));
    if rel.is_empty() || escapes {
        return Some("outside_root");
    }
    if crate::secretpath::is_secret_path(rel) {
        return Some("secret_path");
    }
    if !lang.is_some_and(Lang::has_grammar) {
        return Some("unsupported");
    }
    if !root.join(rel).is_file() {
        return Some("unreadable");
    }
    None
}

/// The file's bytes when it resolves inside `root` and is within the size bound.
fn read_confined(root: &Path, rel: &str) -> Option<Vec<u8>> {
    let path = fs::canonicalize(root.join(rel)).ok()?;
    if !path.starts_with(root) || fs::metadata(&path).ok()?.len() > MAX_FILE_BYTES {
        return None;
    }
    fs::read(path).ok()
}

/// Walks only the subtrees that hold an error and records each error or missing node
/// once (an error node's own descendants are not reported again); nodes ending at or
/// before `from` (a window's repeated prelude) are left out. Returns whether more errors
/// existed than were kept.
fn collect(root: Node<'_>, from: usize, lines: &[&[u8]], out: &mut Vec<SyntaxError>) -> bool {
    let mut stack = vec![root];
    while let Some(node) = stack.pop() {
        if from > 0 && node.end_byte() <= from {
            continue;
        }
        let kind = match (node.is_missing(), node.is_error()) {
            (true, _) => "missing",
            (_, true) => "error",
            _ => {
                if node.has_error() {
                    let mut cursor = node.walk();
                    let kids: Vec<Node<'_>> = node.children(&mut cursor).collect();
                    stack.extend(kids.into_iter().rev());
                }
                continue;
            }
        };
        if out.len() == MAX_ERRORS_PER_FILE {
            return true;
        }
        let start = node.start_position();
        let named = match kind {
            "missing" => node.kind().to_string(),
            _ => node
                .child(0)
                .map_or_else(|| "ERROR".to_string(), |c| c.kind().to_string()),
        };
        out.push(SyntaxError {
            line: start.row + 1,
            column: start.column + 1,
            end_line: node.end_position().row + 1,
            kind,
            node: named,
            line_hash: line_hash(lines.get(start.row).copied().unwrap_or_default()),
        });
    }
    false
}

fn line_hash(line: &[u8]) -> String {
    let mut h = fnv::FnvHasher::default();
    h.write(line.trim_ascii());
    format!("{:016x}", h.finish())
}

mod fnv {
    /// 64-bit FNV-1a: a stable, dependency-free digest for matching lines.
    pub struct FnvHasher(u64);

    impl Default for FnvHasher {
        fn default() -> Self {
            Self(0xcbf2_9ce4_8422_2325)
        }
    }

    impl std::hash::Hasher for FnvHasher {
        fn finish(&self) -> u64 {
            self.0
        }
        fn write(&mut self, bytes: &[u8]) {
            for b in bytes {
                self.0 ^= u64::from(*b);
                self.0 = self.0.wrapping_mul(0x0100_0000_01b3);
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn write(dir: &Path, rel: &str, text: &str) {
        let p = dir.join(rel);
        fs::create_dir_all(p.parent().unwrap()).unwrap();
        fs::write(p, text).unwrap();
    }

    #[test]
    fn reports_missing_and_error_nodes_by_position() {
        let dir = tempfile::tempdir().unwrap();
        write(
            dir.path(),
            "ok.go",
            "package a\n\nfunc F() int { return 1 }\n",
        );
        write(
            dir.path(),
            "bad.go",
            "package a\n\nfunc F() int {\n\treturn 1 +\n",
        );
        let r = check(dir.path(), &["ok.go".into(), "bad.go".into()]);
        assert_eq!(r.files[0].status, "checked");
        assert!(r.files[0].errors.is_empty());
        let bad = &r.files[1];
        assert_eq!(bad.language, Some("go"));
        assert!(!bad.errors.is_empty(), "{bad:?}");
        assert!(
            bad.errors
                .iter()
                .all(|e| e.line >= 3 && e.line_hash.len() == 16)
        );
    }

    #[test]
    fn refuses_escapes_secrets_and_unsupported_files() {
        let dir = tempfile::tempdir().unwrap();
        write(dir.path(), ".env", "A=1\n");
        write(dir.path(), "notes.txt", "hello\n");
        let r = check(
            dir.path(),
            &[
                "../x.go".into(),
                "/etc/passwd".into(),
                ".env".into(),
                "notes.txt".into(),
                "gone.go".into(),
            ],
        );
        let statuses: Vec<&str> = r.files.iter().map(|f| f.status).collect();
        assert_eq!(
            statuses,
            [
                "outside_root",
                "outside_root",
                "secret_path",
                "unsupported",
                "unreadable"
            ]
        );
    }

    #[test]
    fn a_symlink_out_of_the_root_is_not_read() {
        let dir = tempfile::tempdir().unwrap();
        let outside = tempfile::tempdir().unwrap();
        write(outside.path(), "x.go", "package x\nfunc {\n");
        #[cfg(unix)]
        std::os::unix::fs::symlink(outside.path().join("x.go"), dir.path().join("link.go"))
            .unwrap();
        #[cfg(unix)]
        {
            let r = check(dir.path(), &["link.go".into()]);
            assert_eq!(r.files[0].status, "unreadable");
        }
    }

    #[test]
    fn line_hash_ignores_indentation() {
        assert_eq!(line_hash(b"\treturn 1 +"), line_hash(b"    return 1 +  "));
        assert_ne!(line_hash(b"return 1"), line_hash(b"return 2"));
    }

    #[test]
    fn errors_are_bounded_per_file() {
        let dir = tempfile::tempdir().unwrap();
        let mut src = String::from("package a\n");
        for i in 0..60 {
            src.push_str(&format!("func f{i}( {{\n"));
        }
        write(dir.path(), "many.go", &src);
        let r = check(dir.path(), &["many.go".into()]);
        assert!(r.files[0].errors.len() <= MAX_ERRORS_PER_FILE);
    }

    /// The operator's setting that turns segmentation on (off by default).
    fn operator_on(k: &str) -> Option<String> {
        (k == "XMUSTARD_INDEX_MAX_SEGMENTED_BYTES").then(|| MAX_SEGMENTED_BYTES.to_string())
    }

    /// A file past the parse bound is too large by default, as before G-SEGPARSE. With
    /// segmentation turned on by the operator it is checked in the index's windows: its
    /// errors are found where they are, and the prelude each window repeats is not
    /// reported again.
    #[test]
    fn a_500k_file_is_checked_in_windows() {
        let dir = tempfile::tempdir().unwrap();
        let mut src = String::from("package a\n\nimport \"fmt\"\n\n");
        let mut i = 0;
        let mut bad_line = 0;
        while src.len() < 500 << 10 {
            if i == 2000 {
                bad_line = src.lines().count() + 3;
                src.push_str(&format!(
                    "func f{i}(a int) int {{\n\tx := a\n\ty := (x +)\n\treturn y\n}}\n\n"
                ));
            } else {
                src.push_str(&format!(
                    "// f{i} prints.\nfunc f{i}(a int) int {{\n\tfmt.Println(a)\n\treturn a + {i}\n}}\n\n"
                ));
            }
            i += 1;
        }
        assert!(src.len() <= MAX_SEGMENTED_BYTES);
        assert!(bad_line > 0);
        write(dir.path(), "big.go", &src);
        write(dir.path(), "clean.go", &src.replace("(x +)", "(x + 1)"));
        let r = check_with_env(dir.path(), &["big.go".into()], |_| None);
        assert_eq!(r.files[0].status, "too_large", "{:?}", r.files[0]);
        let r = check_with_env(
            dir.path(),
            &["big.go".into(), "clean.go".into()],
            operator_on,
        );
        let big = &r.files[0];
        assert_eq!(big.status, "checked", "{big:?}");
        assert!(!big.errors.is_empty());
        assert!(big.errors.iter().all(|e| e.line == bad_line), "{big:?}");
        assert_eq!(r.files[1].status, "checked");
        assert!(r.files[1].errors.is_empty(), "{:?}", r.files[1]);
        // the repository's own bounds shape the windows of a file past the defaults, as
        // in its index, and a file within the default bounds is parsed whole whatever
        // they are, as before G-SEGPARSE
        write(
            dir.path(),
            ".xmustard.json",
            r#"{"index":{"max_parse_bytes":16384}}"#,
        );
        let small = &src[..src[..48 << 10].rfind("\n\n// f").unwrap() + 2];
        write(dir.path(), "small.go", small);
        let r = check_with_env(
            dir.path(),
            &["small.go".into(), "clean.go".into()],
            operator_on,
        );
        assert_eq!(r.files[0].status, "checked", "{:?}", r.files[0]);
        assert!(r.files[0].errors.is_empty(), "{:?}", r.files[0]);
        assert_eq!(r.files[1].status, "checked", "{:?}", r.files[1]);
        assert!(r.files[1].errors.is_empty(), "{:?}", r.files[1]);
    }

    /// A repository that lowers `max_parse_bytes` still has the errors of a file within
    /// the default bounds reported: an unclosed brace in a 30 KiB file leaves the
    /// brackets unbalanced, which no window plan accepts, so a check in windows would
    /// answer `too_large` where a whole parse reports the error.
    #[test]
    fn a_lowered_parse_bound_keeps_errors_of_a_file_within_the_defaults() {
        let dir = tempfile::tempdir().unwrap();
        write(
            dir.path(),
            ".xmustard.json",
            r#"{"index":{"max_parse_bytes":16384}}"#,
        );
        let mut src = String::from(
            "package a\n\nimport \"fmt\"\n\nfunc broken(a int) int {\n\tif a > 0 {\n\t\treturn a\n\n",
        );
        let mut i = 0;
        while src.len() < 30 << 10 {
            src.push_str(&format!(
                "func f{i}(a int) int {{\n\tfmt.Println(a)\n\treturn a + {i}\n}}\n\n"
            ));
            i += 1;
        }
        assert!(src.len() > 16384 && src.len() <= DEFAULT_MAX_PARSE_BYTES);
        write(dir.path(), "broken.go", &src);
        let r = check_with_env(dir.path(), &["broken.go".into()], operator_on);
        assert_eq!(r.files[0].status, "checked", "{:?}", r.files[0]);
        assert!(!r.files[0].errors.is_empty(), "{:?}", r.files[0]);
    }

    /// A file whose cut points land inside a construct answers `too_large` rather than
    /// report the cut's damage: `export default` then a blank line then the class it
    /// exports is one statement, but the line after the blank looks like a new unit.
    #[test]
    fn a_mis_cut_file_is_too_large() {
        let dir = tempfile::tempdir().unwrap();
        let mut src = String::from("import { b } from './b';\n");
        let mut i = 0;
        while src.len() < 200 << 10 {
            src.push_str(&format!(
                "function f{i}(a: number): number {{\n  return b(a) + {i};\n}}\nexport default\n\nclass C{i} {{\n  m(): number {{ return {i}; }}\n}}\n"
            ));
            i += 1;
        }
        let whole = {
            let mut p = Parser::new();
            p.set_language(&Lang::TypeScript.grammar().unwrap())
                .unwrap();
            p.parse(&src, None).unwrap()
        };
        assert!(!whole.root_node().has_error(), "the file itself parses");
        write(dir.path(), "miscut.ts", &src);
        let r = check_with_env(dir.path(), &["miscut.ts".into()], operator_on);
        assert_eq!(r.files[0].status, "too_large", "{:?}", r.files[0]);
        // past the segmented bound, as before
        let mut huge = String::from("package a\n");
        while huge.len() <= MAX_SEGMENTED_BYTES {
            huge.push_str("func g() {}\n");
        }
        write(dir.path(), "huge.go", &huge);
        let r = check_with_env(dir.path(), &["huge.go".into()], operator_on);
        assert_eq!(r.files[0].status, "too_large");
    }
}
