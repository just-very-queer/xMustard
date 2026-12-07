package workspaceops

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// WS-59f: op=rename and op=delete are the blast form's own operations, alongside the
// occurrence reads (WS-59d), and new_name is rename's own argument. Both are in the one
// enum the tool advertises, and neither selects a form of its own.
func TestImpactFlagsCarriesThePlanOperations(t *testing.T) {
	if !slices.Equal(ImpactOps, []string{"refs", "definition", "implementations", "rename", "delete"}) {
		t.Fatalf("ImpactOps is %v", ImpactOps)
	}
	// a plan forwards its op as the core's --op flag, exactly as an occurrence read does
	for _, op := range PlanOps {
		got, err := ImpactFlags(ImpactBlast, map[string]string{"op": op, "limit": "5"})
		if err != nil || !slices.Equal(got, []string{"--op=" + op, "--limit=5"}) {
			t.Fatalf("%s: got %v %v", op, got, err)
		}
	}
	// rename forwards new_name as --new-name; the core reads it, the API never applies it
	got, err := ImpactFlags(ImpactBlast, map[string]string{"op": "rename", "new_name": "OpenStore"})
	if err != nil || !slices.Contains(got, "--new-name=OpenStore") || !slices.Contains(got, "--op=rename") {
		t.Fatalf("new_name did not reach the core flags: %v %v", got, err)
	}
	// op= is still the blast form's: a plan operation with path= is refused by the form
	// check, like an occurrence operation
	for _, form := range []ImpactForm{ImpactTrace, ImpactFile, ImpactChanges, ImpactSinceIndex} {
		if _, err := ImpactFlags(form, map[string]string{"op": "rename", "new_name": "X"}); !IsInvalidInput(err) {
			t.Fatalf("%s took op=rename: %v", form, err)
		}
	}
}

// new_name is rename's own: a new_name beside any other operation, or beside none, is
// refused rather than carried into a result that has no `new` member to hold it. It is
// also validated: blank, over the length cap, or carrying a line break or NUL is refused.
func TestNewNameBelongsToRenameAndIsBounded(t *testing.T) {
	for _, params := range []map[string]string{
		{"op": "delete", "new_name": "OpenStore"},
		{"op": "refs", "new_name": "OpenStore"},
		{"new_name": "OpenStore"},
	} {
		if _, err := ImpactFlags(ImpactBlast, params); !IsInvalidInput(err) || !strings.Contains(err.Error(), "new_name") {
			t.Fatalf("%v: want a new_name refusal, got %v", params, err)
		}
	}
	for _, bad := range []string{" ", "a\nb", "a\x00b", strings.Repeat("a", 257)} {
		if _, err := ImpactFlags(ImpactBlast, map[string]string{"op": "rename", "new_name": bad}); !IsInvalidInput(err) {
			t.Fatalf("new_name %q was accepted: %v", bad, err)
		}
	}
	// a valid name passes, and the longest allowed is exactly 256 bytes
	if _, err := ImpactFlags(ImpactBlast, map[string]string{"op": "rename", "new_name": strings.Repeat("a", 256)}); err != nil {
		t.Fatalf("a 256-byte name was refused: %v", err)
	}
}

// IsPlanOp is the one predicate the route and the plan read share for the plan half of
// op=; it answers only for the two plan operations.
func TestIsPlanOpCoversOnlyThePlanOperations(t *testing.T) {
	for _, op := range PlanOps {
		if !IsPlanOp(op) {
			t.Fatalf("%q is a plan operation but IsPlanOp says no", op)
		}
	}
	for _, op := range []string{"", "refs", "definition", "implementations", "rename2", "Rename"} {
		if IsPlanOp(op) {
			t.Fatalf("%q is not a plan operation but IsPlanOp says yes", op)
		}
	}
}

// SymbolPlanCtx refuses an op that is not a plan operation before any core runs, and
// refuses a rename with no new_name, so a caller never receives a plan it did not ask
// for (the occurrence read answers the three occurrence operations).
func TestSymbolPlanCtxRefusesTheWrongOperationAndAnEmptyRename(t *testing.T) {
	for _, params := range []map[string]string{
		{"op": "refs"},
		{"op": "definition"},
		{"op": ""},
		{"op": "delete", "new_name": "X"},
	} {
		if _, err := SymbolPlanCtx(t.Context(), t.TempDir(), "ws", "S", params); !IsInvalidInput(err) {
			t.Fatalf("%v: want invalid input before the core runs, got %v", params, err)
		}
	}
}

