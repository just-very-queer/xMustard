package workspaceops

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/govstore"
	"xmustard/api-go/internal/rustcore"
)

// remember(valid_from) backdates a memory's world-time start: a fact that became true
// before it was proposed is recalled at a point inside that interval, and a point before
// it is not (PAR-PROV-02).
func TestRememberValidFromBackdatesTheInterval(t *testing.T) {
	dir, ws := singleAgentDir(t), "wsValidFrom"
	e := propose(t, dir, ws, "author", "launch", "the v2 API launched", func(r *ProposeContextRequest) {
		r.ValidFrom = "2026-01-01"
	})
	if e.ValidFrom == "" || !strings.HasPrefix(e.ValidFrom, "2026-01-01") {
		t.Fatalf("valid_from = %q, want 2026-01-01", e.ValidFrom)
	}
	// a date before the start does not hold; the start's own day and after it do
	for _, tc := range []struct {
		asOf string
		want bool
	}{
		{"2025-12-31T23:59:59Z", false},
		{"2026-01-01", true},
		{"2026-06-01", true},
	} {
		res := recallWith(t, dir, ws, RecallRequest{Query: "API launched", AsOf: tc.asOf, Limit: 10})
		got := ids(res)
		if (len(got) == 1 && got[0] == e.ID) != tc.want {
			t.Fatalf("as_of %s returned %v, want %s present=%v", tc.asOf, got, e.ID, tc.want)
		}
	}
}

// A malformed valid_from fails the proposal by name rather than falling back to the
// promotion time; an empty value keeps the promotion's time.
func TestRememberValidFromIsValidatedAndOptional(t *testing.T) {
	dir, ws := singleAgentDir(t), "wsValidFromBad"
	if _, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "t", Content: "fact", ValidFrom: "last tuesday"}}, ContextActor{ID: "author"}); !IsInvalidInput(err) {
		t.Fatalf("a malformed valid_from: %v", err)
	}
	e := propose(t, dir, ws, "author", "now", "a fact with no backdating")
	// the promotion's own start, inside the run's lifetime, not a date
	if e.ValidFrom == "" || strings.HasPrefix(e.ValidFrom, "2026-01-01") {
		t.Fatalf("valid_from without a backdate = %q", e.ValidFrom)
	}
}

// settleEntry passes valid_from through only on the transition to promoted: a later
// verify does not move a start the store already recorded.
func TestValidFromIsSetOnce(t *testing.T) {
	dir, ws := multiAgentDir(t), "wsValidFromOnce"
	e, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "t", Content: "peer-gated fact", Permission: "readwrite", ValidFrom: "2026-02-02"}}, ContextActor{ID: "author"})
	if err != nil {
		t.Fatal(err)
	}
	if e.ValidFrom != "" {
		t.Fatalf("a pending entry has no interval start: %q", e.ValidFrom)
	}
	var promotedEntry *ContextEntry
	for _, peer := range []string{"peer-1", "peer-2"} {
		if promotedEntry, err = VerifyContext(dir, ws, e.ID, peer, true, ""); err != nil {
			t.Fatal(err)
		}
	}
	if promotedEntry.ValidFrom == "" || !strings.HasPrefix(promotedEntry.ValidFrom, "2026-02-02") {
		t.Fatalf("the promotion did not take the proposal's start: %q", promotedEntry.ValidFrom)
	}
	// a re-verify with a different start leaves the recorded one where the first set it
	if _, err := VerifyContextOutcome(dir, ws, e.ID, ContextActor{ID: "peer-3", Verifier: true}, VerifyRequest{}); err != nil {
		t.Fatal(err)
	}
	got, _ := entryView(t, dir, ws, e.ID, false)
	if !strings.HasPrefix(got.ValidFrom, "2026-02-02") {
		t.Fatalf("a later verify moved the interval start: %q", got.ValidFrom)
	}
}

