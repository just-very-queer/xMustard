package workspaceops

import (
	"context"
	"fmt"
	"testing"

	"xmustard/api-go/internal/govstore"
)

// A memory that names a retired entry in prose reports it as refs_stale, with candidate
// entries the caller may have meant; the retired entry is not itself returned.
func TestRecallReportsDanglingTextReference(t *testing.T) {
	dir, ws := singleAgentDir(t), "wsRefsText"
	old := propose(t, dir, ws, "author", "cache note", "the response cache is keyed by path and never expires")
	// naming the old entry's id in prose, the shape a memory quotes when it points at another
	cite := propose(t, dir, ws, "author", "cache change", "as decided in "+old.ID+", the cache now expires hourly")
	if _, err := Remember(dir, ws, RememberRequest{Op: "retire", EntryID: old.ID, Reason: "replaced"},
		ContextActor{ID: "admin", Admin: true}); err != nil {
		t.Fatal(err)
	}
	if e, _ := entryView(t, dir, ws, old.ID, false); e.Lifecycle == "" {
		t.Fatalf("retire did not archive %s: %+v", old.ID, e)
	}
	// a served entry restating the retired one, proposed after the retire so it is not
	// corroborated into the now-retired memory: the candidate the reference may have meant
	replacement := propose(t, dir, ws, "author", "cache note v2", "the response cache is keyed by path and never expires")

	res := recallWith(t, dir, ws, RecallRequest{Query: "cache", Limit: 10})
	var found *ContextEntry
	for _, e := range entriesOf(res) {
		if e.ID == cite.ID {
			found = &e
		}
	}
	if found == nil {
		t.Fatalf("the citing memory was not returned: %v", ids(res))
	}
	if len(found.RefsStale) != 1 {
		t.Fatalf("refs_stale = %+v, want one dangling reference to %s", found.RefsStale, old.ID)
	}
	ref := found.RefsStale[0]
	// an archived entry recalls never ranks, so its state is its lifecycle name
	if ref.Kind != "text" || ref.Reference != old.ID || ref.State != govstore.LifecycleArchived {
		t.Fatalf("dangling reference %+v", ref)
	}
	if len(ref.Candidates) == 0 || ref.Candidates[0].ID != replacement.ID {
		t.Fatalf("candidates %+v, want the served restatement %s first", ref.Candidates, replacement.ID)
	}
	// the retired entry is not served, so it is not in the page
	if got := ids(res); slicesContains(got, old.ID) {
		t.Fatalf("a retired entry was recalled: %v", got)
	}
}

// A `references` relation to a served entry is not dangling; once the target is
// superseded the same edge is reported, with the superseding entry as its candidate.
func TestRecallReportsDanglingRelationAndItsReplacement(t *testing.T) {
	dir, ws := singleAgentDir(t), "wsRefsRel"
	old := propose(t, dir, ws, "author", "flag name", "the feature flag is called upload_v1")
	// a memory whose `references` edge points at the old entry
	cite := propose(t, dir, ws, "author", "flag use", "the uploader checks the flag before sending",
		func(r *ProposeContextRequest) {
			r.Relations = []MemoryRelation{{Kind: govstore.RelationReferences, Target: old.ID}}
		})
	if len(cite.ID) == 0 {
		t.Fatal("proposal failed")
	}
	// the target is served, so nothing dangles yet
	res := recallWith(t, dir, ws, RecallRequest{Query: "uploader", Limit: 10})
	for _, e := range entriesOf(res) {
		if e.ID == cite.ID && len(e.RefsStale) != 0 {
			t.Fatalf("a relation to served memory dangles: %+v", e.RefsStale)
		}
	}

	// replace the target: it becomes superseded, and the same edge now dangles
	newer, err := Remember(dir, ws, RememberRequest{Op: "supersede", ProposeContextRequest: ProposeContextRequest{
		Title: "flag name v2", Content: "the feature flag is called upload_v2", Permission: "readwrite",
		Supersedes: []string{old.ID}}}, ContextActor{ID: "author"})
	if err != nil {
		t.Fatal(err)
	}
	res = recallWith(t, dir, ws, RecallRequest{Query: "uploader", Limit: 10})
	var found *ContextEntry
	for _, e := range entriesOf(res) {
		if e.ID == cite.ID {
			found = &e
		}
	}
	if found == nil || len(found.RefsStale) != 1 {
		t.Fatalf("superseded target not reported: %+v", found)
	}
	ref := found.RefsStale[0]
	if ref.Kind != "relation" || ref.Reference != old.ID || ref.State != govstore.RankSuperseded {
		t.Fatalf("dangling relation %+v", ref)
	}
	if len(ref.Candidates) == 0 || ref.Candidates[0].ID != newer.ID || ref.Candidates[0].Similarity != 1 {
		t.Fatalf("candidates %+v, want the superseding entry %s first", ref.Candidates, newer.ID)
	}
}

