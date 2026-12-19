// SPDX-License-Identifier: MIT
// Copyright 2026 xMustard contributors

package workspaceops

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/evidence"
	"xmustard/api-go/internal/toolbudget"
)

// C-FRAMES.1: the frame lane of search mode=task.

// useTaskFrameStubs replaces the frame lane's core reads for one test, and turns the
// ranked lanes off (useTaskRankedLanesOff): outlines maps a
// repository path to its outline (a path it does not name is not indexed; an outline
// without a line count holds every line, and one with a negative line count is a file
// the index holds without having read it, answered with line count 0 as the core
// does), and tracked is what the suffix rule's listing returns.
func useTaskFrameStubs(t *testing.T, outlines map[string]*taskFrameFile, tracked []string) *[]string {
	t.Helper()
	origOutline, origList, origFlags := taskFrameOutline, taskFrameListPaths, taskFrameIndexFlags
	t.Cleanup(func() {
		taskFrameOutline, taskFrameListPaths, taskFrameIndexFlags = origOutline, origList, origFlags
	})
	// the ranked lanes stay out of a frame test's page, so its order is the frame lane's
	// fused with the stubbed identifiers only
	useTaskRankedLanesOff(t)
	var reads []string
	taskFrameIndexFlags = func(context.Context, string) []string { return nil }
	taskFrameOutline = func(_ context.Context, _, _ string, _ []string, rel string) (*taskFrameFile, error) {
		reads = append(reads, rel)
		stub, ok := outlines[rel]
		if !ok {
			return nil, nil
		}
		f := *stub
		if f.Path == "" {
			f.Path = rel
		}
		switch {
		case f.LineCount == 0:
			f.LineCount = 1 << 20
		case f.LineCount < 0:
			f.LineCount = 0
		}
		return &f, nil
	}
	taskFrameListPaths = func(_ context.Context, _ string, names []string) ([]string, bool, error) {
		var out []string
		for _, p := range tracked {
			if slices.Contains(names, filepath.Base(p)) {
				out = append(out, p)
			}
		}
		return out, true, nil
	}
	return &reads
}

func frameFn(name string, lo, hi int, children ...taskFrameSymbol) taskFrameSymbol {
	return taskFrameSymbol{NamePath: name, Kind: "Function", Lines: [2]int{lo, hi}, Children: children}
}

// A traceback task ranks the innermost repository frame's symbol first: the method
// holding the line, not its class, ahead of the identifier lane. Since C-FRAMES.2 the page
// is the lanes' fusion, sorted in floors ahead of the score: the innermost repository
// frame is pinned in the first floor, the identifier ConfigError follows in the named
// floor, and the deeper frames (run, then main.py:9) fuse in the last floor in the frame
// lane's order.
func TestTaskSearchRanksTheInnermostRepoFrameFirst(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, map[string]taskSymbolAnswer{
		"ConfigError": {Path: "pkg/errors.py", Line: 1, Lines: []int{1, 3}, NamePath: "ConfigError"},
	})
	useTaskFrameStubs(t, map[string]*taskFrameFile{
		"pkg/store.py": {Symbols: []taskFrameSymbol{{NamePath: "Store", Kind: "Class", Lines: [2]int{10, 60},
			Children: []taskFrameSymbol{frameFn("Store/load", 38, 46)}}}},
		"pkg/cli.py": {Symbols: []taskFrameSymbol{frameFn("run", 18, 25)}},
		"main.py":    {},
	}, nil)
	task := `Loading the config crashes:
Traceback (most recent call last):
  File "main.py", line 9, in <module>
    run()
  File "pkg/cli.py", line 22, in run
    cfg = store.load(path)
  File "/usr/lib/python3.12/site-packages/click/core.py", line 1157, in __call__
    return self.main(*args, **kwargs)
  File "pkg/store.py", line 44, in load
    raise ConfigError(path) from None
pkg.errors.ConfigError: /etc/app.toml`
	ans, err := TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Ranges) < 4 {
		t.Fatalf("three repository frames and an identifier: %+v", ans.Ranges)
	}
	first := ans.Ranges[0]
	if first.Kind != "symbol" || first.Path != "pkg/store.py" || first.Name != "Store/load" ||
		!slices.Equal(first.Lines, []int{38, 46}) || !slices.Equal(first.Lanes, []string{"frame"}) {
		t.Fatalf("the innermost repo frame's method ranks first: %+v", first)
	}
	if !strings.HasPrefix(first.Why, "lane=frame: `pkg/store.py:44`") || !strings.Contains(first.Why, "innermost repository frame") {
		t.Fatalf("the why names the frame and its position: %q", first.Why)
	}
	if r := ans.Ranges[1]; r.Name != "ConfigError" || !slices.Equal(r.Lanes, []string{"identifier"}) {
		t.Fatalf("the identifier ties the innermost frame and follows it: %+v", r)
	}
	if ans.Ranges[2].Name != "run" {
		t.Fatalf("the next frame outward is next: %+v", ans.Ranges[2])
	}
	// main.py:9 is module-level code: a file range on its line
	if r := ans.Ranges[3]; r.Kind != "file" || r.Path != "main.py" || !slices.Equal(r.Lines, []int{9, 9}) {
		t.Fatalf("a frame outside any symbol answers its file line: %+v", r)
	}
	d := ans.Decomposition
	if len(d.Frames) != 3 || d.ExternalFrames != 1 {
		t.Fatalf("three frames kept, one external: %+v", d)
	}
	for _, f := range d.Frames {
		if f.Status != frameResolved || f.Via != "exact" {
			t.Fatalf("every frame resolves exactly: %+v", f)
		}
	}
}

