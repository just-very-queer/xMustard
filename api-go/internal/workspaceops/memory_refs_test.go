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

// An incoming `references` edge (a memory that this one points AT, so the edge is theirs,
// not this memory's) is not this memory's dangling reference; an unknown ctx_ token in
// prose is not guessed at. The setup makes the incoming edge real: the retired entry
// holds the relation, pointing at `other`, so an implementation that reported by the
// edge's target would wrongly flag `other`. Both entries the test judges must be ON the
// page, or the assertion proves nothing.
func TestRefsStaleIgnoresIncomingEdgesAndUnknownIDs(t *testing.T) {
	dir, ws := singleAgentDir(t), "wsRefsDirection"
	other := propose(t, dir, ws, "author", "other", "the deploy note for the target plan")
	// the retired entry is the SOURCE of a references edge to `other`: `other` holds an
	// incoming edge, not an outgoing one
	target := propose(t, dir, ws, "author", "target", "the deploy plan names the target",
		func(r *ProposeContextRequest) {
			r.Relations = []MemoryRelation{{Kind: govstore.RelationReferences, Target: other.ID}}
		})
	// a memory naming a ctx_ token nothing holds is not a reference
	typo := propose(t, dir, ws, "author", "typo note", "the deploy plan says ctx_000000000000 holds it")
	if _, err := Remember(dir, ws, RememberRequest{Op: "retire", EntryID: target.ID, Reason: "gone"}, ContextActor{ID: "admin", Admin: true}); err != nil {
		t.Fatal(err)
	}
	res := recallWith(t, dir, ws, RecallRequest{Query: "deploy plan", Limit: 10})
	got := entriesOf(res)
	byID := map[string]ContextEntry{}
	for _, e := range got {
		byID[e.ID] = e
	}
	// the retired target is not served; the two entries we judge must be on the page
	if slicesContains(ids(res), target.ID) {
		t.Fatalf("the retired target was recalled: %v", ids(res))
	}
	incoming, ok := byID[other.ID]
	if !ok {
		t.Fatalf("%s was not on the page, so its incoming edge was never judged: %v", other.ID, ids(res))
	}
	if len(incoming.RefsStale) != 0 {
		t.Fatalf("an incoming edge was reported on its target: %+v", incoming.RefsStale)
	}
	typoEntry, ok := byID[typo.ID]
	if !ok {
		t.Fatalf("%s was not on the page, so its unknown id was never judged: %v", typo.ID, ids(res))
	}
	if len(typoEntry.RefsStale) != 0 {
		t.Fatalf("an unknown ctx_ token was guessed at: %+v", typoEntry.RefsStale)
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

// The reference pass reads only the ids the page references, so a long retired history it
// never cites costs nothing: a cite of a recently retired id reports that one reference,
// and a cite of only served memory reports none — no target cap silently drops the older
// reference, because the pass never walks the history at all.
func TestRefsStaleReadsOnlyTheReferencedIDs(t *testing.T) {
	dir, ws := singleAgentDir(t), "wsRefsReferenced"
	var retired []string
	for i := 0; i < 500; i++ {
		e := propose(t, dir, ws, "author", "old", fmt.Sprintf("retired history note %d", i))
		retired = append(retired, e.ID)
	}
	for _, id := range retired {
		if _, err := Remember(dir, ws, RememberRequest{Op: "retire", EntryID: id, Reason: "old"}, ContextActor{ID: "admin", Admin: true}); err != nil {
			t.Fatal(err)
		}
	}
	// one cite names a retired id late in the history; another cites only served memory
	cite := propose(t, dir, ws, "author", "cite one", "as in "+retired[len(retired)-1]+" the note holds")
	clean := propose(t, dir, ws, "author", "clean cite", "no retired reference here at all")
	res := recallWith(t, dir, ws, RecallRequest{Query: "cite", Limit: 10})
	var foundRefresh, foundClean bool
	for _, e := range entriesOf(res) {
		switch e.ID {
		case cite.ID:
			foundRefresh = true
			if len(e.RefsStale) != 1 || e.RefsStale[0].Reference != retired[len(retired)-1] || e.RefsStale[0].Kind != "text" {
				t.Fatalf("the cited retired id was not reported: %+v", e.RefsStale)
			}
		case clean.ID:
			foundClean = true
			if len(e.RefsStale) != 0 {
				t.Fatalf("a memory citing only served memory reported refs: %+v", e.RefsStale)
			}
		}
	}
	if !foundRefresh || !foundClean {
		t.Fatalf("both citing memories must be on the page: %v", ids(res))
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