// An incoming `references` edge (another memory pointing at this one) is not this
// memory's dangling reference; an unknown ctx_ token in prose is not guessed at.
func TestRefsStaleIgnoresIncomingEdgesAndUnknownIDs(t *testing.T) {
	dir, ws := singleAgentDir(t), "wsRefsDirection"
	target := propose(t, dir, ws, "author", "target", "the deploy target is staging")
	// points at target via relations on the OTHER side
	other := propose(t, dir, ws, "author", "other", "see the deploy note for the target",
		func(r *ProposeContextRequest) {
			r.Relations = []MemoryRelation{{Kind: govstore.RelationReferences, Target: target.ID}}
		})
	// a memory naming a ctx_ token nothing holds is not a reference
	typo := propose(t, dir, ws, "author", "typo note", "as in ctx_000000000000 the plan says so")
	if _, err := Remember(dir, ws, RememberRequest{Op: "retire", EntryID: target.ID, Reason: "gone"}, ContextActor{ID: "admin", Admin: true}); err != nil {
		t.Fatal(err)
	}
	res := recallWith(t, dir, ws, RecallRequest{Query: "deploy plan", Limit: 10})
	for _, e := range entriesOf(res) {
		switch e.ID {
		case other.ID:
			if len(e.RefsStale) != 0 {
				t.Fatalf("an incoming edge was reported on the source: %+v", e.RefsStale)
			}
		case typo.ID:
			if len(e.RefsStale) != 0 {
				t.Fatalf("an unknown ctx_ token was guessed at: %+v", e.RefsStale)
			}
		}
	}
}

// slicesContains is the test's own membership check, kept local so the test does not
// depend on a production helper's shape.
func slicesContains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// The reference pass is bounded: it reads the retired entries once and reports at most
// refsMaxPerEntry references per memory.
func TestRefsStaleIsBoundedPerEntry(t *testing.T) {
	dir, ws := singleAgentDir(t), "wsRefsBound"
	var retired []string
	for i := 0; i < refsMaxPerEntry+3; i++ {
		e := propose(t, dir, ws, "author", "old", fmt.Sprintf("retired note %d", i))
		retired = append(retired, e.ID)
	}
	content := "cites"
	for _, id := range retired {
		content += " " + id
	}
	cite := propose(t, dir, ws, "author", "cite all", content)
	for _, id := range retired {
		if _, err := Remember(dir, ws, RememberRequest{Op: "retire", EntryID: id, Reason: "old"}, ContextActor{ID: "admin", Admin: true}); err != nil {
			t.Fatal(err)
		}
	}
	res := recallWith(t, dir, ws, RecallRequest{Query: "cites", Limit: 1})
	got := entriesOf(res)
	if len(got) != 1 || got[0].ID != cite.ID {
		t.Fatalf("citation not returned: %v", ids(res))
	}
	if n := len(got[0].RefsStale); n != refsMaxPerEntry {
		t.Fatalf("refs_stale = %d, want the cap %d", n, refsMaxPerEntry)
	}
}

// refsByEntry is the unit under test besides recall: a reader given the entries returns
// the same dangling references, and an empty entry set reads nothing.
func TestRefsByEntryReadsNothingForNoEntries(t *testing.T) {
	dir, ws := singleAgentDir(t), "wsRefsEmpty"
	if out, err := recallRefs(context.Background(), dir, ws, "", ScopeRequest{}, nil); err != nil || out != nil {
		t.Fatalf("recallRefs with no entries = %v, %v", out, err)
	}
}

// A dangling reference's candidates are only entries the caller may read: a private
// restatement by another principal is not offered, even when it is the exact text.
func TestRefsCandidatesRespectTheReaderScope(t *testing.T) {
	dir, ws := singleAgentDir(t), "wsRefsScope"
	old := propose(t, dir, ws, "author", "note", "the cache is keyed by path and never expires")
	cite := propose(t, dir, ws, "reader", "cite", "per "+old.ID+" the cache never expires")
	// a private restatement by another principal would be the obvious candidate
	if _, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "private note", Content: "the cache is keyed by path and never expires", Permission: "readwrite",
		Visibility: ScopePrivate}}, ContextActor{ID: "other"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Remember(dir, ws, RememberRequest{Op: "retire", EntryID: old.ID, Reason: "x"}, ContextActor{ID: "admin", Admin: true}); err != nil {
		t.Fatal(err)
	}
	res, err := RecallWith(context.Background(), dir, ws, RecallRequest{Query: "cite", Limit: 10, Caller: "reader"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entriesOf(res) {
		if e.ID != cite.ID {
			continue
		}
		if len(e.RefsStale) != 1 {
			t.Fatalf("reference = %+v", e.RefsStale)
		}
		for _, c := range e.RefsStale[0].Candidates {
			if c.Title == "private note" {
				t.Fatalf("another principal's private memory was offered as a candidate: %+v", c)
			}
		}
	}
}
