//! WS-18 contracts of hybrid search: the BM25 lane over function-aligned chunks finds
//! bodies, the docs lane is served from the index, hits carry bounded line-numbered
//! snippets and deterministic reasons, pages concatenate to the one-shot ranking, and a
//! query reads only the chunks it ranks.

use std::fs;
use std::path::Path;
use std::process::Command;

use serde_json::Value;
use tempfile::TempDir;
use xmustard_core::index::config::{ContentRetention, IndexConfig};
use xmustard_core::index::{self, fts, rerank};
use xmustard_core::search::{self, SearchOptions, SearchResult};

fn git(root: &Path, args: &[&str]) {
    let out = Command::new("git")
        .arg("-C")
        .arg(root)
        .args(args)
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "git {args:?}: {}",
        String::from_utf8_lossy(&out.stderr)
    );
}

fn write(root: &Path, rel: &str, content: &str) {
    let p = root.join(rel);
    fs::create_dir_all(p.parent().unwrap()).unwrap();
    fs::write(p, content).unwrap();
}

fn repo(files: &[(&str, &str)]) -> TempDir {
    let dir = TempDir::new().unwrap();
    for (rel, content) in files {
        write(dir.path(), rel, content);
    }
    git(dir.path(), &["init", "-q"]);
    git(dir.path(), &["config", "user.email", "t@t"]);
    git(dir.path(), &["config", "user.name", "t"]);
    commit(dir.path());
    dir
}

fn commit(root: &Path) {
    git(root, &["add", "-A"]);
    git(root, &["commit", "-qm", "c"]);
}

fn build(root: &Path, retention: ContentRetention) {
    let mut cfg = IndexConfig::load(root).unwrap();
    cfg.content_retention = retention;
    index::build(root, &cfg).unwrap();
}

fn update(root: &Path) -> index::IndexReport {
    let cfg = IndexConfig::load(root).unwrap();
    index::update(root, &cfg, None).unwrap()
}

fn run(root: &Path, query: &str, opts: SearchOptions<'_>) -> SearchResult {
    search::search(root, "ws", None, query, &opts)
}

fn query(root: &Path, q: &str, limit: usize) -> SearchResult {
    run(
        root,
        q,
        SearchOptions {
            limit,
            ..Default::default()
        },
    )
}

const RETRY_GO: &str = "package store\n\nimport \"time\"\n\n// RetryWithBackoff calls fn until it succeeds.\nfunc RetryWithBackoff(attempts int, base time.Duration, fn func() error) error {\n\tvar err error\n\tdelay := base\n\tfor i := 0; i < attempts; i++ {\n\t\tif err = fn(); err == nil {\n\t\t\treturn nil\n\t\t}\n\t\ttime.Sleep(delay)\n\t\tdelay *= 2\n\t}\n\treturn err\n}\n";

/// A small service: the retry and bucket bodies hold words their names do not.
fn fixture() -> TempDir {
    repo(&[
        ("store/retry.go", RETRY_GO),
        (
            "ratelimit/bucket.go",
            "package ratelimit\n\n// TokenBucket is a rate limiter.\ntype TokenBucket struct {\n\ttokens int\n}\n\n// Allow consumes one token.\nfunc (b *TokenBucket) Allow() bool {\n\tif b.tokens == 0 {\n\t\treturn false\n\t}\n\tb.tokens--\n\treturn true\n}\n",
        ),
        (
            "web/src/debounce.ts",
            "// debounce delays calls to fn.\nexport function debounce(fn: () => void, wait: number) {\n  let timer: ReturnType<typeof setTimeout> | undefined;\n  return () => {\n    if (timer) clearTimeout(timer);\n    timer = setTimeout(() => fn(), wait);\n  };\n}\n",
        ),
        (
            "docs/OPERATIONS.md",
            "# Operations\n\nRun the service behind a load balancer.\n\n## Retry policy\n\nSync jobs retry with a doubling delay, five attempts at most.\n",
        ),
        (
            "README.md",
            "# Fixture\n\nA tiny service for search tests.\n",
        ),
    ])
}

fn names(res: &SearchResult) -> Vec<(String, String)> {
    res.hits
        .iter()
        .map(|h| (h.path.clone(), h.name.clone()))
        .collect()
}

