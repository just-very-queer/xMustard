use chrono::Utc;
use roxmltree::Document;
use serde::{Deserialize, Serialize};
use sha1::{Digest, Sha1};
use std::fs;
use std::io::Read;
use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::thread;
use std::time::{Duration, Instant};

/// Per-stream capture bound: keep the first HEAD and last TAIL bytes of each pipe, so a
/// command that emits gigabytes (a runaway test) uses ~constant memory instead of being
/// buffered whole. The head keeps the failure's start, the tail keeps the summary line.
const CAPTURE_HEAD_BYTES: usize = 48 * 1024;
const CAPTURE_TAIL_BYTES: usize = 16 * 1024;
/// How long a timed-out group gets to exit on SIGTERM before we escalate to SIGKILL.
const TERM_GRACE: Duration = Duration::from_secs(3);

/// boundedCapture keeps a fixed head + a rolling tail of a byte stream in O(1) memory,
/// recording the true total and whether anything in the middle was dropped.
struct BoundedCapture {
    head: Vec<u8>,
    tail: std::collections::VecDeque<u8>,
    total: u64,
}

impl BoundedCapture {
    fn new() -> Self {
        BoundedCapture {
            head: Vec::with_capacity(CAPTURE_HEAD_BYTES.min(8 * 1024)),
            tail: std::collections::VecDeque::new(),
            total: 0,
        }
    }

    fn push(&mut self, chunk: &[u8]) {
        self.total += chunk.len() as u64;
        let mut rest = chunk;
        if self.head.len() < CAPTURE_HEAD_BYTES {
            let take = (CAPTURE_HEAD_BYTES - self.head.len()).min(rest.len());
            self.head.extend_from_slice(&rest[..take]);
            rest = &rest[take..];
        }
        if rest.is_empty() {
            return;
        }
        // append to the rolling tail, then trim it back down to CAPTURE_TAIL_BYTES.
        if rest.len() >= CAPTURE_TAIL_BYTES {
            self.tail.clear();
            self.tail.extend(&rest[rest.len() - CAPTURE_TAIL_BYTES..]);
        } else {
            let overflow = (self.tail.len() + rest.len()).saturating_sub(CAPTURE_TAIL_BYTES);
            if overflow > 0 {
                self.tail.drain(..overflow);
            }
            self.tail.extend(rest);
        }
    }

    fn into_bytes(self) -> Vec<u8> {
        let captured = self.head.len() as u64 + self.tail.len() as u64;
        let mut out = self.head;
        if self.total > captured {
            out.extend_from_slice(
                format!(
                    "\n...[dropped {} bytes of {} total]\n",
                    self.total - captured,
                    self.total
                )
                .as_bytes(),
            );
        }
        out.extend(self.tail);
        out
    }
}

/// Reads a pipe to EOF into a BoundedCapture (O(1) memory regardless of volume).
fn spawn_bounded_reader<R: Read + Send + 'static>(
    mut pipe: Option<R>,
) -> thread::JoinHandle<Vec<u8>> {
    thread::spawn(move || {
        let mut cap = BoundedCapture::new();
        if let Some(p) = pipe.as_mut() {
            let mut buf = [0u8; 64 * 1024];
            loop {
                match p.read(&mut buf) {
                    Ok(0) => break,
                    Ok(n) => cap.push(&buf[..n]),
                    Err(_) => break,
                }
            }
        }
        cap.into_bytes()
    })
}

/// Sends `sig` to the child's whole PROCESS GROUP (the child is the group leader, so the
/// pgid equals its pid) — so grandchildren that inherited the pipes are signalled too. On
/// non-unix this degrades to a no-op (the caller's child.kill() handles the direct child).
#[cfg(unix)]
fn signal_child_group(pid: u32, sig: rustix::process::Signal) {
    use rustix::process::{Pid, kill_process_group};
    if let Some(p) = Pid::from_raw(pid as i32) {
        let _ = kill_process_group(p, sig);
    }
}
#[cfg(not(unix))]
fn signal_child_group(_pid: u32, _sig: ()) {}

/// Run a spawned child to completion (or timeout), draining stdout+stderr on dedicated
/// threads into BOUNDED head+tail captures from the start. Two hazards are closed here:
/// (1) without concurrent draining a child that writes past the ~64 KiB pipe buffer
/// deadlocks against a parent waiting for exit (XM-NEW-015); (2) on timeout, killing only
/// the direct child leaves a GRANDCHILD holding the pipe write-ends open, so the reader
/// threads never see EOF and join() hangs forever — so we TERM then KILL the whole process
/// GROUP, which reaps grandchildren and closes the pipes. Returns
/// (exit_code, success, timed_out, stdout, stderr); the captures are bounded, not whole.
fn drain_child_with_timeout(
    mut child: Child,
    timeout: Duration,
    started_at: Instant,
) -> std::io::Result<(Option<i32>, bool, bool, Vec<u8>, Vec<u8>)> {
    let pid = child.id();
    let out_handle = spawn_bounded_reader(child.stdout.take());
    let err_handle = spawn_bounded_reader(child.stderr.take());

    let mut timed_out = false;
    let status = loop {
        if let Some(status) = child.try_wait()? {
            break status;
        }
        if started_at.elapsed() >= timeout {
            timed_out = true;
            break terminate_group_and_reap(&mut child, pid)?;
        }
        thread::sleep(Duration::from_millis(50));
    };
    // Force-close the process group even on a NORMAL child exit: if the command exited
    // but left a GRANDCHILD holding our pipe write-ends open, the bounded readers would
    // never see EOF and join() would hang forever. Killing the (leader-vacated) group
    // reaps any such orphan so the pipes close. No-op when the group is already empty.
    #[cfg(unix)]
    signal_child_group(pid, rustix::process::Signal::KILL);
    // every pipe write-end is now closed, so the bounded readers reach EOF and join.
    let stdout = out_handle.join().unwrap_or_default();
    let stderr = err_handle.join().unwrap_or_default();
    Ok((status.code(), status.success(), timed_out, stdout, stderr))
}

