package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"xmustard/api-go/internal/workspaceops"
)

// The nine tools' routes that have no file of their own (core): search, explain,
// impact, recall and the admin's memory history, why_failed's run read, and the
// indexer's rebaseline. ground is in ground_routes.go, remember and verify in
// memory_routes.go, why_failed's record in outcome_routes.go and diagnostics in
// repo_diagnostics_routes.go.
var toolRoutes = []routeSpec{
	{"GET /api/workspaces/{workspace_id}/search", search},
	{"GET /api/workspaces/{workspace_id}/explain-path", explainPath},
	{"GET /api/workspaces/{workspace_id}/changes/since-index", impactSinceIndex},
	{"GET /api/workspaces/{workspace_id}/context/active", recall},
	{"GET /api/workspaces/{workspace_id}/context", listContextEntries},
	{"GET /api/workspaces/{workspace_id}/runs/{run_id}/why-failed", explainRunFailure},
	{"POST /api/workspaces/{workspace_id}/index", rebaselineIndex},
}

func search(w http.ResponseWriter, r *http.Request) {
	q, err := strictQuery(r)
	if err != nil {
		respondError(w, err)
		return
	}
	query, ok := requireQuery(w, r, "q")
	if !ok {
		return
	}
	limit := queryInt(r, "limit", workspaceops.DefaultSearchLimit)
	dd, ws := dataDirOf(r), r.PathValue("workspace_id")
	// `rev=` reads a committed tree. Only the lanes that can honour it take it (the
	// lexical modes answer from the core's revision read, the history modes narrow the
	// log by it, and task search refuses it itself). `symbol` and `pattern` have no
	// revision form, so refusing here is the whole guard: answering from the working
	// tree while the caller believes the answer is the revision's is a wrong-tree
	// answer, and dropping the argument silently is the rerank rule's failure mode.
	if rev := q.Get("rev"); rev != "" {
		if mode := q.Get("mode"); mode == "symbol" || mode == "pattern" {
			respondError(w, fmt.Errorf("rev= is not supported for mode=%s: %w", mode, workspaceops.ErrInvalidInput))
			return
		}
	}
	// `metric=` selects how the fuzzy lane maps and reports its score (WS-N9), so it only
	// applies where that lane runs: `hybrid` and `intent`. `text` runs the bm25 body lane
	// alone, and symbol, pattern, exact and regex read another surface, so a metric there
	// would be accepted and change nothing. Refuse it, as the rerank branch refuses a mode
	// or language it cannot apply, rather than drop it. `metric=cosine` is the default and
	// is a no-op under any mode, so it composes everywhere a caller might repeat it.
	if metric := q.Get("metric"); metric != "" && metric != string(workspaceops.MetricCosine) {
		if name, err := workspaceops.ParseDistanceMetric(metric); err != nil {
			respondError(w, err)
			return
		} else if !workspaceops.MetricAppliesToMode(q.Get("mode")) {
			respondError(w, fmt.Errorf("metric=%s cannot be combined with mode=%q: that mode has no fuzzy lane to map: %w",
				name, q.Get("mode"), workspaceops.ErrInvalidInput))
			return
		} else if name != workspaceops.MetricCosine && q.Get("rev") != "" {
			// a revision read answers from the core's revision search and scan, which run
			// no fuzzy lane, so the metric would be forwarded and ignored; workspaceSearch
			// refuses it too, for its other callers
			respondError(w, fmt.Errorf("rev= cannot be combined with metric=%s: a revision read has no fuzzy lane: %w",
				name, workspaceops.ErrInvalidInput))
			return
		}
	}
	var result json.RawMessage
	// `pattern` and `symbol` answer from their own surfaces, and `commits`/`diff` and
	// `task` from their own, so they are dispatched first. The lexical modes share one
	// request. A mode the tool does not advertise is bad input, not the hybrid by
	// default.
	switch mode := q.Get("mode"); {
	case workspaceops.IsHistoryMode(mode):
		// bounded commit/diff history (WS-52): one git log under the diff policy
		result, err = historySearch(r.Context(), dd, ws, q, mode)
	case mode == "task":
		// deterministic task-shaped retrieval (WS-52): identifiers, path hints,
		// concepts and the memories that name paths, at most `limit` ranges. mode=task
		// has its own default (5) so the tool doc and the route agree; `path_glob`
		// scopes every lane (PAR-RET-07's directory scoping).
		var taskLimit int
		if taskLimit, err = taskSearchLimit(q); err == nil {
			var ans *workspaceops.TaskAnswer
			if ans, err = workspaceops.TaskSearch(r.Context(), dd, ws, query, taskLimit, q.Get("rev"), q.Get("path_glob")); err == nil {
				result, err = json.Marshal(ans)
			}
		}
	case mode == "symbol":
		// name-path lookup over the code index (WS-36): q is a name path. `rev=` is not
		// a symbol lookup's argument, so it is refused rather than dropped (below).
		var req workspaceops.SymbolSearchRequest
		if req, err = workspaceops.ParseSymbolSearch(q, limit); err == nil {
			result, err = workspaceops.SymbolSearchCtx(r.Context(), dd, ws, req)
		}
	case mode == "pattern":
		// structural AST search: the query is an ast-grep pattern (e.g. `$A && $A()`).
		// `lang` is ast-grep's own language here, not the lexical filter.
		pat, perr := workspaceops.SearchSemanticPatternCtx(r.Context(), dd, ws, query, q.Get("lang"), q.Get("path"), limit)
		if perr != nil {
			respondError(w, perr)
			return
		}
		result, err = json.Marshal(pat)
	case mode != "" && !workspaceops.IsSearchMode(mode):
		respondError(w, fmt.Errorf("mode %q is not a search mode: %w", mode, workspaceops.ErrInvalidInput))
		return
	case q.Get("rerank") != "":
		// The neural lane reranks a plain hybrid search and takes neither `mode` nor
		// `lang` (nor `rev`, which reads a committed tree the reranker did not rank), so
		// honouring one of them here would answer from a search that never applied it.
		// Refuse rather than drop the filter silently. `mode=hybrid` is the default the
		// flag need not carry, so it composes as it always did; every named mode (text,
		// exact, regex, intent) and any `lang` or `rev` are refused.
		if (q.Get("mode") != "" && q.Get("mode") != workspaceops.SearchModeHybrid) || q.Get("lang") != "" || q.Get("rev") != "" {
			respondError(w, fmt.Errorf("rerank cannot be combined with %w: rerank does not apply the mode, language or revision filter",
				workspaceops.ErrInvalidInput))
			return
		}
		// optional neural lane: ?rerank=<provider>&embed_model=<model>&metric=<cosine|dot|euclidean>
		// The metric (WS-N9) is validated inside WorkspaceSearchReranked before its live
		// search: an unknown one is a 400, never a silent cosine.
		result, err = workspaceops.WorkspaceSearchReranked(dd, ws, query, q.Get("rerank"), q.Get("embed_model"), q.Get("metric"), limit)
	default:
		// the default search fuses the agent-feedback boost and records retrieval.
		// ?seed=<symbol> activates the graph-proximity lane, ?lang= and ?path_glob=
		// filter, ?mode=text answers from the body lane alone, ?mode=exact|regex scans
		// the working tree's bytes, and ?cursor= continues a page (next_cursor).
		maxLines, capErr := scanCap(q, "max_lines")
		if capErr != nil {
			respondError(w, capErr)
			return
		}
		maxBytes, capErr := scanCap(q, "max_bytes")
		if capErr != nil {
			respondError(w, capErr)
			return
		}
		timeoutMS, capErr := scanCap(q, "timeout_ms")
		if capErr != nil {
			respondError(w, capErr)
			return
		}
		result, err = workspaceops.WorkspaceSearchPage(r.Context(), dd, ws, workspaceops.SearchRequest{
			Query: query, Seed: q.Get("seed"), PathGlob: q.Get("path_glob"), Lang: q.Get("lang"),
			Mode: q.Get("mode"), Metric: q.Get("metric"), Rev: q.Get("rev"),
			Cursor: q.Get("cursor"), Limit: limit,
			ScanLines: maxLines, ScanBytes: maxBytes, ScanTimeoutMS: timeoutMS,
			// The intent lane's settings ride the ranking key so a cursor cannot continue a
			// page produced under another fixture, question or switch state (WS-N34).
			SemanticToken: workspaceops.SemanticRankingToken(dd, q.Get("mode")),
		})
	}
	reply(w, result, err, respondError)
}

