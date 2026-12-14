package workspaceops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"unicode/utf8"

	"xmustard/api-go/internal/gitdiff"
	"xmustard/api-go/internal/rustcore"
)

// Knowledge layer delivery: hybrid search + wiki generation over the repo.

// searchWindow is the deepest hit a search page may reach (the core's MAX_WINDOW): a
// cursor past it is rejected, and a page stops at it.
const searchWindow = 200

// maxSearchCursorLen bounds a cursor before it is decoded.
const maxSearchCursorLen = 64

// DefaultSearchLimit is the page size of a search that names no limit: ten hits keep a
// default result lean (WS-36); the rest continue at next_cursor.
const DefaultSearchLimit = 10

// maxSearchPathGlobLen bounds path_glob (the MCP argument's maxLength): the core
// matches it against every candidate path.
const maxSearchPathGlobLen = 256

// maxSearchRevLen bounds a revision expression (gitdiff.MaxRefLen).
const maxSearchRevLen = 256

// maxSearchLangLen bounds the `lang` filter at the same 256 bytes as `path_glob`, and the
// MCP argument advertises the same maxLength, so a schema-valid `lang` is never refused by
// the route. A pack name is short; the bound keeps an over-long value from reaching the
// core's SQL as a parameter.
const maxSearchLangLen = maxSearchPathGlobLen

// The scan modes' three caps, as the Go side sees them (WS-59c). Each is the core's own
// default AND its ceiling, re-declared here so the MCP argument's `maximum` can advertise
// it: a schema-valid value is therefore never refused by the route, and the core refuses
// an over-ceiling one rather than clamping it. The constants are asserted against the
// core's in `TestTheScanCapsMatchTheCoreCeilings`, so the two cannot drift.
const (
	// SearchScanMaxLines bounds the spans one scan reports.
	SearchScanMaxLines = 200
	// SearchScanMaxBytes bounds the bytes one scan reads (4 MiB).
	SearchScanMaxBytes = 4 << 20
	// SearchScanTimeoutMS bounds one scan's wall clock (2 s).
	SearchScanTimeoutMS = 2000
)

// The lexical modes of search, the closed set the tool advertises and the route accepts
// (WS-59b, WS-59c, WS-N34). `pattern` and `symbol` answer from other surfaces and are
// listed with them. The two scan modes read working-tree bytes and report spans; the three
// ranked modes (hybrid, text and intent) read the index. One closed set, one predicate, so
// the route, request validator and core flag agree on which values exist.
const (
	SearchModeHybrid = "hybrid"
	SearchModeText   = "text"
	SearchModeExact  = "exact"
	SearchModeRegex  = "regex"
	SearchModeIntent = "intent"
)

// searchModes is the closed set, as one table: §5.1 rule 10 (a closed set gets a table,
// not an if/else ladder), and a mode added here is a mode the route accepts.
var searchModes = map[string]bool{
	SearchModeHybrid: true,
	SearchModeText:   true,
	SearchModeExact:  true,
	SearchModeRegex:  true,
	SearchModeIntent: true,
}

// IsSearchMode reports whether mode is one this search advertises. The empty string is
// not: a search that names no mode means the default one, and the route treats the two
// differently (an absent mode is the hybrid, a wrong one is bad input).
func IsSearchMode(mode string) bool {
	return searchModes[mode]
}

// metricModes applies to the modes that fuse the hybrid's lanes, which is where the fuzzy
// lane runs: `hybrid` and `intent`. `text` fuses only the bm25 body lane, and the scan
// modes and `symbol`/`pattern` read other surfaces, each with no fuzzy score to map
// (WS-N9). Listing the ranked-with-fuzzy modes, not the modes to refuse, means a mode
// added later is refused by default until its lane is decided.
var metricModes = map[string]bool{SearchModeHybrid: true, SearchModeIntent: true}

// MetricAppliesToMode reports whether a metric argument is meaningful under mode. An
// absent mode is the hybrid, which the fuzzy lane runs in, so it applies. A mode that has
// no fuzzy lane is a refusal on the route, not a silently dropped metric.
func MetricAppliesToMode(mode string) bool {
	return mode == "" || metricModes[mode]
}

