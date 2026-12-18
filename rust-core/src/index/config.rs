//! Index configuration (PAR-FRESH-08) and the declared scale envelope (PAR-RT-09).
//!
//! Precedence, lowest first: built-in defaults, the `index` object of `<root>/.xmustard.json`,
//! `XMUSTARD_INDEX_*` environment variables, then command-line flags. YAML repository
//! configs are read by the Go API, which passes the same settings as flags. The
//! repository file may only narrow: lower the bounds and the retention, or turn
//! `allow_non_git`/`include_untracked` off; widening is operator-only.

use std::path::{Path, PathBuf};

use serde::{Deserialize, Serialize};

/// What source-derived text the index may keep.
///
/// - `full`: chunk source text is stored in `chunk_text` (snippets without disk reads),
///   and chunk postings keep word positions.
/// - `symbol` (default): no source text. A chunk's postings are the words of the chunk
///   (identifiers, comment and literal words) as an unordered bag: sorted, so the
///   positions FTS5 stores do not follow the source and the text cannot be rebuilt from
///   the index. Credential-shaped words are left out (`chunks::is_secret_like`, a
///   heuristic; PAR-SEC-04 owns redaction), but other literal and comment words remain
///   searchable terms.
/// - `none`: no source text, and the postings hold only code identifiers, which the
///   symbol and reference tables already name. Comment and literal words never reach
///   the index.
///
/// Ranking is BM25 over term frequencies, which the bag keeps; only phrase and NEAR
/// queries need `full`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize, Default)]
#[serde(rename_all = "lowercase")]
pub enum ContentRetention {
    Full,
    #[default]
    Symbol,
    None,
}

impl ContentRetention {
    pub fn as_str(self) -> &'static str {
        match self {
            ContentRetention::Full => "full",
            ContentRetention::Symbol => "symbol",
            ContentRetention::None => "none",
        }
    }

    /// How much source-derived text a level keeps (`none` < `symbol` < `full`).
    fn rank(self) -> u8 {
        match self {
            ContentRetention::None => 0,
            ContentRetention::Symbol => 1,
            ContentRetention::Full => 2,
        }
    }

    pub fn parse(s: &str) -> Option<Self> {
        match s.trim().to_ascii_lowercase().as_str() {
            "full" => Some(ContentRetention::Full),
            "symbol" => Some(ContentRetention::Symbol),
            "none" => Some(ContentRetention::None),
            _ => None,
        }
    }
}

/// Declared envelope defaults. Beyond them the index is partial and says so; it never
/// grows the worker's memory to cover more.
pub const DEFAULT_MAX_FILES: usize = 10_000;
pub const DEFAULT_MAX_SYMBOLS: usize = 100_000;
pub const DEFAULT_MAX_TOTAL_BYTES: u64 = 300 << 20;
/// Files above this size are not read; generated bundles and data files dominate there,
/// and a parse tree costs several times the source size.
pub const DEFAULT_MAX_FILE_SIZE: u64 = 1 << 20;

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct IndexConfig {
    pub content_retention: ContentRetention,
    pub max_file_size: u64,
    pub allow_non_git: bool,
    pub include_untracked: bool,
    pub max_files: usize,
    pub max_symbols: usize,
    pub max_total_bytes: u64,
    /// Grammar files above this size are not parsed whole (bounded parse memory).
    pub max_parse_bytes: usize,
    /// Grammar files above `max_parse_bytes` and up to this size are parsed in windows
    /// of top-level units, each within the parse bounds (G-SEGPARSE); larger ones are
    /// extracted lexically. 0, off, by default (`extract::DEFAULT_MAX_SEGMENTED_BYTES`
    /// says why): the operator turns it on with `XMUSTARD_INDEX_MAX_SEGMENTED_BYTES` or
    /// `--max-segmented-bytes` (measured up to `extract::MAX_SEGMENTED_BYTES`). A repo
    /// file cannot turn it on (its value is capped at the default, 0), and the operator's
    /// environment or flag overrides the file.
    pub max_segmented_bytes: usize,
    /// Reuse facts from the content-addressed cache (disable to measure cold builds).
    pub use_fact_cache: bool,
    /// Store location override; default is `<git-dir>/xmustard-cache/index-v3/<scope>`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub index_dir: Option<PathBuf>,
}

