#!/usr/bin/env bash
# End-to-end demo of xMustard's own agent loop (api-go/cmd/xmustard-agent).
#
#   scripts/demo/harness-demo.sh                 # offline: a scripted model, no network
#   scripts/demo/harness-demo.sh --out DIR       # keep transcript, report.json, report.md in DIR
#   scripts/demo/harness-demo.sh --scenario session   # offline: three turns of one session
#
# It builds the binaries, plants one bug in a temporary git repository, starts
# xmustard-api and the Rust core on a temporary data directory and a random loopback port,
# and runs `xmustard-agent -p "find and fix the failing test"`. Offline, the demo passes
# only if the test passes afterwards, the transcript shows every step, and the process
# tree stays under 100,000,000 bytes of PSS (measured on Linux only).
#
# The session scenario feeds three prompts to the interactive mode through a pipe instead:
# where the rule is, fix it, what changed. It also checks that ground and recall ran once
# and that every request starts with the same bytes, which a provider's cache needs. It
# is always offline.
#
# With XMUSTARD_MODEL_API_KEY and XMUSTARD_MODEL_BASE_URL set it runs the same task on
# that endpoint (XMUSTARD_ORCHESTRATOR_MODEL is required, XMUSTARD_SISTER_MODEL optional)
# and only reports whether the test passes; the memory line still applies.
#
# XMUSTARD_CORE_BIN reuses a core build; without it the release core is built.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
for tool in go git python3; do
	command -v "$tool" >/dev/null || { echo "harness-demo: missing $tool" >&2; exit 2; }
done
exec python3 -B "$here/harness_demo.py" "$@"
