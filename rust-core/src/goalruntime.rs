//! Goal runtime: a durable, evidence-gated objective layer for a workspace.
//!
//! This is the Rust owner of the `/goal` data contract described in
//! `docs/GOAL_RUNTIME.md`. It reads and writes the `goals.json`,
//! `goal_iterations/<goal_id>.json`, and `goals/<goal_id>.md` files; the Go
//! shell in `api-go/internal/workspaceops/goals.go` delegates to it through the
//! `xmustard-core goal` CLI and mirrors these serde structs as its wire types.
//!
//! Design guarantees:
//! * Memory safe: no `unsafe`, atomic file writes.
//! * Type safe: status is a closed enum, every operation returns `Result`.
//! * Anti-AI-slop guardrails: create/iterate refuse blocking slop, and
//!   completion is gated on *passing* verification evidence, or on an explicit
//!   human approver's recorded approval that leaves the goal `unverified` (skip
//!   is not approve; see [`slop`]). The approval basis is the goal's dedicated
//!   `approvals` field, never caller-supplied evidence, and a failed step blocks
//!   both completion and approval.

use chrono::{SecondsFormat, Utc};
use serde::{Deserialize, Serialize};
use sha1::{Digest, Sha1};
use std::collections::BTreeSet;
use std::fs;
use std::path::{Path, PathBuf};
use thiserror::Error;

/// Result alias for goal runtime operations.
pub type Result<T> = std::result::Result<T, GoalError>;

/// Errors surfaced by the goal runtime. Every variant carries enough context
/// to be actionable from a one-shot CLI invocation.
#[derive(Debug, Error)]
pub enum GoalError {
    #[error("io error at {path}: {source}")]
    Io {
        path: String,
        #[source]
        source: std::io::Error,
    },
    #[error("json error at {path}: {source}")]
    Json {
        path: String,
        #[source]
        source: serde_json::Error,
    },
    #[error("goal not found: {0}")]
    NotFound(String),
    #[error("validation failed: {0}")]
    Validation(String),
    /// Returned when a `complete` transition is refused by the completion gate
    /// or by the anti-slop guardrails. The message lists the blocking findings.
    #[error("completion blocked: {0}")]
    CompletionBlocked(String),
    /// Returned when create/iterate input trips a blocking anti-slop rule.
    #[error("slop guardrail blocked the operation: {0}")]
    SlopBlocked(String),
}

/// Closed set of goal lifecycle states. Serializes to the same lowercase
/// strings as the Go shell's `GoalStatus*` constants (`draft`, `active`, ...).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum GoalStatus {
    Draft,
    Active,
    Blocked,
    Complete,
    Archived,
}

impl GoalStatus {
    pub fn as_str(self) -> &'static str {
        match self {
            GoalStatus::Draft => "draft",
            GoalStatus::Active => "active",
            GoalStatus::Blocked => "blocked",
            GoalStatus::Complete => "complete",
            GoalStatus::Archived => "archived",
        }
    }

    /// Parse a status string: trimmed and lowercased.
    pub fn parse(value: &str) -> Result<Self> {
        match value.trim().to_ascii_lowercase().as_str() {
            "draft" => Ok(GoalStatus::Draft),
            "active" => Ok(GoalStatus::Active),
            "blocked" => Ok(GoalStatus::Blocked),
            "complete" => Ok(GoalStatus::Complete),
            "archived" => Ok(GoalStatus::Archived),
            other => Err(GoalError::Validation(format!(
                "invalid goal status {other:?}"
            ))),
        }
    }
}

/// A single piece of evidence attached to a goal or iteration. Field tags match
/// the Go `GoalEvidence` struct so the JSON round-trips both ways.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct GoalEvidence {
    pub kind: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub label: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub command: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub outcome: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub path: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub url: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub notes: String,
    /// Always serialized; tolerated as absent on incoming request evidence
    /// because the runtime stamps it in `normalize_evidence`.
    #[serde(default)]
    pub created_at: String,
}

/// One verification step's closed verdict (WS-N27). Only `Pass` is a
/// promotion/approval basis; `Fail` is decisive and blocks; `Unverified`
/// (skipped, timed out, missing or unknown) never counts as a pass.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum VerificationVerdict {
    Pass,
    Fail,
    Unverified,
    /// The evidence is not verification evidence at all.
    None,
}

impl VerificationVerdict {
    pub fn as_str(self) -> &'static str {
        match self {
            VerificationVerdict::Pass => "pass",
            VerificationVerdict::Fail => "fail",
            VerificationVerdict::Unverified => "unverified",
            VerificationVerdict::None => "none",
        }
    }
}

/// Outcomes that count as a passing verification step.
const PASS_OUTCOMES: &[&str] = &[
    "pass",
    "passed",
    "success",
    "succeeded",
    "ok",
    "green",
    "clean",
];
/// Outcomes that count as a decisive failure. A failure cannot be overridden.
const FAIL_OUTCOMES: &[&str] = &[
    "fail", "failed", "failure", "error", "errored", "broken", "nonzero", "red",
];

impl GoalEvidence {
    /// Classify this evidence for the completion gate. Verification evidence is
    /// an explicit verification kind (test, build, lint, verification) or a
    /// command paired with a pass-like outcome; its verdict then comes from the
    /// outcome. A skip/timeout/missing outcome is `Unverified`, never a pass.
    pub fn verification_verdict(&self) -> VerificationVerdict {
        let kind = self.kind.trim().to_ascii_lowercase();
        // A recorded skip is explicitly not a verification and never counts.
        if kind == GOAL_SKIP_KIND || kind == GOAL_AUDIT_KIND || kind == GOAL_APPROVAL_KIND {
            // Skip, gate-audit and approval records are bookkeeping, not steps.
            return VerificationVerdict::None;
        }
        let outcome = self.outcome.trim().to_ascii_lowercase();
        let is_verification_kind =
            matches!(kind.as_str(), "verification" | "test" | "build" | "lint");
        let is_passing_command =
            !self.command.trim().is_empty() && PASS_OUTCOMES.contains(&outcome.as_str());
        if !is_verification_kind && !is_passing_command {
            // A non-verification item with a failure outcome still records a
            // failure so a reported broken step is never silently ignored.
            if !self.command.trim().is_empty() && FAIL_OUTCOMES.contains(&outcome.as_str()) {
                return VerificationVerdict::Fail;
            }
            return VerificationVerdict::None;
        }
        if PASS_OUTCOMES.contains(&outcome.as_str()) {
            VerificationVerdict::Pass
        } else if FAIL_OUTCOMES.contains(&outcome.as_str()) {
            VerificationVerdict::Fail
        } else {
            // Empty, "skip", "skipped", "timeout", "timed_out", "unknown", ...
            VerificationVerdict::Unverified
        }
    }

    /// True when this evidence asserts something about verification, whatever
    /// its verdict. Presence alone is never a pass; see
    /// [`GoalEvidence::verification_verdict`].
    pub fn is_verification(&self) -> bool {
        self.verification_verdict() != VerificationVerdict::None
    }

    /// The stable key a step's latest verdict is kept under: its command when it
    /// names one, else its kind and label, so a later passing attempt replaces an
    /// earlier failed one instead of tainting the goal forever.
    fn verification_key(&self) -> String {
        let command = self.command.trim().to_ascii_lowercase();
        if !command.is_empty() {
            return command;
        }
        format!(
            "{}:{}",
            self.kind.trim().to_ascii_lowercase(),
            self.label.trim().to_ascii_lowercase()
        )
    }
}

/// A human approver's decision that a goal may complete while verification is
/// unverified (WS-N27). Skip is not approve: only this record, written through the
/// authenticated human-approval path, lets a skipped/unverified goal promote.
/// `approve_goal` authenticates the caller's bearer token itself
/// ([`crate::approvers`]), so the fields below are derived from the token store,
/// never asserted by the request body. `authenticated` records that; the gate
/// counts only authenticated approvals, so a record written before authentication
/// existed (or a hand-edited one) never completes a goal.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct GoalApproval {
    #[serde(default)]
    pub approver: String,
    #[serde(default)]
    pub owner: String,
    /// `user_presence` for a token typed at the terminal, else `advisory`.
    #[serde(default)]
    pub assurance: String,
    #[serde(default)]
    pub note: String,
    #[serde(default)]
    pub at: String,
    /// True only for an approval `approve_goal` recorded after authenticating the
    /// approver's bearer token. Legacy or hand-written records default to false and
    /// are not an approval basis.
    #[serde(default)]
    pub authenticated: bool,
}

/// Evidence kind of a recorded human approval.
pub const GOAL_APPROVAL_KIND: &str = "goal-approval";
/// Evidence kind of a completion-gate audit record kept in the goal itself.
pub const GOAL_AUDIT_KIND: &str = "goal-audit";
/// Evidence kind of an operator's recorded verification skip.
pub const GOAL_SKIP_KIND: &str = "verification-skip";

/// Evidence kinds the runtime owns as bookkeeping. A caller may not supply one as
/// its own iteration evidence: `update_status` treats these kinds as gate
/// records, so accepting a caller-written one would let a proposer forge a skip
/// or an approval (WS-N27). They are written only by the runtime's own paths.
pub fn reserved_evidence_kind(kind: &str) -> bool {
    let kind = kind.trim();
    kind.eq_ignore_ascii_case(GOAL_APPROVAL_KIND)
        || kind.eq_ignore_ascii_case(GOAL_AUDIT_KIND)
        || kind.eq_ignore_ascii_case(GOAL_SKIP_KIND)
}

/// What a goal's evidence proves about verification: the latest verdict per
/// verification step, and whether a human approver recorded a decision.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VerificationSummary {
    pub passed: usize,
    pub failed: usize,
    pub unverified: usize,
    /// A human approver's approval is recorded in the goal's `approvals`, the
    /// only field an approval writes. Evidence is never read back as an
    /// approval basis: a proposer can append evidence, not an approval (WS-N27).
    pub has_human_approval: bool,
}

impl Default for VerificationSummary {
    fn default() -> Self {
        VerificationSummary {
            passed: 0,
            failed: 0,
            unverified: 0,
            has_human_approval: false,
        }
    }
}

impl VerificationSummary {
    /// The closed label the record stores, derived from the same fold the gate
    /// uses: `fail` when any step failed, else `unverified` when a step is
    /// unverified or nothing passed, else `pass`. Never the newest step alone, so
    /// the stored label cannot contradict the gate.
    pub fn label(&self) -> VerificationVerdict {
        if self.failed > 0 {
            VerificationVerdict::Fail
        } else if self.unverified > 0 || self.passed == 0 {
            VerificationVerdict::Unverified
        } else {
            VerificationVerdict::Pass
        }
    }
}

/// Fold every recorded step into one summary. A later step with the same key
/// (its command, or its kind and label) replaces an earlier verdict, so a rerun
/// that passes clears an earlier failure; a skip or timeout stays unverified and
/// never counts as a pass. The human-approval flag comes only from the goal's
/// dedicated `approvals` field, never from evidence.
pub fn summarize_verification(
    goal: &GoalRecord,
    iteration_evidence: &[&GoalEvidence],
) -> VerificationSummary {
    let mut steps: Vec<(String, VerificationVerdict)> = Vec::new();
    let mut summary = VerificationSummary {
        // Only an authenticated approval counts. A record that predates the token
        // check (or a hand-edited goals.json) carries `authenticated: false` and is
        // not an approval basis, so a caller-asserted name can never complete a
        // goal (WS-N27).
        has_human_approval: goal.approvals.iter().any(|approval| approval.authenticated),
        ..VerificationSummary::default()
    };
    let mut push = |evidence: &GoalEvidence| {
        let verdict = evidence.verification_verdict();
        if verdict == VerificationVerdict::None {
            return;
        }
        let key = evidence.verification_key();
        if let Some(slot) = steps.iter_mut().find(|(existing, _)| *existing == key) {
            slot.1 = verdict;
        } else {
            steps.push((key, verdict));
        }
    };
    for evidence in &goal.evidence {
        push(evidence);
    }
    for evidence in iteration_evidence {
        push(evidence);
    }
    for (_, verdict) in &steps {
        match verdict {
            VerificationVerdict::Pass => summary.passed += 1,
            VerificationVerdict::Fail => summary.failed += 1,
            VerificationVerdict::Unverified => summary.unverified += 1,
            VerificationVerdict::None => {}
        }
    }
    summary
}

