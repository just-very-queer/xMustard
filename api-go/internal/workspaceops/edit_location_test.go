package workspaceops

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Go cap on one edit-location answer is the core's own. Reading the core's source
// keeps the two from drifting, as TestTheScanCapsMatchTheCoreCeilings does for the scan
// caps.
func TestEditLocationCapMatchesTheCore(t *testing.T) {
	core, err := os.ReadFile(filepath.Join(coreSrcDir(t), "src", "index", "editloc.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(core), "pub const MAX_CANDIDATES: usize = 20;") {
		t.Fatalf("the core's edit-location cap is not 20 any more; EditLocationCandidates must follow it")
	}
	if EditLocationCandidates != 20 {
		t.Fatalf("EditLocationCandidates is %d, want 20", EditLocationCandidates)
	}
}

// editLocationCore writes a fake core that records its argv and answers the one
// subcommand the prediction runs; everything else answers an empty object.
func editLocationCore(t *testing.T, answer string) (core, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args")
	core = filepath.Join(dir, "xmustard-core")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = symbolgraph ] && [ \"$2\" = edit-location ]; then printf '%s\\n' \"$@\" > " + argsFile + "; printf '%s' '" + answer + "'; exit 0; fi\n" +
		"echo '{}'\n"
	if err := os.WriteFile(core, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return core, argsFile
}

// The prediction runs `symbolgraph edit-location`, sends the limit as its flag and the
// issue text as its last positional, and decodes the core's completeness marker,
// candidates and causes unchanged.
func TestPredictEditLocationsRunsTheCoreAndDecodesIt(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, false)
	answer := `{"candidates":[{"path":"src/app.py","symbol":"ExportService","kind":"Class",` +
		`"line_span":[1,3],"score":90,"reasons":["the symbol name matches export"],"granularity":"symbol"}],` +
		`"total":1,"candidates_truncated":false,"completeness":"lower_bound",` +
		`"causes":["the index is not at HEAD"],"query_terms":["export"],` +
		`"freshness":{"status":"behind"},"coverage":{"complete":true}}`
	core, argsFile := editLocationCore(t, answer)
	t.Setenv("XMUSTARD_CORE_BIN", core)

	result, err := PredictEditLocations(context.Background(), dataDir, workspaceID, EditLocationRequest{
		IssueText: "Export flow drops the summary column",
		Limit:     7,
	})
	if err != nil {
		t.Fatalf("predict edit locations: %v", err)
	}
	if result.Completeness != "lower_bound" || result.Total != 1 || len(result.Candidates) != 1 {
		t.Fatalf("unexpected result: %#v", result)
	}
	if result.Candidates[0].Symbol == nil || *result.Candidates[0].Symbol != "ExportService" {
		t.Fatalf("unexpected candidate: %#v", result.Candidates[0])
	}
	if len(result.Causes) != 1 || !strings.Contains(result.Causes[0], "not at HEAD") {
		t.Fatalf("the causes must pass through: %#v", result.Causes)
	}
	if len(result.Freshness) == 0 || len(result.Coverage) == 0 {
		t.Fatalf("the envelope must pass through: %#v", result)
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := string(raw)
	for _, want := range []string{"symbolgraph\n", "edit-location\n", "--limit=7\n"} {
		if !strings.Contains(args, want) {
			t.Fatalf("the core argv lacks %q:\n%s", want, args)
		}
	}
	// The issue text is the last positional, so a flag-looking word in it is not a flag.
	if !strings.HasSuffix(strings.TrimSpace(args), "Export flow drops the summary column") {
		t.Fatalf("the issue text is not the last positional:\n%s", args)
	}
}

// An empty issue text is refused before any core runs: there is nothing to rank. The
// marker file can only exist if the core's edit-location branch ran, so its absence after
// the call is what shows no core ran.
func TestPredictEditLocationsRejectsEmptyText(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, false)
	ran := filepath.Join(t.TempDir(), "ran")
	core := filepath.Join(filepath.Dir(ran), "xmustard-core")
	script := "#!/bin/sh\nif [ \"$1\" = symbolgraph ] && [ \"$2\" = edit-location ]; then touch " + ran + "; fi\necho '{}'\n"
	if err := os.WriteFile(core, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XMUSTARD_CORE_BIN", core)
	if _, err := PredictEditLocations(context.Background(), dataDir, workspaceID, EditLocationRequest{IssueText: "   "}); err == nil {
		t.Fatal("an empty issue text must be refused")
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("an empty issue text must be refused before any core runs")
	}
}

// A core answer that omits a member or sends null still yields array-typed members, so
// every edit_locations block has `"candidates":[]`/`"causes":[]`, never JSON null. The
// failure branch in BuildIssueContextPacketWith already builds empty slices; this pins the
// success branch to the same shape.
func TestPredictEditLocationsNormalisesNilMembers(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, false)
	core, _ := editLocationCore(t, `{"completeness":"lower_bound"}`)
	t.Setenv("XMUSTARD_CORE_BIN", core)
	result, err := PredictEditLocations(context.Background(), dataDir, workspaceID, EditLocationRequest{IssueText: "export"})
	if err != nil {
		t.Fatalf("predict edit locations: %v", err)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, null := range []string{`"candidates":null`, `"causes":null`, `"query_terms":null`} {
		if strings.Contains(string(encoded), null) {
			t.Fatalf("a decoded answer must normalise %s to []: %s", null, encoded)
		}
	}
	for _, empty := range []string{`"candidates":[]`, `"causes":[]`, `"query_terms":[]`} {
		if !strings.Contains(string(encoded), empty) {
			t.Fatalf("a decoded answer must carry %s: %s", empty, encoded)
		}
	}

	// An answer of `{}`: no completeness marker at all. OQ-N18's default is `lower_bound`
	// unless completeness is proven, so the empty marker must not pass through (it would
	// render as `Edit locations ():`); it becomes `lower_bound` and names itself.
	core, _ = editLocationCore(t, `{}`)
	t.Setenv("XMUSTARD_CORE_BIN", core)
	bare, err := PredictEditLocations(context.Background(), dataDir, workspaceID, EditLocationRequest{IssueText: "export"})
	if err != nil {
		t.Fatalf("predict edit locations: %v", err)
	}
	if bare.Completeness != "lower_bound" {
		t.Fatalf("an answer with no marker must be lower_bound, got %q", bare.Completeness)
	}
	if len(bare.Causes) != 1 || !strings.Contains(bare.Causes[0], "no recognised completeness marker") {
		t.Fatalf("the unrecognised marker must name itself as a cause: %#v", bare.Causes)
	}

	// An unknown non-empty marker is normalised the same way, and still names itself.
	core, _ = editLocationCore(t, `{"completeness":"partial"}`)
	t.Setenv("XMUSTARD_CORE_BIN", core)
	unknown, err := PredictEditLocations(context.Background(), dataDir, workspaceID, EditLocationRequest{IssueText: "export"})
	if err != nil {
		t.Fatalf("predict edit locations: %v", err)
	}
	if unknown.Completeness != "lower_bound" {
		t.Fatalf("an unknown marker must be lower_bound, got %q", unknown.Completeness)
	}
	if len(unknown.Causes) != 1 || !strings.Contains(unknown.Causes[0], `"partial"`) {
		t.Fatalf("the unknown marker must be quoted in its cause: %#v", unknown.Causes)
	}
}

// The prediction is opt-in (OQ-N18): the default packet carries no edit_locations member
// and no Edit locations prompt section, so every existing consumer sees the same bytes it
// did before this field existed.
func TestIssueContextPacketEditLocationsAreOptIn(t *testing.T) {
	dataDir, workspaceID, issueID, repoRoot := writeIssueContextFixture(t, false)
	installFakeAstGrep(t, repoRoot)

	packet, err := BuildIssueContextPacket(dataDir, workspaceID, issueID)
	if err != nil {
		t.Fatalf("build issue context packet: %v", err)
	}
	encoded, err := json.Marshal(packet)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "edit_locations") {
		t.Fatalf("the default packet must not carry edit_locations: %s", encoded)
	}
	if strings.Contains(packet.Prompt, "Edit locations") {
		t.Fatalf("the default prompt must not carry an edit-location section:\n%s", packet.Prompt)
	}

	core, _ := editLocationCore(t, `{"candidates":[],"total":0,"candidates_truncated":false,`+
		`"completeness":"lower_bound","causes":["no indexed region matches the issue text"],"query_terms":["export"]}`)
	t.Setenv("XMUSTARD_CORE_BIN", core)
	opted, err := BuildIssueContextPacketWith(context.Background(), dataDir, workspaceID, issueID, EditLocationOptions{Enabled: true})
	if err != nil {
		t.Fatalf("build issue context packet with edit locations: %v", err)
	}
	if opted.EditLocations == nil {
		t.Fatal("an enabled prediction must carry edit_locations")
	}
	if opted.EditLocations.Completeness != "lower_bound" || len(opted.EditLocations.Causes) != 1 {
		t.Fatalf("unexpected prediction: %#v", opted.EditLocations)
	}
	if !strings.Contains(opted.Prompt, "Edit locations (lower_bound):") ||
		!strings.Contains(opted.Prompt, "Uncertainty:") {
		t.Fatalf("the prompt must render the prediction with its uncertainty:\n%s", opted.Prompt)
	}
}

// A core that cannot answer the prediction (no index, a degraded store) is reported in
// the prediction's own causes, never as an error of the whole packet.
func TestIssueContextPacketEditLocationFailureIsLocal(t *testing.T) {
	dataDir, workspaceID, issueID, repoRoot := writeIssueContextFixture(t, false)
	installFakeAstGrep(t, repoRoot)
	// an exit 1 on the prediction: the packet still builds, with a lower bound
	dir := t.TempDir()
	failing := filepath.Join(dir, "xmustard-core")
	script := "#!/bin/sh\nif [ \"$1\" = symbolgraph ] && [ \"$2\" = edit-location ]; then echo 'boom' >&2; exit 1; fi\necho '{}'\n"
	if err := os.WriteFile(failing, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XMUSTARD_CORE_BIN", failing)

	packet, err := BuildIssueContextPacketWith(context.Background(), dataDir, workspaceID, issueID, EditLocationOptions{Enabled: true})
	if err != nil {
		t.Fatalf("a failed prediction must not fail the packet: %v", err)
	}
	if packet.EditLocations == nil || packet.EditLocations.Completeness != "lower_bound" {
		t.Fatalf("unexpected prediction: %#v", packet.EditLocations)
	}
	if len(packet.EditLocations.Causes) != 1 || !strings.Contains(packet.EditLocations.Causes[0], "could not run") {
		t.Fatalf("the failure must be a cause: %#v", packet.EditLocations.Causes)
	}
}

// The prompt section names the marker, every cause, and each candidate's path, symbol and
// span, so the rendered prompt and the JSON cannot disagree about what was predicted.
func TestRenderEditLocations(t *testing.T) {
	if text := renderEditLocations(nil); text != "" {
		t.Fatalf("nil must render nothing, got %q", text)
	}
	symbol := "ExportService/export_summary"
	text := renderEditLocations(&EditLocationResult{
		Completeness: "lower_bound",
		Causes:       []string{"the index is behind HEAD"},
		Candidates: []EditLocationCandidate{
			{Path: "src/app.py", Symbol: &symbol, LineSpan: [2]int{1, 3}, Granularity: "symbol", Score: 42},
			{Path: "src/util.py", LineSpan: [2]int{7, 9}, Granularity: "chunk", Score: 3},
		},
	})
	for _, want := range []string{
		"Edit locations (lower_bound):",
		"- the index is behind HEAD",
		"- src/app.py ExportService/export_summary:1-3 (symbol, score 42)",
		"- src/util.py:7-9 (chunk, score 3)",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("rendered prompt lacks %q:\n%s", want, text)
		}
	}
}
