# xMustard plugin for OpenCode

This plugin connects OpenCode to a running xMustard daemon (`xmustard-api`). It is
written against the OpenCode 2.x plugin API and checked against the installed
OpenCode 2.0.1 and 2.4.5; one default export also carries a 1.x entrypoint. It does
these things:

- **MCP.** It adds the xMustard server (the nine tools, over the daemon's Streamable
  HTTP endpoint `/mcp`) unless your config already has a server of that name. The entry
  binds the session to the project's workspace.
- **Reduction.** When a tool result is larger than the projection target (32 KiB), the
  plugin posts the text the model would read to xMustard's capture route. xMustard
  retains the original behind a handle and sends back a projection that ends with a
  recovery line. The model reads the projection instead. OpenCode's structured
  `output` and its metadata stay as they were.
- **Masking (2.x and 1.x).** A result older than 10 assistant turns is replaced, in
  each model request, by a one-line stub naming its handle. The stored session keeps
  the original. The latest failure is never masked.
- **System injection (2.x).** The ground line (workspace, failed runs, stale and
  pending memory) is added to the request's system parts once per session, as a
  SessionStart substitute. The ground request is budgeted (`sections=summary,runs,memory`
  with a 6,000-character cap), so a large session history cannot push it past the
  plugin's 64 KiB read cap and drop the line. A count that a reduced section reports in
  `output_budget.sections.<name>.total` (the counts stage) or in `output_budget.signals`
  (an omitted section) is still rendered. After an unreachable or timed-out daemon the
  lookup pauses for 30 seconds, so a session not yet injected does not pay the 1.5 s
  timeout on every model request. The per-entry standing-memory projection stays the
  server's; `ground` returns it in full.
- **Compaction snapshot (2.x).** At OpenCode's session `compaction` hook the plugin
  supplies the summary itself (`result`), so the model is never asked to summarize.
  The ≤2 KiB snapshot names the goal, open failures, files, memory proposals and the
  large outputs that compaction would remove from context, each behind a live handle;
  the model's summary is replaced, not requested. The summary names the newest 64
  handles; when more were retained, one further handle names an index document that
  lists every one, so nothing retained is left without a pointer.
- **Description trimming (O13, 2.x).** Another MCP server's tool descriptions above
  1 KiB are shortened to their first sentence through the tool transform. Which tools
  count as another server's is decided against the configured MCP server names (read
  from the mcp transform's `list()`, because the tool editor does not expose them): a
  tool whose namespace (`options.namespace`, where 2.x keeps it) or id prefix names one
  of those servers. OpenCode's own plugin tools are namespaced too (`opencode`,
  `opencode.session`, `automation`), so a namespace alone is not enough, and with no
  configured names known the transform trims nothing rather than everything. xMustard's
  own nine descriptions are never touched (the server budgets them).

Every failure leaves OpenCode's own result in place. This covers the daemon being
unreachable, a capture being refused, a result xMustard could not shape, and a
compaction snapshot that cannot retain a handle (OpenCode's own summary then runs).
After an outage, or a refusal because no secret redactor is configured, the plugin
stops asking for 30 seconds.

## Install

1. Start the daemon and load the repository (`xmustard-ops workspace load --root-path
   /abs/repo`), as in the top-level README.
2. Set `XMUSTARD_API_TOKEN` (and `XMUSTARD_API_BASE` if the daemon is not on
   `http://127.0.0.1:8042`) in the environment OpenCode starts from.
3. Add the plugin's directory to `opencode.json` (the project's or
   `~/.config/opencode/opencode.json`). A configured plugin must be a directory; OpenCode
   2.0.1 loads its `server` or `index` module, here `index.ts`, with Bun, so nothing is
   built or installed:

```jsonc
{
  "plugins": [
    "/abs/path/to/xMustard/integrations/opencode"
    // or, with options:
    // { "package": "/abs/path/to/xMustard/integrations/opencode", "options": { "projectionTarget": 16384 } }
  ]
}
```

OpenCode 1.x takes `"plugin": ["/abs/path/.../integrations/opencode"]`, with options
as `[path, options]`. It loads the package's `main` and calls the default export's
`server`. This path was checked against the 1.18.33 source only; no 1.x is installed
here.

