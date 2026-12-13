package workspaceops

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/govstore"
)

// WS-N24: one bounded, metadata-only ledger row per recall, after the final selection
// and budget, naming the delivered ids and the suppressed ids with an enumerated
// reason. These tests answer "which ids did that recall deliver or suppress" from the
// ledger alone (never by replaying the prompt), assert every reason is one of the
// closed set, and assert the row holds no content, no query and no secret.

// recallRows reads one session's LedgerRecall rows, oldest first.
func recallRows(t testing.TB, dir, key string) []govstore.SessionEvent {
	t.Helper()
	rows := ledgerRows(t, dir, key)
	out := make([]govstore.SessionEvent, 0, len(rows))
	for _, r := range rows {
		if r.Kind == LedgerRecall {
			out = append(out, r)
		}
	}
	return out
}

// oneRecallRow is the single LedgerRecall row a key wrote, decoded.
func oneRecallRow(t testing.TB, dir, key string) (*RecallLedger, govstore.SessionEvent) {
	t.Helper()
	flushLedger(t, dir)
	rows := recallRows(t, dir, key)
	if len(rows) != 1 {
		t.Fatalf("want exactly one recall row for %s, got %d", key, len(rows))
	}
	if ev := LedgerRecallOf(rows[0]); ev != nil {
		return ev, rows[0]
	}
	t.Fatalf("the recall row keeps no event: %s", rows[0].Data)
	return nil, rows[0]
}

// reasonsOf is the set of reasons an event used.
func reasonsOf(ev *RecallLedger) map[string]bool {
	out := map[string]bool{}
	for _, s := range ev.Suppressed {
		out[s.Reason] = true
	}
	return out
}

// ledgerSessionFor is the transport session a recall is bound to in a test.
func ledgerSessionFor(root, principal string) LedgerSession {
	return LedgerSession{WorkspaceID: ledgerWS, Root: root, Client: recallLedgerClient, Session: "mcp-" + principal, Principal: principal}
}

// RecallLedgerSession keys the row by BOTH the principal and the transport session, so
// a caller-supplied transport id can never name another principal's session row, and a
// transport with no session records nothing.
func TestRecallLedgerSessionBindings(t *testing.T) {
	if _, ok := RecallLedgerSession("", "alice"); ok {
		t.Fatal("no transport session must record nothing")
	}
	a, ok := RecallLedgerSession("mcp-1", "alice")
	if !ok || a.Principal != "alice" || a.key() == "mcp:mcp-1" {
		t.Fatalf("binding %+v", a)
	}
	b, _ := RecallLedgerSession("mcp-1", "bob")
	if a.key() == b.key() {
		t.Fatalf("two principals share a session row %q", a.key())
	}
}

// The delivered ids are exactly the entries the result returned, the already-seen ids
// are suppressed with their reason, and the row answers both without the prompt.
func TestRecallEventNamesDeliveredAndAlreadyShownIDs(t *testing.T) {
	dir, root := newLedgerFixture(t, false)
	ws := ledgerWS
	a := propose(t, dir, ws, "agent-a", "a", "the api listens on 8042")
	b := propose(t, dir, ws, "agent-a", "b", "the api logs to stderr")
	sess := ledgerSessionFor(root, "agent-a")

	first := recallWith(t, dir, ws, RecallRequest{Query: "api", SessionID: "s1", Caller: "agent-a", Ledger: sess})
	if len(ids(first)) != 2 {
		t.Fatalf("first recall: %v", ids(first))
	}
	flushLedger(t, dir)
	rows := recallRows(t, dir, "recall:mcp-agent-a")
	if len(rows) != 1 {
		t.Fatalf("want one recall row, got %d", len(rows))
	}
	ev := LedgerRecallOf(rows[0])
	if len(ev.Delivered) != 2 || ev.Returned != 2 {
		t.Fatalf("delivered = %v returned %d", ev.Delivered, ev.Returned)
	}
	if got := ev.Suppressed; len(got) != 0 {
		t.Fatalf("first recall suppressed %v", got)
	}
	// a second recall in the SAME seen-set session suppresses both as already shown
	second := recallWith(t, dir, ws, RecallRequest{Query: "api", SessionID: "s1", Caller: "agent-a", Ledger: sess})
	if len(ids(second)) != 0 {
		t.Fatalf("second recall returned %v", ids(second))
	}
	flushLedger(t, dir)
	rows = recallRows(t, dir, "recall:mcp-agent-a")
	if len(rows) != 2 {
		t.Fatalf("want two recall rows, got %d", len(rows))
	}
	ev2 := LedgerRecallOf(rows[1])
	if ev2 == nil {
		t.Fatal("the second row keeps no event")
	}
	if ev2.Counts[RecallSuppressedAlreadyShown] != 2 || len(ev2.Delivered) != 0 {
		t.Fatalf("second recall: counts %v delivered %v", ev2.Counts, ev2.Delivered)
	}
	for _, s := range ev2.Suppressed {
		if s.Reason != RecallSuppressedAlreadyShown || (s.ID != a.ID && s.ID != b.ID) {
			t.Fatalf("suppression %+v", s)
		}
	}
}