// A plan page's cursor is signed over the symbol and the operation, so a refs cursor
// never pages a rename and one plan's cursor never pages another's. The reconciler reads
// the plan's own list member and re-signs the position the budget's cut reached.
func TestPlanCursorIsBoundToItsOperationAndTheReconcilerReadsItsList(t *testing.T) {
	const ws, symbol = "ws", "Store"
	cursor := OccurrenceCursor(ws, symbol, "rename")(3)
	if _, err := DecodeOccurrenceCursor(ws, symbol, "delete", cursor); !IsInvalidInput(err) {
		t.Fatalf("a rename cursor paged a delete: %v", err)
	}
	if _, err := DecodeOccurrenceCursor(ws, symbol, "refs", cursor); !IsInvalidInput(err) {
		t.Fatalf("a rename cursor paged a refs list: %v", err)
	}
	if n, err := DecodeOccurrenceCursor(ws, symbol, "rename", cursor); err != nil || n != 3 {
		t.Fatalf("the rename cursor does not decode: %d %v", n, err)
	}

	// a rename page the budget trimmed: the cursor re-signs to the page offset plus the
	// rows delivered, so following it skips nothing
	signed, err := signOccurrencePage(
		[]byte(`{"total":9,"offset":2,"edits":[{"path":"a.go"},{"path":"b.go"},{"path":"c.go"}],"next_cursor":"5"}`),
		occurrenceRanking(ws, symbol, "rename"))
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.Replace(string(signed), `"edits":[{"path":"a.go"},{"path":"b.go"},{"path":"c.go"}]`,
		`"edits":[{"path":"a.go"}]`, 1)
	if trimmed == string(signed) {
		t.Fatal("the fixture did not trim the list, so it proves nothing")
	}
	out := ReconcilePlanPaging(ws, symbol, "rename", []byte(trimmed))
	var page map[string]json.RawMessage
	if err := json.Unmarshal(out, &page); err != nil {
		t.Fatalf("the reconciled page is not an object: %v", err)
	}
	var next string
	if err := json.Unmarshal(page["next_cursor"], &next); err != nil {
		t.Fatalf("next_cursor is not a string: %v", err)
	}
	if n, err := DecodeOccurrenceCursor(ws, symbol, "rename", next); err != nil || n != 3 {
		t.Fatalf("the reconciled cursor continues at %d, want offset 2 plus 1 row: %v", n, err)
	}

	// A plan's trim rung is named by its list member (edits_trimmed, blocking_trimmed),
	// not the occurrence ladder's bare "trimmed", so the reconciler must read the
	// prefixed name too. This is the last page of a rename: offset 2, one edit delivered
	// by the budget, no core next_cursor, and the core cursor gone (the budget cut it).
	// Without the prefixed name the cut is invisible and the client loses the rows past
	// it with no way back (WS-59f r1-1, the WS-59d-r5-1 defect).
	const lastRenamePage = `{"total":9,"offset":2,"edits":[{"path":"c.go"}],` +
		`"output_budget":{"degraded_stage":"edits_trimmed","stages":["edits_trimmed"],` +
		`"lists":{"edits":{"state":"edits_trimmed","kept":1,"total":3}}}}`
	out = ReconcilePlanPaging(ws, symbol, "rename", []byte(lastRenamePage))
	var trimmedPage map[string]json.RawMessage
	if err := json.Unmarshal(out, &trimmedPage); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(trimmedPage["next_cursor"], &next); err != nil {
		t.Fatalf("a trimmed last rename page has no cursor to continue at: %s", out)
	}
	if n, err := DecodeOccurrenceCursor(ws, symbol, "rename", next); err != nil || n != 3 {
		t.Fatalf("the trimmed last rename page continues at %d, want offset 2 plus 1 row: %v", n, err)
	}

	// the same cut on a delete's last page is reconciled over blocking_refs
	const lastDeletePage = `{"total":9,"offset":4,"blocking_refs":[{"path":"e.go"}],` +
		`"output_budget":{"degraded_stage":"blocking_trimmed","stages":["blocking_trimmed"],` +
		`"lists":{"blocking_refs":{"state":"blocking_trimmed","kept":1,"total":4}}}}`
	out = ReconcilePlanPaging(ws, symbol, "delete", []byte(lastDeletePage))
	if err := json.Unmarshal(out, &trimmedPage); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(trimmedPage["next_cursor"], &next); err != nil {
		t.Fatalf("a trimmed last delete page has no cursor to continue at: %s", out)
	}
	if n, err := DecodeOccurrenceCursor(ws, symbol, "delete", next); err != nil || n != 5 {
		t.Fatalf("the trimmed last delete page continues at %d, want offset 4 plus 1 row: %v", n, err)
	}

	// a delete page is reconciled over blocking_refs, and a page it does not recognise is
	// left untouched
	deletePage := `{"total":4,"offset":0,"blocking_refs":[{"path":"a.go"}],"next_cursor":"1"}`
	out = ReconcilePlanPaging(ws, symbol, "delete", []byte(deletePage))
	var dp map[string]json.RawMessage
	if err := json.Unmarshal(out, &dp); err != nil {
		t.Fatal(err)
	}
	if _, ok := dp["next_cursor"]; !ok {
		t.Fatalf("a delete page with more rows lost its cursor: %s", out)
	}
	occurrence := `{"total":4,"occurrences":[{"path":"a.go"}],"next_cursor":"1"}`
	if got := string(ReconcilePlanPaging(ws, symbol, "delete", []byte(occurrence))); got != occurrence {
		t.Fatalf("a plan reconciler rewrote an occurrence page: %s", got)
	}

	// The plan ladder's counts and total rungs are named by their list member
	// (edits_counts, edits_total), so the reconciler must recognise them as rungs that
	// removed the rows: a cursor into a list that is gone cannot be followed, so the page
	// carries truncated rather than a stale cursor.
	counts := `{"total":4,"offset":0,"edits":[],"edits_by_path":{"a.go":2},"next_cursor":"4",` +
		`"output_budget":{"degraded_stage":"edits_counts","stages":["edits_counts"]}}`
	out = ReconcilePlanPaging(ws, symbol, "rename", []byte(counts))
	var countsPage map[string]json.RawMessage
	if err := json.Unmarshal(out, &countsPage); err != nil {
		t.Fatal(err)
	}
	if c, ok := countsPage["next_cursor"]; ok {
		t.Fatalf("a counts-only plan page kept a cursor %s: %s", c, out)
	}
	if string(countsPage["truncated"]) != `"edits_removed"` {
		t.Fatalf("a counts-only plan page does not name its cut: %s", out)
	}
}

