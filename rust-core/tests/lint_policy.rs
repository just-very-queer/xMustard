//! Workspace lint and dependency policy (WS-N28).
//!
//! The acceptance for the plan item is that adding a filter-operator variant or a
//! protocol variant "produces a warning at every exhaustive `match`". The lints are
//! configured in `rust-core/Cargo.toml`'s `[workspace.lints.clippy]` table, so this
//! test builds the fixture crate in `tests/fixtures/lint_policy` with clippy and
//! reads its JSON diagnostics. The fixture holds an exhaustive enum and struct (one
//! warning each) beside `#[non_exhaustive]` ones (no warning), which proves the lint
//! is configured, fires, and honours the opt-out that marks a type as deliberately
//! extensible.
//!
//! Two details worth keeping:
//!
//! - The lint pair has to live in `[workspace.lints.clippy]`, not `[lints.rust]`.
//!   `exhaustive_enums` and `exhaustive_structs` are clippy lints (they only exist
//!   under `cargo clippy`, and rustc 1.100 rejects the bare names in `[lints.rust]`
//!   as deprecated with no effect); naming them there would look like policy while
//!   warning on nothing. The fixture's manifest copies the same two lines from the
//!   real manifest, so the test fails if the policy table ever loses them.
//! - `--offline` keeps the fixture build from touching the network: it has no
//!   dependencies of its own, so a cold registry is not needed.

use std::path::{Path, PathBuf};
use std::process::Command;

use serde_json::Value;

fn fixture_dir() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/lint_policy")
}

fn cargo() -> Command {
    let cargo = std::env::var_os("CARGO").unwrap_or_else(|| "cargo".into());
    let mut command = Command::new(cargo);
    command.current_dir(fixture_dir());
    command
}

/// Runs clippy on the fixture and returns `(lint_codes, messages)` in diagnostic order.
fn clippy_diagnostics() -> (Vec<String>, Vec<String>) {
    let target = std::env::temp_dir().join(format!("xmustard-lint-fixture-{}", std::process::id()));
    let out = cargo()
        .env("CARGO_TARGET_DIR", &target)
        .args(["clippy", "--offline", "--message-format=json", "--quiet"])
        .output()
        .expect("run cargo clippy on the fixture");
    let _ = std::fs::remove_dir_all(&target);

    let stdout = String::from_utf8_lossy(&out.stdout);
    let mut codes = Vec::new();
    let mut messages = Vec::new();
    // `cargo --message-format=json` emits one JSON object per line; only compiler
    // messages with a lint code are interesting. A non-JSON line (cargo's own
    // progress, which `--quiet` should suppress) is skipped rather than fatal.
    for line in stdout.lines() {
        let Ok(value) = serde_json::from_str::<Value>(line) else {
            continue;
        };
        if value.get("reason").and_then(Value::as_str) != Some("compiler-message") {
            continue;
        }
        let message = value.get("message").cloned().unwrap_or(Value::Null);
        let Some(code) = message
            .get("code")
            .and_then(|c| c.get("code"))
            .and_then(Value::as_str)
        else {
            continue;
        };
        if !code.starts_with("clippy::") {
            continue;
        }
        codes.push(code.to_string());
        let text = message
            .get("message")
            .and_then(Value::as_str)
            .unwrap_or_default();
        let span = message
            .get("spans")
            .and_then(Value::as_array)
            .and_then(|s| s.first())
            .and_then(|s| s.get("line_start"))
            .and_then(Value::as_u64)
            .unwrap_or(0);
        messages.push(format!("line {span}: {code}: {text}"));
    }
    assert!(
        out.status.success(),
        "cargo clippy on the fixture failed: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    (codes, messages)
}

#[test]
fn the_workspace_lint_pair_warns_on_an_exhaustive_enum_and_struct() {
    let (codes, messages) = clippy_diagnostics();
    for expected in ["clippy::exhaustive_enums", "clippy::exhaustive_structs"] {
        assert!(
            codes.iter().any(|code| code == expected),
            "the configured lint pair must warn on the fixture's exhaustive types; \
             saw {:?}\n{}",
            codes,
            messages.join("\n")
        );
    }
}

#[test]
fn the_non_exhaustive_opt_out_stays_quiet() {
    let (codes, messages) = clippy_diagnostics();
    // The fixture warns exactly once per lint: the exhaustive enum, the exhaustive
    // struct, and nothing for either `#[non_exhaustive]` counterpart.
    for (lint, expected) in [
        ("clippy::exhaustive_enums", 1),
        ("clippy::exhaustive_structs", 1),
    ] {
        let seen = codes.iter().filter(|code| *code == lint).count();
        assert_eq!(
            seen,
            expected,
            "{lint} should fire exactly {expected} time(s) on the fixture, saw {seen}\n{}",
            messages.join("\n")
        );
    }
}

#[test]
fn the_real_manifest_declares_the_lint_pair_at_warn() {
    // Read the policy from the shipped manifest, not from the fixture: this is the
    // arm that fails if `[workspace.lints.clippy]` is dropped or raised to `deny`
    // (OQ-N28 keeps the gate open: warnings, policy review, not automatic deny).
    let manifest = Path::new(env!("CARGO_MANIFEST_DIR")).join("Cargo.toml");
    let text = std::fs::read_to_string(&manifest).expect("read rust-core/Cargo.toml");

    let table = text
        .split("[workspace.lints.clippy]")
        .nth(1)
        .expect("rust-core/Cargo.toml must keep a [workspace.lints.clippy] table");
    // The table runs until the next top-level table header.
    let body = table.split("\n[").next().unwrap_or(table);
    for lint in ["exhaustive_enums", "exhaustive_structs"] {
        assert!(
            body.lines()
                .any(|line| line.trim() == format!("{lint} = \"warn\"")),
            "[workspace.lints.clippy] must set {lint} = \"warn\", found:\n{body}"
        );
    }
    assert!(
        !body.contains("\"deny\""),
        "OQ-N28 keeps the lint pair at warn, not deny:\n{body}"
    );
}