impl Default for IndexConfig {
    fn default() -> Self {
        IndexConfig {
            content_retention: ContentRetention::Symbol,
            max_file_size: DEFAULT_MAX_FILE_SIZE,
            allow_non_git: false,
            include_untracked: false,
            max_files: DEFAULT_MAX_FILES,
            max_symbols: DEFAULT_MAX_SYMBOLS,
            max_total_bytes: DEFAULT_MAX_TOTAL_BYTES,
            max_parse_bytes: super::extract::DEFAULT_MAX_PARSE_BYTES,
            max_segmented_bytes: super::extract::DEFAULT_MAX_SEGMENTED_BYTES,
            use_fact_cache: true,
            index_dir: None,
        }
    }
}

/// The `index` object of `.xmustard.json`; every field is optional.
#[derive(Debug, Default, Deserialize)]
struct FileIndexConfig {
    content_retention: Option<String>,
    max_file_size: Option<u64>,
    allow_non_git: Option<bool>,
    include_untracked: Option<bool>,
    max_files: Option<usize>,
    max_symbols: Option<usize>,
    max_total_bytes: Option<u64>,
    max_parse_bytes: Option<usize>,
    max_segmented_bytes: Option<usize>,
}

#[derive(Debug, Default, Deserialize)]
struct RepoConfigFile {
    #[serde(default)]
    index: Option<FileIndexConfig>,
}

impl IndexConfig {
    /// Defaults, then `<root>/.xmustard.json`, then the environment.
    pub fn load(root: &Path) -> Result<Self, String> {
        Self::load_with_env(root, |k| std::env::var(k).ok())
    }

    /// [`Self::load`] with the environment read through `get`.
    pub(crate) fn load_with_env(
        root: &Path,
        get: impl Fn(&str) -> Option<String>,
    ) -> Result<Self, String> {
        let mut cfg = IndexConfig::default();
        let path = root.join(".xmustard.json");
        if let Ok(bytes) =
            crate::symbolgraph::read_repo_bytes_beneath_capped(root, ".xmustard.json", 1 << 20)
        {
            let file: RepoConfigFile =
                serde_json::from_slice(&bytes).map_err(|e| format!("{}: {e}", path.display()))?;
            // The repository file is content the index reads, not operator input: it may
            // lower resource bounds and retention but never raise them above the defaults,
            // and it cannot widen what is read (non-Git directories, untracked files).
            // Raising takes a flag or XMUSTARD_INDEX_* from the operator.
            if let Some(ix) = file.index {
                if let Some(v) = ix.content_retention {
                    let want = ContentRetention::parse(&v)
                        .ok_or_else(|| format!("index.content_retention: unknown value {v:?}"))?;
                    if want.rank() <= cfg.content_retention.rank() {
                        cfg.content_retention = want;
                    }
                }
                if let Some(v) = ix.max_file_size {
                    cfg.max_file_size = v.min(DEFAULT_MAX_FILE_SIZE);
                }
                if ix.allow_non_git == Some(false) {
                    cfg.allow_non_git = false;
                }
                if ix.include_untracked == Some(false) {
                    cfg.include_untracked = false;
                }
                if let Some(v) = ix.max_files {
                    cfg.max_files = v.min(DEFAULT_MAX_FILES);
                }
                if let Some(v) = ix.max_symbols {
                    cfg.max_symbols = v.min(DEFAULT_MAX_SYMBOLS);
                }
                if let Some(v) = ix.max_total_bytes {
                    cfg.max_total_bytes = v.min(DEFAULT_MAX_TOTAL_BYTES);
                }
                if let Some(v) = ix.max_parse_bytes {
                    cfg.max_parse_bytes = v.min(super::extract::DEFAULT_MAX_PARSE_BYTES);
                }
                if let Some(v) = ix.max_segmented_bytes {
                    cfg.max_segmented_bytes = v.min(super::extract::DEFAULT_MAX_SEGMENTED_BYTES);
                }
            }
        }
        cfg.apply_env(get)?;
        Ok(cfg)
    }

    fn apply_env(&mut self, get: impl Fn(&str) -> Option<String>) -> Result<(), String> {
        if let Some(v) = get("XMUSTARD_INDEX_CONTENT_RETENTION") {
            self.content_retention = ContentRetention::parse(&v)
                .ok_or_else(|| format!("XMUSTARD_INDEX_CONTENT_RETENTION: unknown value {v:?}"))?;
        }
        if let Some(v) = get("XMUSTARD_INDEX_MAX_FILE_SIZE") {
            self.max_file_size = parse_num(&v, "XMUSTARD_INDEX_MAX_FILE_SIZE")?;
        }
        if let Some(v) = get("XMUSTARD_INDEX_ALLOW_NON_GIT") {
            self.allow_non_git = parse_bool(&v);
        }
        if let Some(v) = get("XMUSTARD_INDEX_INCLUDE_UNTRACKED") {
            self.include_untracked = parse_bool(&v);
        }
        if let Some(v) = get("XMUSTARD_INDEX_MAX_SEGMENTED_BYTES") {
            self.max_segmented_bytes = parse_num(&v, "XMUSTARD_INDEX_MAX_SEGMENTED_BYTES")?;
        }
        if let Some(v) = get("XMUSTARD_INDEX_DIR").filter(|v| !v.is_empty()) {
            self.index_dir = Some(PathBuf::from(v));
        }
        Ok(())
    }

