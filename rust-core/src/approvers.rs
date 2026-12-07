//! Verification of a human approver's bearer token against the data dir's token
//! store, so a goal approval is never a caller-asserted name (WS-N27).
//!
//! The Go layer owns token minting and the API's own authentication
//! (`api-go/internal/workspaceops/auth.go`); this is the second, independent check
//! the Rust core applies to every approval request, whatever surface it arrived on
//! (`xmustard-ops goal approve`, PATCH `…/status`, or the core CLI). Without it the
//! core CLI would be a second, unchecked way to turn a skip-only or timed-out goal
//! into `complete` with evidence reading "Human approval by <any name>".
//!
//! It reads the same `agent_tokens.json` and fails closed on anything it cannot
//! prove: a missing, unknown, expired or malformed token; a principal that is not
//! of kind human or lacks the human-approver role; a token outside the workspace
//! scope; or a presence-only token that was not typed at the terminal. Environment
//! tokens (`XMUSTARD_AUTH_TOKENS`) are agent principals by definition in the Go
//! layer (`newPrincipal` defaults kind to agent), so they can never satisfy this
//! check and are not read here.
//!
//! Like the Go layer, this is not an enforcement boundary by itself: the token
//! store is a file in the user's own data dir. What it removes is the path where a
//! plain string completes a goal with nobody's credential behind it.

use chrono::{DateTime, Utc};
use serde::Deserialize;
use sha2::{Digest, Sha256};
use std::fs;
use std::path::Path;

/// How the token reached the core. A presence-only token is accepted only from
/// `terminal`: one read from a file, the environment or an HTTP bearer header was
/// read from somewhere an agent process can also read.
pub const TOKEN_SOURCES: &[&str] = &["terminal", "file", "environment", "bearer"];

/// The authenticated identity behind an approval token.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AuthenticatedApprover {
    pub id: String,
    pub owner: String,
    /// `user_presence` for a presence-only token typed at the terminal, else
    /// `advisory` (the same two labels the Go layer records).
    pub assurance: &'static str,
}

#[derive(Debug, thiserror::Error)]
pub enum ApproverError {
    #[error("a goal approval needs the approver's bearer token")]
    MissingToken,
    #[error("the approval token source {0:?} is not terminal, file, environment or bearer")]
    BadSource(String),
    #[error("the approval token store could not be read: {0}")]
    Store(String),
    #[error("the approval token is unknown, revoked or expired")]
    UnknownToken,
    #[error("the approval token is not a human principal")]
    NotHuman,
    #[error("the approval token lacks the human-approver role")]
    MissingRole,
    #[error("the approval token is not scoped to workspace {0}")]
    OutOfScope(String),
    #[error(
        "a presence-only token is accepted only when typed at the terminal prompt, and this one was read from the {0}"
    )]
    PresenceOnlyFromElsewhere(String),
}

/// One record of the Go-owned `agent_tokens.json` store. Only the fields the
/// approval check needs are read; a record missing any of them is skipped (a
/// malformed digest can never match anyway).
#[derive(Debug, Deserialize)]
struct TokenRecord {
    #[serde(default)]
    id: String,
    #[serde(default)]
    role: String,
    #[serde(default)]
    token_sha256: String,
    #[serde(default)]
    expires_at: String,
    #[serde(default)]
    workspaces: Vec<String>,
    #[serde(default)]
    owner: String,
    #[serde(default)]
    kind: String,
    #[serde(default)]
    presence_only: bool,
}