/// Body-term queries find the function whose name holds none of the terms.
#[test]
fn body_terms_find_functions_by_their_bodies() {
    let r = fixture();
    build(r.path(), ContentRetention::Symbol);
    for (q, path, name) in [
        ("time.Sleep delay", "store/retry.go", "RetryWithBackoff"),
        ("clearTimeout setTimeout", "web/src/debounce.ts", "debounce"),
        ("return false when empty", "ratelimit/bucket.go", "Allow"),
    ] {
        let res = query(r.path(), q, 5);
        let top = &res.hits[0];
        assert_eq!(
            (top.path.as_str(), top.name.as_str()),
            (path, name),
            "{q}: {:?}",
            names(&res)
        );
        assert!(
            top.lanes_matched.contains(&"bm25"),
            "{q}: {:?}",
            top.lanes_matched
        );
        assert!(
            !top.lanes_matched.contains(&"name"),
            "{q}: the name holds no term"
        );
        assert!(top.uid.as_deref().is_some_and(|u| !u.is_empty()));
        assert!(top.scores["bm25"] > 0.0 && top.scores["rrf"] > 0.0);
    }
}

/// Snippets are bounded (at most three windows of ±1 line), line-numbered, clipped to
/// the chunk, and point at the lines that matched.
#[test]
fn snippets_are_bounded_line_numbered_and_on_the_match() {
    let r = fixture();
    build(r.path(), ContentRetention::Symbol);
    let res = query(r.path(), "time.Sleep delay", 5);
    let top = &res.hits[0];
    // the declaration's span includes its doc comment
    assert_eq!(top.lines, Some([5, 17]));
    assert!(!top.snippet.is_empty() && top.snippet.len() <= rerank::MAX_SNIPPETS);
    for s in &top.snippet {
        let lines: Vec<&str> = s.text.lines().collect();
        assert!(lines.len() <= 3, "{:?}", s.text);
        for (k, l) in lines.iter().enumerate() {
            let n: u32 = l.split(':').next().unwrap().parse().unwrap();
            assert!((5..=17).contains(&n), "{l}");
            assert_eq!(n, s.line - 1 + k as u32 + u32::from(s.line == 5), "{l}");
        }
    }
    assert!(
        top.snippet
            .iter()
            .any(|s| s.text.contains("13: \t\ttime.Sleep(delay)")),
        "{:?}",
        top.snippet
    );
    // every returned hit stays within the per-hit bound
    let wide = query(r.path(), "delay token timer retry", 25);
    for h in &wide.hits {
        assert!(h.snippet.len() <= rerank::MAX_SNIPPETS);
        assert!(h.snippet.iter().all(|s| s.text.lines().count() <= 3));
    }
}

/// reasons[] explain every hit, and the same query renders the same bytes.
#[test]
fn reasons_are_present_and_deterministic() {
    let r = fixture();
    build(r.path(), ContentRetention::Symbol);
    let render = |res: &SearchResult| {
        let mut v: Value = serde_json::to_value(res).unwrap();
        v.as_object_mut().unwrap().remove("generated_at");
        v.as_object_mut().unwrap().remove("freshness");
        serde_json::to_string(&v).unwrap()
    };
    let a = query(r.path(), "retry delay token", 25);
    let b = query(r.path(), "retry delay token", 25);
    assert_eq!(render(&a), render(&b));
    assert!(!a.hits.is_empty());
    for h in &a.hits {
        assert!(!h.reasons.is_empty(), "{h:?}");
        assert_eq!(h.reason, h.reasons.join(" · "));
        assert!(!h.lanes_matched.is_empty());
        for lane in &h.lanes_matched {
            assert!(h.scores.contains_key(lane), "{lane} has no score: {h:?}");
        }
    }
    let exact = query(r.path(), "RetryWithBackoff", 5);
    assert_eq!(
        exact.hits[0].reasons[0],
        "exact declaration match: RetryWithBackoff"
    );
    // the hashing lane is named for what it is
    assert!(!render(&a).contains("semantic"));
}