// SearchRequest is one hybrid search call.
type SearchRequest struct {
	Query string
	// Seed anchors the graph-proximity lane.
	Seed string
	// PathGlob keeps only matching paths (gitignore semantics).
	PathGlob string
	// Lang keeps only files of this language (the index's pack name, `go` or `rust`).
	// Empty admits every file; a name no file carries matches nothing.
	Lang string
	// Mode is `hybrid` (the default fusion), `text` (the body lane alone), `exact` (the
	// query as written), `regex` (the query as a pattern) or `intent` (fixture-only intent
	// ranking). It is a name here, not an enum, so the route decides which value reaches
	// the core. The history modes (`commits`, `diff`) and `task` answer from other
	// surfaces and never reach the core's ranked search (see history_search.go and
	// task_search.go).
	Mode string
	// Rev reads a committed tree through Git's object database (WS-52), never the
	// worktree: the core lists the revision's files (ranked modes) or scans its bytes
	// (exact/regex). Empty is the working tree.
	Rev string
	// Cursor continues a previous page (next_cursor).
	Cursor string
	Limit  int
	// The scan modes' three caps (WS-59c). Zero takes each default; a value past its
	// ceiling is refused by the core, never clamped.
	ScanLines     int
	ScanBytes     int
	ScanTimeoutMS int
	// Metric is the vector metric the fuzzy lane's score means (WS-N9): "" is the
	// default cosine, `cosine`, `dot` or `euclidean`; any other value is refused before
	// the core runs, never folded onto the default. It re-ranks the fuzzy lane through
	// that metric's own monotone [0,1] mapping, so the order follows the metric rather
	// than one assumed bound.
	Metric string
	// SemanticToken binds a cursor to the intent lane's settings (WS-N34): the
	// question, the recorded fixture's hash and whether the lane is enabled at all. Empty
	// for every mode but intent and for an intent call with no provider.
	SemanticToken string
}

// rankingKey names the ranking a cursor pages: the workspace and every argument that
// orders or filters it. The page size may change between pages.
func (r SearchRequest) rankingKey(workspaceID string) []byte {
	b, _ := json.Marshal([]string{workspaceID, r.Query, r.Seed, r.PathGlob, r.Lang, r.Mode, r.Metric, r.Rev,
		strconv.Itoa(r.ScanLines), strconv.Itoa(r.ScanBytes), strconv.Itoa(r.ScanTimeoutMS), r.SemanticToken})
	return b
}

// encodeSearchCursor signs the offset of the next page (searchCursors).
func encodeSearchCursor(offset int, ranking []byte) string {
	return searchCursors.encode(ranking, offset)
}

// decodeSearchCursor returns the offset a cursor continues from; "" starts at 0. A
// cursor that is over-long, malformed, edited, from another ranking or past the search
// window is rejected, never clamped.
func decodeSearchCursor(c string, ranking []byte) (int, error) {
	if c == "" {
		return 0, nil
	}
	nums, ok := searchCursors.decode(c, ranking)
	if !ok || nums[0] <= 0 || nums[0] >= searchWindow {
		return 0, fmt.Errorf("cursor is not a next_cursor of this search: %w", ErrInvalidInput)
	}
	return nums[0], nil
}

// WorkspaceSearch runs the in-process hybrid search. `seed`, when non-empty, is an
// anchor symbol that activates the graph-proximity RRF lane (symbols structurally
// near the seed are pulled up); empty seed keeps the default fusion (with
// auto-seeding from an exact query→symbol match inside the core).
func WorkspaceSearch(dataDir, workspaceID, query string, limit int, seed string) (json.RawMessage, error) {
	return WorkspaceSearchCtx(context.Background(), dataDir, workspaceID, query, limit, seed)
}

// WorkspaceSearchCtx is the request-scoped variant: cancelling ctx cancels its Rust/tool work (see rustcore.runCoreCtx).
func WorkspaceSearchCtx(ctx context.Context, dataDir, workspaceID, query string, limit int, seed string) (json.RawMessage, error) {
	return workspaceSearch(ctx, dataDir, workspaceID, SearchRequest{Query: query, Seed: seed, Limit: limit})
}

