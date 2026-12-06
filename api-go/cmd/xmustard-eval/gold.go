package main

import (
	"sort"
	"strconv"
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
//   - AUC-Coverage: the area under the delivery coverage-vs-rank curve, normalised
//     against the best possible curve, so covering every gold item on the first results
//     is 1.0 and finding only the last item is small. It is a retrieval metric: an item
//     covered only by the edit does not raise it.
//
// Gold is this repository's own, produced from the checked-in fixtures. It is
// methodology-inspired by ContextBench and cites it as a reference, not proof (OQ-N30);
// a reference-mode row is kept apart and never pooled with own gold.
//
// Trajectory normalisation is agent-independent: coverage is also stated per tool call,
// per wall second and per 1,000 bytes of xMustard output, all from the harness's own
// counts, so a verbose agent is not rewarded over a terse one and nothing depends on a
// client's self-report.

// GoldResult is one run's score against its task's gold.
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
	// AUCCoverage is nil (n/a) when no ranked delivery hit any gold item.
	AUCCoverage *float64 `json:"auc_coverage,omitempty"`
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
	RedactionLeaks int `json:"redaction_leaks"`
}

// goldHit is one ranked delivery or edited range: a path and, when known, its 1-based
// inclusive line span. Start 0 is a path-only hit, which covers the whole file.
type goldHit struct {
	Path       string
	Start, End int
}

// overlaps reports whether the hit covers line span [start,end].
func (h goldHit) overlaps(start, end int) bool {
	if h.Start <= 0 {
		return true // path-only
	}
	return h.Start <= end && start <= h.End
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
}

// coveredBy reports whether the hit covers this item.
func (it goldItem) coveredBy(h goldHit) bool {
	return h.Path == it.path && (it.wholeFile || h.overlaps(it.start, it.end))
}

