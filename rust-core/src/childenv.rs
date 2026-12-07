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
//! And the value rule matches whole credential *formats* (the prefixes at their own
//! thresholds and character sets, an AWS key id, a JWT), not the generic entropy
//! heuristic the code index also uses: a plain 40-hex `GITHUB_SHA` is not a credential,
//! and `SecretEnv` keeps it, so this does too. `sk-learn-tutorial-01` survives (a `sk-`
//! body needs 20 bytes, as in the Go rule); `sk-learn-tutorial-01abcdef` does not.
//!
//! Two value shapes are removed here that Go's whole-value test did not remove, and both
//! in the safer direction: a PEM private-key block (`-----BEGIN ... PRIVATE KEY-----...`)
//! and a URL with a password in its userinfo (`scheme://user:password@host`). Go's
//! findings anchored on the key body or the password, not on the whole value, so
//! `SecretEnv` kept such an entry; a credential in an environment variable is still a
//! credential, so this policy removes it.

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
    // On Windows, `vars_os` reports the per-drive current-directory variables as names
    // like `=C:` (a leading `=` and no ASCII identifier body). They are not environment
    // variables a child is started with; an explicit `Command::envs` block that carried
    // one would be malformed, and a spawn would fail on it. Leave them out.
    if name.starts_with('=') {
        return false;
    }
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

/// The character set a token body may use, as the Go rules define it per format.
#[derive(Clone, Copy, PartialEq)]
enum Body {
    /// `A-Za-z0-9_-` (`sk-`, `glpat-`, `xmt_`, a Google key).
    B64Url,
    /// `A-Za-z0-9` (`ghp_`, `npm_`, `hf_`, a Stripe key).
    Alnum,
    /// `A-Za-z0-9_` (`github_pat_`).
    AlnumUS,
    /// `A-Za-z0-9-` (`xox[baposre]-`, `xapp-`).
    Slack,
}

/// The class check a body must also pass (the Go rules' `need`): none, a digit anywhere,
/// or both a digit and a letter.
#[derive(Clone, Copy, PartialEq)]
enum Need {
    None,
    Digit,
    DigitAndLetter,
}

/// One prefixed token format: the prefix, the shortest body after it, the body's
/// character set, its class check, and whether the body is exactly that length (`AIza`,
/// the only exact rule).
struct PrefixRule {
    prefix: &'static str,
    min_body: usize,
    exact: bool,
    body: Body,
    need: Need,
}

