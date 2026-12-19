package workspaceops

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/govstore"
	"xmustard/api-go/internal/toolbudget"
)

// WS-52: search mode=task. The decomposition is deterministic and the answer returns
// at most `limit` ranges, each with a why.

// A task naming identifiers and a path decomposes into each bucket, and the stop words
// are dropped.
func TestDecomposeTaskBucketsIdentifiersPathsAndConcepts(t *testing.T) {
	d := DecomposeTask("Where does Store/Capture send retries for src/lib.rs, and why is RetryWithBackoff slow?")
	found := map[string]bool{}
	for _, id := range d.Identifiers {
		found[id] = true
	}
	for _, p := range d.Paths {
		found[p] = true
	}
	for _, c := range d.Concepts {
		found[c] = true
	}
	for _, want := range []string{"Store/Capture", "RetryWithBackoff", "src/lib.rs", "retries", "slow"} {
		if !found[want] {
			t.Errorf("%q must appear in the decomposition %+v", want, d)
		}
	}
	for _, stop := range []string{"where", "does", "why", "the"} {
		if found[stop] {
			t.Errorf("stop word %q must be dropped: %+v", stop, d)
		}
	}
}

// A member path (a.b) is an identifier, not a path; a slash-namespace is a path.
func TestDecomposeTaskSplitsMemberAndFileShapes(t *testing.T) {
	d := DecomposeTask("server.port in server/config.go")
	if !slices.Contains(d.Identifiers, "server.port") {
		t.Errorf("server.port is a member identifier: %+v", d)
	}
	if !slices.Contains(d.Paths, "server/config.go") {
		t.Errorf("server/config.go is a path: %+v", d)
	}
}

// The decomposition bounds each bucket and dedups its tokens.
func TestDecomposeTaskBoundsEachBucket(t *testing.T) {
	var task string
	for i := 0; i < 40; i++ {
		task += " Class"
		task += string(rune('A' + i%26))
		task += "dir/file.go conceptword "
	}
	d := DecomposeTask(task)
	if len(d.Identifiers) > TaskMaxIdentifiers {
		t.Errorf("%d identifiers, past the %d cap", len(d.Identifiers), TaskMaxIdentifiers)
	}
	if len(d.Paths) > TaskMaxPaths {
		t.Errorf("%d paths, past the %d cap", len(d.Paths), TaskMaxPaths)
	}
	if len(d.Concepts) > TaskMaxConcepts {
		t.Errorf("%d concepts, past the %d cap", len(d.Concepts), TaskMaxConcepts)
	}
}