// Without the frame lane the task's first range would be the identifier lane's: the
// test above fails on a build that drops it. A task without a frame is unchanged: no
// frames in the decomposition and no outline read.
func TestTaskSearchWithoutAFrameReadsNoOutline(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	reads := useTaskFrameStubs(t, nil, nil)
	ans, err := TaskSearch(context.Background(), dataDir, ws, "Where does RetryWithBackoff read src/lib.go?", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(*reads) != 0 || ans.Decomposition.Frames != nil || ans.Decomposition.ExternalFrames != 0 {
		t.Fatalf("no frame, no frame lane: reads %v, %+v", *reads, ans.Decomposition)
	}
	raw, _ := json.Marshal(ans.Decomposition)
	if strings.Contains(string(raw), "frames") {
		t.Fatalf("a task without frames carries no frame members: %s", raw)
	}
}

// A frame whose file name matches two tracked paths equally well is ambiguous and stays
// unresolved; a unique separator-anchored suffix resolves, in either direction.
func TestTaskFrameSuffixRuleIsUniqueOnly(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	useTaskFrameStubs(t, map[string]*taskFrameFile{
		"web/src/router.ts":    {Symbols: []taskFrameSymbol{frameFn("matchRoute", 7, 9)}},
		"crates/a/src/lib.rs":  {Symbols: []taskFrameSymbol{frameFn("parse", 1, 30)}},
		"crates/b/src/util.rs": {Symbols: []taskFrameSymbol{frameFn("helper", 1, 30)}},
		"crates/c/src/util.rs": {Symbols: []taskFrameSymbol{frameFn("helper", 1, 30)}},
	}, []string{"web/src/router.ts", "other/router.ts", "crates/a/src/lib.rs", "crates/b/src/util.rs", "crates/c/src/util.rs"})
	task := "TypeError: undefined\n    at matchRoute (/home/ci/app/web/src/router.ts:8:17)\n" +
		"thread 'main' panicked at src/lib.rs:12:5:\noops\n" +
		"thread 'w' panicked at src/util.rs:3:1:\noops\n"
	ans, err := TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]TaskFrame{}
	for _, f := range ans.Decomposition.Frames {
		status[f.Path] = f
	}
	if f := status["/home/ci/app/web/src/router.ts"]; f.Status != frameResolved || f.Resolved != "web/src/router.ts" || f.Via != "suffix" {
		t.Fatalf("a longer foreign path resolves to its unique indexed suffix: %+v", f)
	}
	if f := status["src/lib.rs"]; f.Status != frameResolved || f.Resolved != "crates/a/src/lib.rs" {
		t.Fatalf("a shorter path resolves to the one path ending with it: %+v", f)
	}
	if f := status["src/util.rs"]; f.Status != frameAmbiguous || f.Resolved != "" {
		t.Fatalf("two crates' src/util.rs make the frame ambiguous: %+v", f)
	}
	for _, r := range ans.Ranges {
		if strings.Contains(r.Path, "util.rs") {
			t.Fatalf("an ambiguous frame answers no range: %+v", ans.Ranges)
		}
	}
	if len(ans.Ranges) < 2 || ans.Ranges[0].Name != "matchRoute" || ans.Ranges[1].Name != "parse" {
		t.Fatalf("each trace's innermost resolved frame, in trace order: %+v", ans.Ranges)
	}
	if !strings.Contains(ans.Ranges[0].Why, "by the suffix rule") {
		t.Fatalf("a suffix resolution says so: %q", ans.Ranges[0].Why)
	}
}

// The suffix rule itself: the longest shared suffix wins, a tie is ambiguous, and a
// path that only shares a file name (not a whole suffix) is no match.
func TestTaskFrameSuffixMatch(t *testing.T) {
	for _, tc := range []struct {
		frame     string
		tracked   []string
		match     string
		ambiguous bool
	}{
		{"/ci/proj/src/x.py", []string{"src/x.py", "x.py"}, "src/x.py", false},
		{"/ci/proj/src/x.py", []string{"lib/x.py"}, "", false},
		{"x.py", []string{"a/x.py", "b/x.py"}, "", true},
		{"x.py", []string{"a/x.py"}, "a/x.py", false},
		{"src/lib.rs", []string{"crates/a/src/lib.rs", "lib.rs"}, "crates/a/src/lib.rs", false},
		{"src/lib.rs", []string{"crates/a/src/lib.rs", "crates/b/src/lib.rs"}, "", true},
		{"/ci/a/b.go", nil, "", false},
	} {
		match, ambiguous := taskFrameSuffixMatch(tc.frame, tc.tracked)
		if match != tc.match || ambiguous != tc.ambiguous {
			t.Errorf("%s over %v: got (%q, %v), want (%q, %v)", tc.frame, tc.tracked, match, ambiguous, tc.match, tc.ambiguous)
		}
	}
}

// A junk frame whose file name is a directory (`.`, `..`) or has no extension is never
// asked of the tracked-path listing: `.` would list the whole tree (clipping the listing
// and leaving every suffix match beside it ambiguous) and `..` would fail it outright.
// The real frame beside them still resolves by its suffix.
func TestTaskFrameNameListableRejectsDirectoriesAndBareNames(t *testing.T) {
	for name, want := range map[string]bool{
		"store.py": true, "Pool.java": true, "lib.rs": true, "a.test.ts": true,
		"": false, ".": false, "..": false, "/": false, ".bashrc": false, "Makefile": false, "x.": false,
		"*.py": false, "a?.py": false, "[a].py": false, `a\b.py`: false, ":(glob)x.py": false,
	} {
		if got := taskFrameNameListable(name); got != want {
			t.Errorf("taskFrameNameListable(%q) = %v, want %v", name, got, want)
		}
	}
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	useTaskFrameStubs(t, map[string]*taskFrameFile{
		"app/store.py": {Symbols: []taskFrameSymbol{frameFn("Store/load", 4, 9)}},
	}, []string{"app/store.py"})
	var asked []string
	listed := taskFrameListPaths
	taskFrameListPaths = func(ctx context.Context, root string, names []string) ([]string, bool, error) {
		asked = append(asked, names...)
		return listed(ctx, root, names)
	}
	task := "Traceback (most recent call last):\n  File \".\", line 1, in <module>\n  File \"..\", line 2, in run\n" +
		"  File \"/ci/proj/app/store.py\", line 5, in load\nValueError: bad\n"
	ans, err := TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"store.py"}) {
		t.Fatalf("only the real frame's file name is listed: %q", asked)
	}
	if len(ans.Decomposition.Frames) != 3 {
		t.Fatalf("the parser keeps the three frames: %+v", ans.Decomposition.Frames)
	}
	for _, f := range ans.Decomposition.Frames {
		want := frameUnresolved
		if f.Path == "/ci/proj/app/store.py" {
			want = frameResolved
		}
		if f.Status != want {
			t.Fatalf("frame %q is %s, want %s: %+v", f.Path, f.Status, want, f)
		}
	}
	if len(ans.Ranges) == 0 || ans.Ranges[0].Name != "Store/load" {
		t.Fatalf("the real frame answers its symbol: %+v", ans.Ranges)
	}
}