// The relevance gate is the second reason: an explicit query that does not match an
// entry drops it before selection and the row names it.
func TestRecallEventNamesRelevanceSuppressedIDs(t *testing.T) {
	dir, root := newLedgerFixture(t, false)
	ws := ledgerWS
	_ = propose(t, dir, ws, "agent-a", "unrelated", "the deployment runs nightly")
	hit := propose(t, dir, ws, "agent-a", "hit", "the api listens on 8042")
	// an explicit query gates relevance: "nightly" names nothing in the unrelated entry's
	// text, so it scores below the gate and is dropped before selection.
	recallWith(t, dir, ws, RecallRequest{Query: "listen", Caller: "agent-a", Ledger: ledgerSessionFor(root, "agent-a")})
	ev, _ := oneRecallRow(t, dir, "recall:mcp-agent-a")
	if ev.Counts[RecallSuppressedRelevance] != 1 {
		t.Fatalf("relevance count %v", ev.Counts)
	}
	var got []string
	for _, s := range ev.Suppressed {
		if s.Reason == RecallSuppressedRelevance {
			got = append(got, s.ID)
		}
	}
	if len(got) != 1 || got[0] == hit.ID {
		t.Fatalf("relevance-suppressed %v (hit %s)", got, hit.ID)
	}
}

// The budget is the third reason: an entry that the max_chars budget leaves out of the
// result is named with `budget`, and only what was actually returned is `delivered`.
func TestRecallEventNamesBudgetSuppressedIDs(t *testing.T) {
	dir, root := newLedgerFixture(t, false)
	ws := ledgerWS
	var bodies []string
	for i := 0; i < 6; i++ {
		bodies = append(bodies, fmt.Sprintf("the deploy step %d repeats %s", i, strings.Repeat("detail ", 20)))
	}
	for i, body := range bodies {
		propose(t, dir, ws, "agent-a", fmt.Sprintf("step %d", i), body)
	}
	res := recallWith(t, dir, ws, RecallRequest{Limit: 6, MaxChars: RecallMinMaxChars, Caller: "agent-a",
		Ledger: ledgerSessionFor(root, "agent-a")})
	returned := len(res["entries"].([]ContextEntry))
	ev, _ := oneRecallRow(t, dir, "recall:mcp-agent-a")
	if returned >= 6 {
		t.Fatalf("the budget kept every entry (%d); the fixture cannot prove a budget suppression", returned)
	}
	if ev.Returned != returned || len(ev.Delivered) != returned {
		t.Fatalf("delivered %d, returned %d, result %d", len(ev.Delivered), ev.Returned, returned)
	}
	if ev.Counts[RecallSuppressedBudget] != 6-returned {
		t.Fatalf("budget count %d, returned %d", ev.Counts[RecallSuppressedBudget], returned)
	}
	if len(ev.Suppressed) != ev.Counts[RecallSuppressedBudget] {
		t.Fatalf("suppressed list %d vs count %d", len(ev.Suppressed), ev.Counts[RecallSuppressedBudget])
	}
}

