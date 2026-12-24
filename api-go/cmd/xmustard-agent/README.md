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
xmustard-agent -p "find and fix the failing test"   # one task, then exit
xmustard-agent                                      # a session: prompts from standard input
```

The workspace (`-workspace`, default the current directory) must be registered with the
API. `XMUSTARD_API_BASE`, `XMUSTARD_API_TOKEN` (or `XMUSTARD_TOKEN`) and
`XMUSTARD_WORKSPACE_ID` mean what they mean for the Pi adapter. `--json` prints one event
per line. `--read-only` removes `edit` and `bash`. `xmustard-agent -h` lists the rest.

## Sessions

Without `-p` the command holds one conversation until end of input or `/exit`. `ground` and
`recall` are fetched once, on the first turn, and history is only appended to, so an
endpoint's prompt cache keeps hitting. `-max-steps` then applies to each turn and
`-max-tokens` to the session.

On a terminal it shows a prompt, streams the answer and prints one dim line per tool call.
Through a pipe it reads one prompt per line and prints the same lines without prompt or
colour (`NO_COLOR` also turns colour off). `--json` adds `turn_start` and `turn_end` events
and moves command output to stderr.

| Input | Effect |
|---|---|
| `/help`, `/exit`, `/quit` | the command list; leave |
| `/clear` | new session: forgets the conversation and the token count, fetches `ground` and `recall` again |
| `/usage`, `/tools`, `/model` | this session's model requests; the tools offered; the models |
| other line starting with `/` | an error, never sent; put a space before a prompt that starts with `/` |
| line ending in `\` | continues on the next line; a prompt may have 64 KiB |
| Ctrl-C during a turn | cancels the turn; again within two seconds: leaves at once |
| Ctrl-C at the prompt | leaves, or drops a continued prompt; a half-typed line counts as empty |

A cancelled turn stays in the conversation: finished tool results are kept, an interrupted
or unstarted call is answered with a note, unfinished answer text is dropped, and a line
tells the model not to resume by itself. After a failed model call the prompt and finished
tool results stay, so "try again" works. A full conversation or a spent token cap needs `/clear`.

An interactive session exits 0 on `/exit` or end of input whatever its turns did, 130 on an
interrupt, SIGTERM or SIGHUP, 2 when it could not start and 1 when standard input fails or
nobody reads standard output any more.

## Exit status with -p

| Exit | Meaning |
|---|---|
| 0 | the model finished with an answer |
| 1 | a model call failed, or the stream ended without its finish chunk |
| 2 | the run did not start (flags, workspace, API) |
| 3 | the step cap, the token cap or the endpoint's output limit ended the run |
| 130 | cancelled |

Exit 0 says that the model finished, not that its work is correct.

## Limits

- No line editing or prompt history beyond what the terminal itself gives.
- Leaving with a second Ctrl-C does not wait for a command that ignores SIGTERM.
- A rate limit, an overloaded or failing endpoint, a timeout and a lost connection are
  retried up to 10 times, with waits of up to 8 s or what `Retry-After` asks (at most
  5 minutes), unless part of the answer was already shown. Every attempt counts toward the
  caps. Other failures end the turn at once.
- No compaction: a conversation over 1.5 MiB fails.
- A tool result is cut at 32 KiB, with a note.
- The file tools cannot leave the workspace. `bash` can: it runs with your user's rights and
  is not a sandbox. Variables named like credentials are removed from its environment, but
  it can read any file you can, including a key file and, on Linux, the agent's own
  environment under `/proc`.
- `bash` refuses commands that push, merge or edit branch protection, and pushes started
  from scripts fail as well. This stops a cooperating model, not a determined program.
- Known credential formats, the model key and the API token are removed from messages and
  events. Everything else the tools read goes to the endpoint you configure.

`scripts/demo/harness-demo.sh` runs the whole thing offline and measures its memory;
`--scenario session` does so for three turns of one session.
