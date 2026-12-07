package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xmustard/api-go/internal/workspaceops"
)

// WS-N27: `xmustard-ops goal approve` is the local approval path. It refuses a
// token that is not an authenticated human approver and completes a skipped goal
// with one; the asserted-name path is gone.
func TestGoalApproveRequiresAHumanApproverToken(t *testing.T) {
	// The goal runtime is the Rust core; skip when no release binary is built, like
	// the other goal tests do. An explicit XMUSTARD_CORE_BIN must exist, so pointing
	// it at a build cannot silently skip this test (WS-N27 review).
	core := os.Getenv("XMUSTARD_CORE_BIN")
	if core == "" {
		core = filepath.Join("..", "..", "..", "rust-core", "target", "release", "xmustard-core")
		if _, err := os.Stat(core); err != nil {
			t.Skipf("rust core binary not built (%s)", core)
		}
	} else if _, err := os.Stat(core); err != nil {
		t.Fatalf("XMUSTARD_CORE_BIN=%s does not exist: build the core or unset it", core)
	}
	dir, ws := t.TempDir(), "ws"
	writeOpsGoalSnapshot(t, dir, ws)
	goalID := createSkippedGoal(t, dir, ws)

	// No token typed and none in the environment: refused before any core call.
	empty, _, _ := testEnv(nil, "")
	if code := runGoalCommands(empty, []string{"approve", ws, goalID, "--data-dir", dir}); code == 0 {
		t.Fatal("goal approve without a token must fail")
	}

	// An agent token is refused even though it resolves.
	agent := mintOpsToken(t, dir, "bot", workspaceops.TokenIdentity{Owner: "bot", Kind: workspaceops.PrincipalAgent})
	env, _, errOut := testEnv(nil, agent)
	if code := runGoalCommands(env, []string{"approve", ws, goalID, "--data-dir", dir}); code == 0 {
		t.Fatalf("an agent token must not approve a goal: %s", errOut.String())
	}

	// A human approver's token completes the skipped goal, still unverified.
	human := mintOpsToken(t, dir, "alice", workspaceops.TokenIdentity{Owner: "alice", Kind: workspaceops.PrincipalHuman})
	env, out, errOut := testEnv(nil, human)
	if code := runGoalCommands(env, []string{"approve", ws, goalID, "--data-dir", dir, "--note", "reviewed"}); code != 0 {
		t.Fatalf("a human approver should approve: %d %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"status":"complete"`) || !strings.Contains(out.String(), `"verification_status":"unverified"`) {
		t.Fatalf("unexpected approve output: %s", out.String())
	}
}

func mintOpsToken(t *testing.T, dir, id string, ident workspaceops.TokenIdentity) string {
	t.Helper()
	raw, err := workspaceops.MintIdentityToken(dir, id, workspaceops.RoleHumanApprover, 0, nil, ident)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// writeOpsGoalSnapshot registers a workspace with a temp root so goal calls pass the
// workspace check before delegating to the core.
func writeOpsGoalSnapshot(t *testing.T, dir, workspaceID string) {
	t.Helper()
	root := t.TempDir()
	b, err := json.Marshal(map[string]any{"workspace": map[string]any{"workspace_id": workspaceID, "root_path": root}})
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

func createSkippedGoal(t *testing.T, dir, workspaceID string) string {
	t.Helper()
	created, err := workspaceops.CreateGoal(dir, workspaceID, workspaceops.GoalCreateRequest{
		Title:     "Docs slice",
		Objective: "Document the change without a runtime command.",
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	blocked, err := workspaceops.UpdateGoalStatus(dir, workspaceID, created.GoalID, workspaceops.GoalStatusUpdateRequest{
		Status:                    workspaceops.GoalStatusComplete,
		VerificationSkippedReason: "no command applies",
	})
	if err != nil {
		t.Fatalf("skip status: %v", err)
	}
	if blocked.Status != workspaceops.GoalStatusBlocked {
		t.Fatalf("a skip must leave the goal blocked: %#v", blocked)
	}
	return created.GoalID
}
