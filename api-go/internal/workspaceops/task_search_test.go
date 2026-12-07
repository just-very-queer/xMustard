package workspaceops

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"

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
	// register a resolver stub so the identifier lane can answer without a core
	useTaskSymbolStub(t, map[string]taskSymbolAnswer{
		"One":   {Path: "src/lib.go", Line: 3, Lines: []int{3, 3}, NamePath: "One"},
		"Extra": {Path: "src/extra.go", Line: 3, Lines: []int{3, 3}, NamePath: "Extra"},
	})
	_ = git
	_ = root
	for _, limit := range []int{1, 2, 5} {
		ans, err := TaskSearch(context.Background(), dataDir, ws, "Where do One and Extra read retries?", limit, "")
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

// An identifier's own symbol outranks a concept hit, so a task naming two functions
// yields both even when the concept lane would rank a common word above them.
func TestTaskSearchIdentifierLaneRunsFirst(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, map[string]taskSymbolAnswer{
		"One":   {Path: "src/lib.go", Line: 3, Lines: []int{3, 3}, NamePath: "One"},
		"Extra": {Path: "src/extra.go", Line: 3, Lines: []int{3, 3}, NamePath: "Extra"},
	})
	ans, err := TaskSearch(context.Background(), dataDir, ws, "One and Extra", 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Ranges) != 2 {
		t.Fatalf("two identifiers must yield two ranges: %+v", ans.Ranges)
	}
	for _, r := range ans.Ranges {
		if !slices.Contains(r.Lanes, "identifier") {
			t.Errorf("the identifier lane must come first: %+v", r)
		}
	}
}

// A revision read is refused: mode=task's index describes the working tree.
func TestTaskSearchRefusesRev(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	if _, err := TaskSearch(context.Background(), dataDir, ws, "One", 5, "HEAD"); !IsInvalidInput(err) {
		t.Fatalf("rev= must be refused, got %v", err)
	}
}

// An empty task and an over-long one are refused.
func TestTaskSearchRefusesBadInput(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	if _, err := TaskSearch(context.Background(), dataDir, ws, "   ", 5, ""); !IsInvalidInput(err) {
		t.Fatalf("an empty task must be refused, got %v", err)
	}
	long := ""
	for len(long) <= TaskMaxQueryBytes {
		long += "word "
	}
	if _, err := TaskSearch(context.Background(), dataDir, ws, long, 5, ""); !IsInvalidInput(err) {
		t.Fatalf("an over-long task must be refused, got %v", err)
	}
}

// A path hint naming a file that exists answers a path range; one that does not is
// dropped rather than guessed.
func TestTaskSearchPathLaneOnlyAnswersExistingFiles(t *testing.T) {
	dataDir, ws, root, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	writeRepoFile(t, root, "present.go", "package present\n")
	// the path lane runs after the identifier lane, which the stub leaves empty
	ans, err := TaskSearch(context.Background(), dataDir, ws, "see present.go and absent.go", 5, "")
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

// useTaskSymbolStub replaces the identifier lane's lookup with a table for one test.
func useTaskSymbolStub(t *testing.T, answers map[string]taskSymbolAnswer) {
	t.Helper()
	orig := taskSymbolLookup
	t.Cleanup(func() { taskSymbolLookup = orig })
	taskSymbolLookup = func(_ context.Context, _, _, name string) (*taskSymbolAnswer, error) {
		a, ok := answers[name]
		if !ok {
			return nil, nil
		}
		return &a, nil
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
