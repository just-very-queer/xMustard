package workspaceops

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"xmustard/api-go/internal/govstore"
	"xmustard/api-go/internal/injection"
)

// Recall disclosure and budgets (PAR-RCL-04/05/06): a page of the ranked candidates,
// minus what this session was already shown, rendered in full, compact or names-only
// form, and fitted to max_chars with what was cut reported.

// recallPage is the ranked, drift-checked candidate window of one recall (positions
// span.lo to span.hi of the ranking) and the page of it the request asked for.
type recallPage struct {
	candidates   []scoredEntry
	span         recallSpan
	cursor       recallCursor
	limit, total int
	// target is the workspace the recall is served for (WS-30e); a candidate whose rank
	// entry came from another workspace is a foreign shared entry and is labelled with
	// its source and standing.
	target string
	// claims are the candidates' structured claims, for the T1 conflict tier.
	claims map[string][]govstore.Claim
	// dropped are the ids the ranking's relevance gate removed before this page (up to
	// recallEventMaxIDs of them, the ones closest to the gate), and droppedN counts them
	// all.
	dropped  []string
	droppedN int
}

// RecallLine is the compact render of an entry: one line of its text; fetch the full
// entry with recall(entry_id).
type RecallLine struct {
	ID             string        `json:"id"`
	Title          string        `json:"title"`
	Trust          string        `json:"trust"`
	State          string        `json:"state"`
	Stale          bool          `json:"stale,omitempty"`
	Paths          []string      `json:"paths,omitempty"`
	VotesNeeded    *int          `json:"votes_needed,omitempty"`
	Quarantine     string        `json:"quarantine,omitempty"`
	InjectionFlags []string      `json:"injection_flags,omitempty"`
	RefsStale      []StaleRef    `json:"refs_stale,omitempty"`
	Text           string        `json:"text"`
	ScoreDetails   *ScoreDetails `json:"score_details,omitempty"`
	// SourceWorkspace and Applicability label a foreign shared entry (WS-30e) in this
	// render too: a compact line of a borrowed memory must be distinguishable from a
	// local one, or a caller could not tell where it came from. A local entry carries
	// neither.
	SourceWorkspace string `json:"source_workspace,omitempty"`
	Applicability   string `json:"applicability,omitempty"`
}

// RecallName is the names_only render: enough to choose what to fetch.
type RecallName struct {
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	Topic          string   `json:"topic,omitempty"`
	State          string   `json:"state"`
	Stale          bool     `json:"stale,omitempty"`
	Paths          []string `json:"paths,omitempty"`
	Quarantine     string   `json:"quarantine,omitempty"`
	InjectionFlags []string `json:"injection_flags,omitempty"`
	// SourceWorkspace and Applicability label a foreign shared entry (WS-30e) here too,
	// so a names-only page keeps the same distinction the full render makes.
	SourceWorkspace string `json:"source_workspace,omitempty"`
	Applicability   string `json:"applicability,omitempty"`
}

// compactTextChars bounds a compact line's text.
const compactTextChars = 160

// recallRender renders the returned entries. cut says the budget may shorten the last
// entry's content instead of dropping it; delivers says the render shows the whole
// content, so the entries count as shown to the session (a compact line or a name does
// not: a later full recall still returns the entry).
type recallRender struct {
	list     func([]ContextEntry) any
	cut      bool
	delivers bool
}

var recallRenders = map[string]recallRender{
	"full":    {list: func(es []ContextEntry) any { return es }, cut: true, delivers: true},
	"compact": {list: func(es []ContextEntry) any { return mapRows(es, compactRow) }},
	"names":   {list: func(es []ContextEntry) any { return mapRows(es, nameRow) }},
}

// size is what one entry adds to the rendered list, its separator aside.
func (r recallRender) size(e ContextEntry) int {
	b, _ := json.Marshal(r.list([]ContextEntry{e}))
	return len(b) - len("[]")
}