/// Resolve `token`, read from `source`, to an authenticated human approver for
/// `workspace_id`. Every check fails closed.
pub fn authenticate_approver(
    data_dir: &Path,
    workspace_id: &str,
    token: &str,
    source: &str,
) -> Result<AuthenticatedApprover, ApproverError> {
    let source = source.trim().to_ascii_lowercase();
    if !TOKEN_SOURCES.contains(&source.as_str()) {
        return Err(ApproverError::BadSource(source));
    }
    let token = token.trim();
    if token.is_empty() {
        return Err(ApproverError::MissingToken);
    }
    let records = load_token_records(data_dir)?;
    let digest = hex_lower(&Sha256::digest(token.as_bytes()));
    let record = records
        .iter()
        .find(|r| r.token_sha256.trim().eq_ignore_ascii_case(&digest))
        .ok_or(ApproverError::UnknownToken)?;
    if token_expired(&record.expires_at) {
        return Err(ApproverError::UnknownToken);
    }
    if !record.kind.trim().eq_ignore_ascii_case("human") {
        return Err(ApproverError::NotHuman);
    }
    if !has_human_approver_role(&record.role) {
        return Err(ApproverError::MissingRole);
    }
    if !record.workspaces.is_empty()
        && !record
            .workspaces
            .iter()
            .any(|w| w.trim().eq_ignore_ascii_case(workspace_id))
    {
        return Err(ApproverError::OutOfScope(workspace_id.to_string()));
    }
    if record.presence_only && source != "terminal" {
        return Err(ApproverError::PresenceOnlyFromElsewhere(source));
    }
    let id = record.id.trim();
    if id.is_empty() {
        return Err(ApproverError::UnknownToken);
    }
    let owner = if record.owner.trim().is_empty() {
        id.to_string()
    } else {
        record.owner.trim().to_string()
    };
    Ok(AuthenticatedApprover {
        id: id.to_string(),
        owner,
        assurance: if record.presence_only {
            "user_presence"
        } else {
            "advisory"
        },
    })
}

fn load_token_records(data_dir: &Path) -> Result<Vec<TokenRecord>, ApproverError> {
    let path = data_dir.join("agent_tokens.json");
    match fs::read(&path) {
        Ok(bytes) => serde_json::from_slice::<Vec<TokenRecord>>(&bytes)
            .map_err(|err| ApproverError::Store(format!("{}: {err}", path.display()))),
        // No store means no file-backed principal at all: nothing can authenticate.
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => Ok(Vec::new()),
        Err(err) => Err(ApproverError::Store(format!("{}: {err}", path.display()))),
    }
}

/// Whether a role spec grants the human-approver role. A spec is one role or
/// several joined with `+`; admin holds every role (`auth_roles.go`). An unknown
/// part grants nothing, so a misspelled role never widens access.
pub fn has_human_approver_role(spec: &str) -> bool {
    spec.split('+').any(|part| {
        let part = part.trim().to_ascii_lowercase();
        part == "admin" || part == "human-approver"
    })
}

/// An RFC3339 instant is expired when it is in the past or unparseable (fail
/// closed, matching `tokenExpired` in the Go layer). An empty value never expires.
fn token_expired(expires_at: &str) -> bool {
    let expires_at = expires_at.trim();
    if expires_at.is_empty() {
        return false;
    }
    match DateTime::parse_from_rfc3339(expires_at) {
        Ok(at) => at.with_timezone(&Utc) <= Utc::now(),
        Err(_) => true,
    }
}

