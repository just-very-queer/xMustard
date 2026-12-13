package main

import (
	"xmustard/api-go/internal/workspaceops"
)

// `recall-ledger` (WS-N24) reads back a workspace's recall observability rows: which
// entry ids each recall delivered and which it suppressed, each with an enumerated
// reason, and never any content. It is the operator's answer without replaying the
// prompt the recall asked. The rows are the session ledger's own, under its "session"
// retention class.
func init() {
	governanceCommands["recall-ledger"] = func(e opsEnv, args []string) int {
		fs, dataDir := e.dataDirFlagSet("recall-ledger")
		workspace := fs.String("workspace", "", "workspace id")
		session := fs.String("session", "", "execution key of one session (default: the workspace's recent sessions)")
		limit := fs.Int("limit", 20, "most rows listed")
		if fs.Parse(args) != nil || fs.NArg() > 0 || *workspace == "" {
			return e.usage(recallLedgerUsage)
		}
		rows, err := workspaceops.RecallEvents(*dataDir, *workspace, *session, *limit)
		if err != nil {
			return e.fail(err)
		}
		return e.emit(map[string]any{"workspace_id": *workspace, "session": *session, "recalls": rows})
	}
}

const recallLedgerUsage = "usage: xmustard-ops recall-ledger --workspace ID [--session EXECUTION_KEY] [--limit N] [--data-dir DIR]"