// A task search answers at most `limit` ranges, each with a non-empty why and a lane.
func TestTaskSearchReturnsAtMostLimitRangesWithAWhy(t *testing.T) {
	dataDir, ws, root, git := historyRepo(t)
	// register a resolver stub so the identifier lane can answer without a core, and
	// answer the ranked lanes so every lane's ranges compete for the page
	useTaskSymbolStub(t, map[string]taskSymbolAnswer{
		"One":   {Path: "src/lib.go", Line: 3, Lines: []int{3, 3}, NamePath: "One"},
		"Extra": {Path: "src/extra.go", Line: 3, Lines: []int{3, 3}, NamePath: "Extra"},
	})
	useTaskRetryLoopLanes(t)
	_ = git
	_ = root
	for _, limit := range []int{1, 2, 5} {
		ans, err := TaskSearch(context.Background(), dataDir, ws, "Where do One and Extra read retries?", limit, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(ans.Ranges) > limit {
			t.Errorf("limit=%d: %d ranges, past the limit", limit, len(ans.Ranges))
		}
		for _, r := range ans.Ranges {
			if r.Why == "" {
				t.Errorf("range %+v has no why", r)
			}
			if len(r.Lanes) == 0 {
				t.Errorf("range %+v names no lane", r)
			}
		}
	}
}

// useTaskRetryLoopLanes answers the concept and edit-location lanes for one test, both
// ranking the common-word hit RetryLoop first, and the neighbour lane with nothing.
func useTaskRetryLoopLanes(t *testing.T) {
	t.Helper()
	useTaskConceptStub(t, []TaskRange{sym(laneConcept, "src/retry.go", "RetryLoop", 1, 9)})
	useTaskEditLocStub(t, func(string, int) (*EditLocationResult, []string, error) {
		res := editLocAnswer(EditLocationCandidate{Path: "src/retry.go", Symbol: strPtr("RetryLoop"), LineSpan: [2]int{1, 9},
			Score: 90, Reasons: []string{"r"}, Granularity: "symbol"})
		res.Completeness, res.Causes = "exact", []string{}
		return res, nil, nil
	})
	useTaskNeighbourStub(t, nil)
}

// An identifier's own symbol outranks a concept hit, so a task naming two functions
// yields both on a page of two even when the concept and edit-location lanes agree on a
// common word's hit (RetryLoop, which then follows them).
func TestTaskSearchIdentifierLaneRunsFirst(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, map[string]taskSymbolAnswer{
		"One":   {Path: "src/lib.go", Line: 3, Lines: []int{3, 3}, NamePath: "One"},
		"Extra": {Path: "src/extra.go", Line: 3, Lines: []int{3, 3}, NamePath: "Extra"},
	})
	useTaskRetryLoopLanes(t)
	ans, err := TaskSearch(context.Background(), dataDir, ws, "One and Extra read retries", 2, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := fusedNames(ans.Ranges); !slices.Equal(got, []string{"One", "Extra"}) || ans.Omitted != 1 {
		t.Fatalf("two identifiers must fill a page of two, RetryLoop omitted: %v (omitted %d)", got, ans.Omitted)
	}
	for _, r := range ans.Ranges {
		if !slices.Contains(r.Lanes, "identifier") {
			t.Errorf("the identifier lane must come first: %+v", r)
		}
	}
	ans, err = TaskSearch(context.Background(), dataDir, ws, "One and Extra read retries", 3, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := fusedNames(ans.Ranges); !slices.Equal(got, []string{"One", "Extra", "RetryLoop"}) ||
		!slices.Equal(ans.Ranges[2].Lanes, []string{laneConcept, laneEditLoc}) {
		t.Fatalf("the agreed range follows the named ones: %+v", ans.Ranges)
	}
}

// A revision read is refused: mode=task's index describes the working tree.
func TestTaskSearchRefusesRev(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	if _, err := TaskSearch(context.Background(), dataDir, ws, "One", 5, "HEAD", ""); !IsInvalidInput(err) {
		t.Fatalf("rev= must be refused, got %v", err)
	}
}

// A limit past TaskMaxRanges is refused rather than clamped, and a non-positive one means
// the default: the tool doc and the route advertise 1 to 10, so a page silently short of
// the limit asked for would hide that it was not honoured.
func TestTaskSearchRefusesAnOverCapLimit(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	if _, err := TaskSearch(context.Background(), dataDir, ws, "One", TaskMaxRanges+1, "", ""); !IsInvalidInput(err) {
		t.Fatalf("a limit past TaskMaxRanges must be invalid input, got %v", err)
	}
	if _, err := TaskSearch(context.Background(), dataDir, ws, "One", -1, "", ""); err != nil && IsInvalidInput(err) {
		t.Fatalf("a non-positive limit is the default, got %v", err)
	}
}

// An empty task and an over-long one are refused.
func TestTaskSearchRefusesBadInput(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	if _, err := TaskSearch(context.Background(), dataDir, ws, "   ", 5, "", ""); !IsInvalidInput(err) {
		t.Fatalf("an empty task must be refused, got %v", err)
	}
	long := ""
	for len(long) <= TaskMaxQueryBytes {
		long += "word "
	}
	if _, err := TaskSearch(context.Background(), dataDir, ws, long, 5, "", ""); !IsInvalidInput(err) {
		t.Fatalf("an over-long task must be refused, got %v", err)
	}
}

// A path hint naming a file that exists answers a path range; one that does not is
// dropped rather than guessed.
func TestTaskSearchPathLaneOnlyAnswersExistingFiles(t *testing.T) {
	dataDir, ws, root, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	useTaskRankedLanesOff(t)
	writeRepoFile(t, root, "present.go", "package present\n")
	// the path lane runs after the identifier lane, which the stub leaves empty
	ans, err := TaskSearch(context.Background(), dataDir, ws, "see present.go and absent.go", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var present, absent bool
	for _, r := range ans.Ranges {
		if r.Kind == "file" && r.Path == "present.go" {
			present = true
		}
		if r.Path == "absent.go" {
			absent = true
		}
	}
	if !present {
		t.Errorf("path hint present.go must answer a range: %+v", ans.Ranges)
	}
	if absent {
		t.Errorf("path hint absent.go names no file and must be dropped: %+v", ans.Ranges)
	}
}

// path_glob scopes every lane: a path hint outside its directory is dropped, and an
// identifier whose symbol lies outside it is dropped.
func TestTaskSearchPathGlobScopesEveryLane(t *testing.T) {
	dataDir, ws, root, _ := historyRepo(t)
	var globs []string
	useTaskSymbolLookup(t, func(name, pathGlob string) taskSymbolLookupResult {
		globs = append(globs, pathGlob)
		if name != "Outside" {
			return taskSymbolLookupResult{}
		}
		// a lookup that ignored the glob: the Go-side admit still drops it
		return taskSymbolLookupResult{Top: &taskSymbolAnswer{Path: "docs/guide.md", Line: 1, Lines: []int{1, 1}, NamePath: "Outside"}, Total: 1}
	})
	writeRepoFile(t, root, "docs/guide.md", "# guide\n")
	writeRepoFile(t, root, "src/inner.go", "package src\n")
	// the ranked lanes answer nothing but an edit-location candidate outside the glob,
	// which the lane drops
	useTaskConceptStub(t, nil)
	useTaskNeighbourStub(t, nil)
	var editAsked []int
	useTaskEditLocStub(t, func(_ string, limit int) (*EditLocationResult, []string, error) {
		editAsked = append(editAsked, limit)
		res := editLocAnswer(EditLocationCandidate{Path: "docs/guide.md", LineSpan: [2]int{1, 1}, Score: 70,
			Reasons: []string{"r"}, Granularity: "chunk"})
		res.Completeness, res.Causes = "exact", []string{}
		return res, nil, nil
	})
	ans, err := TaskSearch(context.Background(), dataDir, ws, "Outside and src/inner.go and docs/guide.md", 5, "", "src/**")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range ans.Ranges {
		if !strings.HasPrefix(r.Path, "src/") {
			t.Fatalf("path_glob=src/** must drop %q: %+v", r.Path, ans.Ranges)
		}
	}
	// the src/inner.go hint survives; docs/guide.md does not
	var sawInner bool
	for _, r := range ans.Ranges {
		if r.Path == "src/inner.go" {
			sawInner = true
		}
	}
	if !sawInner || len(ans.Ranges) != 1 {
		t.Fatalf("only src/inner.go answers under src/**: %+v", ans.Ranges)
	}
	if !slices.Equal(editAsked, []int{EditLocationCandidates}) {
		t.Fatalf("under a glob the edit-location lane reads the stage's whole page once: %v", editAsked)
	}
	// the lookup itself is scoped, so the core ranks inside the glob rather than
	// answering an out-of-scope top match the lane then drops
	if len(globs) == 0 || slices.ContainsFunc(globs, func(g string) bool { return g != "src/**" }) {
		t.Fatalf("every identifier lookup must carry path_glob src/**: %q", globs)
	}
}

// A stale memory's invalidated_by names the commits that touched the memory's OWN
// anchored paths, attached inside the task answer.
func TestTaskSearchAttachesInvalidatingCommitsForAStaleMemory(t *testing.T) {
	dataDir, ws, root, git := historyRepo(t)
	useTaskSymbolStub(t, map[string]taskSymbolAnswer{
		"Target": {Path: "src/lib.go", Line: 3, Lines: []int{3, 3}, NamePath: "Target"},
	})
	useTaskRankedLanesOff(t)
	// a peer-verified memory anchored to src/lib.go, then marked stale
	require := false
	writeTestSettings(t, dataDir, appSettings{RequireMultiAgentVerification: &require, ContextVerificationThreshold: 1})
	mem := promoted(t, dataDir, ws, "author", "One returns 2", func(r *RememberRequest) { r.Paths = []string{"src/lib.go"} })
	if err := memoryUpdate(context.Background(), dataDir, ws, func(tx govstore.Tx) error {
		_, err := tx.MarkStale(context.Background(), mem.ID, []govstore.AnchorRef{{Kind: govstore.AnchorPath, Value: "src/lib.go"}},
			"", govstore.Actor{Principal: "watcher"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_ = root
	_ = git
	ans, err := TaskSearch(context.Background(), dataDir, ws, "Where does Target return?", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var stale *TaskMemory
	for i := range ans.Ranges {
		for j := range ans.Ranges[i].Memories {
			if ans.Ranges[i].Memories[j].ID == mem.ID {
				stale = &ans.Ranges[i].Memories[j]
			}
		}
	}
	if stale == nil {
		t.Fatalf("the memory anchored to the range's path must be attached: %+v", ans.Ranges)
	}
	if stale.Stale == "" {
		t.Fatalf("the memory is stale: %+v", stale)
	}
	if len(stale.InvalidatedBy) == 0 {
		t.Fatalf("a stale memory's invalidated_by must name the commits that touched its paths: %+v", stale)
	}
	for _, c := range stale.InvalidatedBy {
		if c.Commit == "" || c.Subject == "" {
			t.Fatalf("each invalidating commit carries its sha and subject: %+v", stale.InvalidatedBy)
		}
	}
}

// The default limit is TaskDefaultLimit, and TaskSearch documents it.
func TestTaskSearchDefaultLimitMatchesTheToolDoc(t *testing.T) {
	// the route and TaskSearch read one constant, so a task with more than the default
	// ranges returns exactly the default
	if TaskDefaultLimit != 5 {
		t.Fatalf("the tool doc names default 5; the constant is %d", TaskDefaultLimit)
	}
}

// useTaskSymbolStub replaces the identifier lane's lookup with a table for one test.
func useTaskSymbolStub(t *testing.T, answers map[string]taskSymbolAnswer) {
	t.Helper()
	useTaskSymbolLookup(t, func(name, _ string) taskSymbolLookupResult {
		a, ok := answers[name]
		if !ok {
			return taskSymbolLookupResult{}
		}
		return taskSymbolLookupResult{Top: &a, Total: 1}
	})
}

// useTaskSymbolLookup replaces the identifier lane's lookup with answer (given the
// identifier and the path_glob it was scoped to), and its index refresh with a no-op, so
// a stubbed lane never starts an index update against a test's TempDir.
func useTaskSymbolLookup(t *testing.T, answer func(name, pathGlob string) taskSymbolLookupResult) {
	t.Helper()
	origLookup, origEnsure := taskSymbolLookup, taskEnsureCodeIndex
	t.Cleanup(func() { taskSymbolLookup, taskEnsureCodeIndex = origLookup, origEnsure })
	taskEnsureCodeIndex = func(context.Context, string) codeIndexRead { return codeIndexRead{} }
	taskSymbolLookup = func(_ context.Context, _, _ string, _ codeIndexRead, name, pathGlob string) (taskSymbolLookupResult, error) {
		return answer(name, pathGlob), nil
	}
}

// The search budget ladder reduces a task page from its memories down to its count, and
// the task's own decomposition survives every rung as counts.
func TestTaskPageFitsTheSearchBudget(t *testing.T) {
	spec, ok := toolbudget.For("search")
	if !ok {
		t.Fatal("search has no budget spec")
	}
	ans := TaskAnswer{
		WorkspaceID: "ws", Query: "where does One retry",
		Decomposition: DecomposeTask("where does One retry"),
		Ranges: []TaskRange{
			{Kind: "symbol", Path: "src/lib.go", Lines: []int{3, 3}, Name: "One",
				Why: "identifier `One` declares function One at src/lib.go:3", Lanes: []string{"identifier"},
				Memories: []TaskMemory{{ID: "m1", Title: "The port is 8081", Trust: "peer_verified", Stale: "stale",
					InvalidatedBy: []InvalidationCommits{{Commit: "abc", Subject: "fix: a bug"}}}}},
			{Kind: "file", Path: "src/extra.go", Why: "path hint `src/extra.go` names this file", Lanes: []string{"path"}},
		},
		Total: 2,
	}
	raw, err := json.Marshal(ans)
	if err != nil {
		t.Fatal(err)
	}
	out, err := spec.Apply(raw, toolbudget.Request{MaxChars: toolbudget.MinMaxChars}, toolbudget.Page{}, nil)
	if err != nil {
		t.Fatalf("a task page must fit the minimum budget: %v", err)
	}
	if len(out) > toolbudget.MinMaxChars {
		t.Fatalf("the reduced page is %d bytes, past the %d-byte budget", len(out), toolbudget.MinMaxChars)
	}
	if !bytes.Contains(out, []byte("decomposition")) {
		t.Fatalf("the decomposition must survive as a signal: %s", out)
	}
}

// An identifier the core could not look up (find-symbol answers no symbols with a
// degradation, as it does when the code index is not at the read's identity) is named
// in the page's degradations, once per reason, not dropped as if it declared nothing;
// a degradation that comes with a match is named for its identifier.
func TestTaskSearchNamesAnIdentifierTheCoreCouldNotAnswer(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	const needsIndex = "symbol navigation needs the code index, which does not answer this read (see coverage)"
	useTaskSymbolLookup(t, func(name, _ string) taskSymbolLookupResult {
		if name == "Extra" {
			return taskSymbolLookupResult{Top: &taskSymbolAnswer{Path: "src/extra.go", Line: 3, Lines: []int{3, 3}, NamePath: "Extra", Name: "Extra", Kind: "function"},
				Total: 1, Degradations: []string{"more than 500 symbols match"}}
		}
		return taskSymbolLookupResult{Degradations: []string{needsIndex}}
	})
	useTaskRankedLanesOff(t)
	ans, err := TaskSearch(context.Background(), dataDir, ws, "One, Extra and RetryLoop", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	want := "identifier lane: `One`, `RetryLoop` answered no declaration: " + needsIndex
	if !slices.Contains(ans.Degradations, want) {
		t.Fatalf("the unanswered identifiers must be named once: %q", ans.Degradations)
	}
	if !slices.Contains(ans.Degradations, "identifier `Extra`: more than 500 symbols match") {
		t.Fatalf("a matched identifier's degradation must be named: %q", ans.Degradations)
	}
}

// The identifier lane's argv: every flag in the `--name=value` form the core reads (a
// split `--max-matches 1` is refused as not a number), the read's identity key and the
// path_glob scope, then the positionals. This runs on every machine; the real-core test
// below needs a built core.
func TestTaskSymbolLookupSendsNameValueFlags(t *testing.T) {
	argsFile := fakeNavCore(t, `{"total":2,"ambiguous":true,"symbols":[{"name_path":"One","name":"One","kind":"function","path":"src/lib.go","line":3,"lines":[3,3]}]}`)
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	got, err := lookupTaskSymbol(context.Background(), "/repo", "ws", codeIndexRead{key: "K"}, "One", "src/**")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(argsFile)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	want := []string{"symbolgraph", "find-symbol", "--identity-key=K", "--max-matches=1", "--path-glob=src/**", "/repo", "ws", "One"}
	if !slices.Equal(lines, want) {
		t.Fatalf("argv %q, want %q", lines, want)
	}
	if got.Top == nil || got.Top.Path != "src/lib.go" || got.Total != 2 || !got.Ambiguous {
		t.Fatalf("the lookup must carry the top match, total and ambiguity: %+v", got)
	}
	// no glob sends no --path-glob flag
	if _, err := lookupTaskSymbol(context.Background(), "/repo", "ws", codeIndexRead{}, "One", ""); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(argsFile)
	if strings.Contains(string(raw), "--path-glob") || strings.Contains(string(raw), "--identity-key") {
		t.Fatalf("empty flags are not sent: %q", raw)
	}
}

// The identifier lane runs against the real core: `find-symbol` takes its flags only in
// the `--name=value` form, so a lookup that split `--max-matches 1` into two arguments
// was refused for every identifier and mode=task answered "symbol lookup failed"; and
// find-symbol answers only from the code index, so the lane brings the index up first
// (a cold workspace's identifiers otherwise found nothing). The lookup is scoped by
// path_glob in the core, a name declared twice says so in its why, and a read the index
// does not answer is named in the degradations.
func TestTaskSymbolLookupRunsTheRealCore(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", realCoreForOutcomes(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 30*time.Second)
	dataDir, ws, root, git := historyRepo(t)
	// a second declaration of One, in a path that sorts before src/
	writeRepoFile(t, root, "pkg/other/one.go", "package other\n\nfunc One() int { return 3 }\n")
	git("add", ".")
	git("commit", "-q", "-m", "feat: a second One")
	t.Cleanup(func() {
		codeIndex.Lock()
		delete(codeIndex.roots, canonicalRoot(root))
		codeIndex.Unlock()
	})
	identifierRanges := func(ans *TaskAnswer) []TaskRange {
		var out []TaskRange
		for _, r := range ans.Ranges {
			if slices.Contains(r.Lanes, "identifier") {
				out = append(out, r)
			}
		}
		return out
	}

	// a cold workspace: the identifier lane brings the index up before its lookups
	ans, err := TaskSearch(context.Background(), dataDir, ws, "Extra is declared where?", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(ans.Degradations, func(d string) bool { return strings.HasPrefix(d, "identifier") }) {
		t.Fatalf("the identifier lane must answer cleanly against the real core: %q", ans.Degradations)
	}
	ids := identifierRanges(ans)
	if len(ids) != 1 || ids[0].Path != "src/extra.go" || ids[0].Name != "Extra" || strings.Contains(ids[0].Why, "declarations named") {
		t.Fatalf("the identifier lane must answer Extra's one declaration: %+v (degradations %v)", ans.Ranges, ans.Degradations)
	}

	// path_glob scopes the core's ranking: each glob answers its own One, whichever the
	// unscoped ranking puts first
	for glob, want := range map[string]string{"src/**": "src/lib.go", "pkg/**": "pkg/other/one.go"} {
		ans, err := TaskSearch(context.Background(), dataDir, ws, "One is declared where?", 5, "", glob)
		if err != nil {
			t.Fatal(err)
		}
		ids := identifierRanges(ans)
		if len(ids) != 1 || ids[0].Path != want || len(ids[0].Lines) == 0 || ids[0].Lines[0] != 3 {
			t.Fatalf("path_glob=%s must answer One at %s:3: %+v (degradations %v)", glob, want, ans.Ranges, ans.Degradations)
		}
	}

	// unscoped, One names two declarations and the why says so
	ans, err = TaskSearch(context.Background(), dataDir, ws, "One is declared where?", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ids = identifierRanges(ans)
	if len(ids) != 1 || !strings.Contains(ids[0].Why, "the top-ranked of 2 declarations named `One`") {
		t.Fatalf("an ambiguous identifier's why must name the other declaration: %+v", ids)
	}

	// a read the index does not answer (an identity it was not brought to) is named,
	// not an empty lane
	got, err := lookupTaskSymbol(context.Background(), root, ws, codeIndexRead{key: "not-this-index"}, "One", "")
	if err != nil {
		t.Fatalf("the core refused the identifier lookup: %v", err)
	}
	if got.Top != nil || len(got.Degradations) == 0 {
		t.Fatalf("a read the index does not answer must come back with its degradation: %+v", got)
	}
	origEnsure := taskEnsureCodeIndex
	t.Cleanup(func() { taskEnsureCodeIndex = origEnsure })
	taskEnsureCodeIndex = func(context.Context, string) codeIndexRead { return codeIndexRead{key: "not-this-index"} }
	ans, err = TaskSearch(context.Background(), dataDir, ws, "Extra is declared where?", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(identifierRanges(ans)) != 0 || !slices.ContainsFunc(ans.Degradations, func(d string) bool {
		return strings.HasPrefix(d, "identifier lane: `Extra` answered no declaration: ")
	}) {
		t.Fatalf("an identifier the index could not answer must be named: %+v (degradations %q)", ans.Ranges, ans.Degradations)
	}
}
