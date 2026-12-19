// SPDX-License-Identifier: MIT
// Copyright 2026 xMustard contributors

package workspaceops

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// C-FRAMES.2 (c): the neighbour lane of search mode=task.

// useTaskNeighbourStub answers the neighbour lane's read from a table keyed by the seed's
// name path for one test (an exact read of a resolved language), and returns the seeds it
// was asked for.
func useTaskNeighbourStub(t *testing.T, edges map[string][]taskNeighbourEdge) *[]string {
	t.Helper()
	contexts := map[string]*taskNeighbourContext{}
	for name, e := range edges {
		contexts[name] = &taskNeighbourContext{Edges: e, ResolvedLanguage: true}
	}
	return useTaskNeighbourContexts(t, contexts)
}

// useTaskNeighbourContexts answers the neighbour lane's read with whole context reads.
func useTaskNeighbourContexts(t *testing.T, contexts map[string]*taskNeighbourContext) *[]string {
	t.Helper()
	orig := taskNeighbourRead
	t.Cleanup(func() { taskNeighbourRead = orig })
	var asked []string
	taskNeighbourRead = func(_ context.Context, _, _ string, _ []string, seed TaskRange) (*taskNeighbourContext, error) {
		asked = append(asked, seed.Name)
		return contexts[seed.Name], nil
	}
	return &asked
}

func call(name, path string, line int, caller bool) taskNeighbourEdge {
	return taskNeighbourEdge{NamePath: name, Kind: "Function", Path: path, Line: line, UID: "uid:" + name,
		Relation: "CALLS", Layer: 1, Provenance: "resolved", Caller: caller}
}

// A neighbour enters only when its name path matches a concept word: of Allow's callers
// and callees, the two whose names carry `token` (one as `tokens`) enter, the caller
// first; a neighbour matching nothing, and a USES edge that does match, do not.
func TestTaskNeighbourEntersOnlyWithAConceptMatch(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, map[string]taskSymbolAnswer{
		"Allow": {UID: "a", Path: "ratelimit/bucket.go", Line: 12, Lines: []int{11, 19}, NamePath: "TokenBucket/Allow", Name: "Allow", Kind: "Method"},
	})
	useTaskRankedLanesOff(t)
	uses := call("tokenCount", "ratelimit/bucket.go", 30, false)
	uses.Relation = "USES"
	asked := useTaskNeighbourStub(t, map[string][]taskNeighbourEdge{"TokenBucket/Allow": {
		call("HandleHealthCheck", "httpapi/handlers.go", 7, true),
		call("refill", "ratelimit/refill.go", 3, false),
		call("takeTokens", "ratelimit/take.go", 5, false),
		call("Limiter/consumeToken", "ratelimit/limiter.go", 21, true),
		uses,
	}})
	ans, err := TaskSearch(context.Background(), dataDir, ws, "Allow consumes a token when the bucket is empty", 10, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*asked, []string{"TokenBucket/Allow"}) {
		t.Fatalf("the identifier's symbol is the one seed read: %v", *asked)
	}
	got := fusedNames(ans.Ranges)
	if !slices.Equal(got, []string{"TokenBucket/Allow", "Limiter/consumeToken", "takeTokens"}) {
		t.Fatalf("the seed, then its two concept-matching neighbours, caller first: %v", got)
	}
	caller := ans.Ranges[1]
	if caller.Kind != "symbol" || caller.Path != "ratelimit/limiter.go" || !slices.Equal(caller.Lines, []int{21, 21}) ||
		!slices.Equal(caller.Lanes, []string{"neighbour"}) ||
		caller.Why != "lane=neighbour: neighbour of TokenBucket/Allow (its caller, calling it at ratelimit/limiter.go:21) matching `consumes`, `token`" {
		t.Fatalf("a caller's range names the seed, the direction and the matched words: %+v", caller)
	}
	if callee := ans.Ranges[2]; !strings.Contains(callee.Why, "(its callee, declared at ratelimit/take.go:5) matching `token`") {
		t.Fatalf("a callee's why: %q", callee.Why)
	}
}

