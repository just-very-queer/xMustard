package workspaceops

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// privateMemory stages one promoted private memory for author, under a data dir
// whose settings promote every proposal on its author's word.
func privateMemory(t *testing.T, dir, ws, author, title, content string) *ContextEntry {
	t.Helper()
	return propose(t, dir, ws, author, title, content,
		func(r *ProposeContextRequest) { r.Visibility = ScopePrivate })
}

// The shared context prepended to a run prompt is read through the starting
// principal's own reader view (WS-29b): another principal's private memory never
// reaches a run, while the starter's own private memory and workspace memory do.
// Open mode has no principal, so it keeps workspace-visible memory only.
func TestActiveContextInjectedIntoAPromptRespectsTheReader(t *testing.T) {
	dir := singleAgentDir(t)
	ws := "wsPromptScope"

	privateMemory(t, dir, ws, "principal-a", "a private", "A keeps the staging vault path")
	privateMemory(t, dir, ws, "principal-b", "b private", "B keeps the production rollback key")
	propose(t, dir, ws, "principal-b", "workspace fact", "the api base is /api")

	// principal-a: its own private memory and workspace memory, never B's.
	prompt := applyActiveContextToPrompt(dir, ws, "BASE", "principal-a")
	for _, want := range []string{"a private", "A keeps the staging vault path", "workspace fact", "the api base is /api"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("principal-a's prompt must carry %q, got %q", want, prompt)
		}
	}
	for _, leak := range []string{"b private", "B keeps the production rollback key"} {
		if strings.Contains(prompt, leak) {
			t.Fatalf("principal-a's prompt carries principal-b's private memory %q: %q", leak, prompt)
		}
	}

	// B reads its own and workspace memory, not A's private memory.
	promptB := applyActiveContextToPrompt(dir, ws, "BASE", "principal-b")
	if !strings.Contains(promptB, "B keeps the production rollback key") || !strings.Contains(promptB, "the api base is /api") {
		t.Fatalf("principal-b's prompt must carry its own and workspace memory, got %q", promptB)
	}
	if strings.Contains(promptB, "A keeps the staging vault path") {
		t.Fatalf("principal-b's prompt carries principal-a's private memory: %q", promptB)
	}

	// Open mode (no principal at all, or the open-mode identity) has no private
	// memory, so only workspace memory is injected.
	for _, open := range []string{"", OpenModeIdentity} {
		openPrompt := applyActiveContextToPrompt(dir, ws, "BASE", open)
		if !strings.Contains(openPrompt, "the api base is /api") {
			t.Fatalf("open-mode prompt must carry workspace memory, got %q", openPrompt)
		}
		for _, leak := range []string{"A keeps the staging vault path", "B keeps the production rollback key"} {
			if strings.Contains(openPrompt, leak) {
				t.Fatalf("open-mode prompt carries private memory %q: %q", leak, openPrompt)
			}
		}
	}
}

// The issue-run path threads the starter into the prompt: a run started by A does
// not carry B's private memory, though it carries A's own.
func TestIssueRunPromptIsScopedToItsStarter(t *testing.T) {
	dataDir, workspaceID, issueID, _ := writeIssueContextFixture(t, false)
	opencodeBin := writeFakeOpencode(t)
	off := false
	writeTestSettings(t, dataDir, appSettings{RequireMultiAgentVerification: &off, LocalAgentType: "opencode",
		OpencodeBin: &opencodeBin, OpencodeModel: stringPtr("fake/test-model")})
	if _, err := Remember(dataDir, workspaceID, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "a private", Content: "A keeps the staging vault path", Permission: "readwrite", Visibility: ScopePrivate,
	}}, ContextActor{ID: "principal-a"}); err != nil {
		t.Fatalf("propose a: %v", err)
	}
	if _, err := Remember(dataDir, workspaceID, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "b private", Content: "B keeps the production rollback key", Permission: "readwrite", Visibility: ScopePrivate,
	}}, ContextActor{ID: "principal-b"}); err != nil {
		t.Fatalf("propose b: %v", err)
	}

	run, err := StartIssueRun(dataDir, workspaceID, issueID, RunRequest{
		Runtime:  "opencode",
		Model:    "fake/test-model",
		Planning: true, // planning persists the prompt without spawning the runtime
		Caller:   "principal-a",
	})
	if err != nil {
		t.Fatalf("start issue run: %v", err)
	}
	if !strings.Contains(run.Prompt, "A keeps the staging vault path") {
		t.Fatalf("run by principal-a must carry its own private memory: %q", run.Prompt)
	}
	if strings.Contains(run.Prompt, "B keeps the production rollback key") {
		t.Fatalf("run by principal-a carries principal-b's private memory: %q", run.Prompt)
	}
}