// workspaceSearch runs one page of the core search and adds its cursor.
func workspaceSearch(ctx context.Context, dataDir, workspaceID string, req SearchRequest) (json.RawMessage, error) {
	if len(req.PathGlob) > maxSearchPathGlobLen {
		return nil, fmt.Errorf("path_glob is longer than %d bytes: %w", maxSearchPathGlobLen, ErrInvalidInput)
	}
	// Characters, not bytes: the MCP argument advertises maxLength 256, and JSON Schema
	// counts characters, so a 256-rune value is schema-valid and must reach the core.
	if utf8.RuneCountInString(req.Lang) > maxSearchLangLen {
		return nil, fmt.Errorf("lang is longer than %d characters: %w", maxSearchLangLen, ErrInvalidInput)
	}
	// The mode is forwarded to the core as written once it is one of the five modes the tool
	// advertises. An unrecognised mode would otherwise be answered by the core's default,
	// which is the hybrid, so it is refused here — this function is exported and its other
	// callers do not pass through the route's guard.
	if req.Mode != "" && !IsSearchMode(req.Mode) {
		return nil, fmt.Errorf("mode %q is not a search mode: %w", req.Mode, ErrInvalidInput)
	}
	// A metric is validated exhaustively here, before the core runs: an unknown value is
	// a refusal, never the cosine default (WS-N9). "" is the default and is not sent. It
	// is parsed before the revision block, which refuses a metric it cannot apply.
	metric, err := ParseDistanceMetric(req.Metric)
	if err != nil {
		return nil, err
	}
	if req.Rev != "" {
		if len(req.Rev) > maxSearchRevLen {
			return nil, fmt.Errorf("rev is longer than %d bytes: %w", maxSearchRevLen, ErrInvalidInput)
		}
		if err := gitdiff.CheckRef(req.Rev); err != nil {
			return nil, fmt.Errorf("rev %q: %w", req.Rev, ErrInvalidInput)
		}
		// `seed` activates the graph-proximity lane, which ranks the working tree's
		// graph; a revision page lists or scans the tree and never ranks, so a seed
		// cannot apply. Refuse rather than drop it silently (the rerank rule).
		if req.Seed != "" {
			return nil, fmt.Errorf("rev= cannot be combined with seed=: a revision read does not rank the graph: %w", ErrInvalidInput)
		}
		// A metric maps the fuzzy lane's score, and the core answers a revision read from
		// its revision search and scan, which run no fuzzy lane and never read --metric.
		// So a non-default metric is refused rather than forwarded and dropped (WS-N9's
		// rule, as for a mode with no fuzzy lane); the cosine default is a no-op and
		// composes.
		if metric != MetricCosine {
			return nil, fmt.Errorf("rev= cannot be combined with metric=%s: a revision read has no fuzzy lane: %w", metric, ErrInvalidInput)
		}
	}
	root, _, err := resolveChangeRootCtx(ctx, dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	// The intent lane's Go-owned switch (WS-N34, OQ-N34). The plan is resolved from the
	// environment and the recorded fixture only; a held plan sends no provider and the
	// answer's deterministic hits stand with an added `semantic_unavailable`. A caller
	// (the budget layer) may have signed this page's cursor with the same token, and the
	// token is recomputed here for an intent call, so both agree.
	intent := IntentPlan{}
	if req.Mode == SearchModeIntent {
		acknowledged := false
		if record := ReadSemanticNotice(dataDir); record != nil {
			acknowledged = record.Version == SemanticNoticeVersion
		}
		intent = resolveSemanticIntentPlan(root, acknowledged, os.Getenv)
		req.SemanticToken = intent.Token
	}
	ranking := req.rankingKey(workspaceID)
	offset, err := decodeSearchCursor(req.Cursor, ranking)
	if err != nil {
		return nil, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	limit = min(limit, searchWindow-offset) // a page stops at the window
	read := ensureCodeIndex(ctx, root)
	// flags lead the positionals: the core stops reading flags at the root, so a query
	// or seed that looks like a flag stays what it is.
	coreArgs := read.flags()
	if offset > 0 {
		coreArgs = append(coreArgs, "--offset="+strconv.Itoa(offset))
	}
	if intent.Enabled {
		coreArgs = append(coreArgs,
			"--intent-fixture="+intent.FixturePath,
			"--intent-question="+intent.QuestionID)
	}
	if req.PathGlob != "" {
		coreArgs = append(coreArgs, "--path-glob="+req.PathGlob)
	}
	if req.Lang != "" {
		coreArgs = append(coreArgs, "--lang="+req.Lang)
	}
	// a revision read travels as --rev: the core reads Git's object database, never the
	// worktree (WS-52)
	if req.Rev != "" {
		coreArgs = append(coreArgs, "--rev="+req.Rev)
	}
	// `hybrid` is the core's default, so only the other four are sent.
	if req.Mode != "" && req.Mode != SearchModeHybrid {
		coreArgs = append(coreArgs, "--mode="+req.Mode)
	}
	// `cosine` is the core's default metric, so only another metric is sent.
	if metric != MetricCosine {
		coreArgs = append(coreArgs, "--metric="+string(metric))
	}
	// The scan modes' three caps ride the same flag loop. Only a cap the caller actually
	// set is sent, so an unset cap is the core's own default rather than a zero the core
	// would have to interpret. The table is a slice, not a map: Go randomizes map
	// iteration, and the argv must be byte-identical for the same request.
	for _, cap := range []struct {
		flag  string
		value int
	}{
		{"--max-lines=", req.ScanLines},
		{"--max-bytes=", req.ScanBytes},
		{"--timeout-ms=", req.ScanTimeoutMS},
	} {
		if cap.value > 0 {
			coreArgs = append(coreArgs, cap.flag+strconv.Itoa(cap.value))
		}
	}
	coreArgs = append(coreArgs, root, workspaceID, req.Query, strconv.Itoa(limit))
	if req.Seed != "" {
		// the seed is the CLI's optional last positional, after limit.
		coreArgs = append(coreArgs, req.Seed)
	}
	out, err := rustcore.RunSearch(ctx, coreArgs...)
	if err != nil {
		// A rev= read the core refused (an unknown or malformed revision) names the
		// caller's input, so it is a 400, not a 500. Without rev= the core has no
		// revision to refuse, so only the rev= case maps a Refusal.
		if req.Rev != "" {
			var refusal *rustcore.Refusal
			if errors.As(err, &refusal) {
				return nil, fmt.Errorf("%s: %w", refusal.Reason, ErrInvalidInput)
			}
		}
		return nil, err
	}
	if req.Mode == SearchModeIntent && !intent.Enabled {
		out = withIntentDegradation(out)
	}
	return withListCursor(read.annotate(out), "hits", offset, ranking), nil
}

// withListCursor adds next_cursor when ranked items of the list member remain inside
// the window.
func withListCursor(raw json.RawMessage, list string, offset int, ranking []byte) json.RawMessage {
	var page map[string]json.RawMessage
	var total int
	var items []json.RawMessage
	if json.Unmarshal(raw, &page) != nil || json.Unmarshal(page["total"], &total) != nil || json.Unmarshal(page[list], &items) != nil {
		return raw
	}
	next := offset + len(items)
	if len(items) == 0 || next >= total || next >= searchWindow {
		return raw
	}
	page["next_cursor"], _ = json.Marshal(encodeSearchCursor(next, ranking))
	b, err := json.Marshal(page)
	if err != nil {
		return raw
	}
	return b
}

// WorkspaceSearchWithFeedback runs the live search, fuses the agent-feedback boost
// into the ranking, and records that the returned paths were retrieved (closing the
// bidirectional loop). Falls back to the raw result if it can't parse.
func WorkspaceSearchWithFeedback(dataDir, workspaceID, query, seed string, limit int) (json.RawMessage, error) {
	return WorkspaceSearchWithFeedbackCtx(context.Background(), dataDir, workspaceID, query, seed, limit)
}

// WorkspaceSearchWithFeedbackCtx is the request-scoped variant: cancelling ctx cancels its Rust/tool work (see rustcore.runCoreCtx).
func WorkspaceSearchWithFeedbackCtx(ctx context.Context, dataDir, workspaceID, query, seed string, limit int) (json.RawMessage, error) {
	return WorkspaceSearchPage(ctx, dataDir, workspaceID, SearchRequest{Query: query, Seed: seed, Limit: limit})
}

// WorkspaceSearchPage is the full search call: one page of the ranking with the
// feedback boost fused in (within the page, so pages stay disjoint) and next_cursor.
// A `rev=` page is a revision listing, not a working-tree ranking, so it is neither
// re-ordered by the feedback boost nor recorded as a retrieval signal: a signal from
// a historical tree would bias the working tree's ranking.
func WorkspaceSearchPage(ctx context.Context, dataDir, workspaceID string, req SearchRequest) (json.RawMessage, error) {
	raw, err := workspaceSearch(ctx, dataDir, workspaceID, req)
	if err != nil {
		return nil, err
	}
	if req.Rev != "" {
		return raw, nil
	}
	return fuseSearchFeedback(dataDir, workspaceID, raw), nil
}

// SearchPageShape is what WorkspaceSearchPage makes of one working-tree core search page
// when no agent feedback is recorded: workspaceSearch's next_cursor (withListCursor),
// then fuseSearchFeedback's re-encoding (reencodeSearchPage), whose boosts are then
// empty so no hit moves. It records no retrieval signal. The retrieval NL bench's
// context-cost harness (xmustard-eval budget-render, EVAL-NL) renders this shape through
// the search tool's budget ladder, so the characters it counts are the ones an agent's
// search returns. It calls the same two steps the search path calls, and
// TestSearchPageShapeIsTheSearchPage pins the bytes to WorkspaceSearchPage's.
func SearchPageShape(workspaceID, query string, raw json.RawMessage) json.RawMessage {
	var page struct {
		Offset int `json:"offset"`
	}
	_ = json.Unmarshal(raw, &page)
	shaped := withListCursor(raw, "hits", page.Offset, SearchRequest{Query: query}.rankingKey(workspaceID))
	return reencodeSearchPage(shaped, nil)
}

// fuseSearchFeedback re-ranks a raw search result with the feedback boost and
// buffers a retrieval signal for the top hits. Recording only enqueues in memory
// (feedback_recorder.go), so the search never waits on the feedback store. Returns
// raw unchanged if it can't parse or has no hits.
func fuseSearchFeedback(dataDir, workspaceID string, raw json.RawMessage) json.RawMessage {
	return reencodeSearchPage(raw, func(hits []searchHit) []searchHit {
		hits = applyFeedbackToHits(dataDir, workspaceID, hits)
		// record retrieval for the top results (the slice the agent actually sees).
		top := hits
		if len(top) > 8 {
			top = top[:8]
		}
		paths := make([]string, 0, len(top))
		for _, h := range top {
			paths = append(paths, h.Path)
		}
		feedbackRec.enqueue(dataDir, workspaceID, "retrieval", paths)
		return hits
	})
}

// reencodeSearchPage decodes a search page, lets rerank reorder its hits (nil keeps
// them), and encodes it again: the page shape every working-tree search answer has.
// It returns raw unchanged if it can't parse or has no hits.
func reencodeSearchPage(raw json.RawMessage, rerank func([]searchHit) []searchHit) json.RawMessage {
	var res searchResult
	if err := json.Unmarshal(raw, &res); err != nil || len(res.Hits) == 0 {
		return raw
	}
	if rerank != nil {
		res.Hits = rerank(res.Hits)
	}
	out, err := json.Marshal(res)
	if err != nil {
		return raw
	}
	return out
}

// searchHit is one core search hit. Fields Go does not read travel as raw JSON, so
// re-encoding a result never drops what the core reported.
type searchHit struct {
	Kind         string             `json:"kind"`
	Name         string             `json:"name"`
	Path         string             `json:"path"`
	Line         *int               `json:"line,omitempty"`
	Lines        json.RawMessage    `json:"lines,omitempty"`
	UID          string             `json:"uid,omitempty"`
	Score        float64            `json:"score"`
	Scores       map[string]float64 `json:"scores,omitempty"`
	LanesMatched []string           `json:"lanes_matched,omitempty"`
	Reasons      []string           `json:"reasons,omitempty"`
	Reason       string             `json:"reason"`
	Snippet      json.RawMessage    `json:"snippet,omitempty"`
	// Symbols is a revision page's file hit: the declaration names it holds at the
	// revision (WS-52). A working-tree hit leaves it empty.
	Symbols []string `json:"symbols,omitempty"`
}

type searchResult struct {
	WorkspaceID  string          `json:"workspace_id"`
	Query        string          `json:"query"`
	Total        int             `json:"total"`
	Offset       int             `json:"offset"`
	Omitted      int             `json:"omitted"`
	NextCursor   string          `json:"next_cursor,omitempty"`
	Hits         []searchHit     `json:"hits"`
	Degradations json.RawMessage `json:"degradations,omitempty"`
	Coverage     json.RawMessage `json:"coverage,omitempty"`  // pass index coverage through to the agent
	Freshness    json.RawMessage `json:"freshness,omitempty"` // and the graph's freshness envelope
	// Rev and Commit name the revision a `rev=` page read (WS-52); the working-tree
	// answer carries neither. They travel through the feedback re-encode with the rest.
	Rev         string `json:"rev,omitempty"`
	Commit      string `json:"commit,omitempty"`
	GeneratedAt string `json:"generated_at"`
}

// WorkspaceSearchReranked runs the live hybrid search, then fuses a NEURAL lane:
// it embeds the query and each hit (via an OpenAI-compatible provider's /embeddings
// endpoint) and re-ranks with Reciprocal Rank Fusion of the lexical/structural rank
// and the embedding-cosine rank. This is the opt-in neural upgrade to the model-free
// in-process search; default search stays fast and provider-free.
func WorkspaceSearchReranked(dataDir, workspaceID, query, provider, model, metricName string, limit int) (json.RawMessage, error) {
	// The metric is validated first: an unknown one must refuse the call, not fall back to
	// the lexical ranking (WS-N9). The live search below is provider-free and cheap, but a
	// refusal before it also keeps the embeddings from ever being called.
	metric, err := ParseDistanceMetric(metricName)
	if err != nil {
		return nil, err
	}
	raw, err := WorkspaceSearch(dataDir, workspaceID, query, limit*2, "")
	if err != nil {
		return nil, err
	}
	var res searchResult
	if err := json.Unmarshal(raw, &res); err != nil || len(res.Hits) == 0 {
		return raw, nil //nolint:nilerr // nothing to rerank
	}

	inputs := make([]string, 0, len(res.Hits)+1)
	inputs = append(inputs, query)
	for _, h := range res.Hits {
		inputs = append(inputs, h.Name+" "+h.Path)
	}
	vecs, err := OpenAIEmbeddings(dataDir, provider, model, inputs)
	if err != nil || len(vecs) != len(inputs) {
		// neural lane unavailable → return the lexical/structural ranking unchanged.
		return raw, nil //nolint:nilerr
	}
	qv := vecs[0]

	// Rank by the original (lexical/structural) score and by the neural lane under the
	// caller's vector metric, then RRF. The neural rank is the metric's own monotone
	// [0,1] score (WS-N9), so `euclidean` ranks by distance and `dot` by inner product
	// without the lane assuming the cosine's bounds.
	neu := make([]float64, len(res.Hits))
	for i := range res.Hits {
		neu[i] = metric.ScoreRaw(metric.ValueFromCosine(cosineFloat(qv, vecs[i+1])))
	}
	lexRank := rankIndices(len(res.Hits), func(i int) float64 { return res.Hits[i].Score })
	neuRank := rankIndices(len(res.Hits), func(i int) float64 { return neu[i] })

	const k = 60.0
	fused := make([]float64, len(res.Hits))
	for rank, i := range lexRank {
		fused[i] += 1.0 / (k + float64(rank) + 1.0)
	}
	for rank, i := range neuRank {
		fused[i] += 1.0 / (k + float64(rank) + 1.0)
	}
	order := make([]int, len(res.Hits))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return fused[order[a]] > fused[order[b]] })

	out := make([]searchHit, 0, limit)
	for _, i := range order {
		h := res.Hits[i]
		h.Score = fused[i]
		h.Reason = h.Reason + " · neural-rerank"
		out = append(out, h)
		if len(out) >= limit {
			break
		}
	}
	res.Hits = out
	res.Total = len(out)
	return json.Marshal(res)
}

func cosineFloat(a, b []float64) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func rankIndices(n int, key func(int) float64) []int {
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return key(idx[a]) > key(idx[b]) })
	return idx
}

func WorkspaceWiki(dataDir, workspaceID string) (json.RawMessage, error) {
	root, _, err := resolveChangeRoot(dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	out, err := rustcore.RunWiki(context.Background(), root, workspaceID)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(out), nil
}
