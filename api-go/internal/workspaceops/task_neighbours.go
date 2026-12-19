// SPDX-License-Identifier: MIT
// Copyright 2026 xMustard contributors

package workspaceops

// The neighbour lane of `search mode=task` (C-FRAMES.2). The symbols a task names most
// directly (the top TaskMaxNeighbourSeeds frame or identifier symbols of the fused
// answer, taken before the limit cuts it, so the page does not depend on the limit)
// are where its change starts, and the code it must touch next is often one call away:
// the function that calls the crashing one with a bad argument, or the helper the named
// method delegates to. For each seed the lane reads its direct callers and callees with
// the core's symbol-context read (`symbolgraph context`, what `explain symbol=` answers)
// in its edge-only form (`--edges-only`: index reads alone, no file read, no snippet and
// no complexity, which inside the resident service would start a one-shot child), and a
// neighbour enters only when its name path matches at least one of the task's concept
// words, so the lane adds the neighbours the task's own wording points at, never a
// seed's whole call neighbourhood. Its ranks are offset by taskNeighbourRankOffset in
// the fusion, and each range's why names the seed, the direction and the matched words.
//
// A neighbour is placed on the line the context read gives it, and the why says which
// line that is:
//
//   - a callee on its declaration's name line (`its callee, declared at <path:line>`;
//     one the resolver bound only by a unique name says so, as below);
//   - a caller the scope resolver bound on its first call of the seed: a CALL or
//     MEMBER_CALL reference to the name the call was bound through (`ar` for
//     `import { allowRequest as ar }`), to another alias its file imports the seed
//     under, or to the seed's name (`its caller, calling it at <path:line>`), when its
//     references prove that line is a call of the seed (the core's reference_lines
//     names the narrow cases where that proof's premise fails);
//   - a scope-bound caller whose references do not prove it (a namesake it calls first,
//     say) on its own declaration's name line
//     (`its caller, declared at <path:line>`, and the why says no line in it is proven
//     to be the call);
//   - a caller of a language without the scope resolver on its first reference to the
//     seed's name (`calling it at`, and the why says the call is a name match);
//   - a caller the resolver bound only by a unique name (its global tier, provenance
//     `lexical`) on its own declaration's name line, since the core reads no call line
//     for it (`its caller, declared at <path:line>`, and the why says the call is a
//     unique-name match, not a scope proof).
//
// The read's own completeness travels with it: a context the core marks `lower_bound`
// (edges past its per-direction cap, references it could not bind, a language without
// the resolver) and a degradation it names (the code index not answering the read, for
// one) become the lane's degradations, so a short or missing neighbour list never reads
// as complete.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"xmustard/api-go/internal/rustcore"
)

// TaskMaxNeighbourSeeds is the most seeds whose callers and callees one answer reads.
const TaskMaxNeighbourSeeds = 3

// taskMaxNeighbours bounds the neighbour lane's ranges.
const taskMaxNeighbours = TaskMaxRanges

// taskNeighbourEdge is one direct caller or callee of a seed.
type taskNeighbourEdge struct {
	NamePath   string `json:"name_path"`
	Kind       string `json:"kind"`
	Path       string `json:"path"`
	Line       int    `json:"line"`
	UID        string `json:"uid"`
	Relation   string `json:"relation"`
	Layer      int    `json:"layer"`
	Provenance string `json:"provenance"`
	// LineIsDeclaration is set when the core placed an incoming edge on the caller's
	// declaration, not on a reference it proved is the call.
	LineIsDeclaration bool `json:"line_is_declaration"`
	// Caller is set for an incoming edge: the neighbour calls the seed.
	Caller bool `json:"-"`
}

// taskNeighbourContext is one seed's context read as the lane uses it.
type taskNeighbourContext struct {
	Edges []taskNeighbourEdge
	// ResolvedLanguage is set when the seed's language has the scope resolver.
	ResolvedLanguage bool
	// LowerBound is set when the core marks the read `lower_bound`; Causes are its
	// causes. Degradations are the ones the core named.
	LowerBound   bool
	Causes       []string
	Degradations []string
}

