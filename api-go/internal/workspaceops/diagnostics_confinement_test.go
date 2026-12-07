package workspaceops

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// diagnosticsFixturePayload is a minimal LSP publishDiagnostics body naming one path,
// enough for the Rust normalizer to produce one row.
const diagnosticsFixturePayload = `{
	"path": "src/app.py",
	"diagnostics": [{
		"range": {"start": {"line": 0, "character": 6}, "end": {"line": 0, "character": 19}},
		"severity": 1,
		"code": "PY100",
		"source": "pyright",
		"message": "Example LSP diagnostic."
	}]
}`

// The HTTP route (workspace authority) must refuse an input path outside the workspace:
// an absolute host path, a ".." escape, and a symlink that leaves the root. Before the
// confinement, the resolver accepted any absolute path with only os.Stat, so
// POST .../diagnostics/run was a host-file read oracle.
func TestResolveDiagnosticsInputConfinesToWorkspace(t *testing.T) {
	dataDir, workspaceID, _, repoRoot := writeIssueContextFixture(t, false)
	_ = dataDir
	_ = workspaceID

	// A file that exists outside the workspace: the old code would accept it.
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.json")
	if err := os.WriteFile(outside, []byte(diagnosticsFixturePayload), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	// A `../` escape that names a file which really exists next to the workspace root,
	// so the case fails on the confinement, not on a stat miss.
	if err := os.WriteFile(filepath.Join(filepath.Dir(repoRoot), "outside.json"), []byte(diagnosticsFixturePayload), 0o644); err != nil {
		t.Fatalf("write sibling file: %v", err)
	}
	// A symlink inside the workspace that points outside it.
	if err := os.Symlink(outside, filepath.Join(repoRoot, "escape.json")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}

	cases := []struct {
		name  string
		input string
	}{
		{"absolute host path", outside},
		{"parent traversal", "../outside.json"},
		{"symlink escape", "escape.json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := resolveDiagnosticsInput(repoRoot, tc.input, DiagnosticsOptions{}); err == nil {
				t.Fatalf("workspace confinement must refuse %q", tc.input)
			}
		})
	}

	// A file inside the workspace is accepted by a workspace-relative path.
	insideRel := ".git/xm-diag-fixture.json"
	if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, insideRel), []byte(diagnosticsFixturePayload), 0o644); err != nil {
		t.Fatalf("write inside file: %v", err)
	}
	got, rel, err := resolveDiagnosticsInput(repoRoot, insideRel, DiagnosticsOptions{})
	if err != nil {
		t.Fatalf("an in-workspace path must be accepted: %v", err)
	}
	if want := filepath.Join(repoRoot, filepath.FromSlash(insideRel)); got != want {
		t.Fatalf("resolved path = %q, want %q", got, want)
	}
	if rel != insideRel {
		t.Fatalf("confined relative path = %q, want %q (the staging step needs it)", rel, insideRel)
	}
	// The Pi e2e names its fixture the same way (a path under .git, which git status
	// does not list), so prove that exact case also stages: the route reads a copy.
	staged, cleanup, err := stageDiagnosticsInput(repoRoot, rel)
	if err != nil {
		t.Fatalf("a .git-relative input must stage for the normalizer: %v", err)
	}
	defer cleanup()
	if content, err := os.ReadFile(staged); err != nil || string(content) != diagnosticsFixturePayload {
		t.Fatalf("staged .git input must carry the fixture bytes, got %v", err)
	}
}

// Workspace authority never hands the core a path it will re-open by name: the file
// is staged through the symlink-refusing fd walk, so a symlink (even one that points
// back inside the workspace) is refused rather than followed, and the staged copy
// carries exactly the validated file's bytes.
func TestStageDiagnosticsInputRefusesSymlinksAndCopiesTheFile(t *testing.T) {
	_, _, _, repoRoot := writeIssueContextFixture(t, false)
	target := filepath.Join(repoRoot, "diagnostics-target.json")
	if err := os.WriteFile(target, []byte(diagnosticsFixturePayload), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(repoRoot, "diagnostics-link.json")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if _, _, err := stageDiagnosticsInput(repoRoot, "diagnostics-link.json"); err == nil {
		t.Fatalf("a symlink input must be refused even when it points inside the workspace")
	}

	staged, cleanup, err := stageDiagnosticsInput(repoRoot, "diagnostics-target.json")
	if err != nil {
		t.Fatalf("stage a regular file: %v", err)
	}
	defer cleanup()
	if staged == target {
		t.Fatalf("the staged path must be a private copy, not the workspace path")
	}
	content, err := os.ReadFile(staged)
	if err != nil {
		t.Fatalf("read staged copy: %v", err)
	}
	if string(content) != diagnosticsFixturePayload {
		t.Fatalf("staged copy differs from the workspace file")
	}
	cleanup()
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("cleanup must remove the staged copy")
	}
}