// historySearch runs search mode=commits|diff (WS-52) from the route's already-read
// query: one bounded git log over the workspace, with `pickaxe` (`message`, `string`,
// `regex`), `rev`, `author`, `since`, `until` and `path_glob` narrowing it.
func historySearch(ctx context.Context, dd, ws string, q url.Values, mode string) (json.RawMessage, error) {
	// The history modes answer from `git log`, not the ranked search: a `seed` (the
	// graph-proximity lane), a `cursor` (the ranked page) and `lang` (a file-language
	// filter) have no meaning here, so refuse rather than drop one silently (the
	// rerank rule).
	for _, name := range []string{"seed", "cursor", "lang"} {
		if q.Get(name) != "" {
			return nil, fmt.Errorf("mode=%s does not take %s=: %w", mode, name, workspaceops.ErrInvalidInput)
		}
	}
	limit, err := historyLimit(q)
	if err != nil {
		return nil, err
	}
	page, err := workspaceops.HistorySearch(ctx, dd, ws, workspaceops.HistoryRequest{
		Mode:     mode,
		Query:    q.Get("q"),
		Pickaxe:  q.Get("pickaxe"),
		Rev:      q.Get("rev"),
		PathGlob: q.Get("path_glob"),
		Author:   q.Get("author"),
		Since:    q.Get("since"),
		Until:    q.Get("until"),
		Limit:    limit,
	})
	if err != nil {
		return nil, err
	}
	return workspaceops.MarshalHistoryPage(page)
}

