# Configuration — WS-CFG spec (owner accepted 2026-12-06)

**Status.** Spec only. Nothing reads `xmustard.toml` yet; this document is what goal §3.5b's WS-CFG row lands before any code. The owner accepted the spec and its defaults on 2026-12-06 (plan default accepted), so the code row (WS-48's struct plus the TOML and env surfaces and `xmustard-ops config check`) is unblocked; OQ-1..OQ-5 are answered below the same way. WS-48 lands the single `config` struct and its load-once test that this row's code builds on; the "Today" list below names it, and no file reader exists yet. Everything in "Today" was measured on `feat/parity-v2` at `b94221fb` with a read site cited for each claim, updated for the variables WS-48's struct took over. Everything in "Proposed" is planned behaviour with no reader, written as planned with its row (WS-CFG; the code row carries WS-48's struct).

## Today

Configuration reaches the binaries four ways, none of them one operator-editable file:

1. **Environment variables** (`XMUSTARD_*`), read at startup or per call. Since WS-48 the API server's own inputs are loaded once, at startup, into one `config` (`api-go/cmd/xmustard-api/config.go`, `loadConfig`/`loadConfigFrom`); the server's per-key variable, default and malformed-value rule are the table at the top of that file. A value changed on a running process is not re-read; restart to reconfigure. The variables that still have a reader outside `config` are listed below with their read site: some are read once at startup (the log file settings, the hook socket), some per call (the core binary and worker switches, the identity cache, the Postgres DSN).
   - server (`config`, loaded once, `api-go/cmd/xmustard-api/config.go`): `XMUSTARD_API_HOST`, `XMUSTARD_API_PORT`, `XMUSTARD_AUTH`, `XMUSTARD_API_TLS_CERT`, `XMUSTARD_API_TLS_KEY`, `XMUSTARD_ALLOW_INSECURE_BIND`, `XMUSTARD_DATA_DIR`, `XMUSTARD_SHUTDOWN_DRAIN_SECONDS`, `XMUSTARD_MAX_BODY_BYTES`, `XMUSTARD_MAX_INFLIGHT_BODIES` (`config.go`, `loadConfigFrom`); `XMUSTARD_EVIDENCE_MAX_ORIGINAL_BYTES` and the other evidence limits are read once by `evidence.LimitsFromEnv` inside that load (`api-go/internal/evidence/store.go:99`, called from `config.go:187`).
   - exposure posture: `XMUSTARD_PROFILE` (`core|platform`, default core), `XMUSTARD_PLATFORM`, `XMUSTARD_CORE_ONLY` (legacy), `XMUSTARD_READ_ONLY`, `XMUSTARD_DISABLED_TOOLS`, `XMUSTARD_ALLOWED_HOSTS`, `XMUSTARD_ALLOWED_ORIGINS`, `XMUSTARD_WORKSPACE_ALLOWLIST` (`api-go/cmd/xmustard-api/security_middleware.go`, `loadExposurePostureFrom`); this block is loaded once with the rest of the config and carried on it.
   - MCP: `XMUSTARD_MCP_SCHEMA` (`lean|full`, blank is lean; `api-go/internal/mcpserver/schema.go:129`), `XMUSTARD_MCP_STANDING_MEMORY` (on unless `0`; loaded once in `config.go`, read by `api-go/cmd/xmustard-api/mcp_routes.go:117`), `XMUSTARD_MCP_AUTO_REGISTER` (loaded once in `config.go`, read by `api-go/cmd/xmustard-api/mcp_routes.go`), `XMUSTARD_WORKSPACE_ID`.
   - registration: `XMUSTARD_REGISTER_ROOTS`, `XMUSTARD_REGISTER_LIMIT` (default 50, `DefaultRegisterLimit`, `api-go/internal/workspaceops/register_roots.go:90`), `XMUSTARD_REGISTER_CWD_WHEN_ROOTS_UNKNOWN` (off by default; `api-go/cmd/xmustard-mcp/main.go:53`, `api-go/internal/mcpserver/server.go:174`), `XMUSTARD_UPSTREAM_ROOTS` (loaded once in `config.go`, read by `api-go/cmd/xmustard-api/evidence_capture_routes.go:160`).
   - memory: `XMUSTARD_MEMORY_PENDING_QUOTA` (default 500), `XMUSTARD_MEMORY_ACTIVE_ENVELOPE` (default 100000) (`api-go/internal/workspaceops/memory_propose.go:570`); `XMUSTARD_INDEX_CONTENT_RETENTION` (`rust-core/src/index/config.rs:180`).
   - core: `XMUSTARD_CORE_BIN` (read per call, `api-go/internal/rustcore/root.go:222`), `XMUSTARD_CORE_WORKER` and its idle/trim/start bounds (read per call, `api-go/internal/rustcore/worker.go:114,145-147`).
   - hooks: `XMUSTARD_HOOK_TIMEOUT_MS` (client, default 200; `api-go/cmd/xmustard-hook/main.go:101`), `XMUSTARD_HOOK_BUDGET_MS` (daemon, 20-5000, default 180; loaded once in `config.go`, `hookBudgetFrom`, read by `api-go/cmd/xmustard-api/hooks_routes.go:321`), `XMUSTARD_HOOK_SOCKET` (default `$XDG_RUNTIME_DIR/xmustard/hook.sock`, else `$TMPDIR/xmustard-<uid>/hook.sock`; read once at startup, `api-go/cmd/xmustard-api/hooks_routes.go:1184`, `api-go/internal/hooks/transport/transport.go:45-55`), `XMUSTARD_HOOK_MATCHERS` (WS-N16: a JSON array of `{"client","event","matcher"}` objects, compiled at startup, never per event; unset means every event acts on every call; an invalid pattern is a startup error; `api-go/internal/hooks/matcher.go`).
   - search: `XMUSTARD_SEARCH_TEXT_LANES=off`, the text-lane kill switch (`rust-core/src/search.rs:2175`).
   - clients and ops: `XMUSTARD_API_BASE`, `XMUSTARD_API_TOKEN` (every client; the Pi extension also accepts its older `XMUSTARD_TOKEN` as a fallback), `XMUSTARD_APPROVER_TOKEN`, `XMUSTARD_CODEX_BIN`, `XMUSTARD_LOG_FILE`, `XMUSTARD_LOG_MAX_BYTES`, `XMUSTARD_LOG_KEEP` (read once at startup, `api-go/cmd/xmustard-api/daemon_lifecycle.go:31`, `api-go/internal/daemon/logfile.go:60`), `XMUSTARD_WHY_FAILED_COMMANDS` (loaded with the posture in `config.go`).
   - read per call, not part of `config` (the WS-CFG code row unifies them): `XMUSTARD_IDENTITY_CACHE_MS` (`api-go/internal/workspaceops/repo_identity.go:352`), `XMUSTARD_PG_DSN` (`api-go/internal/workspaceops/pgindex.go:22`, `pg_inline.go:36`), `XMUSTARD_TRANSIENT_BYTE_BUDGET` (`api-go/internal/budget/budget.go:294`), `XMUSTARD_FEEDBACK_FLUSH_INTERVAL` (`api-go/internal/workspaceops/feedback_recorder.go:65`), `XMUSTARD_AUTH_TOKENS` (`api-go/internal/workspaceops/auth.go:256`, sampled once per load through `HasAuthConfigured`).
   - relay: `XMUSTARD_RELAY_READ_TIMEOUT_MS` (per-read socket timeout, default 300000; must be 1000..=3600000) and `XMUSTARD_RELAY_MAX_RESPONSE_BYTES` (whole-answer cap, default 16777216; must be 1024..=268435456). Both are read by `rust-core/src/bin/xmustard-relay.rs`; a malformed or out-of-range value refuses the relay's startup rather than silently running on a bound the operator did not ask for. (WS-48: the relay is a separate binary with its own std-only config, so these are candidates for the single struct rather than already in it.)
2. **`settings.json`** in the data directory, written through the admin API (`api-go/internal/workspaceops/runtime_settings.go`, `AppSettings`): `local_agent_type`, `codex_bin`, `codex_args`, `codex_model`, `opencode_bin`, `opencode_model`, `postgres_dsn`, `postgres_schema`, `require_multi_agent_verification`, `context_verification_threshold`, `principal_distinctness` (`token|owner`), `trusted_run_key_principals`.
3. **Compiled tables**: the per-client delivery policy `clientPolicies` (`api-go/internal/evidence/shapes.go:71`), the heavy-slot table, the route-gate table, and the `tools_list_budget.json` caps (owner-edited).
4. **Per-repository files** `.xmustard.yaml`/`.yml`/`.json` (`api-go/internal/workspaceops/repo_config.go:85`): path-specific instructions and filters. The `.json` form also carries an `index` section (`{"index": {...}}`) that the index loader reads with file-then-env-then-flags precedence (`rust-core/src/index/config.rs:131`), under a rule the loader enforces: **a repository file may narrow — a lower retention, fewer files — but cannot raise a bound or widen what is read or kept; a raise is ignored and the compiled default kept** (the loader clamps rather than errors; the `a repo cannot raise bounds` assertion, `config.rs:282`; retention default `symbol`, `config.rs:96`).

Two behaviours the design must respect, both measured:

- **The static hook client fails open by design** (`api-go/cmd/xmustard-hook/main.go:11`): it always exits 0 and prints nothing on failure or budget exhaustion. Claude Code's `WorktreeRemove` depends on this (a failing hook there blocks the removal).
- **The trusted-run-key setting fails closed when unset** (`api-go/internal/workspaceops/memory_scopes.go:243`): with no principals configured, a run-key scope assertion is refused (WS-29b; owner decision 2026-10-03).

## Proposed: one `xmustard.toml`

**The file.** One `xmustard.toml` per workspace root, a sibling of `.xmustardignore` and `.xmustard.yaml`. The path can be overridden with the `XMUSTARD_CONFIG` environment variable or an ops flag (exact flag surface is the code row's, with WS-48). A missing file is not an error: every key falls back to its default, so nothing changes for an operator who never writes one. A file that fails to parse, names an unknown key, holds an out-of-range value, or sets an operator-only key is refused (OQ-1, decided 2026-12-06: startup is refused; the refusal of operator-only keys was already settled — see "Operator-only keys").

**The one rule the whole surface follows:** a repository file narrows. It never widens, never raises a bound, and never sets an operator-only key. This is the rule the `.xmustard.json` index section already enforces (`config.rs:282`), extended to the whole surface — and with the index loader's exact semantics: a raise is **ignored and the default kept** (the loader clamps; it does not error), which round-3 finding r3-2 pins so `config check` reports the same contract the cited code has.

**Secrets and executables stay out.** The file never carries tokens, keys, deployment endpoints, or an executable path: `XMUSTARD_AUTH_TOKENS`, `XMUSTARD_API_TOKEN`, `XMUSTARD_APPROVER_TOKEN`, the TLS key paths, the Postgres DSN, the API host/port and `core_bin` stay environment- or flag-only. The file is expected to be committed to a repository, so it is contributor content; nothing that authenticates or executes may come from it (round-2 findings r2-2a and r2-2b).

### `[engine]` — file-settable

| Key | Type and default | Environment override | Notes |
|---|---|---|---|
| `tools_disabled` | list of tool names, default `[]` | `XMUSTARD_DISABLED_TOOLS` | narrows only: a name the server does not know is refused |
| `search_text_lanes` | `on` \| `off`, default `on` | `XMUSTARD_SEARCH_TEXT_LANES` | `off` is the kill switch; `on` is the default, so the file cannot widen |

### `[engine.hooks.<client>]` — file-settable, per client

One sub-table per enforceable client, starting with `codex` and `cursor`; Claude's v1 hook events provide no static-client enforcement point for `fail`, so that key is invalid for Claude and config check refuses or warns on it. `<CLIENT>` in the overrides is the upper-case client name. `enabled` and `timeout_ms` are operator-only: repository content must never disable a guard or lower its response budget. These settings may be supplied by the environment; they are not accepted from `xmustard.toml`.

| Key | Type and default | Environment override | Notes |
|---|---|---|---|
| `fail` | `open` \| `closed`, default `open` | `XMUSTARD_ENGINE_HOOKS_<CLIENT>_FAIL` | what happens when an enforceable static client cannot reach the daemon or exhausts its budget; `closed` denies the guarded tool call. This setting is defined for Codex and Cursor; Claude has no fail-policy enforcement point in v1, so config check refuses or warns on it |

**What `fail=closed` can and cannot promise** (round-2 finding r2-1). In v1 `fail` is meaningful only for Codex and Cursor static-client events that guard tool calls. Claude's static events (`SessionStart` and `WorktreeRemove`) do not guard a tool call, and `WorktreeRemove` must remain silent; Claude `fail` is therefore refused or warned on by config check. Claude Code's HTTP-hook events (for example `PreToolUse`) go straight to the daemon. When the daemon is unreachable, the event never reaches xmustard and there is no offline enforcement point; what Claude Code then does is Claude Code's own hook policy. The spec does not promise `closed` for these events, and the code row must not implement one silently.

The `enabled` and `timeout_ms` settings are operator-only. In particular, if the operator sets a client's `fail=closed`, a committed file cannot set `enabled=false` or lower `timeout_ms`; neither may be accepted from repository content. `XMUSTARD_HOOK_TIMEOUT_MS` remains the all-client timeout override; `XMUSTARD_ENGINE_HOOKS_<CLIENT>_TIMEOUT_MS` overrides it for that client. Invalid values of existing environment variables retain their current ignore-and-default behavior; validation of new variables does not reinterpret the old variables.

In v1 the policy is per client, not per event (OQ-2, decided 2026-12-06: per client, and no event is `closed` beyond the enforcement points named above). `WorktreeRemove` stays fail-open in v1 either way, because a failing hook there blocks the removal; a per-event carve-out is not taken (OQ-2).

### `[memory]` — file-settable, narrowing only

| Key | Type and default | Environment override | Notes |
|---|---|---|---|
| `pending_quota` | int, default 500 | `XMUSTARD_MEMORY_PENDING_QUOTA` | the file may lower the value for its own workspace; a raise is ignored and the default kept |
| `active_envelope` | int, default 100000 | `XMUSTARD_MEMORY_ACTIVE_ENVELOPE` | the file may lower the value; a raise is ignored and the default kept |

### Operator-only keys

These never come from `xmustard.toml`. The file loader refuses each of them wherever it appears, naming the rule; their sources are the environment, plus `settings.json` where one exists today. A repository file is contributor content, and each of these is an operator trust decision: which binary runs, what the server exposes, who may register, and who holds scope authority (round-2 finding r2-2 and round-1 finding r1-1).

| Key | Environment override | Default | `settings.json` today |
|---|---|---|---|
| `schema` | `XMUSTARD_MCP_SCHEMA` | `lean` | — |
| `engine.hooks.<client>.enabled` | `XMUSTARD_ENGINE_HOOKS_<CLIENT>_ENABLED` | `true` | — |
| `engine.hooks.<client>.timeout_ms` | `XMUSTARD_HOOK_TIMEOUT_MS` (all-client override); `XMUSTARD_ENGINE_HOOKS_<CLIENT>_TIMEOUT_MS` (per-client override) | 200 ms | — |
| `profile` | `XMUSTARD_PROFILE` | `core` | — |
| `read_only` | `XMUSTARD_READ_ONLY` | `false` | — |
| `core_bin` | `XMUSTARD_CORE_BIN` | empty (PATH) | — |
| `worker` | `XMUSTARD_CORE_WORKER` | off (opt-in; unchanged; G§5.9 untouched) | — |
| `register.roots` | `XMUSTARD_REGISTER_ROOTS` | `[]` | — |
| `register.limit` | `XMUSTARD_REGISTER_LIMIT` | 50 (`DefaultRegisterLimit`, `register_roots.go:90`) | — |
| `register.cwd_when_roots_unknown` | `XMUSTARD_REGISTER_CWD_WHEN_ROOTS_UNKNOWN` | `false` (WS-FIX-15b's decided key) | — |
| `hook.budget_ms` | `XMUSTARD_HOOK_BUDGET_MS` | 180 | — |
| `hook.socket` | `XMUSTARD_HOOK_SOCKET` | `$XDG_RUNTIME_DIR/xmustard/hook.sock`, else `$TMPDIR/xmustard-<uid>/hook.sock` (`transport.go:45-55`) | — |
| `semantic.enabled` | `XMUSTARD_ENGINE_SEMANTIC_ENABLED` | `false` (WS-37's switch; the WS-N34 intent lane reads it too — see below) | — |
| `lsp.enabled` | `XMUSTARD_ENGINE_LSP_ENABLED` | `false` (reserved; WS-45 lands the reader) | — |
| `standing_memory` | `XMUSTARD_MCP_STANDING_MEMORY` | `true` | — |
| `trusted_run_key_principals` | `XMUSTARD_MEMORY_TRUSTED_RUN_KEY_PRINCIPALS` (comma-separated) | `[]` — trust nobody (WS-29b) | `trusted_run_key_principals` |

The two reserved switches exist so the surface is named before their rows land: `semantic.enabled` is the WS-37 switch and ships off by the 2026-12-06 decision, and a later default-on flip remains a decision of its own that needs the retrieval gate's evidence; `lsp.enabled` is the WS-45 pool switch. Until those rows merge, the overrides parse and change no behaviour. The `worker` default stays as it is today; whether it flips to default-on is G§5.9, an owner decision.

The intent lane (WS-N34, added 2026-12-07) reads `semantic.enabled` as its switch, plus
three more environment-only keys and one credential. None is file-settable and none names
a model, endpoint or threshold in a repository file; the egress notice and the operator
command are documented in `docs/SECURITY.md` ("The opt-in semantic intent lane"). The
loader is `workspaceops/semantic_intent.go`; the operator surface is
`xmustard-ops semantic status|enable|disable`.

| Key | Environment | Default | Notes |
|---|---|---|---|
| `semantic.enabled` | `XMUSTARD_ENGINE_SEMANTIC_ENABLED` | `false` | the switch; a key or a fixture never opts in, and an acknowledged notice is also required |
| `semantic.intent.provider` | `XMUSTARD_ENGINE_INTENT_PROVIDER` | `fixture` | `fixture` or `typesafe`; `typesafe` has no shipped transport in this build, so it holds the lane |
| `semantic.intent.fixture` | `XMUSTARD_ENGINE_INTENT_FIXTURE` | empty | an absolute recorded-response file **outside** the workspace |
| `semantic.intent.question_id` | `XMUSTARD_ENGINE_INTENT_QUESTION_ID` | `intent` | the fixture entry a query is classified against |

The provider credential is `TYPESAFE_API_KEY` (environment only, never logged, never in a
cache key). The notice acknowledgement lives under the data directory
(`semantic-notice.json`, versioned); `xmustard-ops semantic` is its only writer.

`trusted_run_key_principals` is the same setting `settings.json` holds (WS-29b). The goal row's "trusted run-key agents" switch is this environment variable and the `settings.json` key, both reported by `config check`. The default stays empty: with no principals configured anywhere, run-key scope assertions are refused. The effective value is the value from the highest-precedence source that sets it, never the union of sources — a union would silently re-add a principal an operator removed.

The index eligibility keys (content retention, max files, non-Git, untracked) are not duplicated here: they already live in the `.xmustard.json` `index` section under the same narrowing-only rule (`rust-core/src/index/config.rs:131`, `IndexConfig::load`), and moving them is a migration the owner would have to ask for (OQ-5, decided 2026-12-06: no migration; the two files keep distinct jobs).

### Precedence

There are no keys that `xmustard.toml` may set and `settings.json` currently owns, so no present-day file-over-settings precedence case exists. The proposed chain is environment variable over file over `settings.json` over the compiled default for a future key only if both surfaces own it; environment precedence and the one-winner/no-union rule still apply. Two invariants sit above the chain: the file narrows and never widens or raises; and an operator-only key never comes from the file at all. `xmustard-ops config check` prints, for every key, its effective value and the source it came from (`default`, `file`, `env`, or `settings`). OQ-3 (decided 2026-12-06: the file wins over `settings.json` when a future key is added to both surfaces) applies only if such a key is added.

### `xmustard-ops config check`

`xmustard-ops config check [--config <path>]` loads the environment, the file and `settings.json`, then:

- refuses an unknown key, a bad value, an out-of-range number, and any operator-only key, naming the key, the value and the file; reports a clamped raise with its effective value and source;
- prints the effective configuration as a table, one row per key with its value and source;
- exits 0 when the configuration is valid, non-zero otherwise.

It changes nothing; it is a read-only validator and report. It runs against the same loading code the API and core startup use, so what it accepts is what the binaries accept.

## Boundaries (not decided here)

- G§5.9 (worker default-on), G§5.11 (decided 2026-12-06: WS-21B's isolation policy is no sandbox and no isolation keys; the surface is unchanged), G§5.12 (semantic lane default-on), G§5.8 (thresholds and parity wording), G§5.13 (no third-party or hosted model keys). None of these is expressed as a config key here.
- The surface adds no security guard and moves none: `secretpath`, `AdmitMemory`, the route-gate table, read-only mode and path confinement keep their guard shape and their refusal-path tests (§5.1 rule 7). A refused value stays refused; no key can turn a refusal into an acceptance, and no file can relax the exposure posture.
- `.xmustard.yaml`/`.yml`/`.json` guidance files, `settings.json`'s admin API, `clientPolicies`, the route-gate table and `tools_list_budget.json` are unchanged by the code row, except that `config check` reads and reports them.
- No existing environment variable is renamed, removed or reinterpreted. New variables follow `XMUSTARD_<SECTION>_<KEY>`, and each lands with a reader on a non-test path, a test, a documentation line and its WS-48 note (§6 A7).

## Owner questions (answered 2026-12-06)

- **OQ-1 (decided 2026-12-06: refuse startup; the static client's fail-open rule is unchanged).** Malformed configuration: the static hook client's refusal behavior is invariant — a malformed file is never silently replaced by defaults there (except `WorktreeRemove`, which must stay silent). For other startup paths, refuse startup (proposed) or log and continue with defaults?
- **OQ-2 (decided 2026-12-06: per client for v1, as proposed).** Hook failure policy per client (proposed for v1) or per event; whether any event may be `closed`, given `WorktreeRemove` must stay silent; and whether the daemon should grow a closed mode of its own for handler failures (proposed: not in v1; the HTTP-hook offline gap is a stated limitation, not something to build around).
- **OQ-3 (decided 2026-12-06: the file wins over `settings.json`, as proposed; trust and posture keys remain operator-only).** If a future key is added to both `xmustard.toml` and `settings.json`, which source wins.
- **OQ-4 (decided 2026-12-06: the workspace root, as proposed; no install-level path).** File location: the workspace root. The static hook client reads its own repository copy; an install-level path is not supported.
- **OQ-5 (decided 2026-12-06: no migration, as proposed).** Whether the `.xmustard.json` `index` section should migrate into `xmustard.toml` (`[engine.index]`) in a later row. Proposed: not in the code row; the two files keep distinct jobs (TOML: switches; `.xmustard.*`: guidance and index eligibility).

## Tests the code row runs

- `config check` refuses an unknown key and an out-of-range value, naming the key and the file.
- One test per precedence boundary: environment over file, `settings.json` over the compiled default, with the printed source asserted; no file-over-settings test applies today because no file-settable key is in `settings.json`. If a future key overlaps, add a file-over-settings test when OQ-3's answer (file wins) is first exercised.
- The file narrows: a lowered quota is accepted; a raised one is ignored and the default kept (the loader clamps, as the index loader does), with `config check` reporting the effective value and source. Hook `timeout_ms` is operator-only, so a repository attempt to lower it is rejected rather than applied.
- With the environment setting Codex `fail=closed`, a file setting `enabled=false` is rejected and the closed policy remains effective; test the refusal and effective policy. Operator-only keys are refused from the file, one test per class: tool schema, hook enablement and timeout, executable path (`core_bin`), posture (`profile`, `read_only`, `worker`), registration (`register.*`), daemon deployment (`hook.budget_ms`, `hook.socket`), reserved switches, memory trust and standing memory.
- `trusted_run_key_principals` unset everywhere keeps WS-29b's refusal; an environment-set list behaves exactly like a `settings.json`-set list; the sources are never unioned.
- Operator-configured disabled hooks take their refusal path; repository attempts to set `enabled=false` or lower the timeout are refused, and the environment `fail=closed` plus file `enabled=false` regression above proves the closed policy cannot be weakened. The fail-open default is pinned, with the `WorktreeRemove` must-stay-silent case asserted; an unparsable file is refused by the client rather than silently defaulted (WorktreeRemove excepted); `fail=closed` is tested only at the enforcement points the spec names, and no offline closed path exists for Claude HTTP-hook events.
- The `XMUSTARD_MCP_SCHEMA` override flip (`lean`/`full`) stays inside the code `TestToolsListStaysWithinByteCaps` exercises; the `CAPS` gate covers it; the absent query-parameter fallback on the HTTP `/mcp` endpoint reads the configured value, so `config check` and the sessions agree.
- The reserved `semantic` and `lsp` overrides parse and change nothing.
- The hook timeout reader maps `XMUSTARD_HOOK_TIMEOUT_MS` to the all-client value and lets `XMUSTARD_ENGINE_HOOKS_<CLIENT>_TIMEOUT_MS` take precedence for that client; assert both precedence and the legacy ignore-and-default behavior for invalid values of existing variables.

Gate for the code row: `MAC`/`BOXALL` per its row, plus `CAPS` (the tool profile flip), and `SECDOC` only if a route or gate row changes. Nothing resident changes, so `BUD` is not owed unless the code row makes it so.