// An entry whose content moved between ranking and loading is withheld rather than
// served under an old label; the event names it with `stale`. A concurrent writer can
// keep the store inconsistent past every retry, so the withholding itself is driven
// directly through finishRecall with a withheld candidate.
func TestRecallEventNamesStaleSuppressedIDs(t *testing.T) {
	ws := "wsStaleEvent"
	page := recallPage{
		span: recallSpan{lo: 0, hi: 2, offset: 0, end: 2}, cursor: recallCursor{block: 2}, limit: 5, total: 2,
		candidates: []scoredEntry{
			{entry: ContextEntry{ID: "kept"}, rank: govstore.RankEntry{ID: "kept", State: govstore.RankServed, ContentDigest: "d1"}},
			{entry: ContextEntry{ID: "moved"}, rank: govstore.RankEntry{ID: "moved", State: govstore.RankServed, ContentDigest: "d2"}, withheld: true},
		},
	}
	_, ev := finishRecall(context.Background(), t.TempDir(), ws, RecallRequest{Caller: "agent-a"}, map[string]any{}, page)
	if ev.Counts[RecallSuppressedStale] != 1 || len(ev.Suppressed) != 1 || ev.Suppressed[0].ID != "moved" {
		t.Fatalf("stale suppression %v", ev)
	}
	if len(ev.Delivered) != 1 || ev.Delivered[0] != "kept" {
		t.Fatalf("delivered %v", ev.Delivered)
	}
}

// Every reason a row carries is one of the closed set, and a row keeps no content, no
// query text and no secret: exactly the ids, the reasons and the counts.
func TestRecallEventReasonsAreEnumeratedAndContentFree(t *testing.T) {
	dir, root := newLedgerFixture(t, false)
	ws := ledgerWS
	secret := "the token sk_live_" + strings.Repeat("9", 24) + " must never be logged"
	propose(t, dir, ws, "agent-a", "billing", secret)
	propose(t, dir, ws, "agent-a", "unrelated", "the nightly deploy runs at midnight")
	query := "sk_live_" + strings.Repeat("9", 24)
	recallWith(t, dir, ws, RecallRequest{Query: query, Caller: "agent-a", MaxChars: RecallMinMaxChars,
		Ledger: ledgerSessionFor(root, "agent-a")})
	flushLedger(t, dir)
	rows := recallRows(t, dir, "recall:mcp-agent-a")
	if len(rows) != 1 {
		t.Fatalf("want one recall row, got %d", len(rows))
	}
	raw := string(rows[0].Data)
	for _, banned := range []string{"sk_live_", "must never be logged", "nightly deploy"} {
		if strings.Contains(raw, banned) {
			t.Fatalf("the recall row holds %q: %s", banned, raw)
		}
	}
	closed := map[string]bool{RecallSuppressedAlreadyShown: true, RecallSuppressedRelevance: true,
		RecallSuppressedBudget: true, RecallSuppressedStale: true}
	ev := LedgerRecallOf(rows[0])
	if ev == nil {
		t.Fatal("no event")
	}
	for reason := range reasonsOf(ev) {
		if !closed[reason] {
			t.Fatalf("reason %q is outside the closed set", reason)
		}
	}
	for reason := range ev.Counts {
		if !closed[reason] {
			t.Fatalf("counted reason %q is outside the closed set", reason)
		}
	}
}

// A recall that fails writes no success event: a refused request and a cursor past the
// ranking both return an error before any row is written.
func TestRecallEventIsNotWrittenForAFailedRecall(t *testing.T) {
	dir, root := newLedgerFixture(t, false)
	ws := ledgerWS
	propose(t, dir, ws, "agent-a", "a", "the api listens on 8042")
	before := len(recallRows(t, dir, "recall:mcp-agent-a"))
	if _, err := RecallWith(context.Background(), dir, ws, RecallRequest{Status: "bogus", Caller: "agent-a",
		Ledger: ledgerSessionFor(root, "agent-a")}); err == nil {
		t.Fatal("an unknown status must be refused")
	}
	if _, err := RecallWith(context.Background(), dir, ws, RecallRequest{Cursor: "not-a-cursor", Caller: "agent-a",
		Ledger: ledgerSessionFor(root, "agent-a")}); err == nil {
		t.Fatal("a malformed cursor must be refused")
	}
	flushLedger(t, dir)
	if after := len(recallRows(t, dir, "recall:mcp-agent-a")); after != before {
		t.Fatalf("a failed recall wrote %d row(s)", after-before)
	}
}

