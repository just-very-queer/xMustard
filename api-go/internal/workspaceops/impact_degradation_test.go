package workspaceops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The second core call that fills impact's unmapped_files is the least essential part
// of the read. When it fails, the read must still answer with the changed files and
// symbols it already has, carrying a warning and no unmapped fields, rather than
// failing whole.
func TestReadImpactDegradesWhenUnmappedDetectionFails(t *testing.T) {
	dataDir, workspaceID, _, repoRoot := writeIssueContextFixture(t, false)
	runGit(t, repoRoot, "init")
	runGit(t, repoRoot, "add", ".")
	runGit(t, repoRoot, "-c", "user.name=xmustard", "-c", "user.email=xmustard@example.com", "commit", "-m", "fixture")
	if err := os.WriteFile(filepath.Join(repoRoot, "src", "app.py"), []byte("class ExportService:\n    def export_summary(self):\n        return 'changed'\n"), 0o644); err != nil {
		t.Fatalf("modify source: %v", err)
	}

	original := UnmappedImpactFilesCtx
	t.Cleanup(func() { UnmappedImpactFilesCtx = original })
	failure := errors.New("core refused the compare scope")
	UnmappedImpactFilesCtx = func(ctx context.Context, dataDir, workspaceID, baseRef string) (json.RawMessage, error) {
		return nil, failure
	}

	impact, err := ReadImpact(dataDir, workspaceID, "HEAD")
	if err != nil {
		t.Fatalf("a failed unmapped-file detection must not fail the read: %v", err)
	}
	if impact.UnmappedFiles != nil || impact.UnmappedFilesTotal != nil {
		t.Fatalf("unmapped fields must be withheld on a failed detection, got %#v/%#v", impact.UnmappedFiles, impact.UnmappedFilesTotal)
	}
	if len(impact.ChangedFiles) == 0 {
		t.Fatalf("the read must still report changed files, got %#v", impact)
	}
	found := false
	for _, w := range impact.Warnings {
		if strings.Contains(w, "Unmapped-file detection failed") && strings.Contains(w, failure.Error()) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a warning naming the failed detection, got %#v", impact.Warnings)
	}
}

// A successful detection still fills both unmapped fields (the degradation path did
// not replace the normal one).
func TestReadImpactFillsUnmappedFieldsWhenDetectionSucceeds(t *testing.T) {
	dataDir, workspaceID, _, repoRoot := writeIssueContextFixture(t, false)
	if err := os.WriteFile(filepath.Join(repoRoot, "src", "app.py"), []byte("class ExportService:\n    def export_summary(self):\n        return 'changed'\n"), 0o644); err != nil {
		t.Fatalf("modify source: %v", err)
	}
	original := UnmappedImpactFilesCtx
	t.Cleanup(func() { UnmappedImpactFilesCtx = original })
	UnmappedImpactFilesCtx = func(ctx context.Context, dataDir, workspaceID, baseRef string) (json.RawMessage, error) {
		return json.RawMessage(`{"unmapped_files":["docs/notes.md"],"unmapped_files_total":1}`), nil
	}

	impact, err := ReadImpact(dataDir, workspaceID, "HEAD")
	if err != nil {
		t.Fatalf("read impact: %v", err)
	}
	if impact.UnmappedFiles == nil || impact.UnmappedFilesTotal == nil || *impact.UnmappedFilesTotal != 1 {
		t.Fatalf("expected the detection's unmapped fields, got %#v/%#v", impact.UnmappedFiles, impact.UnmappedFilesTotal)
	}
}