/// The verification label a goal should be read by: the stored
/// `verification_status` when it has one, else the pass/fail/unverified fold over
/// its recorded evidence. Every goal written before WS-N27 has an empty field, and
/// a reader must not read that as "unverified" over evidence that proves a pass
/// (WS-N27 review, round 4).
pub fn effective_verification_label(
    goal: &GoalRecord,
    iteration_evidence: &[&GoalEvidence],
) -> &'static str {
    let stored = goal.verification_status.trim();
    match stored {
        "pass" => VerificationVerdict::Pass.as_str(),
        "fail" => VerificationVerdict::Fail.as_str(),
        "unverified" => VerificationVerdict::Unverified.as_str(),
        _ => summarize_verification(goal, iteration_evidence)
            .label()
            .as_str(),
    }
}

/// A complete goal is ambiguous when neither a passing step nor an authenticated
/// approval explains its completion: it predates the skip-is-not-approve gate and
/// is reported for review rather than described as approved (WS-N27).
pub fn is_legacy_completion(goal: &GoalRecord, iteration_evidence: &[&GoalEvidence]) -> bool {
    if goal.status != GoalStatus::Complete {
        return false;
    }
    let has_approval = goal.approvals.iter().any(|approval| approval.authenticated);
    !has_approval
        && effective_verification_label(goal, iteration_evidence)
            != VerificationVerdict::Pass.as_str()
}

/// One recorded worker turn against a goal.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct GoalIterationRecord {
    pub iteration_id: String,
    pub goal_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub role: String,
    /// The principal that appended the iteration, set by the delivery shim from
    /// the authenticated caller. A human approver distinct from every author is
    /// required to complete a skipped goal (WS-N27).
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub author: String,
    /// The owner of the principal above, also stamped by the delivery shim. One
    /// person can hold several tokens, so self-approval compares owners as well as
    /// ids (WS-N27).
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub author_owner: String,
    pub summary: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub outcome: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub runtime: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub model: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub files_touched: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub evidence: Vec<GoalEvidence>,
    pub created_at: String,
}

/// The durable goal record.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct GoalRecord {
    pub goal_id: String,
    pub workspace_id: String,
    pub title: String,
    pub objective: String,
    /// The principal that created the goal, stamped by the delivery shim. A human
    /// approver must be a different principal (WS-N27).
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub created_by: String,
    /// The owner of the principal above, also stamped by the delivery shim. One
    /// person can hold several tokens, so self-approval compares owners as well as
    /// ids (WS-N27).
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub created_by_owner: String,
    pub status: GoalStatus,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub acceptance_criteria: Vec<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub current_tranche: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub allowed_surface: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub verification_commands: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub verification_profile_ids: Vec<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub runtime_preference: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub preferred_model: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub resumption_notes: String,
    /// The latest verification verdict over the goal's evidence: `pass`, `fail`
    /// or `unverified`, recomputed on every write. A skipped or timed-out step is
    /// `unverified` and never promotes the goal (WS-N27).
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub verification_status: String,
    /// Human approvers' decisions, written only by `approve_goal` (WS-N27). The
    /// completion gate and the unverified approval path read this field, never
    /// evidence, so a proposer that submits evidence cannot manufacture an
    /// approval. A `goal-approval` evidence item mirrors it for display.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub approvals: Vec<GoalApproval>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub evidence: Vec<GoalEvidence>,
    pub created_at: String,
    pub updated_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub completed_at: Option<String>,
    /// Set on the record `update_status` returns when a `complete` was refused by
    /// the completion gate. It is never persisted, so a stored goal carries no such
    /// field: it is the response's way of telling a client the requested status did
    /// not take effect (WS-N27, additive and optional).
    #[serde(default, skip_serializing_if = "is_false")]
    pub withheld: bool,
}

fn is_false(value: &bool) -> bool {
    !*value
}

/// Input for creating a goal. Free of identity/time fields; the runtime owns
/// those so they cannot be forged by a worker.
#[derive(Debug, Clone, Default, Deserialize)]
pub struct GoalCreateRequest {
    #[serde(default)]
    pub title: String,
    #[serde(default)]
    pub objective: String,
    /// The authenticated caller's principal id, stamped by the delivery shim.
    #[serde(default)]
    pub created_by: String,
    /// The owner of the principal above, stamped by the delivery shim (WS-N27).
    #[serde(default)]
    pub created_by_owner: String,
    #[serde(default)]
    pub acceptance_criteria: Vec<String>,
    #[serde(default)]
    pub current_tranche: String,
    #[serde(default)]
    pub allowed_surface: Vec<String>,
    #[serde(default)]
    pub verification_commands: Vec<String>,
    #[serde(default)]
    pub verification_profile_ids: Vec<String>,
    #[serde(default)]
    pub runtime_preference: String,
    #[serde(default)]
    pub preferred_model: String,
    #[serde(default)]
    pub resumption_notes: String,
}

/// Input for appending an iteration.
#[derive(Debug, Clone, Default, Deserialize)]
pub struct GoalIterationAppendRequest {
    #[serde(default)]
    pub role: String,
    /// The authenticated caller's principal id, stamped by the delivery shim (not
    /// caller-asserted free text). It records who wrote the iteration so a human
    /// approver who is also an author cannot approve it (WS-N27).
    #[serde(default)]
    pub author: String,
    /// The owner of the principal above, stamped by the delivery shim, so a human
    /// approver who shares the author's owner cannot approve (WS-N27).
    #[serde(default)]
    pub author_owner: String,
    #[serde(default)]
    pub summary: String,
    #[serde(default)]
    pub outcome: String,
    #[serde(default)]
    pub runtime: String,
    #[serde(default)]
    pub model: String,
    #[serde(default)]
    pub files_touched: Vec<String>,
    #[serde(default)]
    pub evidence: Vec<GoalEvidence>,
}

// ---------------------------------------------------------------------------
// Anti-AI-slop guardrails
// ---------------------------------------------------------------------------

/// Anti-slop linter: deterministic checks that refuse empty, punctuation-only,
/// or refusal-style goal/iteration content and warn on placeholder or
/// unverifiable content. This is the guardrail layer that keeps
/// generated output honest before it becomes durable evidence.
pub mod slop {
    use super::{GoalEvidence, GoalIterationAppendRequest, GoalRecord, GoalStatus};
    use serde::Serialize;

    #[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
    #[serde(rename_all = "lowercase")]
    pub enum SlopSeverity {
        /// Recorded for transparency; does not block.
        Info,
        /// Allowed but surfaced loudly; the content is suspicious.
        Warning,
        /// Refused: the operation must not persist this content.
        Blocking,
    }

    #[derive(Debug, Clone, PartialEq, Eq, Serialize)]
    pub struct SlopFinding {
        pub code: &'static str,
        pub severity: SlopSeverity,
        pub field: String,
        pub message: String,
    }

    #[derive(Debug, Clone, PartialEq, Eq, Serialize)]
    pub struct SlopReport {
        pub ok: bool,
        pub blocking: usize,
        pub warnings: usize,
        pub findings: Vec<SlopFinding>,
    }

    impl SlopReport {
        fn from_findings(findings: Vec<SlopFinding>) -> Self {
            let blocking = findings
                .iter()
                .filter(|f| f.severity == SlopSeverity::Blocking)
                .count();
            let warnings = findings
                .iter()
                .filter(|f| f.severity == SlopSeverity::Warning)
                .count();
            SlopReport {
                ok: blocking == 0,
                blocking,
                warnings,
                findings,
            }
        }

        /// One-line summary of blocking findings, for error messages.
        pub fn blocking_summary(&self) -> String {
            self.findings
                .iter()
                .filter(|f| f.severity == SlopSeverity::Blocking)
                .map(|f| format!("[{}] {}", f.code, f.message))
                .collect::<Vec<_>>()
                .join("; ")
        }
    }

    /// Markers that a worker bailed instead of doing the work. Recording these
    /// as a real iteration/objective would launder a non-result into evidence.
    const REFUSAL_MARKERS: &[&str] = &[
        "as an ai",
        "as a language model",
        "i cannot",
        "i can not",
        "i can't",
        "i am unable",
        "i'm unable",
        "i am sorry",
        "i'm sorry",
        "unable to assist",
        "cannot assist with",
    ];

    /// Markers of placeholder / unfinished output. Allowed, but flagged so the
    /// controller never mistakes filler for finished work.
    const PLACEHOLDER_MARKERS: &[&str] = &[
        "lorem ipsum",
        "placeholder",
        "tbd",
        "to be determined",
        "todo",
        "fixme",
        "your code here",
        "insert code here",
        "<insert",
        "rest of the code",
        "remaining code here",
        "code goes here",
        "implement this",
        "and so on",
        "...etc",
        "etc etc",
    ];

    const MIN_SUMMARY_CHARS: usize = 12;