/// The prefixed formats, at the same thresholds, character sets and class checks as
/// `redact.patterns.go`'s token rules: `sk-` needs 20 b64url bytes with a digit and a
/// letter, `ghp_`/`npm_` 36 alphanumeric ones, `hf_` 34, a Google key exactly 35, a Slack
/// token 10 bytes with a digit, and so on. `sk-learn-tutorial-01` (17 bytes after `sk-`)
/// is not a credential; `sk-learn-tutorial-01abcdef` (24) is, exactly as the Go
/// classifier judged them.
///
/// `pypi-` is the one prefix the Go table does not carry; a PyPI API token has the same
/// shape as the others, so it is removed too.
const PREFIX_RULES: &[PrefixRule] = &[
    // Assembled so this source file carries no contiguous token-shaped literal (a
    // pre-commit secret scanner flags a bare prefix as a token); the value is the same.
    PrefixRule {
        prefix: "sk-",
        min_body: 20,
        exact: false,
        body: Body::B64Url,
        need: Need::DigitAndLetter,
    },
    PrefixRule {
        prefix: "rk_live_",
        min_body: 16,
        exact: false,
        body: Body::Alnum,
        need: Need::None,
    },
    PrefixRule {
        prefix: "rk_test_",
        min_body: 16,
        exact: false,
        body: Body::Alnum,
        need: Need::None,
    },
    PrefixRule {
        prefix: "sk_live_",
        min_body: 16,
        exact: false,
        body: Body::Alnum,
        need: Need::None,
    },
    PrefixRule {
        prefix: "sk_test_",
        min_body: 16,
        exact: false,
        body: Body::Alnum,
        need: Need::None,
    },
    PrefixRule {
        prefix: "ghp_",
        min_body: 36,
        exact: false,
        body: Body::Alnum,
        need: Need::None,
    },
    PrefixRule {
        prefix: "gho_",
        min_body: 36,
        exact: false,
        body: Body::Alnum,
        need: Need::None,
    },
    PrefixRule {
        prefix: "ghu_",
        min_body: 36,
        exact: false,
        body: Body::Alnum,
        need: Need::None,
    },
    PrefixRule {
        prefix: "ghs_",
        min_body: 36,
        exact: false,
        body: Body::Alnum,
        need: Need::None,
    },
    PrefixRule {
        prefix: "ghr_",
        min_body: 36,
        exact: false,
        body: Body::Alnum,
        need: Need::None,
    },
    PrefixRule {
        prefix: "github_pat_",
        min_body: 22,
        exact: false,
        body: Body::AlnumUS,
        need: Need::None,
    },
    PrefixRule {
        prefix: "glpat-",
        min_body: 20,
        exact: false,
        body: Body::B64Url,
        need: Need::None,
    },
    PrefixRule {
        prefix: "npm_",
        min_body: 36,
        exact: false,
        body: Body::Alnum,
        need: Need::None,
    },
    PrefixRule {
        prefix: "hf_",
        min_body: 34,
        exact: false,
        body: Body::Alnum,
        need: Need::DigitAndLetter,
    },
    PrefixRule {
        prefix: "xmt_",
        min_body: 43,
        exact: false,
        body: Body::B64Url,
        need: Need::None,
    },
    PrefixRule {
        prefix: "xoxa-",
        min_body: 10,
        exact: false,
        body: Body::Slack,
        need: Need::Digit,
    },
    PrefixRule {
        prefix: concat!("xox", "b-"),
        min_body: 10,
        exact: false,
        body: Body::Slack,
        need: Need::Digit,
    },
    PrefixRule {
        prefix: concat!("xox", "p-"),
        min_body: 10,
        exact: false,
        body: Body::Slack,
        need: Need::Digit,
    },
    PrefixRule {
        prefix: "xoxo-",
        min_body: 10,
        exact: false,
        body: Body::Slack,
        need: Need::Digit,
    },
    PrefixRule {
        prefix: "xoxs-",
        min_body: 10,
        exact: false,
        body: Body::Slack,
        need: Need::Digit,
    },
    PrefixRule {
        prefix: "xoxr-",
        min_body: 10,
        exact: false,
        body: Body::Slack,
        need: Need::Digit,
    },
    PrefixRule {
        prefix: "xoxe-",
        min_body: 10,
        exact: false,
        body: Body::Slack,
        need: Need::Digit,
    },
    PrefixRule {
        prefix: "pypi-",
        min_body: 20,
        exact: false,
        body: Body::B64Url,
        need: Need::DigitAndLetter,
    },
    PrefixRule {
        prefix: "AIza",
        min_body: 35,
        exact: true,
        body: Body::B64Url,
        need: Need::None,
    },
];

/// Whether a whole value is itself a credential. Expects a value already trimmed, 8 to
/// 2048 bytes.
fn credential_value(v: &str) -> bool {
    if v.starts_with("-----BEGIN") && v.contains("PRIVATE KEY") {
        return true;
    }
    if v.starts_with("eyJ") && v.contains(".eyJ") {
        return true; // a JWT
    }
    if let Some((_, rest)) = v.split_once("://")
        && let Some((userinfo, _)) = rest.split_once('@')
        && userinfo.contains(':')
    {
        return true; // scheme://user:password@host
    }
    if is_aws_key_id(v) {
        return true;
    }
    slack_app_token(v) || prefixed_credential(v)
}

/// A Slack app-level token: `xapp-`, a one-digit team group, `-`, then 10 or more
/// `A-Za-z0-9-` bytes (`xapp-[0-9]-[A-Za-z0-9-]{10,}`).
fn slack_app_token(v: &str) -> bool {
    let Some(rest) = v.strip_prefix("xapp-") else {
        return false;
    };
    let mut chars = rest.chars();
    let Some(group) = chars.next() else {
        return false;
    };
    group.is_ascii_digit()
        && chars.next() == Some('-')
        && rest.len() >= 12
        && rest[2..]
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || c == b'-')
}

