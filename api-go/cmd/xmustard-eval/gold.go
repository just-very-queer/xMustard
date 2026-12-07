package main

import (
	"sort"
	"strings"
)

// Context-retrieval evaluation lane (WS-N30).
//
// Every task declares its gold at one of four granularities (file, symbol, span,
// EditLoc). The harness scores what the agent's own run retrieved and edited, and
// reports three metrics per task, per lane and per engine:
//
//   - Coverage: the fraction of gold items the run covered, either by a ranked tool
//     result that names the item or by an edit that writes inside it;
//   - Redundancy: of the covered items, the fraction a ranked result delivered more
//     than once (the same gold file returned by two searches is redundant retrieval);
//   - AUC-Coverage: the mean, over the ranked deliveries, of the fraction of gold
//     covered by that delivery. All gold found by the first result is 1.0, finding an
//     item only on the last of n deliveries is small, and several items found by one
//     delivery (a gold file named by several queries) count at once. It is a retrieval
//     metric: an item covered only by the edit does not raise it. The two lanes have
//     different x axes and reported fields: the engine lane's auc_coverage ranks against
//     the run's search results, the memory lane's auc_coverage_per_tool_result against
//     every tool result it made.
//
// The engine lane scores code gold (files, symbols, spans, edit locs) whatever the task
// class. The memory lane scores the task's seeded memories from the recall deliveries:
// an item is one seeded memory, covered when a tool result delivered it, redundant when
// more than one result did, and its delivery ranks are the positions the memory was
// first ranked at in a recall result. The two lanes never combine into one score.
//
// Gold is this repository's own, produced from the checked-in fixtures. It is
// methodology-inspired by ContextBench and cites it as a reference, not proof (OQ-N30);
// a reference-mode row is kept apart and never pooled with own gold.
//
// Trajectory normalisation is agent-independent: coverage is also stated per tool call,
// per wall second and per 1,000 bytes of xMustard output, all from the harness's own
// counts, so a verbose agent is not rewarded over a terse one and nothing depends on a
// client's self-report.

// GoldResult is one run's score against its task's gold at one lane and granularity.
type GoldResult struct {
	Mode        string  `json:"ground_truth_mode"`
	Granularity string  `json:"granularity"`
	Lane        string  `json:"lane"`
	Items       int     `json:"gold_items"`
	Covered     int     `json:"covered"`
	Coverage    float64 `json:"coverage"`
	// Redundant is the number of covered items delivered more than once; Redundancy is
	// its fraction of Covered, nil when nothing was covered.
	Redundant  int      `json:"redundant"`
	Redundancy *float64 `json:"redundancy,omitempty"`
	// AUCCoverage is nil (n/a) when no ranked delivery hit any gold item. It is the
	// engine lane's figure, whose x axis is the run's ranked search results.
	AUCCoverage *float64 `json:"auc_coverage,omitempty"`
	// AUCPerToolResult is the memory lane's figure: the same curve with every tool
	// result as its x axis, because the memory lane ranks a memory by the tool result
	// that first delivered it. It is a separate field so the two lanes' numbers are
	// never read as one scale.
	AUCPerToolResult *float64 `json:"auc_coverage_per_tool_result,omitempty"`
	// RankedGold counts the gold items a ranked delivery hit; Ranks holds each one's
	// first 0-based rank, ascending.
	RankedGold int   `json:"ranked_gold,omitempty"`
	Ranks      []int `json:"ranks,omitempty"`
	// Byte-measured spans (span granularity): the gold spans' extents in the starting
	// tree and the bytes of gold content a delivery covered.
	SpanBytesTotal   int `json:"gold_span_bytes,omitempty"`
	SpanBytesCovered int `json:"covered_span_bytes,omitempty"`
	// Agent-independent normalisation; nil when the denominator was 0 or unmeasured.
	ToolCalls         int      `json:"tool_calls"`
	WallMS            int64    `json:"wall_ms"`
	CoveragePerCall   *float64 `json:"coverage_per_call,omitempty"`
	CoveragePerSec    *float64 `json:"coverage_per_wall_sec,omitempty"`
	CoveragePerKToken *float64 `json:"coverage_per_1k_xm_tokens,omitempty"`
	// RedactionLeaks counts fixture-planted secrets that reached the model verbatim.
	// A leak is charged to one lane only: its first carrier's lane, or the engine lane
	// when that would be the memory lane and the run seeded no memory to score.
	RedactionLeaks int `json:"redaction_leaks"`
	// ReducedResults counts the run's search results the product compacted into an
	// evidence pointer: their projection was not read for hits, so a gold item it may
	// have carried scores as uncovered. The count marks a run whose coverage is a lower
	// bound, rather than silently penalising the arm that compacts more.
	ReducedResults int `json:"reduced_results,omitempty"`
}

