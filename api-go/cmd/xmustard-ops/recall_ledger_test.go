package main

import (
	"testing"
	"time"

	"xmustard/api-go/internal/workspaceops"
)

// WS-N24: `xmustard-ops recall-ledger` reads a workspace's recall observability rows
// back and requires a workspace; a missing one is a usage error, and the emitted rows
// carry the delivered and suppressed ids.
func TestRecallLedgerCommand(t *testing.T) {
	dir, ws := t.TempDir(), "ws"
	e, out, errOut := testEnv(nil, "")
	if code := runGov(e, "recall-ledger"); code != exitUsage || out.Len() != 0 {
		t.Fatalf("no workspace: %d %s %s", code, out, errOut)
	}
	// an empty workspace answers with no rows, not an error
	if code := runGov(e, "recall-ledger", "--workspace", ws, "--data-dir", dir); code != 0 {
		t.Fatalf("empty read: %d %s", code, errOut)
	}
	got := decodeOut(t, out)
	if rows, _ := got["recalls"].([]any); len(rows) != 0 || got["workspace_id"] != ws {
		t.Fatalf("empty read %v", got)
	}
	// seed one event by hand under the principal's own session row and read it back
	sess := workspaceops.LedgerSession{WorkspaceID: ws, Client: "mcp", Session: "mcp-agent-a", Principal: "agent-a"}
	if !workspaceops.RecordSession(dir, workspaceops.LedgerEvent{LedgerSession: sess, Kind: workspaceops.LedgerRecall,
		Tool: "recall", Recall: &workspaceops.RecallLedger{Returned: 1, Delivered: []string{"ctx_1"}}}) {
		t.Fatal("the event was dropped")
	}
	if !workspaceops.FlushSessionLedger(dir, 10*time.Second) {
		t.Fatal("the ledger did not settle")
	}
	if code := runGov(e, "recall-ledger", "--workspace", ws, "--data-dir", dir); code != 0 {
		t.Fatalf("read: %d %s", code, errOut)
	}
	got = decodeOut(t, out)
	rows, _ := got["recalls"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows %v", got)
	}
	row := rows[0].(map[string]any)
	ev := row["recall"].(map[string]any)
	delivered, _ := ev["delivered"].([]any)
	if len(delivered) != 1 || delivered[0] != "ctx_1" {
		t.Fatalf("row %v", row)
	}
}
