package workspaceops

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsProviderRuntime(t *testing.T) {
	cases := map[string]struct {
		ok       bool
		provider string
	}{
		"provider:ollama": {true, "ollama"},
		"route":           {true, ""},
		"codex":           {false, ""},
		"opencode":        {false, ""},
	}
	for rt, want := range cases {
		p, ok := isProviderRuntime(rt)
		if ok != want.ok || p != want.provider {
			t.Errorf("isProviderRuntime(%q) = (%q,%v), want (%q,%v)", rt, p, ok, want.provider, want.ok)
		}
	}
}

// writeProviderFixture writes a minimal workspace snapshot plus an OpenAI-compatible
// provider pointed at a test server, and returns the data dir, workspace id, and the
// server. Every chat completion answers with the given content.
func writeProviderFixture(t *testing.T, ws string) (string, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	if err := writeJSON(filepath.Join(dir, "workspaces", ws, "snapshot.json"),
		map[string]any{"workspace": map[string]any{"workspace_id": ws, "root_path": t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model":   "qwen2.5-coder",
				"choices": []map[string]any{{"message": map[string]any{"content": "done: refactored auth"}}},
			})
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	if _, err := AddOpenAIProvider(dir, OpenAIProvider{
		Name: "local", Kind: "ollama", BaseURL: srv.URL, DefaultModel: "qwen2.5-coder",
	}); err != nil {
		t.Fatal(err)
	}
	return dir, srv
}

func TestStartProviderRunRecordsRun(t *testing.T) {
	ws := "wsProv"
	dir, _ := writeProviderFixture(t, ws)

	run, err := StartProviderRun(dir, ws, "local", "qwen2.5-coder", "refactor the auth handler")
	if err != nil {
		t.Fatalf("StartProviderRun: %v", err)
	}
	// A finished provider run carries the canonical success terminal status the rest of
	// the run code uses, not a private value.
	if run.Status != runStatusCompleted || run.Runtime != "provider:local" {
		t.Fatalf("unexpected run: status=%s runtime=%s", run.Status, run.Runtime)
	}
	out, _ := os.ReadFile(run.OutputPath)
	if !strings.Contains(string(out), "refactored auth") {
		t.Fatalf("run output not captured: %q", out)
	}

	// the run is persisted and shows up in the run list.
	runs, _ := listRuns(dir, ws)
	if len(runs) != 1 || runs[0].RunID != run.RunID {
		t.Fatalf("provider run not persisted in run list: %+v", runs)
	}
}

// A finished provider run is terminal: cancelling it must not rewrite it to cancelled.
func TestAFinishedProviderRunCannotBeCancelled(t *testing.T) {
	ws := "wsProv"
	dir, _ := writeProviderFixture(t, ws)
	run, err := StartProviderRun(dir, ws, "local", "qwen2.5-coder", "refactor the auth handler")
	if err != nil {
		t.Fatalf("StartProviderRun: %v", err)
	}

	cancelled, err := CancelRun(dir, ws, run.RunID)
	if err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	if cancelled.Status != runStatusCompleted {
		t.Fatalf("cancel rewrote a finished provider run to %q, want %q", cancelled.Status, runStatusCompleted)
	}
	stored, err := ReadRun(dir, ws, run.RunID)
	if err != nil {
		t.Fatalf("ReadRun: %v", err)
	}
	if stored.Status != runStatusCompleted {
		t.Fatalf("stored status after cancel = %q, want %q", stored.Status, runStatusCompleted)
	}
}

// A finished provider run can be retried, and the retry runs again through the
// provider path and finishes with the same terminal status.
func TestAFinishedProviderRunCanBeRetried(t *testing.T) {
	ws := "wsProv"
	dir, _ := writeProviderFixture(t, ws)
	run, err := StartProviderRun(dir, ws, "local", "qwen2.5-coder", "refactor the auth handler")
	if err != nil {
		t.Fatalf("StartProviderRun: %v", err)
	}

	retried, err := RetryRun(dir, ws, run.RunID)
	if err != nil {
		t.Fatalf("RetryRun: %v", err)
	}
	if retried.RunID == run.RunID {
		t.Fatalf("retry reused run id %s", run.RunID)
	}
	if retried.Status != runStatusCompleted || retried.Runtime != "provider:local" || retried.Model != "qwen2.5-coder" {
		t.Fatalf("unexpected retried provider run: %#v", retried)
	}
	if out, _ := os.ReadFile(retried.OutputPath); !strings.Contains(string(out), "refactored auth") {
		t.Fatalf("retried provider run output not captured: %q", out)
	}
	activity, err := os.ReadFile(filepath.Join(dir, "workspaces", ws, "activity.jsonl"))
	if err != nil {
		t.Fatalf("read activity: %v", err)
	}
	if !containsAction(activity, "run.retried") || !containsAction(activity, "run.provider") {
		t.Fatalf("missing retry/provider activity entries: %s", activity)
	}
}

// A provider retry is claimed under the origin's lock like a CLI retry: its record
// names the origin in RetryOf, and while a retry of the origin is still in flight a
// second retry is refused instead of starting another model call.
func TestAProviderRetryIsClaimedUnderTheOriginsLock(t *testing.T) {
	ws := "wsProv"
	dir, _ := writeProviderFixture(t, ws)
	run, err := StartProviderRun(dir, ws, "local", "qwen2.5-coder", "refactor the auth handler")
	if err != nil {
		t.Fatalf("StartProviderRun: %v", err)
	}

	retried, err := RetryRun(dir, ws, run.RunID)
	if err != nil {
		t.Fatalf("RetryRun: %v", err)
	}
	stored, err := ReadRun(dir, ws, retried.RunID)
	if err != nil {
		t.Fatalf("ReadRun: %v", err)
	}
	if stored.RetryOf == nil || *stored.RetryOf != run.RunID {
		t.Fatalf("provider retry's RetryOf = %v, want %s", stored.RetryOf, run.RunID)
	}

	// A retry still in flight (its model call not yet finished) blocks the next one.
	inFlight := *stored
	inFlight.RunID = "run_inflight0001"
	inFlight.Status = "queued"
	inFlight.CompletedAt = nil
	if err := saveRunRecord(dir, inFlight); err != nil {
		t.Fatalf("save in-flight retry: %v", err)
	}
	if _, err := RetryRun(dir, ws, run.RunID); err == nil || !strings.Contains(err.Error(), "already has a retry in flight") {
		t.Fatalf("a second provider retry while one is in flight: err = %v, want the in-flight refusal", err)
	}
}

// A finished provider run can be reviewed like any finished run.
func TestAFinishedProviderRunCanBeReviewed(t *testing.T) {
	ws := "wsProv"
	dir, _ := writeProviderFixture(t, ws)
	run, err := StartProviderRun(dir, ws, "local", "qwen2.5-coder", "refactor the auth handler")
	if err != nil {
		t.Fatalf("StartProviderRun: %v", err)
	}

	review, err := ReviewRun(dir, ws, run.RunID, RunReviewRequest{Disposition: "dismissed"})
	if err != nil {
		t.Fatalf("ReviewRun: %v", err)
	}
	if review.RunID != run.RunID || review.Disposition != "dismissed" {
		t.Fatalf("unexpected review: %#v", review)
	}
}

// A stored record from before the fix still carries the legacy success status. Reading
// it must yield the canonical terminal status, and the run must therefore be terminal
// to cancel, retry, and review.
func TestALegacySucceededRunReadsAsTerminal(t *testing.T) {
	ws := "wsProv"
	dir, _ := writeProviderFixture(t, ws)
	legacy := runRecord{
		RunID:       "run_legacysucceeded",
		WorkspaceID: ws,
		IssueID:     "provider-run",
		Runtime:     "provider:local",
		Model:       "qwen2.5-coder",
		Status:      runStatusSucceededLegacy,
		Title:       "provider:local:qwen2.5-coder",
		Prompt:      "refactor the auth handler",
		OutputPath:  filepath.Join(dir, "workspaces", ws, "runs", "run_legacysucceeded.out.json"),
		CreatedAt:   nowUTC(),
	}
	if err := saveRunRecord(dir, legacy); err != nil {
		t.Fatalf("write legacy run: %v", err)
	}

	stored, err := ReadRun(dir, ws, legacy.RunID)
	if err != nil {
		t.Fatalf("ReadRun: %v", err)
	}
	if stored.Status != runStatusCompleted {
		t.Fatalf("legacy %q read back as %q, want %q", runStatusSucceededLegacy, stored.Status, runStatusCompleted)
	}
	runs, err := listRuns(dir, ws)
	if err != nil {
		t.Fatalf("listRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].Status != runStatusCompleted {
		t.Fatalf("legacy run in the list = %#v, want it normalized to %q", runs, runStatusCompleted)
	}

	// Terminal to cancel: the legacy status is not rewritten.
	cancelled, err := CancelRun(dir, ws, legacy.RunID)
	if err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	if cancelled.Status != runStatusCompleted {
		t.Fatalf("cancel rewrote a legacy finished run to %q", cancelled.Status)
	}

	// Reviewable like any finished run.
	if _, err := ReviewRun(dir, ws, legacy.RunID, RunReviewRequest{Disposition: "dismissed"}); err != nil {
		t.Fatalf("ReviewRun on a legacy run: %v", err)
	}

	// Retryable: it starts a fresh provider execution rather than failing as a
	// non-terminal run.
	retried, err := RetryRun(dir, ws, legacy.RunID)
	if err != nil {
		t.Fatalf("RetryRun on a legacy run: %v", err)
	}
	if retried.Status != runStatusCompleted || retried.RunID == legacy.RunID {
		t.Fatalf("unexpected legacy retry: %#v", retried)
	}
}
