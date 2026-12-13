package workspaceops

import (
	"crypto/sha256"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"xmustard/api-go/internal/govstore"
)

// Echo-proof recall (WS-N7, opt-in until the retrieval gate). A session's earlier
// queries are remembered so a later query does not keep rewarding memory that only
// matched an older question: the part of an entry's lexical score that comes from
// tokens of PREVIOUS queries — and not of the current one — is discounted.
//
// The history holds exactly the terms MemoryScores can score, never the raw query: a
// query's term list is govstore.QueryTerms, and two terms are the same term when their
// Porter keys (govstore.Stem) agree, which is the key FTS5's tokenizer uses. "cache
// invalidation" asked first therefore makes "caches invalidation" afterwards a repeat
// with no echo; a raw-word history would have discounted that repeat, which is the
// mismatch the plan's "exactly a fresh session" rule forbids. The ORIGINAL term is what
// is stored and scored, and the stem is only the equality key: MemoryScores stems its
// input again, and Porter is not idempotent ("database" stems to "databas", which stems
// again to "databa"), so a pre-stemmed term would not match the corpus at all.
//
// The discount cannot move an identical repeat. The echo set is a prior query's terms
// MINUS every term whose key the current query holds, so when a session re-asks the same
// query the echo set is empty and the ranking is exactly a fresh session's (the
// acceptance test proves this by construction, not by accident).
//
// Cursor paging: the signed cursor binds the query, not the session's history. Recording
// the current query adds nothing to its own echo set, so a later page of one recall
// discounts identically AS LONG AS the session asks nothing else between pages. Once it
// asks another query, a next_cursor page is an offset into a re-ranked list and may skip
// or repeat entries. recallOnce re-derives the whole ranking on every page for exactly
// this reason; the caller is told the order can move.
//
// The history is in memory only and bounded four ways: a fixed-size key per session, a
// reuse TTL, an LRU session cap with a global query cap as for the session seen-sets
// (memory_seen.go), and a global BYTE cap on stored terms, because a query's term count
// is bounded by govstore.QueryTermLimit but a query's text length is not. Nothing about the query is
// written to disk — the reports reject unsafe prompt/parameter logging — and a lost or
// disabled history costs a discount, never correctness.
//
// Document frequency: query text is never a document in the memory corpus (SearchMemories
// reads only title, body and anchors), so no FTS5 DF is inflated by a query. The echo
// score below is a scoring-only subtraction over the current ranking; it is never fed
// back into the current query's IDF, which is the "exclude the echoes from the corpus"
// half of the contract as this corpus can express it.
const (
	recallEchoTTL = 30 * time.Minute
	// echoQueryWindow bounds how many distinct queries one session contributes to the
	// discount window, so a long session cannot make every later query look repeated.
	echoQueryWindow = 32
	// maxEchoSessions and maxEchoQueries bound the history in the same shape as
	// maxSeenSessions and maxSeenEntries.
	maxEchoSessions = 1024
	maxEchoQueries  = 4096
	// maxEchoBytes bounds the stored term bytes across every session. Each recorded
	// query holds at most govstore.QueryTermLimit keys of bounded length; the cap is what makes
	// the history "a few MB" no matter what text a caller sends. The least recently
	// used session is dropped until the total fits.
	maxEchoBytes = 1 << 20
	// echoBatchTerms is the most terms one MemoryScores call may carry. govstore's
	// ftsQuery keeps only its first govstore.QueryTermLimit, so a larger echo set is
	// scored in several OR queries and summed: dropping the tail silently would
	// discount an alphabetical prefix only.
	echoBatchTerms = govstore.QueryTermLimit
	// echoWeight is the share of the scaled bm25 signal an entry loses when the whole
	// of its lexical match is echo (OQ-N7's chosen discount value).
	echoWeight = 0.5
	// RecallEchoDiscountKey is the settings.json key that opts a data dir into the
	// discount. Absent means off, so the ranking stays exactly as it is until the
	// offline retrieval gate proves no regression (OQ-N7).
	RecallEchoDiscountKey = "recall_echo_discount"
)

