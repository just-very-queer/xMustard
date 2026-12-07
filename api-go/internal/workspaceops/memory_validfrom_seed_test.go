package workspaceops

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xmustard/api-go/internal/govstore"
)

// remember(valid_from) backdates a memory's world-time start: a fact that became true
// before it was proposed is recalled at a point inside that interval, and a point before
// it is not (PAR-PROV-02).
func TestRememberValidFromBackdatesTheInterval(t *testing.T) {
	dir, ws := singleAgentDir(t), "wsValidFrom"
	e := propose(t, dir, ws, "author", "launch", "the v2 API launched", func(r *ProposeContextRequest) {
		r.ValidFrom = "2026-01-01"
	})
	if e.ValidFrom == "" || !strings.HasPrefix(e.ValidFrom, "2026-01-01") {
		t.Fatalf("valid_from = %q, want 2026-01-01", e.ValidFrom)
	}
	// a date before the start does not hold; the start's own day and after it do
	for _, tc := range []struct {
		asOf string
		want bool
	}{
		{"2025-12-31T23:59:59Z", false},
		{"2026-01-01", true},
		{"2026-06-01", true},
	} {
		res := recallWith(t, dir, ws, RecallRequest{Query: "API launched", AsOf: tc.asOf, Limit: 10})
		got := ids(res)
		if (len(got) == 1 && got[0] == e.ID) != tc.want {
			t.Fatalf("as_of %s returned %v, want %s present=%v", tc.asOf, got, e.ID, tc.want)
		}
	}
}

// A malformed valid_from fails the proposal by name rather than falling back to the
// promotion time; an empty value keeps the promotion's time.
func TestRememberValidFromIsValidatedAndOptional(t *testing.T) {
	dir, ws := singleAgentDir(t), "wsValidFromBad"
	if _, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "t", Content: "fact", ValidFrom: "last tuesday"}}, ContextActor{ID: "author"}); !IsInvalidInput(err) {
		t.Fatalf("a malformed valid_from: %v", err)
	}
	e := propose(t, dir, ws, "author", "now", "a fact with no backdating")
	// the promotion's own start, inside the run's lifetime, not a date
	if e.ValidFrom == "" || strings.HasPrefix(e.ValidFrom, "2026-01-01") {
		t.Fatalf("valid_from without a backdate = %q", e.ValidFrom)
	}
}

// settleEntry passes valid_from through only on the transition to promoted: a later
// verify does not move a start the store already recorded.
func TestValidFromIsSetOnce(t *testing.T) {
	dir, ws := multiAgentDir(t), "wsValidFromOnce"
	e, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "t", Content: "peer-gated fact", Permission: "readwrite", ValidFrom: "2026-02-02"}}, ContextActor{ID: "author"})
	if err != nil {
		t.Fatal(err)
	}
	if e.ValidFrom != "" {
		t.Fatalf("a pending entry has no interval start: %q", e.ValidFrom)
	}
	var promotedEntry *ContextEntry
	for _, peer := range []string{"peer-1", "peer-2"} {
		if promotedEntry, err = VerifyContext(dir, ws, e.ID, peer, true, ""); err != nil {
			t.Fatal(err)
		}
	}
	if promotedEntry.ValidFrom == "" || !strings.HasPrefix(promotedEntry.ValidFrom, "2026-02-02") {
		t.Fatalf("the promotion did not take the proposal's start: %q", promotedEntry.ValidFrom)
	}
	// a re-verify with a different start leaves the recorded one where the first set it
	if _, err := VerifyContextOutcome(dir, ws, e.ID, ContextActor{ID: "peer-3", Verifier: true}, VerifyRequest{}); err != nil {
		t.Fatal(err)
	}
	got, _ := entryView(t, dir, ws, e.ID, false)
	if !strings.HasPrefix(got.ValidFrom, "2026-02-02") {
		t.Fatalf("a later verify moved the interval start: %q", got.ValidFrom)
	}
}