// A task with no concept word reads no neighbour; only the top three frame or
// identifier symbols are seeds; a failed read is named, not fatal.
func TestTaskNeighbourSeedsAndBounds(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	answers := map[string]taskSymbolAnswer{}
	for i, n := range []string{"Alpha", "Beta", "Gamma", "Delta"} {
		answers[n] = taskSymbolAnswer{Path: "src/" + strings.ToLower(n) + ".go", Line: 3, Lines: []int{3, 9}, NamePath: n, Name: n, UID: n + string(rune('0'+i))}
	}
	useTaskSymbolStub(t, answers)
	useTaskRankedLanesOff(t)
	asked := useTaskNeighbourStub(t, nil)
	if _, err := TaskSearch(context.Background(), dataDir, ws, "Alpha Beta", 5, "", ""); err != nil {
		t.Fatal(err)
	}
	if len(*asked) != 0 {
		t.Fatalf("no concept word, no neighbour read: %v", *asked)
	}
	if _, err := TaskSearch(context.Background(), dataDir, ws, "Alpha Beta Gamma Delta retry", 5, "", ""); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*asked, []string{"Alpha", "Beta", "Gamma"}) {
		t.Fatalf("the top %d named symbols are the seeds: %v", TaskMaxNeighbourSeeds, *asked)
	}
	orig := taskNeighbourRead
	t.Cleanup(func() { taskNeighbourRead = orig })
	taskNeighbourRead = func(context.Context, string, string, []string, TaskRange) (*taskNeighbourContext, error) {
		return nil, os.ErrDeadlineExceeded
	}
	ans, err := TaskSearch(context.Background(), dataDir, ws, "Alpha retry", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(ans.Degradations, func(d string) bool { return strings.HasPrefix(d, "neighbour lane: a caller and callee read failed") }) {
		t.Fatalf("a failed read is named: %q", ans.Degradations)
	}
}

// A neighbour fuses at a rank offset of 3: the first neighbour (1/64) ranks below the
// third range of a ranked lane (1/63) and wins only a lane-order tie it is behind.
func TestTaskNeighbourFusesAtAnOffset(t *testing.T) {
	seed := sym(laneIdentifier, "a.go", "Seed", 1, 9)
	nb := sym(laneNeighbour, "n.go", "N", 4, 4)
	got := fuseTaskLanes(map[string][]TaskRange{
		laneIdentifier: {seed},
		laneConcept:    {sym(laneConcept, "c1.go", "C1", 1, 2), sym(laneConcept, "c2.go", "C2", 1, 2), sym(laneConcept, "c3.go", "C3", 1, 2), sym(laneConcept, "c4.go", "C4", 1, 2)},
		laneNeighbour:  {nb},
	})
	if names := fusedNames(got); !slices.Equal(names, []string{"Seed", "C1", "C2", "C3", "C4", "N"}) {
		t.Fatalf("the neighbour ranks as a fourth: %v", names)
	}
	// a neighbour the concept lane also found rises with it
	got = fuseTaskLanes(map[string][]TaskRange{
		laneIdentifier: {seed},
		laneConcept:    {sym(laneConcept, "c1.go", "C1", 1, 2), sym(laneConcept, "n.go", "N", 2, 8)},
		laneNeighbour:  {nb},
	})
	if names := fusedNames(got); !slices.Equal(names, []string{"Seed", "N", "C1"}) {
		t.Fatalf("behind the named seed, a neighbour two lanes found leads: %v", names)
	}
}

// Name words split at separators and case changes, and a concept matches a word equal
// to it or sharing a prefix of four letters or more.
func TestTaskConceptMatches(t *testing.T) {
	for name, want := range map[string][]string{
		"TokenBucket/allowN":  {"token", "bucket", "allow", "n"},
		"HTTPServer.serve_v2": {"http", "server", "serve", "v2"},
		"evict_oldest":        {"evict", "oldest"},
	} {
		if got := taskNameWords(name); !slices.Equal(got, want) {
			t.Errorf("taskNameWords(%q) = %v, want %v", name, got, want)
		}
	}
	concepts := []string{"sessions", "retrying", "bucket", "ret", "token"}
	if got := taskConceptMatches("auth/ValidateSession", concepts); !slices.Equal(got, []string{"sessions"}) {
		t.Errorf("sessions matches Session: %v", got)
	}
	if got := taskConceptMatches("RetryWithBackoff", concepts); !slices.Equal(got, []string{"retrying"}) {
		t.Errorf("retrying matches Retry, and the three-letter `ret` matches nothing: %v", got)
	}
	if got := taskConceptMatches("Tokenizer", []string{"tok"}); len(got) != 0 {
		t.Errorf("a prefix shorter than four letters matches no longer word: %v", got)
	}
}

