package workspaceops

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xmustard/api-go/internal/budget"
	"xmustard/api-go/internal/rustcore"
)

// companionsAsk is one companionsCall a test saw.
type companionsAsk struct {
	root, head   string
	cacheOnly    bool
	topRelative  bool
	budget       time.Duration
	residentOnly bool
	paths        []string
}

// fakeCompanions replaces companionsCall with answer, recording every call.
func fakeCompanions(t *testing.T, answer func(companionsAsk) ([]byte, error)) func() []companionsAsk {
	t.Helper()
	var mu sync.Mutex
	var asks []companionsAsk
	prev := companionsCall
	companionsCall = func(ctx context.Context, req companionsReq) ([]byte, error) {
		a := companionsAsk{req.root, req.head, req.cacheOnly, req.topRelative, req.budget,
			rustcore.IsResidentOnly(ctx), slices.Clone(req.paths)}
		mu.Lock()
		asks = append(asks, a)
		mu.Unlock()
		return answer(a)
	}
	t.Cleanup(func() { companionsCall = prev })
	return func() []companionsAsk {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(asks)
	}
}

// waitFills waits until no background fill is in flight.
func waitFills(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		busy := false
		companionsFills.Range(func(any, any) bool { busy = true; return false })
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("a companions fill is still running")
}