fn hex_lower(bytes: &[u8]) -> String {
    let mut out = String::with_capacity(bytes.len() * 2);
    for b in bytes {
        out.push_str(&format!("{b:02x}"));
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Write;
    use tempfile::TempDir;

    fn write_store(dir: &Path, records: &str) {
        let path = dir.join("agent_tokens.json");
        let mut f = fs::File::create(&path).unwrap();
        f.write_all(records.as_bytes()).unwrap();
    }

    fn digest(token: &str) -> String {
        hex_lower(&Sha256::digest(token.as_bytes()))
    }

    fn human_record(token: &str, extra: &str) -> String {
        format!(
            r#"[{{"id":"alice","role":"proposer+human-approver","token_sha256":"{}","owner":"alice","kind":"human"{extra}}}]"#,
            digest(token)
        )
    }

    #[test]
    fn an_authenticated_human_approver_resolves() {
        let dir = TempDir::new().unwrap();
        write_store(dir.path(), &human_record("xmt_secret_token_value", ""));
        let approver =
            authenticate_approver(dir.path(), "ws1", "xmt_secret_token_value", "bearer").unwrap();
        assert_eq!(approver.id, "alice");
        assert_eq!(approver.owner, "alice");
        assert_eq!(approver.assurance, "advisory");
    }

    #[test]
    fn every_unprovable_token_is_refused() {
        let dir = TempDir::new().unwrap();
        assert!(matches!(
            authenticate_approver(dir.path(), "ws1", "whatever", "bearer"),
            Err(ApproverError::UnknownToken)
        ));
        write_store(
            dir.path(),
            &format!(
                r#"[{{"id":"bot","role":"proposer+human-approver","token_sha256":"{}","kind":"agent"}}]"#,
                digest("xmt_secret_token_value")
            ),
        );
        // The role is right but the principal is an agent, not a human.
        assert!(matches!(
            authenticate_approver(dir.path(), "ws1", "xmt_secret_token_value", "bearer"),
            Err(ApproverError::NotHuman)
        ));
    }

    #[test]
    fn role_scope_and_presence_are_checked() {
        let dir = TempDir::new().unwrap();
        write_store(dir.path(), &human_record("xmt_secret_token_value", ""));
        assert!(matches!(
            authenticate_approver(dir.path(), "ws1", "", "bearer"),
            Err(ApproverError::MissingToken)
        ));
        assert!(matches!(
            authenticate_approver(dir.path(), "ws1", "xmt_secret_token_value", "clipboard"),
            Err(ApproverError::BadSource(_))
        ));
        write_store(
            dir.path(),
            &format!(
                r#"[{{"id":"alice","role":"proposer","token_sha256":"{}","kind":"human"}}]"#,
                digest("xmt_secret_token_value")
            ),
        );
        assert!(matches!(
            authenticate_approver(dir.path(), "ws1", "xmt_secret_token_value", "bearer"),
            Err(ApproverError::MissingRole)
        ));
        write_store(
            dir.path(),
            &format!(
                r#"[{{"id":"alice","role":"human-approver","token_sha256":"{}","kind":"human","workspaces":["ws2"]}}]"#,
                digest("xmt_secret_token_value")
            ),
        );
        assert!(matches!(
            authenticate_approver(dir.path(), "ws1", "xmt_secret_token_value", "bearer"),
            Err(ApproverError::OutOfScope(_))
        ));
        write_store(
            dir.path(),
            &format!(
                r#"[{{"id":"alice","role":"human-approver","token_sha256":"{}","kind":"human","presence_only":true}}]"#,
                digest("xmt_secret_token_value")
            ),
        );
        assert!(matches!(
            authenticate_approver(dir.path(), "ws1", "xmt_secret_token_value", "file"),
            Err(ApproverError::PresenceOnlyFromElsewhere(_))
        ));
        let typed =
            authenticate_approver(dir.path(), "ws1", "xmt_secret_token_value", "terminal").unwrap();
        assert_eq!(typed.assurance, "user_presence");
    }

    #[test]
    fn expired_and_malformed_expiry_fail_closed() {
        let dir = TempDir::new().unwrap();
        write_store(
            dir.path(),
            &human_record(
                "xmt_secret_token_value",
                r#","expires_at":"2000-01-01T00:00:00Z""#,
            ),
        );
        assert!(matches!(
            authenticate_approver(dir.path(), "ws1", "xmt_secret_token_value", "bearer"),
            Err(ApproverError::UnknownToken)
        ));
        write_store(
            dir.path(),
            &human_record("xmt_secret_token_value", r#","expires_at":"not-a-time""#),
        );
        assert!(matches!(
            authenticate_approver(dir.path(), "ws1", "xmt_secret_token_value", "bearer"),
            Err(ApproverError::UnknownToken)
        ));
    }

    #[test]
    fn admin_and_joined_specs_grant_the_role() {
        assert!(has_human_approver_role("admin"));
        assert!(has_human_approver_role("proposer+HUMAN-APPROVER"));
        assert!(!has_human_approver_role("proposer+verifier"));
        assert!(!has_human_approver_role(""));
    }
}