// The context read: the edge-only form, by UID when the seed has one; a found symbol
// that is not the seed (another file) answers nothing; a caller is marked as one; the
// read's completeness and the core's degradations come with the edges.
func TestReadTaskNeighboursDecodesTheContext(t *testing.T) {
	argsFile := fakeNavCore(t, `{"found":true,"edges_only":true,"symbol":{"path":"src/a.go","lines":[3,9],"uid":"u"},`+
		`"incoming":[{"relation":"CALLS","layer":1,"name_path":"Caller","path":"src/b.go","line":7,"uid":"c","provenance":"scope","line_is_declaration":true}],`+
		`"outgoing":[{"relation":"CALLS","layer":1,"name_path":"Callee","path":"src/c.go","line":2,"uid":"d","provenance":"scope"}],`+
		`"truncated":true,"epistemic":{"completeness":"lower_bound","resolved_language":true,"causes":["edges past 200 per direction are not listed"]}}`)
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	seed := TaskRange{Kind: "symbol", Path: "src/a.go", Name: "A", Lines: []int{3, 9}, uid: "u"}
	got, err := readTaskNeighbours(context.Background(), "/repo", "ws", []string{"--identity-key=K"}, seed)
	if err != nil {
		t.Fatal(err)
	}
	edges := got.Edges
	if len(edges) != 2 || edges[0].NamePath != "Caller" || !edges[0].Caller || edges[1].NamePath != "Callee" || edges[1].Caller {
		t.Fatalf("the caller then the callee, the caller marked: %+v", edges)
	}
	if !edges[0].LineIsDeclaration || edges[1].LineIsDeclaration {
		t.Fatalf("an edge the core placed on its declaration says so: %+v", edges)
	}
	if !got.ResolvedLanguage || !got.LowerBound || !slices.Equal(got.Causes, []string{"edges past 200 per direction are not listed"}) {
		t.Fatalf("the read's completeness comes with it: %+v", got)
	}
	raw, _ := os.ReadFile(argsFile)
	if got := strings.Split(strings.TrimSpace(string(raw)), "\n"); !slices.Equal(got, []string{"symbolgraph", "context", "--identity-key=K", "--edges-only", "/repo", "ws", "u"}) {
		t.Fatalf("argv %q", got)
	}
	seed.Path = "src/other.go"
	if got, err := readTaskNeighbours(context.Background(), "/repo", "ws", nil, seed); err != nil || got == nil || len(got.Edges) != 0 ||
		!slices.Equal(got.Degradations, []string{"the callers and callees of A (src/other.go:3) are not listed: the read of u answered another symbol (src/a.go:3)"}) {
		t.Fatalf("a symbol that is not the seed answers no edges and says so: %+v %v", got, err)
	}
	seed.Path = "src/a.go"
	// a read the code index does not answer carries the core's degradation, no edges
	fakeNavCore(t, `{"query":"u","found":false,"degradations":["symbol navigation needs the code index, which does not answer this read (see coverage)"]}`)
	got, err = readTaskNeighbours(context.Background(), "/repo", "ws", nil, seed)
	if err != nil || got == nil || len(got.Edges) != 0 ||
		!slices.Equal(got.Degradations, []string{"symbol navigation needs the code index, which does not answer this read (see coverage)"}) {
		t.Fatalf("an index-less read names its degradation: %+v %v", got, err)
	}
}