// A recall without a bound session (a direct caller, read-only mode) writes no row at
// all, so the ledger only ever describes an authenticated session.
func TestRecallEventNeedsASession(t *testing.T) {
	dir, _ := newLedgerFixture(t, false)
	ws := ledgerWS
	propose(t, dir, ws, "agent-a", "a", "the api listens on 8042")
	recallWith(t, dir, ws, RecallRequest{Query: "api", Caller: "agent-a"})
	flushLedger(t, dir)
	if n := countKinds(ledgerRows(t, dir, "recall:mcp-agent-a"), LedgerRecall); n != 0 {
		t.Fatalf("a sessionless recall wrote %d row(s)", n)
	}
}

// The row keeps the same retention class as every other session row, and its read
// answers the ids back by execution key.
func TestRecallEventRetentionAndOperatorRead(t *testing.T) {
	dir, root := newLedgerFixture(t, false)
	ws := ledgerWS
	propose(t, dir, ws, "agent-a", "a", "the api listens on 8042")
	recallWith(t, dir, ws, RecallRequest{Query: "api", Caller: "agent-a", Ledger: ledgerSessionFor(root, "agent-a")})
	flushLedger(t, dir)
	rows := recallRows(t, dir, "recall:mcp-agent-a")
	if rows[0].RetentionClass != "session" {
		t.Fatalf("retention class %q", rows[0].RetentionClass)
	}
	// the row keeps NO digest of the query either: a short query's unsalted digest is
	// guessable, so the OQ-N24 default (ids and reasons only) is read literally
	if rows[0].ArgsDigest != "" {
		t.Fatalf("a recall row kept an args digest %q", rows[0].ArgsDigest)
	}
	out, err := RecallEvents(dir, ws, "recall:mcp-agent-a", 10)
	if err != nil || len(out) != 1 || out[0].Session != "recall:mcp-agent-a" || len(out[0].Recall.Delivered) != 1 {
		t.Fatalf("read back %+v %v", out, err)
	}
	// a workspace-wide read names the session by its execution key too
	all, err := RecallEvents(dir, ws, "", 10)
	if err != nil || len(all) != 1 || all[0].Session != "recall:mcp-agent-a" {
		t.Fatalf("workspace read %+v %v", all, err)
	}
}

// A recall row is bounded, and the bound is on its own group: past recallKeep the
// oldest recall rows are trimmed, while the session's activity rows (the real work a
// session did) are untouched. This is the design point that protects session work, so
// the fixture writes more than the 2,048-row activity bound alongside the recall rows
// and asserts the activity count is unchanged.
func TestRecallEventRowsAreBounded(t *testing.T) {
	dir, root := newLedgerFixture(t, false)
	s := ledgerSessionFor(root, "agent-a")
	// more activity rows than the 2,048 bound: the newest survive and the trim keeps
	// exactly that many, so a recall row that crowded them out would show as a smaller
	// count (or as activity rows displaced by the next trim)
	const activity = 2048 + 40
	// the writer's queue holds 1,024 operations, so the fixture drains in chunks: a
	// dropped operation counts as a lost row, and every row here must land for the trim
	// to be the thing under test
	write := func(evs []LedgerEvent) {
		t.Helper()
		for _, ev := range evs {
			ev.LedgerSession = s
			if !RecordSession(dir, ev) {
				t.Fatalf("event %s dropped", ev.Kind)
			}
		}
		flushLedger(t, dir)
	}
	var chunk []LedgerEvent
	for i := 0; i < activity; i++ {
		chunk = append(chunk, LedgerEvent{Kind: LedgerPrompt, Text: fmt.Sprintf("activity %d", i)})
		if len(chunk) == 512 {
			write(chunk)
			chunk = nil
		}
	}
	write(chunk)
	chunk = nil
	for i := 0; i < recallKeep+10; i++ {
		chunk = append(chunk, LedgerEvent{Kind: LedgerRecall, Tool: "recall",
			Recall: &RecallLedger{Returned: 1, Delivered: []string{fmt.Sprintf("e%d", i)}}})
		if len(chunk) == 64 {
			write(chunk)
			chunk = nil
		}
	}
	write(chunk)
	flushLedger(t, dir)
	rows := ledgerRows(t, dir, "recall:mcp-agent-a")
	if n := countKinds(rows, LedgerRecall); n != recallKeep {
		t.Fatalf("%d recall rows kept, bound %d", n, recallKeep)
	}
	// the activity group is bounded on its own 2,048: no activity row was lost to a
	// recall row (recalls are not in activityKinds, so the activity trim never sees them)
	if n := countKinds(rows, activityKinds...); n != activity-40 {
		t.Fatalf("%d activity rows kept, want the 2,048-row bound", n)
	}
	// and the newest activity row is still the newest prompt, so the trim is by kind
	newest := 0
	for _, r := range rows {
		if r.Kind == LedgerPrompt {
			newest = max(newest, int(r.Seq))
		}
	}
	lastRecall := 0
	for _, r := range rows {
		if r.Kind == LedgerRecall {
			lastRecall = max(lastRecall, int(r.Seq))
		}
	}
	if newest >= lastRecall {
		t.Fatalf("the prompt rows did not interleave before the recall rows: prompt %d, recall %d", newest, lastRecall)
	}
}