// echoKey names one session's history: a fixed-size digest of workspace, caller and the
// server-derived session, so the history costs the same whatever the id lengths and two
// callers that legitimately share a session id do not share a history.
type echoKey [sha256.Size]byte

func recallEchoKey(workspaceID, caller, session string) (echoKey, bool) {
	if session == "" {
		return echoKey{}, false
	}
	b, _ := json.Marshal([]string{workspaceID, caller, session}) // unambiguous for any ids
	return sha256.Sum256(b), true
}

// echoSet is one session's history: the query term lists it asked for, oldest first,
// and the term bytes they hold.
type echoSet struct {
	used  time.Time
	order [][]string
	bytes int
}

type echoHistory struct {
	mu   sync.Mutex
	now  func() time.Time
	sets map[echoKey]*echoSet
	// queries counts the distinct recorded queries across all sets.
	queries int
	// bytes is the term bytes held across all sets.
	bytes int
}

var recallEcho = newEchoHistory(time.Now)

func newEchoHistory(now func() time.Time) *echoHistory {
	return &echoHistory{now: now, sets: map[echoKey]*echoSet{}}
}

// echoTokens returns the terms this session asked for on a PREVIOUS query that the
// current query does not itself contain, as original terms ready for MemoryScores. Two
// terms are the same when their Porter keys agree, so a stemming variant of a term is
// the same term and is not echoed. One representative (the lexicographically first
// original) is kept per key, so the echo set scores each key once. An identical repeat
// yields nothing, so its ranking is untouched.
func (h *echoHistory) echoTokens(key echoKey, hasKey bool, current []string) []string {
	if !hasKey || len(current) == 0 {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.evict()
	set, ok := h.sets[key]
	if !ok {
		return nil
	}
	now := queryKeys(current)
	prior := map[string]string{} // key -> the original term to score
	for _, q := range set.order {
		for _, t := range q {
			k := govstore.Stem(t)
			if now[k] {
				continue
			}
			if have, ok := prior[k]; !ok || t < have {
				prior[k] = t
			}
		}
	}
	out := make([]string, 0, len(prior))
	for _, t := range prior {
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

// record adds one query's term list to the session's history, dropping the oldest query
// past echoQueryWindow and the least recently used other sessions while the global caps
// would be passed. A query whose scored terms (by Porter key) are already recorded — an
// exact repeat or a stemming variant — is not counted twice.
func (h *echoHistory) record(key echoKey, hasKey bool, q []string) {
	if !hasKey || len(q) == 0 {
		return
	}
	// The terms come from govstore.QueryTerms (de-duplicated, in query order); sorting
	// and compacting makes a caller's order unable to make two equal sets distinct.
	q = slices.Clone(q)
	slices.Sort(q)
	q = slices.Compact(q)
	if si := echoKeysSize(q); si > maxEchoBytes {
		// a single set larger than the whole budget is not worth recording: its echo
		// could not be subtracted without evicting every other session
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.evict()
	set, ok := h.sets[key]
	if !ok {
		if len(h.sets) >= maxEchoSessions {
			h.drop(h.oldest(key))
		}
		set = &echoSet{}
		h.sets[key] = set
	}
	set.used = h.now()
	qk := queryKeys(q)
	for _, prior := range set.order {
		if sameKeys(queryKeys(prior), qk) {
			return
		}
	}
	for h.queries >= maxEchoQueries && len(h.sets) > 1 {
		h.drop(h.oldest(key))
	}
	if h.queries >= maxEchoQueries {
		// one session alone at the cap starts its window over; a lost discount is safe
		h.queries -= len(set.order)
		set.bytes = 0
		set.order = nil
	}
	for h.bytes+echoKeysSize(q) > maxEchoBytes && len(h.sets) > 1 {
		h.drop(h.oldest(key))
	}
	if h.bytes+echoKeysSize(q) > maxEchoBytes {
		// this session alone holds the budget: start its window over, as above
		h.queries -= len(set.order)
		h.bytes -= set.bytes
		set.bytes = 0
		set.order = nil
	}
	set.order = append(set.order, q)
	set.bytes += echoKeysSize(q)
	h.bytes += echoKeysSize(q)
	h.queries++
	if len(set.order) > echoQueryWindow {
		drop := len(set.order) - echoQueryWindow
		for _, old := range set.order[:drop] {
			n := echoKeysSize(old)
			set.bytes -= n
			h.bytes -= n
		}
		h.queries -= drop
		set.order = set.order[drop:]
	}
}

// sameKeys reports whether two term sets have the same Porter equality keys.
func sameKeys(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// echoKeysSize is the stored size of one key list: its bytes plus a small per-key overhead
// (the string header in the slice and the map slot the echo set uses).
func echoKeysSize(q []string) int {
	n := 0
	for _, k := range q {
		n += len(k) + 16
	}
	return n
}

// evict drops the histories unused for recallEchoTTL.
func (h *echoHistory) evict() {
	cutoff := h.now().Add(-recallEchoTTL)
	for k, set := range h.sets {
		if set.used.Before(cutoff) {
			h.drop(k)
		}
	}
}

// oldest is the least recently used set other than keep.
func (h *echoHistory) oldest(keep echoKey) echoKey {
	var oldest echoKey
	var at time.Time
	found := false
	for k, set := range h.sets {
		if k != keep && (!found || set.used.Before(at)) {
			oldest, at, found = k, set.used, true
		}
	}
	return oldest
}

func (h *echoHistory) drop(k echoKey) {
	if set, ok := h.sets[k]; ok {
		h.queries -= len(set.order)
		h.bytes -= set.bytes
		delete(h.sets, k)
	}
}

// echoDiscountEnabled reports whether settings.json turned the discount on for this
// data dir. Absent or unreadable settings mean off.
func echoDiscountEnabled(dataDir string) bool {
	settings, err := loadSettings(dataDir)
	if err != nil || settings.RecallEchoDiscount == nil {
		return false
	}
	return *settings.RecallEchoDiscount
}

// recallQueryTerms is exactly the term list MemoryScores scores for a query: memoryTokens'
// sorted tokens, joined into ftsQuery and re-split by it, which keeps at most
// govstore.QueryTermLimit terms. rankRecall passes the same list to MemoryScores, so the
// history holds exactly the terms the ranking could have scored.
func recallQueryTerms(query string) []string {
	toks := slices.Sorted(maps.Keys(memoryTokens(query)))
	return govstore.QueryTerms(strings.Join(toks, " "))
}

// queryKeys maps a scored term list to its equality keys, one per distinct Porter stem.
// Two terms with the same key are the same term to FTS5, which is what the history
// compares and what the echo subtraction excludes. The ORIGINAL term is what gets stored
// and scored: MemoryScores stems its input again, and Porter is not idempotent
// ("database" stems to "databas", which stems again to "databa"), so a pre-stemmed term
// would not match the corpus.
func queryKeys(terms []string) map[string]bool {
	out := make(map[string]bool, len(terms))
	for _, t := range terms {
		out[govstore.Stem(t)] = true
	}
	return out
}

// echoBatches splits the echo term set into MemoryScores queries of at most echoBatchTerms
// terms each, so every term is scored and the per-call ftsQuery limit never truncates the
// tail.
func echoBatches(keys []string) [][]string {
	var out [][]string
	for len(keys) > 0 {
		n := min(len(keys), echoBatchTerms)
		out = append(out, keys[:n])
		keys = keys[n:]
	}
	return out
}

// echoShares turns the current query's bm25 and the echo keys' bm25 into each entry's
// echo share in [0,1]: how much of its lexical match the discounted terms account for.
// The two scores count DISJOINT term sets over one corpus, so they share a BM25 scale and
// their ratio is directly meaningful. An entry that matches only fresh terms has share
// 0 (never discounted); one whose match is entirely echo has share 1 (fully discounted).
func echoShares(current, echo map[string]float64) map[string]float64 {
	if len(echo) == 0 {
		return nil
	}
	out := make(map[string]float64, len(echo))
	for id, e := range echo {
		if c := current[id]; e > 0 && c > 0 {
			out[id] = e / (c + e)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