// Recall with no query, paths or seed seeds from the changed symbols (PAR-RCL-03): the
// walk begins at the symbol the working tree changed, so memory anchored near it ranks
// up. The report names the seed and marks it implicit.
func TestRecallWithoutAQuerySeedsFromChangedSymbols(t *testing.T) {
	dir, ws, _, _ := reviewRepo(t)
	origChanges, origNeighbours := recallWorkingChanges, seedNeighbours
	t.Cleanup(func() { recallWorkingChanges, seedNeighbours = origChanges, origNeighbours })
	recallWorkingChanges = func(context.Context, string, string) workingChange {
		return workingChange{files: []string{"p/a.go", "p/b.go"}, seed: "Function:p/a.go:Serve"}
	}
	var walked []string
	seedNeighbours = func(_ context.Context, _, _, seed string) (seedHood, error) {
		walked = append(walked, seed)
		return seedHood{Found: true, Files: map[string]int{"p/a.go": 0}, Symbols: map[string]int{}}, nil
	}
	near := approvedBy(t, dir, ws, "author", "approver", "agent", "the serve loop handles connections")
	storeUpdate(t, dir, ws, func(tx govstore.Tx) error {
		return tx.ReplaceAnchors(context.Background(), near.ID, []string{"p/a.go"}, nil, govstore.Actor{Principal: "test"})
	})
	for i := 0; i < 3; i++ {
		approvedBy(t, dir, ws, "author", "approver", "agent", "unrelated memory "+string(rune('a'+i)))
	}
	res := recallWith(t, dir, ws, RecallRequest{Limit: 5})
	if len(walked) != 1 || walked[0] != "Function:p/a.go:Serve" {
		t.Fatalf("the changed symbol was not the seed: walked %v", walked)
	}
	if seed, ok := res["seed"].(map[string]any); !ok || seed["symbol"] != "Function:p/a.go:Serve" || seed["implicit"] != true {
		t.Fatalf("seed report %v", res["seed"])
	}
	// the memory near the seed is on the page, and it ranks first
	if first := entriesOf(res)[0]; first.ID != near.ID {
		t.Fatalf("the memory near the changed symbol did not rank first: %s", first.ID)
	}
}

// currentWorkingChanges decodes BOTH implicit signals from ONE changetrack result, the
// real shape the core writes: the changed paths that focus the ranking, and the seed
// symbol, read from `dirty_symbols[].symbol` (the core emits no `name` key). A
// contract-break symbol is preferred as the seed, and it is qualified by its path so
// impact resolves the exact declaration. This test drives the decode end to end through
// a stub core, which the older seam-only test never did — and so could not catch the
// wrong key.
func TestCurrentWorkingChangesDecodesPathsAndSeed(t *testing.T) {
	dir := t.TempDir()
	ws := "wsChangedSeed"
	writeSnapshotWithRoot(t, dir, ws, t.TempDir())
	core := filepath.Join(t.TempDir(), "xmustard-core")
	script := `#!/bin/sh
case "$1 $2" in
"changetrack working-changes") echo '{"changed_files":[{"path":"svc/server.go","change":"modified"}],"dirty_symbols":[{"path":"svc/server.go","symbol":"Serve","kind":"function","change":"modified","contract_break":false},{"path":"svc/config.go","symbol":"Load","kind":"function","change":"modified","contract_break":true,"signature_change":"args"}]}' ;;
*) echo '{}' ;;
esac
`
	if err := os.WriteFile(core, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XMUSTARD_CORE_BIN", core)
	change := currentWorkingChanges(context.Background(), dir, ws)
	if len(change.files) != 1 || change.files[0] != "svc/server.go" {
		t.Fatalf("changed paths = %v, want the changed_files path", change.files)
	}
	// the contract-break symbol wins over the first-listed one, qualified by path
	if change.seed != "Function:svc/config.go:Load" {
		t.Fatalf("seed = %q, want the contract-break symbol as a UID", change.seed)
	}
}

// A dirty symbol's legacy kind maps to the index label for the UID form, and a kind the
// index splits several ways (type) falls back to the plain name path impact resolves by
// name.
func TestChangedSeedTargetQualifiesByKind(t *testing.T) {
	for _, tc := range []struct {
		kind, symbol, path, want string
	}{
		{"function", "Serve", "svc/a.go", "Function:svc/a.go:Serve"},
		{"method", "Store.Get", "svc/b.go", "Method:svc/b.go:Store.Get"},
		{"class", "Widget", "ui/w.ts", "Class:ui/w.ts:Widget"},
		{"type", "Config", "svc/c.go", "Config"},
	} {
		if got := changedSeedTarget(tc.path, tc.symbol, tc.kind); got != tc.want {
			t.Errorf("changedSeedTarget(%q, %q, %q) = %q, want %q", tc.path, tc.symbol, tc.kind, got, tc.want)
		}
	}
}

// A working-changes result with no dirty symbol (or an unreadable one) seeds nothing;
// the changed paths still focus the ranking.
func TestDecodeWorkingChangeWithoutASymbolSeedsNothing(t *testing.T) {
	got := decodeWorkingChange(json.RawMessage(`{"changed_files":[{"path":"a.go"}],"dirty_symbols":[]}`))
	if got.seed != "" || len(got.files) != 1 || got.files[0] != "a.go" {
		t.Fatalf("decode = %+v", got)
	}
	if bad := decodeWorkingChange(json.RawMessage(`not json`)); bad.seed != "" || bad.files != nil {
		t.Fatalf("an undecodable result = %+v", bad)
	}
}
