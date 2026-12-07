package workspaceops

import (
	"os"
	"path/filepath"
	"testing"
)

// Accepting a run that has not finished has no result to accept. Before the guard,
// AcceptRunReview never checked status, so a queued run produced a fix record that
// entered the issue's history and advanced its status before any work existed.
func TestAcceptRunReviewRefusesUnfinishedRun(t *testing.T) {
	for _, status := range []string{"queued", "planning", "running", "failed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			dataDir, workspaceID, issueID, repoRoot := writeIssueContextFixture(t, false)
			run := runRecord{
				RunID:          "run-accept-" + status,
				WorkspaceID:    workspaceID,
				IssueID:        issueID,
				Runtime:        "codex",
				Model:          "gpt-5.4-mini",
				Status:         status,
				Title:          "codex:" + issueID,
				Prompt:         "prompt",
				Command:        []string{"codex", "exec"},
				CommandPreview: "codex exec",
				LogPath:        filepath.Join(repoRoot, "run-accept.log"),
				OutputPath:     filepath.Join(repoRoot, "run-accept.out.json"),
				CreatedAt:      "2026-04-14T10:06:00Z",
				Summary:        map[string]any{"text_excerpt": "Adjusted export flow in src/app.py"},
			}
			if err := saveRunRecord(dataDir, run); err != nil {
				t.Fatalf("save run: %v", err)
			}

			if _, err := AcceptRunReview(dataDir, workspaceID, run.RunID, RunAcceptRequest{}); err == nil {
				t.Fatalf("accepting a %q run must be refused", status)
			}

			// No fix was recorded.
			fixes, err := loadFixRecords(dataDir, workspaceID, "")
			if err != nil {
				t.Fatalf("load fixes: %v", err)
			}
			for _, fix := range fixes {
				if fix.RunID != nil && *fix.RunID == run.RunID {
					t.Fatalf("a refused acceptance must not record a fix for %s, got %#v", run.RunID, fix)
				}
			}
			// The issue status was not advanced.
			snapshot, err := loadSnapshot(dataDir, workspaceID)
			if err != nil {
				t.Fatalf("load snapshot: %v", err)
			}
			if snapshot.Issues[0].IssueStatus == "verification" {
				t.Fatalf("a refused acceptance must not advance the issue to verification")
			}
			// No run.accepted activity was written.
			content, err := os.ReadFile(filepath.Join(dataDir, "workspaces", workspaceID, "activity.jsonl"))
			if err == nil && containsAction(content, "run.accepted") {
				t.Fatalf("a refused acceptance must not record run.accepted activity")
			}
		})
	}
}