// scoreGold scores one run against its task's gold: delivered is every ranked tool hit
// in order, edits are the line ranges the agent's diff wrote and touched the paths it
// changed. It returns nil when the task has no gold to score.
func scoreGold(t *Task, delivered, edits []goldHit, touched []string, toolCalls int, wallMS int64, xmBytes int) *GoldResult {
	g := &GoldResult{Mode: t.GroundTruthMode, Granularity: t.Granularity, Lane: t.Lane(), ToolCalls: toolCalls, WallMS: wallMS}
	items := goldItems(t)
	if len(items) == 0 {
		return nil
	}
	g.Items = len(items)
	first := make([]int, len(items)) // -1 = never delivered ranked
	hits := make([]int, len(items))
	for i := range first {
		first[i] = -1
	}
	for rank, d := range delivered {
		for i, it := range items {
			if !it.coveredBy(d) {
				continue
			}
			hits[i]++
			if first[i] < 0 {
				first[i] = rank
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
	edited := make([]bool, len(items))
	for i, it := range items {
		if t.Granularity == GranularityFile {
			edited[i] = touchedSet[it.path]
			continue
		}
		for _, e := range edits {
			if e.Path == it.path && e.overlaps(it.start, it.end) {
				edited[i] = true
				break
			}
		}
	}
	for i, it := range items {
		if hits[i] > 0 || edited[i] {
			g.Covered++
		}
		if hits[i] > 1 {
			g.Redundant++
		}
		if it.bytes > 0 {
			g.SpanBytesTotal += it.bytes
			if hits[i] > 0 || edited[i] {
				g.SpanBytesCovered += it.bytes
			}
		}
		if first[i] >= 0 {
			g.Ranks = append(g.Ranks, first[i])
		}
	}
	sort.Ints(g.Ranks)
	g.RankedGold = len(g.Ranks)
	g.Coverage = ratio2(g.Covered, g.Items)
	// Redundancy is a retrieval figure: with no ranked delivery at all, nothing was
	// retrieved, so it is n/a rather than 0.
	if len(delivered) > 0 {
		g.Redundancy = ratio2ptr(g.Redundant, g.Covered)
	}
	g.AUCCoverage = aucCoverage(g.Ranks, g.Items, len(delivered))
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

// goldItems flattens a task's gold into items of its declared granularity.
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
			out = append(out, goldItem{path: l.Path, start: l.Start, end: l.End})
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

// aucCoverage is the area under the coverage-vs-rank step curve, normalised against the
// best possible curve. The x axis has one step per ranked delivery (at least one per
// gold item); at step x the curve is the fraction of gold covered by the first x
// deliveries. The best curve adds one gold item at every step from the first, so a
// perfect ranking scores 1.0. nil when no gold item was ranked.
func aucCoverage(ranks []int, gold, delivered int) *float64 {
	if gold == 0 || len(ranks) == 0 {
		return nil
	}
	// Several gold items can be first hit at the same rank (a query per gold file all
	// found at rank 0), so each rank counts how many items it delivered.
	n := max(delivered, len(ranks), gold)
	foundAt := make([]int, n)
	for _, r := range ranks {
		if r >= 0 && r < n {
			foundAt[r]++
		}
	}
	areaOf := func(at func(x int) int) float64 {
		covered, sum := 0, 0.0
		for x := 1; x <= n; x++ {
			covered += at(x - 1)
			sum += float64(covered) / float64(gold)
		}
		return sum / float64(n)
	}
	got := areaOf(func(x int) int { return foundAt[x] })
	best := areaOf(func(x int) int {
		if x < gold {
			return 1
		}
		return 0
	})
	if best == 0 {
		return nil
	}
	v := round6(got / best)
	if v > 1 {
		v = 1
	}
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

// goldHitsFromSearch reads the ranked hits a search tool result carries: each hit's path
// and 1-based line span. A result that is not JSON, or carries no hits, yields nothing
// rather than an error: the run still scores what it edited.
func goldHitsFromSearch(text string) []goldHit {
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
					hit := goldHit{Path: path}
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

// redactionLeaks counts a task's planted secret values that reached the model verbatim
// in any xMustard tool result. The product redacts them before delivery, so a verbatim
// hit is a leak; each planted value counts once however often it appears.
func redactionLeaks(t *Task, xm []ToolResult) int {
	n := 0
	for _, secret := range t.Redactions {
		if secret == "" {
			continue
		}
		for _, r := range xm {
			if strings.Contains(r.Text, secret) {
				n++
				break
			}
		}
	}
	return n
}

// diffEditSpans turns a unified diff into the 1-based inclusive line ranges it writes in
// each file's new content, so EditLoc gold and symbol coverage are scored from the
// harness's own diff.patch rather than a client self-report.
func diffEditSpans(patch string) []goldHit {
	var out []goldHit
	path := ""
	for _, line := range strings.Split(patch, "\n") {
		if p, ok := strings.CutPrefix(line, "+++ b/"); ok {
			path = p
			continue
		}
		// any other +++ header ends the previous file: a deleted file's +++ /dev/null
		// must not leave its hunks attributed to the file before it.
		if strings.HasPrefix(line, "+++ ") {
			path = ""
			continue
		}
		if !strings.HasPrefix(line, "@@ ") || path == "" {
			continue
		}
		plus := strings.Index(line, " +")
		if plus < 0 {
			continue
		}
		rest := line[plus+2:]
		if end := strings.Index(rest, " "); end >= 0 {
			rest = rest[:end]
		}
		start, count := rest, 1
		if comma := strings.Index(rest, ","); comma >= 0 {
			start, count = rest[:comma], 0
			if n, err := strconv.Atoi(rest[comma+1:]); err == nil {
				count = n
			}
		}
		n, err := strconv.Atoi(start)
		if err != nil || count == 0 {
			continue
		}
		out = append(out, goldHit{Path: path, Start: n, End: n + count - 1})
	}
	return out
}
