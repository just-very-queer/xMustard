package workspaceops

import (
	"context"
	"slices"
	"strings"
	"time"

	"xmustard/api-go/internal/dedupe"
	"xmustard/api-go/internal/govstore"
)

// Memory reference integrity (PAR-RCL-09, WS-28). A memory sometimes points at another
// memory: with a typed `references` relation (remember's relations), or in prose by
// naming a retired entry's id. Either way the memory can outlive what it names. When the
// named entry is archived, retracted, purged, superseded or merged, the reference no
// longer holds, and recall reports it as `refs_stale`: the dangling reference, the state
// its target ended in, and a bounded set of candidate entries the caller may have meant.
//
// It is a read: recall computes it for the entries it is about to return, nothing is
// written and nothing is invalidated. A relation is the structured signal; a prose id is
// the fallback. Candidates come from the store's own duplicate postings (the exact key
// and the MinHash bands dedupe keeps per entry), so a candidate is an entry the retired
// one's text resembles, filtered to what the caller may read. A superseded or merged
// target offers its replacement first, because remapping the reference is then one
// choice.

// Bounds: the entries whose ids left served memory one pass reads, the dangling
// references reported per entry, the candidates per reference, and the candidate
// lookups one pass makes.
const (
	refsTargetScan    = 1000
	refsMaxPerEntry   = 8
	refsMaxCandidates = 5
	// refsMaxLookups bounds the duplicate lookups a pass makes, so a page of memories
	// all citing retired ids does not read the postings table per reference.
	refsMaxLookups = 100
	// refsPostingLimit bounds the candidates one lookup reads from the postings, before
	// the scope filter and the candidate cap narrow them.
	refsPostingLimit = 20
)

// StaleRef is one dangling reference a memory holds. Kind is `relation` (a typed edge) or
// `text` (an entry id named in the memory's prose). Reference is the target id. State is
// the rank state the target ended in (a lifecycle name when recall never ranks it, such
// as `purged`). Candidates are served entries the caller may have meant, most similar
// first.
type StaleRef struct {
	Kind       string         `json:"kind"`
	Reference  string         `json:"reference"`
	State      string         `json:"state"`
	Candidates []RefCandidate `json:"candidates,omitempty"`
}

// RefCandidate is a served entry a dangling reference may have meant. Similarity is the
// overlap of the two entries' dedupe postings (1 for an exact restatement, else the share
// of bands the two texts share).
type RefCandidate struct {
	ID         string  `json:"id"`
	Title      string  `json:"title,omitempty"`
	Similarity float64 `json:"similarity,omitempty"`
}

// retiredTarget is an entry whose id no longer resolves to served memory.
type retiredTarget struct {
	state string
	// replacement is the served entry it was superseded by or merged into, if any.
	replacement string
}

// refsIndex is what one recall pass reads to judge the references of the entries it
// returns: every id whose entry left served memory, keyed by id.
type refsIndex struct {
	retired map[string]retiredTarget
	// profiles are the retired targets profiled so far this pass, keyed by id.
	profiles map[string]dedupe.Profile
	// lookups is the candidate lookups still left this pass.
	lookups int
}

// readRefsIndex reads the head rows of the entries of the workspace that left served
// memory, keyed by id. A served or pending entry is not retired, so a reference to it is
// not dangling.
//
// The index is built from the non-served lifecycles the store can filter on, in bounded
// pages, so a recall never walks the workspace's history: served rows are the bulk of a
// large store and none of them can be a dangling target. An expired-but-active entry is
// not a dangling target either: it still exists and still serves its text under
// show_expired, so a reference to it resolves. No content is read here: only the targets
// a memory actually references are profiled, in attachCandidates.
func readRefsIndex(ctx context.Context, r govstore.Reader, workspaceID string) (refsIndex, error) {
	ix := refsIndex{retired: map[string]retiredTarget{}, profiles: map[string]dedupe.Profile{}, lookups: refsMaxLookups}
	now := time.Now()
	var retiredIDs []string
	// read one lifecycle in bounded pages, keeping the retired entries it names, until
	// the page ends or the pass's target budget (shared across lifecycles) is spent
	read := func(f govstore.EntryFilter) error {
		for len(retiredIDs) < refsTargetScan {
			f.Limit = min(refsTargetScan, refsTargetScan-len(retiredIDs))
			page, err := r.ListEntries(ctx, f)
			if err != nil {
				return err
			}
			for _, e := range page {
				// a superseded or merged entry is retired even though it may still be
				// promoted; archived, retracted and purged are their own lifecycles
				ix.retired[e.ID] = retiredTarget{state: fallbackString(e.RankState(now), e.Lifecycle),
					replacement: replacementOf(e)}
				retiredIDs = append(retiredIDs, e.ID)
			}
			if len(page) < f.Limit {
				return nil
			}
			f.AfterCursor = page[len(page)-1].Cursor
		}
		return nil
	}
	for _, lc := range refsRetiredLifecycles {
		if err := read(govstore.EntryFilter{WorkspaceID: workspaceID, Lifecycles: []string{lc}}); err != nil {
			return refsIndex{}, err
		}
	}
	return ix, nil
}