// The row's per-reason counts stay complete where the id lists are capped.
func TestRecallEventIDListsAreCappedButCountsAreComplete(t *testing.T) {
	dir, root := newLedgerFixture(t, false)
	ws := ledgerWS
	propose(t, dir, ws, "agent-a", "a", "the api listens on 8042")
	s := ledgerSessionFor(root, "agent-a")
	ev := RecallLedger{Counts: map[string]int{}}
	for i := 0; i < recallEventMaxIDs+5; i++ {
		ev.deliver(fmt.Sprintf("d%d", i))
		ev.note(fmt.Sprintf("s%d", i), RecallSuppressedBudget)
	}
	recordRecallEvent(dir, s, ws, ev)
	flushLedger(t, dir)
	got, _ := oneRecallRow(t, dir, "recall:mcp-agent-a")
	if len(got.Delivered) != recallEventMaxIDs || len(got.Suppressed) != recallEventMaxIDs {
		t.Fatalf("lists %d/%d, cap %d", len(got.Delivered), len(got.Suppressed), recallEventMaxIDs)
	}
	if got.Counts[RecallSuppressedBudget] != recallEventMaxIDs+5 {
		t.Fatalf("count %d", got.Counts[RecallSuppressedBudget])
	}
	if got.Omitted != 10 {
		t.Fatalf("omitted %d", got.Omitted)
	}
}

// The JSON a row keeps is stable and answers each row without a stored copy of a
// prompt: decoding the stored data yields the same event.
func TestRecallEventRowRoundTrips(t *testing.T) {
	ev := RecallLedger{Delivered: []string{"e1"}, Suppressed: []RecallSuppression{{ID: "e2", Reason: RecallSuppressedAlreadyShown}},
		Counts: map[string]int{RecallSuppressedAlreadyShown: 1}, Considered: 2, Returned: 1}
	b, err := json.Marshal(ledgerData{Recall: &ev})
	if err != nil {
		t.Fatal(err)
	}
	row := govstore.SessionEvent{Data: b, At: time.Now().UTC().Format(time.RFC3339)}
	got := LedgerRecallOf(row)
	if got == nil || got.Delivered[0] != "e1" || got.Suppressed[0].Reason != RecallSuppressedAlreadyShown || got.Considered != 2 {
		t.Fatalf("round trip %+v", got)
	}
}

// The per-event bytes the stored row keeps, for the budget-gate note: a typical event
// (8 delivered, 8 suppressed) and a full-capped one, serialized as the ledger stores it.
func TestRecallEventStoredBytes(t *testing.T) {
	sum := func(n int) int {
		ev := RecallLedger{Counts: map[string]int{}, Considered: 2 * n, Returned: n}
		for i := 0; i < n; i++ {
			ev.deliver(fmt.Sprintf("ctx_%012x", i))
			ev.note(fmt.Sprintf("ctx_%012x", i+n), RecallSuppressedAlreadyShown)
		}
		b, err := json.Marshal(ledgerData{Recall: &ev})
		if err != nil {
			t.Fatal(err)
		}
		return len(b)
	}
	typical, full := sum(8), sum(recallEventMaxIDs)
	if typical > 2048 {
		t.Fatalf("a typical event keeps %d bytes", typical)
	}
	if full > 8<<10 {
		t.Fatalf("a full-capped event keeps %d bytes", full)
	}
	t.Logf("event bytes: typical(8+8)=%d full(%d+%d)=%d; recallKeep=%d -> at most %d bytes per session",
		typical, recallEventMaxIDs, recallEventMaxIDs, full, recallKeep, full*recallKeep)
}