// historyLimit reads limit=, refusing a value the history page cannot hold rather than
// clamping it: a cap the caller believes is in force and is not is worse than an error.
func historyLimit(q url.Values) (int, error) {
	if !q.Has("limit") {
		return 0, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(q.Get("limit")))
	if err != nil || n < 1 || n > workspaceops.HistoryMaxCommits {
		return 0, fmt.Errorf("limit must be 1 to %d: %w", workspaceops.HistoryMaxCommits, workspaceops.ErrInvalidInput)
	}
	return n, nil
}

// taskSearchLimit reads limit= for mode=task, refusing a value past TaskMaxRanges rather
// than clamping it: the tool doc and the route both advertise 1 to 10, and a page that
// silently returns ten of the twenty ranges asked for is worse than an error.
func taskSearchLimit(q url.Values) (int, error) {
	if !q.Has("limit") {
		return 0, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(q.Get("limit")))
	if err != nil || n < 1 || n > workspaceops.TaskMaxRanges {
		return 0, fmt.Errorf("mode=task limit must be 1 to %d: %w", workspaceops.TaskMaxRanges, workspaceops.ErrInvalidInput)
	}
	return n, nil
}

// strictQuery is the request's query string, or a 400 when it does not parse. URL.Query()
// drops a pair split by ';' or carrying a bad %-escape and discards the error, so a cap the
// caller set would read as absent and the scan would run at its default.
func strictQuery(r *http.Request) (url.Values, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("the query string does not parse (%v): %w", err, workspaceops.ErrInvalidInput)
	}
	return q, nil
}

// recallQuery is the query of a ranked recall: strict when the raw string names a
// `filter=` pair, tolerant otherwise. A filter the parser could not read must not be
// dropped into an unfiltered answer (WS-N9), while a legacy request that sends none keeps
// today's lenient parsing (the OQ-N9 default). rawPairs names a pair by its raw key, so a
// bare `filter` or a `filter=...` the parser rejects both count as naming one.
func recallQuery(r *http.Request) (url.Values, error) {
	if namesRawPair(r.URL.RawQuery, "filter") {
		return strictQuery(r)
	}
	return r.URL.Query(), nil
}

// namesRawPair reports whether rawQuery holds a pair whose key is name, whether or not its
// value is empty or unparseable. It splits on '&' only: a ';' is the separator the strict
// parser refuses, so a pair broken there is not accidentally read as the name.
func namesRawPair(rawQuery, name string) bool {
	for _, part := range strings.Split(rawQuery, "&") {
		key, _, _ := strings.Cut(part, "=")
		if decoded, err := url.QueryUnescape(key); err == nil && decoded == name {
			return true
		}
	}
	return false
}

func scanCap(q url.Values, name string) (int, error) {
	values, present := q[name]
	if !present {
		return 0, nil
	}
	if len(values) != 1 {
		return 0, fmt.Errorf("%s must be one non-negative integer: %w", name, workspaceops.ErrInvalidInput)
	}
	value, err := strconv.Atoi(values[0])
	if err != nil || value < 0 {
		return 0, fmt.Errorf("%s must be one non-negative integer: %w", name, workspaceops.ErrInvalidInput)
	}
	return value, nil
}

// explainPath explains one file (its explanation, outline and cluster) or a directory
// (its outline), or a symbol's context (?symbol= a name path, ?uid= a symbol's UID),
// with staged fallback (WS-36). The output budget and paging (max_chars, limit, cursor)
// are the tool budget middleware's (tool_budget_routes.go).
func explainPath(w http.ResponseWriter, r *http.Request) {
	req, err := workspaceops.ParseExplain(r.URL.Query(), callerOf(r).ID)
	if err != nil {
		respondError(w, err)
		return
	}
	result, err := workspaceops.ExplainCtx(r.Context(), dataDirOf(r), r.PathValue("workspace_id"), req)
	reply(w, result, err, explainFailure)
}