/// Escalating termination of a timed-out child's process group: SIGTERM the group, give
/// it TERM_GRACE to exit cleanly, then SIGKILL the group and reap. Returns the reaped
/// status. Always reaps exactly once (no double-wait).
fn terminate_group_and_reap(
    child: &mut Child,
    pid: u32,
) -> std::io::Result<std::process::ExitStatus> {
    #[cfg(unix)]
    {
        signal_child_group(pid, rustix::process::Signal::TERM);
    }
    #[cfg(not(unix))]
    {
        let _ = pid;
        let _ = child.kill();
    }
    let deadline = Instant::now() + TERM_GRACE;
    loop {
        if let Some(status) = child.try_wait()? {
            return Ok(status);
        }
        if Instant::now() >= deadline {
            #[cfg(unix)]
            {
                signal_child_group(pid, rustix::process::Signal::KILL);
            }
            let _ = child.kill(); // also signal the direct child as a backstop
            return child.wait();
        }
        thread::sleep(Duration::from_millis(50));
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct RustCoverageResult {
    pub result_id: String,
    pub workspace_id: String,
    pub run_id: Option<String>,
    pub issue_id: Option<String>,
    pub line_coverage: f64,
    pub branch_coverage: Option<f64>,
    pub function_coverage: Option<f64>,
    pub lines_covered: usize,
    pub lines_total: usize,
    pub branches_covered: Option<usize>,
    pub branches_total: Option<usize>,
    pub files_covered: usize,
    pub files_total: usize,
    pub uncovered_files: Vec<String>,
    pub format: String,
    pub raw_report_path: Option<String>,
    pub created_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RustManagedCommandResult {
    pub command: String,
    pub cwd: String,
    pub exit_code: Option<i32>,
    pub success: bool,
    pub timed_out: bool,
    /// The step's closed outcome: `pass` only on a zero exit, `fail` on a
    /// non-zero exit, `unverified` when it timed out (never a pass).
    #[serde(default)]
    pub outcome: VerificationOutcome,
    pub duration_ms: u64,
    pub stdout_excerpt: String,
    pub stderr_excerpt: String,
    pub created_at: String,
}

pub type RustVerificationCommandResult = RustManagedCommandResult;

/// The closed verification outcome every required step reports (WS-N27,
/// OQ-N27 default: a skip or timeout is unverified and is never promoted).
/// A step's result is `pass` only when its command ran and exited zero; a
/// failed command is `fail`; a step that did not run to a decisive result
/// (timed out, could not start, missing or unreadable evidence) is
/// `unverified`. `unverified` is below both `pass` and `fail` at every gate:
/// it never counts as a pass and never promotes.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum VerificationOutcome {
    Pass,
    Fail,
    Unverified,
}

impl VerificationOutcome {
    pub fn as_str(self) -> &'static str {
        match self {
            VerificationOutcome::Pass => "pass",
            VerificationOutcome::Fail => "fail",
            VerificationOutcome::Unverified => "unverified",
        }
    }

    /// Only a decisive pass promotes; fail and unverified both withhold it.
    pub fn is_pass(self) -> bool {
        self == VerificationOutcome::Pass
    }
}

impl Default for VerificationOutcome {
    /// A record written before the outcome existed has no pass/fail decision, so
    /// it reads as `unverified`: an absent outcome never counts as a pass.
    fn default() -> Self {
        VerificationOutcome::Unverified
    }
}

/// Classify one managed command's result. A timeout is `unverified` even when
/// the killed child happened to report a non-zero status: the step did not run
/// to a decisive result, so it proves neither a pass nor a failure.
pub fn classify_managed_command(result: &RustManagedCommandResult) -> VerificationOutcome {
    if result.timed_out {
        return VerificationOutcome::Unverified;
    }
    if result.success {
        VerificationOutcome::Pass
    } else {
        VerificationOutcome::Fail
    }
}

/// Fold two step outcomes into a profile outcome: any `unverified` step keeps the
/// whole unverified (it can never be read as a pass), any `fail` step is a fail,
/// and only two passes are a pass. `unverified` outranks `fail` so a timeout is
/// never reported as a decisive failure.
pub fn combine_outcomes(
    left: VerificationOutcome,
    right: VerificationOutcome,
) -> VerificationOutcome {
    use VerificationOutcome::{Fail, Pass, Unverified};
    match (left, right) {
        (Unverified, _) | (_, Unverified) => Unverified,
        (Fail, _) | (_, Fail) => Fail,
        (Pass, Pass) => Pass,
    }
}

const VERIFICATION_COMMAND_EXCERPT_LIMIT: usize = 4_000;
/// A managed command's excerpt holds the whole bounded capture: the head, the
/// dropped-bytes marker and the tail. At exactly HEAD + TAIL the marker pushed the last
/// bytes of the tail (a failure summary, for why_failed) out of the excerpt.
const MANAGED_COMMAND_EXCERPT_LIMIT: usize = CAPTURE_HEAD_BYTES + CAPTURE_TAIL_BYTES + 256;

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RustVerificationProfileInput {
    pub profile_id: String,
    pub workspace_id: String,
    pub name: String,
    pub description: String,
    pub test_command: String,
    pub coverage_command: Option<String>,
    pub coverage_report_path: Option<String>,
    pub coverage_format: String,
    pub max_runtime_seconds: u64,
    pub retry_count: u64,
    pub source_paths: Vec<String>,
    pub built_in: bool,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct RustVerificationProfileResult {
    pub profile_id: String,
    pub workspace_id: String,
    pub attempts: Vec<RustVerificationCommandResult>,
    pub attempt_count: usize,
    pub success: bool,
    /// The profile's overall outcome, the latest attempt's unless the coverage
    /// command demotes it: `pass` only when every required step passed,
    /// `unverified` when the decisive step timed out, else `fail`.
    #[serde(default)]
    pub outcome: VerificationOutcome,
    pub coverage_command_result: Option<RustVerificationCommandResult>,
    pub coverage_result: Option<RustCoverageResult>,
    pub coverage_report_path: Option<String>,
    pub created_at: String,
}

pub fn run_managed_command(
    workspace_root: &Path,
    command_args: &[String],
    timeout_seconds: u64,
) -> Result<RustManagedCommandResult, std::io::Error> {
    let Some(program) = command_args.first() else {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidInput,
            "managed command args cannot be empty",
        ));
    };
    let display_command = format_command_preview(command_args);
    run_managed_command_with_program(
        workspace_root,
        &display_command,
        program,
        &command_args[1..],
        timeout_seconds,
        MANAGED_COMMAND_EXCERPT_LIMIT,
    )
}

pub fn run_verification_command(
    workspace_root: &Path,
    command: &str,
    timeout_seconds: u64,
) -> Result<RustVerificationCommandResult, std::io::Error> {
    let command_args = verification_shell_command_args(command);
    let program = command_args
        .first()
        .expect("verification shell command should always include a program");
    run_managed_command_with_program(
        workspace_root,
        command,
        program,
        &command_args[1..],
        timeout_seconds,
        VERIFICATION_COMMAND_EXCERPT_LIMIT,
    )
}