// A later page of one ranking does not re-report the relevance gate's drops: it drops
// the same entries on every page, so reporting them again would multiply the count.
func TestRecallEventReportsRelevanceOncePerRanking(t *testing.T) {
	ws := "wsRelevancePage"
	page := func() recallPage {
		return recallPage{span: recallSpan{lo: 0, hi: 1, offset: 0, end: 1}, cursor: recallCursor{block: 8}, limit: 5, total: 1,
			dropped: []string{"e1"}, droppedN: 1,
			candidates: []scoredEntry{{entry: ContextEntry{ID: "kept"}, rank: govstore.RankEntry{ID: "kept", State: govstore.RankServed}}}}
	}
	_, first := finishRecall(context.Background(), t.TempDir(), ws, RecallRequest{Caller: "agent-a"}, map[string]any{}, page())
	if first.Counts[RecallSuppressedRelevance] != 1 {
		t.Fatalf("first page %v", first.Counts)
	}
	p := page()
	p.cursor.offset = 1
	_, later := finishRecall(context.Background(), t.TempDir(), ws, RecallRequest{Caller: "agent-a", Cursor: "signed"}, map[string]any{}, p)
	if later.Counts[RecallSuppressedRelevance] != 0 || len(later.Suppressed) != 0 {
		t.Fatalf("a later page re-reported the ranking's drops: %v", later)
	}
}

