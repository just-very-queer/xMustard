package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"xmustard/api-go/internal/workspaceops"
)

// WS-N27 end to end over HTTP with a real core: a skip reason leaves the goal
// blocked and unverified, and only an authenticated human approver's
// `human_approved` completes it, still labelled unverified (never a fake pass).
// It is skipped when no release core is built, like the goal parity tests.
func TestGoalSkipStaysBlockedUntilHumanApproval(t *testing.T) {
	core := os.Getenv("XMUSTARD_CORE_BIN")
	if core == "" {
		core = filepath.Join("..", "..", "..", "rust-core", "target", "release", "xmustard-core")
	}
	if _, err := os.Stat(core); err != nil {
		t.Skipf("rust core binary not built (%s)", core)
	}
	t.Setenv("XMUSTARD_PLATFORM", "1")
	t.Setenv("XMUSTARD_CORE_BIN", core)
	srv, dir := newRouteServer(t)
	ws := "wsGoalFlow"
	base := srv.URL + "/api/workspaces/" + ws
	writeGoalSnapshot(t, dir, ws)

	proposer, err := workspaceops.MintToken(dir, "dev", "proposer")
	if err != nil {
		t.Fatal(err)
	}
	code, out := sendJSON(t, "POST", base+"/goals", proposer,
		`{"title":"Docs slice","objective":"Document the change without a runtime command."}`)
	if code != http.StatusOK {
		t.Fatalf("create goal: %d %v", code, out)
	}
	goalID, _ := out["goal_id"].(string)
	if goalID == "" {
		t.Fatalf("no goal id: %v", out)
	}

	code, out = sendJSON(t, "PATCH", base+"/goals/"+goalID+"/status", proposer,
		`{"status":"complete","verification_skipped_reason":"no command applies"}`)
	if code != http.StatusOK {
		t.Fatalf("skip status: %d %v", code, out)
	}
	if out["status"] != "blocked" {
		t.Fatalf("a skip must leave the goal blocked, got %v", out["status"])
	}
	if out["verification_status"] != "unverified" {
		t.Fatalf("a skip must leave the goal unverified, got %v", out["verification_status"])
	}

	bot, err := workspaceops.MintToken(dir, "bot", "proposer+human-approver")
	if err != nil {
		t.Fatal(err)
	}
	code, out = sendJSON(t, "PATCH", base+"/goals/"+goalID+"/status", bot,
		`{"status":"complete","human_approved":true,"approval_note":"bot says ok"}`)
	if code != http.StatusForbidden {
		t.Fatalf("an agent-kind approval must be refused, got %d %v", code, out)
	}

	human, err := workspaceops.MintIdentityToken(dir, "alice", "proposer+human-approver", 0, nil,
		workspaceops.TokenIdentity{Owner: "alice", Kind: workspaceops.PrincipalHuman})
	if err != nil {
		t.Fatal(err)
	}
	code, out = sendJSON(t, "PATCH", base+"/goals/"+goalID+"/status", human,
		`{"status":"complete","human_approved":true,"approval_note":"read the docs diff"}`)
	if code != http.StatusOK {
		t.Fatalf("human approval: %d %v", code, out)
	}
	if out["status"] != "complete" {
		t.Fatalf("human approval should complete the goal, got %v", out["status"])
	}
	if out["verification_status"] != "unverified" {
		t.Fatalf("an approval must not manufacture a pass, got %v", out["verification_status"])
	}
}

// writeGoalSnapshot registers workspaceID with a temp root so goal calls pass
// the workspace check they run before delegating to the core.
func writeGoalSnapshot(t *testing.T, dir, workspaceID string) {
	t.Helper()
	root := t.TempDir()
	snap := map[string]any{"workspace": map[string]any{"workspace_id": workspaceID, "root_path": root}}
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	wsDir := filepath.Join(dir, "workspaces", workspaceID)
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "snapshot.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}