// The lane names what its reads could not prove: a lower-bound read's causes and the
// core's degradations, each once; and each why says which line a neighbour sits on and
// how its call was bound (a scope proof, a unique name, or a bare name match).
func TestTaskNeighbourLaneNamesItsBoundsAndBindings(t *testing.T) {
	seeds := []TaskRange{
		{Kind: "symbol", Path: "src/a.ts", Name: "allowRequest", Lines: []int{1, 3}},
		{Kind: "symbol", Path: "lib/b.rb", Name: "Bucket/take", Lines: []int{2, 6}},
		{Kind: "symbol", Path: "src/c.ts", Name: "missing", Lines: []int{1, 1}},
	}
	global := call("consumeToken", "src/consumer.ts", 4, true)
	global.Provenance = "lexical"
	scoped := call("tokenGate", "src/gate.ts", 9, true)
	scoped.Provenance = "scope"
	callee := call("takeToken", "src/a.ts", 5, false)
	callee.Provenance = "lexical"
	rubyCaller := call("Shop/tokenize", "lib/shop.rb", 12, true)
	rubyCaller.Provenance = "lexical"
	// scope-bound, but its references do not prove which line is the call
	unplaced := call("tokenAdmit", "src/admit.ts", 3, true)
	unplaced.Provenance = "scope"
	unplaced.LineIsDeclaration = true
	const needsIndex = "symbol navigation needs the code index, which does not answer this read (see coverage)"
	origEnsure := taskEnsureCodeIndex
	t.Cleanup(func() { taskEnsureCodeIndex = origEnsure })
	taskEnsureCodeIndex = func(context.Context, string) codeIndexRead { return codeIndexRead{} }
	useTaskNeighbourContexts(t, map[string]*taskNeighbourContext{
		"allowRequest": {Edges: []taskNeighbourEdge{global, scoped, callee, unplaced}, ResolvedLanguage: true,
			LowerBound: true, Causes: []string{"edges past 200 per direction are not listed"}},
		"Bucket/take": {Edges: []taskNeighbourEdge{rubyCaller}, LowerBound: true,
			Causes: []string{"ruby has no scope resolver: incoming references are name matches"}},
		"missing": {Degradations: []string{needsIndex}},
	})
	ranges, degr := taskNeighbourLane(context.Background(), "/repo", "ws", seeds, []string{"token"}, func(string) bool { return true })
	whys := map[string]string{}
	for _, r := range ranges {
		whys[r.Name] = r.Why
	}
	for name, want := range map[string]string{
		"consumeToken":  "(its caller, declared at src/consumer.ts:4) matching `token`; the call binds by a unique name, not a scope proof",
		"tokenGate":     "(its caller, calling it at src/gate.ts:9) matching `token`",
		"tokenAdmit":    "(its caller, declared at src/admit.ts:3) matching `token`; no line in it is proven to be the call",
		"takeToken":     "(its callee, declared at src/a.ts:5) matching `token`; the call binds by a unique name, not a scope proof",
		"Shop/tokenize": "(its caller, calling it at lib/shop.rb:12) matching `token`; the call is a name match (no scope resolver for its language)",
	} {
		if !strings.HasSuffix(whys[name], want) {
			t.Errorf("%s's why must end %q: %q", name, want, whys[name])
		}
	}
	if !strings.HasSuffix(whys["tokenGate"], "matching `token`") {
		t.Errorf("a scope-bound caller names no binding clause: %q", whys["tokenGate"])
	}
	// a range another lane also found keeps the neighbour's whole evidence, not just its seed
	gate := ranges[slices.IndexFunc(ranges, func(r TaskRange) bool { return r.Name == "tokenGate" })]
	merged := fuseTaskLanes(map[string][]TaskRange{
		laneConcept:   {sym(laneConcept, "src/gate.ts", "tokenGate", 8, 12)},
		laneNeighbour: {gate},
	})
	if len(merged) != 1 || merged[0].Why != "lane=concept: tokenGate; also "+gate.Why {
		t.Errorf("a merged range names the neighbour's seed, edge, line and words: %+v", merged)
	}
	want := []string{
		"neighbour lane: the callers and callees of allowRequest are a lower bound: edges past 200 per direction are not listed",
		"neighbour lane: the callers and callees of Bucket/take are a lower bound: ruby has no scope resolver: incoming references are name matches",
		"neighbour lane: " + needsIndex,
	}
	if !slices.Equal(degr, want) {
		t.Fatalf("degradations\n got %q\nwant %q", degr, want)
	}
}