/// Pages concatenate to the one-shot ranking without repeats, and omitted counts what
/// is left after each page.
#[test]
fn pages_concatenate_to_the_one_shot_ranking() {
    let r = fixture();
    build(r.path(), ContentRetention::Symbol);
    let q = "retry delay token timer bucket";
    let all = query(r.path(), q, 50);
    assert!(all.hits.len() >= 6, "{:?}", names(&all));
    let mut paged = Vec::new();
    let mut offset = 0;
    loop {
        let page = run(
            r.path(),
            q,
            SearchOptions {
                limit: 3,
                offset,
                ..Default::default()
            },
        );
        assert_eq!(page.total, all.total);
        assert_eq!(page.offset, offset);
        paged.extend(
            page.hits
                .iter()
                .map(|h| (h.path.clone(), h.name.clone(), h.line)),
        );
        offset += page.hits.len();
        assert_eq!(page.omitted, all.total - offset);
        if page.omitted == 0 || page.hits.is_empty() {
            break;
        }
    }
    let one_shot: Vec<_> = all
        .hits
        .iter()
        .map(|h| (h.path.clone(), h.name.clone(), h.line))
        .collect();
    assert_eq!(paged[..one_shot.len()], one_shot[..]);
}

/// The docs lane answers from the index: a doc edited after indexing still answers
/// with its indexed section (the snippet is withheld, never stale), and a query reads
/// only the chunks it ranks.
#[test]
fn docs_come_from_the_index_and_queries_read_only_ranked_chunks() {
    let mut files: Vec<(String, String)> = (0..40)
        .map(|i| {
            (
                format!("docs/note{i:02}.md"),
                format!("# Note {i}\n\nfiller text about topic{i}\n"),
            )
        })
        .collect();
    files.push((
        "docs/runbook.md".into(),
        "# Runbook\n\n## Failover\n\nPromote the zebracorn replica first.\n".into(),
    ));
    files.push(("lib.rs".into(), "pub fn unrelated() {}\n".into()));
    let refs: Vec<(&str, &str)> = files
        .iter()
        .map(|(a, b)| (a.as_str(), b.as_str()))
        .collect();
    let r = repo(&refs);
    build(r.path(), ContentRetention::Symbol);

    let before = fts::chunk_reads();
    let res = query(r.path(), "zebracorn replica", 10);
    let reads = fts::chunk_reads() - before;
    let doc = res
        .hits
        .iter()
        .find(|h| h.kind == "doc")
        .unwrap_or_else(|| panic!("{:?}", names(&res)));
    assert_eq!(doc.path, "docs/runbook.md");
    assert_eq!(doc.lines, Some([3, 5]));
    assert!(
        doc.reasons.iter().any(|r| r == "docs: doc section"),
        "{:?}",
        doc.reasons
    );
    // one read per ranked chunk at most: never the 40 other docs
    assert!(
        reads <= res.total.min(search::RERANK_K) as u64,
        "{reads} reads for {} candidates",
        res.total
    );

    // an edit the index has not seen: the indexed section still answers, without text
    write(
        r.path(),
        "docs/runbook.md",
        "# Runbook\n\nRewritten entirely.\n",
    );
    let stale = query(r.path(), "zebracorn replica", 10);
    let doc = stale.hits.iter().find(|h| h.kind == "doc").unwrap();
    assert!(doc.snippet.is_empty());
    assert!(
        doc.reasons
            .iter()
            .any(|r| r == "no snippet: file changed since it was indexed"),
        "{:?}",
        doc.reasons
    );

    // the update rewrites only that doc; the old words are gone, the new ones found
    commit(r.path());
    let rep = update(r.path());
    assert_eq!(rep.counters.docs.written, 1, "{:?}", rep.counters.docs);
    assert_eq!(rep.counters.docs.unchanged, 40);
    assert!(
        query(r.path(), "zebracorn", 10)
            .hits
            .iter()
            .all(|h| h.kind != "doc")
    );
    let fresh = query(r.path(), "rewritten entirely", 10);
    assert!(fresh.hits.iter().any(|h| h.path == "docs/runbook.md"));
}

/// A doc-only change never starts a new graph generation, and incremental doc updates
/// leave the same index as a full build.
#[test]
fn doc_updates_match_a_full_build() {
    let r = fixture();
    build(r.path(), ContentRetention::Symbol);
    let digest = |root: &Path| {
        let cfg = IndexConfig::load(root).unwrap();
        index::stats(root, &cfg, true).unwrap()["content_digest"]
            .as_str()
            .unwrap()
            .to_string()
    };
    write(
        r.path(),
        "docs/OPERATIONS.md",
        "# Operations\n\n## Scaling\n\nAdd replicas.\n",
    );
    write(r.path(), "docs/NEW.md", "# New\n\nfresh words\n");
    fs::remove_file(r.path().join("README.md")).unwrap();
    commit(r.path());
    let rep = update(r.path());
    assert_eq!(rep.mode, "noop", "code did not change: {rep:?}");
    assert_eq!(
        (rep.counters.docs.written, rep.counters.docs.deleted),
        (2, 1)
    );
    let incremental = digest(r.path());
    build(r.path(), ContentRetention::Symbol);
    assert_eq!(incremental, digest(r.path()));
}

