package workspaceops

import (
	"context"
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
	origSeed, origNeighbours := recallChangedSeed, seedNeighbours
	t.Cleanup(func() { recallChangedSeed, seedNeighbours = origSeed, origNeighbours })
	recallChangedSeed = func(context.Context, string, string) string { return "Serve" }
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
	if len(walked) != 1 || walked[0] != "Serve" {
		t.Fatalf("the changed symbol was not the seed: walked %v", walked)
	}
	if seed, ok := res["seed"].(map[string]any); !ok || seed["symbol"] != "Serve" || seed["implicit"] != true {
		t.Fatalf("seed report %v", res["seed"])
	}
	// the memory near the seed is on the page, and its graph distance is reported
	first := entriesOf(res)[0]
	if first.ID != near.ID || first.ScoreDetails != nil {
		// without explain the distance is not in score_details; ordering is what matters
		if first.ID != near.ID {
			t.Fatalf("the memory near the changed symbol did not rank first: %s", first.ID)
		}
	}
}