    fn contains_marker(haystack: &str, markers: &[&'static str]) -> Option<&'static str> {
        let lower = haystack.to_ascii_lowercase();
        markers.iter().copied().find(|m| lower.contains(*m))
    }

    /// Lint a required free-text field (objective, summary). `required` makes an
    /// empty value a blocking finding.
    fn lint_text(field: &str, value: &str, required: bool, findings: &mut Vec<SlopFinding>) {
        let trimmed = value.trim();
        if trimmed.is_empty() {
            if required {
                findings.push(SlopFinding {
                    code: "empty-required",
                    severity: SlopSeverity::Blocking,
                    field: field.to_string(),
                    message: format!("{field} is required but empty or whitespace"),
                });
            }
            return;
        }
        // Content that is only punctuation/ellipsis is non-information.
        if trimmed.chars().all(|c| !c.is_alphanumeric()) {
            findings.push(SlopFinding {
                code: "no-information",
                severity: SlopSeverity::Blocking,
                field: field.to_string(),
                message: format!("{field} contains no alphanumeric content"),
            });
            return;
        }
        if let Some(marker) = contains_marker(trimmed, REFUSAL_MARKERS) {
            findings.push(SlopFinding {
                code: "refusal-marker",
                severity: SlopSeverity::Blocking,
                field: field.to_string(),
                message: format!("{field} reads as a refusal/non-result ({marker:?})"),
            });
        }
        if let Some(marker) = contains_marker(trimmed, PLACEHOLDER_MARKERS) {
            findings.push(SlopFinding {
                code: "placeholder-marker",
                severity: SlopSeverity::Warning,
                field: field.to_string(),
                message: format!("{field} contains placeholder text ({marker:?})"),
            });
        }
    }

    /// Lint a single evidence item: warn on a success claim that nothing can
    /// verify.
    pub fn lint_evidence(field: &str, evidence: &GoalEvidence) -> Vec<SlopFinding> {
        let mut findings = Vec::new();
        let outcome = evidence.outcome.trim().to_ascii_lowercase();
        let claims_success = matches!(
            outcome.as_str(),
            "pass" | "passed" | "success" | "ok" | "green"
        );
        let has_anchor = !evidence.command.trim().is_empty()
            || !evidence.path.trim().is_empty()
            || !evidence.url.trim().is_empty();
        if claims_success && !has_anchor {
            findings.push(SlopFinding {
                code: "unverifiable-success",
                severity: SlopSeverity::Warning,
                field: field.to_string(),
                message:
                    "evidence claims success but carries no command, path, or url to verify it"
                        .to_string(),
            });
        }
        if evidence.kind.trim().is_empty() {
            findings.push(SlopFinding {
                code: "evidence-untyped",
                severity: SlopSeverity::Info,
                field: field.to_string(),
                message: "evidence has no kind; defaulting to note".to_string(),
            });
        }
        findings
    }

    /// Lint the input to `create_goal`.
    pub fn lint_create(title: &str, objective: &str, acceptance: &[String]) -> SlopReport {
        let mut findings = Vec::new();
        lint_text("title", title, true, &mut findings);
        lint_text("objective", objective, true, &mut findings);
        if objective.trim().len() < MIN_SUMMARY_CHARS && !objective.trim().is_empty() {
            findings.push(SlopFinding {
                code: "objective-too-thin",
                severity: SlopSeverity::Warning,
                field: "objective".to_string(),
                message: format!("objective is under {MIN_SUMMARY_CHARS} characters"),
            });
        }
        for (idx, item) in acceptance.iter().enumerate() {
            lint_text(
                &format!("acceptance_criteria[{idx}]"),
                item,
                false,
                &mut findings,
            );
        }
        SlopReport::from_findings(findings)
    }

    /// Lint the input to `append_iteration`. `objective` is passed so we can
    /// catch the lazy pattern of echoing the objective back as a "summary".
    pub fn lint_iteration(req: &GoalIterationAppendRequest, objective: &str) -> SlopReport {
        let mut findings = Vec::new();
        lint_text("summary", &req.summary, true, &mut findings);
        let summary = req.summary.trim();
        if !summary.is_empty() && summary.chars().count() < MIN_SUMMARY_CHARS {
            findings.push(SlopFinding {
                code: "summary-too-thin",
                severity: SlopSeverity::Warning,
                field: "summary".to_string(),
                message: format!("summary is under {MIN_SUMMARY_CHARS} characters of substance"),
            });
        }
        if !summary.is_empty() && summary.eq_ignore_ascii_case(objective.trim()) {
            findings.push(SlopFinding {
                code: "summary-echoes-objective",
                severity: SlopSeverity::Warning,
                field: "summary".to_string(),
                message: "summary just restates the objective; no progress is described"
                    .to_string(),
            });
        }
        for (idx, ev) in req.evidence.iter().enumerate() {
            findings.extend(lint_evidence(&format!("evidence[{idx}]"), ev));
        }
        SlopReport::from_findings(findings)
    }

    /// The completion gate, expressed as a lint so the reasons are inspectable.
    /// Marking complete requires a *passing* verification step across the goal
    /// record and its iterations. A skip reason alone does not complete the goal:
    /// it leaves the goal `unverified` pending a human approver (skip is not
    /// approve, WS-N27). A failed or timed-out step blocks outright.
    pub fn lint_completion(
        goal: &GoalRecord,
        iteration_evidence: &[&GoalEvidence],
        skip_reason: &str,
    ) -> SlopReport {
        let mut findings = Vec::new();
        if goal.status == GoalStatus::Complete {
            // Already complete; nothing to gate.
            return SlopReport::from_findings(findings);
        }
        let summary = super::summarize_verification(goal, iteration_evidence);
        if summary.failed > 0 {
            findings.push(SlopFinding {
                code: "complete-with-failed-verification",
                severity: SlopSeverity::Blocking,
                field: "status".to_string(),
                message: "cannot complete: a verification step failed; fix it and re-run"
                    .to_string(),
            });
        } else if summary.passed == 0 || summary.unverified > 0 {
            // No decisive pass, or a step that timed out/skipped alongside it. A
            // skip reason is only ever audited: it never completes the goal, and
            // only a recorded human approval can promote the goal from unverified.
            if skip_reason.trim().is_empty() && !summary.has_human_approval {
                findings.push(SlopFinding {
                    code: "complete-without-evidence",
                    severity: SlopSeverity::Blocking,
                    field: "status".to_string(),
                    message: "cannot complete without a decisive passing verification step or a recorded human approval; a skip reason is audited but leaves the goal blocked and unverified"
                        .to_string(),
                });
            }
        }
        SlopReport::from_findings(findings)
    }
}

// ---------------------------------------------------------------------------
// Time + identity helpers
// ---------------------------------------------------------------------------

fn now_utc() -> String {
    Utc::now().to_rfc3339_opts(SecondsFormat::Nanos, true)
}

/// Strip separators from a timestamp and keep the leading 15 chars.
fn compact_timestamp(value: &str) -> String {
    let stripped: String = value
        .chars()
        .filter(|c| !matches!(c, '-' | ':' | '.' | 'Z'))
        .collect();
    stripped.chars().take(15).collect()
}

/// Closely follows Go's `slugProfileID` rules: lowercase, non-alnum runs to `-`,
/// trimmed. Falls back to a stable sha1-derived `goal-<hex8>` id (Go uses a
/// `profile-` prefix) for non-sluggable titles. Not byte-identical: Go's
/// `strings.ToLower` folds Unicode, this folds ASCII only, so a character Go
/// lowercases into `[a-z0-9]` (U+212A KELVIN SIGN to `k`) is a dash here.
fn slug_id(value: &str) -> String {
    let lower = value.trim().to_ascii_lowercase();
    let mut slug = String::with_capacity(lower.len());
    let mut prev_dash = false;
    for ch in lower.chars() {
        if ch.is_ascii_alphanumeric() {
            slug.push(ch);
            prev_dash = false;
        } else if !prev_dash {
            slug.push('-');
            prev_dash = true;
        }
    }
    let slug = slug.trim_matches('-').to_string();
    if !slug.is_empty() {
        return slug;
    }
    let mut hasher = Sha1::new();
    hasher.update(value.as_bytes());
    let digest = hasher.finalize();
    let hex: String = digest.iter().map(|b| format!("{b:02x}")).collect();
    format!("goal-{}", &hex[..8])
}

fn unique_goal_id(existing: &[GoalRecord], title: &str, now: &str) -> String {
    let base = {
        let candidate = slug_id(title);
        if candidate.is_empty() {
            "goal".to_string()
        } else {
            candidate
        }
    };
    let seen: BTreeSet<&str> = existing.iter().map(|g| g.goal_id.as_str()).collect();
    if !seen.contains(base.as_str()) {
        return base;
    }
    let suffix = compact_timestamp(now);
    let with_suffix = format!("{base}-{suffix}");
    if !seen.contains(with_suffix.as_str()) {
        return with_suffix;
    }
    for i in 2.. {
        let candidate = format!("{base}-{suffix}-{i}");
        if !seen.contains(candidate.as_str()) {
            return candidate;
        }
    }
    unreachable!("an unbounded counter always finds a free id")
}

fn clean_string_slice(values: &[String]) -> Vec<String> {
    let mut out = Vec::new();
    let mut seen = BTreeSet::new();
    for value in values {
        let trimmed = value.trim();
        if trimmed.is_empty() {
            continue;
        }
        if seen.insert(trimmed.to_string()) {
            out.push(trimmed.to_string());
        }
    }
    out
}

fn normalize_runtime(runtime: &str) -> String {
    match runtime.trim().to_ascii_lowercase().as_str() {
        value @ ("codex" | "opencode" | "manual") => value.to_string(),
        _ => "manual".to_string(),
    }
}

fn fallback<'a>(value: &'a str, default: &'a str) -> &'a str {
    if value.trim().is_empty() {
        default
    } else {
        value
    }
}

// ---------------------------------------------------------------------------
// Store paths + atomic JSON IO
// ---------------------------------------------------------------------------

fn workspace_dir(data_dir: &Path, workspace_id: &str) -> PathBuf {
    data_dir.join("workspaces").join(workspace_id)
}

fn goals_path(data_dir: &Path, workspace_id: &str) -> PathBuf {
    workspace_dir(data_dir, workspace_id).join("goals.json")
}

fn goal_iterations_path(data_dir: &Path, workspace_id: &str, goal_id: &str) -> PathBuf {
    workspace_dir(data_dir, workspace_id)
        .join("goal_iterations")
        .join(format!("{goal_id}.json"))
}

fn goal_ledger_path(data_dir: &Path, workspace_id: &str, goal_id: &str) -> PathBuf {
    workspace_dir(data_dir, workspace_id)
        .join("goals")
        .join(format!("{goal_id}.md"))
}

fn io_err(path: &Path, source: std::io::Error) -> GoalError {
    GoalError::Io {
        path: path.display().to_string(),
        source,
    }
}

fn read_json<T: for<'de> Deserialize<'de> + Default>(path: &Path) -> Result<T> {
    match fs::read(path) {
        Ok(bytes) => serde_json::from_slice(&bytes).map_err(|source| GoalError::Json {
            path: path.display().to_string(),
            source,
        }),
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => Ok(T::default()),
        Err(err) => Err(io_err(path, err)),
    }
}

/// Write JSON atomically: serialize, write a sibling temp file, fsync, rename.
/// A crash mid-write leaves the previous file intact rather than a truncated one.
fn write_json<T: Serialize>(path: &Path, payload: &T) -> Result<()> {
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent).map_err(|e| io_err(parent, e))?;
    }
    let body = serde_json::to_vec_pretty(payload).map_err(|source| GoalError::Json {
        path: path.display().to_string(),
        source,
    })?;
    write_bytes_atomic(path, &body)
}

fn write_bytes_atomic(path: &Path, body: &[u8]) -> Result<()> {
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent).map_err(|e| io_err(parent, e))?;
    }
    let tmp = path.with_file_name(format!(
        "{}.tmp.{}",
        path.file_name()
            .map(|n| n.to_string_lossy().into_owned())
            .unwrap_or_else(|| "goal".to_string()),
        std::process::id()
    ));
    {
        use std::io::Write;
        let mut file = fs::File::create(&tmp).map_err(|e| io_err(&tmp, e))?;
        file.write_all(body).map_err(|e| io_err(&tmp, e))?;
        file.sync_all().map_err(|e| io_err(&tmp, e))?;
    }
    fs::rename(&tmp, path).map_err(|e| io_err(path, e))
}

// ---------------------------------------------------------------------------
// Operations
// ---------------------------------------------------------------------------

fn load_goals(data_dir: &Path, workspace_id: &str) -> Result<Vec<GoalRecord>> {
    read_json(&goals_path(data_dir, workspace_id))
}

fn save_goals(data_dir: &Path, workspace_id: &str, goals: &[GoalRecord]) -> Result<()> {
    write_json(&goals_path(data_dir, workspace_id), &goals)
}

fn load_iterations(
    data_dir: &Path,
    workspace_id: &str,
    goal_id: &str,
) -> Result<Vec<GoalIterationRecord>> {
    read_json(&goal_iterations_path(data_dir, workspace_id, goal_id))
}

fn save_iterations(
    data_dir: &Path,
    workspace_id: &str,
    goal_id: &str,
    iterations: &[GoalIterationRecord],
) -> Result<()> {
    write_json(
        &goal_iterations_path(data_dir, workspace_id, goal_id),
        &iterations,
    )
}

/// List goals for a workspace, newest-updated first.
pub fn list_goals(data_dir: &Path, workspace_id: &str) -> Result<Vec<GoalRecord>> {
    let mut goals = load_goals(data_dir, workspace_id)?;
    goals.sort_by(|a, b| b.updated_at.cmp(&a.updated_at));
    Ok(goals)
}

/// Fetch one goal by id.
pub fn get_goal(data_dir: &Path, workspace_id: &str, goal_id: &str) -> Result<GoalRecord> {
    load_goals(data_dir, workspace_id)?
        .into_iter()
        .find(|g| g.goal_id == goal_id)
        .ok_or_else(|| GoalError::NotFound(goal_id.to_string()))
}