// taskNeighbourRead reads one seed's direct callers and callees. A read that reaches no
// symbol that is the seed answers no edges and a degradation naming why, so an empty
// lane never reads as "no neighbour matched". Tests replace it.
var taskNeighbourRead = readTaskNeighbours

// taskNeighbourSymbol is a symbol as the context read names it.
type taskNeighbourSymbol struct {
	Path  string `json:"path"`
	Lines [2]int `json:"lines"`
	UID   string `json:"uid"`
}

// TaskNeighbourMaxReads bounds one seed's context reads: by UID, by name path when the
// UID no longer resolves, and by a candidate's UID when the name path is ambiguous. One
// answer makes at most TaskMaxNeighbourSeeds * TaskNeighbourMaxReads reads.
const TaskNeighbourMaxReads = 3

// readTaskNeighbours asks the core for the seed's edge-only context: by its UID when a
// lane carried one (falling back to its name path when the UID no longer resolves), else
// by its name path, picking among namesakes the one in the seed's file at the seed's
// lines. A read that reaches no symbol that is the seed (another symbol, none, or an
// ambiguous name whose listed candidates do not hold it) answers a degradation naming
// the seed and the outcome, and no edges.
func readTaskNeighbours(ctx context.Context, root, workspaceID string, flags []string, seed TaskRange) (*taskNeighbourContext, error) {
	at := seed.Path
	if len(seed.Lines) > 0 {
		at = fmt.Sprintf("%s:%d", seed.Path, seed.Lines[0])
	}
	unread := func(why string) *taskNeighbourContext {
		return &taskNeighbourContext{Degradations: []string{fmt.Sprintf(
			"the callers and callees of %s (%s) are not listed: %s", seed.Name, at, why)}}
	}
	target := seed.uid
	if target == "" {
		target = seed.Name
	}
	why := "the seed has no UID or name path to read"
	for attempt := 0; attempt < TaskNeighbourMaxReads && target != ""; attempt++ {
		// the subcommand leads as a literal, which the core-call scan reads
		args := []string{"context"}
		args = append(append(append(args, flags...), "--edges-only"), root, workspaceID, target)
		out, err := rustcore.RunSymbolgraph(ctx, args...)
		if err != nil {
			return nil, err
		}
		var res struct {
			Found               bool                  `json:"found"`
			Ambiguous           bool                  `json:"ambiguous"`
			Symbol              taskNeighbourSymbol   `json:"symbol"`
			Candidates          []taskNeighbourSymbol `json:"candidates"`
			TotalCandidates     int                   `json:"total_candidates"`
			CandidatesTruncated bool                  `json:"candidates_truncated"`
			Incoming            []taskNeighbourEdge   `json:"incoming"`
			Outgoing            []taskNeighbourEdge   `json:"outgoing"`
			Truncated           bool                  `json:"truncated"`
			Degradations        []string              `json:"degradations"`
			Epistemic           struct {
				Completeness     string   `json:"completeness"`
				ResolvedLanguage bool     `json:"resolved_language"`
				Causes           []string `json:"causes"`
			} `json:"epistemic"`
		}
		if err := json.Unmarshal(out, &res); err != nil {
			return nil, fmt.Errorf("decode the context of %s: %w", target, err)
		}
		if res.Found {
			if !taskNeighbourIsSeed(res.Symbol, seed) {
				return unread(fmt.Sprintf("the read of %s answered another symbol (%s:%d)",
					target, res.Symbol.Path, res.Symbol.Lines[0])), nil
			}
			for i := range res.Incoming {
				res.Incoming[i].Caller = true
			}
			got := &taskNeighbourContext{
				Edges:            append(res.Incoming, res.Outgoing...),
				ResolvedLanguage: res.Epistemic.ResolvedLanguage,
				LowerBound:       res.Epistemic.Completeness != "exact",
				Causes:           res.Epistemic.Causes,
				Degradations:     res.Degradations,
			}
			if res.Truncated && len(got.Causes) == 0 {
				got.LowerBound = true
				got.Causes = []string{"edges past the core's per-direction cap are not listed"}
			}
			return got, nil
		}
		if len(res.Degradations) > 0 {
			// the read did not reach a symbol table (the code index not answering it)
			return &taskNeighbourContext{Degradations: res.Degradations}, nil
		}
		next := ""
		switch {
		case res.Ambiguous:
			for _, c := range res.Candidates {
				if taskNeighbourIsSeed(c, seed) && c.UID != target {
					next = c.UID
					break
				}
			}
			if next == "" {
				total := max(res.TotalCandidates, len(res.Candidates))
				why = fmt.Sprintf("%s names %d symbols and none of the %d listed is the seed", target, total, len(res.Candidates))
				if res.CandidatesTruncated {
					why += " (the core lists the first " + fmt.Sprint(len(res.Candidates)) + "; the rest are cut)"
				}
			}
		case target == seed.uid && seed.Name != "" && seed.Name != target:
			// the UID no longer resolves (the index changed since the lane read it)
			next = seed.Name
			why = fmt.Sprintf("its UID %s resolves to no symbol", target)
		default:
			why = fmt.Sprintf("%s resolves to no symbol", target)
		}
		target = next
	}
	return unread(why), nil
}