fn run_managed_command_with_program(
    workspace_root: &Path,
    display_command: &str,
    program: &str,
    args: &[String],
    timeout_seconds: u64,
    excerpt_limit: usize,
) -> Result<RustManagedCommandResult, std::io::Error> {
    let mut managed_command = Command::new(program);
    managed_command.args(args);
    // One environment policy for every run-* child (WS-21B): the daemon's environment
    // minus its own configuration (every XMUSTARD_* variable) and every variable that is
    // or holds a credential. The child is started with an explicitly built environment,
    // never an inherited one, so the policy holds whichever Go caller started it
    // (why_failed, the platform planner, the runtime probe). See childenv.rs.
    managed_command.env_clear();
    managed_command.envs(crate::childenv::inherited());
    // Put the child in its OWN process group (pgid = child pid) so a timeout can signal
    // the whole tree — the child AND any grandchildren that inherited the pipes — rather
    // than orphaning a grandchild that keeps the pipes open and hangs the readers.
    #[cfg(unix)]
    {
        use std::os::unix::process::CommandExt;
        managed_command.process_group(0);
    }
    let resolved_cwd = workspace_root
        .canonicalize()
        .unwrap_or_else(|_| workspace_root.to_path_buf());
    let started_at = Instant::now();
    let timeout = Duration::from_secs(timeout_seconds.max(1));

    // A spawn failure here is NOT_STARTED: the command never ran. It is not an I/O
    // error the caller has to interpret — a step that could not start is exactly the
    // `unverified` outcome WS-N27 defines — so the result records it with
    // `timed_out: false`, `success: false` and a stderr excerpt explaining why.
    let child = match managed_command
        .current_dir(&resolved_cwd)
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
    {
        Ok(child) => child,
        Err(err) => {
            return Ok(build_unstarted_command_result(
                display_command,
                &resolved_cwd,
                started_at.elapsed(),
                &format!("could not start the command: {err}"),
            ));
        }
    };

    let (code, success, timed_out, stdout, stderr) =
        drain_child_with_timeout(child, timeout, started_at)?;
    Ok(build_managed_command_result(
        display_command,
        &resolved_cwd,
        code,
        success && !timed_out,
        timed_out,
        started_at.elapsed(),
        String::from_utf8_lossy(&stdout).as_ref(),
        String::from_utf8_lossy(&stderr).as_ref(),
        excerpt_limit,
    ))
}

pub fn run_verification_profile(
    workspace_root: &Path,
    profile: &RustVerificationProfileInput,
    run_id: Option<&str>,
    issue_id: Option<&str>,
) -> Result<RustVerificationProfileResult, std::io::Error> {
    let mut attempts = Vec::new();
    let max_attempts = (profile.retry_count as usize).saturating_add(1).max(1);
    for _ in 0..max_attempts {
        let attempt = run_verification_command(
            workspace_root,
            &profile.test_command,
            profile.max_runtime_seconds.max(1),
        )?;
        let attempt_success = attempt.success;
        let attempt_timed_out = attempt.timed_out;
        attempts.push(attempt);
        if attempt_success {
            break;
        }
        // A timed-out attempt is STARTED_UNKNOWN: the command began and may have applied a
        // partial side effect before we killed its group, so re-running it could double
        // that effect. Never repeat a possibly-started command — stop retrying on timeout.
        if attempt_timed_out {
            break;
        }
    }

    let mut coverage_command_result = None;
    let mut coverage_result = None;
    let mut coverage_missing = false;
    let resolved_report_path =
        resolve_report_path(workspace_root, profile.coverage_report_path.as_deref());

    let test_success = attempts.last().map(|item| item.success).unwrap_or(false);
    if test_success {
        if let Some(command) = profile.coverage_command.as_deref() {
            coverage_command_result = Some(run_verification_command(
                workspace_root,
                command,
                profile.max_runtime_seconds.max(1),
            )?);
        }

        let coverage_ok = coverage_command_result
            .as_ref()
            .map(|item| item.success)
            .unwrap_or(true);
        // A configured coverage report is a required piece of evidence: when the file
        // is absent or unreadable the profile's outcome is `unverified`, never a
        // pass, because a missing report proves nothing (WS-N27).
        if coverage_ok && let Some(report_path) = resolved_report_path.as_ref() {
            if report_path.exists() {
                coverage_result = Some(parse_coverage_file(
                    report_path,
                    &profile.workspace_id,
                    run_id,
                    issue_id,
                )?);
            } else {
                coverage_missing = true;
            }
        }
    }

    let overall_success = test_success
        && coverage_command_result
            .as_ref()
            .map(|item| item.success)
            .unwrap_or(true);

    // The aggregate outcome folds every required step's own outcome: any
    // unverified step (a timeout, a step that could not start, or a configured
    // coverage report that is missing) keeps the whole profile unverified, and only
    // all-pass is a pass (WS-N27).
    let mut outcome = attempts
        .last()
        .map(|item| item.outcome)
        .unwrap_or(VerificationOutcome::Unverified);
    if let Some(coverage) = coverage_command_result.as_ref() {
        outcome = combine_outcomes(outcome, coverage.outcome);
    }
    if coverage_missing {
        outcome = combine_outcomes(outcome, VerificationOutcome::Unverified);
    }
    if outcome.is_pass() && !overall_success {
        outcome = VerificationOutcome::Fail;
    }

    Ok(RustVerificationProfileResult {
        profile_id: profile.profile_id.clone(),
        workspace_id: profile.workspace_id.clone(),
        attempt_count: attempts.len(),
        attempts,
        success: overall_success,
        outcome,
        coverage_command_result,
        coverage_result,
        coverage_report_path: resolved_report_path.map(|path| path.to_string_lossy().to_string()),
        created_at: Utc::now().to_rfc3339(),
    })
}

pub fn parse_lcov_file(
    report_path: &Path,
    workspace_id: &str,
    run_id: Option<&str>,
    issue_id: Option<&str>,
) -> Result<RustCoverageResult, std::io::Error> {
    let content = fs::read_to_string(report_path)?;
    Ok(parse_lcov_content(
        &content,
        workspace_id,
        run_id,
        issue_id,
        report_path.to_string_lossy().as_ref(),
    ))
}

pub fn parse_cobertura_file(
    report_path: &Path,
    workspace_id: &str,
    run_id: Option<&str>,
    issue_id: Option<&str>,
) -> Result<RustCoverageResult, std::io::Error> {
    let content = fs::read_to_string(report_path)?;
    Ok(parse_cobertura_content(
        &content,
        workspace_id,
        run_id,
        issue_id,
        report_path.to_string_lossy().as_ref(),
    ))
}

pub fn parse_istanbul_file(
    report_path: &Path,
    workspace_id: &str,
    run_id: Option<&str>,
    issue_id: Option<&str>,
) -> Result<RustCoverageResult, std::io::Error> {
    let content = fs::read_to_string(report_path)?;
    Ok(parse_istanbul_content(
        &content,
        workspace_id,
        run_id,
        issue_id,
        report_path.to_string_lossy().as_ref(),
    ))
}

