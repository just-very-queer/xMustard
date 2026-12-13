package workspaceops

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/govstore"
)

// echoDir is a single-agent data dir with the opt-in discount set to on or off. The
// caller "me" is a trusted run-key principal, because the discount reads the CHECKED
// session key (dropUntrustedRunKey), not the caller-supplied field: an untrusted caller's
// session is dropped before ranking, so the discount never runs for it.
func echoDir(t *testing.T, on bool) string {
	t.Helper()
	dir := t.TempDir()
	off := false
	writeTestSettings(t, dir, appSettings{
		RequireMultiAgentVerification: &off,
		RecallEchoDiscount:            &on,
		TrustedRunKeyPrincipals:       []string{"me"},
	})
	return dir
}

// compactRecall runs a compact recall (which does not mark entries as shown, so a repeat
// with the same session is not suppressed) and returns the result.
func compactRecall(t *testing.T, dir, ws string, req RecallRequest) map[string]any {
	t.Helper()
	req.Render = "compact"
	return recallWith(t, dir, ws, req)
}

// scoreOf returns the score details of one entry id from a full or compact explain
// result, or nil.
func scoreOf(res map[string]any, id string) *ScoreDetails {
	switch es := res["entries"].(type) {
	case []ContextEntry:
		for _, e := range es {
			if e.ID == id {
				return e.ScoreDetails
			}
		}
	case []RecallLine:
		for _, e := range es {
			if e.ID == id {
				return e.ScoreDetails
			}
		}
	}
	return nil
}

// seedEchoCorpus is a small corpus where "both" matches two terms and "invalidation"
// matches one. A prior query for "cache" therefore echoes through "both" when a later
// query for "invalidation" is asked.
func seedEchoCorpus(t *testing.T, dir, ws string) (both, invalidation *ContextEntry) {
	t.Helper()
	both = propose(t, dir, ws, "a", "cache invalidation", "the cache invalidation runs on write")
	invalidation = propose(t, dir, ws, "a", "nightly invalidation", "invalidation runs nightly after backup")
	propose(t, dir, ws, "a", "database", "the database connection pool is sized at startup")
	propose(t, dir, ws, "a", "logging", "logs rotate every day at midnight")
	return both, invalidation
}

// A session re-asking the same query 20 times ranks identically to a fresh session, and
// an identical repeat discounts nothing (every prior term is also a current term), so
// the repeat is not the accident the research premise would have made it.
func TestRecallEchoRepeatRanksLikeFreshSession(t *testing.T) {
	dir, ws := echoDir(t, true), "wsEchoRepeat"
	seedEchoCorpus(t, dir, ws)

	req := RecallRequest{Query: "cache invalidation", SessionID: "repeat", Caller: "me", Explain: true, Limit: 10}
	var first []string
	for i := 0; i < 20; i++ {
		res := compactRecall(t, dir, ws, req)
		got := ids(res)
		if len(got) == 0 {
			t.Fatalf("repeat %d matched nothing", i)
		}
		if i == 0 {
			first = got
		} else if fmt.Sprint(got) != fmt.Sprint(first) {
			t.Fatalf("repeat %d ranked %v, first pass %v", i, got, first)
		}
		for _, id := range got {
			if d := scoreOf(res, id); d == nil || d.EchoDiscount != 0 {
				t.Fatalf("repeat %d: %s discounted on an identical query: %+v", i, id, d)
			}
		}
	}
	fresh := compactRecall(t, dir, ws, RecallRequest{Query: "cache invalidation", SessionID: "fresh", Caller: "me", Explain: true, Limit: 10})
	if fmt.Sprint(ids(fresh)) != fmt.Sprint(first) {
		t.Fatalf("fresh session ranked %v, repeating session %v", ids(fresh), first)
	}
	for _, id := range ids(fresh) {
		if d := scoreOf(fresh, id); d == nil || d.EchoDiscount != 0 {
			t.Fatalf("fresh session discounted %s: %+v", id, d)
		}
	}
}