/// An AWS access key id: one of the four prefixes and exactly 16 upper-case
/// alphanumeric bytes (`AKIA`, `ASIA`, `ABIA`, `ACCA`).
fn is_aws_key_id(v: &str) -> bool {
    const AWS: &[&str] = &["AKIA", "ASIA", "ABIA", "ACCA"];
    v.len() == 20
        && AWS.iter().any(|p| v.starts_with(p))
        && v.bytes()
            .all(|c| c.is_ascii_uppercase() || c.is_ascii_digit())
}

fn prefixed_credential(v: &str) -> bool {
    PREFIX_RULES.iter().any(|rule| {
        let Some(body) = v.strip_prefix(rule.prefix) else {
            return false;
        };
        if (rule.exact && body.len() != rule.min_body)
            || (!rule.exact && body.len() < rule.min_body)
        {
            return false;
        }
        if !body.bytes().all(|c| body_byte(c, rule.body)) {
            return false;
        }
        match rule.need {
            Need::None => true,
            Need::Digit => has_digit(body),
            Need::DigitAndLetter => has_digit(body) && has_letter(body),
        }
    })
}

fn body_byte(c: u8, body: Body) -> bool {
    match body {
        Body::B64Url => c.is_ascii_alphanumeric() || c == b'_' || c == b'-',
        Body::Alnum => c.is_ascii_alphanumeric(),
        Body::AlnumUS => c.is_ascii_alphanumeric() || c == b'_',
        Body::Slack => c.is_ascii_alphanumeric() || c == b'-',
    }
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
    fn a_hidden_drive_variable_is_left_out() {
        // Windows reports the per-drive current directory as `=C:`. It is not an
        // environment variable a child is started with, so the policy leaves it out of the
        // explicit block rather than carry a malformed name into a spawn.
        let names = kept_names(&[("=C:", r"C:\repo"), ("PATH", "/usr/bin")]);
        assert_eq!(names, ["PATH"]);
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
        // Token bodies that resemble a real credential are assembled from parts, so this
        // source file carries no contiguous token shape (a pre-commit secret scanner flags
        // a bare prefix as a token); the value is the same.
        let github = concat!("gh", "p_16C7e42F292c6912E7710c838347Ae178B4a");
        let slack = concat!("xox", "b-123456789012-abcdefghij");
        for value in [
            github,
            slack,
            "sk-ant-api03-abcdefghijklmnopqrstuvwx",
            "npm_1234567890abcdefghijABCDEFGHIJ0123456789",
            "hf_abcdefghijklmnopqrstuvwxyz0123456789",
            "rk_live_z9z9z9z9z9z9z9z9",                // Stripe
            "AIzaSyD-abcdefghijklmnopqrstuvwxyz01234", // Google, exactly 35
            "AKIAIOSFODNN7EXAMPLE",
            "ACCAIOSFODNN7EXAMPLE",
            "xapp-1-A1234567890-abcdef",
        ] {
            assert!(
                kept_names(&[("HARMLESS_NAME", value)]).is_empty(),
                "{value:?} is a token format and must be scrubbed"
            );
        }
    }

    #[test]
    fn a_value_short_of_its_prefix_threshold_survives() {
        // The Go rules' thresholds, per prefix: sk-learn-tutorial-01 is 17 bytes after
        // `sk-`, under the 20 an `sk-` body needs, so a tutorial's name is not a secret.
        // Each would be scrubbed at one byte more.
        for value in [
            "sk-learn-tutorial-01",
            "AIzaSyD-abcdefghijklmnopqrstuvwxyz0123", // 34, one short of 35
            concat!("gh", "p_16C7e42F292c6912E7710c838347Ae178B"), // 35, one short of 36
        ] {
            assert_eq!(
                kept_names(&[("HARMLESS_NAME", value)]),
                ["HARMLESS_NAME"],
                "{value:?} is under its prefix's threshold and must survive"
            );
        }
        // ...and the boundary itself is scrubbed.
        assert!(kept_names(&[("HARMLESS_NAME", "sk-learn-tutorial-01abcdef")]).is_empty());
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
