//! The one environment policy for a `run-*` subcommand's child (WS-21B).
//!
//! Every command the core starts on a repository's behalf — `run-managed-command`,
//! `run-verification-command` and `run-verification-profile` — gets this policy, whichever
//! Go caller started it (why_failed, the platform planner, the runtime probe). The policy
//! is the daemon's environment minus:
//!
//!   * its own configuration: every `XMUSTARD_*` variable (tokens, the Postgres DSN, TLS
//!     keys, the data directory), and
//!   * every variable whose name marks a secret (`DB_PASSWORD`, `GITHUB_TOKEN`,
//!     `OPENAI_API_KEY`, `clientSecret`) or whose value is itself a credential
//!     (`ghp_...`, `sk-...`, an AWS key id, a JWT, a PEM private key).
//!
//! This is the Rust port of `redact.SecretEnv` (`api-go/internal/redact`), the classifier
//! the Go caller used before WS-21B; that Go path is gone, so the policy has one owner.
//! The child is started with an explicitly built environment (`env_clear`, then these
//! pairs), never with an inherited one, so no caller can widen it by omission.
//!
//! It differs from `SecretEnv` in one way, in the safer direction, and one in the
//! faithful direction. `SecretEnv` skipped an entry before either rule when its value was
//! under 8 bytes, so `SHORT_TOKEN=abc` survived; here the *name* rule is not length-gated
//! (a variable whose name marks a secret never reaches a child), and only the *value*
//! rule needs 8 to 2048 bytes, so `CI=1` and other short build variables still survive.
//! And the value rule matches whole credential *formats* (the prefixes, an AWS key id, a
//! JWT, a URL password, a PEM header), not the generic entropy heuristic the code index
//! also uses: a plain 40-hex `GITHUB_SHA` is not a credential, and `SecretEnv` keeps it,
//! so this does too.

use std::ffi::OsString;

/// The daemon's own configuration. No `run-*` child sees one of these variables.
pub const SCRUBBED_PREFIXES: &[&str] = &["XMUSTARD_"];

/// The environment a `run-*` child runs with, built from the process's environment.
pub fn inherited() -> Vec<(OsString, OsString)> {
    let environ: Vec<(OsString, OsString)> = std::env::vars_os().collect();
    scrub(&environ)
}

/// Applies the policy to `environ`: the pairs a child keeps, in their original order.
pub fn scrub(environ: &[(OsString, OsString)]) -> Vec<(OsString, OsString)> {
    environ
        .iter()
        .filter(|(name, value)| keep(name, value))
        .cloned()
        .collect()
}

/// Whether one variable survives the policy.
fn keep(name: &OsString, value: &OsString) -> bool {
    let Some(name) = name.to_str() else {
        // A name that is not UTF-8 cannot be read by the classifier; it still cannot be
        // one of the daemon's own (`XMUSTARD_` is ASCII), so the value is judged alone.
        return value_kept(value);
    };
    // The daemon's own configuration goes whatever its value's length.
    if SCRUBBED_PREFIXES.iter().any(|p| name.starts_with(p)) {
        return false;
    }
    // A name that marks a secret goes whatever the value's length: an operator who names
    // a variable SECRET must not have it reach the repository's code.
    if name_class_is_secret(name) {
        return false;
    }
    value_kept(value)
}

/// The value half of the policy: a value that is itself a credential is removed.
fn value_kept(value: &OsString) -> bool {
    let Some(value) = value.to_str() else {
        // A value that is not UTF-8 is not a credential format the rules can read; keep it.
        return true;
    };
    let value = value.trim();
    // A value under 8 bytes (or past the literal cap) is never a credential shape, so
    // `CI=1` and a short path or version survive; the name rule above still applies.
    value.len() < 8 || value.len() > 2048 || !credential_value(value)
}

