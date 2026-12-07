# xMustard Pi extension

A [Pi](https://github.com/earendil-works/pi) extension that gives Pi xMustard's nine
tools (`ground`, `recall`, `remember`, `verify`, `search`, `explain`, `impact`,
`diagnostics`, `why_failed`) as direct HTTP calls to the xMustard Go API, with the same
names, descriptions and lean argument schemas as xMustard's MCP server
(`api-go/internal/mcpserver`, served at `/mcp`). Large results are
projected by Go's shared evidence module; the model gets a bounded projection plus a
recovery handle, and `xmustard_expand` (inactive until a handle exists) pages the exact
original in 64 KiB pages until it expires.

It also reduces what Pi's own tools put into context, through the evidence capture
route, which redacts every capture in every API build since v0.1.1. **Against a
v0.1.0 API these three fall back to Pi's own behavior**, because that API refuses
capture; see the note after the list.

- **Built-in tools** (`bash`, `read`, `grep`, `find`, `ls`, `edit`, `write`): a result
  larger than the projection target goes through Go's universal capture route and is
  replaced by its tool-family projection plus a recovery line. `isError` and `details`
  are kept.
- **Masking** at `turn_end`: tool results older than a number of turns become
  `[xmustard masked: …; handle …]` stubs through Pi `context_edit` entries. The mask
  advances only in polling windows. The latest failure and files being edited are
  never masked.
- **Compaction** at `session_before_compact`: a deterministic snapshot of at most 2 KB
  replaces Pi's model-written summary. Every text output it removes stays recoverable:
  larger outputs by their own handle, everything else through one retained index
  document that the snapshot names.

> **When they fall back, and what still works.** Capture fails closed on purpose: a
> captured original is retained and searchable, so it must be redacted first. A
> v0.1.0 API wires no streaming secret redactor into its `captureRedactor`, so there
> `POST .../evidence/capture` answers `503 redaction_unavailable` to every capture;
> a v0.1.1 or later API answers it only when its redactor is missing, and refuses one
> output with `422 secret_path` or `503 redaction_failed`
> (the failure table under [Compaction](#compaction-session_before_compact)). When capture is refused, large built-in
> results reach the model as Pi produced them, with the reason in
> `details.xmustard.reason`; masking masks only results that already carry a handle
> (xMustard's own reduced tool results and `xmustard_expand` pages); and Pi's own
> compaction runs whenever a summarized output or the index would need a new handle.
> The nine tools and `xmustard_expand` do not use the capture route, so they are
> unaffected.

## Pin

| | |
| --- | --- |
| Researched source | `earendil-works/pi` @ `8676a0dcd8f9f6bca78835e63c8cd31493c4154d` (package.json version `0.87.1`) |
| Installed package | `@earendil-works/pi-coding-agent@0.87.1` (npm, gitHead `f07218c4`), locked in `package-lock.json` |
| Compatibility | `8676a0d` is 17 commits after the `0.87.1` publish. Diffing the two revisions shows the extension API this adapter uses (`registerTool`, `on("tool_result")`, `getActiveTools`/`setActiveTools`, `ExtensionContext.signal`) is unchanged, and `registerProvider` (used by the test fixture) changed only compatibly (model configs gained a `type` that defaults to chat); the extension-surface additions are a `provider_stream_event` event, image and classifier provider configs, and extension-loader warnings. The masking and compaction hooks (`turn_end` with `context_edit` boundary entries, `session_before_compact` with a custom `CompactionResult`) are read from the installed 0.87.1 `dist` (`core/extensions/types.d.ts`, `core/agent-session.js`) and exercised by the e2e. |
| Node | >= 22.18 (tests run `.ts` directly with default type stripping) |

## Use

```bash
cd integrations/pi && npm ci --ignore-scripts      # project-local; nothing global
XMUSTARD_API_BASE=http://127.0.0.1:8042 XMUSTARD_API_TOKEN=... \
  ./node_modules/.bin/pi -e ./src/index.ts
```

Or list this directory as a Pi package (`package.json` declares `pi.extensions`).

| Variable | Default | Meaning |
| --- | --- | --- |
| `XMUSTARD_API_BASE` | `http://127.0.0.1:8042` | Go API base URL |
| `XMUSTARD_API_TOKEN` | unset | Bearer token. `remember`, capture and `hook` delivery need the `proposer` role, `verify` the `verifier` role; `agent` holds both. Sent as a header, never logged or echoed. Required when the API enforces auth. This is the name every xMustard client reads (the relay, the Cursor hook client, OpenCode), so one variable serves them all. |
| `XMUSTARD_TOKEN` | unset | The adapter's older name for the bearer token, kept as a fallback: `XMUSTARD_API_TOKEN` wins when both are set, and a setup that sets only `XMUSTARD_TOKEN` keeps working. |
| `XMUSTARD_WORKSPACE_ID` | unset | Workspace for calls that omit `workspace_id`. Unset: the registered workspace whose root contains Pi's working directory (longest root wins). The adapter never registers a repository; an unregistered directory is an explicit error. |
| `XMUSTARD_PI_DELIVERY` | `source` | `source` or `hook`; see below |
| `XMUSTARD_PI_TOOL_TIMEOUT_MS` | `60000` | Per-call deadline for tools and `xmustard_expand`; may only be lowered |
| `XMUSTARD_PI_PROJECTION_TIMEOUT_MS` | `5000` | Deadline for each projection or capture POST (and the workspace lookup those make); may only be lowered |
| `XMUSTARD_PI_BUILTINS` | all seven | Comma-separated built-ins projected through capture (`bash,read,grep,find,ls,edit,write`), or `none` |
| `XMUSTARD_PI_PROJECTION_TARGET_BYTES` | `32768` | Built-in results at or below this pass through; larger ones are projected to about it. Go's Pi policy target; may only be lowered (min 1024) |
| `XMUSTARD_PI_MASK` | on | `off` disables `turn_end` masking |
| `XMUSTARD_PI_MASK_AFTER_TURNS` | `10` | A result at least this many turns old may be masked |
| `XMUSTARD_PI_MASK_EVERY_TURNS` | `5` | The mask advances only on turns divisible by this (the polling window) |
| `XMUSTARD_PI_MASK_MIN_BYTES` | `2048` | Smaller results are never masked (min 1025) |
| `XMUSTARD_PI_COMPACTION` | on | `off` keeps Pi's own compaction |
| `XMUSTARD_PI_WRAP_BASH` | off | `1`/`on`/`true`/`yes` rewrites each `bash` tool call's `command` to `xmustard-core run --workspace <id> -- bash -c <quoted command>` before Pi executes it (WS-44e, PAR-ADP-09). The wrapper reads `XMUSTARD_API_TOKEN` from its own environment, so it must hold the same token this adapter does; with only `XMUSTARD_TOKEN` set the two differ and the call runs natively |

Loading the extension only registers tools and handlers: it starts no sidecar,
socket, timer or network call. At `session_start` it asks `GET /api/auth/whoami` (2 s
bound) which of the nine tools this caller may use, as the MCP server does for
`tools/list`, and deactivates the rest: a reader token is not offered `remember` or
`verify`. When the API cannot say (unreachable, 401, an older API) all nine stay active
and the API still enforces every call.

## Delivery paths and provenance

- **source** (default): `execute` calls the tool route with
  `X-Xmustard-Delivery: xmustard.evidence/v1`. Go captures the handler's output and
  samples repository identity before and after it, so results are
  `captured_identity: "bound"` when the two samples agree, and their pages then report
  `current` or `stale` (otherwise `unknown`).
- **hook**: `execute` fetches the raw result and the `tool_result` hook POSTs it to
  `/api/workspaces/{ws}/evidence`. Go receives bytes produced earlier by an untrusted
  client, so these observations are always `captured_identity: "unknown"` and every
  page is `stale: true`. The adapter never supplies a repository identity of its own.
  The `args_digest` it sends uses the Go middleware's formula (tested against Go's
  values); it is client-supplied audit metadata that Go does not verify.

These two paths serve the nine xMustard tools. Pi's built-ins go through the capture
route (below); results of any other tool pass through unchanged. A reduced result ends
with one line
`[xmustard evidence] {"handle": …, "captured_identity": …, "expires_at": …}`
(then an `[xmustard injection-check]` line if the projection matched instruction patterns);
`xmustard_expand` answers with a `[xmustard page] {…}` header (offset, next_offset,
eof, freshness, captured/current key) followed by the bytes, as text when the page is
valid UTF-8 on its own and standard base64 otherwise. Tool `details` always carry the
exact base64. With `pattern` (RE2), `query` (literal) or `lines` (`A-B`),
`xmustard_expand` searches the original instead (Go scans it in 1 MiB chunks up to
`max_matches`, default 40) and answers with a `[xmustard search] {…}` header
(matches, next_offset, next_line, freshness) followed by numbered lines (`12:` a
match, `11-` context); pass `offset=next_offset` with `start_line=next_line` to
continue.

Failure behavior:

| Case | Result |
| --- | --- |
| Go unreachable, HTTP >= 400, timeout, abort | Error result with a bounded explicit message |
| Tool reported an error | Stays an error, in both delivery paths |
| Projection fails (hook path), original <= 64 KiB | Original passed through byte-exact; reason in `details.projection_error` |
| Projection fails, original > 64 KiB | Explicit size error (error result); original not delivered |
| Response larger than bound (16 MiB raw, 8 MiB envelope, 1 MiB page) | Explicit size error |
| Expired / revoked / other principal / unknown handle | Explicit `410` / `403` / `404` error; never re-served |

`execute` forwards Pi's `AbortSignal`, so an aborted turn closes the HTTP request and Go
cancels the handler. The projection uses `ctx.signal` when Pi supplies one. In real Pi
runs `ctx.signal` is always present in `tool_result`, so the signal-absent path is proven
by unit tests only: there, the deadline alone bounds the request.

## Built-in tools

The `tool_result` handler looks at `bash`, `read`, `grep`, `find`, `ls`, `edit` and
`write` (or the `XMUSTARD_PI_BUILTINS` subset). A result of text blocks larger than the
projection target (32 KiB) is posted as a Pi `tool_result` body (`toolName`,
`toolCallId`, `sessionId`, `input`, `content`, `isError`; not `details`, which the model
never sees) to `POST /api/workspaces/{ws}/evidence/capture?format=pi&client=pi`. Go
redacts it into the spool, selects the tool-family reducer (shell, test, read, grep,
list, …) and returns the projection plus a handle. The adapter replaces the content with
the projection and the `[xmustard evidence]` line, leaves `isError` as Pi set it, and
keeps Pi's `details` with an `xmustard` member added (path, handle, raw and projected
bytes, reducer, family). Captured bytes arrive after the fact, so they are always
`captured_identity: "unknown"`.

Smaller results, results with images, and results of other tools are not projected
and do not reach Go here (Go would return a small result unchanged); masking and
compaction (below) retain the text of the ones they remove later, so that nothing
masked or compacted away is lost. The session's
workspace is resolved as for the nine tools, within the projection deadline. Built-in
captures send `tool_version=pi-coding-agent/<Pi VERSION>`.

`xmustard_expand` is inactive at `session_start` unless the branch already names a
handle (a mask stub, an xMustard compaction or a projected result), so a resumed,
reloaded or forked session can still recover what it masked or compacted.

## Masking (turn_end)

Each `turn_end`, the adapter counts the assistant turns on the branch. On turns
divisible by `XMUSTARD_PI_MASK_EVERY_TURNS` (the polling window), it appends a
`context_edit` for every tool result that is at least `XMUSTARD_PI_MASK_AFTER_TURNS`
turns old and at least `XMUSTARD_PI_MASK_MIN_BYTES`. The edit replaces the result's
model-visible content with a stub:

```text
[xmustard masked: 800 lines, 3092 bytes of bash output; turn 1; handle xm1.…; workspace_id w; expires …] Recover it with xmustard_expand(workspace_id="w", handle="xm1.…", offset=0), or search it with pattern=<RE2> or lines=A-B.
```

A masked error keeps `isError` and adds its first and last non-empty lines to the stub.
Between windows, no earlier message changes, so the provider's prompt cache survives.
These results are never masked:

- the latest failing result on the branch;
- a `read`, `edit` or `write` result for a file that an `edit` or `write` changed
  within the last `AFTER_TURNS` turns;
- tools other than the built-ins, the nine xMustard tools and `xmustard_expand`;
- results with images.

A result that already has a handle reuses it: a built-in or xMustard projection, or an
`xmustard_expand` page, whose stub then names the page offset. Any other result is
first retained through the capture route with `format=raw&target=1024`, so the handle
recovers exactly the text the model saw. If that fails, the result stays unmasked.
At most 64 results are retained per window; the rest wait for the next one.
Handles expire (24 h by default). A handle that expires within an hour counts as
absent, so the text is retained again under a fresh one, and the stub names the
expiry (`; expires <RFC 3339>`). When a stub's handle has expired, the next `turn_end`
(window or not) rewrites it from the raw entry, which the session still holds.
Tool paths resolve as Pi's tools resolve them (`@` prefix, `~`, `file://`, unicode
spaces), so `@src/a.go` and `src/a.go` are the same active file.
Pi's session is append-only: the original entry is kept and only the `context_edit`
entry is added. Pi composes boundary handlers, so the adapter returns the entries that
earlier handlers proposed plus its own, and skips targets another handler already
edits.

## Compaction (session_before_compact)

The adapter returns its own `CompactionResult`, so Pi does not call a model to
summarize:

- `summary`: at most 2 KB of UTF-8, in priority tiers:
  1. a header that says the snapshot is derived from this session and is not
     verified memory;
  2. the goal (the first user message) and the latest request;
  3. up to 3 open failures (a failure with no later success of the same command or
     path), each with its handle and its last line of tool output;
  4. modified and read files;
  5. memory proposals still pending, and this session's memory decisions (remember
     results with their verification mode, verify verdicts);
  6. the last progress (the last assistant text) and an earlier non-xMustard
     summary;
  7. as many recoverable outputs as fit, newest first, then `(+N more in the index)`.