pub fn parse_coverage_file(
    report_path: &Path,
    workspace_id: &str,
    run_id: Option<&str>,
    issue_id: Option<&str>,
) -> Result<RustCoverageResult, std::io::Error> {
    let extension = report_path
        .extension()
        .and_then(|ext| ext.to_str())
        .unwrap_or_default();
    match extension {
        "xml" => parse_cobertura_file(report_path, workspace_id, run_id, issue_id),
        "json" => parse_istanbul_file(report_path, workspace_id, run_id, issue_id),
        "csv" | "txt" | "info" | "" => parse_lcov_file(report_path, workspace_id, run_id, issue_id),
        _ => Ok(empty_coverage_result(
            workspace_id,
            run_id,
            issue_id,
            "unknown",
            report_path.to_string_lossy().as_ref(),
        )),
    }
}

pub fn parse_lcov_content(
    content: &str,
    workspace_id: &str,
    run_id: Option<&str>,
    issue_id: Option<&str>,
    report_path: &str,
) -> RustCoverageResult {
    let mut lines_covered = 0usize;
    let mut lines_total = 0usize;
    let mut files_covered = 0usize;
    let mut files_total = 0usize;
    let mut uncovered: Vec<String> = Vec::new();

    let mut current_file = String::new();
    let mut file_hit = 0usize;
    let mut file_total = 0usize;

    for raw_line in content.lines() {
        let line = raw_line.trim();
        if let Some(rest) = line.strip_prefix("SF:") {
            finalize_lcov_file(
                &mut current_file,
                &mut file_hit,
                &mut file_total,
                &mut files_total,
                &mut lines_covered,
                &mut lines_total,
                &mut files_covered,
                &mut uncovered,
            );
            current_file = rest.to_string();
        } else if let Some(rest) = line.strip_prefix("DA:") {
            let parts: Vec<&str> = rest.split(',').collect();
            if parts.len() >= 2 {
                file_total += 1;
                if parts[1].parse::<i64>().ok().unwrap_or(0) > 0 {
                    file_hit += 1;
                }
            }
        } else if line == "end_of_record" {
            finalize_lcov_file(
                &mut current_file,
                &mut file_hit,
                &mut file_total,
                &mut files_total,
                &mut lines_covered,
                &mut lines_total,
                &mut files_covered,
                &mut uncovered,
            );
        }
    }

    let line_coverage = if lines_total > 0 {
        ((lines_covered as f64 / lines_total as f64) * 10000.0).round() / 100.0
    } else {
        0.0
    };

    RustCoverageResult {
        result_id: coverage_result_id(workspace_id, run_id, issue_id, report_path),
        workspace_id: workspace_id.to_string(),
        run_id: run_id.map(|value| value.to_string()),
        issue_id: issue_id.map(|value| value.to_string()),
        line_coverage,
        branch_coverage: None,
        function_coverage: None,
        lines_covered,
        lines_total,
        branches_covered: None,
        branches_total: None,
        files_covered,
        files_total,
        uncovered_files: uncovered.into_iter().take(50).collect(),
        format: "lcov".to_string(),
        raw_report_path: Some(report_path.to_string()),
        created_at: Utc::now().to_rfc3339(),
    }
}

pub fn parse_cobertura_content(
    content: &str,
    workspace_id: &str,
    run_id: Option<&str>,
    issue_id: Option<&str>,
    report_path: &str,
) -> RustCoverageResult {
    let document = match Document::parse(content) {
        Ok(document) => document,
        Err(_) => {
            return empty_coverage_result(workspace_id, run_id, issue_id, "cobertura", report_path);
        }
    };

    let root = document.root_element();
    let line_rate = root
        .attribute("line-rate")
        .and_then(|value| value.parse::<f64>().ok())
        .unwrap_or(0.0);
    let branch_rate = root
        .attribute("branch-rate")
        .and_then(|value| value.parse::<f64>().ok());

    let mut lines_covered = 0usize;
    let mut lines_total = 0usize;
    let mut files_covered = 0usize;
    let mut files_total = 0usize;
    let mut uncovered: Vec<String> = Vec::new();

    for class_node in root.descendants().filter(|node| node.has_tag_name("class")) {
        files_total += 1;
        let file_name = class_node
            .attribute("filename")
            .unwrap_or_default()
            .to_string();
        let mut class_lines = 0usize;
        let mut class_total = 0usize;
        for line_node in class_node
            .descendants()
            .filter(|node| node.has_tag_name("line"))
        {
            let hits = line_node
                .attribute("hits")
                .and_then(|value| value.parse::<i64>().ok())
                .unwrap_or(0);
            class_total += 1;
            if hits > 0 {
                class_lines += 1;
            }
        }
        lines_covered += class_lines;
        lines_total += class_total;
        if class_lines > 0 {
            files_covered += 1;
        } else if !file_name.is_empty() {
            uncovered.push(file_name);
        }
    }

    RustCoverageResult {
        result_id: coverage_result_id(workspace_id, run_id, issue_id, report_path),
        workspace_id: workspace_id.to_string(),
        run_id: run_id.map(|value| value.to_string()),
        issue_id: issue_id.map(|value| value.to_string()),
        line_coverage: round_percent(line_rate * 100.0),
        branch_coverage: branch_rate.map(|value| round_percent(value * 100.0)),
        function_coverage: None,
        lines_covered,
        lines_total,
        branches_covered: None,
        branches_total: None,
        files_covered,
        files_total,
        uncovered_files: uncovered.into_iter().take(50).collect(),
        format: "cobertura".to_string(),
        raw_report_path: Some(report_path.to_string()),
        created_at: Utc::now().to_rfc3339(),
    }
}