// A staging failure that is not the walk's symlink/escape refusal is reported as a
// read failure, not as a symlink: a missing file or a permission error must not read
// as a planted symlink in plan.blockers or in a persisted plan.
func TestStageDiagnosticsInputReportsNonSymlinkFailuresNeutrally(t *testing.T) {
	_, _, _, repoRoot := writeIssueContextFixture(t, false)
	_, _, err := stageDiagnosticsInput(repoRoot, "does-not-exist.json")
	if err == nil {
		t.Fatalf("a missing input must fail staging")
	}
	msg := err.Error()
	if strings.Contains(msg, "symlink") {
		t.Fatalf("a missing file was described as a symlink refusal: %v", err)
	}
	if !strings.Contains(msg, "could not be read") {
		t.Fatalf("expected a neutral read-failure message, got %v", err)
	}
	if !errors.Is(err, ErrInvalidDiagnosticsRequest) {
		t.Fatalf("a staging failure must stay a diagnostics bad-input error, got %v", err)
	}
}

// The plan refuses an in-workspace symlink as a blocker (the staging step fails), so
// the HTTP route cannot be pointed at a symlink that swaps targets after the check.
func TestPlanDiagnosticsBlocksASymlinkedInputPath(t *testing.T) {
	dataDir, workspaceID, _, repoRoot := writeIssueContextFixture(t, false)
	target := filepath.Join(repoRoot, "diagnostics-target.json")
	if err := os.WriteFile(target, []byte(diagnosticsFixturePayload), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(repoRoot, "diagnostics-link.json")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	plan, err := PlanDiagnostics(dataDir, workspaceID, DiagnosticsRequest{
		InputPath:  "diagnostics-link.json",
		SourceKind: "lsp",
		SourceName: "pyright",
		DSN:        optionalString("postgres://user:secret@example.com/xmustard"),
	})
	if err != nil {
		t.Fatalf("plan diagnostics: %v", err)
	}
	if plan.CanRun {
		t.Fatalf("a symlinked input path must block the plan, got %#v", plan)
	}
	if !strings.Contains(strings.Join(plan.Blockers, "\n"), "symlink") {
		t.Fatalf("expected a symlink blocker, got %#v", plan.Blockers)
	}
}

// The local administrator authority reads its own filesystem (the CLI's contract): an
// absolute host path is accepted there.
func TestResolveDiagnosticsInputLocalOperatorAllowsHostPath(t *testing.T) {
	_, _, _, repoRoot := writeIssueContextFixture(t, false)
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.json")
	if err := os.WriteFile(outside, []byte(diagnosticsFixturePayload), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	got, rel, err := resolveDiagnosticsInput(repoRoot, outside, DiagnosticsOptions{InputAuthority: DiagnosticsInputLocalOperator})
	if err != nil {
		t.Fatalf("local operator authority must accept a host path: %v", err)
	}
	if got != outside {
		t.Fatalf("resolved path = %q, want %q", got, outside)
	}
	if rel != "" {
		t.Fatalf("local operator authority stages nothing, got relative path %q", rel)
	}
}

// PlanDiagnostics (the HTTP default, workspace authority) turns a refused path into a
// blocker rather than an error, so a caller sees the refusal in plan.blockers.
func TestPlanDiagnosticsBlocksAnOutOfWorkspaceInputPath(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, false)
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.json")
	if err := os.WriteFile(outside, []byte(diagnosticsFixturePayload), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	plan, err := PlanDiagnostics(dataDir, workspaceID, DiagnosticsRequest{
		InputPath:  outside,
		SourceKind: "lsp",
		SourceName: "pyright",
		DSN:        optionalString("postgres://user:secret@example.com/xmustard"),
	})
	if err != nil {
		t.Fatalf("plan diagnostics: %v", err)
	}
	if plan.CanRun {
		t.Fatalf("an out-of-workspace input path must block the plan, got %#v", plan)
	}
	if !strings.Contains(strings.Join(plan.Blockers, "\n"), "must stay inside the workspace") {
		t.Fatalf("expected a confinement blocker, got %#v", plan.Blockers)
	}
}

// persistDiagnosticsBaseline writes the run row and every finding in one transaction:
// a failure partway must roll the whole baseline back, so a diagnostic_runs row never
// survives without its rows (or vice versa).
func TestPersistDiagnosticsBaselineRunsInOneTransaction(t *testing.T) {
	dataDir, workspaceID, _, repoRoot := writeIssueContextFixture(t, false)
	inputPath := filepath.Join(repoRoot, "diagnostics.json")
	if err := os.WriteFile(inputPath, []byte(diagnosticsFixturePayload), 0o644); err != nil {
		t.Fatalf("write diagnostics input: %v", err)
	}

	candidatesJSON, _ := json.Marshal([]map[string]any{})
	semanticBaselineJSON, _ := json.Marshal([]map[string]any{})
	fakeConn := &fakeSemanticConn{
		queryRows: []pgx.Row{
			fakeSemanticJSONRow(semanticBaselineJSON), // resolveDiagnosticSemanticBaseline
			fakeSemanticBaselineRowValues(int64(11)),  // upsertSemanticFile -> file_id
			fakeSemanticBaselineRowValues(true),       // hasMaterializedSymbolSummary
			fakeSemanticJSONRow(candidatesJSON),       // findBestDiagnosticSymbolLink
		},
	}
	restore := stubSemanticPostgresConnection(fakeConn)
	defer restore()

	plan, err := PlanDiagnosticsWithOptions(dataDir, workspaceID, DiagnosticsRequest{
		InputPath:  "diagnostics.json",
		SourceKind: "lsp",
		SourceName: "pyright",
		DSN:        optionalString("postgres://user:secret@example.com/xmustard"),
		SchemaName: optionalString("xmustard"),
	}, DiagnosticsOptions{})
	if err != nil {
		t.Fatalf("plan diagnostics: %v", err)
	}
	if !plan.CanRun {
		t.Fatalf("expected a runnable plan, got blockers %#v", plan.Blockers)
	}
	if _, _, err := persistDiagnosticsBaseline(dataDir, "postgres://user:secret@example.com/xmustard", "xmustard", plan); err != nil {
		t.Fatalf("persist diagnostics baseline: %v", err)
	}
	if fakeConn.began != 1 || fakeConn.committed != 1 {
		t.Fatalf("expected exactly one BEGIN+COMMIT, got began=%d committed=%d rolledBack=%d", fakeConn.began, fakeConn.committed, fakeConn.rolledBack)
	}
	if !containsSubstring(fakeConn.execSQL, "insert into xmustard.diagnostic_runs") || !containsSubstring(fakeConn.execSQL, "insert into xmustard.diagnostics") {
		t.Fatalf("expected the run and row writes, got %#v", fakeConn.execSQL)
	}
}

// A commit failure rolls the baseline back: the caller gets an error and no partial
// write is treated as persisted.
func TestPersistDiagnosticsBaselineRollsBackOnCommitFailure(t *testing.T) {
	dataDir, workspaceID, _, repoRoot := writeIssueContextFixture(t, false)
	inputPath := filepath.Join(repoRoot, "diagnostics.json")
	if err := os.WriteFile(inputPath, []byte(diagnosticsFixturePayload), 0o644); err != nil {
		t.Fatalf("write diagnostics input: %v", err)
	}
	candidatesJSON, _ := json.Marshal([]map[string]any{})
	semanticBaselineJSON, _ := json.Marshal([]map[string]any{})
	fakeConn := &fakeSemanticConn{
		queryRows: []pgx.Row{
			fakeSemanticJSONRow(semanticBaselineJSON), // resolveDiagnosticSemanticBaseline
			fakeSemanticBaselineRowValues(int64(11)),  // upsertSemanticFile -> file_id
			fakeSemanticBaselineRowValues(true),       // hasMaterializedSymbolSummary
			fakeSemanticJSONRow(candidatesJSON),       // findBestDiagnosticSymbolLink
		},
		commitErr: os.ErrDeadlineExceeded,
	}
	restore := stubSemanticPostgresConnection(fakeConn)
	defer restore()

	plan, err := PlanDiagnosticsWithOptions(dataDir, workspaceID, DiagnosticsRequest{
		InputPath:  "diagnostics.json",
		SourceKind: "lsp",
		SourceName: "pyright",
		DSN:        optionalString("postgres://user:secret@example.com/xmustard"),
		SchemaName: optionalString("xmustard"),
	}, DiagnosticsOptions{})
	if err != nil {
		t.Fatalf("plan diagnostics: %v", err)
	}
	if _, _, err := persistDiagnosticsBaseline(dataDir, "postgres://user:secret@example.com/xmustard", "xmustard", plan); err == nil {
		t.Fatalf("a commit failure must fail the baseline")
	}
	if fakeConn.rolledBack != 1 {
		t.Fatalf("expected the failed commit to roll back, got rolledBack=%d", fakeConn.rolledBack)
	}
}
