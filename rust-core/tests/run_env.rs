//! WS-21B: every `run-*` subcommand's child starts with the one environment policy
//! (`rust-core/src/childenv.rs`), not with an inherited environment.
//!
//! Each test spawns the real `xmustard-core` binary with marker variables on ITS process
//! environment, and has the run-* child print exactly those three variables. The markers
//! must be empty in the child and the harmless one must still be there. Remove the
//! `managed_command.env_clear()` / `managed_command.envs(childenv::inherited())` pair in
//! `verification.rs` and every test here fails, because the child would then inherit the
//! markers.
//!
//! `set_var` is unavailable to the in-crate tests (edition 2024 makes it unsafe, and the
//! crate is `#![forbid(unsafe_code)]`), so this is an integration test: the marker
//! environment is the spawned core's, built with `Command::env`. The child prints only
//! the three markers, so a bounded excerpt cannot cut them off.

use std::path::PathBuf;
use std::process::{Command, Output};

use tempfile::TempDir;

const BIN: &str = env!("CARGO_BIN_EXE_xmustard-core");

/// The markers the policy must remove: an `XMUSTARD_*` variable and a secret-NAMED one.
const SECRET_MARKERS: &[(&str, &str)] = &[
    ("XMUSTARD_AUTH_TOKENS", "root:admin:s3cr3tT0k3n"),
    ("DEPLOY_API_TOKEN", "Zq9Zq9Zq9Zq9Zq9Zq9Zq9"),
];
/// A harmless variable that must survive, proving the child's environment was built and
/// its output captured at all (so an assertion cannot pass because nothing was printed).
const VISIBLE_MARKER: (&str, &str) = ("XM_TEST_VISIBLE", "visible");

/// The shell script each child runs: prints the three markers as `visible|tokens|deploy`.
const PRINT_MARKERS: &str =
    r#"printf '%s|%s|%s\n' "${XM_TEST_VISIBLE}" "${XMUSTARD_AUTH_TOKENS}" "${DEPLOY_API_TOKEN}""#;

fn core() -> Command {
    let mut cmd = Command::new(BIN);
    for (name, value) in SECRET_MARKERS {
        cmd.env(name, value);
    }
    cmd.env(VISIBLE_MARKER.0, VISIBLE_MARKER.1);
    cmd
}

/// Asserts the child printed `visible||`: the visible marker survived, both secret markers
/// did not.
fn assert_scrubbed(subcommand: &str, stdout: &str) {
    assert!(
        stdout.contains("visible||"),
        "{subcommand}: the child's environment was not the policy's (want `visible||`): {stdout:?}"
    );
    for (name, _) in SECRET_MARKERS {
        assert!(
            !stdout.contains(&format!("{name}=")),
            "{subcommand}: the child inherited {name}: {stdout:?}"
        );
    }
}

fn run(args: &[&str]) -> Output {
    core()
        .args(args)
        .output()
        .expect("xmustard-core should start")
}

fn parsed(result: &Output, subcommand: &str) -> serde_json::Value {
    assert!(
        result.status.success(),
        "{subcommand} failed: {}",
        String::from_utf8_lossy(&result.stderr)
    );
    serde_json::from_slice(&result.stdout)
        .unwrap_or_else(|err| panic!("{subcommand} did not print JSON: {err}"))
}

#[test]
fn run_managed_command_child_has_no_xmustard_or_secret_variable() {
    let dir = TempDir::new().unwrap();
    let root = dir.path().to_string_lossy().to_string();
    let out = run(&["run-managed-command", &root, "5", "sh", "-c", PRINT_MARKERS]);
    let value = parsed(&out, "run-managed-command");
    let excerpt = value["stdout_excerpt"]
        .as_str()
        .expect("stdout_excerpt is a string");
    assert_scrubbed("run-managed-command", excerpt);
}

#[test]
fn run_verification_command_child_has_no_xmustard_or_secret_variable() {
    let dir = TempDir::new().unwrap();
    let root = dir.path().to_string_lossy().to_string();
    let out = run(&["run-verification-command", &root, "5", PRINT_MARKERS]);
    let value = parsed(&out, "run-verification-command");
    let excerpt = value["stdout_excerpt"]
        .as_str()
        .expect("stdout_excerpt is a string");
    assert_scrubbed("run-verification-command", excerpt);
}

#[test]
fn run_verification_profile_child_has_no_xmustard_or_secret_variable() {
    let dir = TempDir::new().unwrap();
    let root = dir.path().to_string_lossy().to_string();
    let profile_path: PathBuf = dir.path().join("profile.json");
    let profile = serde_json::json!({
        "profile_id": "env-profile",
        "workspace_id": "workspace-1",
        "name": "Environment profile",
        "description": "Asserts the run-* child's environment",
        "test_command": PRINT_MARKERS,
        "coverage_command": null,
        "coverage_report_path": null,
        "coverage_format": "lcov",
        "max_runtime_seconds": 5,
        "retry_count": 0,
        "source_paths": [],
        "built_in": false,
        "created_at": "2026-12-07T00:00:00Z",
        "updated_at": "2026-12-07T00:00:00Z",
    });
    std::fs::write(&profile_path, profile.to_string()).unwrap();
    let profile_arg = profile_path.to_string_lossy().to_string();

    let out = run(&["run-verification-profile", &root, &profile_arg]);
    let value = parsed(&out, "run-verification-profile");
    let attempt = value["attempts"]
        .as_array()
        .and_then(|attempts| attempts.first())
        .expect("the profile ran an attempt");
    let excerpt = attempt["stdout_excerpt"]
        .as_str()
        .expect("stdout_excerpt is a string");
    assert_scrubbed("run-verification-profile", excerpt);
}