// recallRenderArgs are the render values a caller may pass; names comes from names_only.
var recallRenderArgs = []string{"", "full", "compact"}

func (r RecallRequest) renderName() string {
	if r.NamesOnly {
		return "names"
	}
	return fallbackString(r.Render, "full")
}

func mapRows[T any](es []ContextEntry, f func(ContextEntry) T) []T {
	out := make([]T, len(es))
	for i, e := range es {
		out[i] = f(e)
	}
	return out
}

func compactRow(e ContextEntry) RecallLine {
	return RecallLine{ID: e.ID, Title: e.Title, Trust: e.Trust, State: e.State, Stale: e.Stale, Paths: e.Paths,
		VotesNeeded: e.VotesNeeded, Quarantine: e.Quarantine, InjectionFlags: e.InjectionFlags,
		RefsStale: e.RefsStale, Text: oneLine(e.Content, compactTextChars), ScoreDetails: e.ScoreDetails,
		SourceWorkspace: e.SourceWorkspace, Applicability: e.Applicability}
}

func nameRow(e ContextEntry) RecallName {
	return RecallName{ID: e.ID, Title: e.Title, Topic: e.Topic, State: e.State, Stale: e.Stale, Paths: e.Paths,
		Quarantine: e.Quarantine, InjectionFlags: e.InjectionFlags,
		SourceWorkspace: e.SourceWorkspace, Applicability: e.Applicability}
}

// oneLine folds text onto one line of at most n bytes, cut on a rune boundary.
func oneLine(text string, n int) string {
	s := strings.Join(strings.Fields(text), " ")
	if len(s) <= n {
		return s
	}
	return cutRunes(s, n-len("…")) + "…"
}