/// Create a goal. Blocking anti-slop findings on the title, objective, or
/// acceptance criteria refuse the create so junk objectives never become
/// durable records.
pub fn create_goal(
    data_dir: &Path,
    workspace_id: &str,
    request: &GoalCreateRequest,
) -> Result<(GoalRecord, slop::SlopReport)> {
    let title = request.title.trim().to_string();
    let objective = request.objective.trim().to_string();
    if title.is_empty() {
        return Err(GoalError::Validation("goal title is required".into()));
    }
    if objective.is_empty() {
        return Err(GoalError::Validation("goal objective is required".into()));
    }
    let acceptance = clean_string_slice(&request.acceptance_criteria);
    let report = slop::lint_create(&title, &objective, &acceptance);
    if !report.ok {
        return Err(GoalError::SlopBlocked(report.blocking_summary()));
    }

    let mut existing = load_goals(data_dir, workspace_id)?;
    let now = now_utc();
    let goal_id = unique_goal_id(&existing, &title, &now);
    let goal = GoalRecord {
        goal_id: goal_id.clone(),
        workspace_id: workspace_id.to_string(),
        title,
        objective,
        created_by: request.created_by.trim().to_string(),
        created_by_owner: request.created_by_owner.trim().to_string(),
        status: GoalStatus::Draft,
        acceptance_criteria: acceptance,
        current_tranche: request.current_tranche.trim().to_string(),
        allowed_surface: clean_string_slice(&request.allowed_surface),
        verification_commands: clean_string_slice(&request.verification_commands),
        verification_profile_ids: clean_string_slice(&request.verification_profile_ids),
        runtime_preference: normalize_runtime(&request.runtime_preference),
        preferred_model: request.preferred_model.trim().to_string(),
        resumption_notes: request.resumption_notes.trim().to_string(),
        verification_status: VerificationVerdict::Unverified.as_str().to_string(),
        approvals: Vec::new(),
        evidence: Vec::new(),
        created_at: now.clone(),
        updated_at: now,
        completed_at: None,
        withheld: false,
    };
    existing.push(goal.clone());
    save_goals(data_dir, workspace_id, &existing)?;
    save_iterations(data_dir, workspace_id, &goal_id, &[])?;
    write_ledger(data_dir, workspace_id, &goal)?;
    Ok((goal, report))
}

/// Append a worker iteration. Blocking anti-slop findings (empty/refusal
/// summary) refuse the append; warnings are returned for the caller to surface.
pub fn append_iteration(
    data_dir: &Path,
    workspace_id: &str,
    goal_id: &str,
    request: &GoalIterationAppendRequest,
) -> Result<(GoalIterationRecord, slop::SlopReport)> {
    let mut goals = load_goals(data_dir, workspace_id)?;
    let index = goals
        .iter()
        .position(|g| g.goal_id == goal_id)
        .ok_or_else(|| GoalError::NotFound(goal_id.to_string()))?;

    let report = slop::lint_iteration(request, &goals[index].objective);
    if !report.ok {
        return Err(GoalError::SlopBlocked(report.blocking_summary()));
    }
    // A caller may not write the runtime's bookkeeping kinds: an iteration that
    // carried `goal-approval`/`goal-audit`/`verification-skip` would let a
    // proposer forge the state the completion gate reads (WS-N27).
    if let Some(item) = request
        .evidence
        .iter()
        .find(|e| reserved_evidence_kind(&e.kind))
    {
        return Err(GoalError::Validation(format!(
            "evidence kind {:?} is reserved for the goal runtime's own gate records; use a verification kind such as test, build, lint or verification",
            item.kind.trim()
        )));
    }

    let now = now_utc();
    let mut iterations = load_iterations(data_dir, workspace_id, goal_id)?;
    let evidence = normalize_evidence(&request.evidence, &now);
    let iteration = GoalIterationRecord {
        iteration_id: format!("{}-{:03}", compact_timestamp(&now), iterations.len() + 1),
        goal_id: goal_id.to_string(),
        role: request.role.trim().to_string(),
        author: request.author.trim().to_string(),
        author_owner: request.author_owner.trim().to_string(),
        summary: request.summary.trim().to_string(),
        outcome: request.outcome.trim().to_string(),
        runtime: request.runtime.trim().to_string(),
        model: request.model.trim().to_string(),
        files_touched: clean_string_slice(&request.files_touched),
        evidence: evidence.clone(),
        created_at: now.clone(),
    };
    iterations.push(iteration.clone());
    save_iterations(data_dir, workspace_id, goal_id, &iterations)?;

    let goal = &mut goals[index];
    goal.updated_at = now;
    goal.evidence.extend(evidence);
    recompute_verification_status(goal, data_dir, workspace_id, goal_id)?;
    let goal_snapshot = goal.clone();
    save_goals(data_dir, workspace_id, &goals)?;
    write_ledger(data_dir, workspace_id, &goal_snapshot)?;
    Ok((iteration, report))
}

/// Update goal status. A `complete` transition runs the completion gate: a
/// passing verification step completes it; a failed or timed-out step blocks; a
/// skip reason alone leaves the goal `blocked` with `verification_status`
/// `unverified` and an audit event, until a human approver approves it
/// (WS-N27, skip is not approve). The goal never reaches `complete` on a skip.
pub fn update_status(
    data_dir: &Path,
    workspace_id: &str,
    goal_id: &str,
    status: GoalStatus,
    skip_reason: &str,
) -> Result<GoalRecord> {
    let mut goals = load_goals(data_dir, workspace_id)?;
    let index = goals
        .iter()
        .position(|g| g.goal_id == goal_id)
        .ok_or_else(|| GoalError::NotFound(goal_id.to_string()))?;

    let now = now_utc();
    // A goal already complete is not re-gated: a redundant `complete` request
    // must not demote it, and the gate's job is the transition, not a re-check.
    if status == GoalStatus::Complete && goals[index].status != GoalStatus::Complete {
        let iterations = load_iterations(data_dir, workspace_id, goal_id)?;
        let iteration_evidence: Vec<&GoalEvidence> =
            iterations.iter().flat_map(|i| i.evidence.iter()).collect();
        let report = slop::lint_completion(&goals[index], &iteration_evidence, skip_reason);
        if !report.ok {
            return Err(GoalError::CompletionBlocked(report.blocking_summary()));
        }
        let summary = summarize_verification(&goals[index], &iteration_evidence);
        if (summary.passed == 0 || summary.unverified > 0) && !summary.has_human_approval {
            // Only a skip reason can reach here (a failed step blocks above).
            // Record it for the audit trail, keep the goal unverified and stop
            // short of complete: the operator must not mark verified work.
            let mut goal = goals[index].clone();
            let reason = skip_reason.trim();
            if !reason.is_empty()
                && !goal
                    .evidence
                    .iter()
                    .any(|e| e.kind.eq_ignore_ascii_case(GOAL_SKIP_KIND) && e.notes == reason)
            {
                goal.evidence.push(GoalEvidence {
                    kind: GOAL_SKIP_KIND.to_string(),
                    label: "Verification skipped by operator".to_string(),
                    outcome: "skipped".to_string(),
                    notes: reason.to_string(),
                    created_at: now.clone(),
                    ..GoalEvidence::default()
                });
            }
            let audit_notes = match reason {
                "" => "skip is not approve: the goal stays unverified until a human approver records an approval"
                    .to_string(),
                _ => format!(
                    "skip is not approve: the goal stays unverified until a human approver records an approval (skip reason: {reason})"
                ),
            };
            // A retrying client must not grow the evidence list: a goal-audit item
            // for the same label and skip reason is already the audit of this
            // refusal (the verification-skip item is deduplicated the same way).
            if !goal.evidence.iter().any(|e| {
                e.kind.eq_ignore_ascii_case(GOAL_AUDIT_KIND)
                    && e.label == "Completion withheld: verification unverified"
                    && e.notes == audit_notes
            }) {
                goal.evidence.push(GoalEvidence {
                    kind: GOAL_AUDIT_KIND.to_string(),
                    label: "Completion withheld: verification unverified".to_string(),
                    outcome: "unverified".to_string(),
                    notes: audit_notes,
                    created_at: now.clone(),
                    ..GoalEvidence::default()
                });
            }
            goal.verification_status = VerificationVerdict::Unverified.as_str().to_string();
            // A goal asked to complete enters `blocked` (awaiting a passing step or an
            // approval), which is the pending state the gate describes. An archived goal
            // is terminal and is not demoted as a side effect of a refused request.
            if goal.status != GoalStatus::Archived {
                goal.status = GoalStatus::Blocked;
            }
            goal.updated_at = now.clone();
            goal.completed_at = None;
            // Persist without the transient `withheld` flag, and report it only on
            // the record handed back, so the caller can tell a refused completion
            // from a completed one (WS-N27).
            goal.withheld = false;
            goals[index] = goal.clone();
            save_goals(data_dir, workspace_id, &goals)?;
            write_ledger(data_dir, workspace_id, &goal)?;
            let mut reported = goal;
            reported.withheld = true;
            return Ok(reported);
        }
    }

    let goal = &mut goals[index];
    let was_complete_at = goal.completed_at.clone();
    goal.status = status;
    goal.updated_at = now.clone();
    goal.completed_at = if status == GoalStatus::Complete {
        // Keep the original completion instant on a redundant complete.
        was_complete_at.or(Some(now))
    } else {
        None
    };
    recompute_verification_status(goal, data_dir, workspace_id, goal_id)?;
    let snapshot = goal.clone();
    save_goals(data_dir, workspace_id, &goals)?;
    write_ledger(data_dir, workspace_id, &snapshot)?;
    Ok(snapshot)
}

/// Set a goal's persisted `verification_status` from its recorded evidence.
fn recompute_verification_status(
    goal: &mut GoalRecord,
    data_dir: &Path,
    workspace_id: &str,
    goal_id: &str,
) -> Result<()> {
    let iterations = load_iterations(data_dir, workspace_id, goal_id)?;
    let iteration_evidence: Vec<&GoalEvidence> =
        iterations.iter().flat_map(|i| i.evidence.iter()).collect();
    goal.verification_status = summarize_verification(goal, &iteration_evidence)
        .label()
        .as_str()
        .to_string();
    Ok(())
}

