package workspaceops

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"xmustard/api-go/internal/gitdiff"
	"xmustard/api-go/internal/govstore"
)

// contentDigest is the full SHA-256 (hex) of an entry's content: the collision-resistant
// identity recall uses to bind returned text to the promoted revision.
func contentDigest(s string) string { return govstore.Digest(s) }

// hashFileContent returns the sha256 of a repo-relative file's current content.
// The path is confined to the workspace root (no `..`/absolute/symlink escape),
// must be a regular file, and is size-capped — so a memory reference cannot become
// an arbitrary host-file read/hash oracle or an I/O DoS (XM-NEW-002).
func hashFileContent(root, rel string) (string, bool) {
	data, ok := readWorkspaceRegularFile(root, rel)
	if !ok {
		return "", false
	}
	noteHashed(len(data))
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), true
}

// pathMissingSentinel baselines a referenced path that was missing/unreadable/
// escaping at verification time, so its later creation is detectable as drift
// (rather than dropped and never tracked) — XM-NEW-003.
const pathMissingSentinel = "\x00missing"

// capturePathHashes snapshots the content hash of each referenced path — the
// "verified-against" baseline that drift-on-recall later compares to. EVERY
// requested path is represented: present paths by their hash, missing/unreadable
// ones by a sentinel, so a missing→present (or present→missing) transition is drift.
func capturePathHashes(root string, paths []string) map[string]string {
	if root == "" || len(paths) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, p := range paths {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if h, ok := hashFileContent(root, p); ok {
			out[p] = h
		} else {
			out[p] = pathMissingSentinel
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// computeStaleness flags a promoted entry whose referenced files changed since it
// was verified — so recall never serves silently-stale memory. A path that appears,
// disappears, or changes content relative to its baseline is stale.
func computeStaleness(root string, entry *ContextEntry) {
	if root == "" || len(entry.PathHashes) == 0 {
		return
	}
	stalenessChecks.Add(1)
	var stale []string
	for p, recorded := range entry.PathHashes {
		cur, ok := hashFileContent(root, p)
		switch {
		case !ok && recorded != pathMissingSentinel:
			stale = append(stale, p) // was present at verify time, now missing/unreadable
		case ok && recorded == pathMissingSentinel:
			stale = append(stale, p) // was missing at verify time, now present
		case ok && cur != recorded:
			stale = append(stale, p) // content changed
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		entry.Stale = true
		entry.StalePaths = stale
	}
}

// markPersistedStale folds the persisted drift (a change observed on an anchor, PAR-PROV-03)
// into the read-time verdict: an entry that needs re-verification is stale, and the
// anchors the change hit are its stale paths where drift-on-recall found none.
func markPersistedStale(entry *ContextEntry) {
	if !entry.NeedsReverify {
		return
	}
	entry.Stale = true
	if len(entry.StalePaths) == 0 {
		entry.StalePaths = slices.Clone(entry.StaleAnchors)
	}
}

// contextRoot resolves the workspace repo root (empty if unresolvable; callers
// degrade gracefully so memory still works without a live tree).
func contextRoot(dataDir, workspaceID string) string {
	root, _, err := resolveChangeRoot(dataDir, workspaceID)
	if err != nil {
		return ""
	}
	return root
}

// countVerificationModes counts the promoted entries per trust basis, so recall and
// ground can show how many facts are peer-verified versus self-asserted.
func countVerificationModes(entries []ContextEntry) map[string]int {
	counts := newModeCounts()
	for _, e := range entries {
		if e.Promoted && e.VerificationMode != "" {
			counts[e.VerificationMode]++
		}
	}
	return counts
}

// newModeCounts starts a per-mode count with every mode present.
func newModeCounts() map[string]int {
	return map[string]int{VerificationPeer: 0, VerificationSelfAssertedOpen: 0, VerificationSingleAgent: 0}
}

// contextFilters maps a list filter to the store query that selects it.
var contextFilters = map[string]func(*govstore.EntryFilter){
	"":         func(*govstore.EntryFilter) {},
	"all":      func(*govstore.EntryFilter) {},
	"pending":  func(f *govstore.EntryFilter) { f.Status = govstore.StatusPending },
	"rejected": func(f *govstore.EntryFilter) { f.Status = govstore.StatusRejected },
	"promoted": promotedFilter,
	"active":   promotedFilter,
	"verified": promotedFilter,
}

// promotedFilter keeps what is served: promoted, active and unexpired. An expired
// entry is hidden, never deleted (PAR-GOV-12); recall(entry_id) still fetches it.
func promotedFilter(f *govstore.EntryFilter) { f.ServedOnly = true }

// ListContextEntries returns entries filtered by status: "" / "all", "pending",
// "promoted"/"active"/"verified", "rejected". An unknown filter selects nothing.
// A non-empty reader applies the scope rule (WS-29b): an entry its scope does not
// admit is left out, so this listing is not a way round a private memory. An empty
// reader is the operator's own view (runtime settings and verifier telemetry count
// what exists, not what one principal may read).
func ListContextEntries(dataDir, workspaceID, filter string, reader ...string) ([]ContextEntry, error) {
	if err := validateSafeID("workspace", workspaceID); err != nil {
		return nil, err
	}
	apply, ok := contextFilters[strings.ToLower(strings.TrimSpace(filter))]
	if !ok {
		return []ContextEntry{}, nil
	}
	who := firstOf(reader)
	keys := ScopeRequest{}
	f := govstore.EntryFilter{WorkspaceID: workspaceID}
	apply(&f)
	ctx := context.Background()
	out := []ContextEntry{}
	err := memoryView(ctx, dataDir, workspaceID, func(r govstore.Reader) error {
		entries, err := listWorkspaceEntries(ctx, r, f)
		if err != nil {
			return err
		}
		if who != "" {
			kept := entries[:0]
			for _, e := range entries {
				if ScopesVisible(e.Scope, e.ScopeKey, e.Source, who, keys) {
					kept = append(kept, e)
				}
			}
			entries = kept
		}
		if out, _, err = attachContent(ctx, r, entries); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

// GetActiveContext returns only promoted (verified) entries — the read-only view
// that actually enters an agent's working context. A non-empty reader applies the
// scope rule, as ListContextEntries does.
func GetActiveContext(dataDir, workspaceID string, reader ...string) (map[string]any, error) {
	promoted, err := ListContextEntries(dataDir, workspaceID, "promoted", reader...)
	if err != nil {
		return nil, err
	}
	// drift-on-recall: flag entries whose referenced files changed since they were
	// verified, so an agent never grounds on silently-stale memory.
	root := contextRoot(dataDir, workspaceID)
	staleCount := 0
	for i := range promoted {
		computeStaleness(root, &promoted[i])
		if promoted[i].Stale {
			staleCount++
		}
	}
	requireMulti, threshold := contextDefaults(dataDir)
	return map[string]any{
		"workspace_id":           workspaceID,
		"require_multi_agent":    requireMulti,
		"verification_threshold": threshold,
		"active_count":           len(promoted),
		"verification_modes":     countVerificationModes(promoted),
		"stale_count":            staleCount,
		"conflicts":              overlappingMemory(promoted),
		"entries":                promoted,
		"generated_at":           nowUTC(),
	}, nil
}

// RecallContext is ranked, query-aware recall of served memory — RecallWith with only
// a query, focus paths and a limit.
func RecallContext(dataDir, workspaceID, query string, paths []string, limit int) (map[string]any, error) {
	return RecallContextCtx(context.Background(), dataDir, workspaceID, query, paths, limit)
}

// RecallContextCtx is RecallContext bound to the request context, so the working-change
// lookup's Rust child is killed when the caller cancels.
func RecallContextCtx(ctx context.Context, dataDir, workspaceID, query string, paths []string, limit int) (map[string]any, error) {
	return RecallWith(ctx, dataDir, workspaceID, RecallRequest{Query: query, Paths: paths, Limit: limit})
}

// RecallRequest is one recall (WS-20). Filters combine with AND across fields and OR
// within a list; status and the include flags pick the rank states read.
type RecallRequest struct {
	Query string
	Paths []string
	Limit int
	// Explain adds score_details (the signed signals and their reasons) to each entry.
	Explain bool
	Kinds   []string
	Tags    []string
	// Tier keeps core or deferred entries (an entry stored with no tier is deferred).
	Tier string
	// Topic matches the topic or any topic under it ("a/b" matches "a/b/c").
	Topic      string
	PathPrefix string
	// Since and Until bound updated_at: a UTC date (YYYY-MM-DD) or an RFC 3339 time.
	Since, Until string
	// By keeps entries authored by this principal.
	By string
	// Status is "" or promoted (served memory), pending (the verification queue) or
	// awaiting_me (pending entries the caller neither authored nor voted on).
	Status            string
	IncludePending    bool
	IncludeSuperseded bool
	ShowExpired       bool
	// IncludeMerged adds entries merged into another as its duplicate (PAR-GOV-03).
	IncludeMerged bool
	// Subject keeps entries with a claim on it; Predicate narrows that to one predicate
	// (PAR-GOV-10). Predicate needs Subject.
	Subject, Predicate string
	// AsOf keeps the memories whose world-time interval held at a commit or time, the
	// superseded and expired ones included; ValidOnly keeps those still valid now
	// (PAR-PROV-02). Seed ranks by graph distance from a symbol (PAR-RCL-03).
	AsOf      string
	ValidOnly bool
	Seed      string
	// Cursor continues a previous page (next_cursor).
	Cursor string
	// NamesOnly returns ids, titles, topic, state, stale and paths only.
	NamesOnly bool
	// Render is full (default) or compact (one line per entry).
	Render string
	// MaxChars budgets the whole JSON result; 0 leaves it unbudgeted.
	MaxChars int
	// SessionID enables session-seen suppression: an entry already returned to this
	// caller's session is left out until its content, stale or state changes. At most
	// RecallMaxSessionID bytes.
	SessionID string
	// Caller is the principal recalling, for awaiting_me and the seen-set key.
	Caller string
	// Dir and RunID narrow the READ to one directory or run (WS-29b): an entry
	// confined to a key is served only inside it, and a recall naming no key is
	// served none of the confined ones. SessionID above doubles as the session key.
	Dir   string
	RunID string
	// IncludeShared makes this a cross-workspace read (WS-30e): the caller's own global
	// memories stored under another workspace join the ranking when a live grant names
	// them and their applicability HERE is verified_here on the served revision. It is
	// off by default, and the source workspaces are never caller-named: only a grant can
	// widen the read, so no request field can bind another store.
	IncludeShared bool
	// Filter holds the raw typed filters (WS-N9), `field:operator:value[,value...]`,
	// exactly as a caller sent them. validate parses them into Filters before any
	// storage work: an unknown field, an unknown operator or a malformed shape is
	// ErrInvalidInput, never a silently dropped predicate. Traffic is HTTP-only (the
	// lean tools/list schema has no room for another argument), and a filter names only
	// fields recall already matches without loading an entry.
	Filter []string
	// Filters is the parsed form validate sets from Filter; callers never set it.
	Filters []MemoryFilter
	// workspaceID is the workspace the request is served for, set once at the entry
	// point. It is the target of a shared read and the key of a cross-workspace entry,
	// and it is never decoded from a payload.
	workspaceID string
	// scopeSessionKey is the SESSION SCOPE key after the run-key trust check, which is
	// not the same value as SessionID: SessionID also drives seen-suppression and must
	// survive an untrusted-key refusal, while this field is what ScopesVisible reads.
	// scopeSessionChecked says the check ran, so an EMPTY key here means "no session key
	// admitted", not "fall back to SessionID" — an unset field means the check never ran.
	scopeSessionKey     string
	scopeSessionChecked bool
	// asOf is AsOf resolved against the repository, set while ranking.
	asOf *asOfPoint
	// Ledger is the authenticated session this recall is bound to for its
	// observability row (WS-N24). It is never decoded from a client payload; an empty
	// session records no row.
	Ledger LedgerSession `json:"-"`
}

// sessionScopeKey is the session key the scope rule reads: the checked one when the
// trust check ran, and SessionID otherwise. The two are separate because SessionID also
// drives seen-suppression, which a refusal must not disturb.
func (r RecallRequest) sessionScopeKey() string {
	if r.scopeSessionChecked {
		return strings.TrimSpace(r.scopeSessionKey)
	}
	return strings.TrimSpace(r.SessionID)
}

// Recall output budget bounds, in characters of the JSON result (Mem0's default).
const (
	RecallDefaultMaxChars = 4000
	RecallMinMaxChars     = 1000
	RecallMaxMaxChars     = 10000
)

// recallStatuses maps a status to the rank states it reads.
var recallStatuses = map[string]func(RecallRequest) []string{
	"":            servedStates,
	"promoted":    servedStates,
	"pending":     pendingStates,
	"awaiting_me": pendingStates,
}

// servedStates is served memory plus the states the include flags opt into.
func servedStates(r RecallRequest) []string {
	states := []string{govstore.RankServed}
	// an as_of reads the states a memory's interval can have closed in
	historic := r.AsOf != ""
	for _, opt := range []struct {
		on    bool
		state string
	}{{r.IncludePending, govstore.RankPending}, {r.IncludeSuperseded || historic, govstore.RankSuperseded},
		{r.ShowExpired || historic, govstore.RankExpired}, {r.IncludeMerged, govstore.RankMerged}} {
		if opt.on {
			states = append(states, opt.state)
		}
	}
	return states
}

func pendingStates(RecallRequest) []string { return []string{govstore.RankPending} }

// States is the rank states the request reads, or an error for an unknown status.
func (r RecallRequest) States() ([]string, error) {
	pick, ok := recallStatuses[r.Status]
	if !ok {
		return nil, fmt.Errorf("status %q is not promoted, pending or awaiting_me: %w", r.Status, ErrInvalidInput)
	}
	return pick(r), nil
}

// ReadsUnverified reports whether the request can return pending or merged text, which
// may be unverified and only a reviewer may read.
func (r RecallRequest) ReadsUnverified() bool {
	states, _ := r.States()
	return slices.ContainsFunc(states, func(s string) bool { return s == govstore.RankPending || s == govstore.RankMerged })
}

// validate checks the arguments that are rejected, never clamped, and normalizes the
// topic the way remember stores it.
func (r *RecallRequest) validate() error {
	if _, err := r.States(); err != nil {
		return err
	}
	if r.Subject, r.Predicate = claimSubject(r.Subject), strings.ToLower(strings.TrimSpace(r.Predicate)); r.Predicate != "" &&
		(r.Subject == "" || !govstore.ValidPredicate(r.Predicate)) {
		return fmt.Errorf("predicate %q needs a subject and must be a claim predicate: %w", r.Predicate, ErrInvalidInput)
	}
	if len(r.SessionID) > RecallMaxSessionID {
		return fmt.Errorf("session_id is longer than %d bytes: %w", RecallMaxSessionID, ErrInvalidInput)
	}
	if r.Seed = strings.TrimSpace(r.Seed); r.Seed != "" {
		if err := CheckNamePath(r.Seed); err != nil {
			return err
		}
	}
	if r.AsOf = strings.TrimSpace(r.AsOf); len(r.AsOf) > gitdiff.MaxRefLen {
		return fmt.Errorf("as_of is longer than %d bytes: %w", gitdiff.MaxRefLen, ErrInvalidInput)
	}
	// Cross-workspace reads are opt-in and need a named principal: a shared read's only
	// reach is the caller's OWN global memory, so an anonymous or open-mode request has
	// nothing to reach and asking for one is a refusal, not a silent fallback to the
	// default workspace store.
	if r.IncludeShared {
		if strings.TrimSpace(r.Caller) == "" || IsOpenModeIdentity(r.Caller) {
			return fmt.Errorf("include_shared needs a named principal: %w", ErrInvalidInput)
		}
		if strings.TrimSpace(r.workspaceID) == "" {
			return fmt.Errorf("include_shared needs the workspace the request is served for: %w", ErrInvalidInput)
		}
	}
	r.Topic = normalizeTopic(r.Topic)
	tier, err := normalizeTier(r.Tier)
	if err != nil {
		return err
	}
	r.Tier = tier
	// Typed filters are parsed and validated HERE, before ranking reads anything: an
	// unknown field/operator or a malformed filter is a refusal, never an unfiltered
	// answer (WS-N9).
	if r.Filters, err = ParseMemoryFilters(r.Filter); err != nil {
		return err
	}
	if !slices.Contains(recallRenderArgs, r.Render) {
		return fmt.Errorf("render %q is not full or compact: %w", r.Render, ErrInvalidInput)
	}
	if r.MaxChars != 0 && (r.MaxChars < RecallMinMaxChars || r.MaxChars > RecallMaxMaxChars) {
		return fmt.Errorf("max_chars %d is outside %d..%d: %w", r.MaxChars, RecallMinMaxChars, RecallMaxMaxChars, ErrInvalidInput)
	}
	for _, b := range []*string{&r.Since, &r.Until} {
		t, err := parseRecallTime(*b)
		if err != nil {
			return err
		}
		*b = t
	}
	return nil
}

// normalizeTopic is a topic as remember stores it and recall matches it: trimmed, with
// no leading or trailing "/".
func normalizeTopic(topic string) string { return strings.Trim(strings.TrimSpace(topic), "/") }

// parseRecallTime reads a since/until bound as the store's canonical time text.
func parseRecallTime(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.DateOnly} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(storeTimeLayout), nil
		}
	}
	return "", fmt.Errorf("time %q is not a date or RFC 3339 time: %w", s, ErrInvalidInput)
}

// storeTimeLayout is govstore's canonical time text: fixed width, so it orders as text.
const storeTimeLayout = "2006-01-02T15:04:05.000000000Z"

// filters are the request's entry predicates, one per given field. awaits decides
// awaiting_me (see awaitingCaller); claimed holds the entries with a claim on the
// subject.
func (r RecallRequest) filters(awaits func(govstore.RankEntry) bool, claimed map[string]bool) []func(govstore.RankEntry) bool {
	var out []func(govstore.RankEntry) bool
	add := func(given bool, f func(govstore.RankEntry) bool) {
		if given {
			out = append(out, f)
		}
	}
	add(len(r.Kinds) > 0, func(e govstore.RankEntry) bool { return slices.Contains(r.Kinds, e.Kind) })
	add(r.Tier != "", func(e govstore.RankEntry) bool { return fallbackString(e.Tier, TierDeferred) == r.Tier })
	add(len(r.Tags) > 0, func(e govstore.RankEntry) bool {
		return slices.ContainsFunc(e.Tags, func(t string) bool { return slices.Contains(r.Tags, t) })
	})
	add(r.Topic != "", func(e govstore.RankEntry) bool {
		return e.Topic == r.Topic || strings.HasPrefix(e.Topic, r.Topic+"/")
	})
	add(r.PathPrefix != "", func(e govstore.RankEntry) bool {
		return slices.ContainsFunc(e.Paths, func(p string) bool { return strings.HasPrefix(p, r.PathPrefix) })
	})
	add(r.Since != "", func(e govstore.RankEntry) bool { return e.UpdatedAt >= r.Since })
	add(r.Until != "", func(e govstore.RankEntry) bool { return e.UpdatedAt < r.Until })
	add(r.By != "", func(e govstore.RankEntry) bool {
		return strings.EqualFold(strings.TrimSpace(e.Author), strings.TrimSpace(r.By))
	})
	add(r.asOf != nil, func(e govstore.RankEntry) bool { return r.asOf.holds(e) })
	add(r.ValidOnly, func(e govstore.RankEntry) bool { return e.InvalidatedAt == "" && e.State == govstore.RankServed })
	add(r.Status == "awaiting_me", awaits)
	add(r.Subject != "", func(e govstore.RankEntry) bool { return claimed[e.ID] })
	// Typed filters (WS-N9) were parsed and validated in validate; each is a predicate
	// ANDed onto the rest, and its own in/nin list is an OR. A filter is never dropped:
	// an unsupported one already refused the call.
	for _, f := range r.Filters {
		add(true, f.Match)
	}
	// Always, and FIRST among the always-on predicates: a memory's scope decides who
	// may read it, and a private memory must not be counted in the rank signals of a
	// call it is not served in (WS-29b). A foreign shared entry was already re-checked
	// by sharedVisible inside the same view, so the scope rule is its own (global) and
	// the cross-workspace justification is the grant and applicability it passed.
	keys := scopeRequestOf(r)
	add(true, func(e govstore.RankEntry) bool {
		return ScopesVisible(e.Scope, e.ScopeKey, e.Author, r.Caller, keys)
	})
	return out
}

// awaitingCaller reports whether a pending entry awaits caller's verdict: caller
// neither wrote it nor voted on its revision and, under the owner-distinct policy on a
// peer-gated entry, it was not written under caller's owner either (RecordVote would
// refuse that vote with ErrSameOwner). An edit by a same-owner principal, or a sibling
// token's earlier vote, is refused only when the vote is cast.
func awaitingCaller(dataDir, caller string) func(govstore.RankEntry) bool {
	fresh := func(e govstore.RankEntry) bool { return !e.ByCaller && !e.VotedByCaller }
	if principalDistinctness(dataDir) != DistinctOwner {
		return fresh
	}
	owners := map[string]string{} // principal -> token-store owner, read once each
	ownerOf := func(recorded, principal string) string {
		if o := strings.TrimSpace(recorded); o != "" {
			return o
		}
		if _, ok := owners[principal]; !ok {
			owners[principal] = PrincipalOwner(dataDir, principal)
		}
		return owners[principal]
	}
	mine := ownerOf("", caller)
	return func(e govstore.RankEntry) bool {
		return fresh(e) && (e.RequiredVerifications <= 1 || !sameOwner(ownerOf(e.AuthorOwner, e.Author), mine))
	}
}

// RecallWith runs one recall. Content is bound to the exact revision whose metadata was
// ranked: a concurrent edit between the metadata pass and the content load yields a
// digest mismatch, and the whole recall is retried against the new state. If the store
// keeps moving, mismatched entries are withheld (fail closed) and counted.
func RecallWith(ctx context.Context, dataDir, workspaceID string, req RecallRequest) (map[string]any, error) {
	if err := validateSafeID("workspace", workspaceID); err != nil {
		return nil, err
	}
	req.workspaceID = workspaceID
	if err := req.validate(); err != nil {
		return nil, err
	}
	// The reader's narrowing keys pass the same operator setting a write's do, here on
	// the READ path: a key arrives in the request, so an unlisted principal naming an
	// earlier run's id must not read that run's memory (WS-29b round 4, r4-2). An
	// untrusted key narrows by nothing, so the answer is the workspace's and no confined
	// entry is in it.
	//
	// RunID is written straight back. The SESSION key is not: SessionID also drives
	// seen-suppression and has to survive a refusal, so the checked value lands in
	// scopeSessionKey, which is the only key ScopesVisible and the ranking read.
	if keys, dropped := dropUntrustedRunKey(dataDir, workspaceID, req.Caller, scopeRequestOf(req)); dropped {
		req.RunID = keys.RunID
		req.scopeSessionKey, req.scopeSessionChecked = keys.SessionID, true
	}
	var res map[string]any
	var page recallPage
	for attempt := 1; attempt <= recallConsistencyAttempts; attempt++ {
		var mismatched int
		var err error
		res, page, mismatched, err = recallOnce(ctx, dataDir, workspaceID, req)
		if err != nil {
			return nil, err
		}
		res["consistency_attempts"] = attempt
		if mismatched == 0 {
			break
		}
		res["consistency_withheld"] = mismatched
	}
	out, ev := finishRecall(ctx, dataDir, workspaceID, req, res, page)
	// one metadata-only ledger row per recall, after the final selection and budget:
	// a failed recall returned above and writes none, and a request without a session
	// (a direct caller, read-only mode) writes none either.
	if req.Ledger.Session != "" {
		recordRecallEvent(dataDir, req.Ledger, workspaceID, ev)
	}
	return out, nil
}

// recallConsistencyAttempts bounds how often recall re-reads when content changed
// under it before withholding the mismatched entries.
const recallConsistencyAttempts = 3

type scoredEntry struct {
	entry   ContextEntry
	rank    govstore.RankEntry
	details ScoreDetails
	// shift moves the sort key off details.Total: diversification's pick order (WS-28).
	shift float64
	// withheld: the entry changed between ranking and loading, so it is not returned.
	withheld bool
}

// sortByScore orders by score, then the newest first, then by id: a total order, so
// ranking and pagination are deterministic.
func sortByScore(s []scoredEntry) {
	sort.SliceStable(s, func(a, b int) bool {
		x, y := s[a], s[b]
		if kx, ky := x.details.Total+x.shift, y.details.Total+y.shift; kx != ky {
			return kx > ky
		}
		if x.rank.UpdatedAt != y.rank.UpdatedAt {
			return x.rank.UpdatedAt > y.rank.UpdatedAt
		}
		return x.rank.ID < y.rank.ID
	})
}

// recallRanking is the ranked, filtered and relevance-gated view one recall pass pages.
type recallRanking struct {
	ranked    []scoredEntry
	hasSignal bool
	// read counts the entries read in the request's states, before filters and gating.
	read int
	// dropped are the ids an explicit query/path signal put below the relevance gate, so
	// they were never candidates (the observability event's relevance reason), in the
	// order the event lists them (closest to the gate first); droppedN counts them all.
	dropped  []string
	droppedN int
	// seed reports the graph walk of recall(seed=), nil without one.
	seed map[string]any
}

// rankRecall reads the ranking view in the request's states, filters it, and scores
// every entry (content-free); the stale penalty is left to the candidate window.
func rankRecall(ctx context.Context, dataDir, workspaceID string, req RecallRequest) (recallRanking, error) {
	states, err := req.States()
	if err != nil {
		return recallRanking{}, err
	}
	qtokens := memoryTokens(req.Query)
	// path signal: explicit query paths, else the files currently being worked on.
	// Explicit query/paths gate relevance; with neither, the current working changes
	// only boost matching memories so a dirty tree still yields recency top-N.
	focus := cleanPaths(req.Paths)
	explicit := req.Query != "" || len(focus) > 0 || req.Seed != ""
	// One working-change read carries both implicit signals: the changed paths that
	// boost matching memory and the first changed symbol a queryless recall seeds from
	// (PAR-RCL-03). It is one changetrack child, not one per signal.
	var change workingChange
	if !explicit {
		change = recallWorkingChanges(ctx, dataDir, workspaceID)
		focus = change.files
	}
	if req.AsOf != "" {
		point, err := resolveAsOf(ctx, contextRoot(dataDir, workspaceID), req.AsOf)
		if err != nil {
			return recallRanking{}, err
		}
		req.asOf = &point
	}
	var hood seedHood
	// seed source: an explicit seed symbol, else, when no query or paths are given, the
	// symbols the working tree changed (PAR-RCL-03: with no query the seed comes from
	// the changed symbols, so a dirty tree ranks memory near what it just touched).
	seedName := req.Seed
	if seedName == "" && !explicit {
		seedName = change.seed
	}
	if seedName != "" {
		hood, err = seedNeighbours(ctx, dataDir, workspaceID, seedName)
		if err == nil && !hood.Found && req.Seed == "" && change.seedPlain != "" {
			// an implicit member seed whose container impact could not check (no
			// HAS_METHOD or HAS_PROPERTY edge reaches it): walk it by kind and name
			if plain, perr := seedNeighbours(ctx, dataDir, workspaceID, change.seedPlain); perr == nil && plain.Found {
				hood, seedName = plain, change.seedPlain
			}
		}
		if err != nil {
			if req.Seed != "" {
				return recallRanking{}, fmt.Errorf("seed %q: %w", req.Seed, err)
			}
			// an implicit seed that cannot be walked leaves the ranking as if it named
			// none: a dirty tree that cannot resolve its changed symbols still yields
			// recency top-N, it does not fail the recall
			hood = seedHood{Files: map[string]int{}, Symbols: map[string]int{}}
			seedName = ""
		}
	}
	var ranking []govstore.RankEntry
	var distances map[string]int
	var bm25, boosts, echoBM25 map[string]float64
	var boostWhy map[string][]string
	var claimed map[string]bool
	// Echo-proof recall (WS-N7, opt-in): when the data dir enables it and the caller
	// names a session, discount the part of the bm25 that comes from that session's OWN
	// earlier query terms. echoArgs is the term set the discount may subtract; it is
	// empty for an identical repeat, so that repeat ranks like a fresh session. It holds
	// the original scored terms (recallQueryTerms, what MemoryScores is given) and compares
	// them by govstore.Stem, so a stemming variant of a repeat is a repeat and no term is
	// beyond ftsQuery's limit.
	echoKey, hasEchoKey := recallEchoKey(workspaceID, req.Caller, req.sessionScopeKey())
	echoOn := len(qtokens) > 0 && hasEchoKey && echoDiscountEnabled(dataDir)
	qterms := recallQueryTerms(req.Query)
	var echoArgs []string
	if echoOn {
		echoArgs = recallEcho.echoTokens(echoKey, hasEchoKey, qterms)
	}
	err = memoryView(ctx, dataDir, workspaceID, func(r govstore.Reader) error {
		var err error
		if ranking, err = r.Ranking(ctx, govstore.RankQuery{WorkspaceID: workspaceID, States: states, Caller: req.Caller,
			ScopeDir: req.Dir, ScopeRunID: req.RunID, ScopeSessionID: req.sessionScopeKey(),
			IncludeShared: req.IncludeShared}); err != nil {
			return err
		}
		if req.IncludeShared {
			// the store admitted only the foreign rows a grant and a fresh recheck can
			// justify; re-check them here, inside the same view, before any of them is
			// scored or rendered (WS-30e's second half of the same rule). The states are
			// the ones the request reads, so the Go half refuses a foreign row outside
			// them for the same reason the SQL filter does.
			if ranking, err = sharedVisible(ctx, r, sharedRead{target: workspaceID, caller: req.Caller, states: states}, ranking); err != nil {
				return err
			}
		}
		if len(qtokens) > 0 {
			if bm25, err = r.MemoryScores(ctx, workspaceID, strings.Join(qterms, " ")); err != nil {
				return err
			}
			if req.IncludeShared {
				// a foreign entry is NOT in this workspace's FTS index, so its text score
				// must be read under the shared predicate and merged in (WS-30e); the two
				// keys are disjoint because a row belongs to one workspace
				shared, err := r.MemoryScoresShared(ctx, workspaceID, req.Caller, strings.Join(qterms, " "))
				if err != nil {
					return err
				}
				for id, v := range shared {
					bm25[id] = v
				}
			}
		}
		if len(echoArgs) > 0 {
			// score every echo key: MemoryScores keeps only its first 32 terms, so a
			// larger set is summed one batch at a time
			echoBM25 = map[string]float64{}
			for _, batch := range echoBatches(echoArgs) {
				part, err := r.MemoryScores(ctx, workspaceID, strings.Join(batch, " "))
				if err != nil {
					return err
				}
				for id, v := range part {
					echoBM25[id] += v
				}
			}
		}
		if boosts, boostWhy, err = queryAnchorBoosts(ctx, r, readableAnchors(workspaceID, req.ReadsUnverified()), req.Query, focus); err != nil {
			return err
		}
		if req.Subject != "" {
			claimed, err = claimedEntries(ctx, r, workspaceID, req.Subject, req.Predicate)
		}
		if err == nil && hood.Found {
			distances, err = memoryDistances(ctx, r, workspaceID, hood)
		}
		return err
	})
	if err != nil {
		return recallRanking{}, err
	}
	hasSignal := explicit && (len(qtokens) > 0 || len(focus) > 0 || req.Seed != "")
	var awaits func(govstore.RankEntry) bool
	if req.Status == "awaiting_me" {
		awaits = awaitingCaller(dataDir, req.Caller)
	}
	filters := req.filters(awaits, claimed)
	read := len(ranking)
	// the signals are scaled over what the caller can see: an entry in another state,
	// or filtered out, never sets the bm25 scale or the recency origin
	visible := slices.DeleteFunc(ranking, func(e govstore.RankEntry) bool {
		return slices.ContainsFunc(filters, func(keep func(govstore.RankEntry) bool) bool { return !keep(e) })
	})
	sig := newRecallSignals(visible, bm25, focus, workspaceID)
	sig.anchorBoost, sig.anchorWhy, sig.graph = boosts, boostWhy, distances
	sig.echo = echoShares(bm25, echoBM25)
	var dropped []droppedID
	var droppedN int
	out := recallRanking{hasSignal: hasSignal, read: read, ranked: make([]scoredEntry, 0, len(visible))}
	if seedName != "" {
		out.seed = map[string]any{"symbol": seedName, "found": hood.Found, "neighbourhood_files": len(hood.Files),
			"memories_near": len(distances), "max_hops": seedHops}
		if req.Seed == "" {
			out.seed["implicit"] = true // seeded from the changed symbols, not a caller's seed=
		}
	}
	for _, e := range visible {
		d := sig.score(e)
		// explicit query/paths gate relevance: irrelevant memory is dropped.
		// Implicit working-change focus only adds to the score. The echo discount is not
		// part of relevance: it lowers a match's weight, it does not unmatch it, and the
		// same gate on a fresh session must admit the same entries.
		if hasSignal && d.relevance() < minRelevance {
			// the ids are collected only for a bound session's observability row, each with
			// its relevance so the cap keeps the entries that came CLOSEST to the gate (an
			// operator asking "what nearly matched" wants those, not an arbitrary prefix)
			if req.Ledger.Session != "" {
				dropped = append(dropped, droppedID{id: e.ID, relevance: d.relevance()})
				droppedN++
			}
			continue
		}
		out.ranked = append(out.ranked, scoredEntry{entry: ContextEntry{ID: e.ID, UpdatedAt: e.UpdatedAt, ContentDigest: e.ContentDigest}, rank: e, details: d})
	}
	sortByScore(out.ranked)
	if seedName != "" {
		diversify(out.ranked)
	}
	// only a passed ranking remembers the query: a refused or empty-term recall is not a
	// query this session asked, and recording it after ranking keeps this call's own
	// echoes out of its discount.
	if echoOn {
		recallEcho.record(echoKey, hasEchoKey, qterms)
	}
	out.dropped, out.droppedN = recallDroppedIDs(dropped, droppedN), droppedN
	return out, nil
}

// droppedID is one entry the relevance gate removed, with the relevance that failed it.
type droppedID struct {
	id        string
	relevance float64
}

// recallDroppedIDs returns the ids to list for the observability event: the first
// recallEventMaxIDs of the drops ordered by relevance, closest to the gate first, so a
// capped list names the entries that nearly matched rather than an arbitrary prefix of
// the ranking view. Ties keep ranking order (slices.SortStableFunc), so the list is
// deterministic across calls.
func recallDroppedIDs(dropped []droppedID, total int) []string {
	if total == 0 {
		return nil
	}
	sorted := slices.Clone(dropped)
	slices.SortStableFunc(sorted, func(a, b droppedID) int { return cmp.Compare(b.relevance, a.relevance) })
	out := make([]string, 0, min(len(sorted), recallEventMaxIDs))
	for _, d := range sorted[:min(len(sorted), recallEventMaxIDs)] {
		out = append(out, d.id)
	}
	return out
}

// recallOnce is one ranked-recall pass. It reports how many candidates changed between
// ranking and loading (their revision or rank state moved); those are flagged withheld
// and never returned, and the caller retries while it has attempts left.
func recallOnce(ctx context.Context, dataDir, workspaceID string, req RecallRequest) (map[string]any, recallPage, int, error) {
	// metadata-first: rank on the lean ranking view (no content, no vote rows), so
	// recall's reads and allocation don't scale with content size; full state and
	// content are loaded only for the bounded candidate window below (XM-PRO-010).
	rk, err := rankRecall(ctx, dataDir, workspaceID, req)
	if err != nil {
		return nil, recallPage{}, 0, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultRecallLimit
	}
	cur, err := req.decodeCursor(workspaceID)
	if err != nil {
		return nil, recallPage{}, 0, err
	}
	if cur.offset > len(rk.ranked) {
		return nil, recallPage{}, 0, fmt.Errorf("cursor offset %d is past the %d ranked entries (memory changed since that page); recall again without cursor: %w",
			cur.offset, len(rk.ranked), ErrInvalidInput)
	}
	if cur.block == 0 {
		cur.block = recallCandidateWindow(limit) // the first page fixes the block size for every later page
	}
	// Load a BOUNDED window: the whole blocks the page may scan, so recall I/O is
	// O(block + limit) whatever the offset or history size.
	span := pageSpan(cur, limit, len(rk.ranked))
	candidates := slices.Clone(rk.ranked[span.lo:span.hi])
	if recallBeforeContentLoad != nil {
		recallBeforeContentLoad()
	}
	mismatched, claims, err := loadCandidates(ctx, dataDir, workspaceID, candidates)
	if err != nil {
		return nil, recallPage{}, 0, err
	}
	// drift-check ONLY the window; apply the stale penalty, then re-rank each block. A
	// FOREIGN shared entry's path anchors name files in ITS OWN repository, so hashing
	// them against this workspace's root would flag every one of them stale; it keeps
	// the drift its own store already recorded (markPersistedStale) and nothing more.
	root := contextRoot(dataDir, workspaceID)
	driftChecked := 0
	for i := range candidates {
		c := &candidates[i]
		if c.rank.Workspace == "" || c.rank.Workspace == workspaceID {
			computeStaleness(root, &c.entry)
			// a foreign shared entry was never hashed here, so it is not a check that
			// happened and must not be counted as one
			driftChecked++
		}
		markPersistedStale(&c.entry)
		c.details.stale(c.entry.StalePaths)
	}
	for i := 0; i < len(candidates); i += cur.block {
		sortByScore(candidates[i:min(len(candidates), i+cur.block)])
	}

	requireMulti, threshold := contextDefaults(dataDir)
	res := map[string]any{
		"workspace_id":           workspaceID,
		"query":                  req.Query,
		"status":                 fallbackString(req.Status, "promoted"),
		"ranked":                 rk.hasSignal,
		"bounded":                true,
		"limit":                  limit,
		"require_multi_agent":    requireMulti,
		"verification_threshold": threshold,
		"total_active":           rk.read,
		"active_count":           rk.read,
		"total_matches":          len(rk.ranked),
		"drift_checked":          driftChecked, // the candidates whose tree was actually hashed (a foreign shared row is not)
		"generated_at":           nowUTC(),
	}
	if len(rk.seed) > 0 {
		res["seed"] = rk.seed
	}
	if req.AsOf != "" {
		res["as_of"] = req.AsOf
	}
	return res, recallPage{candidates: candidates, span: span, cursor: cur, limit: limit, total: len(rk.ranked),
		claims: claims, dropped: rk.dropped, droppedN: rk.droppedN, target: workspaceID}, mismatched, nil
}

// recallSpan is the part of a ranking one page reads: it loads [lo, hi) and scans
// positions [offset, end) for the page's entries.
type recallSpan struct{ lo, hi, offset, end int }

// pageSpan covers the positions a page scans (limit entries, with room to skip what
// the session was already shown) with whole blocks. The stale penalty re-orders an
// entry only within its block, so every block is loaded whole and the order of the
// ranking does not depend on which page reads it: pages never repeat or skip an entry.
func pageSpan(cur recallCursor, limit, total int) recallSpan {
	if cur.offset >= total {
		return recallSpan{lo: total, hi: total, offset: total, end: total}
	}
	end := min(total, cur.offset+max(cur.block, recallCandidateWindow(limit)))
	return recallSpan{
		lo: cur.offset / cur.block * cur.block, hi: min(total, (end+cur.block-1)/cur.block*cur.block),
		offset: cur.offset, end: end,
	}
}

// loadCandidates replaces each ranked candidate with its full state and content, read
// in one snapshot. Content is bound to the revision the candidate was ranked with: a
// candidate that left its rank state, or now carries another revision, is mismatched,
// flagged withheld and left without content. It returns how many were mismatched, and
// the candidates' claims for the conflict tiers.
func loadCandidates(ctx context.Context, dataDir, workspaceID string, candidates []scoredEntry) (int, map[string][]govstore.Claim, error) {
	if len(candidates) == 0 {
		return 0, nil, nil
	}
	loaded := map[string]ContextEntry{}
	var claims map[string][]govstore.Claim
	err := memoryView(ctx, dataDir, workspaceID, func(r govstore.Reader) error {
		bound := make([]govstore.Entry, 0, len(candidates))
		ranked := map[string]string{}
		now := time.Now()
		for _, c := range candidates {
			e, err := r.GetEntry(ctx, c.entry.ID)
			if err != nil {
				return err
			}
			if e.RankState(now) == c.rank.State && e.ContentDigest == c.entry.ContentDigest {
				bound = append(bound, e)
				ranked[e.ID] = c.entry.ContentDigest
			}
		}
		full, err := projectEntries(ctx, r, bound)
		if err != nil {
			return err
		}
		for i := range full {
			full[i].ContentDigest = ranked[full[i].ID]
		}
		withContent, _, err := attachContent(ctx, r, full)
		for _, e := range withContent {
			loaded[e.ID] = e
		}
		if err != nil {
			return err
		}
		claims, err = r.ClaimsFor(ctx, slices.Collect(maps.Keys(loaded)))
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	mismatched := 0
	for i := range candidates {
		c := &candidates[i]
		e, ok := loaded[c.entry.ID]
		if !ok {
			mismatched++
			c.withheld = true
			continue
		}
		c.entry = e
	}
	return mismatched, claims, nil
}

// stalenessChecks counts drift checks that hash referenced files — a test hook for
// asserting that grounding/recall drift work is bounded, not O(promoted history).
var stalenessChecks atomic.Int64

// defaultRecallLimit is the top-N returned when the caller passes no limit.
const defaultRecallLimit = 8

// workingChange is what one working-change read reports that recall uses: the changed
// paths that focus the ranking, and the first changed symbol a queryless recall seeds
// from. Both come from ONE `changetrack working-changes` result, so a queryless recall
// spawns no second core child for the seed.
type workingChange struct {
	files []string
	// seed is the changed symbol a queryless recall walks from: a UID when its kind has
	// an index label (so impact resolves it unambiguously), else the plain name path.
	// When the tree only removed symbols from a file that still exists, it is that
	// file's path, which impact resolves to the file.
	seed string
	// seedPlain is the seed's container-free UID when seed qualifies a member by its
	// container, else empty: recall walks it when impact does not find the qualified
	// form (a container the resolver links to no HAS_METHOD or HAS_PROPERTY edge).
	seedPlain string
}

// recallWorkingChanges reads the working tree's changes for a recall that names no
// query, paths or seed. A variable so tests can fix the working-tree state without a
// core.
var recallWorkingChanges = currentWorkingChanges

// currentWorkingChanges reads the working-change pass once and decodes both signals. A
// tree with no change, or a list that cannot be read, contributes nothing: the caller
// then ranks as it did before.
func currentWorkingChanges(ctx context.Context, dataDir, workspaceID string) workingChange {
	raw, err := WorkspaceWorkingChangesCtx(ctx, dataDir, workspaceID)
	if err != nil {
		return workingChange{}
	}
	return decodeWorkingChange(raw)
}

// decodeWorkingChange reads the changed paths and the seed symbol of a `changetrack
// working-changes` result. The core serialises a dirty symbol as {path, symbol,
// qualified_name, kind, change, contract_break} (rust-core/src/changetrack.rs,
// DirtySymbol); there is no `name` key, so the symbol is read from `symbol`. A
// contract-break symbol is preferred, because a signature change is the change most
// likely to have moved the memory near it. A cosmetic change (a comment, docstring or
// layout edit) seeds nothing, as it seeds no impact walk. Nor does a removed symbol (a
// function deleted from a file, or any symbol of a deleted file): impact first brings
// the code index to the working tree, where the symbol no longer exists, so it would
// seed a walk that finds nothing while a living changed symbol goes unused. When no
// living symbol changed but symbols were removed from a file the tree still has (a
// modified file), that file's path seeds the walk: main seeded such a file's first
// remaining symbol, as its file-granular pass listed every symbol of a changed file.
func decodeWorkingChange(raw json.RawMessage) workingChange {
	var cs struct {
		ChangedFiles []struct {
			Path   string `json:"path"`
			Change string `json:"change"`
		} `json:"changed_files"`
		DirtySymbols []struct {
			Path          string `json:"path"`
			Symbol        string `json:"symbol"`
			QualifiedName string `json:"qualified_name"`
			Kind          string `json:"kind"`
			Change        string `json:"change"`
			ContractBreak bool   `json:"contract_break"`
		} `json:"dirty_symbols"`
	}
	if json.Unmarshal(raw, &cs) != nil {
		return workingChange{}
	}
	change := workingChange{files: make([]string, 0, len(cs.ChangedFiles))}
	modified := map[string]bool{}
	for _, f := range cs.ChangedFiles {
		if f.Path != "" {
			change.files = append(change.files, f.Path)
			modified[f.Path] = f.Change == "modified"
		}
	}
	var first, broken seedTarget
	var removedFrom string
	for _, s := range cs.DirtySymbols {
		if s.Path == "" || strings.TrimSpace(s.Symbol) == "" || s.Change == "cosmetic" {
			continue
		}
		if s.Change == "removed" {
			if removedFrom == "" && modified[s.Path] {
				removedFrom = s.Path
			}
			continue
		}
		target := changedSeed(s.Path, s.Symbol, s.QualifiedName, s.Kind)
		if first.uid == "" {
			first = target
		}
		if s.ContractBreak {
			broken = target
			break
		}
	}
	pick := broken
	if pick.uid == "" {
		pick = first
	}
	change.seed, change.seedPlain = pick.uid, pick.plain
	if change.seed == "" {
		change.seed = removedFrom
	}
	return change
}

// seedTarget is a changed symbol's seed: its UID, and, when the UID qualifies a member
// by its container, the container-free form.
type seedTarget struct{ uid, plain string }

// changedSeedTarget qualifies a dirty symbol by its path so impact resolves the exact
// declaration: the UID form `Label:path:name` (impact's uid lookup) when the kind is a
// code-index label. changetrack reports the index's own kind labels and the dotted
// qualified name (C-HUNKGROUND). The lookup reads everything before the name's last dot
// as the container and accepts it only through a HAS_METHOD or HAS_PROPERTY edge
// (rust-core/src/index/reader.rs lookup_uid), which only methods, constructors and
// properties have: so a member is qualified by its container, and every other symbol
// (a function in a Rust `mod tests`, a nested class, an enum variant, a namespace
// function) by its plain name, as is a name the extractor shortened (`~hash.name`). A
// legacy lower-case kind (an older core: function, method, class) maps to its label,
// and any other kind (the legacy `type`, which covers several index kinds) falls back
// to the plain name, which impact resolves by name.
//
// The resolver writes those edges only for the languages it owns
// (rust-core/src/index/resolve/scope.rs FAMILIES), so a member of any other language
// (C++, C#, PHP, Ruby, Kotlin, Swift, C) goes by its plain name too, as on main: impact
// then matches it by kind and name in its file. Within an owned language a container
// that is not a type the resolver recognises (an object literal) has no edge either;
// that case is not known from the path, so the decode also keeps the plain form, which
// recall walks when impact does not find the qualified one.
func changedSeedTarget(path, symbol, qualifiedName, kind string) string {
	return changedSeed(path, symbol, qualifiedName, kind).uid
}

func changedSeed(path, symbol, qualifiedName, kind string) seedTarget {
	name := strings.TrimSpace(symbol)
	label, ok := legacySeedKinds[kind]
	if !ok && indexSymbolLabels[kind] {
		label, ok = kind, true
	}
	if !ok {
		return seedTarget{uid: name}
	}
	plain := label + ":" + path + ":" + name
	q := strings.TrimSpace(qualifiedName)
	if q == "" || q == name || !memberSeedLabels[label] || strings.Contains(q, "~") || !resolverOwnsPath(path) {
		return seedTarget{uid: plain}
	}
	return seedTarget{uid: label + ":" + path + ":" + q, plain: plain}
}

// memberSeedLabels are the index labels whose container impact's uid lookup can check:
// the members the resolver links to their type by HAS_METHOD or HAS_PROPERTY
// (rust-core/src/index/resolve/emit.rs member_kind).
var memberSeedLabels = map[string]bool{"Method": true, "Constructor": true, "Property": true}

// resolverOwnedExtensions are the file extensions of the languages whose files the
// resolver links (rust-core/src/index/resolve/scope.rs FAMILIES: go, typescript, tsx,
// javascript, rust, python, java; their extensions from rust-core/src/index/lang).
// TestResolverOwnedExtensionsMirrorTheResolversFamilies pins it to those sources.
var resolverOwnedExtensions = map[string]bool{
	"go": true, "ts": true, "mts": true, "cts": true, "tsx": true, "js": true, "jsx": true,
	"mjs": true, "cjs": true, "rs": true, "py": true, "pyi": true, "java": true,
}

// resolverOwnsPath reports whether the resolver links the symbols of the file at path.
// The extension is compared lower-cased, as the core's Lang::for_path compares it.
func resolverOwnsPath(p string) bool {
	base := p[strings.LastIndexByte(p, '/')+1:]
	dot := strings.LastIndexByte(base, '.')
	return dot > 0 && resolverOwnedExtensions[strings.ToLower(base[dot+1:])]
}

// indexSymbolLabels are the code index's symbol kind labels (SymbolFact.kind in
// rust-core/src/index/facts.rs), the labels impact's UID lookup compares.
var indexSymbolLabels = map[string]bool{
	"Function": true, "Method": true, "Constructor": true, "Class": true, "Struct": true,
	"Enum": true, "Interface": true, "Trait": true, "TypeAlias": true, "Union": true,
	"Namespace": true, "Module": true, "Impl": true, "Property": true, "Const": true,
	"Variable": true, "EnumMember": true, "Macro": true,
}

// legacySeedKinds maps the legacy kinds an older core reported to the index label.
var legacySeedKinds = map[string]string{
	"function": "Function",
	"method":   "Method",
	"class":    "Class",
}

// recallBeforeContentLoad is a test seam that runs between recall's metadata ranking
// and its content load, so a concurrent update can be interleaved deterministically.
var recallBeforeContentLoad func()

// recallCandidateWindow bounds how many top-ranked entries get drift-checked on a
// recall, so the check is O(window) not O(history). A few × limit gives the stale
// penalty room to re-order without dropping a result it would have returned.
const recallCandidateFloor = 16

func recallCandidateWindow(limit int) int {
	return max(limit*4, recallCandidateFloor)
}

// memoryTokenizeCalls counts full-text tokenizations of memory content — a test
// hook to assert recall is metadata-first (it should not grow with promoted-history
// size once entries carry precomputed SearchTokens). Not used in production logic.
var memoryTokenizeCalls atomic.Int64

// memoryTokens lowercases and splits text into a set of word tokens for matching.
func memoryTokens(text string) map[string]struct{} {
	memoryTokenizeCalls.Add(1)
	out := map[string]struct{}{}
	for _, tok := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !(r == '_' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	}) {
		if len(tok) >= 3 {
			out[tok] = struct{}{}
		}
	}
	return out
}

// memoryTokenList is memoryTokens as a deduplicated slice, for persisting an entry's
// precomputed SearchTokens.
func memoryTokenList(text string) []string {
	set := memoryTokens(text)
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}