// explainFailure: a path that escapes the workspace (or other bad input) is a 400,
// not a 500.
func explainFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, os.ErrNotExist):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Workspace or path not found"})
	case workspaceops.IsInvalidInput(err):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
	default:
		respondError(w, err)
	}
}

// impactSinceIndex is impact (WS-35): ?from=&to= → the shortest path with per-hop
// edges; ?symbol= → blast radius by depth tier; ?path= → the files referencing one
// file (WS-FIX-05); ?scope= → the symbols a scoped diff touches; otherwise the changes
// since the index baseline. A parameter of another form (two targets among them), or
// a value out of range, is a 400 before any core runs. A cursor= continues the tier page
// the previous call handed back and becomes the core's offset (WS-59e); the paged forms
// report has_more and next_cursor when a tier was cut.
func impactSinceIndex(w http.ResponseWriter, r *http.Request) {
	dd, ws, q := dataDirOf(r), r.PathValue("workspace_id"), r.URL.Query()
	params := map[string]string{}
	for name := range q {
		params[name] = q.Get(name)
	}
	// impact's tier cursor is decoded here, before the form is known, because
	// CheckImpactRequest must see one page position rather than two (WS-59e). An
	// occurrence cursor (op=, WS-59d) is a different key over a different list and is
	// signed and decoded by the occurrence read itself, so it is left for that call:
	// decoding it here would refuse every valid occurrence cursor as one signed for
	// another ranking.
	if q.Get("op") == "" {
		if err := workspaceops.ResolveImpactCursor(ws, q, params); err != nil {
			respondError(w, err)
			return
		}
	}
	form, rest, err := workspaceops.CheckImpactRequest(params)
	if err != nil {
		respondError(w, err)
		return
	}
	var result json.RawMessage
	switch form {
	case workspaceops.ImpactTrace:
		result, err = workspaceops.TraceSymbolsCtx(r.Context(), dd, ws, q.Get("from"), q.Get("to"), rest)
	case workspaceops.ImpactBlast:
		switch rest["op"] {
		case "":
			result, err = workspaceops.SymbolImpactCtx(r.Context(), dd, ws, q.Get("symbol"), rest)
			if err == nil {
				result = workspaceops.WithImpactMemories(r.Context(), dd, ws, callerOf(r).ID, q.Get("symbol"), nil, result)
				result = workspaceops.WithSymbolCompanions(r.Context(), dd, ws, rest["summary_only"] == "true", result)
				result = workspaceops.WithImpactPaging(ws, q, result)
			}
		default:
			// op= is an occurrence read (WS-59d) or a read-only plan (WS-59f), not
			// the tier walk; the operation's own closed set picks which, and neither
			// applies an edit.
			if workspaceops.IsPlanOp(rest["op"]) {
				result, err = workspaceops.SymbolPlanCtx(r.Context(), dd, ws, q.Get("symbol"), rest)
			} else {
				result, err = workspaceops.SymbolOccurrencesCtx(r.Context(), dd, ws, q.Get("symbol"), rest)
			}
		}
	case workspaceops.ImpactFile:
		result, err = workspaceops.FileImpactCtx(r.Context(), dd, ws, q.Get("path"), rest)
		if err == nil {
			result = workspaceops.WithImpactMemories(r.Context(), dd, ws, callerOf(r).ID, "", []string{q.Get("path")}, result)
		}
	case workspaceops.ImpactChanges:
		result, err = workspaceops.DetectChangesCtx(r.Context(), dd, ws, rest)
		if err == nil {
			result = workspaceops.WithChangeCompanions(r.Context(), dd, ws, rest["summary_only"] == "true", result)
			result = workspaceops.WithImpactPaging(ws, q, result)
		}
	default:
		result, err = workspaceops.WorkspaceChangesSinceIndexCtx(r.Context(), dd, ws)
	}
	reply(w, result, err, respondError)
}

// recall answers one of three reads. The agent-facing recall is always bounded and
// ranked; the complete promoted history (scope=all) is an administrative read; one
// entry by id is any reader's, with unverified text and history for reviewers only.
func recall(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch {
	case q.Get("source") == "sessions":
		recallSessions(w, r)
	case q.Get("scope") == "all":
		recallAllActive(w, r)
	case q.Get("entry_id") != "":
		recallEntry(w, r, q.Get("entry_id"))
	default:
		recallRanked(w, r)
	}
}