// A genuine echo is discounted: a session that asks "cache" first, then a NEW query for
// "invalidation", has the overlap with "cache" reduced in proportion to how much of the
// entry's match that overlap is. The same query from a fresh session carries no discount.
func TestRecallEchoDiscountLowersARepeatedTermMatch(t *testing.T) {
	dir, ws := echoDir(t, true), "wsEchoDiscount"
	both, only := seedEchoCorpus(t, dir, ws)

	compactRecall(t, dir, ws, RecallRequest{Query: "cache", SessionID: "s1", Caller: "me"}) // records the echo
	echoed := compactRecall(t, dir, ws, RecallRequest{Query: "invalidation", SessionID: "s1", Caller: "me", Explain: true, Limit: 10})
	plain := compactRecall(t, dir, ws, RecallRequest{Query: "invalidation", SessionID: "s2", Caller: "me", Explain: true, Limit: 10})

	d1, d2 := scoreOf(echoed, both.ID), scoreOf(plain, both.ID)
	if d1 == nil || d2 == nil {
		t.Fatalf("the both-term entry is missing: echoed=%v plain=%v", ids(echoed), ids(plain))
	}
	if d1.BM25 != d2.BM25 {
		t.Fatalf("the current-query bm25 changed: echoed %v plain %v", d1.BM25, d2.BM25)
	}
	if d1.EchoDiscount >= 0 {
		t.Fatalf("the repeated-term entry was not discounted: %+v", d1)
	}
	if d1.Total >= d2.Total {
		t.Fatalf("the echoed match did not rank lower: echoed total %v, plain %v", d1.Total, d2.Total)
	}
	if math.Abs((d1.BM25+d1.EchoDiscount)-d2.BM25*(1-echoWeight)) > 0.02 {
		t.Fatalf("the discount is not echoWeight of a fully-echo bm25 signal: %+v", d1)
	}
	// the entry that matches the current query only (no "cache") is not discounted
	if d := scoreOf(echoed, only.ID); d == nil || d.EchoDiscount != 0 {
		t.Fatalf("an entry matching only fresh terms was discounted: %+v", d)
	}
}

// A session's own history never affects another session's ranking.
func TestRecallEchoDoesNotLeakAcrossSessions(t *testing.T) {
	dir, ws := echoDir(t, true), "wsEchoLeak"
	both, _ := seedEchoCorpus(t, dir, ws)

	freshBefore := compactRecall(t, dir, ws, RecallRequest{Query: "invalidation", SessionID: "other", Caller: "me", Explain: true, Limit: 10})
	for i := 0; i < 5; i++ {
		compactRecall(t, dir, ws, RecallRequest{Query: "cache", SessionID: "s1", Caller: "me"})
		compactRecall(t, dir, ws, RecallRequest{Query: "database startup", SessionID: "s1", Caller: "me"})
	}
	freshAfter := compactRecall(t, dir, ws, RecallRequest{Query: "invalidation", SessionID: "other", Caller: "me", Explain: true, Limit: 10})
	if fmt.Sprint(ids(freshBefore)) != fmt.Sprint(ids(freshAfter)) {
		t.Fatalf("another session's queries changed a fresh ranking: %v -> %v", ids(freshBefore), ids(freshAfter))
	}
	if d := scoreOf(freshAfter, both.ID); d == nil || d.EchoDiscount != 0 {
		t.Fatalf("a fresh session was discounted: %+v", d)
	}
}

// A recall with no session key behaves exactly as today: no history is read or written,
// so the discount never applies.
func TestRecallEchoNoSessionIsUnchanged(t *testing.T) {
	dir, ws := echoDir(t, true), "wsEchoNoSession"
	seedEchoCorpus(t, dir, ws)

	var first []string
	for i := 0; i < 5; i++ {
		res := compactRecall(t, dir, ws, RecallRequest{Query: "cache invalidation", Explain: true, Limit: 10})
		if i == 0 {
			first = ids(res)
		} else if fmt.Sprint(ids(res)) != fmt.Sprint(first) {
			t.Fatalf("no-session recall %d changed: %v -> %v", i, first, ids(res))
		}
		for _, id := range ids(res) {
			if d := scoreOf(res, id); d != nil && d.EchoDiscount != 0 {
				t.Fatalf("no-session recall applied a discount: %s %+v", id, d)
			}
		}
	}
}

// The discount is OFF unless settings.json turns it on: with the key absent the ranking
// is today's, even for a trusted session that asks the same queries.
func TestRecallEchoOffByDefault(t *testing.T) {
	dir := t.TempDir()
	off := false
	writeTestSettings(t, dir, appSettings{RequireMultiAgentVerification: &off, TrustedRunKeyPrincipals: []string{"me"}}) // no echo key
	ws := "wsEchoOff"
	seedEchoCorpus(t, dir, ws)

	compactRecall(t, dir, ws, RecallRequest{Query: "cache", SessionID: "s1", Caller: "me"})
	res := compactRecall(t, dir, ws, RecallRequest{Query: "invalidation", SessionID: "s1", Caller: "me", Explain: true, Limit: 10})
	if len(ids(res)) == 0 {
		t.Fatal("the query matched nothing")
	}
	for _, id := range ids(res) {
		if d := scoreOf(res, id); d != nil && d.EchoDiscount != 0 {
			t.Fatalf("the discount ran while off: %s %+v", id, d)
		}
	}
}