/// Record an authenticated human approver's approval on a goal and, when the goal
/// is pending on a skip (blocked, unverified), promote it to `complete`. This is
/// the one path from a skipped/unverified goal to complete (WS-N27).
///
/// The approver is not a caller-asserted name: `token`, read from `token_source`
/// (`terminal`, `file`, `environment` or `bearer`), is authenticated against the
/// data dir's token store here ([`crate::approvers::authenticate_approver`]), so
/// the core CLI is not a second, unchecked approval path. The decision is
/// persisted in the goal's `approvals` field with `authenticated: true`, the only
/// place the gate reads it; a `goal-approval` evidence item mirrors it for
/// display. A failed verification step blocks an approval outright. The approver
/// must be a principal and owner distinct from the goal's proposer and its
/// iteration authors, so one person holding two tokens cannot approve their own
/// work. Every refusal is recorded on the goal as a `goal-audit` item.
pub fn approve_goal(
    data_dir: &Path,
    workspace_id: &str,
    goal_id: &str,
    token: &str,
    token_source: &str,
    note: &str,
) -> Result<GoalRecord> {
    let approver =
        crate::approvers::authenticate_approver(data_dir, workspace_id, token, token_source)
            .map_err(|err| {
                // The identity is unproven, so the refusal is reported without a
                // durable goal-audit item: recording one would need a principal to
                // attribute it to. The caller (ops/HTTP) audits the denial.
                GoalError::Validation(format!("goal approval refused: {err}"))
            })?;
    let approver_id = approver.id.trim().to_string();
    let approver_owner = approver.owner.trim().to_string();
    let mut goals = load_goals(data_dir, workspace_id)?;
    let index = goals
        .iter()
        .position(|g| g.goal_id == goal_id)
        .ok_or_else(|| GoalError::NotFound(goal_id.to_string()))?;
    // A completed goal takes no second approval: approvals stack only on a goal
    // that is still pending on a skip, and a re-approval would double the record.
    if goals[index].status == GoalStatus::Complete {
        return Ok(goals[index].clone());
    }
    let iterations = load_iterations(data_dir, workspace_id, goal_id)?;
    let iteration_evidence: Vec<&GoalEvidence> =
        iterations.iter().flat_map(|i| i.evidence.iter()).collect();
    // Every refusal below is a withheld completion, so it is recorded on the goal
    // before the error is returned: the audit survives the request (WS-N27).
    // `blocked` selects the error class: a red suite is the audit refusal
    // (`CompletionBlocked`, exit 3); a self-approval is a validation error (exit 1).
    let refuse =
        |goals: &mut Vec<GoalRecord>, reason: String, blocked: bool| -> Result<GoalRecord> {
            record_goal_audit(
                &mut goals[index],
                "Approval withheld",
                "withheld",
                &reason,
                &now_utc(),
            );
            goals[index].updated_at = now_utc();
            save_goals(data_dir, workspace_id, goals)?;
            let snapshot = goals[index].clone();
            write_ledger(data_dir, workspace_id, &snapshot)?;
            if blocked {
                Err(GoalError::CompletionBlocked(reason))
            } else {
                Err(GoalError::Validation(reason))
            }
        };
    // An archived goal is terminal: an approval must not un-archive it. update_status
    // keeps an archived goal archived on a refused `complete`, and the approval path,
    // which `xmustard-ops goal approve` reaches without a status in the request, holds
    // the same line (WS-N27).
    if goals[index].status == GoalStatus::Archived {
        let reason = format!(
            "an archived goal takes no approval; reopen it before approving ({approver_id})"
        );
        return refuse(&mut goals, reason, false);
    }
    // Self-approval is refused by principal AND by owner: one person can hold
    // several tokens of different ids but the same owner, and the owner-distinct
    // policy is what memory verdicts compare (WS-N27). An empty creator or author
    // (a record written before identity was carried) cannot be matched.
    let same = |a: &str, b: &str| -> bool {
        let (a, b) = (a.trim(), b.trim());
        !a.is_empty() && !b.is_empty() && a.eq_ignore_ascii_case(b)
    };
    let owner_of = |owner: &str, id: &str| -> String {
        let owner = owner.trim();
        if owner.is_empty() {
            id.trim().to_string()
        } else {
            owner.to_string()
        }
    };
    let goal = &goals[index];
    if same(&approver_id, &goal.created_by)
        || same(
            &approver_owner,
            &owner_of(&goal.created_by_owner, &goal.created_by),
        )
    {
        let reason = format!(
            "a goal approval must come from a principal and owner other than the goal's proposer ({approver_id})"
        );
        return refuse(&mut goals, reason, false);
    }
    if iterations.iter().any(|iteration| {
        same(&approver_id, &iteration.author)
            || same(
                &approver_owner,
                &owner_of(&iteration.author_owner, &iteration.author),
            )
    }) {
        let reason = format!(
            "a goal approval must come from a principal and owner other than its iteration authors ({approver_id})"
        );
        return refuse(&mut goals, reason, false);
    }
    let summary = summarize_verification(goal, &iteration_evidence);
    // Fail closed: a recorded failure is decisive. A human approval completes a
    // skipped/unverified goal, never a red suite.
    if summary.failed > 0 {
        let reason = "cannot approve: a verification step failed; fix it and re-run".to_string();
        return refuse(&mut goals, reason, true);
    }
    let now = now_utc();
    let goal = &mut goals[index];
    let recorded = GoalApproval {
        approver: approver_id.clone(),
        owner: approver_owner.clone(),
        assurance: approver.assurance.to_string(),
        note: note.trim().to_string(),
        at: now.clone(),
        authenticated: true,
    };
    goal.approvals.push(recorded);
    goal.evidence.push(GoalEvidence {
        kind: GOAL_APPROVAL_KIND.to_string(),
        label: format!("Human approval by {approver_id}"),
        created_at: now.clone(),
        outcome: "approve".to_string(),
        notes: format!(
            "authenticated approval (owner: {approver_owner}; assurance: {}){}",
            approver.assurance,
            if note.trim().is_empty() {
                String::new()
            } else {
                format!("; {}", note.trim())
            }
        ),
        ..GoalEvidence::default()
    });
    let summary = summarize_verification(goal, &iteration_evidence);
    if summary.passed == 0 || summary.unverified > 0 {
        // A skip-only or partly-unverified goal: the human decision is what
        // completes it, and it stays labelled unverified rather than pretending
        // a pass.
        goal.status = GoalStatus::Complete;
        goal.completed_at = Some(now.clone());
        goal.verification_status = VerificationVerdict::Unverified.as_str().to_string();
    } else {
        goal.verification_status = summary.label().as_str().to_string();
        if goal.status == GoalStatus::Blocked {
            goal.status = GoalStatus::Active;
        }
    }
    goal.updated_at = now.clone();
    let snapshot = goal.clone();
    save_goals(data_dir, workspace_id, &goals)?;
    write_ledger(data_dir, workspace_id, &snapshot)?;
    Ok(snapshot)
}

/// Append a deduplicated `goal-audit` evidence item to `goal`. A retrying client,
/// or a repeated refusal for the same reason, must not grow the evidence list.
fn record_goal_audit(goal: &mut GoalRecord, label: &str, outcome: &str, notes: &str, now: &str) {
    if goal.evidence.iter().any(|e| {
        e.kind.eq_ignore_ascii_case(GOAL_AUDIT_KIND) && e.label == label && e.notes == notes
    }) {
        return;
    }
    goal.evidence.push(GoalEvidence {
        kind: GOAL_AUDIT_KIND.to_string(),
        label: label.to_string(),
        outcome: outcome.to_string(),
        notes: notes.to_string(),
        created_at: now.to_string(),
        ..GoalEvidence::default()
    });
}

fn normalize_evidence(items: &[GoalEvidence], now: &str) -> Vec<GoalEvidence> {
    items
        .iter()
        .map(|item| {
            let mut out = item.clone();
            out.kind = {
                let trimmed = out.kind.trim();
                if trimmed.is_empty() {
                    "note".to_string()
                } else {
                    trimmed.to_string()
                }
            };
            out.label = out.label.trim().to_string();
            out.command = out.command.trim().to_string();
            out.outcome = out.outcome.trim().to_string();
            out.path = out.path.trim().to_string();
            out.url = out.url.trim().to_string();
            out.notes = out.notes.trim().to_string();
            if out.created_at.trim().is_empty() {
                out.created_at = now.to_string();
            }
            out
        })
        .collect()
}

/// Lint an existing goal for slop/completion-readiness without mutating it.
pub fn lint_goal(data_dir: &Path, workspace_id: &str, goal_id: &str) -> Result<slop::SlopReport> {
    let goal = get_goal(data_dir, workspace_id, goal_id)?;
    let iterations = load_iterations(data_dir, workspace_id, goal_id)?;
    let mut findings = slop::lint_create(&goal.title, &goal.objective, &goal.acceptance_criteria)
        .findings
        .clone();
    for (idx, ev) in goal.evidence.iter().enumerate() {
        findings.extend(slop::lint_evidence(&format!("goal.evidence[{idx}]"), ev));
    }
    for iteration in &iterations {
        for (idx, ev) in iteration.evidence.iter().enumerate() {
            findings.extend(slop::lint_evidence(
                &format!("iteration[{}].evidence[{idx}]", iteration.iteration_id),
                ev,
            ));
        }
    }
    let iteration_evidence: Vec<&GoalEvidence> =
        iterations.iter().flat_map(|i| i.evidence.iter()).collect();
    findings.extend(
        slop::lint_completion(&goal, &iteration_evidence, "")
            .findings
            .into_iter()
            // Only report the completion gate when the goal is trying to be done.
            .filter(|f| goal.status != GoalStatus::Draft || f.code != "complete-without-evidence"),
    );
    // A complete goal with neither a passing step nor an authenticated approval is
    // the pre-gate ambiguous state the plan's compatibility line asks to report:
    // nothing rewrites an existing record, so a lint is where it is listed for
    // review (WS-N27 review, round 4).
    if is_legacy_completion(&goal, &iteration_evidence) {
        findings.push(slop::SlopFinding {
            code: "legacy-completion-without-verification",
            severity: slop::SlopSeverity::Warning,
            field: "verification_status".to_string(),
            message: "complete, but no passing verification step and no authenticated human approval is recorded; completed before the skip-is-not-approve gate existed and reported for review".to_string(),
        });
    }
    let blocking = findings
        .iter()
        .filter(|f| f.severity == slop::SlopSeverity::Blocking)
        .count();
    let warnings = findings
        .iter()
        .filter(|f| f.severity == slop::SlopSeverity::Warning)
        .count();
    Ok(slop::SlopReport {
        ok: blocking == 0,
        blocking,
        warnings,
        findings,
    })
}

// ---------------------------------------------------------------------------
// Markdown projections (ledger + context packet)
// ---------------------------------------------------------------------------

fn evidence_suffix(evidence: &GoalEvidence) -> String {
    let mut parts = Vec::new();
    if !evidence.command.is_empty() {
        parts.push(format!("`{}`", evidence.command));
    }
    if !evidence.outcome.is_empty() {
        parts.push(format!("outcome: {}", evidence.outcome));
    }
    if !evidence.path.is_empty() {
        parts.push(format!("path: {}", evidence.path));
    }
    if !evidence.url.is_empty() {
        parts.push(format!("url: {}", evidence.url));
    }
    if !evidence.notes.is_empty() {
        parts.push(evidence.notes.clone());
    }
    if parts.is_empty() {
        String::new()
    } else {
        format!(" - {}", parts.join("; "))
    }
}

fn write_field(out: &mut String, label: &str, value: &str) {
    let value = value.trim();
    out.push_str(&format!("## {label}\n\n"));
    if value.is_empty() {
        out.push_str("Not recorded.\n\n");
    } else {
        out.push_str(&format!("{value}\n\n"));
    }
}

fn write_list(out: &mut String, label: &str, values: &[String]) {
    out.push_str(&format!("## {label}\n\n"));
    if values.is_empty() {
        out.push_str("- Not recorded.\n\n");
        return;
    }
    for value in values {
        out.push_str(&format!("- {value}\n"));
    }
    out.push('\n');
}

/// Regenerate and persist the human-readable ledger for a goal.
pub fn write_ledger(data_dir: &Path, workspace_id: &str, goal: &GoalRecord) -> Result<()> {
    let iterations = load_iterations(data_dir, workspace_id, &goal.goal_id)?;
    let iteration_evidence: Vec<&GoalEvidence> =
        iterations.iter().flat_map(|i| i.evidence.iter()).collect();
    // A goal written before WS-N27 has no `verification_status`: deriving the label
    // from its evidence here means a re-rendered ledger for a goal completed with
    // real passing evidence still says "pass", never "no passing step" and
    // "unverified" for a field that simply predates it (WS-N27 review, round 4).
    let status_label = effective_verification_label(goal, &iteration_evidence);
    let mut out = String::new();
    out.push_str(&format!("# Goal Ledger: {}\n\n", goal.title));
    write_field(&mut out, "Live status", goal.status.as_str());
    write_field(&mut out, "Goal ID", &goal.goal_id);
    write_field(&mut out, "Objective", &goal.objective);
    write_field(&mut out, "Current tranche", &goal.current_tranche);
    write_field(&mut out, "Runtime preference", &goal.runtime_preference);
    write_field(&mut out, "Preferred model", &goal.preferred_model);
    write_list(&mut out, "Acceptance Criteria", &goal.acceptance_criteria);
    write_list(&mut out, "Allowed Surface", &goal.allowed_surface);
    write_list(
        &mut out,
        "Verification Commands",
        &goal.verification_commands,
    );
    write_list(
        &mut out,
        "Verification Profile IDs",
        &goal.verification_profile_ids,
    );
    write_field(&mut out, "Resumption Notes", &goal.resumption_notes);
    write_field(&mut out, "Verification Status", status_label);
    out.push_str("## Completion Gate\n\n");
    match goal.status {
        GoalStatus::Complete => {
            // A complete goal is only truthful about a passing step when its
            // verification label is `pass`. An approval completes a skipped goal
            // that stays unverified, and the ledger says exactly that (WS-N27).
            // A complete goal with neither a passing step nor a recorded approval
            // predates this gate: say so rather than claiming an approval nobody
            // made, and report it for review (the plan's compatibility line).
            let has_approval = goal
                .approvals
                .iter()
                .any(|approval| approval.authenticated);
            if status_label == VerificationVerdict::Pass.as_str() {
                out.push_str("- Complete: passing verification evidence is recorded.\n\n");
            } else if has_approval {
                out.push_str(
                    "- Complete by human approval: verification is unverified (a skip or timeout was approved; no passing step is recorded).\n\n",
                );
            } else {
                out.push_str(
                    "- Complete (legacy): no passing step or approval recorded; completed before the skip-is-not-approve gate existed, reported for review.\n\n",
                );
            }
        }
        _ => out.push_str(
            "- Not complete until a passing verification step is recorded. A skip or timeout is unverified and stays blocked until a human approver approves it (skip is not approve).\n\n",
        ),
    }
    out.push_str("## Evidence\n\n");
    if goal.evidence.is_empty() {
        out.push_str("- No evidence recorded yet.\n");
    }
    for evidence in &goal.evidence {
        out.push_str(&format!(
            "- {}{}\n",
            fallback(&evidence.label, &evidence.kind),
            evidence_suffix(evidence)
        ));
    }
    out.push_str("\n## Iteration Log\n\n");
    if iterations.is_empty() {
        out.push_str("- No iterations recorded yet.\n");
    }
    for iteration in &iterations {
        out.push_str(&format!(
            "- {}: {}",
            fallback(&iteration.role, "worker"),
            iteration.summary
        ));
        if !iteration.outcome.is_empty() {
            out.push_str(&format!(" ({})", iteration.outcome));
        }
        out.push('\n');
        for path in &iteration.files_touched {
            out.push_str(&format!("  - touched: `{path}`\n"));
        }
        for evidence in &iteration.evidence {
            out.push_str(&format!(
                "  - evidence: {}{}\n",
                fallback(&evidence.label, &evidence.kind),
                evidence_suffix(evidence)
            ));
        }
    }
    let path = goal_ledger_path(data_dir, workspace_id, &goal.goal_id);
    write_bytes_atomic(&path, out.as_bytes())
}

