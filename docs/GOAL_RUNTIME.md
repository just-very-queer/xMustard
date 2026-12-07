# Goal Runtime

> Historical working document, retained as evidence of earlier design and work.
> Use [VISION.md](VISION.md), [STATUS.md](STATUS.md), and [ROADMAP.md](ROADMAP.md)
> for current direction, verified behavior, and remaining work.

`/goal` adds a durable objective layer above individual issue runs and ad hoc agent prompts.

The feature is intentionally small. It does not try to become a second chat thread manager, a full autonomous runtime, or a swarm scheduler. It records what the operator is trying to achieve, what proof is expected, what file surface is allowed, which runtime/model is preferred, and which evidence has been collected.

## What The Prototype Does

- Creates structured goal records for a workspace.
- Stores goal state in JSON under the existing workspace data directory.
- Appends iteration records and evidence.
- Generates a markdown ledger as a readable projection.
- Exports a bounded context packet for Codex, OpenCode, Claude, or manual work.
- Blocks `complete` unless a *passing* verification step is recorded. A skip
  reason alone does not complete a goal: it is recorded for audit, the goal
  stays `blocked` and `unverified`, and only a human approver can complete it
  (skip is not approve, WS-N27).
- Shows the flow in the execution drawer through a compact goal panel.

The source of truth is structured data. Markdown is generated for humans and report screenshots.

## Storage

Goal data is stored under:

```text
backend/data/workspaces/<workspace_id>/goals.json
backend/data/workspaces/<workspace_id>/goal_iterations/<goal_id>.json
backend/data/workspaces/<workspace_id>/goals/<goal_id>.md
```

`goals.json` and `goal_iterations/*.json` are the durable records. The markdown file is regenerated after create, iteration append, and status update.

## API

The Go API shell owns the route family:

```text
GET    /api/workspaces/{workspace_id}/goals
POST   /api/workspaces/{workspace_id}/goals
GET    /api/workspaces/{workspace_id}/goals/{goal_id}
PATCH  /api/workspaces/{workspace_id}/goals/{goal_id}/status
POST   /api/workspaces/{workspace_id}/goals/{goal_id}/iterations
GET    /api/workspaces/{workspace_id}/goals/{goal_id}/ledger
GET    /api/workspaces/{workspace_id}/goals/{goal_id}/context
```

Python does not receive duplicate route ownership for this slice. That keeps `/goal` aligned with the current migration direction: Go owns delivery and request shaping, while heavier runtime/retrieval/process work can move behind stable contracts later.

## Completion Gate

A goal cannot be marked complete only because a model or worker says it is done.

Completion requires a *passing* verification step: a test, build, lint, or
review command that ran and exited zero. A failed step blocks completion
outright. A step that timed out, could not start, or skipped is `unverified`
and never counts as a pass.

A skip reason is not an approval. When an operator supplies only a skip reason,
the goal records a `verification-skip` item and a `goal-audit` item, stays
`blocked` with `verification_status` `unverified`, and is reported back as such
rather than completed. Repeating the same skip records one skip and one audit
item, not one per request.

The one way a skipped/unverified goal reaches `complete` is a human approver's
approval (`xmustard-core goal approve`, or PATCH `…/status` with
`human_approved` and `status: "complete"`), refused unless the caller is an
authenticated human approver (kind human, human-approver role, not open mode).
The approval decision is stored in its own `approvals` field on the goal, not
read back from evidence: an iteration cannot write the reserved
`goal-approval`/`goal-audit`/`verification-skip` kinds, and a proposer token that
appends `goal-approval` evidence cannot complete the goal. Approval is refused
for a goal whose suite is red (`verification_status` `fail`), and the approver
must be a principal distinct from the goal's proposer (`created_by`) and its
iteration authors (`author`): a human cannot approve its own work. Open mode
(no credentials) is one identity and cannot approve, so a skipped goal there
stays `blocked` until verification passes; the local approval path is
`xmustard-core goal approve <data_dir> <workspace_id> <goal_id> <approval.json>`
with an approval object `{"approver": "<human principal id>"}`.

An approval completes the goal but keeps it labelled `unverified`; it never
manufactures a pass. The ledger says "Complete by human approval: verification
is unverified" in that case, and "Complete: passing verification evidence is
recorded" only when `verification_status` is `pass`. The ledger and context
packet render the verification status, and the goal record's
`verification_status` distinguishes `pass`, `fail` and `unverified`, derived
from the same pass/fail/unverified fold the gate uses (not the newest step
alone), so a red step followed by a green one is still `fail`.