// recallSessions searches past session transcripts (WS-34): raw observations, a
// reader's read like the rest of recall, labelled and injection-scanned.
func recallSessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	result, err := workspaceops.SearchSessions(r.Context(), dataDirOf(r), r.PathValue("workspace_id"), workspaceops.SessionSearch{
		Query: q.Get("query"), Since: q.Get("since"), Until: q.Get("until"), Agent: q.Get("agent"),
		Conversation: q.Get("conversation"), Cursor: q.Get("cursor"), Limit: min(limit, maxRecallLimit)})
	reply(w, result, err, respondError)
}

// recallAllActive is the complete promoted history: every entry, every drift hash.
// The reader is the authenticated principal, so the scope rule applies here too
// (WS-29b): an admin is the operator but not a way round a private memory.
func recallAllActive(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "admin") {
		return
	}
	result, err := workspaceops.GetActiveContext(dataDirOf(r), r.PathValue("workspace_id"), callerOf(r).ID)
	reply(w, result, err, respondError)
}

// recallEntry fetches one entry by id in any lifecycle state (expired, superseded,
// retired, purged tombstone). A reader sees verified content only; unverified text and
// history=true (revisions and events) need a reviewer: the verifier or human-approver
// role (admin holds both; open mode is the operator).
func recallEntry(w http.ResponseWriter, r *http.Request, id string) {
	q := r.URL.Query()
	history := q.Get("history") == "true"
	if history && !requireReviewer(w, r) {
		return
	}
	// the reader's own keys follow the principal, so a run, session or directory
	// scoped memory is fetchable by id from inside that key and by nobody else
	result, err := workspaceops.GetContextEntry(dataDirOf(r), r.PathValue("workspace_id"), id, history, isReviewer(r),
		append([]string{callerOf(r).ID}, q.Get("dir"), q.Get("run_id"), q.Get("session_id"))...)
	reply(w, result, err, respondError)
}

// recallRanked answers the bounded ranked recall. Its `filter=` pairs (WS-N9) are a
// fail-closed surface, so the query string is parsed strictly whenever the raw query
// names a filter: url.Values drops a pair carrying a bad %-escape or split by ';' and
// discards the error, so `filter=kind:eq:decision%` or `filter=tag:in:x;y` would reach
// RecallRequest.validate with Filter == nil, pass it, and answer the whole workspace
// unfiltered — the exact failure the filter layer exists to prevent. A query that does
// not parse and names no filter keeps today's tolerant behaviour, which is the OQ-N9
// compatibility default for a legacy caller that sends none.
func recallRanked(w http.ResponseWriter, r *http.Request) {
	q, err := recallQuery(r)
	if err != nil {
		respondError(w, err)
		return
	}
	req, err := recallRequest(q, callerOf(r).ID)
	if err != nil {
		respondError(w, err)
		return
	}
	// the verification queue is unverified text: a reviewer's read, like history
	if req.ReadsUnverified() && !requireReviewer(w, r) {
		return
	}
	// bind the recall to the transport's authenticated session, for its one
	// observability row (WS-N24). A transport that names no session (a direct HTTP
	// read) records none; read-only mode records nothing either. The caller's
	// session_id is the seen-set key, not a transport session, so it does not name the
	// row.
	if !postureFrom(r).readOnly() {
		if sess, ok := workspaceops.RecallLedgerSession(r.Header.Get("X-Xmustard-Session-Id"), callerOf(r).ID); ok {
			req.Ledger = sess
		}
	}
	result, err := workspaceops.RecallWith(r.Context(), dataDirOf(r), r.PathValue("workspace_id"), req)
	reply(w, result, err, respondError)
}

// listContextEntries returns complete memory history with content under every filter
// (the default "all" too), so it is administrative; agents use the bounded recall.
func listContextEntries(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "admin") {
		return
	}
	result, err := workspaceops.ListContextEntries(dataDirOf(r), r.PathValue("workspace_id"),
		r.URL.Query().Get("filter"), callerOf(r).ID)
	reply(w, result, err, respondError)
}

func explainRunFailure(w http.ResponseWriter, r *http.Request) {
	result, err := workspaceops.ExplainRunFailureCtx(r.Context(), dataDirOf(r), r.PathValue("workspace_id"), r.PathValue("run_id"))
	reply(w, result, err, respondError)
}

// rebaselineIndex resets the index baseline. The route gate admits only the indexer
// and admin roles; the history records who.
func rebaselineIndex(w http.ResponseWriter, r *http.Request) {
	who := memoryCaller{principal: principalFromContext(r.Context())}.id()
	result, err := workspaceops.RebaselineIndex(r.Context(), dataDirOf(r), r.PathValue("workspace_id"), who)
	reply(w, result, err, respondError)
}