pub fn parse_istanbul_content(
    content: &str,
    workspace_id: &str,
    run_id: Option<&str>,
    issue_id: Option<&str>,
    report_path: &str,
) -> RustCoverageResult {
    let payload: serde_json::Value = match serde_json::from_str(content) {
        Ok(payload) => payload,
        Err(_) => {
            return empty_coverage_result(workspace_id, run_id, issue_id, "istanbul", report_path);
        }
    };

    let source_files = payload
        .get("source_files")
        .or_else(|| payload.get("coverage"))
        .cloned()
        .unwrap_or(serde_json::Value::Null);

    let normalized_source_files: Vec<serde_json::Value> = match source_files {
        serde_json::Value::Array(items) => items,
        serde_json::Value::Object(map) => map
            .into_iter()
            .map(|(path, mut value)| {
                if let serde_json::Value::Object(ref mut inner) = value {
                    inner.insert("path".to_string(), serde_json::Value::String(path));
                }
                value
            })
            .collect(),
        _ => Vec::new(),
    };

    let mut total_lines = 0usize;
    let mut covered_lines = 0usize;
    let mut files_covered = 0usize;
    let mut files_total = 0usize;
    let mut uncovered: Vec<String> = Vec::new();

    for source_file in normalized_source_files {
        let Some(file_obj) = source_file.as_object() else {
            continue;
        };
        files_total += 1;
        let file_path = file_obj
            .get("path")
            .or_else(|| file_obj.get("file"))
            .and_then(|value| value.as_str())
            .unwrap_or_default()
            .to_string();
        let statement_data = file_obj
            .get("s")
            .or_else(|| file_obj.get("statementMap"))
            .and_then(|value| value.as_object());
        let Some(statement_data) = statement_data else {
            continue;
        };

        let total_count = statement_data.len();
        let hit_count = statement_data
            .values()
            .filter(|value| match value {
                serde_json::Value::Number(number) => number.as_i64().unwrap_or(0) > 0,
                serde_json::Value::Object(inner) => inner
                    .get("executed")
                    .and_then(|flag| flag.as_bool())
                    .unwrap_or(false),
                _ => false,
            })
            .count();

        if total_count > 0 {
            total_lines += total_count;
            covered_lines += hit_count;
            if hit_count > 0 {
                files_covered += 1;
            } else {
                uncovered.push(file_path);
            }
        }
    }

    RustCoverageResult {
        result_id: coverage_result_id(workspace_id, run_id, issue_id, report_path),
        workspace_id: workspace_id.to_string(),
        run_id: run_id.map(|value| value.to_string()),
        issue_id: issue_id.map(|value| value.to_string()),
        line_coverage: if total_lines > 0 {
            round_percent((covered_lines as f64 / total_lines as f64) * 100.0)
        } else {
            0.0
        },
        branch_coverage: None,
        function_coverage: None,
        lines_covered: covered_lines,
        lines_total: total_lines,
        branches_covered: None,
        branches_total: None,
        files_covered,
        files_total,
        uncovered_files: uncovered.into_iter().take(50).collect(),
        format: "istanbul".to_string(),
        raw_report_path: Some(report_path.to_string()),
        created_at: Utc::now().to_rfc3339(),
    }
}

fn finalize_lcov_file(
    current_file: &mut String,
    file_hit: &mut usize,
    file_total: &mut usize,
    files_total: &mut usize,
    lines_covered: &mut usize,
    lines_total: &mut usize,
    files_covered: &mut usize,
    uncovered: &mut Vec<String>,
) {
    if current_file.is_empty() {
        return;
    }
    *files_total += 1;
    *lines_covered += *file_hit;
    *lines_total += *file_total;
    if *file_hit > 0 {
        *files_covered += 1;
    } else {
        uncovered.push(current_file.clone());
    }
    current_file.clear();
    *file_hit = 0;
    *file_total = 0;
}

fn coverage_result_id(
    workspace_id: &str,
    run_id: Option<&str>,
    issue_id: Option<&str>,
    report_path: &str,
) -> String {
    let mut hasher = Sha1::new();
    hasher.update(workspace_id);
    hasher.update(run_id.unwrap_or_default());
    hasher.update(issue_id.unwrap_or_default());
    hasher.update(report_path);
    hasher.update(Utc::now().to_rfc3339());
    format!("cov_{:x}", hasher.finalize())[0..16].to_string()
}

fn round_percent(value: f64) -> f64 {
    (value * 100.0).round() / 100.0
}

fn build_managed_command_result(
    command: &str,
    cwd: &Path,
    exit_code: Option<i32>,
    success: bool,
    timed_out: bool,
    duration: Duration,
    stdout: &str,
    stderr: &str,
    excerpt_limit: usize,
) -> RustManagedCommandResult {
    let outcome = if timed_out {
        VerificationOutcome::Unverified
    } else if success {
        VerificationOutcome::Pass
    } else {
        VerificationOutcome::Fail
    };
    RustManagedCommandResult {
        command: command.to_string(),
        cwd: cwd.to_string_lossy().to_string(),
        exit_code,
        success,
        timed_out,
        outcome,
        duration_ms: duration.as_millis().min(u128::from(u64::MAX)) as u64,
        stdout_excerpt: truncate_excerpt(stdout, excerpt_limit),
        stderr_excerpt: truncate_excerpt(stderr, excerpt_limit),
        created_at: Utc::now().to_rfc3339(),
    }
}

/// A step whose program could not start: the command never ran, so the result is
/// `unverified` (never a pass or a decisive fail) and carries the reason in its
/// stderr excerpt. `timed_out` stays false because nothing was started to time out.
fn build_unstarted_command_result(
    command: &str,
    cwd: &Path,
    duration: Duration,
    reason: &str,
) -> RustManagedCommandResult {
    RustManagedCommandResult {
        command: command.to_string(),
        cwd: cwd.to_string_lossy().to_string(),
        exit_code: None,
        success: false,
        timed_out: false,
        outcome: VerificationOutcome::Unverified,
        duration_ms: duration.as_millis().min(u128::from(u64::MAX)) as u64,
        stdout_excerpt: String::new(),
        stderr_excerpt: truncate_excerpt(reason, MANAGED_COMMAND_EXCERPT_LIMIT),
        created_at: Utc::now().to_rfc3339(),
    }
}

fn format_command_preview(command_args: &[String]) -> String {
    command_args.join(" ")
}

fn verification_shell_command_args(command: &str) -> Vec<String> {
    if cfg!(target_os = "windows") {
        vec!["cmd".to_string(), "/C".to_string(), command.to_string()]
    } else {
        vec!["sh".to_string(), "-lc".to_string(), command.to_string()]
    }
}

fn truncate_excerpt(text: &str, limit: usize) -> String {
    if text.len() <= limit {
        return text.to_string();
    }
    // Back up to a UTF-8 char boundary so we never slice through a multibyte sequence
    // (a raw &text[..limit] panics on a non-boundary). The boundary is <= limit, so the
    // result still respects the cap.
    let mut end = limit;
    while end > 0 && !text.is_char_boundary(end) {
        end -= 1;
    }
    let omitted = text.len() - end;
    format!("{}\n...[truncated {} chars]", &text[..end], omitted)
}

fn resolve_report_path(
    workspace_root: &Path,
    report_path: Option<&str>,
) -> Option<std::path::PathBuf> {
    let report_path = report_path?;
    let candidate = Path::new(report_path);
    if candidate.is_absolute() {
        return Some(candidate.to_path_buf());
    }
    Some(workspace_root.join(candidate))
}

fn empty_coverage_result(
    workspace_id: &str,
    run_id: Option<&str>,
    issue_id: Option<&str>,
    format: &str,
    report_path: &str,
) -> RustCoverageResult {
    RustCoverageResult {
        result_id: coverage_result_id(workspace_id, run_id, issue_id, report_path),
        workspace_id: workspace_id.to_string(),
        run_id: run_id.map(|value| value.to_string()),
        issue_id: issue_id.map(|value| value.to_string()),
        line_coverage: 0.0,
        branch_coverage: None,
        function_coverage: None,
        lines_covered: 0,
        lines_total: 0,
        branches_covered: None,
        branches_total: None,
        files_covered: 0,
        files_total: 0,
        uncovered_files: Vec::new(),
        format: format.to_string(),
        raw_report_path: Some(report_path.to_string()),
        created_at: Utc::now().to_rfc3339(),
    }
}

