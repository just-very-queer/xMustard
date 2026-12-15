package workspaceops

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/rustcore"
)

// severedCore writes a fake core answering ground's calls: the bench fixture's drift,
// coverage and working changes (changedFiles of them), and changes with changesOut,
// recording each `symbolgraph changes` call's arguments in the returned file.
func severedCore(t *testing.T, changedFiles string, changesOut string) (core, calls string) {
	t.Helper()
	dir := t.TempDir()
	core, calls = filepath.Join(dir, "xmustard-core"), filepath.Join(dir, "calls")
	script := `#!/bin/sh
case "$1 $2" in
"changetrack drift") echo '{"has_baseline":true,"stale":false,"head_changed":false,"dirty":false,"baseline_head":"abc123","baseline_indexed_at":"2026-09-25T00:00:00Z","baseline_reason":"registration"}' ;;
"symbolgraph coverage") echo '{"complete":true,"languages":{},"index_status":{"provenance":"live","generation":1,"observed_at":"2026-09-25T00:00:00Z","files":0,"eligible_files":0,"chunks":0,"symbols":0,"references":0,"edges":0,"complete":true}}' ;;
"changetrack working-changes") echo '{"changed_files":` + changedFiles + `,"dirty_symbols":[],"contract_breaks":0}' ;;
"symbolgraph changes") echo "$@" >> '` + calls + `'; ` + changesOut + ` ;;
*) echo '{}' ;;
esac
`
	if err := os.WriteFile(core, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return core, calls
}

// ground's broken_callers (C-SEVERED.1) come from the core's changes since the
// baseline's HEAD, walk skipped: the total and the first five rows in listing order.
// No changed file starts no process; an unknown total, a partial pass and a refusal
// are the field's unknown, never 0.
func TestGroundBrokenCallersFromTheCore(t *testing.T) {
	dataDir, ws := seedGroundBenchWorkspace(t)
	caller := func(i int) string {
		return `{"path":"pkg/c` + string(rune('0'+i)) + `.go","line":` + string(rune('1'+i)) + `,"caller":"C` + string(rune('0'+i)) + `","caller_kind":"Function","drop_cause":"unresolved"}`
	}
	var four, three []string
	for i := range 4 {
		four = append(four, caller(i))
	}
	for i := 4; i < 7; i++ {
		three = append(three, caller(i))
	}
	out := `{"changed_symbols":[` +
		`{"name":"Handle","path":"api.go","change":"removed","contract_break":true,"severed_callers":{"total":4,"callers":[` + strings.Join(four, ",") + `],"provenance":"name_match"}},` +
		`{"name":"Other","path":"api.go","change":"body","contract_break":false},` +
		`{"name":"Run","path":"run.go","change":"signature","contract_break":true,"severed_callers":{"total":3,"callers":[` + strings.Join(three, ",") + `],"provenance":"name_match","truncated":true}}` +
		`],"severed_callers_total":7,"partial":false,"freshness":{"status":"current","indexed_commit":"abc123","head":"abc123"}}`
	core, calls := severedCore(t, `[{"path":"api.go"}]`, "echo '"+out+"'")
	t.Setenv("XMUSTARD_CORE_BIN", core)
	g, err := BuildSessionGrounding(dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	if g.BrokenCallers == nil || *g.BrokenCallers != 7 || len(g.BrokenCallerRows) != maxBrokenCallerRows {
		t.Fatalf("broken_callers = %v, rows %+v (unknown %v)", g.BrokenCallers, g.BrokenCallerRows, g.Unknown)
	}
	first, last := g.BrokenCallerRows[0], g.BrokenCallerRows[4]
	if first != (BrokenCaller{Symbol: "Handle", SymbolPath: "api.go", Change: "removed", Path: "pkg/c0.go", Line: 1, Caller: "C0", DropCause: "unresolved"}) ||
		last.Symbol != "Run" || last.Path != "pkg/c4.go" || last.Change != "signature" {
		t.Fatalf("rows = %+v", g.BrokenCallerRows)
	}
	// Run's references passed the core's scan cap: the count is a lower bound
	if !g.BrokenCallersTruncated || !strings.Contains(g.Summary, "at least 7 caller(s) outside the change still name an export") {
		t.Fatalf("truncated %v, summary = %q", g.BrokenCallersTruncated, g.Summary)
	}
	args, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(args); !strings.Contains(got, "--scope=compare --base=abc123 --severed-only=true") {
		t.Fatalf("changes args = %q", got)
	}

	// a count the core cannot vouch for is no count: never a number, and no rows
	// beside it
	rows := `"changed_symbols":[{"name":"Handle","path":"api.go","change":"removed","contract_break":true,"severed_callers":{"total":1,"callers":[` + caller(0) + `],"provenance":"name_match","truncated":true}}]`
	current := `"freshness":{"status":"current","indexed_commit":"abc123","head":"abc123"}`
	for _, tc := range []struct {
		name, out, reason string
	}{
		{"no index", `echo '{"severed_callers_total":null,"severed_callers_unknown":"the root has no code index, so there is no reference table to read severed callers from"}'`, "the root has no code index"},
		{"an older core without a reason", `echo '{"severed_callers_total":null}'`, "no reference table"},
		{"partial", `echo '{` + rows + `,"severed_callers_total":1,"partial":true,"notes":["symbols were read from 200 of 300 changed source files (cap 200)"],` + current + `}'`, "partial: symbols were read"},
		{"listing cut", `echo '{` + rows + `,"severed_callers_total":1,"severed_callers_unknown":"the diff lists more than 1000 files and the files past the cap were not read","truncated":true,` + current + `}'`, "more than 1000 files"},
		// the index is behind HEAD (a pull since it was built): its references are
		// those of the files before the pull
		{"index behind HEAD", `echo '{` + rows + `,"severed_callers_total":1,"freshness":{"status":"behind","indexed_commit":"0123abc","head":"abc123","behind_by":2}}'`, "the code index is behind against HEAD (indexed commit 0123abc, HEAD abc123)"},
		{"the core refused a stale index", `echo '{"severed_callers_total":null,"severed_callers_unknown":"the code index is behind by 2 commit(s) against HEAD","freshness":{"status":"behind"}}'`, "behind by 2 commit(s)"},
		{"no freshness", `echo '{` + rows + `,"severed_callers_total":1}'`, "carries no index freshness"},
		{"refused", `echo 'symbolgraph changes: revision abc123 names no commit' >&2; exit 2`, "severed callers refused"},
	} {
		core, _ := severedCore(t, `[{"path":"api.go"}]`, tc.out)
		t.Setenv("XMUSTARD_CORE_BIN", core)
		g, err := BuildSessionGrounding(dataDir, ws)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		i := slices.IndexFunc(g.Unknown, func(u GroundingUnknown) bool { return u.Field == "broken_callers" })
		if g.BrokenCallers != nil || i < 0 || !strings.Contains(g.Unknown[i].Reason, tc.reason) {
			t.Fatalf("%s: broken_callers = %v, unknown %+v", tc.name, g.BrokenCallers, g.Unknown)
		}
		if len(g.BrokenCallerRows) != 0 || g.BrokenCallersTruncated || strings.Contains(g.Summary, "caller(s) outside the change") {
			t.Fatalf("%s: an unknown count came with rows %+v, truncated %v, summary %q", tc.name, g.BrokenCallerRows, g.BrokenCallersTruncated, g.Summary)
		}
	}

	// nothing changed since the baseline: nothing to sever, and no process to start
	core, calls = severedCore(t, `[]`, `echo '{}'`)
	t.Setenv("XMUSTARD_CORE_BIN", core)
	g, err = BuildSessionGrounding(dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	if g.BrokenCallers == nil || *g.BrokenCallers != 0 || len(g.BrokenCallerRows) != 0 {
		t.Fatalf("a clean tree has 0 broken callers: %v (unknown %v)", g.BrokenCallers, g.Unknown)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("a clean tree started changes: %v", err)
	}
}

// End to end with the real core: a function renamed in the working tree, its caller in
// another file of the package left alone. ground names that caller (and its line) as a
// broken caller, which the dirty-symbol pass alone cannot: the old name has no symbol
// left to carry a contract break.
func TestGroundBrokenCallersWithTheRealCore(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", rustCoreBin(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 30*time.Second)
	dataDir, root := t.TempDir(), t.TempDir()
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(rel, src string) {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/api\n\ngo 1.22\n")
	write("api.go", "package api\n\n// Handle handles.\nfunc Handle(a int) int {\n\treturn a\n}\n")
	write("run.go", "package api\n\n// Run runs.\nfunc Run() int {\n\treturn Handle(1)\n}\n")
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "t")
	git("add", "-A")
	git("commit", "-qm", "one")
	snap, err := LoadWorkspace(dataDir, WorkspaceLoadRequest{RootPath: root, AutoScan: true, PreferCachedSnapshot: true})
	if err != nil {
		t.Fatal(err)
	}
	ws := snap.Workspace.WorkspaceID
	StartRegistrationBaseline(dataDir, ws)
	waitRegistrationBaselines(t)
	// the code index ground reads references from (a search or impact read builds it;
	// built here at once, so the test does not race a background refresh)
	if out, err := rustcore.RunIndex(context.Background(), "build", root); err != nil {
		t.Fatalf("index build: %v %s", err, out)
	}
	write("api.go", "package api\n\n// Serve handles.\nfunc Serve(a int) int {\n\treturn a\n}\n")
	g, err := BuildSessionGrounding(dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	want := BrokenCaller{Symbol: "Handle", SymbolPath: "api.go", Change: "removed", Path: "run.go", Line: 5, Caller: "Run"}
	if g.BrokenCallers == nil || *g.BrokenCallers != 1 || len(g.BrokenCallerRows) != 1 {
		t.Fatalf("broken_callers = %v rows %+v (unknown %v)", g.BrokenCallers, g.BrokenCallerRows, g.Unknown)
	}
	got := g.BrokenCallerRows[0]
	got.DropCause = "" // the resolver's cause depends on whether the index has moved on
	if got != want {
		t.Fatalf("row = %+v, want %+v", g.BrokenCallerRows[0], want)
	}
}

// The code index ground reads callers from is a previous session's, built before a
// pull added a caller outside the change; its refresh does not run (refused here, as
// when heavy work holds the slot). ground then answers broken_callers unknown with the
// reason, not the stale index's count, which would miss the new caller. Once the index
// is brought to the read's identity, the count is exact and names both callers.
func TestGroundBrokenCallersFromAnIndexBehindHeadAreUnknown(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", rustCoreBin(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 30*time.Second)
	dataDir, root := t.TempDir(), t.TempDir()
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(rel, src string) {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/api\n\ngo 1.22\n")
	write("api.go", "package api\n\n// Handle handles.\nfunc Handle(a int) int {\n\treturn a\n}\n")
	write("run.go", "package api\n\n// Run runs.\nfunc Run() int {\n\treturn Handle(1)\n}\n")
	write("walk.go", "package api\n\n// Walk walks.\nfunc Walk() int {\n\treturn 2\n}\n")
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "t")
	git("add", "-A")
	git("commit", "-qm", "one")
	snap, err := LoadWorkspace(dataDir, WorkspaceLoadRequest{RootPath: root, AutoScan: true, PreferCachedSnapshot: true})
	if err != nil {
		t.Fatal(err)
	}
	ws := snap.Workspace.WorkspaceID
	StartRegistrationBaseline(dataDir, ws)
	waitRegistrationBaselines(t)
	if out, err := rustcore.RunIndex(context.Background(), "build", root); err != nil {
		t.Fatalf("index build: %v %s", err, out)
	}
	// the pull: Walk now calls Handle too
	write("walk.go", "package api\n\n// Walk walks.\nfunc Walk() int {\n\treturn Handle(2)\n}\n")
	git("commit", "-qam", "pull")
	write("api.go", "package api\n\n// Serve handles.\nfunc Serve(a int) int {\n\treturn a\n}\n")

	prev := codeIndexRunner
	t.Cleanup(func() { codeIndexRunner = prev })
	codeIndexRunner = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("index update refused for the test")
	}
	g, err := BuildSessionGrounding(dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(g.Unknown, func(u GroundingUnknown) bool { return u.Field == "broken_callers" })
	if g.BrokenCallers != nil || len(g.BrokenCallerRows) != 0 || i < 0 ||
		!strings.Contains(g.Unknown[i].Reason, "the code index is behind by 1 commit(s) against HEAD") {
		t.Fatalf("a stale index's count was taken: broken_callers = %v rows %+v (unknown %+v)", g.BrokenCallers, g.BrokenCallerRows, g.Unknown)
	}

	// brought to the read's identity, the index names both callers
	codeIndexRunner = prev
	codeIndex.Lock()
	delete(codeIndex.roots, canonicalRoot(root))
	codeIndex.Unlock()
	g, err = BuildSessionGrounding(dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range g.BrokenCallerRows {
		got = append(got, r.Path+":"+strconv.Itoa(r.Line)+":"+r.Caller)
	}
	if g.BrokenCallers == nil || *g.BrokenCallers != 2 || strings.Join(got, ",") != "run.go:5:Run,walk.go:5:Walk" {
		t.Fatalf("broken_callers = %v rows %v (unknown %+v)", g.BrokenCallers, got, g.Unknown)
	}
}