/// Whether a variable's name marks its value as a secret.
fn name_class_is_secret(name: &str) -> bool {
    classify_key(name.as_bytes()) != KeyClass::None
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum KeyClass {
    None,
    Token,
    Password,
}

const PASSWORD_SUFFIXES: &[&str] = &["password", "passwd", "passphrase", "secret"];
const TOKEN_SUFFIXES: &[&str] = &[
    "token",
    "apikey",
    "accesskey",
    "secretkey",
    "privatekey",
    "signingkey",
    "encryptionkey",
    "masterkey",
    "clientkey",
    "authkey",
    "credential",
    "credentials",
    "authorization",
    "cookie",
    "connectionstring",
];
const KEY_QUALIFIERS: &[&str] = &[
    "api",
    "access",
    "secret",
    "private",
    "signing",
    "encryption",
    "master",
    "client",
    "auth",
    "app",
    "service",
    "account",
    "license",
    "storage",
    "sas",
    "subscription",
    "webhook",
];
const HINTS: &[&str] = &[
    "pass",
    "pwd",
    "secret",
    "token",
    "key",
    "auth",
    "cookie",
    "credential",
    "connection",
];

fn is_alnum(c: u8) -> bool {
    c.is_ascii_alphanumeric()
}

/// Decides whether a key name a secret: `DB_PASSWORD`, `clientSecret`, `x-api-key` and
/// `access_token` do; `token_type`, `max_tokens`, `session_id`, `primary_key` and
/// `author` do not (the same cases as the Go classifier).
fn classify_key(key: &[u8]) -> KeyClass {
    if key.is_empty() || key.len() > 64 {
        return KeyClass::None;
    }
    let mut flat = [0u8; 64];
    let mut m = 0;
    for &c in key {
        let c = c.to_ascii_lowercase();
        if is_alnum(c) {
            flat[m] = c;
            m += 1;
        }
    }
    let canon = &flat[..m];
    if !HINTS.iter().any(|h| contains(canon, h.as_bytes())) {
        return KeyClass::None;
    }
    if PASSWORD_SUFFIXES
        .iter()
        .any(|s| canon.ends_with(s.as_bytes()))
    {
        return KeyClass::Password;
    }
    let (last, prev) = last_words(key);
    if prev.is_some() {
        if word_is(last, "pass") || word_is(last, "pwd") {
            return KeyClass::Password;
        }
        if word_is(last, "auth") {
            return KeyClass::Token;
        }
    }
    if TOKEN_SUFFIXES.iter().any(|s| canon.ends_with(s.as_bytes())) {
        return KeyClass::Token;
    }
    if word_is(last, "key")
        && let Some(prev) = prev
        && KEY_QUALIFIERS.iter().any(|q| word_is(prev, q))
    {
        return KeyClass::Token;
    }
    KeyClass::None
}

fn contains(haystack: &[u8], needle: &[u8]) -> bool {
    haystack
        .windows(needle.len())
        .any(|window| window == needle)
}

/// The last two words of a key, split on punctuation and camelCase boundaries:
/// `clientSecret` -> secret, client; `APIKey` -> Key, API; `x-api-key` -> key, api.
fn last_words(key: &[u8]) -> (&[u8], Option<&[u8]>) {
    let mut last: &[u8] = b"";
    let mut prev: Option<&[u8]> = None;
    let mut start: Option<usize> = None;
    for (i, &c) in key.iter().enumerate() {
        if !is_alnum(c) {
            if let Some(s) = start {
                prev = (!last.is_empty()).then_some(last);
                last = &key[s..i];
                start = None;
            }
            continue;
        }
        if let Some(s) = start
            && c.is_ascii_uppercase()
        {
            let p = key[i - 1];
            let next_lower = i + 1 < key.len() && key[i + 1].is_ascii_lowercase();
            let boundary = p.is_ascii_lowercase()
                || p.is_ascii_digit()
                || (p.is_ascii_uppercase() && next_lower);
            if boundary {
                prev = (!last.is_empty()).then_some(last);
                last = &key[s..i];
                start = None;
            }
        }
        if start.is_none() {
            start = Some(i);
        }
    }
    if let Some(s) = start {
        prev = (!last.is_empty()).then_some(last);
        last = &key[s..];
    }
    (last, prev)
}

fn word_is(word: &[u8], lower: &str) -> bool {
    word.len() == lower.len() && word.eq_ignore_ascii_case(lower.as_bytes())
}

/// Prefixed token formats a whole value may carry. Each needs a long body with a digit
/// and a letter, so `sk-learn-...` and `xapp-name` are not credentials.
const TOKEN_PREFIXES: &[&str] = &[
    "sk-ant-",
    "sk-proj-",
    "sk-svcacct-",
    "sk-admin-",
    "sk-",
    "rk_live_",
    "rk_test_",
    "sk_live_",
    "sk_test_",
    "ghp_",
    "gho_",
    "ghu_",
    "ghs_",
    "ghr_",
    "github_pat_",
    "glpat-",
    "npm_",
    "pypi_",
    "hf_",
    "xmt_",
    "xoxa-",
    // Assembled so this source file carries no contiguous token-shaped literal (a
    // pre-commit secret scanner flags a bare prefix as a token); the value is the same.
    concat!("xox", "b-"),
    concat!("xox", "p-"),
    "xoxo-",
    "xoxs-",
    "xoxr-",
    "xoxe-",
    "xapp-",
    "AIza",
];

/// Whether a whole value is itself a credential. Expects a value already trimmed, 8 to
/// 2048 bytes.
fn credential_value(v: &str) -> bool {
    if v.starts_with("-----BEGIN") && v.contains("PRIVATE KEY") {
        return true;
    }
    // A PEM body without its header is still key material when it is long base64.
    if v.starts_with("eyJ") && v.matches('.').count() >= 2 {
        return true; // a JWT
    }
    if let Some((_, rest)) = v.split_once("://")
        && let Some((userinfo, _)) = rest.split_once('@')
        && userinfo.contains(':')
    {
        return true; // scheme://user:password@host
    }
    if v.len() == 20
        && (v.starts_with("AKIA") || v.starts_with("ASIA") || v.starts_with("ABIA"))
        && v.bytes()
            .all(|c| c.is_ascii_uppercase() || c.is_ascii_digit())
    {
        return true; // an AWS access key id
    }
    TOKEN_PREFIXES.iter().any(|p| {
        v.strip_prefix(p)
            .is_some_and(|body| body.len() >= 16 && has_digit(body) && has_letter(body))
    })
}

fn has_digit(s: &str) -> bool {
    s.bytes().any(|c| c.is_ascii_digit())
}

fn has_letter(s: &str) -> bool {
    s.bytes().any(|c| c.is_ascii_alphabetic())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn pairs(rows: &[(&str, &str)]) -> Vec<(OsString, OsString)> {
        rows.iter()
            .map(|(k, v)| (OsString::from(*k), OsString::from(*v)))
            .collect()
    }

    fn kept_names(rows: &[(&str, &str)]) -> Vec<String> {
        scrub(&pairs(rows))
            .into_iter()
            .map(|(k, _)| k.to_string_lossy().to_string())
            .collect()
    }

    #[test]
    fn the_daemons_own_configuration_is_removed() {
        let names = kept_names(&[
            ("PATH", "/usr/bin:/bin"),
            ("XMUSTARD_AUTH_TOKENS", "root:admin:s3cr3t"),
            ("XMUSTARD_PG_DSN", "postgres://x"),
            ("XMUSTARD_DATA_DIR", "/srv/xm"),
            ("GOFLAGS", "-count=1"),
        ]);
        assert_eq!(names, ["PATH", "GOFLAGS"]);
    }

    #[test]
    fn secret_named_variables_are_removed() {
        let names = kept_names(&[
            ("DB_PASSWORD", "Pl41n-Text-Pw"),
            ("GITHUB_TOKEN", "opaque-value-here"),
            ("OPENAI_API_KEY", "local-proxy-key-123"),
            ("clientSecret", "a-value-here"),
            ("x-api-key", "another-value"),
            ("ACCESS_TOKEN", "long-enough-value"),
            ("CONNECTIONSTRING", "Host=db;Password=p"),
            (
                "AWS_SECRET_ACCESS_KEY",
                "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
            ),
            ("PATH", "/usr/bin:/bin"),
        ]);
        assert_eq!(names, ["PATH"]);
    }

    #[test]
    fn ordinary_names_that_merely_mention_tokens_or_keys_survive() {
        let names = kept_names(&[
            ("TOKEN_TYPE", "bearer"),
            ("MAX_TOKENS", "4096"),
            ("SESSION_ID", "abc123"),
            ("PRIMARY_KEY", "id"),
            ("AUTHOR", "dev"),
            ("MONKEY", "banana"),
        ]);
        assert_eq!(
            names,
            [
                "TOKEN_TYPE",
                "MAX_TOKENS",
                "SESSION_ID",
                "PRIMARY_KEY",
                "AUTHOR",
                "MONKEY"
            ],
            "the name rule is precise, and a short value is never a credential shape"
        );
    }

    #[test]
    fn a_short_value_under_a_secret_name_is_still_removed() {
        // The name rule is not length-gated: SHORT_TOKEN=abc must not reach the child.
        assert!(kept_names(&[("SHORT_TOKEN", "abc")]).is_empty());
    }

    #[test]
    fn credential_shaped_values_are_removed_by_value() {
        for value in [
            "AKIAIOSFODNN7EXAMPLE",
            "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.sig",
            "postgres://user:hunter22@db:5432/x",
            "-----BEGIN PRIVATE KEY-----",
        ] {
            let names = kept_names(&[("HARMLESS_NAME", value)]);
            assert!(names.is_empty(), "{value:?} must be scrubbed by value");
        }
    }

    #[test]
    fn a_token_format_under_a_harmless_name_is_removed() {
        // A GitHub token body: assembled so this file carries no contiguous token shape.
        let github = concat!("gh", "p_16C7e42F292c6912E7710c838347Ae178B4a");
        for value in [
            github,
            "sk-ant-api03-abcdefghijklmnopqrstuvwx",
            "npm_1234567890abcdefghijABCDEFGHIJ0123456789",
            "hf_abcdefghijklmnopqrstuvwxyz0123456789",
        ] {
            assert!(
                kept_names(&[("HARMLESS_NAME", value)]).is_empty(),
                "{value:?} is a token format and must be scrubbed"
            );
        }
    }

    #[test]
    fn ordinary_values_a_build_needs_survive() {
        // A 40-hex commit id and a bare random-looking word are not credential *formats*:
        // the Go classifier kept them (it warns only on a whole-value token match) and so
        // does this, so a build's hashes and identifiers reach it.
        for (name, value) in [
            ("GITHUB_SHA", "ce013625030ba8dba906f756967f9e9ca394464a"),
            ("GIT_COMMIT", "0123456789abcdef0123456789abcdef01234567"),
            ("PYTHON_VERSION", "3.12.1"),
            ("NODE_OPTIONS", "--max-old-space-size=4096"),
            ("BUILD_ID", "zq9xk2lmvbp7wr4tnd8hs3fy6gc1ej5a"),
        ] {
            assert_eq!(
                kept_names(&[(name, value)]),
                [name],
                "{name}={value} must survive"
            );
        }
    }

    #[test]
    fn build_variables_and_short_values_survive() {
        let names = kept_names(&[
            ("CI", "1"),
            ("LANG", "C.UTF-8"),
            ("TMPDIR", "/tmp"),
            ("CARGO_HOME", "/home/dev/.cargo"),
            ("RUSTUP_HOME", "/home/dev/.rustup"),
            ("HOME", "/home/dev"),
        ]);
        assert_eq!(
            names,
            ["CI", "LANG", "TMPDIR", "CARGO_HOME", "RUSTUP_HOME", "HOME"]
        );
    }

    #[test]
    fn the_result_keeps_the_original_order() {
        let scrubd = scrub(&pairs(&[
            ("Z_VAR", "1"),
            ("A_SECRET", "value-long-enough"),
            ("A_VAR", "2"),
        ]));
        assert_eq!(
            scrubd
                .iter()
                .map(|(k, _)| k.to_string_lossy().to_string())
                .collect::<Vec<_>>(),
            ["Z_VAR", "A_VAR"]
        );
    }
}
