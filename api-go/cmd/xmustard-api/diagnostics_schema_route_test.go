package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xmustard/api-go/internal/workspaceops"
)

// seedDiagnosticsWorkspace registers a workspace whose snapshot names a real root, so
// PlanDiagnostics gets past the workspace lookup without needing Postgres.
func seedDiagnosticsWorkspace(t *testing.T, dir, ws string) {
	t.Helper()
	root := t.TempDir()
	snap, _ := json.Marshal(map[string]any{"workspace": map[string]any{"workspace_id": ws, "root_path": root}})
	if err := os.MkdirAll(filepath.Join(dir, "workspaces", ws), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspaces", ws, "snapshot.json"), snap, 0o644); err != nil {
		t.Fatal(err)
	}
}

// POST .../diagnostics/run takes schema_name from the body and interpolates it into
// SQL. A value that is not a plain identifier must be refused as 400 by the route,
// before any Postgres connection; a valid one still plans (and, with no DSN, is
// reported as blocked rather than refused).
func TestDiagnosticsRunRouteRefusesMalformedSchemaName(t *testing.T) {
	clearProfileEnv(t)
	t.Setenv("XMUSTARD_PROFILE", "platform")
	srv, dir := newRouteServer(t)
	seedDiagnosticsWorkspace(t, dir, "wsSchema")
	tok, err := workspaceops.MintToken(dir, "proser", "proposer")
	if err != nil {
		t.Fatal(err)
	}
	url := srv.URL + "/api/workspaces/wsSchema/diagnostics/run"

	for _, bad := range []string{
		"xmustard.workspaces (x) select 1 --",
		"a;b",
		"public; drop table workspaces",
	} {
		body, _ := json.Marshal(map[string]any{
			"input_path":  "missing.json",
			"source_kind": "lsp",
			"source_name": "pyright",
			"schema_name": bad,
		})
		code, out := sendJSON(t, "POST", url, tok, string(body))
		if code != http.StatusBadRequest {
			t.Fatalf("schema %q: got %d %v, want 400", bad, code, out)
		}
		if msg, _ := out["error"].(string); !strings.Contains(msg, "Postgres schema") {
			t.Fatalf("schema %q: 400 must explain the schema rule, got %v", bad, out)
		}
	}

	// A valid schema is not refused at the boundary: with no DSN it plans as blocked.
	body, _ := json.Marshal(map[string]any{
		"input_path":  "missing.json",
		"source_kind": "lsp",
		"source_name": "pyright",
		"schema_name": "valid_schema",
		"dry_run":     true,
	})
	code, out := sendJSON(t, "POST", url, tok, string(body))
	if code != http.StatusOK {
		t.Fatalf("valid schema: got %d %v, want 200", code, out)
	}
	plan, _ := out["plan"].(map[string]any)
	if plan == nil || plan["postgres_schema"] != "valid_schema" {
		t.Fatalf("valid schema must reach the plan: %v", out)
	}
}

// The status route reads the schema from settings.json and interpolates it into SQL
// too; a malformed settings schema is a 400 from the builder's validation, not a 500.
func TestDiagnosticsStatusRouteClassifiesMalformedSettingsSchemaAsBadRequest(t *testing.T) {
	clearProfileEnv(t)
	t.Setenv("XMUSTARD_PROFILE", "platform")
	srv, dir := newRouteServer(t)
	seedDiagnosticsWorkspace(t, dir, "wsSchemaStatus")
	dsn := "postgresql://xmustard:secret@127.0.0.1:1/xmustard"
	settings, _ := json.Marshal(map[string]any{
		"local_agent_type": "codex",
		"postgres_dsn":     dsn,
		"postgres_schema":  "a;b",
	})
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	tok, err := workspaceops.MintToken(dir, "reader", "reader")
	if err != nil {
		t.Fatal(err)
	}
	code, out := sendJSON(t, "GET", srv.URL+"/api/workspaces/wsSchemaStatus/diagnostics/status", tok, "")
	if code != http.StatusBadRequest {
		t.Fatalf("malformed settings schema: got %d %v, want 400", code, out)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "Postgres schema") {
		t.Fatalf("400 must explain the schema rule, got %v", out)
	}
}