// An absolute frame under the workspace root resolves by stripping the root; a dirty
// file keeps its frame, marked lower_bound in the frame and the why.
func TestTaskFrameRootStripAndDirtyLowerBound(t *testing.T) {
	dataDir, ws, root, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	useTaskFrameStubs(t, map[string]*taskFrameFile{
		"src/lib.go": {Symbols: []taskFrameSymbol{frameFn("One", 3, 3)}, Dirty: true},
	}, nil)
	task := fmt.Sprintf("goroutine 1 [running]:\nexample.com/x/src.One()\n\t%s/src/lib.go:3 +0x1d\n", filepath.ToSlash(root))
	ans, err := TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Decomposition.Frames) != 1 {
		t.Fatalf("one frame: %+v", ans.Decomposition.Frames)
	}
	f := ans.Decomposition.Frames[0]
	if f.Status != frameResolved || f.Resolved != "src/lib.go" || f.Via != "root" || !f.LowerBound || f.Symbol != "One" {
		t.Fatalf("the root-stripped frame resolves, lower_bound for a dirty file: %+v", f)
	}
	if len(ans.Ranges) == 0 || !strings.Contains(ans.Ranges[0].Why, "lower_bound") {
		t.Fatalf("the range says its line may have moved: %+v", ans.Ranges)
	}
}

// A Java frame resolves by its package path's suffix, or, when the layout does not
// follow the package, by its file name when exactly one tracked file has it. A file
// name alone does not prove the frame is the repository's, so a class-rule frame is
// lower_bound and never ranks as its trace's innermost repository frame: the cause's
// suffix-resolved outer frame does.
func TestTaskFrameJavaResolvesByPackageThenClassFile(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	useTaskFrameStubs(t, map[string]*taskFrameFile{
		"src/main/java/com/acme/store/Pool.java": {Symbols: []taskFrameSymbol{{NamePath: "Pool", Kind: "Class", Lines: [2]int{5, 120},
			Children: []taskFrameSymbol{{NamePath: "Pool/Lease", Kind: "Class", Lines: [2]int{80, 100},
				Children: []taskFrameSymbol{{NamePath: "Pool/Lease/release", Kind: "Method", Lines: [2]int{85, 92}}}}}}}},
		"app/Conn.java": {Symbols: []taskFrameSymbol{{NamePath: "Conn/write", Kind: "Method", Lines: [2]int{110, 130}}}},
	}, []string{"src/main/java/com/acme/store/Pool.java", "app/Conn.java", "a/Util.java", "b/Util.java"})
	task := "java.lang.IllegalStateException: closed\n" +
		"\tat com.acme.store.Pool$Lease.release(Pool.java:88)\n" +
		"\tat com.acme.util.Util.check(Util.java:3)\n" +
		"Caused by: java.io.IOException: broken pipe\n" +
		"\tat com.acme.net.Conn.write(Conn.java:120)\n" +
		"\tat com.acme.store.Pool.open(Pool.java:10)\n"
	ans, err := TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	byClass := map[string]TaskFrame{}
	for _, f := range ans.Decomposition.Frames {
		byClass[f.Class] = f
	}
	if f := byClass["com.acme.store.Pool$Lease"]; f.Via != "suffix" || f.Symbol != "Pool/Lease/release" {
		t.Fatalf("the inner class's frame resolves by package path to the method: %+v", f)
	}
	if f := byClass["com.acme.net.Conn"]; f.Via != "class" || f.Resolved != "app/Conn.java" || !f.LowerBound {
		t.Fatalf("a unique file name resolves a frame whose package path matched nothing, lower_bound: %+v", f)
	}
	if f := byClass["com.acme.util.Util"]; f.Status != frameAmbiguous {
		t.Fatalf("two Util.java files leave the frame ambiguous: %+v", f)
	}
	if len(ans.Ranges) < 3 || ans.Ranges[0].Name != "Pool/Lease/release" || ans.Ranges[1].Name != "Pool" || ans.Ranges[2].Name != "Conn/write" {
		t.Fatalf("each exception's innermost repository frame first, the class-rule frame after them: %+v", ans.Ranges)
	}
	if why := ans.Ranges[1].Why; !strings.Contains(why, "innermost repository frame of trace 1") {
		t.Fatalf("the cause's suffix-resolved frame is its innermost repository frame: %s", why)
	}
	if why := ans.Ranges[2].Why; strings.Contains(why, "innermost repository frame") || !strings.Contains(why, "(trace 1, depth 0)") ||
		!strings.Contains(why, "by the class rule (only its file name matched") || !strings.HasSuffix(why, "(lower_bound)") {
		t.Fatalf("a class-rule frame claims no repository position and says it is lower_bound: %s", why)
	}
}

// Frames in one symbol answer it once; path_glob scopes the frame lane like the others.
func TestTaskFrameLaneDedupesBySymbolAndHonoursPathGlob(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	reads := useTaskFrameStubs(t, map[string]*taskFrameFile{
		"src/cache.rs": {Symbols: []taskFrameSymbol{frameFn("LruCache/evict_oldest", 11, 16)}},
		"src/main.rs":  {Symbols: []taskFrameSymbol{frameFn("main", 1, 9)}},
	}, []string{"src/cache.rs", "src/main.rs"})
	task := "thread 'main' panicked at src/cache.rs:13:37:\noverflow\nstack backtrace:\n" +
		"   2: gold::cache::LruCache::evict_oldest\n             at ./src/cache.rs:13:37\n" +
		"   3: gold::main\n             at ./src/main.rs:6:5\n"
	ans, err := TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range ans.Ranges {
		if slices.Contains(r.Lanes, "frame") {
			names = append(names, r.Name)
		}
	}
	if !slices.Equal(names, []string{"LruCache/evict_oldest", "main"}) {
		t.Fatalf("the panic location and its backtrace frame are one symbol: %v", names)
	}
	*reads = nil
	ans, err = TaskSearch(context.Background(), dataDir, ws, task, 5, "", "src/main.rs")
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Ranges) == 0 || ans.Ranges[0].Name != "main" {
		t.Fatalf("path_glob drops the frame outside it: %+v", ans.Ranges)
	}
	// the read budget goes only to frames path_glob admits
	if !slices.Equal(*reads, []string{"src/main.rs"}) {
		t.Fatalf("an out-of-scope frame must not spend a read: %v", *reads)
	}
	if !slices.ContainsFunc(ans.Degradations, func(d string) bool { return strings.Contains(d, "outside path_glob") }) {
		t.Fatalf("the out-of-scope frames are counted: %v", ans.Degradations)
	}
	for _, r := range ans.Ranges {
		if r.Path == "src/cache.rs" {
			t.Fatalf("path_glob=src/main.rs must drop src/cache.rs: %+v", ans.Ranges)
		}
	}
}

