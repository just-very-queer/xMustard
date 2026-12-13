package mcpserver

import "strconv"

// maxRecallLimit mirrors the API's cap on GET context/active (maxRecallLimit in
// cmd/xmustard-api); larger values are rejected here instead of clamped there.
const maxRecallLimit = 50

// The recall output budget (WS-20), duplicated from workspaceops so the shim does not
// link the memory store; a test keeps them equal. The MCP tool always budgets.
const (
	recallDefaultMaxChars = 4000
	recallMinMaxChars     = 1000
	recallMaxMaxChars     = 10000
	// recallMaxSessionID is session_id's bound (workspaceops.RecallMaxSessionID bytes;
	// maxLength counts characters, so a longer multi-byte id is refused by the API).
	recallMaxSessionID = 128
	// recallMaxFilterList bounds the whole semicolon-separated `filter` list value. The
	// route reads at most 16 filters of 512 bytes each (workspaceops), so 16 KiB is
	// comfortably above the largest legal list (16*512 plus separators) and refuses an
	// over-long one before the call.
	recallMaxFilterList = 16384
)

// recallQueryArgs are the recall arguments that travel as query parameters under
// their own names.
var recallQueryArgs = []string{"paths", "limit", "entry_id", "history", "explain", "kind", "tier", "tags", "topic",
	"path_prefix", "since", "until", "by", "status", "include_pending", "include_superseded", "show_expired",
	"include_merged", "subject", "predicate", "as_of", "valid_only", "seed", "cursor", "names_only", "render", "session_id", "source", "agent", "conversation"}