/// Read the ledger, regenerating it on first access if missing.
pub fn read_ledger(data_dir: &Path, workspace_id: &str, goal_id: &str) -> Result<String> {
    let goal = get_goal(data_dir, workspace_id, goal_id)?;
    let path = goal_ledger_path(data_dir, workspace_id, goal_id);
    match fs::read_to_string(&path) {
        Ok(content) => Ok(content),
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
            write_ledger(data_dir, workspace_id, &goal)?;
            fs::read_to_string(&path).map_err(|e| io_err(&path, e))
        }
        Err(err) => Err(io_err(&path, err)),
    }
}

/// Build the bounded context packet a worker runtime is handed. It carries the
/// objective surface and recent evidence; it reads no source files and does
/// not redact stored fields.
pub fn build_context_packet(data_dir: &Path, workspace_id: &str, goal_id: &str) -> Result<String> {
    let goal = get_goal(data_dir, workspace_id, goal_id)?;
    let iterations = load_iterations(data_dir, workspace_id, goal_id)?;
    let iteration_evidence: Vec<&GoalEvidence> =
        iterations.iter().flat_map(|i| i.evidence.iter()).collect();
    let status_label = effective_verification_label(&goal, &iteration_evidence);
    let mut out = String::new();
    out.push_str("# xMustard Goal Context Packet\n\n");
    out.push_str(
        "Worker output is proposal/evidence, not automatic acceptance. Keep changes inside the \
         allowed surface and return verification proof.\n\n",
    );
    write_field(&mut out, "Goal ID", &goal.goal_id);
    write_field(&mut out, "Status", goal.status.as_str());
    write_field(&mut out, "Verification Status", status_label);
    write_field(&mut out, "Title", &goal.title);
    write_field(&mut out, "Objective", &goal.objective);
    write_field(&mut out, "Current tranche", &goal.current_tranche);
    write_field(&mut out, "Runtime preference", &goal.runtime_preference);
    write_field(&mut out, "Preferred model", &goal.preferred_model);
    write_list(&mut out, "Acceptance Criteria", &goal.acceptance_criteria);
    write_list(&mut out, "Allowed Surface", &goal.allowed_surface);
    write_list(
        &mut out,
        "Verification Commands",
        &goal.verification_commands,
    );
    write_list(
        &mut out,
        "Verification Profile IDs",
        &goal.verification_profile_ids,
    );
    write_field(&mut out, "Resumption Notes", &goal.resumption_notes);
    out.push_str("## Recent Iterations\n\n");
    if iterations.is_empty() {
        out.push_str("- No iterations recorded yet.\n");
    }
    let start = iterations.len().saturating_sub(5);
    for iteration in &iterations[start..] {
        out.push_str(&format!(
            "- {}: {}",
            fallback(&iteration.role, "worker"),
            iteration.summary
        ));
        if !iteration.outcome.is_empty() {
            out.push_str(&format!(" ({})", iteration.outcome));
        }
        out.push('\n');
        for evidence in &iteration.evidence {
            out.push_str(&format!(
                "  - evidence: {}{}\n",
                fallback(&evidence.label, &evidence.kind),
                evidence_suffix(evidence)
            ));
        }
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::slop::SlopSeverity;
    use super::*;
    use tempfile::TempDir;

    fn create_req(title: &str, objective: &str) -> GoalCreateRequest {
        GoalCreateRequest {
            title: title.to_string(),
            objective: objective.to_string(),
            verification_commands: vec!["cargo test".to_string()],
            runtime_preference: "opencode".to_string(),
            preferred_model: "opencode-go/deepseek-v4-pro".to_string(),
            ..GoalCreateRequest::default()
        }
    }

    /// Write a human approver's token into the data dir's Go-owned token store and
    /// return the raw token the core authenticates against it (WS-N27).
    fn mint_approver(dir: &std::path::Path, id: &str, owner: &str) -> String {
        use sha2::{Digest, Sha256};
        let raw = format!("xmt_test_{id}_{owner}");
        let digest: String = Sha256::digest(raw.as_bytes())
            .iter()
            .map(|b| format!("{b:02x}"))
            .collect();
        let body = format!(
            r#"[{{"id":"{id}","role":"human-approver","token_sha256":"{digest}","owner":"{owner}","kind":"human"}}]"#
        );
        fs::write(dir.join("agent_tokens.json"), body).unwrap();
        raw
    }

    #[test]
    fn status_round_trips_through_json() {
        for status in [
            GoalStatus::Draft,
            GoalStatus::Active,
            GoalStatus::Blocked,
            GoalStatus::Complete,
            GoalStatus::Archived,
        ] {
            let json = serde_json::to_string(&status).unwrap();
            let back: GoalStatus = serde_json::from_str(&json).unwrap();
            assert_eq!(status, back);
            assert_eq!(json, format!("\"{}\"", status.as_str()));
        }
        assert!(GoalStatus::parse("  COMPLETE ").is_ok());
        assert!(GoalStatus::parse("bogus").is_err());
    }

    #[test]
    fn slug_and_compact_match_go_rules() {
        assert_eq!(slug_id("Build Rust Goal CLI"), "build-rust-goal-cli");
        assert_eq!(slug_id("  Hello, World!! "), "hello-world");
        assert!(slug_id("日本語").starts_with("goal-"));
        assert_eq!(
            compact_timestamp("2026-06-16T01:11:45.123456789Z").len(),
            15
        );
    }

    #[test]
    fn create_then_get_round_trips() {
        let dir = TempDir::new().unwrap();
        let (goal, report) = create_goal(
            dir.path(),
            "ws1",
            &create_req("Build CLI", "Ship a Rust goal CLI"),
        )
        .unwrap();
        assert_eq!(goal.goal_id, "build-cli");
        assert_eq!(goal.status, GoalStatus::Draft);
        assert!(report.ok);
        let fetched = get_goal(dir.path(), "ws1", "build-cli").unwrap();
        assert_eq!(fetched, goal);
        // goals.json stores status in the lowercase wire format.
        let raw = fs::read_to_string(goals_path(dir.path(), "ws1")).unwrap();
        assert!(raw.contains("\"status\": \"draft\""));
    }

    #[test]
    fn create_rejects_refusal_objective() {
        let dir = TempDir::new().unwrap();
        let req = create_req("X", "As an AI, I cannot do this task");
        let err = create_goal(dir.path(), "ws1", &req).unwrap_err();
        assert!(matches!(err, GoalError::SlopBlocked(_)));
    }

    #[test]
    fn duplicate_titles_get_unique_ids() {
        let dir = TempDir::new().unwrap();
        let (a, _) = create_goal(
            dir.path(),
            "ws1",
            &create_req("Dup", "first objective here"),
        )
        .unwrap();
        let (b, _) = create_goal(
            dir.path(),
            "ws1",
            &create_req("Dup", "second objective here"),
        )
        .unwrap();
        assert_eq!(a.goal_id, "dup");
        assert_ne!(a.goal_id, b.goal_id);
        assert!(b.goal_id.starts_with("dup-"));
    }

    #[test]
    fn iteration_rejects_empty_summary_but_keeps_real_one() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        let empty = GoalIterationAppendRequest {
            summary: "   ".to_string(),
            ..Default::default()
        };
        assert!(matches!(
            append_iteration(dir.path(), "ws1", "goal", &empty),
            Err(GoalError::SlopBlocked(_))
        ));
        let real = GoalIterationAppendRequest {
            role: "builder".to_string(),
            summary: "Implemented the create path and wired the CLI".to_string(),
            ..Default::default()
        };
        let (iter, report) = append_iteration(dir.path(), "ws1", "goal", &real).unwrap();
        assert_eq!(
            iter.iteration_id,
            format!("{}-001", &iter.iteration_id[..15])
        );
        assert!(report.ok);
    }

    #[test]
    fn completion_gate_blocks_without_evidence() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        // No evidence, no skip reason -> blocked.
        let err = update_status(dir.path(), "ws1", "goal", GoalStatus::Complete, "").unwrap_err();
        assert!(matches!(err, GoalError::CompletionBlocked(_)));
    }

    // WS-N27: a skip reason is not an approval. It is recorded as audit
    // evidence, the goal stays unverified and blocked, and it never reaches
    // complete on the skip alone.
    #[test]
    fn skip_reason_alone_does_not_complete_the_goal() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        let goal = update_status(
            dir.path(),
            "ws1",
            "goal",
            GoalStatus::Complete,
            "demo run, verification skipped intentionally",
        )
        .unwrap();
        assert_eq!(goal.status, GoalStatus::Blocked);
        assert!(goal.completed_at.is_none());
        assert_eq!(goal.verification_status, "unverified");
        assert!(goal.evidence.iter().any(|e| e.kind == GOAL_SKIP_KIND));
        assert!(goal.evidence.iter().any(|e| e.kind == GOAL_AUDIT_KIND));
        // The refused `complete` is signalled on the returned record, never stored.
        assert!(goal.withheld);
        let reloaded = get_goal(dir.path(), "ws1", "goal").unwrap();
        assert!(!reloaded.withheld);
        // The audit event is durable in the record and survives a reload.
        assert_eq!(reloaded.status, GoalStatus::Blocked);
        assert!(reloaded.evidence.iter().any(|e| e.kind == GOAL_AUDIT_KIND));
        // The ledger records the withheld completion and the unverified state.
        let ledger = read_ledger(dir.path(), "ws1", "goal").unwrap();
        assert!(ledger.contains("skip is not approve"));
        assert!(ledger.contains("Verification Status"));
    }

    // WS-N27: refusing a `complete` on an archived goal must not move it to blocked
    // as a side effect of the refusal (an archived goal is terminal).
    #[test]
    fn a_withheld_complete_does_not_demote_an_archived_goal() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        update_status(dir.path(), "ws1", "goal", GoalStatus::Archived, "").unwrap();
        let goal = update_status(
            dir.path(),
            "ws1",
            "goal",
            GoalStatus::Complete,
            "docs only, no command",
        )
        .unwrap();
        assert!(goal.withheld);
        assert_eq!(goal.status, GoalStatus::Archived);
    }

    // WS-N27: an approval never un-archives a goal; the refusal is recorded on it.
    #[test]
    fn an_approval_does_not_unarchive_a_goal() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        update_status(dir.path(), "ws1", "goal", GoalStatus::Archived, "").unwrap();
        let token = mint_approver(dir.path(), "alice", "alice");
        let err = approve_goal(dir.path(), "ws1", "goal", &token, "bearer", "ok").unwrap_err();
        assert!(matches!(err, GoalError::Validation(_)), "got {err:?}");
        let goal = get_goal(dir.path(), "ws1", "goal").unwrap();
        assert_eq!(goal.status, GoalStatus::Archived);
        assert!(goal.completed_at.is_none());
        assert!(
            !goal.evidence.iter().any(|e| e.kind == GOAL_APPROVAL_KIND),
            "a refused approval records no approval evidence"
        );
        assert!(
            goal.approvals.is_empty(),
            "a refused approval is not recorded"
        );
        assert!(
            serde_json::to_string(&goal)
                .unwrap()
                .contains("Approval withheld"),
            "the refusal is recorded on the goal as Approval withheld"
        );
    }

    // WS-N27: a human approver's approval is the one path from a skipped goal
    // to complete, and the goal stays labelled unverified (never a fake pass).
    // A redundant `complete` on an already complete goal is not re-gated and
    // does not demote it.
    #[test]
    fn recompleting_a_complete_goal_is_idempotent() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        let req = GoalIterationAppendRequest {
            role: "verifier".to_string(),
            summary: "Ran the suite to a pass".to_string(),
            evidence: vec![GoalEvidence {
                kind: "test".to_string(),
                command: "cargo test".to_string(),
                outcome: "pass".to_string(),
                ..Default::default()
            }],
            ..Default::default()
        };
        append_iteration(dir.path(), "ws1", "goal", &req).unwrap();
        let first = update_status(dir.path(), "ws1", "goal", GoalStatus::Complete, "").unwrap();
        assert_eq!(first.status, GoalStatus::Complete);
        let again = update_status(dir.path(), "ws1", "goal", GoalStatus::Complete, "").unwrap();
        assert_eq!(again.status, GoalStatus::Complete);
        assert_eq!(again.completed_at, first.completed_at);
    }

    #[test]
    fn human_approval_completes_a_skipped_goal_but_stays_unverified() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        update_status(
            dir.path(),
            "ws1",
            "goal",
            GoalStatus::Complete,
            "no command applies",
        )
        .unwrap();
        let token = mint_approver(dir.path(), "alice", "alice");
        let goal = approve_goal(
            dir.path(),
            "ws1",
            "goal",
            &token,
            "bearer",
            "docs-only slice",
        )
        .unwrap();
        assert_eq!(goal.status, GoalStatus::Complete);
        assert!(goal.completed_at.is_some());
        // The approval never manufactures a pass.
        assert_eq!(goal.verification_status, "unverified");
        assert!(goal.evidence.iter().any(|e| e.kind == GOAL_APPROVAL_KIND));
        // The decision is persisted in the dedicated field, not only mirrored as
        // evidence (the gate reads the field), and it is marked authenticated.
        assert_eq!(goal.approvals.len(), 1);
        assert_eq!(goal.approvals[0].approver, "alice");
        assert!(goal.approvals[0].authenticated);
        // The ledger does not claim a passing step it never saw.
        let ledger = read_ledger(dir.path(), "ws1", "goal").unwrap();
        assert!(ledger.contains("Complete by human approval"));
        assert!(!ledger.contains("Complete: passing verification evidence is recorded."));
    }

    // WS-N27 blocking finding: an agent proposer could append evidence of kind
    // `goal-approval` and then complete. The reserved kinds are refused on the
    // iteration path, so the evidence it writes cannot satisfy the gate.
    #[test]
    fn proposer_cannot_forge_an_approval_through_evidence() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        let req = GoalIterationAppendRequest {
            role: "proposer".to_string(),
            summary: "Trying to wave my own work through".to_string(),
            evidence: vec![GoalEvidence {
                kind: GOAL_APPROVAL_KIND.to_string(),
                outcome: "approve".to_string(),
                ..Default::default()
            }],
            ..Default::default()
        };
        let err = append_iteration(dir.path(), "ws1", "goal", &req).unwrap_err();
        assert!(matches!(err, GoalError::Validation(_)), "got {err:?}");
        // The goal has no approval and cannot complete on the skip alone.
        let goal =
            update_status(dir.path(), "ws1", "goal", GoalStatus::Complete, "trust me").unwrap();
        assert_eq!(goal.status, GoalStatus::Blocked);
        assert!(goal.approvals.is_empty());
        // A forged approval written directly onto the record (bypassing the
        // runtime, as a hand-edited goals.json could) is also not an approval
        // basis: the gate reads `approvals`, never evidence.
        let mut stored = get_goal(dir.path(), "ws1", "goal").unwrap();
        stored.evidence.push(GoalEvidence {
            kind: GOAL_APPROVAL_KIND.to_string(),
            outcome: "approve".to_string(),
            ..Default::default()
        });
        let iterations = load_iterations(dir.path(), "ws1", "goal").unwrap();
        let iteration_evidence: Vec<&GoalEvidence> =
            iterations.iter().flat_map(|i| i.evidence.iter()).collect();
        let summary = summarize_verification(&stored, &iteration_evidence);
        assert!(
            !summary.has_human_approval,
            "evidence must never read back as an approval"
        );
    }

    // WS-N27: a human approval cannot complete a goal whose suite is red. The
    // failure is decisive, and the record keeps its `fail` label.
    #[test]
    fn approval_cannot_wave_a_failed_verification_through() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        append_iteration(
            dir.path(),
            "ws1",
            "goal",
            &GoalIterationAppendRequest {
                role: "verifier".to_string(),
                summary: "The suite failed on a regression".to_string(),
                evidence: vec![GoalEvidence {
                    kind: "test".to_string(),
                    command: "cargo test".to_string(),
                    outcome: "failed".to_string(),
                    ..Default::default()
                }],
                ..Default::default()
            },
        )
        .unwrap();
        let token = mint_approver(dir.path(), "alice", "alice");
        let err = approve_goal(dir.path(), "ws1", "goal", &token, "bearer", "ship it").unwrap_err();
        assert!(
            matches!(err, GoalError::CompletionBlocked(_)),
            "got {err:?}"
        );
        let goal = get_goal(dir.path(), "ws1", "goal").unwrap();
        assert_ne!(goal.status, GoalStatus::Complete);
        assert_eq!(goal.verification_status, "fail");
        assert!(goal.approvals.is_empty());
        // The refusal left a durable goal-audit item (the audit the brief asks for).
        assert!(
            goal.evidence
                .iter()
                .any(|e| e.kind == GOAL_AUDIT_KIND && e.label == "Approval withheld")
        );
    }

    // WS-N27: a principal cannot approve its own goal or its own iterations, and a
    // second token of the same owner is refused too (one person, two tokens).
    #[test]
    fn a_proposer_cannot_approve_its_own_goal() {
        let dir = TempDir::new().unwrap();
        let mut req = create_req("Goal", "do the thing well");
        req.created_by = "alice".to_string();
        req.created_by_owner = "alice".to_string();
        create_goal(dir.path(), "ws1", &req).unwrap();
        let token = mint_approver(dir.path(), "alice", "alice");
        let err = approve_goal(dir.path(), "ws1", "goal", &token, "bearer", "mine").unwrap_err();
        assert!(matches!(err, GoalError::Validation(_)), "got {err:?}");
        let goal = get_goal(dir.path(), "ws1", "goal").unwrap();
        assert!(goal.approvals.is_empty());

        // A different principal id but the same owner is still self-approval.
        let other = mint_approver(dir.path(), "alice-laptop", "alice");
        let err = approve_goal(dir.path(), "ws1", "goal", &other, "bearer", "mine").unwrap_err();
        assert!(matches!(err, GoalError::Validation(_)), "got {err:?}");
        assert!(
            get_goal(dir.path(), "ws1", "goal")
                .unwrap()
                .approvals
                .is_empty()
        );
    }

    #[test]
    fn an_iteration_author_cannot_approve_the_goal() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        append_iteration(
            dir.path(),
            "ws1",
            "goal",
            &GoalIterationAppendRequest {
                role: "verifier".to_string(),
                author: "alice".to_string(),
                author_owner: "alice".to_string(),
                summary: "I wrote the docs slice".to_string(),
                ..Default::default()
            },
        )
        .unwrap();
        let token = mint_approver(dir.path(), "alice", "alice");
        let err = approve_goal(dir.path(), "ws1", "goal", &token, "bearer", "mine").unwrap_err();
        assert!(matches!(err, GoalError::Validation(_)), "got {err:?}");
    }

    // WS-N27 blocking finding: the core is not a second, unchecked approval path.
    // An approval with no token, an unknown token, or a token whose principal is an
    // agent or lacks the human-approver role cannot complete a skipped goal.
    #[test]
    fn an_unauthenticated_approval_cannot_complete_a_goal() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        update_status(
            dir.path(),
            "ws1",
            "goal",
            GoalStatus::Complete,
            "no command",
        )
        .unwrap();
        // No token at all.
        let err = approve_goal(dir.path(), "ws1", "goal", "", "bearer", "trust me").unwrap_err();
        assert!(matches!(err, GoalError::Validation(_)), "got {err:?}");
        // A token that is not in the store.
        let err = approve_goal(
            dir.path(),
            "ws1",
            "goal",
            "not-a-token",
            "bearer",
            "trust me",
        )
        .unwrap_err();
        assert!(matches!(err, GoalError::Validation(_)), "got {err:?}");
        let goal = get_goal(dir.path(), "ws1", "goal").unwrap();
        assert_eq!(goal.status, GoalStatus::Blocked);
        // An authenticated approval from a distinct owner then completes it.
        let token = mint_approver(dir.path(), "alice", "alice");
        let goal = approve_goal(dir.path(), "ws1", "goal", &token, "bearer", "ok").unwrap();
        assert_eq!(goal.status, GoalStatus::Complete);
    }

    // WS-N27 legacy data: an approval record that predates authentication is not an
    // approval basis, and a complete goal with neither a pass nor an authenticated
    // approval reads as legacy in the ledger, not as "complete by human approval".
    #[test]
    fn a_legacy_approval_or_completion_is_not_an_approval_basis() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        update_status(
            dir.path(),
            "ws1",
            "goal",
            GoalStatus::Complete,
            "no command",
        )
        .unwrap();
        let mut stored = get_goal(dir.path(), "ws1", "goal").unwrap();
        stored.approvals.push(GoalApproval {
            approver: "alice".to_string(),
            owner: "alice".to_string(),
            assurance: "user_presence".to_string(),
            authenticated: false,
            ..Default::default()
        });
        let iterations = load_iterations(dir.path(), "ws1", "goal").unwrap();
        let iteration_evidence: Vec<&GoalEvidence> =
            iterations.iter().flat_map(|i| i.evidence.iter()).collect();
        assert!(!summarize_verification(&stored, &iteration_evidence).has_human_approval);
        // A goal completed before the gate: complete, unverified, no approvals.
        stored.approvals.clear();
        stored.status = GoalStatus::Complete;
        stored.verification_status = "unverified".to_string();
        write_json(&goals_path(dir.path(), "ws1"), &vec![stored]).unwrap();
        write_ledger(
            dir.path(),
            "ws1",
            &get_goal(dir.path(), "ws1", "goal").unwrap(),
        )
        .unwrap();
        let ledger = read_ledger(dir.path(), "ws1", "goal").unwrap();
        assert!(ledger.contains("Complete (legacy)"));
        assert!(!ledger.contains("Complete by human approval"));
        // A complete goal with neither a pass nor an approval is the ambiguous
        // pre-gate state; `goal lint` lists it for review (WS-N27 review, round 4).
        let report = lint_goal(dir.path(), "ws1", "goal").unwrap();
        assert!(
            report
                .findings
                .iter()
                .any(|f| f.code == "legacy-completion-without-verification"),
            "{:?}",
            report.findings
        );
    }

    // WS-N27 legacy data, round 4: a goal written before this change has an empty
    // `verification_status`. Re-rendering its ledger must derive the label from its
    // evidence, so a goal completed with real passing evidence is not described as
    // "no passing step" and "unverified", and an old complete goal with nothing to
    // show is still reported as legacy.
    #[test]
    fn an_old_goal_derives_its_verification_label_from_evidence() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        append_iteration(
            dir.path(),
            "ws1",
            "goal",
            &GoalIterationAppendRequest {
                role: "verifier".to_string(),
                summary: "ran the suite and it passed".to_string(),
                evidence: vec![GoalEvidence {
                    kind: "test".to_string(),
                    command: "cargo test".to_string(),
                    outcome: "passed".to_string(),
                    ..Default::default()
                }],
                ..Default::default()
            },
        )
        .unwrap();
        update_status(dir.path(), "ws1", "goal", GoalStatus::Complete, "").unwrap();
        // Simulate the record an older build wrote: complete, empty status.
        let mut stored = get_goal(dir.path(), "ws1", "goal").unwrap();
        stored.verification_status = String::new();
        write_json(&goals_path(dir.path(), "ws1"), &vec![stored]).unwrap();
        write_ledger(
            dir.path(),
            "ws1",
            &get_goal(dir.path(), "ws1", "goal").unwrap(),
        )
        .unwrap();
        let ledger = read_ledger(dir.path(), "ws1", "goal").unwrap();
        assert!(
            ledger.contains("pass"),
            "an empty status over passing evidence must derive pass:\n{ledger}"
        );
        assert!(
            ledger.contains("Complete: passing verification evidence is recorded"),
            "{ledger}"
        );
        assert!(!ledger.contains("Complete (legacy)"), "{ledger}");
        // The packet derives it the same way.
        let packet = build_context_packet(dir.path(), "ws1", "goal").unwrap();
        assert!(packet.contains("pass"), "{packet}");
    }

    // WS-N27: a repeated withhold (same skip reason) does not grow the evidence.
    #[test]
    fn repeated_skips_record_one_audit_item() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        for _ in 0..3 {
            update_status(
                dir.path(),
                "ws1",
                "goal",
                GoalStatus::Complete,
                "docs only, no runtime command",
            )
            .unwrap();
        }
        let goal = get_goal(dir.path(), "ws1", "goal").unwrap();
        let audits = goal
            .evidence
            .iter()
            .filter(|e| e.kind == GOAL_AUDIT_KIND)
            .count();
        let skips = goal
            .evidence
            .iter()
            .filter(|e| e.kind == GOAL_SKIP_KIND)
            .count();
        assert_eq!(
            audits, 1,
            "identical withhold requests must not grow the audit"
        );
        assert_eq!(skips, 1, "identical skip requests must record one skip");
    }

    // WS-N27: the stored label follows the gate's fold, not the newest step. A
    // red suite followed by a green lint is still `fail`, and the gate agrees.
    #[test]
    fn verification_status_follows_the_fold_not_the_last_step() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        for (command, outcome) in [("cargo test", "failed"), ("cargo clippy", "passed")] {
            append_iteration(
                dir.path(),
                "ws1",
                "goal",
                &GoalIterationAppendRequest {
                    role: "verifier".to_string(),
                    summary: format!("{command} {outcome}"),
                    evidence: vec![GoalEvidence {
                        kind: "test".to_string(),
                        command: command.to_string(),
                        outcome: outcome.to_string(),
                        ..Default::default()
                    }],
                    ..Default::default()
                },
            )
            .unwrap();
        }
        let goal = get_goal(dir.path(), "ws1", "goal").unwrap();
        assert_eq!(goal.verification_status, "fail");
        let err = update_status(dir.path(), "ws1", "goal", GoalStatus::Complete, "").unwrap_err();
        assert!(matches!(err, GoalError::CompletionBlocked(_)));
    }

    // WS-N27: a failed verification step blocks completion outright, even with
    // a skip reason; and a timed-out step is unverified, never a pass.
    #[test]
    fn failed_verification_blocks_completion() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        let req = GoalIterationAppendRequest {
            role: "verifier".to_string(),
            summary: "The suite failed on a regression".to_string(),
            evidence: vec![GoalEvidence {
                kind: "test".to_string(),
                command: "cargo test".to_string(),
                outcome: "failed".to_string(),
                ..Default::default()
            }],
            ..Default::default()
        };
        append_iteration(dir.path(), "ws1", "goal", &req).unwrap();
        let err = update_status(dir.path(), "ws1", "goal", GoalStatus::Complete, "").unwrap_err();
        assert!(matches!(err, GoalError::CompletionBlocked(_)));
        // A skip reason cannot wave a real failure through.
        let err = update_status(
            dir.path(),
            "ws1",
            "goal",
            GoalStatus::Complete,
            "we know it is red",
        )
        .unwrap_err();
        assert!(matches!(err, GoalError::CompletionBlocked(_)));
    }

    #[test]
    fn timed_out_verification_is_unverified_and_blocks_completion() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        let req = GoalIterationAppendRequest {
            role: "verifier".to_string(),
            summary: "The suite timed out before completing".to_string(),
            evidence: vec![GoalEvidence {
                kind: "test".to_string(),
                command: "cargo test".to_string(),
                outcome: "timed_out".to_string(),
                notes: "killed at the 5m budget".to_string(),
                ..Default::default()
            }],
            ..Default::default()
        };
        append_iteration(dir.path(), "ws1", "goal", &req).unwrap();
        let goal = get_goal(dir.path(), "ws1", "goal").unwrap();
        assert_eq!(goal.verification_status, "unverified");
        // A skip alone leaves it blocked; only a human approval completes it.
        let goal = update_status(
            dir.path(),
            "ws1",
            "goal",
            GoalStatus::Complete,
            "ran out of time",
        )
        .unwrap();
        assert_eq!(goal.status, GoalStatus::Blocked);
        assert_eq!(goal.verification_status, "unverified");
    }

    #[test]
    fn completion_gate_passes_with_real_evidence() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        let req = GoalIterationAppendRequest {
            role: "verifier".to_string(),
            summary: "Ran the test suite to completion".to_string(),
            evidence: vec![GoalEvidence {
                kind: "test".to_string(),
                command: "cargo test".to_string(),
                outcome: "pass".to_string(),
                ..Default::default()
            }],
            ..Default::default()
        };
        append_iteration(dir.path(), "ws1", "goal", &req).unwrap();
        let goal = update_status(dir.path(), "ws1", "goal", GoalStatus::Complete, "").unwrap();
        assert_eq!(goal.status, GoalStatus::Complete);
        assert_eq!(goal.verification_status, "pass");
        assert!(!goal.evidence.iter().any(|e| e.kind == GOAL_SKIP_KIND));
    }

    // A later passing rerun of the same command replaces its earlier failure;
    // an unverified step never counts as a pass (the distinct-principal memory
    // quorum and human merge authority are separate and untouched).
    #[test]
    fn verification_verdicts_fold_by_step() {
        let dir = TempDir::new().unwrap();
        create_goal(dir.path(), "ws1", &create_req("Goal", "do the thing well")).unwrap();
        for (outcome, when) in [("failed", "first"), ("passed", "second")] {
            let req = GoalIterationAppendRequest {
                role: "verifier".to_string(),
                summary: format!("{when} run of the suite"),
                evidence: vec![GoalEvidence {
                    kind: "test".to_string(),
                    command: "cargo test".to_string(),
                    outcome: outcome.to_string(),
                    ..Default::default()
                }],
                ..Default::default()
            };
            append_iteration(dir.path(), "ws1", "goal", &req).unwrap();
        }
        let goal = update_status(dir.path(), "ws1", "goal", GoalStatus::Complete, "").unwrap();
        assert_eq!(goal.status, GoalStatus::Complete);
        assert_eq!(goal.verification_status, "pass");
    }

    #[test]
    fn unverifiable_success_evidence_warns() {
        let ev = GoalEvidence {
            kind: "note".to_string(),
            outcome: "success".to_string(),
            ..Default::default()
        };
        let findings = slop::lint_evidence("evidence[0]", &ev);
        assert!(
            findings
                .iter()
                .any(|f| f.code == "unverifiable-success" && f.severity == SlopSeverity::Warning)
        );
    }

    #[test]
    fn ledger_and_context_render_without_panicking() {
        let dir = TempDir::new().unwrap();
        create_goal(
            dir.path(),
            "ws1",
            &create_req("Render", "render the ledger surface"),
        )
        .unwrap();
        let ledger = read_ledger(dir.path(), "ws1", "render").unwrap();
        assert!(ledger.contains("# Goal Ledger: Render"));
        assert!(ledger.contains("Completion Gate"));
        let packet = build_context_packet(dir.path(), "ws1", "render").unwrap();
        assert!(packet.contains("Worker output is proposal/evidence"));
        assert!(packet.contains("opencode-go/deepseek-v4-pro"));
    }

    #[test]
    fn get_missing_goal_is_not_found() {
        let dir = TempDir::new().unwrap();
        assert!(matches!(
            get_goal(dir.path(), "ws1", "nope"),
            Err(GoalError::NotFound(_))
        ));
    }

    #[test]
    fn slop_linter_table() {
        // Each row calls a public lint function and asserts the expected
        // finding codes with their mandated severity.

        enum Op {
            Create {
                objective: &'static str,
            },
            Iter {
                summary: &'static str,
                objective: &'static str,
            },
            Evidence {
                outcome: &'static str,
            },
        }

        struct Row {
            name: &'static str,
            op: Op,
            want: Vec<(&'static str, SlopSeverity)>,
        }

        let rows = [
            // (1) Refusal markers -> Blocking "refusal-marker"
            Row {
                name: "refusal-as-an-ai",
                op: Op::Create {
                    objective: "As an AI, I cannot do this",
                },
                want: vec![("refusal-marker", SlopSeverity::Blocking)],
            },
            Row {
                name: "refusal-i-cannot",
                op: Op::Create {
                    objective: "I cannot help with this task",
                },
                want: vec![("refusal-marker", SlopSeverity::Blocking)],
            },
            // (2) Placeholder markers -> Warning "placeholder-marker"
            Row {
                name: "placeholder-todo",
                op: Op::Create {
                    objective: "TODO: implement something",
                },
                want: vec![("placeholder-marker", SlopSeverity::Warning)],
            },
            Row {
                name: "placeholder-tbd",
                op: Op::Create {
                    objective: "tbd later discussion",
                },
                want: vec![("placeholder-marker", SlopSeverity::Warning)],
            },
            Row {
                name: "placeholder-lorem-ipsum",
                op: Op::Create {
                    objective: "Lorem ipsum dolor sit",
                },
                want: vec![("placeholder-marker", SlopSeverity::Warning)],
            },
            // (3) Evidence pass/ok with no command/path/url -> Warning
            Row {
                name: "unverifiable-pass",
                op: Op::Evidence { outcome: "pass" },
                want: vec![("unverifiable-success", SlopSeverity::Warning)],
            },
            Row {
                name: "unverifiable-ok",
                op: Op::Evidence { outcome: "ok" },
                want: vec![("unverifiable-success", SlopSeverity::Warning)],
            },
            // (4) Summary equals objective -> Warning
            Row {
                name: "summary-echoes-objective",
                op: Op::Iter {
                    summary: "build the goal cli",
                    objective: "build the goal cli",
                },
                want: vec![("summary-echoes-objective", SlopSeverity::Warning)],
            },
            // (5) Empty/whitespace required summary -> Blocking
            Row {
                name: "empty-required-empty",
                op: Op::Iter {
                    summary: "",
                    objective: "do the thing",
                },
                want: vec![("empty-required", SlopSeverity::Blocking)],
            },
            Row {
                name: "empty-required-whitespace",
                op: Op::Iter {
                    summary: "   ",
                    objective: "do the thing",
                },
                want: vec![("empty-required", SlopSeverity::Blocking)],
            },
        ];

        for row in &rows {
            let findings: Vec<slop::SlopFinding> = match &row.op {
                Op::Create { objective } => slop::lint_create("Test", objective, &[]).findings,
                Op::Iter { summary, objective } => {
                    let req = GoalIterationAppendRequest {
                        summary: summary.to_string(),
                        ..Default::default()
                    };
                    slop::lint_iteration(&req, objective).findings
                }
                Op::Evidence { outcome } => {
                    let ev = GoalEvidence {
                        kind: "test".to_string(),
                        outcome: outcome.to_string(),
                        ..Default::default()
                    };
                    slop::lint_evidence("evidence[0]", &ev)
                }
            };
            for (code, severity) in &row.want {
                assert!(
                    findings
                        .iter()
                        .any(|f| f.code == *code && f.severity == *severity),
                    "[{}] expected finding ({code}, {severity:?}) not in {findings:?}",
                    row.name,
                );
            }
        }
    }
}
