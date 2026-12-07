# Rust dependency policy

This policy governs `rust-core` (`xmustard-core`), the Rust semantic core. It exists
because a new dependency is a permanent cost paid by every build, every release
archive and every future contributor, while the code that needed it is usually
small. The goal is not "few dependencies" for its own sake — it is that each added
dependency can be named, justified and, where possible, left out.

This is a review policy. A dependency that fails a criterion is not refused by the
compiler; it is refused in review unless the pull request carries a written
rationale. The two clippy lints below are the only automatic part, and they warn.

## What the compiler enforces

`rust-core/Cargo.toml` sets `[workspace.lints.clippy]`:

```toml
exhaustive_enums = "warn"
exhaustive_structs = "warn"
```

Both are clippy lints, so they live under `[workspace.lints.clippy]` and not
`[lints.rust]` — as bare names rustc 1.100 accepts them only as deprecated aliases
with no effect. They warn when a public enum or struct is exhaustive (every variant
and field is part of the contract), so adding a variant or field is a breaking change
for exhaustive clients. Opting a type out is `#[non_exhaustive]`, which is the right
marker for a type whose variants or fields are expected to grow — a filter operator
or a protocol variant — and keeps the addition additive.

Per OQ-N28 the pair stays at `warn`, not `deny`: the existing tree predates the lints
and reports them in bulk (302 warnings at the revision they were added), so `deny`
would have to be earned by cleanup, not declared. `cargo clippy` must keep passing;
the lints must not become a gate threshold. `rust-core/tests/lint_policy.rs` builds a
fixture with the same table and proves both warnings fire on an exhaustive enum and
struct, stay quiet on `#[non_exhaustive]` ones, and that the real manifest keeps the
pair at `warn`.

MSRV: the toolchain CI uses (`dtolnay/rust-toolchain@stable`, currently 1.100) must
be able to express both lints. A toolchain that cannot has to raise its own minimum
rather than drop the lints silently.

## Review criteria for a new dependency

A pull request that adds a dependency states, in the body or the commit message:

1. **Necessity.** What it does that the standard library or existing dependencies
   cannot, and how many lines the direct implementation would take. A dependency
   replacing roughly 20 lines of clear code is usually not worth it; one replacing
   a security-sensitive parser is.
2. **Footprint.** The transitive dependency count, whether it builds C/C++ (through
   `cc` or `bindgen`), its compile-time cost, and its runtime memory cost. A heavy
   native library must be measured against the release lines: the 50–100 MB process
   tree and the RSS guards in `Makefile`'s `check-rss-lines`. A dependency that can
   move either line needs a `scripts/bench` budget-gate measurement in the same pull
   request.
3. **Optionality / feature-gating.** Anything not needed by the default build sits
   behind an optional `dep:` feature and is off by default, so `--no-default-features`
   still produces a lean binary. `fastembed` (+ ONNX Runtime) is the precedent: it is
   `semantic-onnx`, off by default, because it would add ~120–160 MB peak. The
   language packs are the other precedent: each grammar is optional, `default` ships
   them all for the release build, and dropping them degrades to the lexical
   extractor rather than failing.
4. **Maintenance and trust.** An active upstream, a pinned caret version, and a
   licence compatible with the repository. Prefer a crate already in the lockfile at
   the same version over a second copy of the same functionality.
5. **Security surface.** Does it parse untrusted input, open sockets, or compile and
   run native code? `#![forbid(unsafe_code)]` in the crate does not cover a
   dependency's own unsafe, or its build script; say what the dependency does that
   the crate cannot audit.

The written rationale goes on the dependency's line in `rust-core/Cargo.toml` as a
comment, as the existing heavy dependencies do (`rusqlite` names its benchmark,
`signal-hook` its unsafe story, `fastembed` its footprint). A dependency added
without one is the review finding, not a build error.

## Updating dependencies

- `Cargo.lock` is committed. Version requirements use caret (`^`) constraints and the
  lockfile is updated in the pull request that changes it, so upgrades are reviewable
  diffs rather than drift.
- A routine (`cargo update`-style) bump that keeps `cargo test`, `cargo clippy` and
  `cargo fmt --check` green is reviewed and merged promptly.
- A major or semver-breaking bump is evaluated individually: API changes, MSRV, and
  native-build changes are read before it is merged, not inferred from CI green.
- Security advisories (RustSec) take priority; a fix that needs a bump or a patch is
  expedited, and the rationale records the advisory.

## What this policy does not do

It does not run `cargo deny`, Dependabot, or any automated dependency gate, and it
does not deny warnings in compilation. Those are separate mechanisms the repository
has not adopted; adding one is its own workstream, and this document would then
describe it rather than promise it. Yesterday's plan item (WS-N28) asked for a
written policy, and this is that policy, not the tooling.

## Attribution

The shape of this policy — necessity, footprint, optionality as explicit criteria,
with the lint pair as the automatic half — follows `rmcp`'s `DEPENDENCY_POLICY.md`
(MIT/Apache-2.0); the plan's WS-N28 also cites `aaif-goose/goose` (Apache-2.0). No
text or code is copied: the criteria here are written against this crate's own
measured lines and dependencies.