// Recall with no query, paths or seed seeds from the changed symbols (PAR-RCL-03): the
// walk begins at the symbol the working tree changed, so memory anchored near it ranks
// up. The report names the seed and marks it implicit.
func TestRecallWithoutAQuerySeedsFromChangedSymbols(t *testing.T) {
	dir, ws, _, _ := reviewRepo(t)
	origChanges, origNeighbours := recallWorkingChanges, seedNeighbours
	t.Cleanup(func() { recallWorkingChanges, seedNeighbours = origChanges, origNeighbours })
	recallWorkingChanges = func(context.Context, string, string) workingChange {
		return workingChange{files: []string{"p/a.go", "p/b.go"}, seed: "Function:p/a.go:Serve"}
	}
	var walked []string
	seedNeighbours = func(_ context.Context, _, _, seed string) (seedHood, error) {
		walked = append(walked, seed)
		return seedHood{Found: true, Files: map[string]int{"p/a.go": 0}, Symbols: map[string]int{}}, nil
	}
	near := approvedBy(t, dir, ws, "author", "approver", "agent", "the serve loop handles connections")
	storeUpdate(t, dir, ws, func(tx govstore.Tx) error {
		return tx.ReplaceAnchors(context.Background(), near.ID, []string{"p/a.go"}, nil, govstore.Actor{Principal: "test"})
	})
	for i := 0; i < 3; i++ {
		approvedBy(t, dir, ws, "author", "approver", "agent", "unrelated memory "+string(rune('a'+i)))
	}
	res := recallWith(t, dir, ws, RecallRequest{Limit: 5})
	if len(walked) != 1 || walked[0] != "Function:p/a.go:Serve" {
		t.Fatalf("the changed symbol was not the seed: walked %v", walked)
	}
	if seed, ok := res["seed"].(map[string]any); !ok || seed["symbol"] != "Function:p/a.go:Serve" || seed["implicit"] != true {
		t.Fatalf("seed report %v", res["seed"])
	}
	// the memory near the seed is on the page, and it ranks first
	if first := entriesOf(res)[0]; first.ID != near.ID {
		t.Fatalf("the memory near the changed symbol did not rank first: %s", first.ID)
	}
}