// The workspace-query provider path carries the same scope rule: the prompt the
// provider receives holds the caller's own and workspace memory, never another
// principal's private memory.
func TestAgentQueryProviderRunIsScopedToItsStarter(t *testing.T) {
	dir := t.TempDir()
	ws := "wsQueryScope"
	if err := writeJSON(filepath.Join(dir, "workspaces", ws, "snapshot.json"),
		map[string]any{"workspace": map[string]any{"workspace_id": ws, "root_path": t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	off := false
	writeTestSettings(t, dir, appSettings{RequireMultiAgentVerification: &off})

	var received string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var chat struct {
			Messages []struct {
				Content any `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &chat)
		for _, m := range chat.Messages {
			if text, ok := m.Content.(string); ok {
				received += text
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "qwen2.5-coder",
			"choices": []map[string]any{{"message": map[string]any{"content": "done"}}},
		})
	}))
	defer srv.Close()

	if _, err := AddOpenAIProvider(dir, OpenAIProvider{
		Name: "local", Kind: "ollama", BaseURL: srv.URL, DefaultModel: "qwen2.5-coder",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "a private", Content: "A keeps the staging vault path", Permission: "readwrite", Visibility: ScopePrivate,
	}}, ContextActor{ID: "principal-a"}); err != nil {
		t.Fatalf("propose a: %v", err)
	}
	if _, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "b private", Content: "B keeps the production rollback key", Permission: "readwrite", Visibility: ScopePrivate,
	}}, ContextActor{ID: "principal-b"}); err != nil {
		t.Fatalf("propose b: %v", err)
	}
	if _, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "workspace fact", Content: "the api base is /api", Permission: "readwrite",
	}}, ContextActor{ID: "principal-b"}); err != nil {
		t.Fatalf("propose workspace: %v", err)
	}

	if _, err := StartAgentQuery(dir, ws, AgentQueryRequest{
		Runtime: "provider:local",
		Model:   "qwen2.5-coder",
		Prompt:  "BASE QUERY",
		Caller:  "principal-a",
	}); err != nil {
		t.Fatalf("start agent query: %v", err)
	}
	for _, want := range []string{"A keeps the staging vault path", "the api base is /api"} {
		if !strings.Contains(received, want) {
			t.Fatalf("the provider prompt must carry %q, got %q", want, received)
		}
	}
	if strings.Contains(received, "B keeps the production rollback key") {
		t.Fatalf("the provider prompt carries principal-b's private memory: %q", received)
	}
}

// A client body cannot choose the run's caller: the field is set only by the HTTP
// layer from the authenticated principal, so a payload naming another principal does
// not widen what the prompt carries.
func TestRunRequestsDoNotDecodeTheCallerFromTheBody(t *testing.T) {
	var run RunRequest
	if err := json.Unmarshal([]byte(`{"runtime":"opencode","model":"m","caller":"principal-b"}`), &run); err != nil {
		t.Fatalf("decode run request: %v", err)
	}
	if run.Caller != "" {
		t.Fatalf("a run request body chose its caller: %q", run.Caller)
	}
	var query AgentQueryRequest
	if err := json.Unmarshal([]byte(`{"runtime":"route","prompt":"x","caller":"principal-b"}`), &query); err != nil {
		t.Fatalf("decode query request: %v", err)
	}
	if query.Caller != "" {
		t.Fatalf("a query request body chose its caller: %q", query.Caller)
	}
	var replay EvalScenarioReplayRequest
	if err := json.Unmarshal([]byte(`{"runtime":"opencode","caller":"principal-b"}`), &replay); err != nil {
		t.Fatalf("decode replay request: %v", err)
	}
	if replay.Caller != "" {
		t.Fatalf("a replay request body chose its caller: %q", replay.Caller)
	}
}