// The plan's query parameters are the occurrence set, so the check that refuses a walk
// argument on an occurrence read refuses it on a plan too: a plan reads the reference
// table and walks nothing.
func TestPlanTakesTheOccurrenceArgumentSetNotTheWalk(t *testing.T) {
	// the shared helper a plan read uses accepts a plain plan request
	if _, err := occurrenceCoreParams(map[string]string{"op": "rename", "new_name": "OpenStore", "limit": "5"}); err != nil {
		t.Fatalf("a plain plan read was refused: %v", err)
	}
	for _, arg := range walkArgs {
		p := map[string]string{"op": "delete", arg: "1"}
		switch arg {
		case "direction", "relation_types", "summary_only", "include_tests":
			p[arg] = "upstream"
		}
		if _, err := occurrenceCoreParams(p); !IsInvalidInput(err) {
			t.Fatalf("a plan took the walk argument %s: %v", arg, err)
		}
	}
}

// A plan crosses two languages' argv: Go builds the flags and the core parses them, so a
// drift between the two sides (a renamed flag, a positional and a flag in the wrong
// order, an offset the Go side puts after the positionals the core stops reading at)
// would pass both suites while every real request failed. This runs the real release
// core, skipped when it is not built, against a small Go repository and asserts the
// edits and blocking refs a rename and a delete actually return (WS-59f r1-6).
func TestPlanReadsTheRealCoreWithItsFlags(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", rustCoreBin(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 60*time.Second)
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/app\n\ngo 1.22\n")
	write("pkg/store/store.go", "package store\n\nfunc NewStore() *T { return &T{} }\n\ntype T struct{}\n")
	// the call site is a row to rename and a reference blocking the delete
	write("cmd/main.go", "package main\n\nimport \"example.com/app/pkg/store\"\n\nfunc run() { _ = store.NewStore() }\n")
	for _, args := range [][]string{
		{"init", "-q"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"},
		{"add", "-A"}, {"commit", "-qm", "c"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	dataDir := t.TempDir()
	snap, err := LoadWorkspace(dataDir, WorkspaceLoadRequest{RootPath: root, AutoScan: true, PreferCachedSnapshot: true})
	if err != nil {
		t.Fatal(err)
	}
	ws := snap.Workspace.WorkspaceID

	rename, err := SymbolPlanCtx(t.Context(), dataDir, ws, "NewStore", map[string]string{
		"op": "rename", "new_name": "OpenStore", "limit": "25",
	})
	if err != nil {
		t.Fatal(err)
	}
	var plan struct {
		Edits []struct {
			Path  string `json:"path"`
			Range struct {
				Line, Col, EndLine, EndCol int
			} `json:"range"`
			Old string `json:"old"`
			New string `json:"new"`
		} `json:"edits"`
		Safe   bool   `json:"safe"`
		Safety string `json:"safety"`
	}
	if err := json.Unmarshal(rename, &plan); err != nil {
		t.Fatalf("the rename is not a plan: %v: %s", err, rename)
	}
	if len(plan.Edits) == 0 {
		t.Fatalf("the real core returned no rename edits, so the flag contract is broken: %s", rename)
	}
	if plan.Edits[0].Old != "NewStore" || plan.Edits[0].New != "OpenStore" {
		t.Fatalf("the edit rewrites the wrong name: %+v", plan.Edits[0])
	}
	if plan.Safety != "unsafe" || plan.Safe {
		t.Fatalf("a name-match rename is not labelled unsafe: %s", rename)
	}

	remove, err := SymbolPlanCtx(t.Context(), dataDir, ws, "NewStore", map[string]string{"op": "delete"})
	if err != nil {
		t.Fatal(err)
	}
	var del struct {
		BlockingRefs []struct {
			Path string `json:"path"`
			Name string `json:"name"`
		} `json:"blocking_refs"`
		Safe bool `json:"safe"`
	}
	if err := json.Unmarshal(remove, &del); err != nil {
		t.Fatalf("the delete is not a plan: %v: %s", err, remove)
	}
	if len(del.BlockingRefs) == 0 || del.Safe {
		t.Fatalf("a referenced symbol read as safe, so the delete contract is broken: %s", remove)
	}
}