Without the plugin, `xmustard-ops mcp-config --root "$PWD" --client opencode` prints
the MCP entry alone, in 2.x's form (`mcp.servers.xmustard`). OpenCode substitutes
`{env:XMUSTARD_API_TOKEN}` when it reads the file. OpenCode 1.x takes the same entry
one level up, under `mcp.xmustard`, and 2.x still reads that form.

## Options

An option in the plugin entry wins over its environment variable. Budgets and timeouts
can only be lowered.

| Option | Variable | Default | Meaning |
| --- | --- | --- | --- |
| — | `XMUSTARD_API_BASE` | `http://127.0.0.1:8042` | The daemon. Read from the environment only, so a repository's config cannot send the token elsewhere. |
| — | `XMUSTARD_API_TOKEN` (or `XMUSTARD_TOKEN`) | none | Bearer token. Read from the environment only. |
| `workspaceId` | `XMUSTARD_WORKSPACE_ID` | the registered workspace containing OpenCode's directory | Which workspace captures and the MCP session use. |
| `server` | — | `xmustard` | The MCP entry's name, and so its tools' prefix (`xmustard_recall`). |
| `mcp` | `XMUSTARD_OPENCODE_MCP` | on | `false`/`off`: do not add the MCP entry. |
| `tools` | `XMUSTARD_OPENCODE_TOOLS` | `shell, bash, grep, glob, list, webfetch, execute` | Tools whose results are reduced (an array, a comma list, or `none`). |
| `foreignMcp` | `XMUSTARD_OPENCODE_FOREIGN_MCP` | on | Also reduce other MCP servers' tools called directly. |
| `projectionTarget` | `XMUSTARD_OPENCODE_PROJECTION_TARGET_BYTES` | 32768 | Results at or below this many bytes pass through. |
| `captureTimeoutMs` | `XMUSTARD_OPENCODE_CAPTURE_TIMEOUT_MS` | 5000 | Per capture. |
| `mask` | `XMUSTARD_OPENCODE_MASK` (`off`) | on | `false`, or `{ afterTurns: 10, everyTurns: 5, minBytes: 2048 }`. Also `XMUSTARD_OPENCODE_MASK_AFTER_TURNS`, `_EVERY_TURNS`, `_MIN_BYTES`. |
| `compaction` | `XMUSTARD_OPENCODE_COMPACTION` (`off`) | on | The snapshot in place of OpenCode's summary (2.x). `false`, or `{ snapshotBytes: 2048 }`; also `XMUSTARD_OPENCODE_SNAPSHOT_BYTES`. |
| `system` | `XMUSTARD_OPENCODE_SYSTEM` (`off`) | on | Inject the ground line into each request's system parts (2.x), once per session. |
| `trim` | `XMUSTARD_OPENCODE_TRIM` (`off`) | on | Shorten another MCP server's tool descriptions above 1 KiB to their first sentence (O13, 2.x). `false`, or `{ maxBytes: 1024 }`; also `XMUSTARD_OPENCODE_TRIM_BYTES`. |

## What each hook does