// The lane's file reads are bounded: past TaskMaxFrameReads the rest of the frames stay
// unresolved and a degradation says so.
func TestTaskFrameLaneBoundsItsReads(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	reads := useTaskFrameStubs(t, nil, nil)
	var b strings.Builder
	for i := range 2 * TaskMaxFrameReads {
		fmt.Fprintf(&b, "  --> src/m%d.rs:%d:1\n", i, i+1)
	}
	ans, err := TaskSearch(context.Background(), dataDir, ws, b.String(), 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(*reads) > TaskMaxFrameReads {
		t.Fatalf("%d outline reads, past the %d bound", len(*reads), TaskMaxFrameReads)
	}
	if !slices.ContainsFunc(ans.Degradations, func(d string) bool { return strings.Contains(d, "stopped at") }) {
		t.Fatalf("the cut is named: %v", ans.Degradations)
	}
}

// A task page carrying the frame cap fits the search budget: the frames are a
// decomposition signal, so they shrink to counts rather than fail the page. A
// full-size pasted traceback (the 16 KiB query bound) fits too, at the default budget
// and the minimum: the echoed query is the first thing the task ladder omits, so the
// caller never pays again for the traceback it sent. A budget with room keeps it.
func TestTaskPageWithFramesFitsTheSearchBudget(t *testing.T) {
	spec, ok := toolbudget.For("search")
	if !ok {
		t.Fatal("search has no budget spec")
	}
	var tb strings.Builder
	tb.WriteString("Traceback (most recent call last):\n")
	for i := 0; ; i++ {
		frame := fmt.Sprintf("  File \"/home/ci/work/project/pkg/module_%d/file_%d.py\", line %d, in method_%d\n"+
			"    value = compute(\"quoted \\\"arg\\\" %d\", other, {\"key\": [1, 2, 3]})\n", i, i, i+1, i, i)
		if tb.Len()+len(frame)+64 > TaskMaxQueryBytes {
			break
		}
		tb.WriteString(frame)
	}
	tb.WriteString("ValueError: the pasted traceback ends here\n")
	full := tb.String()
	if len(full) < TaskMaxQueryBytes-1024 || len(full) > TaskMaxQueryBytes {
		t.Fatalf("the full-size traceback is %d bytes; want just under %d", len(full), TaskMaxQueryBytes)
	}
	for _, query := range []string{"traceback", full} {
		ans := TaskAnswer{WorkspaceID: "ws", Query: query, Decomposition: DecomposeTask(query), Total: 1}
		for i := range 64 {
			ans.Decomposition.Frames = append(ans.Decomposition.Frames, TaskFrame{Status: frameResolved,
				Resolved: fmt.Sprintf("pkg/module_%d/file_%d.py", i, i), Via: "suffix", Symbol: "Class/method",
			})
			ans.Decomposition.Frames[i].Path = fmt.Sprintf("/home/ci/work/project/pkg/module_%d/file_%d.py", i, i)
			ans.Decomposition.Frames[i].Line = i + 1
			ans.Decomposition.Frames[i].Format = "python"
		}
		ans.Decomposition.ExternalFrames = 12
		ans.Ranges = []TaskRange{{Kind: "symbol", Path: "pkg/a.py", Lines: []int{1, 9}, Name: "Class/method",
			Why: "lane=frame: `pkg/a.py:3` (innermost repository frame of trace 0) is in Method Class/method, lines 1-9", Lanes: []string{"frame"}}}
		raw, err := json.Marshal(ans)
		if err != nil {
			t.Fatal(err)
		}
		for _, budget := range []int{spec.DefaultMaxChars, toolbudget.MinMaxChars} {
			out, err := spec.Apply(raw, toolbudget.Request{MaxChars: budget}, toolbudget.Page{}, nil)
			if err != nil {
				t.Fatalf("a %d-byte task page must fit max_chars=%d: %v", len(query), budget, err)
			}
			if len(out) > budget {
				t.Fatalf("the reduced %d-byte-query page is %d bytes, past the %d-byte budget", len(query), len(out), budget)
			}
			if !strings.Contains(string(out), "frames") {
				t.Fatalf("the frames must survive as a signal: %s", out)
			}
			if !strings.Contains(string(out), "pkg/a.py") {
				t.Fatalf("the range must survive the budget: %s", out)
			}
			var page map[string]any
			if err := json.Unmarshal(out, &page); err != nil {
				t.Fatal(err)
			}
			if _, echoed := page["query"]; echoed && len(query) > budget/2 {
				t.Fatalf("a %d-byte query must not be echoed at max_chars=%d", len(query), budget)
			}
		}
	}
	// with room for it, the query is echoed whole
	raw, err := json.Marshal(TaskAnswer{WorkspaceID: "ws", Query: full, Decomposition: DecomposeTask(full), Ranges: []TaskRange{}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := spec.Apply(raw, toolbudget.Request{MaxChars: toolbudget.MaxMaxChars}, toolbudget.Page{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var page TaskAnswer
	if err := json.Unmarshal(out, &page); err != nil || page.Query != full {
		t.Fatalf("a budget with room keeps the echoed query whole (%v)", err)
	}
}

// The lane against the real release core and real Git (skipped when the core is not
// built): a Python, a Go, a TypeScript and a Java trace each rank their innermost repo
// frame's symbol first, an external frame is counted, and a duplicated file name is
// ambiguous through the real `git ls-files` listing.
func TestTaskFrameLaneWithTheRealCore(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", rustCoreBin(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 60*time.Second)
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("app/store.py", "import json\n\n\nclass Store:\n    def __init__(self, path):\n        self.path = path\n\n"+
		"    def load(self):\n        raw = open(self.path).read()\n        return json.loads(raw)\n")
	write("app/cli.py", "from app.store import Store\n\n\ndef run(path):\n    return Store(path).load()\n")
	write("go.mod", "module example.com/gold\n\ngo 1.22\n")
	write("ratelimit/bucket.go", "package ratelimit\n\ntype TokenBucket struct{ tokens int }\n\n"+
		"func (b *TokenBucket) Allow() bool {\n\tif b.tokens == 0 {\n\t\treturn false\n\t}\n\tb.tokens--\n\treturn true\n}\n")
	write("web/src/router.ts", "export function matchRoute(routes: string[], url: string): string | undefined {\n"+
		"  return routes.find((r) => url.startsWith(r));\n}\n")
	write("src/main/java/com/acme/Pool.java", "package com.acme;\n\npublic class Pool {\n    public static class Lease {\n"+
		"        public void release() {\n            throw new IllegalStateException(\"closed\");\n        }\n    }\n}\n")
	// past the index's 1 MiB per-file bound: the index keeps its row unread (line count 0)
	var huge strings.Builder
	for i := 0; huge.Len() <= 1<<20; i++ {
		fmt.Fprintf(&huge, "CONSTANT_%06d = %d  # generated\n", i, i)
	}
	write("gen/huge_pb2.py", huge.String())
	write("a/util.py", "def helper():\n    return 1\n")
	write("b/util.py", "def helper():\n    return 2\n")
	for _, args := range [][]string{
		{"init", "-q"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"},
		{"add", "-A"}, {"commit", "-qm", "c"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	dataDir := t.TempDir()
	snap, err := LoadWorkspace(dataDir, WorkspaceLoadRequest{RootPath: root, AutoScan: true, PreferCachedSnapshot: true})
	if err != nil {
		t.Fatal(err)
	}
	ws := snap.Workspace.WorkspaceID
	for _, tc := range []struct {
		name, task, path, symbol string
		external                 int
	}{
		{"python", "Traceback (most recent call last):\n  File \"/ci/build/app/cli.py\", line 5, in run\n" +
			"    return Store(path).load()\n  File \"/ci/build/app/store.py\", line 10, in load\n    return json.loads(raw)\n" +
			"  File \"/usr/lib/python3.12/json/__init__.py\", line 346, in loads\n    return _default_decoder.decode(s)\n" +
			"json.decoder.JSONDecodeError: Expecting value\n", "app/store.py", "Store/load", 1},
		{"go", "panic: runtime error: invalid memory address or nil pointer dereference\n\ngoroutine 7 [running]:\n" +
			"example.com/gold/ratelimit.(*TokenBucket).Allow(0x0)\n\t/home/runner/work/gold/gold/ratelimit/bucket.go:6 +0x1c\n" +
			"net/http.HandlerFunc.ServeHTTP(0x0, {0x0, 0x0}, 0x0)\n\t/usr/local/go/src/net/http/server.go:2171 +0x29\n",
			"ratelimit/bucket.go", "TokenBucket/Allow", 1},
		{"node", "TypeError: Cannot read properties of undefined (reading 'startsWith')\n" +
			"    at /srv/app/web/src/router.ts:2:38\n    at Array.find (<anonymous>)\n" +
			"    at matchRoute (/srv/app/web/src/router.ts:2:17)\n" +
			"    at Module._compile (node:internal/modules/cjs/loader:1256:14)\n", "web/src/router.ts", "matchRoute", 1},
		{"java", "Exception in thread \"main\" java.lang.IllegalStateException: closed\n" +
			"\tat com.acme.Pool$Lease.release(Pool.java:6)\n\tat java.base/java.lang.Thread.run(Thread.java:833)\n",
			"src/main/java/com/acme/Pool.java", "release", 1},
	} {
		ans, err := TaskSearch(t.Context(), dataDir, ws, tc.task, 5, "", "")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(ans.Ranges) == 0 {
			t.Fatalf("%s: no range; frames %+v, degradations %v", tc.name, ans.Decomposition.Frames, ans.Degradations)
		}
		r := ans.Ranges[0]
		// since C-FRAMES.2 other lanes may also find it: the frame lane leads its lanes
		if r.Path != tc.path || !strings.HasSuffix(r.Name, tc.symbol) || len(r.Lanes) == 0 || r.Lanes[0] != "frame" {
			t.Fatalf("%s: the innermost repo frame's symbol %s in %s must rank first: %+v; frames %+v; degradations %v",
				tc.name, tc.symbol, tc.path, r, ans.Decomposition.Frames, ans.Degradations)
		}
		if ans.Decomposition.ExternalFrames != tc.external {
			t.Fatalf("%s: %d external frames, want %d", tc.name, ans.Decomposition.ExternalFrames, tc.external)
		}
	}
	// a frame in the oversized file resolves to it through the real overview, which
	// answers its row with line count 0: lower_bound on its file line, never "past the end"
	ans, err := TaskSearch(t.Context(), dataDir, ws, "Traceback (most recent call last):\n"+
		"  File \"/ci/build/gen/huge_pb2.py\", line 20000, in <module>\nValueError: x\n", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Decomposition.Frames) != 1 || len(ans.Ranges) == 0 {
		t.Fatalf("the oversized file's frame answers: %+v %+v %v", ans.Decomposition.Frames, ans.Ranges, ans.Degradations)
	}
	if f, r := ans.Decomposition.Frames[0], ans.Ranges[0]; f.Status != frameResolved || f.Resolved != "gen/huge_pb2.py" || !f.LowerBound ||
		r.Kind != "file" || !slices.Equal(r.Lines, []int{20000, 20000}) || !strings.Contains(r.Why, "without having read it") {
		t.Fatalf("an oversized file's frame answers its file line, lower_bound: %+v %+v %v", f, r, ans.Degradations)
	}
	// util.py is tracked twice (a/util.py, b/util.py): through the real listing a frame
	// printed as util.py ends both, so it is ambiguous; one printed under another
	// checkout's directory shares no whole suffix with either and stays unresolved
	ans, err = TaskSearch(t.Context(), dataDir, ws, "  File \"/ci/build/util.py\", line 2, in helper\n", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Decomposition.Frames) != 1 || ans.Decomposition.Frames[0].Status != frameUnresolved {
		t.Fatalf("a foreign util.py shares no suffix with a/util.py or b/util.py: %+v", ans.Decomposition.Frames)
	}
	ans, err = TaskSearch(t.Context(), dataDir, ws, "  File \"util.py\", line 2, in helper\n", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Decomposition.Frames) != 1 || ans.Decomposition.Frames[0].Status != frameAmbiguous {
		t.Fatalf("two util.py files make the frame ambiguous: %+v; degradations %v", ans.Decomposition.Frames, ans.Degradations)
	}
}

// A failed tracked-path listing is named as a failure, not as a cut listing: the suffix
// rule could not run, which is not the same as a listing too long to prove uniqueness.
func TestTaskFrameListingFailureIsNotACut(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	useTaskFrameStubs(t, nil, nil)
	taskFrameListPaths = func(context.Context, string, []string) ([]string, bool, error) {
		return nil, false, fmt.Errorf("git ls-files: exit status 128")
	}
	ans, err := TaskSearch(context.Background(), dataDir, ws, "  File \"/ci/proj/app/store.py\", line 5, in load\n", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(ans.Degradations, func(d string) bool { return strings.Contains(d, "could not list tracked paths") }) {
		t.Fatalf("the listing failure is named: %v", ans.Degradations)
	}
	if slices.ContainsFunc(ans.Degradations, func(d string) bool { return strings.Contains(d, "was cut") }) {
		t.Fatalf("a failed listing is not reported as a cut one: %v", ans.Degradations)
	}
}

// An absolute frame the root rule places under the workspace root names that exact
// file: when the index does not hold it (generated, ignored or untracked code), it stays
// unresolved rather than falling through to a suffix guess about a different file.
func TestTaskFrameUnderTheRootDoesNotFallBackToSuffix(t *testing.T) {
	dataDir, ws, root, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	useTaskFrameStubs(t, map[string]*taskFrameFile{
		"setup.py": {Symbols: []taskFrameSymbol{frameFn("main", 1, 20)}},
	}, []string{"setup.py"})
	task := fmt.Sprintf("Traceback (most recent call last):\n  File \"%s/build/gen/setup.py\", line 3, in <module>\nValueError: x\n",
		filepath.ToSlash(root))
	ans, err := TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Decomposition.Frames) != 1 {
		t.Fatalf("one frame: %+v", ans.Decomposition.Frames)
	}
	if f := ans.Decomposition.Frames[0]; f.Status != frameUnresolved || f.Resolved != "" {
		t.Fatalf("an unindexed file under the root must not resolve to the root setup.py: %+v", f)
	}
	for _, r := range ans.Ranges {
		if slices.Contains(r.Lanes, "frame") {
			t.Fatalf("no frame range for an unresolved frame: %+v", ans.Ranges)
		}
	}
	// the same file name printed under another checkout still resolves by its suffix
	ans, err = TaskSearch(context.Background(), dataDir, ws, "  File \"/ci/proj/setup.py\", line 3, in <module>\n", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if f := ans.Decomposition.Frames[0]; f.Status != frameResolved || f.Resolved != "setup.py" || f.Via != "suffix" {
		t.Fatalf("a foreign checkout's setup.py resolves by suffix: %+v", f)
	}
}

// The task query bound stays within what the frame parser reads, so a pasted
// traceback that mode=task accepts is parsed whole.
func TestTaskQueryBoundFitsTheFrameScan(t *testing.T) {
	if TaskMaxQueryBytes > evidence.MaxFrameScanBytes {
		t.Fatalf("TaskMaxQueryBytes %d exceeds the frame scan bound %d", TaskMaxQueryBytes, evidence.MaxFrameScanBytes)
	}
}

// A frame path with no extension names a directory as often as a file: it is never
// read, so a pasted `File "src"` or `at f (lib:1:2)` costs no directory overview.
func TestTaskFrameDirectoryShapedPathIsNotRead(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	reads := useTaskFrameStubs(t, map[string]*taskFrameFile{"src": {}, "lib": {}}, []string{"src/lib.go"})
	task := "Traceback (most recent call last):\n  File \"src\", line 3, in <module>\nValueError: x\n" +
		"TypeError: y\n    at f (lib:1:2)\n"
	ans, err := TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Decomposition.Frames) != 2 {
		t.Fatalf("two frames parsed: %+v", ans.Decomposition.Frames)
	}
	if len(*reads) != 0 {
		t.Fatalf("a directory-shaped frame path must not be read: %v", *reads)
	}
	for _, f := range ans.Decomposition.Frames {
		if f.Status != frameUnresolved {
			t.Fatalf("a directory-shaped frame stays unresolved: %+v", f)
		}
	}
	// unresolved here is not "the index has no such file": the degradation names them
	if !slices.ContainsFunc(ans.Degradations, func(d string) bool {
		return strings.Contains(d, "without a file extension") && strings.Contains(d, "`src:3`") && strings.Contains(d, "`lib:1`")
	}) {
		t.Fatalf("the extensionless frames are named: %v", ans.Degradations)
	}
}

// A frame whose line is past its indexed file's end names no line of the file: it stays
// unresolved and is named in the degradations, never answered as a span that does not
// exist, even as its trace's innermost frame.
func TestTaskFrameLinePastTheFileEndIsUnresolved(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	useTaskFrameStubs(t, map[string]*taskFrameFile{
		"pkg/store.py": {Symbols: []taskFrameSymbol{frameFn("load", 2, 8)}, LineCount: 10},
		"pkg/cli.py":   {Symbols: []taskFrameSymbol{frameFn("run", 1, 5)}, LineCount: 5},
		"pkg/grown.py": {Symbols: []taskFrameSymbol{frameFn("load", 2, 8)}, LineCount: 10, Dirty: true},
	}, nil)
	task := "Traceback (most recent call last):\n  File \"pkg/cli.py\", line 4, in run\n" +
		"  File \"pkg/store.py\", line 44, in load\nValueError: x\n"
	ans, err := TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var stale TaskFrame
	for _, f := range ans.Decomposition.Frames {
		if f.Path == "pkg/store.py" {
			stale = f
		}
	}
	if stale.Status != frameUnresolved || stale.Resolved != "" || stale.Symbol != "" {
		t.Fatalf("a line past the file's end is unresolved: %+v", stale)
	}
	for _, r := range ans.Ranges {
		if r.Path == "pkg/store.py" {
			t.Fatalf("no range at a line the file does not have: %+v", ans.Ranges)
		}
	}
	if len(ans.Ranges) == 0 || ans.Ranges[0].Name != "run" {
		t.Fatalf("the next frame answers first: %+v", ans.Ranges)
	}
	if !slices.ContainsFunc(ans.Degradations, func(d string) bool {
		return strings.Contains(d, "past its indexed file's end") && strings.Contains(d, "`pkg/store.py:44`")
	}) {
		t.Fatalf("the past-end frame is named: %v", ans.Degradations)
	}
	// A file that changed since it was indexed most often grew before the traceback was
	// taken: its innermost frame keeps its file line, lower_bound, rather than drop out.
	task = "Traceback (most recent call last):\n  File \"pkg/cli.py\", line 4, in run\n" +
		"  File \"pkg/grown.py\", line 44, in load\nValueError: x\n"
	ans, err = TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var grown TaskFrame
	for _, f := range ans.Decomposition.Frames {
		if f.Path == "pkg/grown.py" {
			grown = f
		}
	}
	if grown.Status != frameResolved || grown.Resolved != "pkg/grown.py" || !grown.LowerBound || grown.Symbol != "" {
		t.Fatalf("a dirty file's past-end frame answers its file line, lower_bound: %+v", grown)
	}
	if len(ans.Ranges) == 0 {
		t.Fatalf("no range: %v", ans.Degradations)
	}
	r := ans.Ranges[0]
	if r.Kind != "file" || r.Path != "pkg/grown.py" || !slices.Equal(r.Lines, []int{44, 44}) ||
		!strings.Contains(r.Why, "past the file's indexed end (10 lines)") || !strings.Contains(r.Why, "changed since it was indexed") ||
		!strings.Contains(r.Why, "lower_bound") {
		t.Fatalf("the dirty file's innermost frame still answers first, lower_bound: %+v", r)
	}
	if slices.ContainsFunc(ans.Degradations, func(d string) bool { return strings.Contains(d, "so it is unresolved") }) ||
		!slices.ContainsFunc(ans.Degradations, func(d string) bool {
			return strings.Contains(d, "changed since it was indexed") && strings.Contains(d, "`pkg/grown.py:44`")
		}) {
		t.Fatalf("the dirty past-end frame is named as answered, not unresolved: %v", ans.Degradations)
	}
}

// A file the index holds without having read it (oversized, past the byte envelope,
// unreadable) carries line count 0 and no symbols: 0 is "unknown", not "empty", so a
// frame in it answers its file line, lower_bound, and is never called past the end.
func TestTaskFrameInAFileTheIndexHoldsUnreadIsLowerBound(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	useTaskFrameStubs(t, map[string]*taskFrameFile{
		"gen/api_pb2.py": {LineCount: -1},
		"dist/app.js":    {LineCount: -1},
	}, nil)
	task := "Traceback (most recent call last):\n  File \"gen/api_pb2.py\", line 4000, in <module>\nValueError: x\n" +
		"TypeError: y\n    at render (dist/app.js:1:45678)\n"
	ans, err := TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Decomposition.Frames) != 2 {
		t.Fatalf("two frames: %+v", ans.Decomposition.Frames)
	}
	for _, f := range ans.Decomposition.Frames {
		if f.Status != frameResolved || f.Resolved != f.Path || !f.LowerBound || f.Symbol != "" {
			t.Fatalf("a frame in an unread file resolves to it, lower_bound: %+v", f)
		}
	}
	if len(ans.Ranges) != 2 {
		t.Fatalf("two file ranges: %+v", ans.Ranges)
	}
	for _, r := range ans.Ranges {
		if r.Kind != "file" || !strings.Contains(r.Why, "without having read it") || !strings.Contains(r.Why, "lower_bound") ||
			strings.Contains(r.Why, "outside") {
			t.Fatalf("an unread file's frame answers its file line, lower_bound: %+v", r)
		}
	}
	if !slices.Equal(ans.Ranges[0].Lines, []int{4000, 4000}) || !slices.Equal(ans.Ranges[1].Lines, []int{1, 1}) {
		t.Fatalf("each range is its frame's line: %+v", ans.Ranges)
	}
	if slices.ContainsFunc(ans.Degradations, func(d string) bool { return strings.Contains(d, "has 0 lines") || strings.Contains(d, "past its") }) {
		t.Fatalf("an unread file is not 0 lines long: %v", ans.Degradations)
	}
	if !slices.ContainsFunc(ans.Degradations, func(d string) bool {
		return strings.Contains(d, "without having read it") && strings.Contains(d, "`gen/api_pb2.py:4000`")
	}) {
		t.Fatalf("the unread file's frame is named: %v", ans.Degradations)
	}
}

// A frame no listed symbol holds is never claimed "outside any indexed symbol": the
// outline cannot prove it (child lists and the per-file symbol cap drop symbols without
// a flag), so the frame is lower_bound either way. A flagged truncated outline is also
// named in the degradations.
func TestTaskFrameOutsideATruncatedOutlineIsLowerBound(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	useTaskFrameStubs(t, map[string]*taskFrameFile{
		"gen/big.py":   {Symbols: []taskFrameSymbol{frameFn("first", 1, 9)}, LineCount: 9000, SymbolsTruncated: true},
		"gen/small.py": {Symbols: []taskFrameSymbol{frameFn("only", 1, 9)}, LineCount: 90},
	}, nil)
	for _, tc := range []struct {
		file      string
		truncated bool
	}{{"gen/big.py", true}, {"gen/small.py", false}} {
		task := fmt.Sprintf("Traceback (most recent call last):\n  File \"%s\", line 50, in f\nValueError: x\n", tc.file)
		ans, err := TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(ans.Decomposition.Frames) != 1 || len(ans.Ranges) == 0 {
			t.Fatalf("%s: one frame and its range: %+v %+v", tc.file, ans.Decomposition.Frames, ans.Ranges)
		}
		f, r := ans.Decomposition.Frames[0], ans.Ranges[0]
		if r.Kind != "file" || r.Path != tc.file || !slices.Equal(r.Lines, []int{50, 50}) {
			t.Fatalf("%s: the frame answers its file line: %+v", tc.file, r)
		}
		named := slices.ContainsFunc(ans.Degradations, func(d string) bool { return strings.Contains(d, "truncated file outline") })
		if tc.truncated {
			if !f.LowerBound || !strings.Contains(r.Why, "symbol holding it is unknown") || !strings.Contains(r.Why, "lower_bound") || !named {
				t.Fatalf("%s: a truncated outline cannot place the line: %+v %q %v", tc.file, f, r.Why, ans.Degradations)
			}
		} else if !f.LowerBound || !strings.Contains(r.Why, "symbol holding it, if any, is unknown") || !strings.Contains(r.Why, "(lower_bound)") || named {
			t.Fatalf("%s: an unflagged outline cannot prove the line is outside every symbol: %+v %q %v", tc.file, f, r.Why, ans.Degradations)
		}
		if strings.Contains(r.Why, "outside any indexed symbol") {
			t.Fatalf("%s: an outline read must not claim the line is outside every symbol: %q", tc.file, r.Why)
		}
	}
}

// A workspace that itself sits under a vendor/ directory (a dependency opened to patch
// it) resolves its own absolute frames: the lane hands the parser its root, so only the
// part of the path below the root is tested against the external patterns.
func TestTaskFrameRootUnderAVendorDirectoryKeepsItsFrames(t *testing.T) {
	useTaskFrameStubs(t, map[string]*taskFrameFile{
		"src/a.go": {Symbols: []taskFrameSymbol{frameFn("F", 1, 9)}},
	}, nil)
	root := "/nonexistent-xm-test/home/u/vendor/app"
	task := "goroutine 1 [running]:\nexample.com/app/src.F()\n\t" + root + "/src/a.go:3 +0x1d\n" +
		"example.com/app/src.G()\n\t" + root + "/vendor/example.com/dep/b.go:7 +0x1d\n"
	ranges, frames, external, _ := taskFrameLane(context.Background(), root, "ws", task, 5, func(string) bool { return true })
	if len(frames) != 1 || frames[0].Status != frameResolved || frames[0].Resolved != "src/a.go" || frames[0].Via != "root" {
		t.Fatalf("the workspace's own frame resolves under a vendor/ root: %+v", frames)
	}
	if external != 1 {
		t.Fatalf("a vendor/ directory inside the workspace is still external: %d", external)
	}
	if len(ranges) != 1 || ranges[0].Name != "F" {
		t.Fatalf("one frame range: %+v", ranges)
	}
}

// Git reads pathspec magic only after a leading `:` (`:!x`, `:(exclude)x`), which
// taskFrameNameListable rejects; a bare leading `!` or `^` is a literal character. A
// frame file named `!x.py` therefore lists only its own matches through the real
// `git ls-files` and never widens the shared listing to the whole tree, and a name that
// matches nothing lists nothing, complete.
func TestTaskFrameListingReadsALeadingBangLiterally(t *testing.T) {
	_, _, root, git := historyRepo(t)
	writeRepoFile(t, root, "pkg/!x.py", "x = 1\n")
	writeRepoFile(t, root, "pkg/y.py", "y = 1\n")
	git("add", ".")
	git("commit", "-q", "-m", "bang")
	for name, want := range map[string][]string{"!x.py": {"pkg/!x.py"}, "!zz.py": nil, "^y.py": nil} {
		if !taskFrameNameListable(name) {
			t.Fatalf("%q is a plain file name", name)
		}
		got, complete, err := listTaskFramePaths(context.Background(), root, []string{name})
		if err != nil || !complete || !slices.Equal(got, want) {
			t.Fatalf("listing %q = %q (complete %v, %v), want %q", name, got, complete, err, want)
		}
	}
}

// A Maven plugin repository's own `org.apache.maven.plugins.*` frame reaches the
// resolver and answers its method; a Gradle frame the repository does not hold stays
// unresolved rather than being counted as external; the JDK frame is external.
func TestTaskFrameMavenPluginFrameResolves(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	mojo := "src/main/java/org/apache/maven/plugins/foo/MyMojo.java"
	useTaskFrameStubs(t, map[string]*taskFrameFile{
		mojo: {Symbols: []taskFrameSymbol{{NamePath: "MyMojo", Kind: "Class", Lines: [2]int{10, 80},
			Children: []taskFrameSymbol{{NamePath: "MyMojo/execute", Kind: "Method", Lines: [2]int{30, 50}}}}}},
	}, []string{mojo})
	task := "org.apache.maven.plugin.MojoExecutionException: boom\n" +
		"\tat org.apache.maven.plugins.foo.MyMojo.execute(MyMojo.java:42)\n" +
		"\tat org.gradle.api.internal.AbstractTask.run(AbstractTask.java:7)\n" +
		"\tat java.base/java.lang.Thread.run(Thread.java:840)\n"
	ans, err := TaskSearch(context.Background(), dataDir, ws, task, 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	d := ans.Decomposition
	if len(d.Frames) != 2 || d.ExternalFrames != 1 {
		t.Fatalf("the Maven and Gradle frames are kept, the JDK frame is external: %+v", d)
	}
	if f := d.Frames[0]; f.Status != frameResolved || f.Resolved != mojo || f.Via != "suffix" || f.Symbol != "MyMojo/execute" {
		t.Fatalf("the plugin's own frame resolves by its package path: %+v", f)
	}
	if f := d.Frames[1]; f.Status != frameUnresolved {
		t.Fatalf("a Gradle frame the repository does not hold stays unresolved: %+v", f)
	}
	if len(ans.Ranges) == 0 || ans.Ranges[0].Name != "MyMojo/execute" || !strings.Contains(ans.Ranges[0].Why, "innermost repository frame") {
		t.Fatalf("the plugin's frame is the trace's innermost repository frame: %+v", ans.Ranges)
	}
}

// What the parser matched and did not keep is named in a degradation, with or without
// a kept frame beside it.
func TestTaskFrameLaneNamesDiscardedFrames(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, nil)
	useTaskFrameStubs(t, map[string]*taskFrameFile{"app/b.py": {Symbols: []taskFrameSymbol{frameFn("h", 1, 9)}}}, nil)
	for _, tc := range []struct {
		task   string
		ranges int
	}{
		{"Traceback (most recent call last):\n  File \"app/a.py\", line 0, in f\n  File \"app/b.py\", line 4, in h\nValueError: x\n", 1},
		{"Traceback (most recent call last):\n  File \"app/a.py\", line 0, in f\nValueError: x\n", 0},
	} {
		ans, err := TaskSearch(context.Background(), dataDir, ws, tc.task, 5, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(ans.Degradations, func(d string) bool { return strings.Contains(d, "1 frame(s) were discarded") }) {
			t.Fatalf("the discarded frame is named: %v", ans.Degradations)
		}
		frames := 0
		for _, r := range ans.Ranges {
			if slices.Contains(r.Lanes, "frame") {
				frames++
			}
		}
		if frames != tc.ranges {
			t.Fatalf("%d frame ranges, want %d: %+v", frames, tc.ranges, ans.Ranges)
		}
	}
}