#[cfg(test)]
mod tests {
    use super::{
        RustVerificationProfileInput, VerificationOutcome, classify_managed_command,
        combine_outcomes, parse_cobertura_content, parse_istanbul_content, parse_lcov_content,
        run_managed_command, run_verification_command, run_verification_profile, truncate_excerpt,
    };
    use chrono::Utc;
    use std::time::{Duration, Instant};
    use tempfile::TempDir;

    // A command that writes far more than the OS pipe buffer (~64 KiB) before exiting
    // must still complete (concurrently drained), not be spuriously killed at the
    // timeout — XM-NEW-015.
    #[cfg(unix)]
    #[test]
    fn verbose_command_does_not_deadlock_or_timeout() {
        let dir = TempDir::new().unwrap();
        let args = vec![
            "sh".to_string(),
            "-c".to_string(),
            // ~50k lines (~hundreds of KiB) — well past the pipe buffer.
            "i=0; while [ $i -lt 50000 ]; do echo \"line $i padding padding\"; i=$((i+1)); done"
                .to_string(),
        ];
        let res = run_managed_command(dir.path(), &args, 20).expect("run");
        assert!(res.success, "verbose command should succeed: {:?}", res);
        assert!(
            !res.timed_out,
            "verbose command must not be killed by the timeout"
        );
        assert!(
            res.stdout_excerpt.contains("line 0"),
            "stdout should be captured"
        );
    }

    #[test]
    fn parses_lcov_content() {
        let result = parse_lcov_content(
            "SF:src/app.py\nDA:1,1\nDA:2,0\nend_of_record\nSF:src/empty.py\nDA:1,0\nend_of_record\n",
            "workspace-1",
            Some("run-1"),
            Some("issue-1"),
            "coverage.info",
        );

        assert_eq!(result.format, "lcov");
        assert_eq!(result.lines_covered, 1);
        assert_eq!(result.lines_total, 3);
        assert_eq!(result.files_covered, 1);
        assert_eq!(result.files_total, 2);
        assert_eq!(result.uncovered_files, vec!["src/empty.py".to_string()]);
        assert_eq!(result.line_coverage, 33.33);
    }

    #[test]
    fn parses_cobertura_content() {
        let result = parse_cobertura_content(
            r#"<coverage line-rate="0.5" branch-rate="0.25"><packages><package><classes><class filename="src/app.py"><lines><line number="1" hits="1"/><line number="2" hits="0"/></lines></class><class filename="src/empty.py"><lines><line number="1" hits="0"/></lines></class></classes></package></packages></coverage>"#,
            "workspace-1",
            Some("run-1"),
            Some("issue-1"),
            "coverage.xml",
        );

        assert_eq!(result.format, "cobertura");
        assert_eq!(result.line_coverage, 50.0);
        assert_eq!(result.branch_coverage, Some(25.0));
        assert_eq!(result.lines_covered, 1);
        assert_eq!(result.lines_total, 3);
        assert_eq!(result.files_covered, 1);
        assert_eq!(result.files_total, 2);
        assert_eq!(result.uncovered_files, vec!["src/empty.py".to_string()]);
    }

    #[test]
    fn parses_istanbul_content() {
        let result = parse_istanbul_content(
            r#"{"coverage":{"src/app.ts":{"s":{"1":1,"2":0}},"src/empty.ts":{"s":{"1":0}}}}"#,
            "workspace-1",
            Some("run-1"),
            Some("issue-1"),
            "coverage.json",
        );

        assert_eq!(result.format, "istanbul");
        assert_eq!(result.line_coverage, 33.33);
        assert_eq!(result.lines_covered, 1);
        assert_eq!(result.lines_total, 3);
        assert_eq!(result.files_covered, 1);
        assert_eq!(result.files_total, 2);
        assert_eq!(result.uncovered_files, vec!["src/empty.ts".to_string()]);
    }

    #[cfg(not(target_os = "windows"))]
    #[test]
    fn runs_managed_command_with_direct_argv() {
        let temp_dir = TempDir::new().expect("temp dir");
        let command_args = vec![
            "sh".to_string(),
            "-lc".to_string(),
            "printf '%s|%s\\n' \"$1\" \"$2\"".to_string(),
            "ignored-script-name".to_string(),
            "one two".to_string(),
            "three".to_string(),
        ];

        let result =
            run_managed_command(temp_dir.path(), &command_args, 2).expect("command should run");

        assert!(result.success);
        assert!(!result.timed_out);
        assert_eq!(result.exit_code, Some(0));
        assert_eq!(result.stdout_excerpt, "one two|three\n");
    }

    #[cfg(not(target_os = "windows"))]
    #[test]
    fn rejects_empty_managed_command_args() {
        let temp_dir = TempDir::new().expect("temp dir");
        let err = run_managed_command(temp_dir.path(), &[], 2)
            .expect_err("empty command args should fail");

        assert_eq!(err.kind(), std::io::ErrorKind::InvalidInput);
    }

    #[cfg(not(target_os = "windows"))]
    #[test]
    fn runs_verification_command_successfully() {
        let temp_dir = TempDir::new().expect("temp dir");
        let result = run_verification_command(temp_dir.path(), "printf 'ok\\n'", 2)
            .expect("command should run");

        assert!(result.success);
        assert!(!result.timed_out);
        assert_eq!(result.exit_code, Some(0));
        assert_eq!(result.stdout_excerpt, "ok\n");
    }

    #[cfg(not(target_os = "windows"))]
    #[test]
    fn captures_verification_command_failure() {
        let temp_dir = TempDir::new().expect("temp dir");
        let result = run_verification_command(temp_dir.path(), "printf 'boom\\n' 1>&2; exit 3", 2)
            .expect("command should run");

        assert!(!result.success);
        assert!(!result.timed_out);
        assert_eq!(result.exit_code, Some(3));
        assert_eq!(result.stderr_excerpt, "boom\n");
    }

    #[cfg(not(target_os = "windows"))]
    #[test]
    fn marks_timeout_for_long_running_verification_command() {
        let temp_dir = TempDir::new().expect("temp dir");
        let result =
            run_verification_command(temp_dir.path(), "sleep 2", 1).expect("command should run");

        assert!(!result.success);
        assert!(result.timed_out);
        assert!(result.duration_ms >= 1000);
    }