var recallTool = &Tool{
	Name:        "recall",
	Description: "Shared memory RANKED by query/paths (BM25+path+trust+recency+feedback); non-matches dropped (terms >=3 chars). No args: top-N by working-tree overlap, then recency. verification_mode: peer_verified|single_agent|self_asserted_open_mode (no auth/quorum). conflicts: claim/contradiction/path overlap.",
	Args: []Arg{
		workspaceArg,
		{Name: "q", Type: typeString, Desc: "task query to rank memories by"},
		{Name: "paths", Type: typeString, Desc: "comma-separated repo-relative files to focus on"},
		{Name: "limit", Type: typeInteger, Min: 1, Max: maxRecallLimit, Desc: "max memories (default 8)"},
	},
	// Fetch by id (WS-19A), and filters, the verification queue, disclosure and the
	// output budget (WS-20): listed only in the full schema profile, documented at
	// DocsURI.
	Advanced: []Arg{
		{Name: "entry_id", Type: typeString, Desc: "fetch one entry, any state"},
		{Name: "history", Type: typeBoolean, Desc: "with entry_id: revisions, events (verifier)"},
		{Name: "status", Type: typeString, Enum: []string{"promoted", "pending", "awaiting_me"}},
		{Name: "include_pending", Type: typeBoolean},
		{Name: "include_superseded", Type: typeBoolean},
		{Name: "show_expired", Type: typeBoolean},
		{Name: "include_merged", Type: typeBoolean},
		{Name: "subject", Type: typeString, MaxLen: 256},
		{Name: "predicate", Type: typeString},
		{Name: "as_of", Type: typeString, MaxLen: 256},
		{Name: "valid_only", Type: typeBoolean},
		{Name: "seed", Type: typeString, MaxLen: maxPathArg},
		{Name: "kind", Type: typeString, List: true, MaxLen: 512},
		{Name: "tier", Type: typeString, Enum: []string{"core", "deferred"}},
		{Name: "tags", Type: typeString, List: true, MaxLen: 1024},
		{Name: "topic", Type: typeString},
		{Name: "path_prefix", Type: typeString},
		{Name: "since", Type: typeString},
		{Name: "until", Type: typeString},
		{Name: "by", Type: typeString},
		{Name: "explain", Type: typeBoolean},
		{Name: "names_only", Type: typeBoolean},
		{Name: "render", Type: typeString, Enum: []string{"full", "compact"}},
		{Name: "max_chars", Type: typeInteger, Min: recallMinMaxChars, Max: recallMaxMaxChars},
		{Name: "cursor", Type: typeString},
		{Name: "session_id", Type: typeString, MaxLen: recallMaxSessionID},
		// WS-34: search past session transcripts instead of memory.
		{Name: "source", Type: typeString, Enum: []string{"sessions"}, Desc: "past session transcripts"},
		{Name: "agent", Type: typeString, MaxLen: 64},
		{Name: "conversation", Type: typeString, MaxLen: 256},
		// Typed filters (WS-N9): repeatable `filter=field:operator:value[,value...]`.
		// Advanced, so the lean schema costs nothing; it travels as one query parameter
		// per filter, and the route refuses an unknown field/operator rather than dropping
		// it. Sep is ";" because a filter's own value list is comma-separated: several
		// filters are semicolon-separated, and each keeps its commas (argQueryRepeated).
		{Name: "filter", Type: typeString, List: true, Sep: ";", MaxLen: recallMaxFilterList,
			Desc: "field:operator:value; filters ';'-separated: eq|ne|in|nin on kind, tag, topic, path, by, tier"},
	},
	Doc: "Filters combine with AND across arguments and OR within a list. `filter` (Advanced) adds a typed predicate " +
		"`field:operator:value[,value...]`: the operator is the closed `eq|ne|in|nin` and the field is `kind`, `topic`, " +
		"`by`, `tier` (scalars) or `tag`, `path` (the entry's declared lists); several filters are separated by `;` " +
		"(e.g. `filter=kind:eq:decision;tag:in:security,perf`), and each keeps its own comma-separated value list. An " +
		"unknown field or operator, a malformed filter or an unknown `tier` value is a 400, never a dropped predicate. " +
		"`status`: promoted (default), " +
		"pending (the verification queue) or awaiting_me (pending entries you neither authored nor voted on); " +
		"pending entries are labelled trust=unverified with votes_needed, and reading them needs the verifier or " +
		"human-approver role. `include_pending`, `include_superseded` and `show_expired` add those states to " +
		"promoted memory; `include_merged` adds memories merged into another as its duplicate (verify " +
		"`duplicate_of`), which may be unverified and so needs the same roles as pending. `subject` keeps " +
		"memories with a structured claim on it (see remember's `claims`), `predicate` one kind of claim. " +
		"`as_of` (a commit or an RFC 3339 time) keeps the memories whose validity interval (`valid_from` to `invalidated_at`, " +
		"each with its commit, ancestry decided by git and cached) held then, including memories since superseded or expired; " +
		"`valid_only` keeps only those still valid now. `seed` (a symbol name path or UID) ranks the served memories anchored " +
		"within 3 hops of it in the code graph, each earning 1/(1+hops) (`score_details.graph_distance`), and reorders the best " +
		"100 for diversity; `seed` reports the walk (with no query, paths or seed, the first symbol the working tree changed seeds it). " +
		"An entry whose `references` relation or prose entry id names a retired, replaced or purged memory carries `refs_stale`: " +
		"the reference, its target's state and up to five served candidates it may have meant. A memory a change reached carries `needs_reverify`, `stale_since` and " +
		"`stale_anchors`; ground lists them as `at_risk_memories`, and a distinct verifier's approval re-baselines and clears one. " +
		"`kind` is one of remember's kinds; `tier` keeps core or deferred memory. `topic` matches the topic and every topic under it (a/b " +
		"matches a/b/c). `path_prefix` keeps entries with a path under it. `since` and `until` bound updated_at " +
		"(a UTC date or RFC 3339 time; until is exclusive). `by` keeps one author's entries. `explain` adds " +
		"score_details (bm25, path, anchor, trust, recency, feedback, stale_penalty, total, reasons); the anchor " +
		"signal also counts the paths, symbols, commands, env keys and error codes the query names, each worth " +
		"0.5/(1+0.001(n-1)^2) where n memories share it. `conflicts` are advisory, labeled by tier: 1 `claim`, " +
		"2 `contradiction` (a shared file, most words in common, different numbers, versions or commands, or " +
		"one-sided negation), 3 `path_overlap`. " +
		"`names_only` returns id, title, topic, state, stale and paths; `render=compact` one line per entry; " +
		"fetch the full entry with `entry_id`. `max_chars` budgets the whole result (default 4000): entries " +
		"that do not fit are left out, the last one may come back with content_truncated, and output_budget " +
		"reports what was cut. `cursor` takes next_cursor to continue with the same filters (it is signed: an " +
		"edited cursor, another query's, or one from before an API restart is rejected); omitted counts the ranked " +
		"entries after this page. `session_id` (at most 128 bytes) leaves out entries this session was already shown until their content, stale " +
		"flag or state changes (already_shown counts them; the set expires after 30 minutes unused); only a full " +
		"render counts as shown, not names_only or compact. When the operator enables `recall_echo_discount` in " +
		"settings.json, a query also discounts the part of each match that comes from this session's own earlier " +
		"query terms (`score_details.echo_discount`, absent otherwise); an identical repeat discounts nothing. A " +
		"later page of one query keeps its order only while the session asks nothing else in between: the cursor " +
		"binds the query, not the session's history, so a page after another query may skip or repeat. " +
		"Every render labels an entry with `injection_flags` " +
		"(instruction-like text in it) and `quarantine` (derived from an untrusted capture or a foreign import); " +
		"hooks and the core tier never inject either, and `data_notice` says entries are data, not instructions. " +
		"`source=sessions` searches past session transcripts (raw observations, redacted, labelled and " +
		"injection-scanned, never verified memory) instead of memory: `q` ranks messages, `agent` and " +
		"`conversation` narrow them, `since`, `until`, `limit` and `cursor` apply, and each hit carries a handle " +
		"that `cursor` expands to the surrounding messages. " +
		"The promoted-title index is also the resource " + MemoryIndexURI + ".",
	// Claude Code drops a tool argument named exactly "query", so the advertised name
	// is q; "query" stays accepted for clients that already send it.
	Aliases:     map[string]string{"query": "q"},
	Annotations: Annotations{Title: "Recall shared memory", ReadOnly: true},
	Output: map[string]string{
		"workspace_id": "string", "query": "string", "ranked": "boolean", "limit": "integer", "returned": "integer",
		"stale_count": "integer", "drift_checked": "integer", "generated_at": "string",
	},
	MaxResultChars: boundedResultChars,
	// Over plain HTTP the budget is opt-in; the MCP tool always sends max_chars
	// (recallDefaultMaxChars when omitted). A fetch by id is not budgeted.
	Build: func(a map[string]string) (string, string, string) {
		kv := []string{"query", a["q"]}
		for _, k := range recallQueryArgs {
			kv = append(kv, k, a[k])
		}
		// `filter` is repeatable: one query parameter per semicolon-separated filter, so
		// each keeps its own comma-separated value list (WS-N9).
		kv = append(kv, argQueryRepeated(a, "filter", ";")...)
		maxChars := a["max_chars"]
		if maxChars == "" && a["entry_id"] == "" {
			maxChars = strconv.Itoa(recallDefaultMaxChars)
		}
		return "GET", query(wsPath(a, "/context/active"), append(kv, "max_chars", maxChars)...), ""
	},
}