// taskNeighbourIsSeed reports whether a symbol the core named is the seed: its file, and
// its lines opening where the seed's do.
func taskNeighbourIsSeed(s taskNeighbourSymbol, seed TaskRange) bool {
	return s.Path == seed.Path && len(seed.Lines) > 0 && s.Lines[0] == seed.Lines[0]
}

// taskNeighbourSeeds is the top TaskMaxNeighbourSeeds symbol ranges of a fused page that
// a frame or identifier produced.
func taskNeighbourSeeds(fused []TaskRange) []TaskRange {
	var seeds []TaskRange
	for _, r := range fused {
		if len(seeds) >= TaskMaxNeighbourSeeds {
			break
		}
		if r.Kind == "symbol" && (slices.Contains(r.Lanes, laneFrame) || slices.Contains(r.Lanes, laneIdentifier)) {
			seeds = append(seeds, r)
		}
	}
	return seeds
}

// taskNeighbourLane answers the neighbour lane for seeds: each seed's direct callers and
// callees (CALLS edges) whose name path matches a concept word, admitted by path_glob,
// ordered by seed, then by matched words (most first), callers before callees, then path
// and line; one range per neighbour, at most taskMaxNeighbours.
func taskNeighbourLane(ctx context.Context, root, workspaceID string, seeds []TaskRange, concepts []string, admit func(string) bool) ([]TaskRange, []string) {
	if len(seeds) == 0 || len(concepts) == 0 {
		return nil, nil
	}
	flags := taskEnsureCodeIndex(ctx, root).flags()
	type found struct {
		seed     int
		edge     taskNeighbourEdge
		terms    []string
		resolved bool
	}
	var all []found
	var failed error
	var degr []string
	note := func(d string) {
		if !slices.Contains(degr, d) {
			degr = append(degr, d)
		}
	}
	for si, seed := range seeds {
		got, err := taskNeighbourRead(ctx, root, workspaceID, flags, seed)
		if err != nil {
			if failed == nil {
				failed = err
			}
			continue
		}
		if got == nil {
			continue
		}
		for _, d := range got.Degradations {
			note("neighbour lane: " + d)
		}
		if got.LowerBound {
			cause := "the core marks the read lower_bound"
			if len(got.Causes) > 0 {
				cause = strings.Join(got.Causes, "; ")
			}
			note(fmt.Sprintf("neighbour lane: the callers and callees of %s are a lower bound: %s", seed.Name, cause))
		}
		for _, e := range got.Edges {
			if e.Relation != "CALLS" || (e.Layer != 0 && e.Layer != 1) || e.Path == "" || e.Line <= 0 || !admit(e.Path) {
				continue
			}
			if terms := taskConceptMatches(e.NamePath, concepts); len(terms) > 0 {
				all = append(all, found{seed: si, edge: e, terms: terms, resolved: got.ResolvedLanguage})
			}
		}
	}
	slices.SortStableFunc(all, func(a, b found) int {
		switch {
		case a.seed != b.seed:
			return a.seed - b.seed
		case len(a.terms) != len(b.terms):
			return len(b.terms) - len(a.terms)
		case a.edge.Caller != b.edge.Caller:
			if a.edge.Caller {
				return -1
			}
			return 1
		case a.edge.Path != b.edge.Path:
			return strings.Compare(a.edge.Path, b.edge.Path)
		case a.edge.Line != b.edge.Line:
			return a.edge.Line - b.edge.Line
		}
		return strings.Compare(a.edge.NamePath, b.edge.NamePath)
	})
	var out []TaskRange
	seen := map[string]bool{}
	for _, f := range all {
		if len(out) >= taskMaxNeighbours {
			break
		}
		key := f.edge.UID
		if key == "" {
			key = fmt.Sprintf("%s\x00%s\x00%d", f.edge.Path, f.edge.NamePath, f.edge.Line)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		seed := seeds[f.seed]
		rel, binding := taskNeighbourRelation(f.edge, f.resolved)
		quoted := make([]string, len(f.terms))
		for i, t := range f.terms {
			quoted[i] = "`" + t + "`"
		}
		why := fmt.Sprintf("lane=neighbour: neighbour of %s (%s %s:%d) matching %s",
			seed.Name, rel, f.edge.Path, f.edge.Line, strings.Join(quoted, ", ")) + binding
		// the note is the whole why, so a range another lane also found keeps the
		// neighbour's seed, edge, line and words (`; also lane=neighbour: ...`)
		out = append(out, TaskRange{
			Kind:  "symbol",
			Path:  f.edge.Path,
			Lines: []int{f.edge.Line, f.edge.Line},
			Name:  f.edge.NamePath,
			Why:   why,
			Lanes: []string{laneNeighbour},
			uid:   f.edge.UID,
			note:  why,
		})
	}
	if failed != nil {
		degr = append(degr, "neighbour lane: a caller and callee read failed: "+failed.Error())
	}
	return out, degr
}

// taskNeighbourRelation is how a neighbour's why names its edge: the direction and what
// the line it is placed on is, and a clause naming a binding that is not a scope proof.
// resolved is whether the seed's language has the scope resolver: without it every
// caller is a name match on its first reference; with it a `lexical` caller is the
// resolver's global tier, bound by a unique name, and the core reads no call line for
// it, so its line is its own declaration's; a scope-bound caller the core could not
// place on a proven call (line_is_declaration) sits on its declaration too.
func taskNeighbourRelation(e taskNeighbourEdge, resolved bool) (rel, binding string) {
	switch {
	case !e.Caller && e.Provenance == "lexical":
		return "its callee, declared at", "; the call binds by a unique name, not a scope proof"
	case !e.Caller:
		return "its callee, declared at", ""
	case e.LineIsDeclaration && e.Provenance != "lexical":
		return "its caller, declared at", "; no line in it is proven to be the call"
	case !resolved:
		return "its caller, calling it at", "; the call is a name match (no scope resolver for its language)"
	case e.Provenance == "lexical":
		return "its caller, declared at", "; the call binds by a unique name, not a scope proof"
	}
	return "its caller, calling it at", ""
}

// taskConceptMatches is the task's concept words a name path matches, in the concepts'
// order: a word of the name path (split at separators and case changes, lowercased)
// equal to the concept, or one a prefix of the other when the shorter has at least four
// letters (`session` and `sessions`, `retry` and `retrying`).
func taskConceptMatches(namePath string, concepts []string) []string {
	words := taskNameWords(namePath)
	var out []string
	for _, c := range concepts {
		for _, w := range words {
			if c == w || (min(len(c), len(w)) >= 4 && (strings.HasPrefix(w, c) || strings.HasPrefix(c, w))) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// taskNameWords splits a name path into lowercase words at every non-alphanumeric rune
// and at case changes: `TokenBucket/allowN` is token, bucket, allow, n, and an acronym
// stays one word (`HTTPServer` is http, server).
func taskNameWords(name string) []string {
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	runes := []rune(name)
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) {
			prev := cur[len(cur)-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return words
}