func companionRows(n int) string {
	rows := make([]string, n)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"path":"c%d.go","confidence":0.9,"support":4,"last_together":"2026-12-01T00:00:00Z","with":"a.go","generated":false}`, i)
	}
	return "[" + strings.Join(rows, ",") + "]"
}

// ground's likely_missed is read cache-only on a live worker: the lookup never starts
// Git (the core answers it from its LRU or not_cached) and never starts a process (no
// worker, no lookup). A miss starts one background fill, on the worker only, which a
// later ground reads; a hit lists the first three of the core's ranking.
func TestLikelyMissedReadsTheResidentCacheOnly(t *testing.T) {
	var cached atomic.Bool
	asks := fakeCompanions(t, func(a companionsAsk) ([]byte, error) {
		if a.cacheOnly && !cached.Load() {
			return []byte(`{"basis":"history","status":"not_cached","companions":[]}`), nil
		}
		if !a.cacheOnly {
			cached.Store(true)
		}
		return []byte(`{"basis":"history","status":"ok","companions":` + companionRows(5) + `}`), nil
	})
	head := strings.Repeat("ab", 20)
	lm := likelyMissed(context.Background(), "/repo", head, []string{"a.go"})
	if lm.Status != "not_cached" || len(lm.Companions) != 0 || !strings.Contains(lm.Reason, "background fill") {
		t.Fatalf("miss = %+v", lm)
	}
	waitFills(t)
	lm = likelyMissed(context.Background(), "/repo", head, []string{"a.go"})
	if lm.Status != "ok" || lm.Total != 5 || len(lm.Companions) != likelyMissedTop || lm.Basis != "history" {
		t.Fatalf("hit = %+v", lm)
	}
	got := asks()
	if len(got) != 3 {
		t.Fatalf("calls = %+v", got)
	}
	for i, a := range got {
		// the two lookups are cache-only, the fill between them is not; all resident,
		// all with git status's top-level paths, the fill with the core's full budget
		if a.cacheOnly != (i != 1) || !a.residentOnly || !a.topRelative || a.budget != 0 || a.head != head ||
			!slices.Equal(a.paths, []string{"a.go"}) {
			t.Fatalf("call %d = %+v", i, a)
		}
	}

	// no head, no lookup; past 50 paths, no lookup
	if lm := likelyMissed(context.Background(), "/repo", "", []string{"a.go"}); lm.Status != "unavailable" {
		t.Fatalf("no head = %+v", lm)
	}
	many := make([]string, maxCompanionPaths+1)
	for i := range many {
		many[i] = fmt.Sprintf("f%d.go", i)
	}
	if lm := likelyMissed(context.Background(), "/repo", head, many); lm.Status != "skipped" {
		t.Fatalf("too many = %+v", lm)
	}
	if lm := likelyMissed(context.Background(), "/repo", head, nil); lm != nil {
		t.Fatalf("no changes = %+v", lm)
	}
	if len(asks()) != 3 {
		t.Fatalf("a refused lookup called the core: %+v", asks())
	}
}

// A cached answer that is not ok (a shallow clone's unavailable) is ground's answer:
// passed through with its reason, and no fill starts for it.
func TestLikelyMissedPassesACachedUnavailableThrough(t *testing.T) {
	asks := fakeCompanions(t, func(companionsAsk) ([]byte, error) {
		return []byte(`{"basis":"history","status":"unavailable","reason":"shallow clone: its history is cut","companions":[],"cached":true}`), nil
	})
	lm := likelyMissed(context.Background(), "/repo", strings.Repeat("ef", 20), []string{"a.go"})
	waitFills(t)
	if lm.Status != "unavailable" || !strings.Contains(lm.Reason, "shallow") || len(lm.Companions) != 0 {
		t.Fatalf("likely_missed = %+v", lm)
	}
	if got := asks(); len(got) != 1 || !got[0].cacheOnly {
		t.Fatalf("a cached unavailable started a fill: %+v", got)
	}
}

// With the worker on but not running, the real bridge refuses the resident-only lookup at
// once: ground lists not_cached and starts no process, for the lookup or for a fill.
func TestLikelyMissedStartsNoProcessWithoutAWorker(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_WORKER", "1")
	marker := filepath.Join(t.TempDir(), "ran")
	core := filepath.Join(t.TempDir(), "xmustard-core")
	if err := os.WriteFile(core, []byte("#!/bin/sh\ntouch "+marker+"\necho '{}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XMUSTARD_CORE_BIN", core)
	before := budget.Counters().SpawnsTotal
	lm := likelyMissed(context.Background(), t.TempDir(), strings.Repeat("cd", 20), []string{"a.go"})
	waitFills(t)
	if lm.Status != "not_cached" || !strings.Contains(lm.Reason, "no resident core worker") {
		t.Fatalf("likely_missed = %+v", lm)
	}
	if _, err := os.Stat(marker); err == nil || budget.Counters().SpawnsTotal != before {
		t.Fatal("ground's likely_missed started a process")
	}
}

// impact scope= reads the history of the diff's changed files at the diff's old side,
// so a commit's own co-changes never vouch for it; summary_only, an empty diff and a
// diff past 50 files ask nothing.
func TestChangeCompanionsReadTheDiffsOldSide(t *testing.T) {
	dataDir, ws := seedGroundBenchWorkspace(t)
	asks := fakeCompanions(t, func(companionsAsk) ([]byte, error) {
		return []byte(`{"basis":"history","status":"ok","companions":[],"pass_counters":{"git_spawns":4}}`), nil
	})
	result := func(scope, extra string, total int) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"scope":%q,"head":"h1",%s"changed_files_total":%d,"changed_files":[{"path":"b.go"},{"path":"a.go"}],"changed_symbols":[]}`,
			scope, extra, total))
	}
	for _, tc := range []struct{ scope, extra, rev string }{
		{"all", ``, "h1"},
		{"unstaged", ``, "h1"},
		{"staged", ``, "h1"},
		{"compare", `"base":"b0",`, "b0"},
		{"commit", ``, "h1^"},
		{"range", `"base":"b0","merge_base":"m0",`, "m0"},
	} {
		out := WithChangeCompanions(context.Background(), dataDir, ws, false, result(tc.scope, tc.extra, 2))
		var res struct {
			Companions map[string]json.RawMessage `json:"companions"`
		}
		if err := json.Unmarshal(out, &res); err != nil || string(res.Companions["status"]) != `"ok"` {
			t.Fatalf("%s: %s", tc.scope, out)
		}
		if _, kept := res.Companions["pass_counters"]; kept {
			t.Fatalf("%s: the core's pass counters came along: %s", tc.scope, out)
		}
		a := asks()[len(asks())-1]
		if a.head != tc.rev || a.cacheOnly || a.topRelative || !slices.Equal(a.paths, []string{"b.go", "a.go"}) {
			t.Fatalf("%s: asked %+v, want head %s", tc.scope, a, tc.rev)
		}
		// the core's budget ends before impact stops waiting, by the worker's kill
		// grace, so impact never abandons a read still running (which retires the worker)
		if a.budget <= 0 || a.budget+2*time.Second > companionsTimeout {
			t.Fatalf("%s: budget %v against a %v wait", tc.scope, a.budget, companionsTimeout)
		}
	}
	n := len(asks())
	in := result("all", ``, 2)
	if out := WithChangeCompanions(context.Background(), dataDir, ws, true, in); string(out) != string(in) {
		t.Fatalf("summary_only gained companions: %s", out)
	}
	if out := WithChangeCompanions(context.Background(), dataDir, ws, false, result("all", ``, 0)); strings.Contains(string(out), "companions") {
		t.Fatalf("an empty diff gained companions: %s", out)
	}
	out := WithChangeCompanions(context.Background(), dataDir, ws, false, result("all", ``, 51))
	if !strings.Contains(string(out), `"status":"skipped"`) {
		t.Fatalf("a 51-file diff: %s", out)
	}
	// a root commit has no old side
	out = WithChangeCompanions(context.Background(), dataDir, ws, false,
		json.RawMessage(`{"scope":"all","changed_files_total":1,"changed_files":[{"path":"a.go"}]}`))
	if !strings.Contains(string(out), `"status":"unavailable"`) {
		t.Fatalf("no commit: %s", out)
	}
	if len(asks()) != n {
		t.Fatalf("a refused read called the core: %+v", asks()[n:])
	}
	// symbol=: the defining files, at HEAD; nothing for summary_only or an unresolved target
	sym := json.RawMessage(`{"defined_in":["pkg/a.go"],"by_depth":[]}`)
	if out := WithSymbolCompanions(context.Background(), dataDir, ws, false, sym); !strings.Contains(string(out), `"companions":{`) {
		t.Fatalf("symbol: %s", out)
	}
	if a := asks()[len(asks())-1]; a.head != "" || a.budget != companionsBudget || !slices.Equal(a.paths, []string{"pkg/a.go"}) {
		t.Fatalf("symbol asked %+v", a)
	}
	n = len(asks())
	WithSymbolCompanions(context.Background(), dataDir, ws, true, sym)
	WithSymbolCompanions(context.Background(), dataDir, ws, false, json.RawMessage(`{"defined_in":[],"impacted_count":null}`))
	if len(asks()) != n {
		t.Fatal("summary_only or an unresolved target read history")
	}
}