// A recall's session row is a ledger anchor, never a session to list or hand over
// (review finding r-n24-1): recording a recall alongside one real session leaves
// ground's last_sessions, the bootstrap's recent_sessions, the SessionStart handoff and
// the workspace-wide recall read naming only the real session. This drives the same
// store the API and ground share, so it fails on the head before the exclusion.
func TestRecallRowsNeverBecomeSessionsInGroundOrHandoff(t *testing.T) {
	dir, root := newLedgerFixture(t, false)
	ws := ledgerWS
	propose(t, dir, ws, "agent-a", "a", "the api listens on 8042")
	real := ledgerSession(root, "claude", "sess-a", "agent-a")
	recordAll(t, dir, real,
		LedgerEvent{Kind: LedgerPrompt, Text: "fix the api port"},
		LedgerEvent{Kind: LedgerToolCall, Tool: "Bash", Args: "t", Status: LedgerOK, Text: "go test ./..."})
	// two recalls over MCP: one per transport session, so two anchor rows land later
	// than the real session and would win a most-recently-seen tie
	for _, transport := range []string{"mcp-1", "mcp-2"} {
		sess, ok := RecallLedgerSession(transport, "agent-a")
		if !ok {
			t.Fatal("a transport session must bind")
		}
		sess.Root = root
		recallWith(t, dir, ws, RecallRequest{Query: "api", Caller: "agent-a", Ledger: sess})
	}
	flushLedger(t, dir)

	// ground lists only the real session, and hands it over rather than an anchor row
	var g SessionGrounding
	if unknown := g.groundingSession.buildSessions(context.Background(), dir, ws, "agent-a", "codex:next", "", nil); len(unknown) != 0 {
		t.Fatalf("unknown %v", unknown)
	}
	if len(g.LastSessions) != 1 || g.LastSessions[0].ID != "claude:sess-a" {
		t.Fatalf("last_sessions %+v, want only the real session", g.LastSessions)
	}
	if len(g.RecentSessions) != 1 || g.RecentSessions[0].ID != "claude:sess-a" {
		t.Fatalf("recent_sessions %+v, want only the real session", g.RecentSessions)
	}
	if g.SessionHandoff == nil || g.SessionHandoff.FromSession != "claude:sess-a" {
		t.Fatalf("session_handoff %+v, want the real session as the source", g.SessionHandoff)
	}
	// the SessionStart hook's view is the same
	if h, err := HookSessionHandoff(context.Background(), dir, ws, "agent-a", "codex:next", false, true); err != nil ||
		h == nil || h.FromSession != "claude:sess-a" {
		t.Fatalf("hook handoff %+v %v", h, err)
	}
	// the workspace's handoff capsules are read across its recent sessions too: a real
	// capsule still surfaces, and the anchors did not take the window
	hrec, err := RememberHandoff(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Content: validCapsule("")}}, "claude:sess-a", ContextActor{ID: "agent-a"})
	if err != nil || hrec == nil {
		t.Fatalf("store a capsule on the real session: %v", err)
	}
	// more recall anchors than the workspace read's 16-session window, recorded after the
	// real session: without the exclusion they fill the window and the capsule's session
	// falls out of it
	for i := 0; i < 20; i++ {
		sess, _ := RecallLedgerSession(fmt.Sprintf("mcp-fill-%d", i), "agent-a")
		sess.Root = root
		recallWith(t, dir, ws, RecallRequest{Query: "api", Caller: "agent-a", Ledger: sess})
	}
	flushLedger(t, dir)
	var recs []HandoffRecord
	if err := memoryView(context.Background(), dir, ws, func(r govstore.Reader) error {
		var err error
		recs, err = latestHandoffs(context.Background(), r, root, ws, groundHandoffs)
		return err
	}); err != nil || len(recs) != 1 || recs[0].SessionID != "claude:sess-a" {
		t.Fatalf("handoffs %+v %v", recs, err)
	}
	// the anchor's own session row still exists under the reserved client, so its rows
	// are readable, but that row is not a session anyone lists
	key := ExecutionKey(recallLedgerClient, keyPart("agent-a")+"."+keyPart("mcp-1"), "")
	if err := memoryView(context.Background(), dir, ws, func(r govstore.Reader) error {
		b, err := workspaceSession(context.Background(), r, ws, key)
		if err != nil {
			return err
		}
		if b.Client != recallLedgerClient || b.Status != govstore.SessionActive {
			t.Fatalf("the recall's own session row %+v", b)
		}
		return nil
	}); err != nil {
		t.Fatalf("the recall's own session row: %v", err)
	}
	// and the workspace-wide recall read still answers every row: the window excludes the
	// anchors from being SESSIONS, not their recall rows from the operator's read
	if rows, err := RecallEvents(dir, ws, "", 3); err != nil || len(rows) != 3 {
		t.Fatalf("recall rows %+v %v", rows, err)
	}
}

// The relevance gate's drop list keeps the entries CLOSEST to the gate when it is
// capped, not an arbitrary prefix of the ranking view: with more drops than
// recallEventMaxIDs, the named ids are the highest relevance among them and the lowest
// are counted only. The count stays complete.
func TestRecallEventRelevanceDropsKeepTheClosestToTheGate(t *testing.T) {
	var drops []droppedID
	for i := 0; i < recallEventMaxIDs+10; i++ {
		// relevance climbs with i, so the LAST ids are the closest to the gate
		drops = append(drops, droppedID{id: fmt.Sprintf("d%02d", i), relevance: float64(i) / 1000})
	}
	got := recallDroppedIDs(drops, len(drops))
	if len(got) != recallEventMaxIDs {
		t.Fatalf("listed %d ids, cap %d", len(got), recallEventMaxIDs)
	}
	// every listed id is from the top band, and the nearest one is first
	if got[0] != fmt.Sprintf("d%02d", len(drops)-1) {
		t.Fatalf("the closest entry is not first: %v", got[:3])
	}
	kept := map[string]bool{}
	for _, id := range got {
		kept[id] = true
	}
	if kept["d00"] || kept["d09"] {
		t.Fatalf("a far-below-gate entry displaced a closer one: %v", got)
	}
	// a total below the cap lists every id, in relevance order
	small := recallDroppedIDs([]droppedID{{id: "a", relevance: 0.01}, {id: "b", relevance: 0.1}}, 2)
	if !slices.Equal(small, []string{"b", "a"}) {
		t.Fatalf("small list %v", small)
	}
	// no drops means no list, and no allocation
	if recallDroppedIDs(nil, 0) != nil {
		t.Fatal("an empty drop list was allocated")
	}
}