    #[cfg(not(target_os = "windows"))]
    #[test]
    fn runs_verification_profile_with_retry_and_coverage() {
        let temp_dir = TempDir::new().expect("temp dir");
        let profile = RustVerificationProfileInput {
            profile_id: "backend-pytest".to_string(),
            workspace_id: "workspace-1".to_string(),
            name: "Backend pytest".to_string(),
            description: "Verification profile".to_string(),
            test_command:
                "if [ ! -f .attempt ]; then touch .attempt; exit 1; fi; printf 'tests ok\\n'"
                    .to_string(),
            coverage_command: Some(
                "printf 'SF:src/app.py\\nDA:1,1\\nDA:2,0\\nend_of_record\\n' > coverage.info"
                    .to_string(),
            ),
            coverage_report_path: Some("coverage.info".to_string()),
            coverage_format: "lcov".to_string(),
            max_runtime_seconds: 2,
            retry_count: 1,
            source_paths: vec!["AGENTS.md".to_string()],
            built_in: false,
            created_at: Utc::now().to_rfc3339(),
            updated_at: Utc::now().to_rfc3339(),
        };

        let result =
            run_verification_profile(temp_dir.path(), &profile, Some("run-1"), Some("issue-1"))
                .expect("profile should run");

        assert!(result.success);
        assert_eq!(result.attempt_count, 2);
        assert_eq!(result.attempts.len(), 2);
        assert!(!result.attempts[0].success);
        assert!(result.attempts[1].success);
        assert!(
            result
                .coverage_command_result
                .as_ref()
                .is_some_and(|item| item.success)
        );
        assert_eq!(
            result
                .coverage_result
                .as_ref()
                .map(|item| item.format.as_str()),
            Some("lcov")
        );
        assert_eq!(
            result
                .coverage_result
                .as_ref()
                .map(|item| item.lines_covered),
            Some(1)
        );
    }

    // P1-A: a command that emits ~1 GiB must NOT be buffered whole — the bounded head+tail
    // capture keeps memory ~constant. The run completes (no OOM) and the excerpt is small
    // with a "dropped" marker proving the middle was discarded.
    #[cfg(not(target_os = "windows"))]
    #[test]
    fn managed_command_bounds_gigabyte_output() {
        let temp_dir = TempDir::new().expect("temp dir");
        // 1 GiB of output; if it were buffered whole this would OOM. run_managed_command's
        // 64 KiB excerpt window includes the head and the dropped-bytes marker.
        let result = run_managed_command(
            temp_dir.path(),
            &[
                "sh".to_string(),
                "-lc".to_string(),
                "dd if=/dev/zero bs=1048576 count=1024 2>/dev/null".to_string(),
            ],
            120,
        )
        .expect("should run");
        assert!(result.success, "the producer command should succeed");
        assert!(!result.timed_out);
        assert!(
            result.stdout_excerpt.len() < 256 * 1024,
            "stdout must be bounded, got {} bytes",
            result.stdout_excerpt.len()
        );
        assert!(
            result.stdout_excerpt.contains("dropped"),
            "a >cap output must carry the dropped-bytes marker proving the middle was discarded"
        );
    }

    // The excerpt of an output past the capture window keeps its last line: why_failed
    // explains failures from the tail, where runners print their summary.
    #[cfg(not(target_os = "windows"))]
    #[test]
    fn managed_command_excerpt_keeps_the_last_line() {
        let temp_dir = TempDir::new().expect("temp dir");
        let result = run_managed_command(
            temp_dir.path(),
            &[
                "sh".to_string(),
                "-c".to_string(),
                "i=0; while [ $i -lt 4000 ]; do echo \"=== RUN TestCase$i ok\"; i=$((i+1)); done; echo FINAL-SUMMARY-LINE".to_string(),
            ],
            60,
        )
        .expect("should run");
        assert!(
            result.stdout_excerpt.contains("dropped"),
            "the middle was dropped"
        );
        assert!(
            result.stdout_excerpt.ends_with("FINAL-SUMMARY-LINE\n"),
            "the last line survives the excerpt: {:?}",
            &result.stdout_excerpt[result.stdout_excerpt.len().saturating_sub(80)..]
        );
        assert!(
            !result.stdout_excerpt.contains("[truncated"),
            "the excerpt holds the whole capture"
        );
    }

    // P1-A: a command that exits NORMALLY but leaves a grandchild holding the stdout pipe
    // must not hang the reader join — the group is force-closed on exit. If this regressed
    // the test would block until the 300s sleep (i.e. effectively hang).
    #[cfg(not(target_os = "windows"))]
    #[test]
    fn managed_command_does_not_hang_on_grandchild_holding_pipe() {
        let temp_dir = TempDir::new().expect("temp dir");
        let start = Instant::now();
        let result =
            run_verification_command(temp_dir.path(), "( sleep 300 ) & echo hi; exit 0", 120)
                .expect("should run");
        assert!(result.success);
        assert!(result.stdout_excerpt.contains("hi"));
        assert!(
            start.elapsed() < Duration::from_secs(20),
            "must return promptly despite a grandchild holding the pipe, took {:?}",
            start.elapsed()
        );
    }

    // P1-A: on timeout, the WHOLE process group (child + grandchild) is TERM->KILLed, so
    // the readers reach EOF and the call returns quickly with timed_out=true — instead of
    // a grandchild keeping the pipes open and hanging forever.
    #[cfg(not(target_os = "windows"))]
    #[test]
    fn managed_command_times_out_and_kills_group() {
        let temp_dir = TempDir::new().expect("temp dir");
        let start = Instant::now();
        let result = run_verification_command(
            temp_dir.path(),
            "( sleep 300 ) & echo started; sleep 300",
            1,
        )
        .expect("should run");
        assert!(result.timed_out, "command should be marked timed out");
        assert!(!result.success);
        assert!(
            start.elapsed() < Duration::from_secs(20),
            "group kill must reap the tree quickly, took {:?}",
            start.elapsed()
        );
    }

    // P1-A: a timed-out (STARTED_UNKNOWN) attempt must NEVER be re-run, or a partial side
    // effect would be repeated. With retry_count=2 the side-effect file is written exactly
    // once and only one attempt is recorded.
    #[cfg(not(target_os = "windows"))]
    #[test]
    fn timed_out_command_is_never_repeated() {
        let temp_dir = TempDir::new().expect("temp dir");
        let side = temp_dir.path().join("sideeffect.log");
        let profile = RustVerificationProfileInput {
            profile_id: "p".to_string(),
            workspace_id: "w".to_string(),
            name: "n".to_string(),
            description: "d".to_string(),
            test_command: format!("echo ran >> {}; sleep 300", side.display()),
            coverage_command: None,
            coverage_report_path: None,
            coverage_format: "lcov".to_string(),
            max_runtime_seconds: 1,
            retry_count: 2, // would allow 3 attempts if timeouts were retried
            source_paths: vec![],
            built_in: false,
            created_at: Utc::now().to_rfc3339(),
            updated_at: Utc::now().to_rfc3339(),
        };
        let result = run_verification_profile(temp_dir.path(), &profile, None, None)
            .expect("profile should run");
        assert!(!result.success);
        assert_eq!(
            result.attempts.len(),
            1,
            "a timed-out command must not be retried"
        );
        assert!(result.attempts[0].timed_out);
        let contents = std::fs::read_to_string(&side).unwrap_or_default();
        assert_eq!(
            contents.lines().count(),
            1,
            "the possibly-side-effecting command ran exactly once, got: {contents:?}"
        );
    }