// refsRetiredLifecycles are the lifecycles whose entries can be a dangling reference's
// target: replaced, withdrawn or put away. Purged entries are read here too (their text
// is gone, but their id still names them); a rejected proposal is not recalled text and
// is not reported.
var refsRetiredLifecycles = []string{govstore.LifecycleSuperseded, govstore.LifecycleRetracted,
	govstore.LifecycleArchived, govstore.LifecycleMerged, govstore.LifecyclePurged}

// replacementOf is the entry e was superseded by or merged into, for a dangling
// reference to offer as its first candidate.
func replacementOf(e govstore.Entry) string {
	if e.SupersededBy != "" {
		return e.SupersededBy
	}
	return e.MergedInto
}

// danglingRefs is the dangling references one memory holds: its outgoing `references`
// relations whose target left served memory, and the entry ids its prose names that now
// name a retired entry. An unknown `ctx_` token is a typo or an external id, never a
// guess, so only an id the index knows left served memory is reported.
func (ix *refsIndex) danglingRefs(content string, relations []govstore.Relation, entryID string) []StaleRef {
	var out []StaleRef
	seen := map[string]bool{}
	for _, rel := range relations {
		if rel.FromID != entryID || rel.Kind != govstore.RelationReferences {
			continue // an incoming edge, or another edge kind, is not this memory's reference
		}
		target, ok := ix.retired[rel.ToID]
		if !ok || seen[rel.ToID] {
			continue
		}
		seen[rel.ToID] = true
		out = append(out, StaleRef{Kind: "relation", Reference: rel.ToID, State: target.state})
	}
	for _, id := range namedIDs(content) {
		target, ok := ix.retired[id]
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, StaleRef{Kind: "text", Reference: id, State: target.state})
	}
	slices.SortStableFunc(out, func(a, b StaleRef) int { return strings.Compare(a.Reference, b.Reference) })
	if len(out) > refsMaxPerEntry {
		out = out[:refsMaxPerEntry]
	}
	return out
}

// namedIDs reads the entry ids a memory's prose names, in first-seen order, dropping the
// punctuation a sentence leaves on them.
func namedIDs(content string) []string {
	var out []string
	for _, field := range strings.Fields(content) {
		field = strings.Trim(field, ".,;:()[]{}\"'`<>")
		if !strings.HasPrefix(field, "ctx_") || len(field) > 64 || strings.ContainsRune(field, 0) {
			continue
		}
		if !slices.Contains(out, field) {
			out = append(out, field)
		}
	}
	return out
}