/// path_glob keeps only matching paths, in every lane.
#[test]
fn path_glob_filters_every_lane() {
    let r = fixture();
    build(r.path(), ContentRetention::Symbol);
    let res = run(
        r.path(),
        "retry delay token timer",
        SearchOptions {
            limit: 25,
            path_glob: Some("**/*.go"),
            ..Default::default()
        },
    );
    assert!(!res.hits.is_empty());
    assert!(
        res.hits.iter().all(|h| h.path.ends_with(".go")),
        "{:?}",
        names(&res)
    );
}

/// With `content_retention=none` the docs lane indexes no prose.
#[test]
fn retention_none_indexes_no_prose() {
    let r = fixture();
    build(r.path(), ContentRetention::None);
    let res = query(r.path(), "load balancer", 10);
    assert!(
        res.hits.iter().all(|h| h.kind != "doc"),
        "{:?}",
        names(&res)
    );
}

/// A store from before the docs tables (schema 3) still answers the graph lanes; the
/// text lanes wait for the update that rebuilds it and say so.
#[test]
fn an_older_store_answers_without_text_lanes() {
    let r = fixture();
    build(r.path(), ContentRetention::Symbol);
    let cfg = IndexConfig::load(r.path()).unwrap();
    let db = index::stats(r.path(), &cfg, false).unwrap()["index_path"]
        .as_str()
        .unwrap()
        .to_string();
    rusqlite::Connection::open(&db)
        .unwrap()
        .execute(
            "UPDATE meta SET value = '3' WHERE key = 'schema_version'",
            [],
        )
        .unwrap();
    let res = query(r.path(), "RetryWithBackoff", 5);
    assert_eq!(res.hits[0].name, "RetryWithBackoff");
    assert!(res.hits.iter().all(|h| !h.lanes_matched.contains(&"bm25")));
    assert!(
        res.degradations.iter().any(|d| d.contains(&format!(
            "need index schema {}; the store is schema 3",
            index::schema::SCHEMA_VERSION
        ))),
        "{:?}",
        res.degradations
    );
    // an older store is a known state, not a failed read
    assert!(!res.coverage.loss_counts.contains_key("graph_read_error"));
}

/// Secret paths never put text into an answer: a doc under `.ssh/` or named `.env.*` is
/// listed but never read or indexed, a code chunk of a `.env.*` file ranks without a
/// snippet, and credential-shaped words in any other snippet are masked, under every
/// retention.
#[test]
fn secret_paths_and_secret_words_never_reach_a_snippet() {
    let r = repo(&[
        (
            ".ssh/notes.md",
            "# Hosts\n\nzebrakey host prod-db password hunter2zebra\n",
        ),
        (".env.md", "# Env\n\nzebrakey staging password zebrapass\n"),
        (
            ".env.ts",
            "export function zebraKey() {\n  return \"zebra-apikey-value\";\n}\n",
        ),
        (
            "src/lib.rs",
            "pub fn zebra_token() -> &'static str {\n    \"ghp_16C7e42F292c6912E7710c838347Ae178B4a\"\n}\n",
        ),
        ("README.md", "# Zebra\n\nzebrakey docs live here.\n"),
    ]);
    for retention in [ContentRetention::Symbol, ContentRetention::Full] {
        build(r.path(), retention);
        let res = query(r.path(), "zebra zebrakey", 25);
        let body = serde_json::to_string(&res).unwrap();
        for leak in [
            "hunter2zebra",
            "zebrapass",
            "zebra-apikey-value",
            "ghp_16C7",
        ] {
            assert!(!body.contains(leak), "{retention:?}: {leak} leaked: {body}");
        }
        assert!(
            res.hits
                .iter()
                .all(|h| h.path != ".ssh/notes.md" && h.path != ".env.md"),
            "{retention:?}: {:?}",
            names(&res)
        );
        let env = res
            .hits
            .iter()
            .find(|h| h.path == ".env.ts" && h.kind == "symbol")
            .unwrap_or_else(|| panic!("{retention:?}: {:?}", names(&res)));
        assert!(env.snippet.is_empty());
        assert!(
            env.reasons.iter().any(|r| r == "no snippet: secret path"),
            "{:?}",
            env.reasons
        );
        let lib = res
            .hits
            .iter()
            .find(|h| h.path == "src/lib.rs" && !h.snippet.is_empty())
            .unwrap_or_else(|| panic!("{retention:?}: {:?}", names(&res)));
        assert!(
            lib.snippet
                .iter()
                .any(|s| s.text.contains("\"[redacted]\"")),
            "{:?}",
            lib.snippet
        );
        // the secret docs are listed, never read: no chunks, status secret_path
        let cfg = IndexConfig::load(r.path()).unwrap();
        let db = index::stats(r.path(), &cfg, false).unwrap()["index_path"]
            .as_str()
            .unwrap()
            .to_string();
        let conn = rusqlite::Connection::open(db).unwrap();
        let rows: Vec<(String, String, i64)> = conn
            .prepare(
                "SELECT d.path, d.status, (SELECT count(*) FROM doc_chunks c WHERE c.doc_id = d.id)
                 FROM docs d WHERE d.path IN ('.ssh/notes.md', '.env.md') ORDER BY d.path",
            )
            .unwrap()
            .query_map([], |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)))
            .unwrap()
            .map(Result::unwrap)
            .collect();
        assert_eq!(
            rows,
            [
                (".env.md".into(), "secret_path".into(), 0),
                (".ssh/notes.md".into(), "secret_path".into(), 0)
            ]
        );
    }
}