func cutRunes(s string, n int) string {
	n = max(min(n, len(s)), 0)
	for n > 0 && n < len(s) && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// label fills the recall-only fields of a returned entry, and the instruction patterns
// its text matches (WS-56).
func (c scoredEntry) label(explain bool) ContextEntry {
	e := c.entry
	e.InjectionFlags = injection.Scan(e.Title, e.Description, e.Content).Flags
	e.State, e.Trust = c.rank.State, trustLabel(c.rank)
	if c.rank.State == govstore.RankPending {
		need := max(c.rank.RequiredVerifications-c.rank.PeerApprovals, 0)
		e.VotesNeeded = &need
	}
	if explain {
		d := c.details
		e.ScoreDetails = &d
	}
	return e
}

// finishRecall pages the candidates, suppresses what the session was shown, renders
// and budgets the page, and completes the result. It returns the result and the
// recall's observability event (WS-N24): what was delivered and what was suppressed,
// with reasons, counted after the final selection and budget.
func finishRecall(ctx context.Context, dataDir, workspaceID string, req RecallRequest, res map[string]any, page recallPage) (map[string]any, RecallLedger) {
	seenKey, session := recallSeenKey(workspaceID, req.Caller, req.SessionID)
	var shown map[string]seenPrint
	if session {
		shown = recallSeen.shown(seenKey, page.candidates[page.span.offset-page.span.lo:page.span.end-page.span.lo])
	}
	ev := RecallLedger{Considered: page.span.end - page.span.offset, Counts: map[string]int{}}
	// The ranking's relevance gate ran before this page, and it drops the same entries on
	// every page of one cursor, so only the FIRST page of a ranking reports them: a later
	// page that repeated them would count one suppression once per page. The ids are the
	// capped prefix; the count is complete.
	if req.Cursor == "" {
		for _, id := range page.dropped {
			ev.note(id, RecallSuppressedRelevance)
		}
		ev.Counts[RecallSuppressedRelevance] += page.droppedN - len(page.dropped)
	}
	var picked []ContextEntry
	var at []int                     // ranking position of each picked entry
	prints := map[string]seenPrint{} // seen-print of each picked entry
	alreadyShown, next := 0, page.span.offset
	for pos := page.span.offset; pos < page.span.end && len(picked) < page.limit; pos++ {
		next = pos + 1
		c := page.candidates[pos-page.span.lo]
		if c.withheld {
			ev.note(c.rank.ID, RecallSuppressedStale)
			continue
		}
		if fp, ok := shown[c.rank.ID]; ok && fp == c.seenPrint() {
			alreadyShown++
			ev.note(c.rank.ID, RecallSuppressedAlreadyShown)
			continue
		}
		// a foreign shared entry (WS-30e) is labelled with the store it came from and its
		// standing here, so a caller can tell a borrowed memory from a local one; a memory
		// from the queried workspace's own store carries neither
		e := c.label(req.Explain)
		if src := strings.TrimSpace(c.rank.Workspace); src != "" && src != page.target {
			e.SourceWorkspace, e.Applicability = src, c.rank.Applicability
		}
		picked, at = append(picked, e), append(at, pos)
		prints[c.rank.ID] = c.seenPrint()
	}
	// recall names the memory a returned entry references that is retired, replaced or
	// gone, with candidate entries it may have meant (PAR-RCL-09). The read fails open: a
	// memory still returns when the pass cannot run, so a broken reference index never
	// hides served memory; the result says so under refs_stale_unavailable. The pass
	// keeps to the queried workspace's store: a foreign shared entry is not resolved
	// against its source store (refsByEntry).
	if refs, err := recallRefs(ctx, dataDir, workspaceID, req.Caller, scopeRequestOf(req), picked); err != nil {
		res["refs_stale_unavailable"] = err.Error()
	} else {
		for i := range picked {
			if len(refs[picked[i].ID]) > 0 {
				picked[i].RefsStale = refs[picked[i].ID]
			}
		}
	}
	pairs := pairConflicts(picked, page.claims) // T1 and T2, once; each build keeps those it returns
	render := recallRenders[req.renderName()]
	res["render"] = req.renderName()
	res["already_shown"] = alreadyShown
	res["data_notice"] = injection.DataNotice // memory is data, not instructions (WS-56)
	// build renders the first n picked entries as kept, and returns the result's size.
	build := func(kept []ContextEntry, n int) int {
		resume := next
		if n < len(picked) {
			resume = at[n]
		}
		res["entries"] = render.list(kept)
		res["returned"] = len(kept)
		res["verification_modes"] = countVerificationModes(kept) // per-mode counts of the returned entries
		res["stale_count"] = countStale(kept)
		res["conflicts"] = keptConflicts(pairs, kept)
		res["omitted"] = max(page.total-resume, 0)
		delete(res, "next_cursor")
		if resume < page.total {
			res["next_cursor"] = req.encodeCursor(workspaceID, recallCursor{offset: resume, block: page.cursor.block})
		}
		b, _ := json.Marshal(res)
		return len(b)
	}
	kept := picked
	if req.MaxChars > 0 {
		var truncated int
		kept, truncated = fitRecallBudget(picked, render.size, render.cut, req.MaxChars-budgetReportReserve, build)
		res["output_budget"] = map[string]any{
			"max_chars": req.MaxChars, "returned": len(kept), "dropped": len(picked) - len(kept), "truncated": truncated,
		}
		// what the budget left out is the budget reason; the last one may be returned
		// content_truncated (it is in kept), which is a delivery, not a suppression.
		for _, e := range picked[len(kept):] {
			ev.note(e.ID, RecallSuppressedBudget)
		}
	} else {
		build(kept, len(picked))
	}
	for _, e := range kept {
		ev.deliver(e.ID)
	}
	ev.Returned = len(kept)
	if render.delivers && session {
		delivered := map[string]seenPrint{}
		for _, e := range kept {
			if !e.ContentTruncated {
				delivered[e.ID] = prints[e.ID]
			}
		}
		recallSeen.mark(seenKey, delivered)
	}
	return res, ev
}

// budgetReportReserve is kept free for the output_budget member, so the final result
// fits max_chars.
const budgetReportReserve = 128

// fitRecallBudget keeps the longest prefix of entries whose result fits limit, and
// appends the first entry that does not fit with its content cut when the render
// allows it. It returns the kept entries and how many were cut (0 or 1); the result is
// left built for them.
//
// Every kept entry adds at least its own size, so the prefix whose sizes alone pass
// limit bounds the search. Short of the whole page the result grows with each entry
// (only the whole page can drop next_cursor, so it is tried first), so the longest
// fitting prefix is a binary search: each entry is sized once, then O(log n) builds of
// at most limit bytes of entries.
func fitRecallBudget(entries []ContextEntry, size func(ContextEntry) int, cut bool, limit int, build func([]ContextEntry, int) int) ([]ContextEntry, int) {
	bound, sum := 0, 0
	for bound < len(entries) {
		if sum += size(entries[bound]); sum > limit {
			break
		}
		bound++
	}
	fits := func(n int) bool { return build(entries[:n:n], n) <= limit }
	if bound == len(entries) && fits(bound) {
		return entries, 0
	}
	bound = min(bound, len(entries)-1)
	n := max(sort.Search(bound+1, func(k int) bool { return !fits(k) })-1, 0)
	kept := entries[:n:n]
	if n < len(entries) && cut {
		if withCut, ok := cutToFit(kept, entries[n], n, limit, build); ok {
			return withCut, 1
		}
	}
	build(kept, n)
	return kept, 0
}

// minCutChars is the least content worth returning cut rather than dropping.
const minCutChars = 200

// cutToFit appends e with its content cut to the room left, if at least minCutChars of
// it fit; the entry is flagged content_truncated and the cursor resumes at it.
func cutToFit(kept []ContextEntry, e ContextEntry, n, limit int, build func([]ContextEntry, int) int) ([]ContextEntry, bool) {
	shell := e
	shell.Content, shell.ContentTruncated = "…", true
	room := limit - build(append(slices.Clone(kept), shell), n)
	for keep := room; keep >= minCutChars; keep -= 64 {
		c := shell
		c.Content = cutRunes(e.Content, keep) + "…"
		withCut := append(slices.Clone(kept), c)
		if build(withCut, n) <= limit {
			return withCut, true
		}
	}
	return nil, false
}

func countStale(es []ContextEntry) int {
	n := 0
	for _, e := range es {
		if e.Stale {
			n++
		}
	}
	return n
}

// A recall cursor (recallCursors) continues a ranking at an offset. It is signed over
// the offset, the block size, the workspace and every argument that orders or filters
// the ranking, the caller included.
type recallCursor struct {
	offset int
	// block is the stale-penalty block size the first page fixed (0 before it).
	block int
}

// rankingKey names the ranking a cursor pages: the workspace and every argument that
// orders or filters it, the caller included. The page size, render, budget and
// session may change between pages.
func (r RecallRequest) rankingKey(workspaceID string) []byte {
	r.Cursor, r.Limit, r.NamesOnly, r.Render, r.MaxChars, r.SessionID, r.Explain = "", 0, false, "", 0, "", false
	b, _ := json.Marshal(struct {
		Workspace string
		Request   RecallRequest
	}{workspaceID, r})
	return b
}

func (r RecallRequest) encodeCursor(workspaceID string, c recallCursor) string {
	return recallCursors.encode(r.rankingKey(workspaceID), c.offset, c.block)
}

// decodeCursor returns where the request's cursor continues; no cursor starts at 0. A
// cursor that is malformed, edited, or from another workspace, query or caller is
// rejected.
func (r RecallRequest) decodeCursor(workspaceID string) (recallCursor, error) {
	if r.Cursor == "" {
		return recallCursor{}, nil
	}
	nums, ok := recallCursors.decode(r.Cursor, r.rankingKey(workspaceID))
	if !ok || nums[0] < 0 || nums[1] < 1 {
		return recallCursor{}, fmt.Errorf("cursor is not a next_cursor of this query: %w", ErrInvalidInput)
	}
	return recallCursor{offset: nums[0], block: nums[1]}, nil
}
