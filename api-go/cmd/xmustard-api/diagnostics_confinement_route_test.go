package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// seedRouteWorkspace registers a workspace whose root is a fresh empty directory, so a
// route test can place files inside and outside it deliberately.
func seedRouteWorkspace(t *testing.T, dir, ws string) string {
	t.Helper()
	root := t.TempDir()
	snap, _ := json.Marshal(map[string]any{"workspace": map[string]any{"workspace_id": ws, "root_path": root}})
	p := filepath.Join(dir, "workspaces", ws, "snapshot.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, snap, 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// POST .../diagnostics/run must confine input_path to the workspace at the wire, not
// only inside the helper. An absolute path to a file that exists outside the workspace
// answers 200 with a plan that cannot run and a blocker naming the confinement, and the
// normalizer is not reached. If the handler ever passed DiagnosticsInputLocalOperator
// instead of the zero value, the path would be accepted and this blocker would be gone.
func TestDiagnosticsRunRouteConfinesInputPathToTheWorkspace(t *testing.T) {
	t.Setenv("XMUSTARD_PROFILE", "platform")
	srv, dir := newRouteServer(t)
	seedRouteWorkspace(t, dir, "wsDiag")

	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "diagnostics.json")
	body := `{"path":"src/app.py","diagnostics":[{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":1}},"severity":1,"message":"x"}]}`
	if err := os.WriteFile(outside, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	payload, _ := json.Marshal(map[string]any{
		"input_path":  outside,
		"source_kind": "lsp",
		"source_name": "pyright",
		"dry_run":     true,
	})
	code, out := call(t, "POST", srv.URL+"/api/workspaces/wsDiag/diagnostics/run", "", string(payload), nil)
	if code != http.StatusOK {
		t.Fatalf("diagnostics run: want 200 (a refused path is a plan blocker), got %d %v", code, out)
	}
	plan, ok := out["plan"].(map[string]any)
	if !ok {
		t.Fatalf("expected a plan in the answer, got %v", out)
	}
	if plan["can_run"] != false {
		t.Fatalf("an out-of-workspace input path must block the plan, got %v", plan)
	}
	blockers := []string{}
	for _, item := range plan["blockers"].([]any) {
		blockers = append(blockers, item.(string))
	}
	if !strings.Contains(strings.Join(blockers, "\n"), "must stay inside the workspace") {
		t.Fatalf("expected a confinement blocker, got %#v", blockers)
	}
}

// POST .../runs/{id}/accept on a run that has not finished answers 400 with the guard's
// text. Before the guard the route recorded a fix for a queued run.
func TestAcceptRouteRefusesAQueuedRunAsBadRequest(t *testing.T) {
	t.Setenv("XMUSTARD_PROFILE", "platform")
	srv, dir := newRouteServer(t)
	seedRouteWorkspace(t, dir, "wsAccept")
	runDir := filepath.Join(dir, "workspaces", "wsAccept", "runs")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run, _ := json.Marshal(map[string]any{
		"run_id":       "run-queued",
		"workspace_id": "wsAccept",
		"issue_id":     "P0_25M03_001",
		"status":       "queued",
		"runtime":      "codex",
		"model":        "gpt-5.4-mini",
		"command":      []string{"codex", "exec"},
	})
	if err := os.WriteFile(filepath.Join(runDir, "run-queued.json"), run, 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := call(t, "POST", srv.URL+"/api/workspaces/wsAccept/runs/run-queued/accept", "", `{}`, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("accepting a queued run: want 400, got %d %v", code, out)
	}
	msg, _ := out["error"].(string)
	if !strings.Contains(strings.ToLower(msg), "only completed") {
		t.Fatalf("expected the only-completed refusal, got %v", out)
	}
}

// POST .../runs/{id}/plan on a run that has left the plannable state answers 409, not
// 400 or 500: GenerateRunPlan's refusal is a typed state conflict. This is the second
// wire answer the accept/plan guard pair pins alongside the accept refusal's 400.
func TestPlanRouteAnswersAConflictForARunThatIsNotPlannable(t *testing.T) {
	t.Setenv("XMUSTARD_PROFILE", "platform")
	srv, dir := newRouteServer(t)
	seedRouteWorkspace(t, dir, "wsPlan")
	runDir := filepath.Join(dir, "workspaces", "wsPlan", "runs")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run, _ := json.Marshal(map[string]any{
		"run_id":       "run-running",
		"workspace_id": "wsPlan",
		"issue_id":     "P0_25M03_001",
		"status":       "running",
		"runtime":      "codex",
		"model":        "gpt-5.4-mini",
		"command":      []string{"codex", "exec"},
	})
	if err := os.WriteFile(filepath.Join(runDir, "run-running.json"), run, 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := call(t, "POST", srv.URL+"/api/workspaces/wsPlan/runs/run-running/plan", "", `{}`, nil)
	if code != http.StatusConflict {
		t.Fatalf("planning a running run: want 409, got %d %v", code, out)
	}
	msg, _ := out["error"].(string)
	if !strings.Contains(strings.ToLower(msg), "cannot generate plan") {
		t.Fatalf("expected the not-plannable refusal, got %v", out)
	}
}

// The Pi e2e seeds diagnostics through this route with a path under `.git` (a
// workspace-relative path that git status does not list). Postgres is stubbed out with
// a fake core that echoes a normalized batch, so the test proves the route reaches the
// normalizer with a staged copy of the .git file, and the plan is runnable — the e2e's
// seeding path exercised without a database.
func TestDiagnosticsRunRouteReadsAGitRelativeFixtureThroughAStagedCopy(t *testing.T) {
	t.Setenv("XMUSTARD_PROFILE", "platform")
	srv, dir := newRouteServer(t)
	root := seedRouteWorkspace(t, dir, "wsGitRel")
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := `{"path":"pkg/handler_0007.go","diagnostics":[{"range":{"start":{"line":5,"character":8},"end":{"line":5,"character":13}},"severity":1,"message":"xm_e2e_diagnostic: negative input panics"}]}`
	if err := os.WriteFile(filepath.Join(root, ".git", "xm-e2e-diagnostics.json"), []byte(fixture), 0o644); err != nil {
		t.Fatal(err)
	}
	// The fake core is handed the file the route staged, NOT the workspace path; it
	// echoes that path and a normalized batch so the plan can run.
	seen := filepath.Join(t.TempDir(), "argv")
	t.Setenv("XMUSTARD_CORE_BIN", writeScript(t, `case "$1" in
normalize-diagnostics) cp "$4" "`+seen+`.copy" 2>/dev/null; echo "$*" > "`+seen+`"
  printf '{"workspace_id":"%s","source_kind":"lsp","source_name":"%s","diagnostic_count":1,"diagnostics":[{"workspace_id":"%s","path":"pkg/handler_0007.go","range_start_line":6,"range_start_column":9,"range_end_line":6,"range_end_column":14,"severity":"error","message":"xm_e2e_diagnostic: negative input panics","source_kind":"lsp","source_name":"%s","fingerprint":"fp1","generated_at":"2026-12-07T00:00:00Z"}],"severity_counts":{"error":1},"warnings":[],"generated_at":"2026-12-07T00:00:00Z"}' "$2" "$6" "$2" "$6" ;;
archive-diagnostics-payload) printf '{"workspace_id":"wsGitRel","source_kind":"lsp","source_name":"gopls-e2e-fixture","raw_payload":{},"raw_payload_sha256":"abc","raw_payload_bytes":1,"server_provenance":{},"replay_readiness":"raw_payload_archived_with_provenance_warnings","warnings":[],"generated_at":"2026-12-07T00:00:00Z"}' ;;
*) echo '{}' ;;
esac
`))

	payload, _ := json.Marshal(map[string]any{
		"input_path":  ".git/xm-e2e-diagnostics.json",
		"source_kind": "lsp",
		"source_name": "gopls-e2e-fixture",
		"dsn":         "postgres://user:secret@127.0.0.1:1/xmustard",
		"dry_run":     true,
	})
	code, out := call(t, "POST", srv.URL+"/api/workspaces/wsGitRel/diagnostics/run", "", string(payload), nil)
	if code != http.StatusOK {
		t.Fatalf("diagnostics run: want 200, got %d %v", code, out)
	}
	plan, ok := out["plan"].(map[string]any)
	if !ok {
		t.Fatalf("expected a plan, got %v", out)
	}
	if plan["can_run"] != true {
		t.Fatalf("a .git-relative fixture must plan runnable, got %v", plan["blockers"])
	}
	argv, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("the core was never invoked: %v", err)
	}
	// normalize-diagnostics <workspace_id> <root> <input> <source_kind> <source_name>
	fields := strings.Fields(string(argv))
	if len(fields) < 6 {
		t.Fatalf("unexpected core argv %q", argv)
	}
	staged := fields[3]
	if staged == filepath.Join(root, ".git", "xm-e2e-diagnostics.json") {
		t.Fatalf("the core was handed the workspace path, not a staged copy: %q", staged)
	}
	// The fake copied what it was handed at call time, before the route's staging
	// cleanup removed it.
	content, err := os.ReadFile(seen + ".copy")
	if err != nil {
		t.Fatalf("the core could not read the path it was handed: %v", err)
	}
	if string(content) != fixture {
		t.Fatalf("the staged copy does not carry the .git fixture bytes")
	}
	// The staged temp path is an implementation detail: the plan reports the workspace
	// path the caller named, so nothing downstream (a baseline row, a client) records /tmp.
	if got, _ := plan["input_path"].(string); got != filepath.Join(root, ".git", "xm-e2e-diagnostics.json") {
		t.Fatalf("plan input_path must be the workspace path, got %q", got)
	}
}