// Against the real core: the identifier Allow's caller consumeToken and callee takeToken
// enter through the task's words; its caller Handle, which matches none, does not.
func TestTaskNeighbourLaneWithTheRealCore(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", realCoreForOutcomes(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 60*time.Second)
	dataDir, ws, root, git := historyRepo(t)
	writeRepoFile(t, root, "bucket/bucket.go", "package bucket\n\n"+
		"func Allow() bool {\n\treturn takeToken()\n}\n\n"+
		"func takeToken() bool {\n\treturn false\n}\n\n"+
		"func Handle() {\n\tAllow()\n}\n\n"+
		"func consumeToken() {\n\tAllow()\n}\n")
	git("add", ".")
	git("commit", "-q", "-m", "feat: bucket")
	t.Cleanup(func() {
		codeIndex.Lock()
		delete(codeIndex.roots, canonicalRoot(root))
		codeIndex.Unlock()
	})
	ans, err := TaskSearch(t.Context(), dataDir, ws, "Allow consumes a token when the bucket is empty", 10, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var neighbours []string
	for _, r := range ans.Ranges {
		if slices.Contains(r.Lanes, "neighbour") {
			neighbours = append(neighbours, r.Name)
		}
		if r.Name == "Handle" && slices.Contains(r.Lanes, "neighbour") {
			t.Fatalf("Handle matches no concept word: %+v", r)
		}
	}
	for _, want := range []string{"consumeToken", "takeToken"} {
		if !slices.Contains(neighbours, want) {
			t.Fatalf("%s is a concept-matching neighbour of Allow: %v (ranges %+v, degradations %q)", want, neighbours, ans.Ranges, ans.Degradations)
		}
	}
}

// Against the real core, on a language whose resolver has the global tier (TypeScript):
// consumeToken calls allowRequest with no import, so the resolver binds the call by the
// unique name alone and reads no call line; the why places it on its own declaration and
// says the binding is no scope proof. The same-file callee takeToken is scope-bound.
func TestTaskNeighbourLaneGlobalTierWithTheRealCore(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", realCoreForOutcomes(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 60*time.Second)
	dataDir, ws, root, git := historyRepo(t)
	writeRepoFile(t, root, "web/bucket.ts", "export function allowRequest(): boolean {\n  return takeToken();\n}\n\n"+
		"function takeToken(): boolean {\n  return false;\n}\n")
	writeRepoFile(t, root, "web/consumer.ts", "\nexport function consumeToken(): void {\n  allowRequest();\n}\n")
	git("add", ".")
	git("commit", "-q", "-m", "feat: bucket")
	t.Cleanup(func() {
		codeIndex.Lock()
		delete(codeIndex.roots, canonicalRoot(root))
		codeIndex.Unlock()
	})
	// the ranked lanes stay out, so each neighbour range carries the neighbour lane's why
	useTaskConceptStub(t, nil)
	useTaskEditLocStub(t, func(string, int) (*EditLocationResult, []string, error) {
		return &EditLocationResult{Candidates: []EditLocationCandidate{}, Completeness: "exact", Causes: []string{}}, nil, nil
	})
	ans, err := TaskSearch(t.Context(), dataDir, ws, "allowRequest consumes a token when the bucket is empty", 10, "", "")
	if err != nil {
		t.Fatal(err)
	}
	whys := map[string]string{}
	for _, r := range ans.Ranges {
		if slices.Contains(r.Lanes, "neighbour") {
			whys[r.Name] = r.Why
		}
	}
	if w := whys["consumeToken"]; !strings.Contains(w, "(its caller, declared at web/consumer.ts:2)") ||
		!strings.HasSuffix(w, "; the call binds by a unique name, not a scope proof") {
		t.Fatalf("a global-tier caller sits on its declaration and names its binding: %q (ranges %+v, degradations %q)", w, ans.Ranges, ans.Degradations)
	}
	if w := whys["takeToken"]; !strings.HasSuffix(w, "(its callee, declared at web/bucket.ts:5) matching `token`") {
		t.Fatalf("a scope-bound callee: %q", w)
	}
}

// fakeNavCoreByTarget answers each symbolgraph read by its last argument (the target),
// and logs the targets it was asked for, in order.
func fakeNavCoreByTarget(t *testing.T, bodies map[string]string) func() []string {
	t.Helper()
	dir := t.TempDir()
	logFile := filepath.Join(dir, "targets")
	var script strings.Builder
	script.WriteString("#!/bin/sh\nfor a; do last=$a; done\nprintf '%s\\n' \"$last\" >> '" + logFile + "'\ncase \"$last\" in\n")
	for target, body := range bodies {
		script.WriteString("'" + target + "') cat <<'EOF'\n" + body + "\nEOF\n;;\n")
	}
	script.WriteString("*) echo '{\"found\":false}' ;;\nesac\n")
	core := filepath.Join(dir, "xmustard-core")
	if err := os.WriteFile(core, []byte(script.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XMUSTARD_CORE_BIN", core)
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	return func() []string {
		raw, _ := os.ReadFile(logFile)
		return strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
}

// A seed read that reaches no symbol that is the seed names why, never an empty lane
// that reads as "no neighbour matched": a UID that no longer resolves falls back to the
// name path; a name path that resolves to nothing, and an ambiguous one whose listed
// candidates (cut at the core's cap) do not hold the seed, each answer a degradation.
func TestReadTaskNeighboursNamesASeedItCannotRead(t *testing.T) {
	seed := TaskRange{Kind: "symbol", Path: "src/a.go", Name: "A", Lines: []int{3, 9}, uid: "u-old"}
	found := `{"found":true,"edges_only":true,"symbol":{"path":"src/a.go","lines":[3,9],"uid":"u-new"},` +
		`"incoming":[{"relation":"CALLS","layer":1,"name_path":"Caller","path":"src/b.go","line":7,"uid":"c","provenance":"scope"}],` +
		`"outgoing":[],"epistemic":{"completeness":"exact","resolved_language":true}}`
	targets := fakeNavCoreByTarget(t, map[string]string{"A": found})
	got, err := readTaskNeighbours(context.Background(), "/repo", "ws", nil, seed)
	if err != nil || got == nil || len(got.Edges) != 1 || len(got.Degradations) != 0 {
		t.Fatalf("a stale UID falls back to the name path: %+v %v", got, err)
	}
	if asked := targets(); !slices.Equal(asked, []string{"u-old", "A"}) {
		t.Fatalf("targets %q", asked)
	}

	fakeNavCoreByTarget(t, map[string]string{})
	got, err = readTaskNeighbours(context.Background(), "/repo", "ws", nil, seed)
	if err != nil || got == nil || len(got.Edges) != 0 ||
		!slices.Equal(got.Degradations, []string{"the callers and callees of A (src/a.go:3) are not listed: A resolves to no symbol"}) {
		t.Fatalf("a seed that resolves to nothing says so: %+v %v", got, err)
	}

	ambiguous := `{"query":"A","found":false,"ambiguous":true,"total_candidates":25,"candidates_truncated":true,` +
		`"candidates":[{"path":"src/x.go","lines":[1,2],"uid":"x"},{"path":"src/y.go","lines":[1,2],"uid":"y"}]}`
	seed.uid = ""
	targets = fakeNavCoreByTarget(t, map[string]string{"A": ambiguous})
	got, err = readTaskNeighbours(context.Background(), "/repo", "ws", nil, seed)
	want := "the callers and callees of A (src/a.go:3) are not listed: A names 25 symbols and none of the 2 listed is the seed " +
		"(the core lists the first 2; the rest are cut)"
	if err != nil || got == nil || len(got.Edges) != 0 || !slices.Equal(got.Degradations, []string{want}) {
		t.Fatalf("an ambiguous name whose cut candidate list misses the seed says so: %+v %v", got, err)
	}
	if asked := targets(); !slices.Equal(asked, []string{"A"}) {
		t.Fatalf("targets %q", asked)
	}

	// through the lane, the degradation names the lane
	seeds := []TaskRange{seed}
	origEnsure := taskEnsureCodeIndex
	t.Cleanup(func() { taskEnsureCodeIndex = origEnsure })
	taskEnsureCodeIndex = func(context.Context, string) codeIndexRead { return codeIndexRead{} }
	ranges, degr := taskNeighbourLane(context.Background(), "/repo", "ws", seeds, []string{"token"}, func(string) bool { return true })
	if len(ranges) != 0 || !slices.Equal(degr, []string{"neighbour lane: " + want}) {
		t.Fatalf("the lane names the unread seed: %+v %q", ranges, degr)
	}
}

// Against the real core (C-FRAMES.2 review): a scope-bound caller that names the seed as
// a value (line 12, a USES edge) before it calls it (line 14) is placed on the call, so
// `calling it at` names a line that calls the seed.
func TestTaskNeighbourCallerSitsOnTheCallWithTheRealCore(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", realCoreForOutcomes(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 60*time.Second)
	dataDir, ws, root, git := historyRepo(t)
	writeRepoFile(t, root, "bucket/bucket.go", "package bucket\n\n"+
		"func Allow() bool {\n\treturn takeToken()\n}\n\n"+
		"func takeToken() bool {\n\treturn false\n}\n\n"+
		"func consumeToken() {\n\tvar f = Allow\n\t_ = f\n\tAllow()\n}\n")
	git("add", ".")
	git("commit", "-q", "-m", "feat: bucket")
	t.Cleanup(func() {
		codeIndex.Lock()
		delete(codeIndex.roots, canonicalRoot(root))
		codeIndex.Unlock()
	})
	// the ranked lanes stay out, so each neighbour range carries the neighbour lane's why
	useTaskConceptStub(t, nil)
	useTaskEditLocStub(t, func(string, int) (*EditLocationResult, []string, error) {
		return &EditLocationResult{Candidates: []EditLocationCandidate{}, Completeness: "exact", Causes: []string{}}, nil, nil
	})
	ans, err := TaskSearch(t.Context(), dataDir, ws, "Allow consumes a token when the bucket is empty", 10, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range ans.Ranges {
		if r.Name == "consumeToken" && slices.Contains(r.Lanes, "neighbour") {
			if !strings.Contains(r.Why, "(its caller, calling it at bucket/bucket.go:14)") || !slices.Equal(r.Lines, []int{14, 14}) {
				t.Fatalf("the caller sits on its call: %+v", r)
			}
			return
		}
	}
	t.Fatalf("consumeToken is a concept-matching caller of Allow: %+v (degradations %q)", ans.Ranges, ans.Degradations)
}

// Against the real core (C-FRAMES.2 review): a caller that binds the seed through an
// import alias names no reference to the seed's own name, and still sits on its call
// (line 5, `ar()`), not its declaration (line 3). A caller that calls a namesake method
// first (`g.Allow()`, line 17) before the seed (`Allow()`, line 18) cannot be placed by
// its references, so it sits on its declaration and says no line is a proven call.
func TestTaskNeighbourCallerThroughAnAliasAndBesideANamesakeWithTheRealCore(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", realCoreForOutcomes(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 60*time.Second)
	dataDir, ws, root, git := historyRepo(t)
	writeRepoFile(t, root, "web/bucket.ts", "export function allowRequest(): boolean {\n  return takeToken();\n}\n\n"+
		"function takeToken(): boolean {\n  return false;\n}\n")
	writeRepoFile(t, root, "web/consumer.ts", "import { allowRequest as ar } from './bucket';\n\n"+
		"export function consumeToken(): void {\n  const n = 1;\n  ar();\n}\n")
	writeRepoFile(t, root, "bucket/bucket.go", "package bucket\n\n"+
		"func Allow() bool {\n\treturn false\n}\n\n"+
		"func takeToken() bool {\n\treturn false\n}\n\n"+
		"type gate struct{}\n\n"+
		"func (gate) Allow() bool { return true }\n\n"+
		"func consumeToken() {\n\tvar g gate\n\tg.Allow()\n\tAllow()\n}\n")
	git("add", ".")
	git("commit", "-q", "-m", "feat: bucket")
	t.Cleanup(func() {
		codeIndex.Lock()
		delete(codeIndex.roots, canonicalRoot(root))
		codeIndex.Unlock()
	})
	// the ranked lanes stay out, so each neighbour range carries the neighbour lane's why
	useTaskConceptStub(t, nil)
	useTaskEditLocStub(t, func(string, int) (*EditLocationResult, []string, error) {
		return &EditLocationResult{Candidates: []EditLocationCandidate{}, Completeness: "exact", Causes: []string{}}, nil, nil
	})
	neighbour := func(task, path string) TaskRange {
		t.Helper()
		ans, err := TaskSearch(t.Context(), dataDir, ws, task, 10, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range ans.Ranges {
			if r.Name == "consumeToken" && r.Path == path && slices.Contains(r.Lanes, "neighbour") {
				return r
			}
		}
		t.Fatalf("consumeToken (%s) is a concept-matching caller: %+v (degradations %q)", path, ans.Ranges, ans.Degradations)
		return TaskRange{}
	}
	alias := neighbour("allowRequest consumes a token when the bucket is empty", "web/consumer.ts")
	if !strings.Contains(alias.Why, "(its caller, calling it at web/consumer.ts:5)") || !slices.Equal(alias.Lines, []int{5, 5}) ||
		strings.Contains(alias.Why, "proven") || strings.Contains(alias.Why, "unique name") {
		t.Fatalf("a caller through an import alias sits on its call: %+v", alias)
	}
	namesake := neighbour("Allow consumes a token when the bucket is empty", "bucket/bucket.go")
	if !strings.Contains(namesake.Why, "(its caller, declared at bucket/bucket.go:15)") ||
		!strings.HasSuffix(namesake.Why, "; no line in it is proven to be the call") || !slices.Equal(namesake.Lines, []int{15, 15}) {
		t.Fatalf("a caller that calls a namesake first is not said to call the seed on that line: %+v", namesake)
	}
}