// goldHit is one ranked delivery or edited range: a path and, when known, its 1-based
// inclusive line span. Start 0 is a path-only hit, which covers the whole file. Lines
// are the added lines inside the range (edit hits only), used to match an edit the
// agent shifted by inserting lines earlier in the file. Result is the 0-based index of
// the tool result that delivered the hit: one result listing three symbols of one file
// is one delivery, not three redundant ones.
type goldHit struct {
	Path       string
	Start, End int
	Lines      []string
	Result     int
}

// overlaps reports whether the hit covers line span [start,end].
func (h goldHit) overlaps(start, end int) bool {
	if h.Start <= 0 {
		return true // path-only
	}
	return h.Start <= end && start <= h.End
}

// containsAll reports whether every line of want occurs among the hit's added lines.
func (h goldHit) containsAll(want []string) bool {
	for _, w := range want {
		found := false
		for _, l := range h.Lines {
			if l == w {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// goldItem is one gold entry in the shape every granularity has.
type goldItem struct {
	path       string
	start, end int
	// wholeFile is a file-granularity item: any delivery naming the path covers it,
	// whatever line it carries.
	wholeFile bool
	// bytes of the item's extent when it was measured (span granularity only)
	bytes int
	// refLines are the reference patch's own added lines inside an EditLoc, so an edit
	// whose line numbers shifted still matches by content.
	refLines []string
}

// coveredBy reports whether the ranked hit covers this item.
func (it goldItem) coveredBy(h goldHit) bool {
	return h.Path == it.path && (it.wholeFile || h.overlaps(it.start, it.end))
}

// coveredByEdit reports whether the agent's edit covers this item: a range overlap, or,
// for an EditLoc, the reference's own added lines wherever the edit moved them.
func (it goldItem) coveredByEdit(h goldHit) bool {
	return h.Path == it.path && (it.wholeFile || h.overlaps(it.start, it.end) || (len(it.refLines) > 0 && h.containsAll(it.refLines)))
}

// goldTally is the per-item tally every lane reduces to: in how many distinct tool
// results each item was delivered, its first 0-based rank (-1 when never ranked),
// whether an edit covered it, and (span granularity) its measured bytes.
type goldTally struct {
	items     int
	hits      []int
	first     []int
	edited    []bool
	bytes     []int
	delivered int
}

// result folds a tally into the reported score. nil when there is no gold.
func (tl *goldTally) result(mode, gran, lane string, toolCalls int, wallMS int64, xmBytes int) *GoldResult {
	if tl.items == 0 {
		return nil
	}
	g := &GoldResult{Mode: mode, Granularity: gran, Lane: lane, Items: tl.items, ToolCalls: toolCalls, WallMS: wallMS}
	for i := 0; i < tl.items; i++ {
		covered := tl.hits[i] > 0 || (tl.edited != nil && tl.edited[i])
		if covered {
			g.Covered++
		}
		if tl.hits[i] > 1 {
			g.Redundant++
		}
		if len(tl.bytes) > i && tl.bytes[i] > 0 {
			g.SpanBytesTotal += tl.bytes[i]
			if covered {
				g.SpanBytesCovered += tl.bytes[i]
			}
		}
		if tl.first[i] >= 0 {
			g.Ranks = append(g.Ranks, tl.first[i])
		}
	}
	sort.Ints(g.Ranks)
	g.RankedGold = len(g.Ranks)
	g.Coverage = ratio2(g.Covered, g.Items)
	// Redundancy is a retrieval figure: with no ranked delivery at all, nothing was
	// retrieved, so it is n/a rather than 0.
	if tl.delivered > 0 {
		g.Redundancy = ratio2ptr(g.Redundant, g.Covered)
	}
	// The two lanes' curves have different x axes, so they are reported in different
	// fields: the engine lane ranks against the run's search results, the memory lane
	// against every tool result (its ranks are tool-result indices). Putting both in one
	// column would invite reading numbers that are not on the same scale.
	if lane == LaneMemory {
		g.AUCPerToolResult = aucCoverage(g.Ranks, g.Items, tl.delivered)
	} else {
		g.AUCCoverage = aucCoverage(g.Ranks, g.Items, tl.delivered)
	}
	if g.ToolCalls > 0 {
		v := round6(g.Coverage / float64(g.ToolCalls))
		g.CoveragePerCall = &v
	}
	if g.WallMS > 0 {
		v := round6(g.Coverage / (float64(g.WallMS) / 1000))
		g.CoveragePerSec = &v
	}
	if xmBytes > 0 {
		v := round6(g.Coverage / (float64(estTokens(xmBytes)) / 1000))
		g.CoveragePerKToken = &v
	}
	return g
}

// scoreGold scores one run's engine-lane gold: delivered is every ranked search hit,
// each carrying the index of the tool result that delivered it, and deliveries is how
// many ranked search results there were. An item is delivered once per result however
// many of its symbols one result lists. Edits are the added lines the agent's diff
// wrote on the paths it changed. It returns nil when the task has no code gold.
func scoreGold(t *Task, delivered, edits []goldHit, deliveries int, touched []string, toolCalls int, wallMS int64, xmBytes int) *GoldResult {
	items := goldItems(t)
	if len(items) == 0 {
		return nil
	}
	tl := &goldTally{items: len(items), hits: make([]int, len(items)), first: make([]int, len(items)),
		edited: make([]bool, len(items)), bytes: make([]int, len(items)), delivered: deliveries}
	for i := range tl.first {
		tl.first[i] = -1
		tl.bytes[i] = items[i].bytes
	}
	for i, it := range items {
		last := -1
		for _, d := range delivered {
			if d.Result == last || !it.coveredBy(d) {
				continue
			}
			tl.hits[i]++
			last = d.Result
			if tl.first[i] < 0 || d.Result < tl.first[i] {
				tl.first[i] = d.Result
			}
		}
	}
	// A change can cover a gold item too: a changed file at file granularity, and an
	// edit inside a span, a symbol or an edit loc. Redundancy stays retrieval-focused
	// (an item a ranked result delivered more than once), so an eight-hunk rewrite of
	// one file is not called eight redundant retrievals.
	touchedSet := map[string]bool{}
	for _, p := range touched {
		touchedSet[p] = true
	}
	for i, it := range items {
		if t.Granularity == GranularityFile {
			tl.edited[i] = touchedSet[it.path]
			continue
		}
		for _, e := range edits {
			if it.coveredByEdit(e) {
				tl.edited[i] = true
				break
			}
		}
	}
	return tl.result(t.GroundTruthMode, t.Granularity, LaneEngine, toolCalls, wallMS, xmBytes)
}

// scoreMemoryGold scores one run's memory-lane gold: every seeded memory is an item,
// covered when a tool result delivered it, and ranked by the index of the tool result
// that first delivered it. An item delivered once (by one result) is not redundant, so
// this lane can be non-zero only when a recall repeated the memory. It returns nil when
// the task seeds no memory.
func scoreMemoryGold(t *Task, xm []ToolResult, seeds []SeedResult, toolCalls int, wallMS int64, xmBytes int) *GoldResult {
	if t.Memory == nil || len(t.Memory.Seed) == 0 {
		return nil
	}
	entryKeys := map[string]string{}
	for _, s := range seeds {
		if s.EntryID != "" {
			entryKeys[s.EntryID] = s.Key
		}
	}
	perResult, _, _, _ := scanDeliveries(t.ID, t.Memory.Seed, xm, entryKeys)
	index := map[string]int{}
	for i, s := range t.Memory.Seed {
		index[s.Key] = i
	}
	tl := &goldTally{items: len(t.Memory.Seed), hits: make([]int, len(t.Memory.Seed)), first: make([]int, len(t.Memory.Seed)), edited: make([]bool, len(t.Memory.Seed))}
	for i := range tl.first {
		tl.first[i] = -1
	}
	// The trajectory is per tool result: an item is ranked by the first result that
	// delivered it, and the x axis is every tool result the run made, so a memory
	// recalled on the first of three calls scores higher than one recalled on the last.
	for i, entries := range perResult {
		for _, e := range entries {
			j, ok := index[e.key]
			if !ok {
				continue
			}
			tl.hits[j]++
			if tl.first[j] < 0 {
				tl.first[j] = i
			}
		}
	}
	tl.delivered = len(perResult)
	return tl.result(t.GroundTruthMode, GranularityMemory, LaneMemory, toolCalls, wallMS, xmBytes)
}

// goldItems flattens a task's code gold into items of its declared granularity.
func goldItems(t *Task) []goldItem {
	switch t.Granularity {
	case GranularityFile:
		out := make([]goldItem, 0, len(t.GoldFiles))
		for _, p := range t.GoldFiles {
			out = append(out, goldItem{path: p, wholeFile: true})
		}
		return out
	case GranularitySymbol:
		out := make([]goldItem, 0, len(t.GoldSymbols))
		for _, s := range t.GoldSymbols {
			out = append(out, goldItem{path: s.Path, start: s.Start, end: s.End})
		}
		return out
	case GranularitySpan:
		out := make([]goldItem, 0, len(t.GoldSpans))
		for _, s := range t.GoldSpans {
			out = append(out, goldItem{path: s.Path, start: s.Start, end: s.End, bytes: spanBytes(s)})
		}
		return out
	case GranularityEditLoc:
		out := make([]goldItem, 0, len(t.GoldEditLocs))
		for _, l := range t.GoldEditLocs {
			out = append(out, goldItem{path: l.Path, start: l.Start, end: l.End, refLines: l.RefLines})
		}
		return out
	}
	return nil
}

func spanBytes(s GoldSpan) int {
	if !s.Measured || s.EndByte < s.StartByte {
		return 0
	}
	return s.EndByte - s.StartByte
}

// aucCoverage is the mean, over the ranked deliveries, of the fraction of gold covered
// by that delivery: step x is the fraction covered by the first x deliveries, and the
// score is their average. Every gold item found by the first delivery scores 1.0; the
// curve is bounded by 1 by construction, so several items sharing a rank are counted
// at once and nothing is clamped. nil when no gold item was ranked.
func aucCoverage(ranks []int, gold, delivered int) *float64 {
	if gold == 0 || len(ranks) == 0 {
		return nil
	}
	// Several gold items can be first hit at the same rank (a query per gold file all
	// found at rank 0), so each rank counts how many items it delivered. The x axis is
	// the deliveries that happened (not the gold count, and not the ranked count): a run
	// that found every item by its first delivery scores 1.0.
	n := max(delivered, 1)
	foundAt := make([]int, n)
	for _, r := range ranks {
		if r >= 0 && r < n {
			foundAt[r]++
		}
	}
	covered, sum := 0, 0.0
	for x := 1; x <= n; x++ {
		covered += foundAt[x-1]
		sum += float64(covered) / float64(gold)
	}
	v := round6(sum / float64(n))
	return &v
}

func ratio2(n, d int) float64 {
	if d == 0 {
		return 0
	}
	return round6(float64(n) / float64(d))
}

func ratio2ptr(n, d int) *float64 {
	if d == 0 {
		return nil
	}
	v := round6(float64(n) / float64(d))
	return &v
}

// goldHitsFromSearch reads the ranked hits one search tool result carries: each hit's
// path and 1-based line span, all tagged with the result's index. A result that is not
// JSON, or carries no hits, yields nothing rather than an error: the run still scores
// what it edited.
func goldHitsFromSearch(text string, result int) []goldHit {
	doc, ok := firstJSONValue(text)
	if !ok {
		return nil
	}
	var out []goldHit
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			if list, ok := t["hits"].([]any); ok {
				for _, h := range list {
					m := obj(h)
					path := str(m["path"])
					if path == "" {
						continue
					}
					hit := goldHit{Path: path, Result: result}
					if ln, ok := m["lines"].([]any); ok && len(ln) == 2 {
						a, aok := ln[0].(float64)
						b, bok := ln[1].(float64)
						if aok && bok && a >= 1 && b >= a {
							hit.Start, hit.End = int(a), int(b)
						}
					}
					if hit.Start == 0 {
						if line, ok := m["line"].(float64); ok && line >= 1 {
							hit.Start, hit.End = int(line), int(line)
						}
					}
					out = append(out, hit)
				}
				return // one hits list per result; nested lists do not restate it
			}
			for _, k := range sortedKeys(t) {
				walk(t[k])
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(doc)
	return out
}

// redactionLeaksByLane attributes each planted secret to the lane of the first xMustard
// result that delivered it verbatim, so one leaked secret is one count rather than one
// per lane. A search result's leak is the engine lane's; a recall or ground result's is
// the memory lane's; any other tool's is the engine lane's (the run-level code lane).
func redactionLeaksByLane(t *Task, xm []ToolResult) (engine, memory int) {
	for _, secret := range t.Redactions {
		i := firstLeakResult(secret, xm)
		if i < 0 {
			continue
		}
		if toolLane(xm[i].Tool) == LaneMemory {
			memory++
		} else {
			engine++
		}
	}
	return engine, memory
}

// firstLeakResult is the index of the first xMustard result carrying secret verbatim,
// or -1 when none does.
func firstLeakResult(secret string, xm []ToolResult) int {
	if secret == "" {
		return -1
	}
	for i, r := range xm {
		if strings.Contains(r.Text, secret) {
			return i
		}
	}
	return -1
}

// toolLane names the retrieval lane whose gold a tool's results can cover: the memory
// lane is served by recall and ground, everything else is the engine lane.
func toolLane(tool string) string {
	switch tool {
	case "recall", "ground":
		return LaneMemory
	}
	return LaneEngine
}

// reducedDelivery reports whether a tool result is a compacted projection: the product
// served an evidence pointer (a recovery handle plus the byte note) instead of the
// result's body. When its projection carries no hits, the transcript cannot show what
// the search delivered, so the scoring counts it (ReducedResults) and the run's coverage
// reads as a lower bound rather than penalising the arm that compacts more.
func reducedDelivery(text string) bool {
	return strings.Contains(text, "[xmustard evidence]") && strings.Contains(text, " result reduced from ")
}

// diffEditSpans turns a unified diff into the 1-based inclusive line ranges it writes in
// each file's new content, so EditLoc gold and symbol coverage are scored from the
// harness's own diff.patch rather than a client self-report. Only added lines ("+")
// count: the hunk header's range also covers unchanged context, so reading "+c,d" as
// the edit would let an edit three lines above gold count as covering it. Adjacent
// added lines, and added lines separated by one unchanged line, become one range.
func diffEditSpans(patch string) []goldHit {
	var out []goldHit
	for _, f := range parsePatch(patch) {
		var hits []goldHit
		for _, h := range f.Hunks {
			for _, a := range h.Added {
				if n := len(hits); n > 0 && a.Line <= hits[n-1].End+2 {
					hits[n-1].End = a.Line
					hits[n-1].Lines = append(hits[n-1].Lines, a.Text)
					continue
				}
				hits = append(hits, goldHit{Path: f.Path, Start: a.Line, End: a.Line, Lines: []string{a.Text}})
			}
		}
		out = append(out, hits...)
	}
	return out
}