/// Under `content_retention=full` the stored chunk text answers, with no file read,
/// only while the file's stat key is unchanged; an edit the index has not seen withholds
/// the snippet, as under the default retention.
#[test]
fn stored_text_answers_only_while_the_file_is_unchanged() {
    // one code file and no docs, so every chunk the query reads has stored text
    let r = repo(&[("store/retry.go", RETRY_GO)]);
    // an mtime well before the scan keeps the stat key out of the racy window
    let old = Command::new("touch")
        .args(["-t", "202001010000", "store/retry.go"])
        .current_dir(r.path())
        .status()
        .unwrap();
    assert!(old.success());
    build(r.path(), ContentRetention::Full);
    let top = |root: &Path| query(root, "time.Sleep delay", 5).hits.remove(0);

    let before = fts::chunk_reads();
    let fresh = top(r.path());
    assert_eq!(fts::chunk_reads(), before, "the stored text answers");
    assert!(
        fresh
            .snippet
            .iter()
            .any(|s| s.text.contains("time.Sleep(delay)")),
        "{:?}",
        fresh.snippet
    );

    let src = fs::read_to_string(r.path().join("store/retry.go")).unwrap();
    write(
        r.path(),
        "store/retry.go",
        &src.replace("time.Sleep(delay)", "time.Sleep(delay * 3)"),
    );
    let stale = top(r.path());
    assert_eq!(stale.path, "store/retry.go");
    assert!(stale.snippet.is_empty(), "{:?}", stale.snippet);
    assert!(
        stale
            .reasons
            .iter()
            .any(|r| r == "no snippet: file changed since it was indexed"),
        "{:?}",
        stale.reasons
    );
}

/// A page past the reranked head reports no rerank: its score is the fused score, and
/// no rerank feature is given as a reason.
#[test]
fn hits_past_the_rerank_head_report_no_rerank() {
    let src: String = (0..60)
        .map(|i| format!("pub fn gadget_{i:02}() {{ gadget(); }}\n"))
        .collect();
    let r = repo(&[("lib.rs", &src), ("core.rs", "pub fn gadget() {}\n")]);
    build(r.path(), ContentRetention::Symbol);
    let head = query(r.path(), "gadget", search::RERANK_K);
    assert!(head.hits.iter().any(|h| h.scores["rerank"] > 0.0));
    let tail = run(
        r.path(),
        "gadget",
        SearchOptions {
            limit: 10,
            offset: search::RERANK_K,
            ..Default::default()
        },
    );
    assert!(!tail.hits.is_empty(), "{} candidates", tail.total);
    for h in &tail.hits {
        assert_eq!(h.scores["rerank"], 0.0, "{h:?}");
        assert_eq!(h.score, h.scores["rrf"], "{h:?}");
        let rerank_reason = |r: &String| {
            [
                "declaration",
                "identifier match",
                "window coverage",
                "dense line",
                "symbol-like line",
            ]
            .iter()
            .any(|f| r.contains(f))
        };
        assert!(!h.reasons.iter().any(rerank_reason), "{:?}", h.reasons);
    }
}