// attachCandidates fills each dangling reference's candidates: its target's replacement
// first when that entry is served and readable, then the served entries sharing the
// target's duplicate postings, most similar first. It returns the references that carry
// candidates, indexed by reference id, so a reference cited by two memories is looked up
// once. Every lookup is bounded by refsMaxLookups for the pass; a reference past it is
// reported without candidates rather than read.
func (ix *refsIndex) attachCandidates(ctx context.Context, r govstore.Reader, workspaceID, reader string,
	keys ScopeRequest, refs map[string][]StaleRef) (map[string][]RefCandidate, error) {
	// distinct targets that still have a lookup budget
	var targets []string
	for _, list := range refs {
		for _, ref := range list {
			if !slices.Contains(targets, ref.Reference) {
				targets = append(targets, ref.Reference)
			}
		}
	}
	slices.Sort(targets)
	out := map[string][]RefCandidate{}
	now := time.Now()
	for _, id := range targets {
		if ix.lookups <= 0 {
			continue
		}
		target, ok := ix.retired[id]
		if !ok {
			continue
		}
		ix.lookups--
		var cands []RefCandidate
		seen := map[string]bool{}
		add := func(e govstore.Entry, sim float64) {
			if len(cands) >= refsMaxCandidates || seen[e.ID] || e.ID == id || !ScopesVisible(e.Scope, e.ScopeKey, e.Source, reader, keys) ||
				!e.Served(now) {
				return
			}
			seen[e.ID] = true
			cands = append(cands, RefCandidate{ID: e.ID, Title: e.Title, Similarity: round3(sim)})
		}
		if target.replacement != "" {
			if e, err := r.GetEntry(ctx, target.replacement); err == nil {
				add(e, 1)
			}
		}
		// profile the target now, only because a memory actually references it: a
		// recall that cites no retired memory shingles none of the history
		profile := ix.profileOf(ctx, r, id)
		if len(cands) < refsMaxCandidates && profile.Exact != "" {
			hits, err := r.DedupeCandidates(ctx, govstore.DedupeQuery{WorkspaceID: workspaceID,
				Keys: dedupe.KeysOf(workspaceID, profile), Limit: refsPostingLimit})
			if err != nil {
				return nil, err
			}
			for _, h := range hits {
				if len(cands) >= refsMaxCandidates {
					break
				}
				e, err := r.GetEntry(ctx, h.EntryID)
				if err != nil {
					continue
				}
				add(e, postingSimilarity(h, profile))
			}
		}
		if len(cands) > 0 {
			out[id] = cands
		}
	}
	return out, nil
}

// profileOf reads one retired target's served content for the candidate lookup, caching
// it on the pass so a reference cited by two memories shingles it once. Content a
// retention rule dropped leaves an empty profile, so no postings are read for it.
func (ix *refsIndex) profileOf(ctx context.Context, r govstore.Reader, id string) dedupe.Profile {
	if p, ok := ix.profiles[id]; ok {
		return p
	}
	var p dedupe.Profile
	if contents, err := r.EntryContents(ctx, []string{id}); err == nil {
		if c, ok := contents[id]; ok && c.Withheld == "" {
			p = dedupe.NewProfile(c.Content)
		}
	}
	ix.profiles[id] = p
	return p
}

// postingSimilarity turns one duplicate-posting hit into a similarity: an exact key is 1,
// otherwise the share of the profile's bands the hit shares, so the ranking is by how much
// of the text the two entries have in common.
func postingSimilarity(h govstore.DedupeHit, profile dedupe.Profile) float64 {
	if h.Exact {
		return 1
	}
	bands := len(dedupe.KeysOf("", profile).Bands)
	if bands == 0 {
		return 0
	}
	return float64(h.Bands) / float64(bands)
}

// refsByEntry computes the dangling references of the entries a recall is about to return,
// in one pass. It returns the references per entry and keeps the candidates on them; an
// empty map means no entry holds a dangling reference.
func refsByEntry(ctx context.Context, r govstore.Reader, workspaceID, reader string, keys ScopeRequest,
	entries []ContextEntry) (map[string][]StaleRef, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	ix, err := readRefsIndex(ctx, r, workspaceID)
	if err != nil {
		return nil, err
	}
	if len(ix.retired) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.ID)
	}
	relations, err := r.RelationsFor(ctx, ids)
	if err != nil {
		return nil, err
	}
	byEntry := map[string][]govstore.Relation{}
	for _, rel := range relations {
		byEntry[rel.FromID] = append(byEntry[rel.FromID], rel)
	}
	out := map[string][]StaleRef{}
	for _, e := range entries {
		if refs := ix.danglingRefs(e.Content, byEntry[e.ID], e.ID); len(refs) > 0 {
			out[e.ID] = refs
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	cands, err := ix.attachCandidates(ctx, r, workspaceID, reader, keys, out)
	if err != nil {
		return nil, err
	}
	for id, refs := range out {
		for i := range refs {
			if c := cands[refs[i].Reference]; len(c) > 0 {
				refs[i].Candidates = c
			}
		}
		out[id] = refs
	}
	return out, nil
}

// recallRefs runs refsByEntry over its own store snapshot for the picked entries, so
// finishRecall's render, budget and page arithmetic is unchanged; refsByEntry is the unit
// the tests drive directly, with a reader they already hold.
func recallRefs(ctx context.Context, dataDir, workspaceID, caller string, keys ScopeRequest,
	entries []ContextEntry) (map[string][]StaleRef, error) {
	var out map[string][]StaleRef
	err := memoryView(ctx, dataDir, workspaceID, func(r govstore.Reader) error {
		var err error
		out, err = refsByEntry(ctx, r, workspaceID, caller, keys, entries)
		return err
	})
	return out, err
}