    /// Apply one `--flag value` pair; returns false for an unknown flag.
    pub fn apply_flag(&mut self, flag: &str, value: Option<&str>) -> Result<bool, String> {
        let need = || value.ok_or_else(|| format!("{flag} needs a value"));
        match flag {
            "--content-retention" => {
                let v = need()?;
                self.content_retention = ContentRetention::parse(v)
                    .ok_or_else(|| format!("--content-retention: unknown value {v:?}"))?;
            }
            "--max-file-size" => self.max_file_size = parse_num(need()?, flag)?,
            "--max-files" => self.max_files = parse_num(need()?, flag)?,
            "--max-symbols" => self.max_symbols = parse_num(need()?, flag)?,
            "--max-total-bytes" => self.max_total_bytes = parse_num(need()?, flag)?,
            "--max-parse-bytes" => self.max_parse_bytes = parse_num(need()?, flag)?,
            "--max-segmented-bytes" => self.max_segmented_bytes = parse_num(need()?, flag)?,
            "--index-dir" => self.index_dir = Some(PathBuf::from(need()?)),
            _ => return Ok(false),
        }
        Ok(true)
    }

    /// The parse bounds extraction applies (`extract::extract_with_bounds`).
    pub fn parse_bounds(&self) -> super::extract::ParseBounds {
        super::extract::ParseBounds {
            max_parse_bytes: self.max_parse_bytes,
            max_segmented_bytes: self.max_segmented_bytes,
        }
    }

    /// Boolean switches (no value).
    pub fn apply_switch(&mut self, flag: &str) -> bool {
        match flag {
            "--allow-non-git" => self.allow_non_git = true,
            "--include-untracked" => self.include_untracked = true,
            "--no-cache" => self.use_fact_cache = false,
            _ => return false,
        }
        true
    }

    /// Settings that change which files are indexed or how they are read. Stored in meta;
    /// a change forces a full rebuild so the index never mixes two eligibility rules.
    pub fn eligibility_fingerprint(&self) -> String {
        format!(
            "max_file_size={};max_parse_bytes={};max_segmented_bytes={};allow_non_git={};include_untracked={};max_files={};max_symbols={};max_total_bytes={}",
            self.max_file_size,
            self.max_parse_bytes,
            self.max_segmented_bytes,
            self.allow_non_git,
            self.include_untracked,
            self.max_files,
            self.max_symbols,
            self.max_total_bytes
        )
    }
}

/// The parse bounds an index was built under, read back from its stored
/// [`IndexConfig::eligibility_fingerprint`]; None when the fingerprint does not name
/// both (a store from before the segmented bound).
pub fn parse_bounds_of_fingerprint(fingerprint: &str) -> Option<super::extract::ParseBounds> {
    let field = |name: &str| -> Option<usize> {
        fingerprint
            .split(';')
            .find_map(|kv| kv.strip_prefix(name)?.strip_prefix('=')?.parse().ok())
    };
    Some(super::extract::ParseBounds::new(
        field("max_parse_bytes")?,
        field("max_segmented_bytes")?,
    ))
}

fn parse_num<T: std::str::FromStr>(v: &str, what: &str) -> Result<T, String> {
    v.trim()
        .parse()
        .map_err(|_| format!("{what}: not a number: {v:?}"))
}