/// The CLI reads flags only before the root: a query or seed shaped like a flag stays
/// a positional, and an unknown leading flag is refused.
#[test]
fn cli_flags_lead_the_positionals() {
    let r = fixture();
    build(r.path(), ContentRetention::Symbol);
    let root = r.path().to_str().unwrap();
    let cli = |args: &[&str]| Command::new(BIN).arg("search").args(args).output().unwrap();
    let out = cli(&["--offset=1", root, "ws", "retry delay", "3", "--offset=2"]);
    assert!(
        out.status.success(),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );
    let v: Value = serde_json::from_slice(&out.stdout).unwrap();
    assert_eq!(v["offset"], 1, "the seed --offset=2 is not a flag");
    let out = cli(&[root, "ws", "--path-glob=x", "3"]);
    let v: Value = serde_json::from_slice(&out.stdout).unwrap();
    assert_eq!(v["query"], "--path-glob=x");
    assert_eq!(cli(&["--limit=3", root, "ws", "q"]).status.code(), Some(2));
}

/// The hidden lane-ablation switch (EVAL-NL) is read by the core's search command.
/// Unset or blank, the answer is the default one; set, the named lanes rank nothing and
/// the answer says which lanes were off.
#[test]
fn the_search_command_reads_the_lane_switch_and_unset_changes_nothing() {
    let r = fixture();
    build(r.path(), ContentRetention::Symbol);
    let root = r.path().to_str().unwrap();
    let q = "RetryWithBackoff retry delay";
    // the members that describe the ranking (generated_at and freshness carry clocks)
    let cli = |lanes: Option<&str>| {
        let mut cmd = Command::new(BIN);
        cmd.args(["search", root, "ws", q, "10"]);
        match lanes {
            Some(v) => cmd.env(search::LANES_ENV, v),
            None => cmd.env_remove(search::LANES_ENV),
        };
        let out = cmd.output().unwrap();
        assert!(
            out.status.success(),
            "{}",
            String::from_utf8_lossy(&out.stderr)
        );
        let v: Value = serde_json::from_slice(&out.stdout).unwrap();
        ["hits", "total", "omitted", "degradations"].map(|k| v[k].clone())
    };
    let unset = cli(None);
    let lib = serde_json::to_value(query(r.path(), q, 10)).unwrap();
    assert_eq!(
        unset,
        ["hits", "total", "omitted", "degradations"].map(|k| lib[k].clone()),
        "unset, the command answers what the library's default answers"
    );
    assert_eq!(unset, cli(Some("")));
    assert_eq!(unset, cli(Some(" , ")));
    let lanes_of = |hits: &Value| -> Vec<String> {
        hits.as_array()
            .unwrap()
            .iter()
            .flat_map(|h| h["lanes_matched"].as_array().unwrap().clone())
            .map(|l| l.as_str().unwrap().to_string())
            .collect()
    };
    assert!(lanes_of(&unset[0]).iter().any(|l| l == "name"));

    let ablated = cli(Some("-name"));
    assert!(!ablated[0].as_array().unwrap().is_empty());
    assert!(!lanes_of(&ablated[0]).iter().any(|l| l == "name"));
    assert!(
        ablated[3]
            .as_array()
            .unwrap()
            .iter()
            .any(|d| d == "lanes off for measurement (XMUSTARD_SEARCH_LANES): name"),
        "{:?}",
        ablated[3]
    );
    let none = cli(Some(
        "-bm25,-name,-fuzzy,-structural,-proximity,-docs,-intent",
    ));
    assert_eq!(none[1], 0);
    assert!(none[0].as_array().unwrap().is_empty());
}

// ---------------------------------------------------------------------------
// BM25 cache measurement (resident service, real corpora)
// ---------------------------------------------------------------------------

const BIN: &str = env!("CARGO_BIN_EXE_xmustard-core");

/// Resident set size of a process in bytes (`ps`, the gate's basis).
fn rss_of(pid: u32) -> u64 {
    let out = Command::new("ps")
        .args(["-o", "rss=", "-p", &pid.to_string()])
        .output()
        .unwrap();
    String::from_utf8_lossy(&out.stdout)
        .trim()
        .parse::<u64>()
        .unwrap_or(0)
        * 1024
}