// An untrusted caller's session key is dropped before ranking, so supplying a session id
// can never read another session's query history or discount with it.
func TestRecallEchoUntrustedSessionIsDropped(t *testing.T) {
	dir := t.TempDir()
	off, on := false, true
	writeTestSettings(t, dir, appSettings{RequireMultiAgentVerification: &off, RecallEchoDiscount: &on}) // trusts nobody
	ws := "wsEchoUntrusted"
	seedEchoCorpus(t, dir, ws)

	compactRecall(t, dir, ws, RecallRequest{Query: "cache", SessionID: "s1", Caller: "me"})
	res := compactRecall(t, dir, ws, RecallRequest{Query: "invalidation", SessionID: "s1", Caller: "me", Explain: true, Limit: 10})
	for _, id := range ids(res) {
		if d := scoreOf(res, id); d != nil && d.EchoDiscount != 0 {
			t.Fatalf("an untrusted session key discounted: %s %+v", id, d)
		}
	}
}

// The history is bounded like the session seen-sets: it expires after recallEchoTTL and
// holds at most maxEchoSessions sessions and echoQueryWindow queries per session, and
// the least recently used set is the one dropped.
func TestRecallEchoHistoryIsBounded(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	h := newEchoHistory(func() time.Time { return now })
	k, ok := recallEchoKey("ws", "me", "s1")
	if !ok {
		t.Fatal("a session id must yield a key")
	}
	h.record(k, ok, []string{"alpha"})
	if got := h.echoTokens(k, ok, []string{"beta"}); len(got) != 1 || got[0] != "alpha" {
		t.Fatalf("recorded term not echoed: %v", got)
	}
	if h.bytes != echoKeysSize([]string{"alpha"}) {
		t.Fatalf("stored bytes = %d, want the one recorded key", h.bytes)
	}
	if got := h.echoTokens(k, ok, []string{"alpha"}); len(got) != 0 {
		t.Fatalf("an identical repeat echoed %v", got)
	}
	now = now.Add(recallEchoTTL + time.Second)
	if got := h.echoTokens(k, ok, []string{"beta"}); len(got) != 0 {
		t.Fatalf("an expired history still echoed %v", got)
	}
	if len(h.sets) != 0 || h.queries != 0 || h.bytes != 0 {
		t.Fatalf("expired history not evicted: %d sets, %d queries, %d bytes", len(h.sets), h.queries, h.bytes)
	}

	for i := 0; i < echoQueryWindow+5; i++ {
		h.record(k, ok, []string{fmt.Sprintf("q%03d", i)})
	}
	if n := len(h.sets[k].order); n != echoQueryWindow {
		t.Fatalf("per-session window holds %d queries, want %d", n, echoQueryWindow)
	}
	if got := h.echoTokens(k, ok, []string{"current"}); len(got) != echoQueryWindow {
		t.Fatalf("window echoed %d terms, want %d", len(got), echoQueryWindow)
	}

	h = newEchoHistory(func() time.Time { return now })
	for i := 0; i < maxEchoSessions+3; i++ {
		kk, _ := recallEchoKey("ws", "me", fmt.Sprint(i))
		now = now.Add(time.Second)
		h.record(kk, ok, []string{"x"})
	}
	if len(h.sets) != maxEchoSessions {
		t.Fatalf("session cap: %d sets, want %d", len(h.sets), maxEchoSessions)
	}
	if _, ok := h.sets[mustEchoKey(t, "ws", "me", "0")]; ok {
		t.Fatal("the least recently used set must go first")
	}

	none, okNo := recallEchoKey("ws", "me", "")
	if okNo {
		t.Fatal("no session id must not yield a key")
	}
	h.record(none, okNo, []string{"y"})
	if got := h.echoTokens(none, okNo, []string{"z"}); got != nil {
		t.Fatalf("a keyless history echoed %v", got)
	}
}

