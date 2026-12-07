package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// issueContextRouteServer serves the route table over a fixture whose workspace holds one
// issue, with a fake core that answers `symbolgraph edit-location`.
func issueContextRouteServer(t *testing.T, prediction string) (*apiProc, string) {
	t.Helper()
	dir := t.TempDir()
	root := t.TempDir()
	ws := "wsEditLoc"
	if err := os.WriteFile(filepath.Join(root, "app.go"), []byte("package app\n\nfunc ExportSummary() error { return nil }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, _ := json.Marshal(map[string]any{
		"scanner_version": 1,
		"workspace":       map[string]any{"workspace_id": ws, "name": "editloc", "root_path": root},
		"issues": []any{map[string]any{
			"bug_id": "P0_25M03_001", "title": "Broken export summary",
			"severity": "P1", "issue_status": "investigating", "source": "ledger",
			"doc_status": "open", "code_status": "broken",
			"summary": "Export flow drops the summary column.",
			"impact":  "Customers lose data in CSV export.",
			"labels":  []string{"export"},
		}},
	})
	if err := os.MkdirAll(filepath.Join(dir, "workspaces", ws), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspaces", ws, "snapshot.json"), snap, 0o644); err != nil {
		t.Fatal(err)
	}
	core := writeScript(t, "if [ \"$1\" = symbolgraph ] && [ \"$2\" = edit-location ]; then\ncat <<'EOF'\n"+prediction+"\nEOF\nexit 0\nfi\necho '{}'\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core, "XMUSTARD_PROFILE": "platform"})
	return p, ws
}

func getIssueContext(t *testing.T, base, ws, query string) (int, []byte) {
	t.Helper()
	resp, err := testClient.Get(base + "/api/workspaces/" + ws + "/issues/P0_25M03_001/context" + query)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

// The edit-location prediction is off by default: the same packet an N18-less build
// answered. `?edit_locations=true` adds it, and it carries the marker the core returned.
func TestIssueContextRouteEditLocationsAreOptIn(t *testing.T) {
	prediction := `{"candidates":[{"path":"app.go","symbol":"ExportSummary","kind":"Function",` +
		`"line_span":[3,3],"score":70,"reasons":["the symbol name matches export"],"granularity":"symbol"}],` +
		`"total":1,"candidates_truncated":false,"completeness":"lower_bound",` +
		`"causes":["the index is not at HEAD"],"query_terms":["export"]}`
	p, ws := issueContextRouteServer(t, prediction)

	status, body := getIssueContext(t, p.base, ws, "")
	if status != http.StatusOK {
		t.Fatalf("default: status %d; log:\n%s", status, p.stderr.String())
	}
	if strings.Contains(string(body), "edit_locations") {
		t.Fatalf("the default packet must not carry edit_locations: %s", body)
	}

	status, body = getIssueContext(t, p.base, ws, "?edit_locations=true")
	if status != http.StatusOK {
		t.Fatalf("opted in: status %d; log:\n%s", status, p.stderr.String())
	}
	var packet struct {
		EditLocations *struct {
			Candidates []struct {
				Path     string   `json:"path"`
				Symbol   *string  `json:"symbol"`
				LineSpan [2]int   `json:"line_span"`
				Score    int      `json:"score"`
				Reasons  []string `json:"reasons"`
			} `json:"candidates"`
			Total        int      `json:"total"`
			Completeness string   `json:"completeness"`
			Causes       []string `json:"causes"`
		} `json:"edit_locations"`
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal(body, &packet); err != nil {
		t.Fatal(err)
	}
	if packet.EditLocations == nil || packet.EditLocations.Completeness != "lower_bound" {
		t.Fatalf("the opted-in prediction must carry the core's marker: %s", body)
	}
	if len(packet.EditLocations.Candidates) != 1 || packet.EditLocations.Candidates[0].Path != "app.go" {
		t.Fatalf("unexpected candidates: %s", body)
	}
	if !strings.Contains(packet.Prompt, "Edit locations (lower_bound):") {
		t.Fatalf("the prompt must render the prediction: %s", packet.Prompt)
	}
}

// `?edit_limit=` is bounded: out of range is a 400 that names the bound, before any core
// runs.
func TestIssueContextRouteBoundsEditLimit(t *testing.T) {
	ran := t.TempDir() + "/ran"
	core := writeScript(t, "if [ \"$1\" = symbolgraph ] && [ \"$2\" = edit-location ]; then touch "+ran+"; fi\necho '{}'\n")
	dir := t.TempDir()
	ws := "wsEditLocLimit"
	snap, _ := json.Marshal(map[string]any{
		"scanner_version": 1,
		"workspace":       map[string]any{"workspace_id": ws, "root_path": t.TempDir()},
		"issues":          []any{map[string]any{"bug_id": "P0_25M03_001", "title": "x", "severity": "P1", "issue_status": "open", "source": "ledger", "doc_status": "open", "code_status": "open"}},
	})
	if err := os.MkdirAll(filepath.Join(dir, "workspaces", ws), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspaces", ws, "snapshot.json"), snap, 0o644); err != nil {
		t.Fatal(err)
	}
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core, "XMUSTARD_PROFILE": "platform"})
	for _, query := range []string{"?edit_locations=true&edit_limit=0", "?edit_locations=true&edit_limit=21", "?edit_locations=true&edit_limit=x"} {
		status, body := getIssueContext(t, p.base, ws, query)
		if status != http.StatusBadRequest || !strings.Contains(string(body), "edit_limit") {
			t.Fatalf("%s: want a 400 naming edit_limit, got %d %s", query, status, body)
		}
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("an invalid edit_limit must be refused before the core runs")
	}
}