- the index: when everything does not fit in 2 KB, one document is retained
  (`tool=pi_compaction`) and named on the summary's second line. It holds the
  snapshot unclipped, every open failure and handle (with expiry), an earlier
  model-written summary in full, and the compacted messages, with tool outputs above
  1 KiB by handle and smaller ones inline. When the whole document fits in 2 KB, it is
  the summary and no index is retained.
- `details`: `readFiles` and `modifiedFiles` (Pi's shape), and
  `xmustard: {version: "xmustard.pi-compaction/v1", derived: true,
  verified_memory: false, workspace_id, snapshot, handles[], carried, expired_dropped,
  index?, summary_bytes}`. Every summarized tool output above 1 KiB has a live handle
  (one that outlives the next hour): a live existing one is reused, the rest are
  retained first (`target=1024`). Handles recorded by an earlier xMustard compaction
  are carried forward (up to 1,024 in details; the index names all of them); expired
  ones are retained again from the branch or counted in `expired_dropped`.

Pi's own compaction runs instead in three cases:

- the user gave `/compact` instructions, which only Pi's summarizer can honor;
- capture is unavailable (paused after an outage, unreachable, or no redactor) while
  some summarized output still needs a handle;
- retaining any output or the index fails, more than 512 outputs would need
  retaining, or the index would exceed 8 MiB.

Failure behavior of the capture paths:

| Case | Result |
| --- | --- |
| Capture refused (`503 redaction_unavailable`, or 401/403 for this principal), Go unreachable or hung | Pi's own result stays; the reason goes into `details.xmustard.reason`; capture pauses for 30 s |
| Capture refused for one output (507 quota, 413 size, `422 secret_path` for a file under the secret-path denylist, `503 redaction_failed`) | Pi's own result stays, with the reason; capture stays on |
| Go could not shape a Pi payload (`shape.mode` not `replace`) | Pi's own result stays; the reason goes into `details.xmustard.reason` |
| Workspace not resolved | Pi's own result stays, with the reason; masking only masks results that already have a handle |
| Retaining one masked result fails | That result stays unmasked; the others are masked |

## Tests

```bash
npm run check                   # typecheck + unit tests (in-process HTTP server)
../../scripts/e2e/pi-adapter.sh # real Pi CLI + real Go API + Rust core
```

`src/tools.ts` mirrors `api-go/internal/mcpserver/tool_<name>.go`. The unit tests
compare it with the tools/list snapshot that the Go tests generate
(`api-go/internal/mcpserver/testdata/tools_list.json`; regenerate with
`XMUSTARD_UPDATE_GOLDEN=1 go test ./internal/mcpserver`), so a description or schema
changed on one side fails without the live e2e.

The e2e needs native PostgreSQL server binaries (`initdb`, `postgres`, `psql`) on PATH.
`diagnostics` reads its baseline from Postgres (optional and off in xMustard's default),
so the script starts a disposable cluster: temp dir, loopback on a random port, private
socket, deleted afterwards. It configures the cluster through the existing settings and
bootstrap routes and seeds one diagnostic through `diagnostics/run`. Without the binaries
the script stops, unless `XM_E2E_ALLOW_NO_POSTGRES=1`, which accepts diagnostics as
error-only.

The e2e drives the pinned `pi` CLI (JSON and RPC modes). The model is pi-ai's faux
transport scripted by `test/fixtures/scripted-provider.ts`, which records every model
request. No provider is contacted, and each Pi run gets an empty HOME, an empty agent
dir and a scrubbed environment. Coverage: schema conformance with MCP `tools/list`;
all nine tools succeeding (diagnostics through the Postgres fixture); results reaching
the next model request; errors staying errors;
`xmustard_expand` activation and exact 64 KiB paging; bound, stale and unknown labels;
API restart; expiry; two concurrent Pi processes; RPC abort; tool and projection
deadlines; unreachable Go, including an activated `xmustard_expand` whose endpoint
fails; pass-through of a successful and a failing `read` and a successful `bash`; auth (401 without a token,
principal binding, token rotation, cross-principal denial, no token in output). The
e2e also samples RSS every 100 ms per process tree (xMustard, Pi, Postgres fixture);
see `summary.json` → `resources`.

Every API build redacts captures with the WS-05 secret rules
(`api-go/cmd/xmustard-api/capture_redactor.go`), so built-in results, masking and
compaction work against a production API; a server without a redactor answers
`503 redaction_unavailable` and they fall back as described above. The e2e builds the
API with `-tags xmustard_e2e`, which chains a test-only marker
(`capture_redactor_e2e.go`, `XM_E2E_SECRET_*`) in front of the production redactor.
WS-24 coverage: a failing `bash` and a large `read` projected with handles (isError
and Pi's `details` kept, the e2e marker and a GitHub-shaped token redacted before
retention, the original paged back exactly),
small built-ins untouched, masking stubs appearing only after the window turns while
the latest failure and a file edited in the window stay, stubs recovering their
originals and the raw session entries kept (`get_entries`), a snapshot compaction via
RPC `compact` reaching the next model request with every summarized output
recoverable from `details`, and a reader token not offered `remember`/`verify`.

**The e2e passes 21 of 21, since `9ea53650` (2026-10-24).** Earlier, seven tests of the
first suite (6 to 9, 12, 14 and 16: hook delivery, concurrency, API restart, expiry, the
projection deadline, an activated `xmustard_expand` whose endpoint fails, and auth) failed
on a fresh fixture because the initial `impact` call returned about 400 bytes and issued no
handle. The fix does not use `impact`: the adapter sends `client=pi` on its evidence posts,
so Go applies the Pi projection profile to both source and hook captures, and the large
cases seed one long-titled recall entry whose result pages. The large-result case exercises a
wrapped `bash` built-in, and the separate `impact` e2e checks only that delivery uses the
source path. The repository-mutation case seeds a bound source capture, then verifies that a
repository change marks its pages stale. The WS-24 suite passes 3 of 3.

`tool_call` input rewriting to wrap commands (PAR-ADP-09) is built here, since WS-41
shipped the `xmustard-core run --` wrapper it needed. Set `XMUSTARD_PI_WRAP_BASH=1` and
each `bash` tool call's `command` is rewritten in place to
`xmustard-core run --workspace <id> -- bash -c <quoted command>` before Pi runs it, so
the output is reduced and retained server-side. Each rewritten call also gets a fresh private
success token: the wrapper removes it from the child environment and only returns it after a
successful capture; the extension validates and strips it before model context. The token
stops the extension from trusting output the wrapper did not capture. It is not a boundary
against a command that deliberately inspects its parent: the token is still in the wrapper's
own environment and in the outer shell's argument list. Moving it to a file the wrapper reads
and unlinks before spawning, and making the wrapper non-dumpable, is follow-up work.

The `bash -c` matters. The wrapper executes the program after `--` directly rather than
through a shell, so a command that is not one program name — a pipeline, a redirect,
`cd sub && make` — would otherwise be executed as a file name or would run outside the
wrapper. `bash` is named rather than `sh` because the tool is Pi's `bash` and on a
Debian-family host `/bin/sh` is dash, where `[[ ... ]]` and arrays fail. Both the
workspace id and the command are single-quote escaped: the id arrives from
`XMUSTARD_WORKSPACE_ID` as the user wrote it and never passes the registry's charset
check.

It is off by default because it changes what Pi executes. A command that is blank,
already wrapped, or in a session with no resolvable workspace is left exactly as the
model wrote it, and so is every tool that is not `bash`.

Two conditions decide the wrap against the API. The wrapper authenticates with
`XMUSTARD_API_TOKEN` from its own environment (the same name this adapter reads first,
with `XMUSTARD_TOKEN` as a fallback), and a `tool_call` hook cannot change the child
environment; a token on the command line would land in Pi's transcript, the masking
walk and every capture body. So the wrapper's effective token must be this process's
own, which is why a session that sets only `XMUSTARD_TOKEN` runs natively. The
wrapper also defaults to its own API base, so a session whose `XMUSTARD_API_BASE` is
unset while this adapter is pointed elsewhere would capture into a different server.
So the argv names the wrapper only when the wrapper's token is this process's own
token and its API base is this adapter's base. Otherwise the command runs natively,
and `projectBuiltin` captures it through the adapter, which can authenticate — where
that tool is configured for projection and the result is over the projection target,
since neither holds for a tool outside `XMUSTARD_PI_BUILTINS` or a small result.

A wrapped result carries its `[xmustard evidence]` handle in the text, and that handle
activates `xmustard_expand` whatever `XMUSTARD_PI_BUILTINS` says — including `none`,
where the result itself is not projected.