/// A resident `serve` process answering framed JSON-RPC calls one at a time.
struct Serve {
    child: std::process::Child,
    stdin: std::process::ChildStdin,
    stdout: std::io::BufReader<std::process::ChildStdout>,
    next: i64,
}

impl Serve {
    fn start(index_dir: &Path, text_lanes: &str) -> Serve {
        use std::process::Stdio;
        let mut child = Command::new(BIN)
            .args(["serve", "--max-inflight=1", "--trim-idle-ms=0"])
            .env("XMUSTARD_INDEX_DIR", index_dir)
            .env("XMUSTARD_SEARCH_TEXT_LANES", text_lanes)
            // as the Go supervisor starts the resident worker: one glibc arena
            .env("MALLOC_ARENA_MAX", "1")
            // and the fixed mmap threshold (rustcore.serveMmapThreshold), as production does
            .env("MALLOC_MMAP_THRESHOLD_", "131072")
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::inherit())
            .spawn()
            .unwrap();
        let stdin = child.stdin.take().unwrap();
        let stdout = std::io::BufReader::new(child.stdout.take().unwrap());
        let mut s = Serve {
            child,
            stdin,
            stdout,
            next: 0,
        };
        s.call("initialize", &[]);
        s
    }

    fn call(&mut self, method: &str, args: &[&str]) -> Value {
        use std::io::Read;
        use xmustard_core::serve::{read_header, write_frame};
        self.next += 1;
        let body = serde_json::json!({"jsonrpc": "2.0", "id": self.next, "method": method, "params": {"args": args}});
        write_frame(
            &mut self.stdin,
            Some(self.next),
            &[body.to_string().as_bytes()],
        )
        .unwrap();
        let header = read_header(&mut self.stdout).unwrap();
        let mut buf = vec![0; header.len];
        self.stdout.read_exact(&mut buf).unwrap();
        let v: Value = serde_json::from_slice(&buf).unwrap();
        assert!(v.get("error").is_none(), "{v}");
        v["result"].clone()
    }
}