func mustEchoKey(t *testing.T, ws, caller, session string) echoKey {
	t.Helper()
	k, ok := recallEchoKey(ws, caller, session)
	if !ok {
		t.Fatalf("session %q did not yield a key", session)
	}
	return k
}

// echoShares discounts only the entries that match the echo terms, in proportion to how
// much of their lexical match those terms are.
func TestEchoShares(t *testing.T) {
	if echoShares(map[string]float64{"a": 3}, nil) != nil {
		t.Fatal("no echo terms must yield no shares")
	}
	got := echoShares(
		map[string]float64{"a": 3, "b": 2, "c": 4},
		map[string]float64{"a": 3, "b": 2},
	)
	if _, ok := got["c"]; ok {
		t.Fatalf("an entry matching only fresh terms was discounted: %v", got)
	}
	if math.Abs(got["a"]-3.0/6.0) > 1e-9 || math.Abs(got["b"]-2.0/4.0) > 1e-9 {
		t.Fatalf("echo shares are not e/(c+e): %v", got)
	}
}

// The global caps are reached, and the last eviction is the one that resets a single
// session's window: neither branch was reachable by the tests before this one.
func TestRecallEchoQueryAndByteCaps(t *testing.T) {
	now := time.Unix(3_000_000, 0)
	h := newEchoHistory(func() time.Time { return now })
	// one query per session, plenty of sessions: the query cap drops the oldest sets
	for i := 0; i < maxEchoQueries+5; i++ {
		k, _ := recallEchoKey("ws", "me", fmt.Sprintf("cap-%d", i))
		now = now.Add(time.Second)
		h.record(k, true, []string{fmt.Sprintf("qh%d", i)})
	}
	if h.queries > maxEchoQueries {
		t.Fatalf("query cap passed: %d > %d", h.queries, maxEchoQueries)
	}
	if len(h.sets) > maxEchoSessions {
		t.Fatalf("session cap passed: %d > %d", len(h.sets), maxEchoSessions)
	}
	if _, ok := h.sets[mustEchoKey(t, "ws", "me", "cap-0")]; ok {
		t.Fatal("the oldest session must be dropped first at the query cap")
	}

	// one session alone at the cap starts its window over rather than refusing new
	// queries; the window then holds only the newest echoQueryWindow queries.
	h = newEchoHistory(func() time.Time { return now })
	k, _ := recallEchoKey("ws", "me", "one")
	for i := 0; i < maxEchoQueries+echoQueryWindow; i++ {
		h.record(k, true, []string{fmt.Sprintf("one%d", i)})
	}
	if got := len(h.sets[k].order); got != echoQueryWindow {
		t.Fatalf("window holds %d queries, want %d", got, echoQueryWindow)
	}

	// the byte cap: a long per-query key list is still bounded, and the total stays under.
	h = newEchoHistory(func() time.Time { return now })
	long := make([]string, echoBatchTerms)
	for i := range long {
		long[i] = strings.Repeat("k", 64) + fmt.Sprint(i) // ~64 bytes each
	}
	for i := 0; i < maxEchoSessions; i++ {
		kk, _ := recallEchoKey("ws", "me", fmt.Sprintf("bytes-%d", i))
		h.record(kk, true, long)
		if h.bytes > maxEchoBytes {
			t.Fatalf("byte cap passed at session %d: %d > %d", i, h.bytes, maxEchoBytes)
		}
	}
	if h.bytes > maxEchoBytes {
		t.Fatalf("byte cap passed: %d > %d", h.bytes, maxEchoBytes)
	}
	// one session alone with a set larger than the whole budget is not recorded at all
	h = newEchoHistory(func() time.Time { return now })
	huge := make([]string, echoBatchTerms)
	for i := range huge {
		huge[i] = fmt.Sprintf("%s%d", strings.Repeat("z", maxEchoBytes/echoBatchTerms), i)
	}
	h.record(k, true, huge)
	if len(h.sets) != 0 || h.bytes != 0 {
		t.Fatalf("a set larger than the budget was recorded: %d sets, %d bytes", len(h.sets), h.bytes)
	}
}