fn parse_bool(v: &str) -> bool {
    matches!(
        v.trim().to_ascii_lowercase().as_str(),
        "1" | "true" | "yes" | "on"
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn precedence_file_then_env_then_flags() {
        let dir = tempfile::TempDir::new().unwrap();
        std::fs::write(
            dir.path().join(".xmustard.json"),
            r#"{"description":"x","index":{"content_retention":"none","max_files":7}}"#,
        )
        .unwrap();
        let mut cfg = IndexConfig::load(dir.path()).unwrap();
        // the process env may carry XMUSTARD_INDEX_* in CI; only assert file values
        // that the env override below does not touch.
        assert_eq!(cfg.max_files, 7);
        std::fs::write(
            dir.path().join(".xmustard.json"),
            r#"{"index":{"max_file_size":1073741824,"max_files":1000000}}"#,
        )
        .unwrap();
        let raised = IndexConfig::load(dir.path()).unwrap();
        assert_eq!(
            raised.max_file_size, DEFAULT_MAX_FILE_SIZE,
            "a repo cannot raise bounds"
        );
        assert_eq!(raised.max_files, DEFAULT_MAX_FILES);
        // nor widen what is read or kept
        std::fs::write(
            dir.path().join(".xmustard.json"),
            r#"{"index":{"allow_non_git":true,"include_untracked":true,"content_retention":"full"}}"#,
        )
        .unwrap();
        let widened = IndexConfig::load(dir.path()).unwrap();
        if std::env::var_os("XMUSTARD_INDEX_ALLOW_NON_GIT").is_none() {
            assert!(
                !widened.allow_non_git,
                "repo config enabled non-Git indexing"
            );
        }
        if std::env::var_os("XMUSTARD_INDEX_INCLUDE_UNTRACKED").is_none() {
            assert!(!widened.include_untracked);
        }
        if std::env::var_os("XMUSTARD_INDEX_CONTENT_RETENTION").is_none() {
            assert_eq!(widened.content_retention, ContentRetention::Symbol);
        }
        cfg.apply_env(|k| (k == "XMUSTARD_INDEX_CONTENT_RETENTION").then(|| "full".to_string()))
            .unwrap();
        assert_eq!(cfg.content_retention, ContentRetention::Full);
        assert!(
            cfg.apply_flag("--content-retention", Some("symbol"))
                .unwrap()
        );
        assert_eq!(cfg.content_retention, ContentRetention::Symbol);
        assert!(!cfg.apply_flag("--bogus", Some("1")).unwrap());
        assert!(cfg.apply_flag("--max-files", Some("x")).is_err());
    }

    // The segmented bound (G-SEGPARSE): off by default (lead ruling 12); the operator
    // turns it on with the environment or a flag; a repo file can lower it, never raise
    // it; it is part of the eligibility fingerprint, so a change rebuilds.
    #[test]
    fn the_segmented_bound_is_off_by_default_and_set_by_the_operator() {
        use super::super::extract::ParseBounds;
        let dir = tempfile::TempDir::new().unwrap();
        let default = IndexConfig::load(dir.path()).unwrap();
        if std::env::var_os("XMUSTARD_INDEX_MAX_SEGMENTED_BYTES").is_none() {
            assert_eq!(default.max_segmented_bytes, 0);
            assert_eq!(default.parse_bounds(), ParseBounds::default());
        }
        // the repository's file cannot turn it on
        std::fs::write(
            dir.path().join(".xmustard.json"),
            r#"{"index":{"max_segmented_bytes":1073741824}}"#,
        )
        .unwrap();
        let raised = IndexConfig::load(dir.path()).unwrap();
        assert_eq!(raised.max_segmented_bytes, default.max_segmented_bytes);
        // the operator's environment does
        let env = |v: &'static str| {
            move |k: &str| (k == "XMUSTARD_INDEX_MAX_SEGMENTED_BYTES").then(|| v.to_string())
        };
        let mut on = IndexConfig::default();
        on.apply_env(env("524288")).unwrap();
        assert_eq!(on.parse_bounds(), ParseBounds::segmented());
        assert_ne!(
            on.eligibility_fingerprint(),
            IndexConfig::default().eligibility_fingerprint()
        );
        assert!(on.apply_env(env("half a megabyte")).is_err());
        // and so does a flag
        let mut off = IndexConfig::default();
        assert!(
            off.apply_flag("--max-segmented-bytes", Some("200000"))
                .unwrap()
        );
        assert_eq!(off.parse_bounds().max_segmented_bytes, 200_000);
        assert_eq!(off.parse_bounds().max_parse_bytes, off.max_parse_bytes);
        // the stored fingerprint gives the bounds back to queries that re-parse a file
        assert!(off.apply_flag("--max-parse-bytes", Some("32768")).unwrap());
        assert_eq!(
            parse_bounds_of_fingerprint(&off.eligibility_fingerprint()),
            Some(off.parse_bounds())
        );
        assert_eq!(
            parse_bounds_of_fingerprint(
                "max_file_size=1;max_parse_bytes=65536;allow_non_git=false"
            ),
            None
        );
        assert!(off.apply_flag("--max-segmented-bytes", None).is_err());
    }

    #[test]
    fn bad_retention_is_an_error() {
        let dir = tempfile::TempDir::new().unwrap();
        std::fs::write(
            dir.path().join(".xmustard.json"),
            r#"{"index":{"content_retention":"everything"}}"#,
        )
        .unwrap();
        assert!(IndexConfig::load(dir.path()).is_err());
    }
}
