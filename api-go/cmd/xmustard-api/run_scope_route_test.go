package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xmustard/api-go/internal/workspaceops"
)

// The run-starting routes bind the run's shared context to the AUTHENTICATED caller.
// A GOCSPX-style body field cannot pick a different principal: a run started by
// principal-a carries a's private memory and workspace memory, never b's private
// memory, even when the body names b as caller.
func TestRunRoutesScopeThePromptToTheAuthenticatedCaller(t *testing.T) {
	t.Setenv("XMUSTARD_PROFILE", "platform")
	t.Setenv("XMUSTARD_AUTH_TOKENS",
		"principal-a:agent:route-scope-a-0123456789,principal-b:agent:route-scope-b-0123456789")
	srv, dir := newRouteServer(t)
	ws, root := "wsRunScope", t.TempDir()
	writeRunRouteSnapshot(t, dir, ws, root)

	off := false
	settings, _ := json.Marshal(map[string]any{"require_multi_agent_verification": off})
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), settings, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct{ author, title, content string }{
		{"principal-a", "a private", "A keeps the staging vault path"},
		{"principal-b", "b private", "B keeps the production rollback key"},
	} {
		if _, err := workspaceops.Remember(dir, ws, workspaceops.RememberRequest{ProposeContextRequest: workspaceops.ProposeContextRequest{
			Title: m.title, Content: m.content, Permission: "readwrite", Visibility: workspaceops.ScopePrivate,
		}}, workspaceops.ContextActor{ID: m.author}); err != nil {
			t.Fatalf("propose %s: %v", m.title, err)
		}
	}
	if _, err := workspaceops.Remember(dir, ws, workspaceops.RememberRequest{ProposeContextRequest: workspaceops.ProposeContextRequest{
		Title: "workspace fact", Content: "the api base is /api", Permission: "readwrite",
	}}, workspaceops.ContextActor{ID: "principal-b"}); err != nil {
		t.Fatalf("propose workspace memory: %v", err)
	}

	// a body naming b as caller must still be read as a
	code, body := sendJSON(t, "POST", srv.URL+"/api/workspaces/"+ws+"/agent/query", "route-scope-a-0123456789",
		`{"runtime":"provider:local","model":"qwen2.5-coder","prompt":"BASE QUERY","caller":"principal-b"}`)
	if code != http.StatusOK {
		t.Fatalf("agent query as principal-a: %d %v", code, body)
	}
	runID, _ := body["run_id"].(string)
	if runID == "" {
		t.Fatalf("agent query did not return a run: %v", body)
	}
	prompt, _ := body["prompt"].(string)
	for _, want := range []string{"A keeps the staging vault path", "the api base is /api"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("principal-a's run prompt must carry %q, got %q", want, prompt)
		}
	}
	if strings.Contains(prompt, "B keeps the production rollback key") {
		t.Fatalf("principal-a's run prompt carries principal-b's private memory: %q", prompt)
	}
}

// writeRunRouteSnapshot writes the minimal workspace snapshot a run route needs, with a
// fake provider registered so the agent-query path executes without a network.
func writeRunRouteSnapshot(t *testing.T, dir, ws, root string) {
	t.Helper()
	snap, _ := json.Marshal(map[string]any{"workspace": map[string]any{"workspace_id": ws, "root_path": root}})
	if err := os.MkdirAll(filepath.Join(dir, "workspaces", ws), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspaces", ws, "snapshot.json"), snap, 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "qwen2.5-coder",
			"choices": []map[string]any{{"message": map[string]any{"content": "done"}}},
		})
	}))
	t.Cleanup(srv.Close)
	if _, err := workspaceops.AddOpenAIProvider(dir, workspaceops.OpenAIProvider{
		Name: "local", Kind: "ollama", BaseURL: srv.URL, DefaultModel: "qwen2.5-coder",
	}); err != nil {
		t.Fatal(err)
	}
}