| API | Hook | What the plugin does |
| --- | --- | --- |
| 2.x | `mcp.transform` | Adds the `xmustard` remote entry: `url` with `client=opencode` and `workspace`, `Authorization` and `X-Xmustard-Workspace` headers, `oauth: false`. OpenCode 2.0.1 appends `codemode=false` to a remote URL; the daemon ignores it. It also records the configured server names the description trimming reads. |
| 2.x | tool `execute.after` | Reduces a large text result of a listed tool, or of another server's MCP tool called directly: `result.content` becomes the projection and `metadata` gains `truncated: true` and an `xmustard` record (handle, sizes, reducer). A failed call's message is reduced the same way, through the error's own class. Calls made inside a code-mode `execute` program are left to the program, and the `execute` result is reduced like any other. |
| 2.x | tool `execute.before` | Tracks `execute` calls in flight, to tell code-mode calls apart. |
| 2.x | session `context` | Masks older results in the request's messages (copies; nothing stored changes), then adds the ground line (asked for budgeted) to the request's system parts when the session has not seen it yet. The set of masked results only grows every 5 turns, so the prompt prefix stays stable between windows. The latest failure is never masked. |
| 2.x | session `compaction` | Supplies the ≤2 KiB snapshot as `result`, so no model call writes the summary. Every output of 1 KiB or more the snapshot would remove is retained behind its own handle first (in batches of 4, honouring the hook's abort signal), and past 64 handles one index document is retained behind a further handle the summary names; when any retention fails the hook leaves `result` unset and OpenCode's own summary runs. |
| 2.x | tool `transform` | Shortens another MCP server's tool descriptions above 1 KiB to their first sentence; xMustard's own nine are never touched. |
| 1.x | `config` | Adds the same MCP entry under `mcp`. |
| 1.x | `tool.execute.after` | Reduces a built-in's `output.output` or an MCP result's `content`. 1.x never passes a failed call to this hook. |
| 1.x | `experimental.chat.messages.transform` | Masks older results (through `state.output`, or `state.error` for a failure) with the same window policy as 2.x; the latest failure is never masked, and a stub whose handle is about to expire is refreshed. |

Left alone: `read` (OpenCode numbers and pages it itself, so xMustard only observes
it), edits, results with images or files, xMustard's own nine tools (already bounded
at the source), and anything at or below the target.

OpenCode 2.x reaches MCP tools through code mode (`execute`) unless a server entry
sets `codemode: false`. To call the nine tools directly, define the `xmustard` entry
yourself with `"codemode": false`; the plugin never replaces an entry of that name.

Recovery: the last line of a projection names the handle and an `xmustard://evidence/…`
resource URI. Read the resource through the MCP server, or search the original with
`GET /api/workspaces/{ws}/evidence/search?handle=…&pattern=…`.

## The capture contract

The plugin posts one flat body to `POST /api/workspaces/{ws}/evidence/capture?format=opencode&client=opencode`:

```json
{ "tool": "shell", "sessionID": "ses_…", "id": "call_…", "input": { "command": "go test ./..." },
  "content": "<the text the model reads>", "metadata": { "exit": 1, "truncated": false } }
```

A failed call posts `"error": "<message>"` instead of `content`. Only number and
boolean metadata travel. The structured 2.x `result.output` and 1.x `metadata.output`
repeat the text and are never posted. The answer's `shape.payload` is
`{ "content": "<projection>" }` (`api-go/internal/evidence/shapes.go`, opencodeShaper).

## Checks

- `node --test test/unit.test.ts` runs the unit tests against a fake daemon. It imports
  the `.ts` sources directly, so it needs a Node built with TypeScript support; Node 22
  builds without the TS compiler fail with `ERR_NO_TYPESCRIPT` (verified on 22.22.1;
  green on 26.7.0, which `.github/workflows/check.yml`'s `integrations-opencode` job pins).
- `npm run typecheck` (after `npm install`) checks the code against `@opencode/plugin` 2.0.1.
- `npm run check` runs both, and is the CI job's command.
- `node test/fixtures/record.mjs` re-records `test/fixtures/2.0.1/*.hook.json` and the Go
  capture bodies in `api-go/internal/evidence/testdata/opencode/2.0.1/`. It runs the tool
  result code of the installed OpenCode 2.0.1 binary, found there byte for byte. No
  model runs, and OpenCode is not started.
- `node test/smoke/smoke.mjs` runs the installed OpenCode (`opencode2`) in a throwaway
  home. A local fake plays the daemon and an OpenAI-compatible model, so no paid model
  runs. The smoke checks the plugin load, the MCP binding, a reduced shell result
  reaching the model, the injected ground line, the `mcp-config` form, masking, a
  configured peer server's long tool description reaching the model trimmed, and the
  compaction snapshot through a private `opencode2 serve` (a prompt, then
  `POST /api/session/{id}/compact`, with the fake model recording no request for it).
  The Stage A capture-body check is gated on the running version: 2.0.1's preview and
  2.4.5's head/tail preview are each asserted only on that version. It passed 17/17 on
  OpenCode 2.4.5; the 2.0.1 run predates the compaction, system and trimming stages.