// currentWorkingChanges decodes BOTH implicit signals from ONE changetrack result, the
// real shape the core writes: the changed paths that focus the ranking, and the seed
// symbol, read from `dirty_symbols[].symbol` (the core emits no `name` key). A
// contract-break symbol is preferred as the seed, and it is qualified by its path so
// impact resolves the exact declaration. This test drives the decode end to end through
// a stub core, which the older seam-only test never did — and so could not catch the
// wrong key.
func TestCurrentWorkingChangesDecodesPathsAndSeed(t *testing.T) {
	dir := t.TempDir()
	ws := "wsChangedSeed"
	writeSnapshotWithRoot(t, dir, ws, t.TempDir())
	core := filepath.Join(t.TempDir(), "xmustard-core")
	script := `#!/bin/sh
case "$1 $2" in
"changetrack working-changes") echo '{"changed_files":[{"path":"svc/server.go","change":"modified"}],"dirty_symbols":[{"path":"svc/server.go","symbol":"Serve","qualified_name":"Serve","kind":"Function","change":"body","contract_break":false},{"path":"svc/config.go","symbol":"Load","qualified_name":"Load","kind":"Function","change":"signature","contract_break":true,"signature_change":"params 1→2"}]}' ;;
*) echo '{}' ;;
esac
`
	if err := os.WriteFile(core, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XMUSTARD_CORE_BIN", core)
	change := currentWorkingChanges(context.Background(), dir, ws)
	if len(change.files) != 1 || change.files[0] != "svc/server.go" {
		t.Fatalf("changed paths = %v, want the changed_files path", change.files)
	}
	// the contract-break symbol wins over the first-listed one, qualified by path
	if change.seed != "Function:svc/config.go:Load" {
		t.Fatalf("seed = %q, want the contract-break symbol as a UID", change.seed)
	}
}

// A dirty symbol's index kind label makes the UID form (C-HUNKGROUND: changetrack
// reports the index's labels). Only a member (method, constructor, property) is
// qualified by its container, the one container impact's uid lookup can check; a nested
// symbol of any other kind (a Rust fn in `mod tests`, a nested class, an enum variant)
// and a shortened name (`~hash.name`) go by the plain name, which the lookup resolves.
// An older core's legacy kind still maps to its label, and a kind the index splits
// several ways (the legacy type) or none falls back to the plain name impact resolves
// by name.
func TestChangedSeedTargetQualifiesByKind(t *testing.T) {
	for _, tc := range []struct {
		kind, symbol, qualified, path, want string
	}{
		{"Function", "Serve", "Serve", "svc/a.go", "Function:svc/a.go:Serve"},
		{"Method", "Get", "Store.Get", "svc/b.go", "Method:svc/b.go:Store.Get"},
		{"Constructor", "new", "geometry.Point.new", "src/p.rs", "Constructor:src/p.rs:geometry.Point.new"},
		{"Property", "port", "Config.port", "svc/c.ts", "Property:svc/c.ts:Config.port"},
		{"Method", "load", "Loader.load", "lib/l.py", "Method:lib/l.py:Loader.load"},
		{"Method", "run", "Job.run", "src/Job.java", "Method:src/Job.java:Job.run"},
		// the core lower-cases the extension (Lang::for_path), so the gate does too
		{"Method", "Get", "Store.Get", "svc/Store.GO", "Method:svc/Store.GO:Store.Get"},
		{"Method", "load", "Job.load", "lib/Job.PY", "Method:lib/Job.PY:Job.load"},
		{"Method", "Run", "Job.Run", "src/Job.CS", "Method:src/Job.CS:Run"},
		// the resolver links no member of these languages to its type, so the container
		// cannot be checked and the plain name goes, as on main
		{"Method", "Run", "Job.Run", "src/Job.cs", "Method:src/Job.cs:Run"},
		{"Constructor", "Job", "Job.Job", "src/Job.cs", "Constructor:src/Job.cs:Job"},
		{"Property", "Name", "Job.Name", "src/Job.cs", "Property:src/Job.cs:Name"},
		{"Method", "run", "Job.run", "lib/job.rb", "Method:lib/job.rb:run"},
		{"Method", "run", "Job.run", "src/Job.php", "Method:src/Job.php:run"},
		{"Method", "run", "Job.run", "src/Job.kt", "Method:src/Job.kt:run"},
		{"Method", "run", "Job.run", "Sources/Job.swift", "Method:Sources/Job.swift:run"},
		{"Method", "run", "Job.run", "src/job.cpp", "Method:src/job.cpp:run"},
		{"Method", "run", "Job.run", "Makefile", "Method:Makefile:run"},
		{"Method", "run", "Job.run", "src.go/job", "Method:src.go/job:run"},
		{"Struct", "Config", "Config", "svc/c.go", "Struct:svc/c.go:Config"},
		{"Function", "t", "tests.t", "p.rs", "Function:p.rs:t"},
		{"Class", "Inner", "Outer.Inner", "src/O.java", "Class:src/O.java:Inner"},
		{"EnumMember", "Red", "Color.Red", "src/c.rs", "EnumMember:src/c.rs:Red"},
		{"Function", "f", "ns.f", "web/n.ts", "Function:web/n.ts:f"},
		{"Method", "run", "~0123456789abcdef.run", "svc/long.go", "Method:svc/long.go:run"},
		{"TypeAlias", "ID", "", "ui/w.ts", "TypeAlias:ui/w.ts:ID"},
		{"function", "Serve", "", "svc/a.go", "Function:svc/a.go:Serve"},
		{"method", "Store.Get", "", "svc/b.go", "Method:svc/b.go:Store.Get"},
		{"class", "Widget", "", "ui/w.ts", "Class:ui/w.ts:Widget"},
		{"type", "Config", "", "svc/c.go", "Config"},
		{"", "Loose", "", "svc/e.go", "Loose"},
	} {
		if got := changedSeedTarget(tc.path, tc.symbol, tc.qualified, tc.kind); got != tc.want {
			t.Errorf("changedSeedTarget(%q, %q, %q, %q) = %q, want %q", tc.path, tc.symbol, tc.qualified, tc.kind, got, tc.want)
		}
	}
}

// The seed gate's extension list mirrors the resolver by hand (haiku round 5): this pins
// it to the Rust sources, the languages of resolve/scope.rs FAMILIES and each one's
// extensions in its lang pack, so a language the resolver gains fails here instead of
// silently seeding its members by their plain name.
func TestResolverOwnedExtensionsMirrorTheResolversFamilies(t *testing.T) {
	core := filepath.Join("..", "..", "..", "rust-core", "src", "index")
	scope, err := os.ReadFile(filepath.Join(core, "resolve", "scope.rs"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(scope)
	start := strings.Index(src, "const FAMILIES")
	if start < 0 {
		t.Fatal("scope.rs has no FAMILIES table")
	}
	end := strings.Index(src[start:], "];")
	if end < 0 {
		t.Fatal("scope.rs FAMILIES table has no end")
	}
	langs := regexp.MustCompile(`"([a-z_]+)"`).FindAllStringSubmatch(src[start:start+end], -1)
	if len(langs) == 0 {
		t.Fatal("scope.rs FAMILIES names no language")
	}
	packs := map[string][]string{}
	pack := regexp.MustCompile(`name: "([a-z_]+)",\s*extensions: &\[([^\]]*)\]`)
	files, _ := filepath.Glob(filepath.Join(core, "lang", "*.rs"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range pack.FindAllStringSubmatch(string(b), -1) {
			for _, e := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[2], -1) {
				packs[m[1]] = append(packs[m[1]], e[1])
			}
		}
	}
	want := map[string]bool{}
	for _, l := range langs {
		exts := packs[l[1]]
		if len(exts) == 0 {
			t.Fatalf("no lang pack names %q's extensions", l[1])
		}
		for _, e := range exts {
			want[e] = true
		}
	}
	for e := range want {
		if !resolverOwnedExtensions[e] {
			t.Errorf("the resolver links .%s files, but the seed gate does not list them", e)
		}
	}
	for e := range resolverOwnedExtensions {
		if !want[e] {
			t.Errorf("the seed gate lists .%s, which no resolver family's pack names", e)
		}
	}
}

// End to end with the real core: each dirty symbol the working-changes pass reports
// seeds impact through its UID, and impact finds it. A function nested in a Rust
// `mod tests` (qualified tests.t, no HAS_METHOD container) is sought by its plain name,
// and a Go method by its receiver; the qualified tests.t form finds nothing, which is
// why it is not sent.
func TestChangedSeedTargetsResolveThroughTheRealSnapshot(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", rustCoreBin(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 30*time.Second)
	dataDir, root := t.TempDir(), t.TempDir()
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(rel, src string) {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/s\n\ngo 1.22\n")
	write("store.go", "package s\n\n// Store stores.\ntype Store struct{ n int }\n\n// Get gets.\nfunc (s *Store) Get() int {\n\treturn s.n\n}\n")
	write("p.rs", "pub fn top() -> u32 {\n    1\n}\n\n#[cfg(test)]\nmod tests {\n    fn t() {\n        assert_eq!(super::top(), 1);\n    }\n}\n")
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "t")
	git("add", "-A")
	git("commit", "-qm", "one")
	snap, err := LoadWorkspace(dataDir, WorkspaceLoadRequest{RootPath: root, AutoScan: true, PreferCachedSnapshot: true})
	if err != nil {
		t.Fatal(err)
	}
	ws := snap.Workspace.WorkspaceID
	if out, err := rustcore.RunIndex(context.Background(), "build", root); err != nil {
		t.Fatalf("index build: %v %s", err, out)
	}
	write("store.go", "package s\n\n// Store stores.\ntype Store struct{ n int }\n\n// Get gets.\nfunc (s *Store) Get() int {\n\treturn s.n + 1\n}\n")
	write("p.rs", "pub fn top() -> u32 {\n    1\n}\n\n#[cfg(test)]\nmod tests {\n    fn t() {\n        assert_eq!(super::top(), 2 - 1);\n    }\n}\n")
	ctx := context.Background()
	raw, err := WorkspaceWorkingChangesCtx(ctx, dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	var cs struct {
		DirtySymbols []struct {
			Path          string `json:"path"`
			Symbol        string `json:"symbol"`
			QualifiedName string `json:"qualified_name"`
			Kind          string `json:"kind"`
		} `json:"dirty_symbols"`
	}
	if err := json.Unmarshal(raw, &cs); err != nil {
		t.Fatal(err)
	}
	targets := map[string]string{}
	for _, d := range cs.DirtySymbols {
		targets[d.Symbol] = changedSeedTarget(d.Path, d.Symbol, d.QualifiedName, d.Kind)
	}
	want := map[string]string{"Get": "Method:store.go:Store.Get", "t": "Function:p.rs:t"}
	for sym, target := range want {
		if targets[sym] != target {
			t.Fatalf("seed target of %s = %q, want %q (dirty symbols %s)", sym, targets[sym], target, raw)
		}
		hood, err := seedNeighboursWithCore(ctx, dataDir, ws, target)
		if err != nil || !hood.Found {
			t.Fatalf("impact did not find the seed %q: found=%v err=%v", target, hood.Found, err)
		}
	}
	if hood, err := seedNeighboursWithCore(ctx, dataDir, ws, "Function:p.rs:tests.t"); err == nil && hood.Found {
		t.Fatalf("the qualified form of a non-member resolved; the seed could send it")
	}
}

// A queryless recall seeds from a symbol that still exists. Deleting a function from
// a.rs while editing b.rs lists a.rs's `removed` row first (rows sort by path); impact
// brings the index to the working tree before it looks, so that seed would find
// nothing. The seed is b.rs's edited function instead, and impact finds it.
func TestQuerylessSeedSkipsARemovedSymbolThroughTheRealSnapshot(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", rustCoreBin(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 30*time.Second)
	dataDir, root := t.TempDir(), t.TempDir()
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(rel, src string) {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.rs", "pub fn keep() -> u32 {\n    1\n}\n\npub fn gone() -> u32 {\n    2\n}\n")
	write("b.rs", "pub fn live() -> u32 {\n    3\n}\n")
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "t")
	git("add", "-A")
	git("commit", "-qm", "one")
	snap, err := LoadWorkspace(dataDir, WorkspaceLoadRequest{RootPath: root, AutoScan: true, PreferCachedSnapshot: true})
	if err != nil {
		t.Fatal(err)
	}
	ws := snap.Workspace.WorkspaceID
	if out, err := rustcore.RunIndex(context.Background(), "build", root); err != nil {
		t.Fatalf("index build: %v %s", err, out)
	}
	write("a.rs", "pub fn keep() -> u32 {\n    1\n}\n")
	write("b.rs", "pub fn live() -> u32 {\n    3 + 1\n}\n")
	ctx := context.Background()
	raw, err := WorkspaceWorkingChangesCtx(ctx, dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	var cs struct {
		DirtySymbols []struct {
			Path   string `json:"path"`
			Symbol string `json:"symbol"`
			Change string `json:"change"`
		} `json:"dirty_symbols"`
	}
	if err := json.Unmarshal(raw, &cs); err != nil {
		t.Fatal(err)
	}
	if len(cs.DirtySymbols) == 0 || cs.DirtySymbols[0].Symbol != "gone" || cs.DirtySymbols[0].Change != "removed" {
		t.Fatalf("the removed row does not lead the list, so this test proves nothing: %s", raw)
	}
	seed := decodeWorkingChange(raw).seed
	if seed != "Function:b.rs:live" {
		t.Fatalf("seed = %q, want b.rs's edited function (dirty symbols %s)", seed, raw)
	}
	hood, err := seedNeighboursWithCore(ctx, dataDir, ws, seed)
	if err != nil || !hood.Found {
		t.Fatalf("impact did not find the seed %q: found=%v err=%v", seed, hood.Found, err)
	}
	// the seed it replaced: impact reads the working tree, where gone no longer exists
	if hood, err := seedNeighboursWithCore(ctx, dataDir, ws, "Function:a.rs:gone"); err == nil && hood.Found {
		t.Fatalf("the removed symbol resolved; skipping it is not what makes the seed work")
	}
}

// The core's hunk-granular shape: index kinds, qualified names and change classes. A
// cosmetic change seeds nothing, the first other symbol seeds by its qualified UID, and
// a contract break still wins.
func TestDecodeWorkingChangeReadsIndexKindsAndSkipsCosmetic(t *testing.T) {
	got := decodeWorkingChange(json.RawMessage(`{"changed_files":[{"path":"svc/s.go"}],"dirty_symbols":[` +
		`{"path":"svc/s.go","symbol":"Doc","qualified_name":"Doc","kind":"Function","change":"cosmetic","contract_break":false},` +
		`{"path":"svc/s.go","symbol":"Get","qualified_name":"Store.Get","kind":"Method","change":"body","contract_break":false}]}`))
	if got.seed != "Method:svc/s.go:Store.Get" {
		t.Fatalf("seed = %q, want the first non-cosmetic symbol by its qualified UID", got.seed)
	}
	got = decodeWorkingChange(json.RawMessage(`{"dirty_symbols":[` +
		`{"path":"a.go","symbol":"A","qualified_name":"A","kind":"Function","change":"body"},` +
		`{"path":"b.go","symbol":"Put","qualified_name":"Store.Put","kind":"Method","change":"signature","contract_break":true}]}`))
	if got.seed != "Method:b.go:Store.Put" {
		t.Fatalf("seed = %q, want the contract break", got.seed)
	}
	if only := decodeWorkingChange(json.RawMessage(`{"dirty_symbols":[{"path":"a.go","symbol":"A","kind":"Function","change":"cosmetic"}]}`)); only.seed != "" {
		t.Fatalf("a cosmetic-only change seeded %q", only.seed)
	}
}

// A removed symbol no longer exists in the working tree impact reads, so it never
// seeds: a removed row in a.go ahead of a body row in b.go seeds b.go's symbol. With no
// living symbol changed, the modified file a symbol was removed from seeds by its path,
// and a deleted file seeds nothing, as on main.
func TestDecodeWorkingChangeSkipsRemovedSymbols(t *testing.T) {
	got := decodeWorkingChange(json.RawMessage(`{"dirty_symbols":[` +
		`{"path":"a.go","symbol":"Gone","qualified_name":"Gone","kind":"Function","change":"removed","contract_break":false},` +
		`{"path":"b.go","symbol":"Live","qualified_name":"Live","kind":"Function","change":"body","contract_break":false}]}`))
	if got.seed != "Function:b.go:Live" {
		t.Fatalf("seed = %q, want b.go's living symbol", got.seed)
	}
	if only := decodeWorkingChange(json.RawMessage(`{"dirty_symbols":[{"path":"a.go","symbol":"Gone","kind":"Function","change":"removed"}]}`)); only.seed != "" {
		t.Fatalf("a removal-only change with no changed file seeded %q", only.seed)
	}
	// symbols removed from a file the tree still has: the file seeds the walk (main
	// seeded its first remaining symbol); a deleted file seeds nothing
	got = decodeWorkingChange(json.RawMessage(`{"changed_files":[{"path":"d.go","change":"deleted"},{"path":"a.go","change":"modified"}],"dirty_symbols":[` +
		`{"path":"d.go","symbol":"Old","kind":"Function","change":"removed"},` +
		`{"path":"a.go","symbol":"Gone","kind":"Function","change":"removed"},` +
		`{"path":"a.go","symbol":"Doc","kind":"Function","change":"cosmetic"}]}`))
	if got.seed != "a.go" || got.seedPlain != "" {
		t.Fatalf("seed = %+v, want the modified file's path", got)
	}
	if del := decodeWorkingChange(json.RawMessage(`{"changed_files":[{"path":"d.go","change":"deleted"}],"dirty_symbols":[{"path":"d.go","symbol":"Old","kind":"Function","change":"removed"}]}`)); del.seed != "" {
		t.Fatalf("a deleted file seeded %q", del.seed)
	}
	// a living symbol still wins over the path
	got = decodeWorkingChange(json.RawMessage(`{"changed_files":[{"path":"a.go","change":"modified"},{"path":"b.go","change":"modified"}],"dirty_symbols":[` +
		`{"path":"a.go","symbol":"Gone","kind":"Function","change":"removed"},` +
		`{"path":"b.go","symbol":"Live","kind":"Function","change":"body"}]}`))
	if got.seed != "Function:b.go:Live" {
		t.Fatalf("seed = %q, want b.go's living symbol over a.go's path", got.seed)
	}
}

// A member seed keeps its container-free form beside the qualified one, for recall to
// walk when impact cannot check the container; a seed that is not qualified has none.
func TestDecodeWorkingChangeKeepsTheMembersPlainForm(t *testing.T) {
	got := decodeWorkingChange(json.RawMessage(`{"dirty_symbols":[` +
		`{"path":"web/o.ts","symbol":"run","qualified_name":"handlers.run","kind":"Method","change":"body"}]}`))
	if got.seed != "Method:web/o.ts:handlers.run" || got.seedPlain != "Method:web/o.ts:run" {
		t.Fatalf("decode = %+v", got)
	}
	got = decodeWorkingChange(json.RawMessage(`{"dirty_symbols":[` +
		`{"path":"src/Job.cs","symbol":"Run","qualified_name":"Job.Run","kind":"Method","change":"body"}]}`))
	if got.seed != "Method:src/Job.cs:Run" || got.seedPlain != "" {
		t.Fatalf("decode = %+v", got)
	}
}

// A queryless recall whose qualified member seed impact does not find (the resolver
// wrote no HAS_METHOD edge to its container) walks the member by kind and name, and
// reports that form; an explicit seed= is never rewritten.
func TestRecallWalksTheMembersPlainFormWhenTheQualifiedSeedIsNotFound(t *testing.T) {
	dir, ws, _, _ := reviewRepo(t)
	origChanges, origNeighbours := recallWorkingChanges, seedNeighbours
	t.Cleanup(func() { recallWorkingChanges, seedNeighbours = origChanges, origNeighbours })
	recallWorkingChanges = func(context.Context, string, string) workingChange {
		return workingChange{files: []string{"web/o.ts"}, seed: "Method:web/o.ts:handlers.run", seedPlain: "Method:web/o.ts:run"}
	}
	var walked []string
	seedNeighbours = func(_ context.Context, _, _, seed string) (seedHood, error) {
		walked = append(walked, seed)
		if seed == "Method:web/o.ts:run" {
			return seedHood{Found: true, Files: map[string]int{"web/o.ts": 0}, Symbols: map[string]int{}}, nil
		}
		return seedHood{Files: map[string]int{}, Symbols: map[string]int{}}, nil
	}
	near := approvedBy(t, dir, ws, "author", "approver", "agent", "the handlers object routes requests")
	storeUpdate(t, dir, ws, func(tx govstore.Tx) error {
		return tx.ReplaceAnchors(context.Background(), near.ID, []string{"web/o.ts"}, nil, govstore.Actor{Principal: "test"})
	})
	res := recallWith(t, dir, ws, RecallRequest{Limit: 5})
	if len(walked) != 2 || walked[0] != "Method:web/o.ts:handlers.run" || walked[1] != "Method:web/o.ts:run" {
		t.Fatalf("walked %v, want the qualified seed then its plain form", walked)
	}
	if seed, ok := res["seed"].(map[string]any); !ok || seed["symbol"] != "Method:web/o.ts:run" || seed["found"] != true {
		t.Fatalf("seed report %v", res["seed"])
	}
	walked = nil
	_ = recallWith(t, dir, ws, RecallRequest{Limit: 5, Seed: "Method:web/o.ts:handlers.run"})
	if len(walked) != 1 {
		t.Fatalf("an explicit seed was rewritten: walked %v", walked)
	}
}

// End to end with the real core, a language the resolver does not own: a C# class
// method edited seeds by its plain name, which impact finds by kind and name in its
// file; the qualified Job.Run form finds nothing there (no HAS_METHOD edge reaches
// Job), which is why it is not sent.
func TestAnUnresolvedLanguagesMemberSeedResolvesThroughTheRealSnapshot(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", rustCoreBin(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 30*time.Second)
	dataDir, root := t.TempDir(), t.TempDir()
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(rel, src string) {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := func(n int) string {
		return "namespace App\n{\n    public class Job\n    {\n        public int Run()\n        {\n            return " + strconv.Itoa(n) + ";\n        }\n    }\n}\n"
	}
	write("Job.cs", src(1))
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "t")
	git("add", "-A")
	git("commit", "-qm", "one")
	snap, err := LoadWorkspace(dataDir, WorkspaceLoadRequest{RootPath: root, AutoScan: true, PreferCachedSnapshot: true})
	if err != nil {
		t.Fatal(err)
	}
	ws := snap.Workspace.WorkspaceID
	if out, err := rustcore.RunIndex(context.Background(), "build", root); err != nil {
		t.Fatalf("index build: %v %s", err, out)
	}
	write("Job.cs", src(2))
	ctx := context.Background()
	raw, err := WorkspaceWorkingChangesCtx(ctx, dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	var cs struct {
		DirtySymbols []struct {
			Symbol        string `json:"symbol"`
			QualifiedName string `json:"qualified_name"`
			Kind          string `json:"kind"`
		} `json:"dirty_symbols"`
	}
	if err := json.Unmarshal(raw, &cs); err != nil {
		t.Fatal(err)
	}
	qualified := ""
	for _, d := range cs.DirtySymbols {
		if d.Symbol == "Run" && d.Kind == "Method" {
			qualified = d.QualifiedName
		}
	}
	if !strings.HasSuffix(qualified, "Job.Run") {
		t.Fatalf("the edited C# method is not a qualified Method row, so this test proves nothing: %s", raw)
	}
	seed := decodeWorkingChange(raw).seed
	if seed != "Method:Job.cs:Run" {
		t.Fatalf("seed = %q, want the plain Method UID (dirty symbols %s)", seed, raw)
	}
	hood, err := seedNeighboursWithCore(ctx, dataDir, ws, seed)
	if err != nil || !hood.Found {
		t.Fatalf("impact did not find the seed %q: found=%v err=%v", seed, hood.Found, err)
	}
	if hood, err := seedNeighboursWithCore(ctx, dataDir, ws, "Method:Job.cs:"+qualified); err == nil && hood.Found {
		t.Fatalf("the qualified form of a C# member resolved; the gate is not what makes the seed work")
	}
}

// End to end with the real core: a change that only deletes a function from a file
// seeds the walk from that file, which impact finds; the removed symbol itself does not
// resolve in the working tree impact reads.
func TestARemovalOnlyChangeSeedsItsFileThroughTheRealSnapshot(t *testing.T) {
	t.Setenv("XMUSTARD_CORE_BIN", rustCoreBin(t))
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	useTestGovernor(t, 30*time.Second)
	dataDir, root := t.TempDir(), t.TempDir()
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(rel, src string) {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.rs", "pub fn keep() -> u32 {\n    1\n}\n\npub fn gone() -> u32 {\n    2\n}\n")
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "t")
	git("add", "-A")
	git("commit", "-qm", "one")
	snap, err := LoadWorkspace(dataDir, WorkspaceLoadRequest{RootPath: root, AutoScan: true, PreferCachedSnapshot: true})
	if err != nil {
		t.Fatal(err)
	}
	ws := snap.Workspace.WorkspaceID
	if out, err := rustcore.RunIndex(context.Background(), "build", root); err != nil {
		t.Fatalf("index build: %v %s", err, out)
	}
	write("a.rs", "pub fn keep() -> u32 {\n    1\n}\n")
	ctx := context.Background()
	raw, err := WorkspaceWorkingChangesCtx(ctx, dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	seed := decodeWorkingChange(raw).seed
	if seed != "a.rs" {
		t.Fatalf("seed = %q, want the file the function was removed from (result %s)", seed, raw)
	}
	hood, err := seedNeighboursWithCore(ctx, dataDir, ws, seed)
	if err != nil || !hood.Found {
		t.Fatalf("impact did not find the seed %q: found=%v err=%v", seed, hood.Found, err)
	}
}

// A working-changes result with no dirty symbol (or an unreadable one) seeds nothing;
// the changed paths still focus the ranking.
func TestDecodeWorkingChangeWithoutASymbolSeedsNothing(t *testing.T) {
	got := decodeWorkingChange(json.RawMessage(`{"changed_files":[{"path":"a.go"}],"dirty_symbols":[]}`))
	if got.seed != "" || len(got.files) != 1 || got.files[0] != "a.go" {
		t.Fatalf("decode = %+v", got)
	}
	if bad := decodeWorkingChange(json.RawMessage(`not json`)); bad.seed != "" || bad.files != nil {
		t.Fatalf("an undecodable result = %+v", bad)
	}
}