// Every echo key is scored, not just the first 32: a session's own query with more than
// 32 distinct terms must not leave the tail of the set un-discounted. echoBatches splits
// the set so each MemoryScores call stays inside its term limit.
func TestEchoBatchesScoreTheWholeSet(t *testing.T) {
	var keys []string
	for i := 0; i < 3*echoBatchTerms+5; i++ {
		keys = append(keys, fmt.Sprintf("k%03d", i))
	}
	batches := echoBatches(keys)
	if len(batches) != 4 {
		t.Fatalf("batches = %d, want 4", len(batches))
	}
	seen := map[string]bool{}
	for _, b := range batches {
		if len(b) > echoBatchTerms {
			t.Fatalf("batch of %d terms exceeds the %d-term limit", len(b), echoBatchTerms)
		}
		for _, k := range b {
			if seen[k] {
				t.Fatalf("key %q scored twice", k)
			}
			seen[k] = true
		}
	}
	if len(seen) != len(keys) {
		t.Fatalf("scored %d keys of %d", len(seen), len(keys))
	}
}

// queryKeys is the equality relation the history uses: a stemming or underscore variant
// of a term is the same term. The original term is still what gets scored.
func TestEchoKeysAreTheScoredTerms(t *testing.T) {
	keys := func(q string) []string {
		var out []string
		for k := range queryKeys(recallQueryTerms(q)) {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	for _, c := range []struct {
		in   string
		want []string
	}{
		{"cache invalidation", []string{"cach", "invalid"}},
		// the same keys in another order are the same query
		{"invalidations caches", []string{"cach", "invalid"}},
		// ftsQuery splits the underscore into two terms
		{"user_id connections", []string{"connect", "id", "user"}},
		// memoryTokens keeps only ASCII runs of three or more characters
		{"café naïve", []string{"caf"}},
		{"the", []string{"the"}},
	} {
		if got := keys(c.in); fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("queryKeys(recallQueryTerms(%q)) = %v, want %v", c.in, got, c.want)
		}
	}
	if got := recallQueryTerms(""); got != nil {
		t.Fatalf("an empty query has no terms: %v", got)
	}
	// the stored terms are the originals, unstemmed: MemoryScores re-stems them, and a
	// stemmed input like "databas" would not match "database" in the corpus at all.
	if got := recallQueryTerms("database cache"); fmt.Sprint(got) != "[cache database]" {
		t.Fatalf("recallQueryTerms = %v, want the original scored terms", got)
	}
}

// An echo set larger than one MemoryScores call is scored in full: the alphabetically
// last echo key must discount its entry. Before the batching, ftsQuery kept only the
// first 32 keys and a late term was never discounted.
func TestRecallEchoScoresEveryEchoKey(t *testing.T) {
	dir, ws := echoDir(t, true), "wsEchoManyKeys"
	// M matches the current query ("apple") and one late echo key ("zulu").
	m := propose(t, dir, ws, "a", "fruit notes", "apple and zulu")
	// two prior queries whose scored keys together exceed the 32-key batch: the 32
	// "aa.." terms sort before "zulu", which is the key that must still be scored.
	var terms []string
	for i := 0; i < 32; i++ {
		terms = append(terms, fmt.Sprintf("aa%02d", i))
	}
	compactRecall(t, dir, ws, RecallRequest{Query: strings.Join(terms, " "), SessionID: "s1", Caller: "me"})
	compactRecall(t, dir, ws, RecallRequest{Query: "zulu", SessionID: "s1", Caller: "me"})

	res := compactRecall(t, dir, ws, RecallRequest{Query: "apple", SessionID: "s1", Caller: "me", Explain: true, Limit: 10})
	d := scoreOf(res, m.ID)
	if d == nil {
		t.Fatalf("the entry is missing: %v", ids(res))
	}
	if d.EchoDiscount >= 0 {
		t.Fatalf("a late-alphabet echo key was not scored, so the entry went undiscounted: %+v", d)
	}
}

// A stemming or underscore variant of a repeated query is the same query to FTS5, so it
// must discount nothing: the history is the scored term list, not the raw words. This is
// the finding's own case — a repeat asked differently after another query in between.
func TestRecallEchoStemmingVariantIsARepeat(t *testing.T) {
	dir, ws := echoDir(t, true), "wsEchoStemRepeat"
	cache := propose(t, dir, ws, "a", "cache notes", "the cache invalidation happens on write")
	cols := propose(t, dir, ws, "a", "schema notes", "the user_id column keys the tokenizer table")
	propose(t, dir, ws, "a", "database", "the database pool is sized at startup")

	for _, c := range []struct {
		session, same, variant string
		entry                  *ContextEntry
	}{
		// "cache invalidation" re-asked as "caches invalidation", with another query
		// between the two, is one scored term set both times.
		{session: "s1", same: "cache invalidation", variant: "caches invalidation", entry: cache},
		// the underscore splits in FTS5, so "user_id" and "users ids" agree too.
		{session: "s2", same: "user_id tokenizer", variant: "users ids tokenizers", entry: cols},
	} {
		compactRecall(t, dir, ws, RecallRequest{Query: c.same, SessionID: c.session, Caller: "me"})
		compactRecall(t, dir, ws, RecallRequest{Query: "database", SessionID: c.session, Caller: "me"})
		res := compactRecall(t, dir, ws, RecallRequest{Query: c.variant, SessionID: c.session, Caller: "me", Explain: true, Limit: 10})
		if d := scoreOf(res, c.entry.ID); d == nil || d.EchoDiscount != 0 {
			t.Fatalf("%q discounted the repeat of %q: %+v", c.variant, c.same, d)
		}
	}
	// control: a genuinely different earlier query still echoes, so the cases above are
	// not passing because the discount is off
	compactRecall(t, dir, ws, RecallRequest{Query: "cache", SessionID: "control", Caller: "me"})
	compactRecall(t, dir, ws, RecallRequest{Query: "database", SessionID: "control", Caller: "me"})
	res := compactRecall(t, dir, ws, RecallRequest{Query: "invalidation", SessionID: "control", Caller: "me", Explain: true, Limit: 10})
	if d := scoreOf(res, cache.ID); d == nil || d.EchoDiscount >= 0 {
		t.Fatalf("a genuine earlier query did not echo: %+v", d)
	}
}

// A caller that sends an oversized query stores only its scored terms: at most
// maxQueryTerms keys, and never the raw text. A 200 KB paste in one query, repeated to
// the session cap, stays inside the byte budget rather than growing without bound.
func TestRecallEchoStoresOnlyScoredTermsOfALongQuery(t *testing.T) {
	var words []string
	for i := 0; i < 20_000; i++ { // ~200 KB of text, far more than any real query
		words = append(words, fmt.Sprintf("errtoken%05d", i))
	}
	dir, ws := echoDir(t, true), "wsEchoLongQuery"
	propose(t, dir, ws, "a", "cache notes", "the cache invalidation happens on write")
	req := RecallRequest{Query: strings.Join(words, " "), SessionID: "s1", Caller: "me"}
	compactRecall(t, dir, ws, req)

	k := mustEchoKey(t, ws, "me", "s1")
	set := recallEcho.sets[k]
	if set == nil {
		t.Fatal("the query was not recorded")
	}
	if n := len(set.order); n != 1 {
		t.Fatalf("one query recorded as %d", n)
	}
	if n := len(set.order[0]); n != govstore.QueryTermLimit {
		t.Fatalf("stored %d keys, want the %d-term scoring limit", n, govstore.QueryTermLimit)
	}
	if recallEcho.bytes > maxEchoBytes {
		t.Fatalf("history holds %d bytes, over the %d budget", recallEcho.bytes, maxEchoBytes)
	}
	// and the same session's long query at the query cap still holds one bounded set
	for i := 0; i < echoQueryWindow+5; i++ {
		compactRecall(t, dir, ws, RecallRequest{Query: fmt.Sprintf("cache %d", i), SessionID: "s1", Caller: "me"})
	}
	if recallEcho.bytes > maxEchoBytes {
		t.Fatalf("history grew past the byte budget: %d > %d", recallEcho.bytes, maxEchoBytes)
	}
}

// The echo set scores original terms, not pre-stemmed ones: MemoryScores stems its input
// again and Porter is not idempotent ("database" -> "databas" -> "databa"), so a stemmed
// term would match nothing and a genuine echo on a long word would be silently lost.
func TestRecallEchoScoresOriginalTermsNotStems(t *testing.T) {
	dir, ws := echoDir(t, true), "wsEchoOriginalTerms"
	m := propose(t, dir, ws, "a", "schema note", "the database decisiveness matters")
	// "database" asks first; "matters" afterwards must find the echo term "database" and
	// score it, which only works when the stored term is the original, not "databas".
	compactRecall(t, dir, ws, RecallRequest{Query: "database", SessionID: "s1", Caller: "me"})
	res := compactRecall(t, dir, ws, RecallRequest{Query: "matters", SessionID: "s1", Caller: "me", Explain: true, Limit: 10})
	if d := scoreOf(res, m.ID); d == nil || d.EchoDiscount >= 0 {
		t.Fatalf("a stored long term whose stem is not idempotent did not discount: %+v", d)
	}
}