## Context Packet

The context packet is a bounded text export for worker runtimes. It includes:

- title, objective, and status
- acceptance criteria
- current tranche
- allowed surface
- verification commands and profile IDs
- runtime preference and model
- recent iterations and evidence
- resumption notes
- the rule that worker output is proposal/evidence, not automatic acceptance

It intentionally does not dump whole source files or secrets.

## Demo Flow

1. Load a workspace.
2. Open the execution drawer.
3. Create a goal with acceptance criteria, allowed files, and verification commands.
4. Copy the generated context packet into a worker runtime.
5. Append the worker result as an iteration.
6. Add verification evidence.
7. Mark the goal complete (only a passing verification step completes it).
8. Attempting completion without passing evidence fails. A skip reason records
   the skip and leaves the goal blocked and unverified; a human approver must
   approve it, and the goal stays labelled unverified.

The best demo proof is the blocked completion path because it shows xMustard treats generated code as a proposal until checked.

## Relationship To Codex And OpenCode

Codex and OpenCode are useful worker runtimes. They can inspect code, propose edits, and run commands. xMustard's role is different: it stores the durable objective, allowed surface, runtime choice, evidence, verification state, and resumption trail.

This separation keeps the runtime replaceable. A goal can be worked manually today, with OpenCode tomorrow, and with Codex later, while the proof trail remains in the workspace.

## Implementation

Goal logic has a **single owner: the Rust core**
(`rust-core/src/goalruntime.rs`, binary `xmustard-core goal …`) over the
`goals.json` / `goal_iterations/<id>.json` / `goals/<id>.md` files. It is the
systems-safe authority: closed `GoalStatus` enum, atomic temp+fsync+rename
writes, `#![forbid(unsafe_code)]`, and an anti-AI-slop linter (`slop` module)
that refuses empty/refusal objectives and gates completion on verifiable
evidence.

The Go layer (`api-go/internal/workspaceops/goals.go`) is now a thin **delivery
shim**: it owns the HTTP routes, request shaping, and workspace validation
(`loadSnapshot`), then delegates create/list/get/iterate/status/ledger/context
to the Rust CLI through `rustcore.RunGoalCommand`. The duplicated Go
implementation was deleted — one source of truth, not two. The
`GoalRecord`/`GoalEvidence`/request types remain in Go as the wire contract, and
`TestGoalRustWireParity` plus the lifecycle tests run the real Rust binary.
Historical goal-runtime benchmark numbers are in `docs/BENCHMARKS.md`; the
`xmustard-core bench` harness that produced them was removed on 2026-09-25 (WS-25).

## `/swarm`

`/swarm` builds on `/goal` as multiple worker ledgers, not as magic automation.

The shape:

```text
goal
  reader worker: read-only summary and candidate files
  builder worker: patch draft inside allowed surface
  critic worker: diff review and risk notes
  verifier worker: deterministic command evidence
  controller gate: accept, block, narrow, or complete
```

The controller remains xMustard. Worker output is recorded as evidence and
reviewed against acceptance criteria and verification commands.

**Status (2026-09-25): removed.** WS-25 deleted the Rust scaffold described
below, because neither the Go API nor any script called it. `/swarm` is a design
note again. The rest of this paragraph describes the removed code.

The swarm *scaffold* was implemented in `rust-core/src/swarm.rs`
(`xmustard-core swarm plan|status|gate|record`). It provides the role-tagged
lanes and the deterministic controller gate (`accept | block | narrow |
complete`): it blocks on failure outcomes, narrows when a builder edits outside
the allowed surface, and only reaches `complete` when a verifier lane carries
verification evidence *and* a critic lane has reviewed. It is a typed view +
gate over goal iterations — it records and judges worker turns; it does not
itself spawn agents.

## Non-Goals

- no production scheduling claims
- no autonomous swarm execution claims
- no enterprise security hardening claims
- no benchmark superiority claims
- no plagiarism-check claims
- no replacement of Linear, CodeRabbit, Codex, OpenCode, Claude Code, or other tools

The honest claim is that this is a working local prototype of a durable structured goal record with generated ledger export and evidence-gated completion.
