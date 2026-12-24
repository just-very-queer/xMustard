# xmustard-agent

xMustard's own agent loop, as a prototype. One small process runs a task against any
OpenAI-compatible chat-completions endpoint, with streaming on every request. It uses the
nine tools of a running xMustard API (over `/mcp`) and five local ones: `read`, `list`,
`edit`, `bash` and `task`. `task` delegates to a lighter sister model in the same process.

```
export XMUSTARD_MODEL_BASE_URL=https://host/v1
export XMUSTARD_MODEL_API_KEY=...            # or --api-key-file; never a flag value
export XMUSTARD_ORCHESTRATOR_MODEL=big-model
export XMUSTARD_SISTER_MODEL=small-model     # optional; without it there is no task tool
xmustard-agent -p "find and fix the failing test"
```

The workspace (`-workspace`, default the current directory) must be registered with the
API. `XMUSTARD_API_BASE`, `XMUSTARD_API_TOKEN` (or `XMUSTARD_TOKEN`) and
`XMUSTARD_WORKSPACE_ID` mean what they mean for the Pi adapter. `--json` prints one event
per line. `--read-only` removes `edit` and `bash`. `xmustard-agent -h` lists the rest.

| Exit | Meaning |
|---|---|
| 0 | the model finished with an answer |
| 1 | a model call failed, or the stream ended without its finish chunk |
| 2 | the run did not start (flags, workspace, API) |
| 3 | the step cap, the token cap or the endpoint's output limit ended the run |
| 130 | cancelled |

Exit 0 says that the model finished, not that its work is correct.

## Limits

- One attempt per model call, no retries. No compaction: a conversation over 1.5 MiB fails.
- A tool result is cut at 32 KiB, with a note.
- The file tools cannot leave the workspace. `bash` can: it runs with your user's rights and
  is not a sandbox. Variables named like credentials are removed from its environment, but
  it can read any file you can, including a key file and, on Linux, the agent's own
  environment under `/proc`.
- `bash` refuses commands that push, merge or edit branch protection, and pushes started
  from scripts fail as well. This stops a cooperating model, not a determined program.
- Known credential formats, the model key and the API token are removed from messages and
  events. Everything else the tools read goes to the endpoint you configure.

`scripts/demo/harness-demo.sh` runs the whole thing offline and measures its memory.