// End to end with the real core and its resident worker: a.go and b.go changed together
// three times, a.go is edited in the working tree. ground's first call finds the cache
// empty and fills it in the background; the next lists b.go as likely missed, and
// impact scope=all answers b.go from the same cache entry. Run with the workspace at
// the repository's top and in a subdirectory of it, where git status (ground's working
// changes) names paths from the top and a file outside the workspace changes too.
func TestCompanionsWithTheRealCoreAndWorker(t *testing.T) {
	for _, sub := range []string{"", "app"} {
		t.Run("root="+cmp.Or(sub, "top"), func(t *testing.T) { companionsEndToEnd(t, sub) })
	}
}

func companionsEndToEnd(t *testing.T, sub string) {
	t.Setenv("XMUSTARD_CORE_BIN", rustCoreBin(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "1")
	t.Cleanup(func() { rustcore.RecycleCoreWorker() })
	useTestGovernor(t, 30*time.Second)
	dataDir, repo := t.TempDir(), t.TempDir()
	root := filepath.Join(repo, sub)
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	// write puts rel under the workspace root, or under the repository with top=true
	write := func(rel, src string, top bool) {
		p := filepath.Join(root, rel)
		if top {
			p = filepath.Join(repo, rel)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "t")
	write("go.mod", "module example.com/m\n\ngo 1.22\n", false)
	write("c.go", "package m\n", false)
	for i := range 3 {
		write("a.go", fmt.Sprintf("package m\n\nfunc A() int { return %d }\n", i), false)
		write("b.go", fmt.Sprintf("package m\n\nfunc B() int { return %d }\n", i), false)
		if sub != "" {
			write("other/x.txt", fmt.Sprint(i), true)
		}
		git("add", "-A")
		git("commit", "-qm", fmt.Sprintf("ab %d", i))
	}
	snap, err := LoadWorkspace(dataDir, WorkspaceLoadRequest{RootPath: root, AutoScan: true, PreferCachedSnapshot: true})
	if err != nil {
		t.Fatal(err)
	}
	ws := snap.Workspace.WorkspaceID
	StartRegistrationBaseline(dataDir, ws)
	waitRegistrationBaselines(t)
	write("a.go", "package m\n\nfunc A() int { return 9 }\n", false)
	if sub != "" {
		write("other/x.txt", "outside the workspace", true)
	}

	g, err := BuildSessionGrounding(dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	if g.LikelyMissed == nil || g.LikelyMissed.Status != "not_cached" {
		t.Fatalf("first ground: likely_missed = %+v", g.LikelyMissed)
	}
	waitFills(t)
	g, err = BuildSessionGrounding(dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	lm := g.LikelyMissed
	if lm == nil || lm.Status != "ok" || len(lm.Companions) != 1 {
		t.Fatalf("second ground: likely_missed = %+v", lm)
	}
	var c struct {
		Path       string  `json:"path"`
		Confidence float64 `json:"confidence"`
		Support    int     `json:"support"`
		With       string  `json:"with"`
	}
	if err := json.Unmarshal(lm.Companions[0], &c); err != nil || c.Path != "b.go" || c.Support != 3 || c.Confidence != 1 || c.With != "a.go" {
		t.Fatalf("companion = %s", lm.Companions[0])
	}

	raw, err := DetectChangesCtx(context.Background(), dataDir, ws, map[string]string{"scope": "all"})
	if err != nil {
		t.Fatal(err)
	}
	out := WithChangeCompanions(context.Background(), dataDir, ws, false, raw)
	var res struct {
		Companions struct {
			Status     string `json:"status"`
			Cached     bool   `json:"cached"`
			Companions []struct {
				Path string `json:"path"`
			} `json:"companions"`
		} `json:"companions"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err)
	}
	if res.Companions.Status != "ok" || !res.Companions.Cached || len(res.Companions.Companions) != 1 || res.Companions.Companions[0].Path != "b.go" {
		t.Fatalf("impact scope=all companions = %+v (changes %s)", res.Companions, raw)
	}
}