impl Drop for Serve {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

/// Queries shaped like an agent's: identifiers split into words (as D-02's known-item
/// queries), identifiers as written, and body/prose phrases.
fn corpus_queries(db: &Path) -> Vec<String> {
    let conn = rusqlite::Connection::open(db).unwrap();
    let names: Vec<String> = conn
        .prepare(
            "SELECT n.name FROM symbols s JOIN names n ON n.id = s.name_id
             WHERE length(n.name) >= 8 AND s.local = 0 ORDER BY s.uid LIMIT 4000",
        )
        .unwrap()
        .query_map([], |r| r.get(0))
        .unwrap()
        .map(Result::unwrap)
        .collect();
    let mut out: Vec<String> = names
        .iter()
        .step_by((names.len() / 30).max(1))
        .take(30)
        .enumerate()
        .map(|(i, n)| match i % 2 {
            0 => n.clone(),
            _ => fts::query_terms(n)
                .into_iter()
                .skip(1)
                .collect::<Vec<_>>()
                .join(" "),
        })
        .collect();
    out.extend(
        [
            "retry with exponential backoff",
            "parse json response body",
            "read file contents from disk",
            "format error message",
            "render component props",
            "http request headers",
            "cache invalidation",
            "token expiry refresh",
            "workspace folder path",
            "stream chunk buffer",
        ]
        .map(str::to_string),
    );
    out
}

/// WS-18 acceptance (BM25 cache, 5 MiB steady / 8 MiB peak): the resident service's RSS growth over a
/// query mix on a real corpus, with the text lanes on minus off. Runs when
/// XMUSTARD_PARITY_FIXTURES holds `cline` and `pi-mono` clones (Apache-2.0 / MIT); the
/// index is written to a temporary directory, never into the fixtures. Results are
/// recorded in docs/benchmarks/2026-09-28-ws18-hybrid-search.md.
#[test]
fn resident_bm25_cache_stays_within_its_line() {
    let Some(base) = std::env::var_os("XMUSTARD_PARITY_FIXTURES").map(std::path::PathBuf::from)
    else {
        eprintln!("XMUSTARD_PARITY_FIXTURES unset; skipping the BM25 cache measurement");
        return;
    };
    const MIB: f64 = (1 << 20) as f64;
    for name in ["cline", "pi-mono"] {
        let root = base.join(name);
        if !root.join(".git").exists() {
            eprintln!("{} missing; skipped", root.display());
            continue;
        }
        let dir = TempDir::new().unwrap();
        let out = Command::new(BIN)
            .args(["index", "build", root.to_str().unwrap()])
            .env("XMUSTARD_INDEX_DIR", dir.path())
            .output()
            .unwrap();
        assert!(
            out.status.success(),
            "{}",
            String::from_utf8_lossy(&out.stderr)
        );
        let queries = corpus_queries(&dir.path().join(index::DB_FILE));
        let root_s = root.to_str().unwrap();
        let mut growth = std::collections::BTreeMap::new();
        for lanes in ["off", "on"] {
            let mut s = Serve::start(dir.path(), lanes);
            let start = rss_of(s.child.id());
            let mut peak = start;
            let mut texts = 0usize;
            for round in 0..3 {
                for q in &queries {
                    let v = s.call("search", &[root_s, "ws", q, "25"]);
                    texts += v["hits"]
                        .as_array()
                        .unwrap()
                        .iter()
                        .filter(|h| h["lanes_matched"].to_string().contains("bm25"))
                        .count();
                    peak = peak.max(rss_of(s.child.id()));
                    assert_eq!(v["freshness"]["source"], "resident_index", "{round}");
                }
            }
            let steady = rss_of(s.child.id());
            eprintln!(
                "{name}: text lanes {lanes}: start {:.1} MiB, steady +{:.1}, peak +{:.1} over {} queries x3 ({texts} bm25 hits)",
                start as f64 / MIB,
                steady.saturating_sub(start) as f64 / MIB,
                peak.saturating_sub(start) as f64 / MIB,
                queries.len()
            );
            growth.insert(
                lanes,
                (steady.saturating_sub(start), peak.saturating_sub(start)),
            );
        }
        let (on, off) = (growth["on"], growth["off"]);
        let steady = on.0.saturating_sub(off.0) as f64 / MIB;
        let peak = on.1.saturating_sub(off.1) as f64 / MIB;
        eprintln!("{name}: BM25 cache: steady +{steady:.1} MiB, peak +{peak:.1} MiB");
        assert!(
            steady <= 5.0,
            "{name}: BM25 lanes add {steady:.1} MiB steady, over the 5 MiB line"
        );
        assert!(
            peak <= 8.0,
            "{name}: BM25 lanes add {peak:.1} MiB at peak, over the 8 MiB line"
        );
    }
}

/// A resident service stops answering from its cached snapshot when the index
/// directory stops being one a reader may trust (WS-FIX-11).
///
/// This is the path the unit-level tests cannot reach: `Snapshots::open` serves a
/// cached snapshot whenever the store's stat stamp is unchanged, so a directory the
/// operator widened *after* the first query is never re-examined unless the check runs
/// on the cache hit. Two searches prove it: one populates the cache, then the mode is
/// widened, then the next must not answer from the store.
#[test]
fn a_resident_service_drops_its_cached_snapshot_when_the_dir_widens() {
    use std::os::unix::fs::PermissionsExt;
    let r = repo(&[("a.ts", "export function alphaOnlyName() { return 1; }\n")]);
    let root = r.path().to_str().unwrap().to_string();
    let dir = TempDir::new().unwrap();
    fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o700)).unwrap();
    let built = Command::new(BIN)
        .args(["index", "build", &root])
        .env("XMUSTARD_INDEX_DIR", dir.path())
        .output()
        .unwrap();
    assert!(
        built.status.success(),
        "{}",
        String::from_utf8_lossy(&built.stderr)
    );

    let mut s = Serve::start(dir.path(), "off");
    let first = s.call("search", &[&root, "ws", "alphaOnlyName", "25"]);
    assert_eq!(
        first["freshness"]["source"].as_str(),
        Some("resident_index"),
        "{first:#}"
    );

    // the operator widens the directory after the snapshot was cached; the store's
    // stamp is unchanged, so only an explicit re-check notices
    fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o770)).unwrap();
    let second = s.call("search", &[&root, "ws", "alphaOnlyName", "25"]);
    assert_ne!(
        second["freshness"]["source"].as_str(),
        Some("resident_index"),
        "a resident service kept answering from a group-writable index directory: {second:#}"
    );

    fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o700)).unwrap();
    let third = s.call("search", &[&root, "ws", "alphaOnlyName", "25"]);
    assert_eq!(
        third["freshness"]["source"].as_str(),
        Some("resident_index"),
        "the resident index did not come back after chmod 700: {third:#}"
    );
}