    // WS-N27: a timed-out step is unverified, never pass and never fail — the
    // step did not run to a decisive result. It also must not be retried.
    #[cfg(not(target_os = "windows"))]
    #[test]
    fn timed_out_step_is_unverified() {
        let temp_dir = TempDir::new().expect("temp dir");
        let result =
            run_verification_command(temp_dir.path(), "sleep 300", 1).expect("command should run");
        assert!(result.timed_out);
        assert_eq!(result.outcome, VerificationOutcome::Unverified);
        assert!(!result.outcome.is_pass());
        assert_eq!(
            classify_managed_command(&result),
            VerificationOutcome::Unverified
        );
    }

    #[test]
    fn managed_command_outcomes_split_pass_fail_and_unverified() {
        let pass = super::RustManagedCommandResult {
            command: "true".to_string(),
            cwd: ".".to_string(),
            exit_code: Some(0),
            success: true,
            timed_out: false,
            outcome: VerificationOutcome::Pass,
            duration_ms: 1,
            stdout_excerpt: String::new(),
            stderr_excerpt: String::new(),
            created_at: "2026-01-01T00:00:00Z".to_string(),
        };
        let fail = super::RustManagedCommandResult {
            success: false,
            outcome: VerificationOutcome::Fail,
            exit_code: Some(1),
            ..pass.clone()
        };
        let timeout = super::RustManagedCommandResult {
            success: false,
            timed_out: true,
            outcome: VerificationOutcome::Unverified,
            exit_code: None,
            ..pass.clone()
        };
        assert_eq!(classify_managed_command(&pass), VerificationOutcome::Pass);
        assert_eq!(classify_managed_command(&fail), VerificationOutcome::Fail);
        assert_eq!(
            classify_managed_command(&timeout),
            VerificationOutcome::Unverified
        );
        // An absent outcome on an old record reads as unverified, never pass.
        assert_eq!(
            VerificationOutcome::default(),
            VerificationOutcome::Unverified
        );
        // The combiner keeps unverified above fail and only all-pass as pass.
        use VerificationOutcome::{Fail, Pass, Unverified};
        assert_eq!(combine_outcomes(Pass, Pass), Pass);
        assert_eq!(combine_outcomes(Pass, Fail), Fail);
        assert_eq!(combine_outcomes(Fail, Unverified), Unverified);
        assert_eq!(combine_outcomes(Unverified, Unverified), Unverified);
    }

    // WS-N27: a profile whose decisive step timed out reports `unverified`, not a
    // pass, even when a retry budget remained.
    #[cfg(not(target_os = "windows"))]
    #[test]
    fn timed_out_profile_is_unverified() {
        let temp_dir = TempDir::new().expect("temp dir");
        let profile = RustVerificationProfileInput {
            profile_id: "slow".to_string(),
            workspace_id: "w".to_string(),
            name: "Slow".to_string(),
            description: "times out".to_string(),
            test_command: "sleep 300".to_string(),
            coverage_command: None,
            coverage_report_path: None,
            coverage_format: "lcov".to_string(),
            max_runtime_seconds: 1,
            retry_count: 1,
            source_paths: vec![],
            built_in: false,
            created_at: Utc::now().to_rfc3339(),
            updated_at: Utc::now().to_rfc3339(),
        };
        let result = run_verification_profile(temp_dir.path(), &profile, None, None).expect("runs");
        assert!(!result.success);
        assert_eq!(result.outcome, VerificationOutcome::Unverified);
        assert_eq!(result.attempts.len(), 1);
    }

    // P1-A: excerpt truncation must be UTF-8 safe — slicing at a non-char-boundary would
    // panic. A multibyte char straddling the limit truncates cleanly to valid UTF-8.
    #[test]
    fn truncate_excerpt_is_utf8_safe() {
        // 'é' is 2 bytes; place it so the byte limit lands in its middle.
        let text = format!("{}{}", "a".repeat(9), "é".repeat(5));
        let out = truncate_excerpt(&text, 10); // boundary falls mid-'é'
        assert!(out.is_char_boundary(0));
        assert!(out.starts_with("aaaaaaaaa"));
        assert!(out.contains("truncated"));
    }

    // WS-N27: a configured coverage report that is missing is a required piece of
    // evidence that did not arrive, so the profile is unverified, never a pass.
    #[cfg(not(target_os = "windows"))]
    #[test]
    fn a_missing_coverage_report_is_unverified() {
        let temp_dir = TempDir::new().expect("temp dir");
        let profile = RustVerificationProfileInput {
            profile_id: "covers".to_string(),
            workspace_id: "w".to_string(),
            name: "Covers".to_string(),
            description: "report never written".to_string(),
            test_command: "printf 'ok\\n'".to_string(),
            coverage_command: None,
            coverage_report_path: Some("coverage.info".to_string()),
            coverage_format: "lcov".to_string(),
            max_runtime_seconds: 2,
            retry_count: 0,
            source_paths: vec![],
            built_in: false,
            created_at: Utc::now().to_rfc3339(),
            updated_at: Utc::now().to_rfc3339(),
        };
        let result = run_verification_profile(temp_dir.path(), &profile, None, None).expect("runs");
        assert!(result.success, "the test command itself passed");
        assert_eq!(
            result.outcome,
            VerificationOutcome::Unverified,
            "a missing configured report must not read as pass"
        );
        assert!(result.coverage_result.is_none());
    }

    // WS-N27: a step that cannot even start is `unverified` (a result), not an I/O
    // error: the caller gets a decisive outcome it can gate on.
    #[cfg(not(target_os = "windows"))]
    #[test]
    fn a_step_that_cannot_start_is_unverified() {
        let temp_dir = TempDir::new().expect("temp dir");
        let args = vec![
            "definitely-not-a-real-program-xmustard".to_string(),
            "arg".to_string(),
        ];
        let result = run_managed_command(temp_dir.path(), &args, 2)
            .expect("an unstartable step is a result, not an I/O error");
        assert!(!result.success);
        assert!(!result.timed_out);
        assert_eq!(result.outcome, VerificationOutcome::Unverified);
        assert!(result.exit_code.is_none());
        assert!(
            result.stderr_excerpt.contains("could not start"),
            "the excerpt should explain why: {:?}",
            result.stderr_excerpt
        );
    }
}
